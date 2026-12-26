package warp

import (
	"context"
	"log"
	"time"
)

// wgDrainPoll es cada cuánto se mira el contador de streams al drenar.
const wgDrainPoll = 5 * time.Millisecond

// usableLocked informa si el exit puede recibir tráfico nuevo. p.mu retenido.
func (p *wgPool) usableLocked(e *exitWG) bool {
	if e == nil || e.IsClosed() || p.removing[e.ID()] {
		return false
	}
	exp := e.CooldownExpiry()
	return exp.IsZero() || time.Now().After(exp)
}

func (p *wgPool) usableCountLocked() int {
	n := 0
	for _, e := range p.exits {
		if p.usableLocked(e) {
			n++
		}
	}
	return n
}

// waitWGDrained espera hasta que el exit no tenga streams vivos o venza drainTimeout.
func waitWGDrained(e *exitWG) bool {
	deadline := time.Now().Add(drainTimeout)
	for {
		if e.Streams() == 0 {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(wgDrainPoll)
	}
}

// dropWGExitLocked saca el exit del mapa y del orden. p.mu retenido.
func (p *wgPool) dropWGExitLocked(id string) {
	delete(p.exits, id)
	for i, oid := range p.order {
		if oid == id {
			p.order = append(p.order[:i], p.order[i+1:]...)
			break
		}
	}
}

// Swap rotaciona una sola exit WG con el mismo contrato que el pool MASQUE:
// make-before-break por defecto (inscribe el reemplazo antes de drenar la vieja;
// si el registro falla, la vieja sigue sirviendo) y drain-then-enroll legado.
func (p *wgPool) Swap(targetID, mode string) (started bool, status map[string]any, reason string) {
	if !validSwapMode(mode) {
		return false, p.Status(), "invalid_mode"
	}
	p.mu.Lock()
	var target *exitWG
	if targetID == "" {
		for _, e := range p.exits {
			if !p.usableLocked(e) || p.ops[e.ID()] {
				continue
			}
			if target == nil || e.Streams() > target.Streams() {
				target = e
			}
		}
		if target == nil {
			s := p.statusSnapshotLocked()
			p.mu.Unlock()
			return false, s, "no_standby"
		}
	} else {
		target = p.exits[targetID]
		if target == nil {
			s := p.statusSnapshotLocked()
			p.mu.Unlock()
			return false, s, "unknown_exit"
		}
		if p.ops[target.ID()] {
			s := p.statusSnapshotLocked()
			s["target"] = target.ID()
			p.mu.Unlock()
			return false, s, "swap_in_progress"
		}
	}
	if !p.usableLocked(target) {
		s := p.statusSnapshotLocked()
		s["target"] = target.ID()
		p.mu.Unlock()
		return false, s, "no_standby"
	}
	id := target.ID()
	p.ops[id] = true
	snapshot := p.statusSnapshotLocked()
	p.mu.Unlock()

	log.Printf("WARP WG pool: swap requested for %s (mode=%s)", id, effectiveSwapMode(mode))
	go p.completeWGSwap(id, target, effectiveSwapMode(mode))
	return true, snapshot, ""
}

func (p *wgPool) completeWGSwap(id string, target *exitWG, mode string) {
	defer func() {
		p.mu.Lock()
		delete(p.ops, id)
		p.mu.Unlock()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), registrationTimeout)
	defer cancel()

	if mode == SwapModeDrainThenEnroll {
		// Legado: drenar, retirar la vieja y recién entonces inscribir.
		if !waitWGDrained(target) {
			log.Printf("WARP WG pool: drain timed out for %s; cutting the old exit", id)
		}
		p.mu.Lock()
		p.dropWGExitLocked(id)
		p.mu.Unlock()
		_ = target.Close()
		newExit, err := p.enroll(ctx)
		if err != nil {
			log.Printf("WARP WG pool: swap drain-then-enroll for %s failed to enroll: %v", id, err)
			return
		}
		p.mu.Lock()
		if p.closed || p.desired <= len(p.exits) {
			p.mu.Unlock()
			_ = newExit.Close()
			return
		}
		p.exits[newExit.ID()] = newExit
		p.order = append(p.order, newExit.ID())
		p.mu.Unlock()
		log.Printf("WARP WG pool: swapped %s -> %s (drain-then-enroll)", id, newExit.ID())
		return
	}

	// Make-before-break: inscribir el reemplazo antes de retirar la vieja.
	newExit, err := p.enroll(ctx)
	if err != nil {
		log.Printf("WARP WG pool: swap for %s aborted; enrollment failed: %v", id, err)
		return
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		_ = newExit.Close()
		return
	}
	p.exits[newExit.ID()] = newExit
	replaced := false
	for i, oid := range p.order {
		if oid == id {
			p.order[i] = newExit.ID()
			replaced = true
			break
		}
	}
	if !replaced {
		p.order = append(p.order, newExit.ID())
	}
	p.mu.Unlock()
	log.Printf("WARP WG pool: swap for %s enrolled %s; draining the old exit", id, newExit.ID())

	if !waitWGDrained(target) {
		log.Printf("WARP WG pool: drain timed out for %s; cutting the old exit", id)
	}
	p.mu.Lock()
	p.dropWGExitLocked(id)
	p.mu.Unlock()
	_ = target.Close()
}

// AddExits grows the desired membership and enrolls the new exits. Same contract
// and reasons as the MASQUE pool.
func (p *wgPool) AddExits(count int) (requested, desired int, reason string) {
	if count < 1 || count > MaxPoolSize {
		return 0, 0, "invalid_count"
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	newDesired := p.desired + count
	if newDesired > MaxPoolSize {
		return 0, p.desired, "invalid_count"
	}
	if p.membership != nil {
		if err := p.membership.Save(newDesired); err != nil {
			log.Printf("WARP WG membership write failed: %v", err)
			return 0, p.desired, "state_write_failed"
		}
	}
	p.desired = newDesired
	for i := 0; i < count; i++ {
		go p.addExit(context.Background())
	}
	log.Printf("WARP WG membership add: requested=%d desired=%d", count, p.desired)
	return count, p.desired, ""
}

// RemoveExit takes one WG exit out of the pool: it stops serving new work,
// drains its live streams (or cuts them with drain=false), then retires the
// exit and decreases desired, persisting first.
func (p *wgPool) RemoveExit(id string, drain bool) (desired int, reason string) {
	p.mu.Lock()
	target := p.exits[id]
	if target == nil {
		d := p.desired
		p.mu.Unlock()
		return d, "unknown_exit"
	}
	if p.ops[id] {
		d := p.desired
		p.mu.Unlock()
		return d, "op_in_progress"
	}
	if p.desired <= 1 || (p.usableLocked(target) && p.usableCountLocked() <= 1) {
		d := p.desired
		p.mu.Unlock()
		return d, "no_standby"
	}
	newDesired := p.desired - 1
	if p.membership != nil {
		if err := p.membership.Save(newDesired); err != nil {
			log.Printf("WARP WG membership write failed: %v", err)
			d := p.desired
			p.mu.Unlock()
			return d, "state_write_failed"
		}
	}
	p.desired = newDesired
	p.removing[id] = true
	p.ops[id] = true
	p.mu.Unlock()

	log.Printf("WARP WG membership remove requested: %s (desired=%d drain=%v)", id, newDesired, drain)
	go p.completeWGRemove(id, target, drain)
	return newDesired, ""
}

func (p *wgPool) completeWGRemove(id string, target *exitWG, drain bool) {
	if drain {
		if !waitWGDrained(target) {
			log.Printf("WARP WG pool: drain timed out for %s; cutting the removed exit", id)
		}
	}
	p.mu.Lock()
	p.dropWGExitLocked(id)
	delete(p.ops, id)
	delete(p.removing, id)
	p.mu.Unlock()
	_ = target.Close()
	log.Printf("WARP WG exit %s removed (drain=%v)", id, drain)
}
