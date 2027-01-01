package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/Deury08/warp-minimal/internal/warp"
)

type Config struct {
	Listen     string `json:"listen"`
	PoolSize   int    `json:"pool_size"`
	Stack      string `json:"stack"`
	HealthPath string `json:"health_path"`
	// LogPath forwards every log line (including exact failure details)
	// to this file in addition to stdout. Appended, created if missing.
	LogPath string `json:"log_path"`
	// DNS is the host:port of the DNS server every outbound lookup must use
	// (registration, enrollment, CONNECT targets). Empty keeps the platform
	// resolver. It exists because a CGO_ENABLED=0 build resolves through
	// /etc/resolv.conf, which hosts like Android/Termux do not have.
	DNS string `json:"dns"`
	// MembershipFile overrides the membership state file path. Empty keeps the
	// default: membership.json next to the loaded config.
	MembershipFile string `json:"membership_file,omitempty"`
	// Standby is how many enrolled hot reserves to keep out of traffic.
	// 0 (the default) disables reserves.
	Standby int `json:"standby"`
}

// buildVersion identifies the binary. It must move whenever new code could be
// confused with an existing tag: a stale version string is how a WireGuard-only
// build once shipped reporting "v0.1.0" while carrying newer code.
//
// It is a VARIABLE on purpose: `-ldflags -X` only rewrites package-level
// variables, so a const here would make every injection a silent no-op.
var buildVersion = "v0.5.1"

// buildCommit and buildAt are the build stamp the relay asked for (S1), also
// injected with -ldflags -X and also variables for the same reason. The default
// is the literal "unknown", never "": an empty string reads like a broken
// field, while "unknown" reads like "nobody injected this".
var (
	buildCommit = "unknown" // -X main.buildCommit=$(git rev-parse --short HEAD)
	buildAt     = "unknown" // -X main.buildAt=$(date -u +%Y-%m-%dT%H:%M:%SZ), RFC3339 UTC
)

// versionLine es lo que imprime -version: la etiqueta del build más el commit
// inyectado por el linker, para poder distinguir "corre lo instalado" de "corre
// algo de hace tres horas" sin pegarle a /health.
func versionLine() string {
	return "warp-minimal " + buildVersion + " (" + buildCommit + ")"
}

// dnsFlagValue resolves the -dns override against the config file. The flag wins
// only when it is set, so an unset flag never erases a configured value and an
// unconfigured binary keeps the platform resolver.
func dnsFlagValue(cfg *Config, flagValue string) string {
	if flagValue == "" {
		return cfg.DNS
	}
	return flagValue
}

// Built-in defaults. They mirror config.example.json exactly (guarded by
// TestExampleConfigMatchesDefaults) and describe the configuration this proxy
// ships with: MASQUE over QUIC/UDP 443 with IPv6-only egress.
//
// WireGuard (UDP 2408) is deliberately NOT the default. On the networks this
// tool targets the handshakes are dropped, the pool never fills, and every
// CONNECT times out after 10s while /health still reports ok — a silent failure.
// It stays available as the explicit `"stack": "wireguard"` opt-in.
//
// IPv6-only egress is also an isolation decision: each tunnel gets its own
// dedicated IPv6 exit, so rotating an exit yields a genuinely new egress
// address, while the WARP IPv4 side shares a narrow range across all sessions.
const (
	defaultListen     = "127.0.0.1:8789"
	defaultPoolSize   = 2
	defaultStack      = "ipv6"
	defaultHealthPath = "/health"
)

// defaultConfig returns the built-in defaults as a value the file loader starts
// from, so the loader, -print-config and the documented example all read from a
// single source of truth.
func defaultConfig() Config {
	return Config{
		Listen:     defaultListen,
		PoolSize:   defaultPoolSize,
		Stack:      defaultStack,
		HealthPath: defaultHealthPath,
	}
}

func main() {
	configPath := flag.String("config", "config.json", "Path to config file")
	version := flag.Bool("version", false, "Print version and exit")
	printConfig := flag.Bool("print-config", false, "Print the effective config as JSON and exit")
	dnsFlag := flag.String("dns", "", "DNS server host:port for every outbound lookup (empty: platform resolver)")
	flag.Parse()

	if *version {
		fmt.Println(versionLine())
		return
	}

	cfg, err := loadConfig(*configPath)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}

	// -dns wins over the config file, but only when set: an unset flag leaves
	// whatever the file said (and its empty default) untouched.
	cfg.DNS = dnsFlagValue(cfg, *dnsFlag)

	if *printConfig {
		out, err := formatConfig(cfg)
		if err != nil {
			log.Fatalf("print config: %v", err)
		}
		fmt.Println(string(out))
		return
	}

	// Persistent failure log: capture every diagnostic line (exact upstream
	// errors, pool failures, tunnel state) to a file next to the binary so a
	// dead console doesn't hide what failed. Default: warp-minimal.log next
	// to the executable; override with log_path in the config.
	logPath := cfg.LogPath
	if logPath == "" {
		if exe, err := os.Executable(); err == nil {
			logPath = filepath.Join(filepath.Dir(exe), "warp-minimal.log")
		} else {
			logPath = "warp-minimal.log"
		}
	}
	if f, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
		defer f.Close()
		log.SetOutput(io.MultiWriter(os.Stderr, f))
		log.Printf("logging to %s", logPath)
	} else {
		log.Printf("ERROR: cannot open log file %s: %v (stdout only)", logPath, err)
	}

	// Say where the values came from. An absent config used to be
	// indistinguishable from a configured one, which turned a broken stack
	// default into a silent failure.
	log.Printf("config: %s", describeConfigSource(*configPath, configFileExists(*configPath)))
	log.Printf("config: stack=%s pool=%d listen=%s health=%s", cfg.Stack, cfg.PoolSize, cfg.Listen, cfg.HealthPath)

	resolver, err := warp.NewResolver(cfg.DNS)
	if err != nil {
		log.Fatalf("config: dns: %v", err)
	}
	if resolver != nil {
		log.Printf("config: dns=%s (every outbound lookup uses this server)", cfg.DNS)
	}

	stackLabel, useMasque := stackFamily(cfg.Stack)
	var pool appPool
	var egressPool warp.EgressPool
	membershipPath := cfg.MembershipFile
	if membershipPath == "" {
		membershipPath = filepath.Join(filepath.Dir(*configPath), "membership.json")
	}
	store := warp.NewFileMembershipStore(membershipPath, cfg.Stack)
	desired := cfg.PoolSize
	if loaded, ok := store.Load(); ok {
		desired = loaded
		log.Printf("config: membership %s loaded: desired=%d (overrides pool_size=%d)", membershipPath, loaded, cfg.PoolSize)
	}
	if useMasque {
		p, err := warp.NewPool(warp.PoolConfig{
			PoolSize:   cfg.PoolSize,
			Desired:    desired,
			Membership: store,
			Standby:    cfg.Standby,
			Resolver:   resolver,
		})
		if err != nil {
			log.Fatalf("create warp pool: %v", err)
		}
		pool, egressPool = p, warp.MasquePoolEgress(p)
	} else {
		reg := warp.NewWGRegistrar(resolver)
		p, err := warp.NewWGPool(warp.PoolConfig{
			PoolSize:   cfg.PoolSize,
			Desired:    desired,
			Membership: store,
			Standby:    cfg.Standby,
			Stack:      cfg.Stack,
			Resolver:   resolver,
		}, reg)
		if err != nil {
			log.Fatalf("create warp pool: %v", err)
		}
		pool, egressPool = p, warp.WGPoolEgress(p)
	}
	defer pool.Close()

	proxy := warp.ProxyHandlerEgress(egressPool)

	handler := newHandler(*cfg, pool, proxy, stackLabel)

	server := &http.Server{
		Addr:         cfg.Listen,
		Handler:      handler,
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 120 * time.Second,
		IdleTimeout:  120 * time.Second,
	}

	go func() {
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
		<-sigCh
		log.Println("Shutdown signal received")

		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer shutdownCancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			log.Printf("Server shutdown error: %v", err)
		}
	}()

	log.Printf("warp-minimal listening on %s (pool=%d, stack=%s)", cfg.Listen, cfg.PoolSize, cfg.Stack)
	if err := server.ListenAndServe(); err != http.ErrServerClosed {
		log.Fatalf("Server error: %v", err)
	}
	log.Println("Server stopped")
}

// loadConfig resolves the effective configuration: start from the built-in
// defaults, then let the file override only the fields it actually sets. A
// missing file is not an error — the defaults are a supported, working
// configuration — and a partial file is valid too.
func loadConfig(path string) (*Config, error) {
	cfg := defaultConfig()

	data, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			return nil, err
		}
		return &cfg, nil
	}

	// Unmarshalling over the prefilled struct keeps absent keys at their default.
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, err
	}
	normalize(&cfg)
	return &cfg, nil
}

// normalize replaces zero values with the defaults. It covers JSON that sets a
// key explicitly to its zero value (`"stack": ""`, `"pool_size": 0`), which
// must behave like an absent key instead of running degraded.
func normalize(cfg *Config) {
	if cfg.Listen == "" {
		cfg.Listen = defaultListen
	}
	if cfg.PoolSize <= 0 {
		cfg.PoolSize = defaultPoolSize
	}
	if cfg.Stack == "" {
		cfg.Stack = defaultStack
	}
	if cfg.HealthPath == "" {
		cfg.HealthPath = defaultHealthPath
	}
	if cfg.Standby < 0 {
		cfg.Standby = 0
	}
}

// stackFamily maps the configured stack value to the pool that serves it. The
// MASQUE family is the default; "ipv6" and "warp" are aliases kept so v0.1.x
// configs keep their meaning. Anything else keeps the WireGuard pool exactly as
// before.
func stackFamily(stack string) (label string, masque bool) {
	switch stack {
	case "", "masque", "ipv6", "warp":
		return "masque", true
	default:
		return "wireguard", false
	}
}

// configFileExists reports whether the config file is present. It only feeds the
// startup diagnostic; read errors are already handled by loadConfig.
func configFileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// describeConfigSource renders the startup line that tells the operator whether
// the effective values came from a file or from the built-in defaults.
func describeConfigSource(path string, exists bool) string {
	if exists {
		return "config file: " + path
	}
	return "config file: none at " + path + "; using built-in defaults"
}

// formatConfig renders the effective configuration as JSON for -print-config.
func formatConfig(cfg *Config) ([]byte, error) {
	return json.MarshalIndent(cfg, "", "  ")
}

func healthHandler(pool WGPoolStatuser, stackLabel string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		status := pool.Status()
		status["ok"] = true
		status["service"] = "warp-minimal"
		// El pool WG reporta su stack fijo; el MASQUE no lo incluye.
		// Se reporta el tipo que construyó main para que el diagnóstico
		// refleje la realidad.
		status["stack"] = stackLabel
		// Identidad del build: sin esto no se puede distinguir "corre lo
		// instalado" de "corre algo de hace tres horas en memoria". Los valores
		// vienen del linker (-X main.buildCommit / main.buildAt) y por default
		// son "unknown", nunca "".
		status["build"] = map[string]string{
			"commit":   buildCommit,
			"built_at": buildAt,
		}
		// Capacidad declarada, nunca descubierta. El plano de control no puede
		// sondear /exits: contra un build sin la ruta el sondeo cae en el proxy,
		// el pool culpa a una exit y esa exit queda 30m en cooldown. Por eso se
		// anuncia acá, donde leerla es gratis.
		//
		// AUSENTE cuando no hay soporte, jamás `false` explícito: la ausencia es
		// lo que impide que un binario viejo mienta sobre sus capacidades.
		//
		// `exits` queda en el booleano exacto `true`: el relay actual lee
		// true/ausencia, y reemplazarlo por un objeto apagaría su routing
		// preferido. Los verbos nuevos van en la clave hermana exit_control.
		caps := map[string]any{}
		if _, ok := pool.(exitFacts); ok {
			caps["exits"] = true
		}
		if h, ok := pool.(interface{ TracksExitHistory() bool }); ok && h.TracksExitHistory() {
			caps["exits_history"] = true
		}
		ctrl := map[string]any{}
		if _, ok := pool.(swappable); ok {
			ctrl["swap_modes"] = []string{warp.SwapModeMakeBeforeBreak, warp.SwapModeDrainThenEnroll}
		}
		if v, ok := pool.(interface{ VerifiesSwapCandidate() bool }); ok && v.VerifiesSwapCandidate() {
			ctrl["swap_verified"] = true
		}
		if _, ok := pool.(manageable); ok {
			ctrl["add"] = true
			ctrl["remove"] = true
		}
		if sc, ok := pool.(interface{ SupportsStandby() bool }); ok && sc.SupportsStandby() {
			ctrl["standby"] = true
		}
		if _, ok := pool.(rekeyable); ok {
			ctrl["rekey"] = true
			if rs, ok := pool.(rekeyStatuser); ok {
				state, at := rs.RekeyStatus()
				ctrl["rekey_state"] = state
				ctrl["rekey_at"] = at
			}
		}
		if len(ctrl) > 0 {
			caps["exit_control"] = ctrl
		}
		if len(caps) > 0 {
			status["capabilities"] = caps
		}
		json.NewEncoder(w).Encode(status)
	}
}

// recycleHandler re-enrolls the pool so every exit gets a fresh WARP egress
// IP (the bridge calls this after persistent upstream 429s via warp).
// Always async and idempotent: POST answers 202 both for the call that starts
// the cycle and for any call that arrives while one is running, so repeated
// callers never duplicate enrollment work.
//
// `recycling` is NOT written here. It already rides in the pool snapshot, taken
// from p.recycling under Pool.mu, so the field is evidence instead of decoration:
// true only while a cycle really is in flight. `started` is the companion fact —
// true only for the call that started it — so a caller can tell "I started it"
// from "one was already running" without inferring it from a constant.
func recycleHandler(pool WGPoolStatuser) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed; use POST", http.StatusMethodNotAllowed)
			return
		}
		started, status := pool.RecycleAll()
		log.Printf("recycle requested: started=%v", started)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		if _, ok := status["recycling"]; !ok {
			// Pools with no real recycling flag (the WireGuard snapshot) still owe
			// this field: the relay reads it, and an absent key is neither true nor
			// false. started is the closest truth available and never invents a
			// rotation that did not begin.
			status["recycling"] = started
		}
		status["ok"] = started
		status["started"] = started
		json.NewEncoder(w).Encode(status)
	}
}

// swappable es la capacidad opcional de rotar UNA sola salida. Solo *warp.Pool
// la tiene: el pool WireGuard no la implementa y /swap responde 501 ahí.
type swappable interface {
	Swap(targetID, mode string) (started bool, status map[string]any, reason string)
}

// manageable es la capacidad opcional de alta/baja dinámica de salidas
// (POST /exits, DELETE /exit/<id>). ausente = legacy para esos verbos.
type manageable interface {
	AddExits(count int) (requested, desired int, reason string)
	RemoveExit(id string, drain bool) (desired int, reason string)
}

// swapHandler rotates exactly one egress exit. The relay uses it after an
// upstream 429 to move traffic onto the other exit without cutting the streams
// in flight — which /recycle cannot avoid — and burning one enrollment instead
// of one per exit.
//
// Async and idempotent: 202 for the call that starts the swap and for any call
// that arrives while it is in flight. The optional body {"exit":"warp-..."}
// selects the target; an empty body picks the exit carrying the most streams.
// 409 means the swap would leave the pool with no usable exit.
func swapHandler(pool appPool) http.HandlerFunc {
	sw, ok := pool.(swappable)
	if !ok {
		return func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "per-exit swap is not supported by this stack", http.StatusNotImplemented)
		}
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed; use POST", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Exit string `json:"exit"`
			Mode string `json:"mode"`
		}
		if r.Body != nil {
			// Empty body is valid: pick the busiest exit and the default mode.
			_ = json.NewDecoder(r.Body).Decode(&req)
		}
		started, status, reason := sw.Swap(req.Exit, req.Mode)
		w.Header().Set("Content-Type", "application/json")
		switch reason {
		case "unknown_exit":
			w.WriteHeader(http.StatusNotFound)
			status["ok"] = false
			status["error"] = reason
		case "invalid_mode":
			w.WriteHeader(http.StatusBadRequest)
			status["ok"] = false
			status["error"] = reason
		case "no_standby", "swap_in_progress":
			w.WriteHeader(http.StatusConflict)
			status["ok"] = false
			status["error"] = reason
		default:
			w.WriteHeader(http.StatusAccepted)
			status["ok"] = started
			status["swapping"] = true
		}
		log.Printf("swap requested: started=%v reason=%q", started, reason)
		json.NewEncoder(w).Encode(status)
	}
}

// rekeyable es la capacidad opcional de rotar la clave de dispositivo de una
// exit sobre su registro Cloudflare existente (PATCH /reg/<id>), sin enrollment
// nuevo: conserva el exit id y la IP de egreso. Sólo *warp.Pool la expone.
type rekeyable interface {
	Rekey(id string) (started bool, desired int, reason string)
}

// rekeyStatuser publica el estado del último rekey para capabilities.exit_control.
type rekeyStatuser interface {
	RekeyStatus() (state string, at int64)
}

// rekeyHandler rota la clave de dispositivo de UNA exit sin enrollment nuevo.
// 202 {"rekeying":true,"exit":"<id>","desired":<n>} tanto para el pedido que
// arranca la operación como para un duplicado in-flight (sin duplicar trabajo).
// Exit desconocido: 404 en texto plano, igual que /exit/<id>. Nunca 407: la ruta
// se rutea en el mux antes del proxy catch-all y no exige Proxy-Authorization.
func rekeyHandler(pool appPool) http.HandlerFunc {
	rk, ok := pool.(rekeyable)
	if !ok {
		return func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "rekey is not supported by this stack", http.StatusNotImplemented)
		}
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed; use POST", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Exit string `json:"exit"`
		}
		if r.Body != nil {
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
				writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid_body"})
				return
			}
		}
		if strings.TrimSpace(req.Exit) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "missing_exit"})
			return
		}
		started, desired, reason := rk.Rekey(req.Exit)
		switch reason {
		case "":
		case "unknown_exit":
			http.NotFound(w, r)
			return
		case "op_in_progress", "no_standby":
			writeJSON(w, http.StatusConflict, map[string]any{"ok": false, "error": reason})
			return
		default:
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": reason})
			return
		}
		log.Printf("rekey requested: exit=%s started=%v desired=%d", req.Exit, started, desired)
		writeJSON(w, http.StatusAccepted, map[string]any{
			"rekeying": true,
			"exit":     req.Exit,
			"desired":  desired,
		})
	}
}

// WGPoolStatuser es la interfaz que expone wgPool: Status y RecycleAll.
// *warp.Pool la satisface también (Status + RecycleAll).
type WGPoolStatuser interface {
	Status() map[string]any
	RecycleAll() (started bool, status map[string]any)
}

// appPool es lo que main necesita del pool activo: los handlers de
// /health y /recycle más Close para el defer de salida.
type appPool interface {
	WGPoolStatuser
	Close()
}

// newHandler arma el router del servidor: hechos por exit, health, verbos del
// pool y el proxy al final. CONNECT no lo rutea ServeMux, así que se desvía
// antes.
func newHandler(cfg Config, pool appPool, proxy http.HandlerFunc, stackLabel string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc(cfg.HealthPath, healthHandler(pool, stackLabel))
	mux.HandleFunc("/recycle", recycleHandler(pool))
	mux.HandleFunc("/swap", swapHandler(pool))
	mux.HandleFunc("/rekey", rekeyHandler(pool))
	mux.HandleFunc("/exits", exitsHandler(pool))
	mux.HandleFunc("/exit/", exitHandler(pool))
	// El proxy queda como catch-all INTACTO. Se evaluó devolver 404 a pedidos en
	// origin-form para que el plano de control distinguiera "ruta ausente" de
	// "proxy roto", pero eso cambia el comportamiento del camino que hoy lleva
	// todo el tráfico real. Un endpoint nuevo (/exits, /exit/<id>) se detecta por
	// 200 JSON, no por el 404 de una ruta inexistente: no vale arriesgar el proxy
	// en producción por una comodidad de sondeo.
	mux.HandleFunc("/", proxy)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect {
			proxy(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// exitFacts es la capacidad opcional de reportar hechos por exit. Sólo el pool
// MASQUE la expone; el de WireGuard responde 404, que es cómo el plano de
// control detecta que este binario no soporta el endpoint.
type exitFacts interface {
	ExitFacts(ctx context.Context) []warp.ExitFact
	ExitFact(ctx context.Context, id string) (warp.ExitFact, bool)
}

// exitFactsSerial es la capacidad opcional de observación selectiva
// (/exits?observe=fifo&ids=...). Es opcional a propósito: un pool que no la
// expone sigue anunciando /exits, y la selección cae en la observación por
// defecto en vez de fallar.
type exitFactsSerial interface {
	ExitFactsSelect(ctx context.Context, sel warp.FactSelection) []warp.ExitFact
}

// factSelection arma la selección que pidió el consumidor: qué exits (ids, en su
// orden) y cómo (observe=fifo o paralelo). Silencioso por contrato, como el resto
// del endpoint: ids desconocidos se ignoran y valores raros caen en el default.
func factSelection(r *http.Request) warp.FactSelection {
	q := r.URL.Query()
	var ids []string
	for _, raw := range strings.Split(q.Get("ids"), ",") {
		if id := strings.TrimSpace(raw); id != "" {
			ids = append(ids, id)
		}
	}
	return warp.FactSelection{
		IDs:    ids,
		Serial: strings.EqualFold(strings.TrimSpace(q.Get("observe")), "fifo"),
	}
}

// factObserverTimeout acota la observación de IP de todas las exits. Las exits
// se observan en paralelo (cada una serializa su propio trace con obsMu), así
// que el peor caso es UN traceTimeout, no uno por exit: el valor no depende de
// pool_size y no hay que subirlo al subir el pool. El margen cubre el fan-out.
const factObserverTimeout = 15 * time.Second

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// factObserverTimeoutFIFO es el techo del modo FIFO (?observe=fifo), donde las
// exits se observan en serie: cuesta hasta un traceTimeout por exit, así que el
// techo sí depende de pool_size. Cubre hasta seis exits a 10s cada uno. El modo
// por defecto (paralelo) no depende del tamaño del pool.
const factObserverTimeoutFIFO = 60 * time.Second

// factObserveFIFO dice si el consumidor pidió el modo FIFO. Silencioso por
// contrato, como el resto del endpoint: sólo el valor exacto "fifo" cambia el
// modo, cualquier otra cosa (o nada) cae en paralelo.
func factObserveFIFO(r *http.Request) bool {
	return strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("observe")), "fifo")
}
func exitsHandler(pool appPool) http.HandlerFunc {
	facts, factsOK := pool.(exitFacts)
	_, manageOK := pool.(manageable)
	if !factsOK && !manageOK {
		return func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) }
	}
	return func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			if !factsOK {
				// Un pool sin hechos observables (WireGuard) no publica /exits GET,
				// pero sí acepta altas por POST.
				http.NotFound(w, r)
				return
			}
			fifo := factObserveFIFO(r)
			timeout := factObserverTimeout
			if fifo {
				timeout = factObserverTimeoutFIFO
			}
			ctx, cancel := context.WithTimeout(r.Context(), timeout)
			defer cancel()
			if sel, ok := pool.(exitFactsSerial); ok {
				writeJSON(w, http.StatusOK, sel.ExitFactsSelect(ctx, factSelection(r)))
				return
			}
			writeJSON(w, http.StatusOK, facts.ExitFacts(ctx))
		case http.MethodPost:
			mg, ok := pool.(manageable)
			if !ok {
				writeJSON(w, http.StatusNotImplemented, map[string]any{"ok": false, "error": "not_implemented"})
				return
			}
			// Empty body is valid: count defaults to 1.
			count := 1
			if r.Body != nil {
				var req struct {
					Count *int `json:"count"`
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
					writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid_count"})
					return
				}
				if req.Count != nil {
					count = *req.Count
				}
			}
			requested, desired, reason := mg.AddExits(count)
			writeMemberResult(w, http.StatusAccepted, reason, map[string]any{
				"ok":        true,
				"requested": requested,
				"desired":   desired,
			})
		default:
			http.Error(w, "method not allowed; use GET or POST", http.StatusMethodNotAllowed)
		}
	}
}

// writeMemberResult responde el contrato de alta/baja: 202 con el cuerpo dado
// cuando la razón está vacía, o el código/reason correspondiente cuando no.
func writeMemberResult(w http.ResponseWriter, okCode int, reason string, body map[string]any) {
	if reason == "" {
		writeJSON(w, okCode, body)
		return
	}
	code := http.StatusInternalServerError
	switch reason {
	case "invalid_count":
		code = http.StatusBadRequest
	case "unknown_exit":
		code = http.StatusNotFound
	case "no_standby", "op_in_progress":
		code = http.StatusConflict
	case "state_write_failed":
		code = http.StatusInternalServerError
	default:
		code = http.StatusInternalServerError
	}
	writeJSON(w, code, map[string]any{"ok": false, "error": reason})
}

// exitHandler publica los hechos de UNA exit (GET) y la da de baja (DELETE).
// 404 si ese id no existe; ?drain=false corta solo los streams de esa salida.
func exitHandler(pool appPool) http.HandlerFunc {
	facts, factsOK := pool.(exitFacts)
	_, manageOK := pool.(manageable)
	if !factsOK && !manageOK {
		return func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) }
	}
	return func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet, http.MethodDelete:
		default:
			http.Error(w, "method not allowed; use GET or DELETE", http.StatusMethodNotAllowed)
			return
		}
		id := strings.TrimPrefix(r.URL.Path, "/exit/")
		// Un id con "/" o vacío no es una exit: 404 antes de tocar el pool.
		if id == "" || strings.Contains(id, "/") {
			http.NotFound(w, r)
			return
		}
		if r.Method == http.MethodDelete {
			mg, ok := pool.(manageable)
			if !ok {
				writeJSON(w, http.StatusNotImplemented, map[string]any{"ok": false, "error": "not_implemented"})
				return
			}
			// Drena por defecto; sólo el valor exacto "false" pide corte inmediato.
			drain := !strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("drain")), "false")
			desired, reason := mg.RemoveExit(id, drain)
			writeMemberResult(w, http.StatusAccepted, reason, map[string]any{
				"ok":      true,
				"removed": id,
				"desired": desired,
			})
			return
		}
		if !factsOK {
			http.NotFound(w, r)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), factObserverTimeout)
		defer cancel()
		fact, found := facts.ExitFact(ctx, id)
		if !found {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, http.StatusOK, fact)
	}
}
