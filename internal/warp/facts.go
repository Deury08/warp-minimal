package warp

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// traceURL revela la dirección de egreso real de un túnel y si está en WARP.
// Es la ÚNICA fuente honesta de la IP de salida: Exit.IPv6 es la dirección
// asignada al device por el enrollment y el endpoint MASQUE es el peer de
// Cloudflare, ninguna de las dos es por dónde sale el tráfico.
const traceURL = "https://1.1.1.1/cdn-cgi/trace"

// traceTargets son las direcciones de 1.1.1.1 para pedir el trace.
//
// v6 primero NO es preferencia estética: el túnel MASQUE de este deploy es
// IPv6-only y dialar el literal IPv4 hace que el netstack rechace el request con
// "IPv4 address rejected in ipv6-only stack", dejando al plano de control sin
// IP de egreso. 2606:4700:4700::1111 es el mismo servicio que 1.1.1.1.
var traceTargets = []string{
	"[2606:4700:4700::1111]:443",
	"1.1.1.1:443",
}

const (
	// traceCacheTTL evita martillar cdn-cgi/trace: el plano de control consulta
	// los hechos por request y sin cache serían dos traces por petición.
	traceCacheTTL = 45 * time.Second
	// traceTimeout acota el trace: un netstack wedged no puede colgar el handler.
	traceTimeout = 10 * time.Second
	// traceBodyLimit corta un body absurdo; el trace real son ~10 líneas.
	traceBodyLimit = 64 << 10
)

// egressObservation es el último resultado conocido del trace de una exit.
type egressObservation struct {
	ip         string
	family     string
	observedAt time.Time
	// traceErr es el error del ÚLTIMO intento de trace fallido; vacío después de
	// uno exitoso. traceAt es cuándo ocurrió ese intento, zero si nunca hubo uno.
	traceErr string
	traceAt  time.Time
}

// TraceFact publica el resultado del último intento de trace de una exit: el
// plano de control necesita saber POR QUÉ una exit no tiene IP, no sólo que no
// la tiene.
type TraceFact struct {
	OK bool `json:"ok"`
	// Error se omite cuando el trace funcionó: un `error:""` obligaría al
	// consumidor a distinguir vacío de ausente sin necesidad.
	Error string `json:"error,omitempty"`
	// At es epoch absoluto del intento, 0 si nunca se intentó.
	At int64 `json:"at"`
}

// traceFact devuelve el resultado del último intento de trace, leído de la
// cache. Es de sólo lectura a propósito: publicar hechos no puede costar un
// handshake TLS por request. El segundo valor es false cuando nunca se intentó,
// y en ese caso el campo `trace` se omite del JSON: ausencia = "no sé".
func (e *Exit) traceFact() (TraceFact, bool) {
	e.obsMu.Lock()
	defer e.obsMu.Unlock()

	if e.obs.traceAt.IsZero() {
		return TraceFact{}, false
	}
	return TraceFact{
		OK:    e.obs.traceErr == "",
		Error: e.obs.traceErr,
		At:    epochSec(e.obs.traceAt),
	}, true
}

// ExitFact son los hechos propios de una exit, con epoch absoluto.
//
// ip/family/observed_at son los únicos campos que vienen de la red y pueden
// faltar: si el trace falla y no hay cache, quedan ausentes y el resto se
// reporta igual. El plano de control decide qué hacer sin IP; warp-minimal no.
type ExitFact struct {
	ID         string `json:"id"`
	State      string `json:"state"`
	Served     int64  `json:"served"`
	Streams    int    `json:"streams"`
	CreatedAt  int64  `json:"created_at"`
	EnrolledAt int64  `json:"enrolled_at,omitempty"`
	// Rekeying is true only while a device-key rotation owns this exit; it is
	// omitted otherwise so consumers see the key when it carries information.
	Rekeying bool `json:"rekeying,omitempty"`
	// ErrorClass classifies why a non-healthy exit is failing
	// (rate_limited|parse_1015|local_tls|local_proxy|network|unknown) and is
	// "" while the exit is healthy. RetryAfterSeconds accompanies only
	// rate_limited and parse_1015. They describe connection/registration
	// health, never quota or policy.
	ErrorClass        string     `json:"error_class"`
	RetryAfterSeconds int64      `json:"retry_after_seconds,omitempty"`
	CooldownUntil     int64      `json:"cooldown_until"`
	InUseSince        int64      `json:"in_use_since"`
	IP                string     `json:"ip,omitempty"`
	Family            string     `json:"family,omitempty"`
	ObservedAt        int64      `json:"observed_at,omitempty"`
	Trace             *TraceFact `json:"trace,omitempty"`
}

// epochSec convierte a epoch absoluto. Zero significa "no aplica", no 1970: el
// plano de control compara contra su propio reset_at y necesita distinguir
// "nunca" de "hace 56 años".
func epochSec(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

// ipFamily nombra la familia de una dirección sin adivinar por el contexto.
func ipFamily(ip string) string {
	if strings.Contains(ip, ":") {
		return "v6"
	}
	return "v4"
}

// traceEgressIP pide cdn-cgi/trace por el dialer dado y devuelve el valor de la
// línea `ip=`. Prueba los targets en orden: un stack IPv6-only rechaza el
// literal IPv4, y un stack IPv4-only rechaza el IPv6.
func traceEgressIP(ctx context.Context, dial func(context.Context, string, string) (net.Conn, error)) (string, error) {
	if dial == nil {
		return "", errors.New("trace: no dialer")
	}

	var firstErr error
	for _, target := range traceTargets {
		ip, err := traceEgressIPAt(ctx, dial, target)
		if err == nil {
			return ip, nil
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	return "", firstErr
}

// traceEgressIPAt hace el trace contra UNA dirección concreta.
func traceEgressIPAt(ctx context.Context, dial func(context.Context, string, string) (net.Conn, error), addr string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, traceURL, nil)
	if err != nil {
		return "", fmt.Errorf("trace: build request: %w", err)
	}

	tr := &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dial(ctx, network, addr)
		},
		DisableKeepAlives:     true,
		ForceAttemptHTTP2:     false,
		ResponseHeaderTimeout: traceTimeout,
		TLSClientConfig:       &tls.Config{InsecureSkipVerify: true},
	}
	defer tr.CloseIdleConnections()

	resp, err := tr.RoundTrip(req)
	if err != nil {
		return "", fmt.Errorf("trace: request %s: %w", addr, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("trace: status %d from %s", resp.StatusCode, addr)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, traceBodyLimit))
	if err != nil {
		return "", fmt.Errorf("trace: read body: %w", err)
	}

	sc := bufio.NewScanner(bytes.NewReader(body))
	for sc.Scan() {
		if v, ok := strings.CutPrefix(sc.Text(), "ip="); ok {
			if ip := strings.TrimSpace(v); ip != "" {
				return ip, nil
			}
		}
	}
	return "", errors.New("trace: body has no ip= line")
}

// invalidateTraceCache clears the freshness mark of the last egress observation
// so the next ObserveEgressIP performs a fresh trace through the tunnel instead
// of serving a cached IP. Used when a candidate exit is verified before being
// put into service: its observed_at must be posterior to the rotation request.
func (e *Exit) invalidateTraceCache() {
	e.obsMu.Lock()
	e.obs.observedAt = time.Time{}
	e.obsMu.Unlock()
}

// ObserveEgressIP devuelve la IP de egreso que Cloudflare ve para el túnel de
// ESTA exit. No activa ni promueve nada: cada exit ya tiene su propio túnel
// vivo, así que observar una no altera el tráfico de las demás.
//
// Serializa por exit (obsMu) a propósito: dos traces concurrentes contra el
// mismo netstack serían dos handshakes TLS sobre el mismo túnel QUIC, y el
// beneficio de paralelizarlos es nulo porque el resultado se cachea. Exits
// distintas siguen observándose en paralelo, cada una sobre su propio túnel.
//
// Valores de retorno: ip y family quedan vacíos sólo cuando no hay trace ni
// cache. Un trace fallido con cache previo devuelve el cache y un error no nil,
// para que el caller pueda distinguir "dato viejo" de "dato fresco".
func (e *Exit) ObserveEgressIP(ctx context.Context) (ip, family string, observedAt time.Time, err error) {
	tun := e.Tunnel()
	var dial func(context.Context, string, string) (net.Conn, error)
	if tun != nil {
		dial = tun.DialContext
	}
	return e.observeEgressIP(ctx, dial)
}

// observeEgressIP es ObserveEgressIP con el transporte inyectado, para que el
// cache y el fallback se puedan probar sin un netstack vivo.
func (e *Exit) observeEgressIP(ctx context.Context, dial func(context.Context, string, string) (net.Conn, error)) (ip, family string, observedAt time.Time, err error) {
	e.obsMu.Lock()
	defer e.obsMu.Unlock()

	if !e.obs.observedAt.IsZero() && time.Since(e.obs.observedAt) < traceCacheTTL {
		return e.obs.ip, e.obs.family, e.obs.observedAt, nil
	}

	if dial == nil {
		if !e.obs.observedAt.IsZero() {
			return e.obs.ip, e.obs.family, e.obs.observedAt, ErrNoTunnel
		}
		return "", "", time.Time{}, ErrNoTunnel
	}

	ctx, cancel := context.WithTimeout(ctx, traceTimeout)
	defer cancel()

	ip, err = traceEgressIP(ctx, dial)
	// El intento cuenta aunque falle: si sólo se guardara el éxito, un trace
	// roto sería indistinguible de uno que nunca se intentó.
	attemptedAt := time.Now()
	e.obs.traceAt = attemptedAt
	if err != nil {
		log.Printf("egress trace failed on exit %s: %v", e.ID, err)
		// El error se guarda como hecho (D6): es lo que el plano de control
		// necesita para saber por qué no hay IP.
		e.obs.traceErr = err.Error()
		// Servir el último valor conocido antes que dejar al plano de control sin
		// dato: una IP vieja es accionable, un agujero no.
		if !e.obs.observedAt.IsZero() {
			return e.obs.ip, e.obs.family, e.obs.observedAt, err
		}
		return "", "", time.Time{}, err
	}

	// Un trace exitoso limpia el error anterior: `trace.ok` describe el último
	// intento, no el peor de la historia.
	e.obs.ip = ip
	e.obs.family = ipFamily(ip)
	e.obs.observedAt = attemptedAt
	e.obs.traceErr = ""
	return e.obs.ip, e.obs.family, e.obs.observedAt, nil
}

// factLocked arma los hechos propios de la exit. Debe llamarse con Pool.mu
// tomado: lee draining y streams, que están guardados por ese mutex.
func (e *Exit) factLocked() ExitFact {
	class := ""
	var retry int64
	if !e.Cooldown.IsZero() {
		class = e.errorClass
		if class == "" {
			class = ErrorClassUnknown
		}
		// retry_after_seconds only accompanies rate_limited / parse_1015 and
		// only when Cloudflare gave a numeric window; never guessed.
		if class == ErrorClassRateLimited || class == ErrorClassParse1015 {
			if e.retryAfterSeconds > 0 {
				retry = e.retryAfterSeconds
			}
		}
	}
	return ExitFact{
		ID:                e.ID,
		State:             e.stateLocked(),
		Served:            e.servedCount(),
		Streams:           e.streams,
		CreatedAt:         epochSec(e.CreatedAt),
		EnrolledAt:        epochSec(e.EnrolledAt),
		Rekeying:          e.rekeying,
		ErrorClass:        class,
		RetryAfterSeconds: retry,
		CooldownUntil:     epochSec(e.Cooldown),
		InUseSince:        epochSec(e.InUseSince),
	}
}

// ExitFacts devuelve los hechos de todas las exits, cada una con su IP de
// egreso observada. La red corre FUERA de Pool.mu: nunca se toma el mutex del
// pool durante un trace, para no bloquear Acquire mientras hablamos con 1.1.1.1.
// egressObserver observa la IP de egreso de UNA exit. Existe para que el
// fan-out de ExitFacts se pueda probar sin un netstack vivo: la producción
// siempre pasa ObserveEgressIP.
type egressObserver func(*Exit, context.Context) (string, string, time.Time, error)

// FactSelection elige qué exits observar y cómo. El cero (IDs vacío, Serial
// false) es "todas, en paralelo, en el orden del pool", que es el default.
type FactSelection struct {
	// IDs limita la observación a esas exits, EN ESE ORDEN: el consumidor decide
	// qué salidas le sirven y en qué prioridad las lee. Un id desconocido se
	// ignora en silencio, y una lista vacía significa todas.
	IDs []string
	// Serial observa de a una (FIFO) en vez de en paralelo.
	Serial bool
}

func (p *Pool) ExitFacts(ctx context.Context) []ExitFact {
	return p.ExitFactsSelect(ctx, FactSelection{})
}

// ExitFactsSerial observa las exits en serie, en el orden del pool: es el modo
// FIFO. Un consumidor lo pide cuando prefiere un orden predecible a la latencia,
// sabiendo que cuesta hasta un traceTimeout por exit. En paralelo el peor caso es
// UN traceTimeout, que es lo que hace que el deadline del handler no dependa de
// pool_size; en serie sí depende, por eso el handler le da otro techo.
func (p *Pool) ExitFactsSerial(ctx context.Context) []ExitFact {
	return p.ExitFactsSelect(ctx, FactSelection{Serial: true})
}

// ExitFactsSelect arma los hechos de las exits elegidas, observando el egreso de
// cada una en paralelo o en serie según la selección.
func (p *Pool) ExitFactsSelect(ctx context.Context, sel FactSelection) []ExitFact {
	return p.exitFacts(ctx, (*Exit).ObserveEgressIP, sel)
}

// exitFacts arma los hechos aplicando la selección del consumidor.
func (p *Pool) exitFacts(ctx context.Context, observe egressObserver, sel FactSelection) []ExitFact {
	p.mu.Lock()
	chosen := p.exits
	if len(sel.IDs) > 0 {
		// Orden del consumidor, no del pool: si pidió 3, 1 y 4, recibe 3, 1 y 4.
		byID := make(map[string]*Exit, len(p.exits))
		for _, e := range p.exits {
			byID[e.ID] = e
		}
		chosen = make([]*Exit, 0, len(sel.IDs))
		for _, id := range sel.IDs {
			if e, ok := byID[id]; ok {
				chosen = append(chosen, e)
			}
		}
	}
	pairs := make([]struct {
		e *Exit
		f ExitFact
	}, 0, len(chosen))
	for _, e := range chosen {
		pairs = append(pairs, struct {
			e *Exit
			f ExitFact
		}{e: e, f: e.factLocked()})
	}
	p.mu.Unlock()

	out := make([]ExitFact, len(pairs))
	// observeOne observa UNA exit y arma su hecho. El trace de cada exit ya está
	// serializado por su obsMu, así que quién lo llama sólo decide el orden.
	observeOne := func(i int, e *Exit) {
		if ip, family, at, err := observe(e, ctx); ip != "" || err == nil {
			out[i].IP = ip
			out[i].Family = family
			out[i].ObservedAt = epochSec(at)
		}
		// traceFact lee la cache (obsMu), nunca dispara un trace: se arma
		// DESPUÉS de observar, así describe el mismo intento que la IP.
		if tr, ok := e.traceFact(); ok {
			out[i].Trace = &tr
		}
	}

	if sel.Serial {
		for i, pr := range pairs {
			out[i] = pr.f
			observeOne(i, pr.e)
		}
		return out
	}

	// Fan-out: cada exit observa su propio túnel y su propio obsMu ya serializa
	// sus traces, así que observarlas en paralelo no pisa nada y acota el handler
	// a UN traceTimeout en vez de uno por exit. Cada goroutine escribe su índice.
	var wg sync.WaitGroup
	for i, pr := range pairs {
		out[i] = pr.f
		wg.Add(1)
		go func(i int, e *Exit) {
			defer wg.Done()
			observeOne(i, e)
		}(i, pr.e)
	}
	wg.Wait()
	return out
}

// ExitFact devuelve los hechos de una exit por ID, con su IP observada. El
// segundo valor es false cuando ese ID no existe en el pool.
func (p *Pool) ExitFact(ctx context.Context, id string) (ExitFact, bool) {
	p.mu.Lock()
	var (
		target *Exit
		f      ExitFact
	)
	for _, e := range p.exits {
		if e.ID == id {
			target, f = e, e.factLocked()
			break
		}
	}
	p.mu.Unlock()

	if target == nil {
		return ExitFact{}, false
	}
	if ip, family, at, err := target.ObserveEgressIP(ctx); ip != "" || err == nil {
		f.IP = ip
		f.Family = family
		f.ObservedAt = epochSec(at)
	}
	if tr, ok := target.traceFact(); ok {
		f.Trace = &tr
	}
	return f, true
}
