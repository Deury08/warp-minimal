# warp-minimal

> **Minimal WARP egress proxy** — Rotating exits via **Cloudflare WARP MASQUE** (QUIC Connect-IP over UDP 443), zero GPL dependencies, pool with preload and auto-rotation so tunnels don't drop under real traffic.

[![Release](https://img.shields.io/github/v/release/Deury08/warp-minimal?label=latest)](https://github.com/Deury08/warp-minimal/releases/latest)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)
[![Go Version](https://img.shields.io/badge/Go-1.26+-00ADD8?logo=go)](go.mod)
[![Build](https://github.com/Deury08/warp-minimal/actions/workflows/release.yml/badge.svg)](https://github.com/Deury08/warp-minimal/actions)

**Idioma / Language:** [Español](README.es.md) | [English](README.md)

---

## What is it?

`warp-minimal` is a **minimal HTTP/HTTPS proxy** that routes outbound traffic through **Cloudflare WARP MASQUE tunnels** (userspace, no root, no TUN). Traffic exits via the pool's IPv6 egress and rotates to a fresh exit when the upstream responds **429 (rate limit)**.

It has **zero dependencies on any specific project** — use it with any HTTP client.

### Why MASQUE (UDP 443)?

MASQUE (QUIC Connect-IP) is the default egress: it is the same transport the
official 1.1.1.1 client uses, it survives networks where WireGuard handshakes
are killed by DPI (many residential ISPs selectively drop UDP 2408), and it
runs fully in userspace (quic-go + gVisor netstack — no root, no TUN). QUIC
path-MTU discovery (with initial packet size 1242 as floor) plus ICMP
Packet-Too-Big feedback into the netstack keep large uploads (64KB+) flowing.
The MASQUE pool enrolls every configured exit at start (the WireGuard pool
preloads half its size, minimum 1), rotates immediately on HTTP 429/403 or
socket errors, and self-heals: a dead tunnel fails its exit and
a replacement registers automatically, retrying with backoff (10s → 60s, 20
attempts) so a transient registration failure cannot leave the pool empty.

The userspace WireGuard stack (UDP 2408, 25s keepalive) remains available as
`"stack": "wireguard"` for networks where WG handshakes are not dropped.

---

## Features

| Feature | Detail |
|---------|--------|
| **MASQUE egress (QUIC / UDP 443)** | Register → ECDSA P-256 device enrollment → QUIC Connect-IP tunnel (quic-go + gVisor). WireGuard (UDP 2408) remains as `stack: "wireguard"` fallback |
| **Pool with preload** | MASQUE enrolls the whole pool at start (WireGuard preloads half, min 1). Acquisition takes the first healthy exit — exits are shared by concurrent flows, so `pool_size: 2` is one primary plus one warm standby |
| **Auto-rotation** | Immediate drop + background re-register on HTTP 429/403 or socket error |
| **Cooldown per egress block** | 30 min per /64 IPv6 or /32 IPv4 after a failure |
| **Idle keepalive** | 30s QUIC PING so the NAT mapping stays alive under traffic |
| **Large-upload flow control** | QUIC path-MTU discovery (1242B floor) + ICMP Packet-Too-Big feedback into the netstack — ≥64KB uploads no longer stall |
| **Self-healing pool** | Dead tunnels fail their exit and are auto-replaced; failed registrations retry with exponential backoff (10s → 60s, 20 attempts) instead of leaving the pool empty |
| **Userspace** | No root, no TUN, no `NET_ADMIN` — quic-go + gVisor netstack |
| **TLS fingerprint** | uTLS with Bun ClientHello (JA4 `t13d1713h1`) to pass fingerprint gates |
| **Health endpoint** | `GET /health` → JSON pool status plus `build: {commit, built_at}` and `capabilities.exits` |
| **Exit facts API** | `GET /exits` and `GET /exit/<id>` → one JSON object per exit: state, `served`, live streams, timestamps, the egress IP Cloudflare actually sees, and the last trace result. `GET /exits?ids=<id>,<id>` returns only those exits, in the order given; `GET /exits?observe=fifo` observes them one at a time instead of concurrently: same facts, one trace timeout each |
| **Exit preference** | `Proxy-Authorization: Basic base64("<exit-id>:")` pins a request to one exit; an unknown or unusable id falls back to normal acquisition instead of answering `407` |
| **License** | **MIT** (wireguard-go is MIT-like and compatible; only the WireGuard kernel module is GPLv2 and is NOT used) |

---

## How it works (`internal/warp/masque.go`)

1. **Register** — anonymous device against `api.cloudflareclient.com`
   (X25519 keys, `/v0a2158/reg`, Android UA). Captures `id` + `token`.
2. **Enroll MASQUE key** — PATCH `/reg/<id>` with an ECDSA P-256 public key
   (`key_type: secp256r1`, `tunnel_type: masque`) + Bearer token. The response
   yields the **real data endpoint** (`config.peers[0].endpoint` — e.g.
   `162.159.198.2`, the `:0` suffix is trimmed) and the FL assigned client
   addresses (`172.16.0.2` / an IPv6 /64).
3. **QUIC dial** — UDP 443 to that endpoint with client-cert auth using the
   enrolled key (self-signed cert, 24 h), `ConnectionIDLength: 20`
   (mandatory — otherwise the backend aborts with `PROTOCOL_VIOLATION`),
   H3 datagrams + deprecated `SETTINGS_H3_DATAGRAM_00 (0x276)`,
   `InitialPacketSize 1242` as the PMTUD floor, keepalive 30 s.
4. **CONNECT-IP** — Cloudflare's non-RFC variant: request protocol
   `cf-connect-ip`, authority `cloudflareaccess.com` (URI template), and —
   critically — an **explicitly empty `User-Agent` header** on the extended
   CONNECT (matching the official client).
5. **Raw IP over datagrams** — context ID `0` prefix (handled by
   `connect-ip-go` fork `Diniboy1123/connect-ip-go`).
6. **gVisor netstack** — the same userspace TCP/IP stack as before bridges
   packets in both directions. Inbound injection **requires**
   `PacketBufferOptions{ReserveHeaderBytes}` **and** payloads built with
   `buffer.NewViewWithData()` — a plain `NewView` + `copy` silently drops the
   chunk and the stack marks every packet `malformed` (covered by
   `inject_test.go` regression test).
7. **Pool rotation** — exit failures (dead QUIC session, dial errors) trip a
   one-shot `Tunnel.SetOnDead` hook → `Pool.Fail` → auto replacement with a
   fresh registration (intentional `Close()` never triggers it). A failing
   registration retries with backoff instead of abandoning the pool; `POST
   /recycle` forces an idempotent pool-wide recycle, and `POST /swap` rotates
   exactly one exit. `CONNECT` replies carry `X-Warp-Exit: <full id>` so a caller
   can tell which exit served a request and swap just that one.
8. **Per-exit swap** — `POST /swap` (body optional: `{"exit":"warp-<full id>",
   "mode":"make-before-break|drain-then-enroll"}`) rotates one exit without
   touching the others. The default mode is **make-before-break**: the target is
   marked `draining` (no new requests), its replacement is enrolled while the old
   exit still finishes its live streams (120s cap), and the old exit is retired
   only once those streams drain. If the replacement enrollment fails, the swap
   aborts and the old exit keeps serving untouched. `"mode":"drain-then-enroll"`
   keeps the previous sequence (drain the old exit, then re-enroll in place).
   Operations are per exit: two swaps on different exits run in parallel, and a
   second swap on the same exit answers `409
   {"ok":false,"error":"swap_in_progress"}`. Answers `202` (a swap is in
   flight), `409 {"ok":false,"error":"no_standby"}` when degrading the target
   would leave no usable exit, `404 {"ok":false,"error":"unknown_exit"}`, `400
   {"ok":false,"error":"invalid_mode"}`, `405` for non-POST. `/health` declares
   the supported modes under `capabilities.exit_control.swap_modes` while
   `capabilities.exits` stays the exact boolean `true`. `POST /recycle` fans out
   the same make-before-break swap over every exit, so each one enrolls its
   replacement while its live streams finish (120s cap) instead of cutting them
   immediately.
9. **Hot membership** — `POST /exits` (optional body `{"count": N}`, default 1)
   grows the desired membership and answers `202 {"ok":true,"requested":N,
   "desired":M}`; the new exits are enrolled asynchronously by the reconciler and
   appear in the status once up. `DELETE /exit/<id>` removes one exit, draining
   its live streams first (120s cap) unless `?drain=false`, which cuts only that
   exit's streams; answers `202 {"ok":true,"removed":"<id>","desired":M}`.
   Refusals: `404 unknown_exit`, `409 no_standby` (last usable exit / last desired
   seat), `409 op_in_progress` (the exit already carries a swap/recycle/remove),
   `500 state_write_failed` (membership persist failed, pool unchanged). Membership
   persists in `membership.json` next to the loaded config (override
   `membership_file`): only `{version, stack, desired, standby}`, no secrets,
   written atomically before memory changes. On startup a valid file's `desired`
   overrides `pool_size`; an absent or invalid file (wrong version, foreign stack,
   unknown field, desired outside `[1, 64]`) is logged once and ignored in favour
   of `pool_size`, and never blocks startup. Delete the file to fall back to the
   config. `/health` adds the additive keys `desired`, `starting` and the state
   `removing` (precedence `removing > draining > cooldown > starting > in_use >
   healthy`); `capabilities.exit_control` gains `add: true`, `remove: true` and
   `standby: true`. Reserves are published as `standby[]` in `/health`.
10. **Hot standby** — with `standby: N` (default `0`, opt-in) the pool keeps `N`
   enrolled, healthy reserves out of `exits[]`, never handed new traffic and not
   counted in `desired`. A reserve is promoted into an open seat (a make-before-break
   swap or an add) under the lock with no enrollment on the critical path, so
   usable capacity never drops below `desired`; the reconciler then replenishes
   the reserve in the background. A dead reserve is dropped from the set and
   replaced by a fresh one without touching the membership.
11. **WireGuard parity** — the WireGuard pool serves the same hot verbs with the
   same contract and reasons: `exitWG` counts live streams (`Acquire` increments,
   `Release` decrements) and `/swap` (both modes), `POST /exits` and
   `DELETE /exit/<id>` work on it, with `desired` persisted in the same
   `membership.json` (stack-scoped) and `draining`/`removing` behavior matching.
   WireGuard has no observable exit facts, so `GET /exits` and `GET /exit/<id>`
   stay 404 and `capabilities.exits` stays absent; `capabilities.exit_control`
   declares `add`, `remove` and `swap_modes`. `standby` is not supported on
   WireGuard: a non-zero value is ignored with one log line.

## Quick Start

### Build from source
```bash
# Requires Go 1.26+
git clone https://github.com/Deury08/warp-minimal.git
cd warp-minimal
go build -ldflags="-s -w" -o warp-minimal ./cmd/warp-minimal
./warp-minimal                      # built-in defaults: MASQUE, IPv6-only, pool 2, :8789
```

> **No config file needed.** Those defaults are the working configuration. If you do
> need to change something — a different port, more exits, a WireGuard network, a log
> path — create a `config.json` next to the binary: start from
> [`config.example.json`](config.example.json) and edit only the fields you care
> about. Every field you leave out keeps its default, so a one-line file is valid.
> See **Configuration** below for the field table and the override rules.

### Verify the egress (IPv6-only)
```bash
curl -x http://127.0.0.1:8789 https://cloudflare.com/cdn-cgi/trace
# ip=2a09:bac5:xxxx:xxxx::xxxx   ← Cloudflare WARP IPv6 (never 104.28.x.x)
# warp=on                        ← egress goes through the WARP tunnel ✅
```

> **IPv6-only guarantee:** with `stack: "ipv6"` the proxy rejects IPv4 addresses and never falls back to IPv4. If a domain has no AAAA record, the connection is refused rather than silently exiting through the shared WARP IPv4 range.

```bash
curl -x http://127.0.0.1:8789 https://www.google.com -o /dev/null -w "%{http_code}\n"
# 200
```

---

## Configuration (`config.json` — optional)

The binary ships with working defaults. **No config file is required**: with no
`config.json` next to it, `warp-minimal` starts with the values below.

```json
{
  "listen": "127.0.0.1:8789",
  "pool_size": 2,
  "stack": "ipv6",
  "health_path": "/health"
}
```

| Field | Default | Description |
|-------|---------|-------------|
| `listen` | `127.0.0.1:8789` | HTTP proxy listen address |
| `pool_size` | `2` | Concurrent WARP exits. MASQUE enrolls every exit at start, so this is also the startup enrollment count; `2` is one primary plus one warm standby |
| `stack` | `ipv6` | Egress stack. `masque` / `ipv6` / `warp` all select the MASQUE (QUIC) pool — equivalent today, with `ipv6` kept for v0.1.x configs and for its IPv6-only guarantee (rejects IPv4, no fallback, exits only through dedicated IPv6 addresses). `wireguard` selects the userspace WG tunnel (UDP 2408) as an explicit opt-in |
| `health_path` | `/health` | Health endpoint path. Must start with `/` |
| `log_path` | *(next to the binary)* | Where log lines are mirrored (`warp-minimal.log` beside the executable by default). Use an absolute path when the install directory is not writable |
| `dns` | *(platform resolver)* | Literal `host:port` of the DNS server every outbound lookup must use: registration, MASQUE enrollment, and every `CONNECT` target. It exists because a `CGO_ENABLED=0` build (every published release) resolves through `/etc/resolv.conf`, which some hosts do not have. Empty keeps the system resolver, i.e. today's behaviour; the `-dns` flag overrides this key |
| `membership_file` | *(next to the config)* | Path of the membership state file (`membership.json` in the config's directory by default). A valid file's `desired` overrides `pool_size` at startup; delete it to go back to the config |
| `standby` | `0` | Enrolled hot reserves kept out of traffic (`standby[]` in `/health`, not in `exits[]` or `desired`). Promoted into an open seat with no enrollment on the critical path; `0` disables them |

> **Host without `/etc/resolv.conf`?** (Android/Termux, minimal containers) A
> `CGO_ENABLED=0` build resolves through `/etc/resolv.conf` and fails at
> registration with `dial tcp: lookup api.cloudflareclient.com ... connection
> refused` — the tunnel never comes up. Set `dns` to a literal `host:port` (or
> pass `-dns`) and every outbound lookup goes to that server instead, with no
> cgo and no NDK. There is **no Android release asset**: on Android, build from
> source; a `linux_arm64` asset is Linux, not Android.

### Overriding values

To create your own `config.json` (optional): copy `config.example.json` next to the
binary and keep only the fields you want to change. Restart the process afterwards.

The file is an **override**, not a requirement:

- A field you omit keeps its default, so a one-line file is valid: `{"pool_size": 4}`.
- Setting a field to its zero value (`""`, `0`) also falls back to the default.
- A wrong type is a hard error at startup (`json: cannot unmarshal ...`), while an
  **unknown key is silently ignored** — print the effective config instead of
  hand-typing field names to avoid that trap.
- The file is read **once at startup**; restart to apply changes. Only one process
  can hold `listen`.

```bash
./warp-minimal -print-config        # effective config as JSON (defaults, or defaults + file)
./warp-minimal -config my.json      # override from a file
./warp-minimal -dns 1.1.1.1:53      # every outbound lookup goes to this DNS server
./warp-minimal -version             # warp-minimal v0.6.0 (<short commit>)
```

Copy [`config.example.json`](config.example.json) as a starting point. The startup
log always states which source won: `config: config file: <path>`, or
`config: config file: none at <path>; using built-in defaults`.

---

## Usage (Any HTTP Client)

```bash
# cURL
curl -x http://127.0.0.1:8789 https://httpbin.org/ip
# {"origin": "2a09:bac5:xxxx:xxxx::xxxx"}  ← Cloudflare WARP IPv6

# wget
wget -e use_proxy=yes -e https_proxy=http://127.0.0.1:8789 https://example.com

# Python
requests.get("https://api.example.com", proxies={"https": "http://127.0.0.1:8789"})

# Node.js
fetch("https://api.example.com", { dispatcher: new ProxyAgent("http://127.0.0.1:8789") })
```

### Pinning a request to one exit

The proxy credential selects the exit: the exit id travels as the **Basic
username**, and the password is **ignored** — there is no authentication here.

```bash
# Proxy-Authorization: Basic base64("warp-18e5118a93b5c804:")
curl -x http://127.0.0.1:8789 -U 'warp-18e5118a93b5c804:' https://httpbin.org/ip
```

- It has to be a **proxy** header, not a normal request header: on `CONNECT` the
  proxy only sees the tunnel request, and the real request's headers travel
  encrypted inside the TLS it blindly forwards, so a custom header from your app
  never reaches it.
- The exact form is `Proxy-Authorization: Basic base64("<exit-id>:")` — id,
  colon, nothing after it. `-U '<id>:'` in cURL produces exactly that.
- It works for plain-HTTP forwarding as well as `CONNECT`, and the header is
  hop-by-hop, so it is stripped before the request reaches the target.
- **There is no `407` fallback.** An unknown id, an id that is `draining` or in
  `cooldown`, or a stack without preference support is served by normal pool
  acquisition — silently, never with `407 Proxy Authentication Required`. Treat
  it as a preference, not a guarantee, and read `X-Warp-Exit` on the `CONNECT`
  reply (or `served` on `/exits`) to learn which exit actually served you.

---

## Health Check

```bash
curl http://127.0.0.1:8789/health
```

```json
{
  "ok": true,
  "service": "warp-minimal",
  "stack": "masque",
  "pool_size": 2,
  "active": 2,
  "healthy": 2,
  "cooling_down": 0,
  "recycling": false,
  "build": { "commit": "9a09039", "built_at": "2026-11-14T02:35:54Z" },
  "capabilities": { "exits": true },
  "exits": [
    "warp-18e5118a93b5c804 (in_use, served=7, streams=2)",
    "warp-18e5118b232db280 (healthy, served=0, streams=0)"
  ]
}
```

Each entry has a fixed shape, `<full id> (<state>, served=N, streams=N)`, with
no optional fields. The states are `starting`, `healthy`, `in_use`, `draining`,
`removing`, `cooldown`, with precedence `removing > draining > cooldown >
starting > in_use > healthy`; `draining` outranks `cooldown`, so an exit being
swapped stays visible even if its tunnel dies mid-swap. `/health` also carries
the additive keys `desired` (wanted membership), `starting` (enrollments in
flight) and `standby` (the hot reserves, same entry shape).

> Exit ids are full-length: two enrollments made seconds apart share their
> leading hex digits, so a truncated prefix cannot tell a rotation from no
> change. Compare the whole id when you need to confirm a fresh egress.

`served` counts **tunnels**, not requests: a client reuses one `CONNECT` for
many requests, so three fetches over the same connection increment it once. It
exists for callers whose runtime hides the `CONNECT` reply and cannot read
`X-Warp-Exit`; they attribute a failure by taking a snapshot before and after
the request and looking at which exit moved. One increment is not proof by
itself — an unrelated concurrent tunnel moves the same counter — so trust the
diff only for an exit whose state and tunnel are still valid.

### `capabilities.exits` — declared, never discovered

`/health` advertises the optional surfaces this binary can serve:

```json
"capabilities": {
  "exits": true,
  "exits_history": true,
  "exit_control": {
    "add": true,
    "remove": true,
    "swap_modes": ["make-before-break", "drain-then-enroll"],
    "standby": true,
    "swap_verified": true,
    "rekey": true,
    "rekey_state": "idle",
    "rekey_at": 0
  }
}
```

The `exit_control` object is the sibling key for the new verbs (`add`,
`remove`, `swap_modes`, `standby`, `swap_verified`). `capabilities.exits`
stays the exact boolean `true` — current relays read `true` or absence, and an
object there would turn their preferred routing off. `exits_history` declares the
top-level `last_rotation` fact in `/health`. `exit_control` absent means
legacy: consumers must not call add/remove against such a build.

The key is **absent**, not `false`, when the running build cannot serve
`/exits` (the userspace WireGuard pool does not implement per-exit facts). The
absence is the point: a build that only knew the old surface cannot lie about
what it supports.

Detect it with one read, never by probing the endpoint:

```bash
curl -s http://127.0.0.1:8789/health | jq -e '.capabilities.exits == true'
```

> **Do not probe `/exits` to find out.** A request for a route this binary does
> not have falls into the proxy catch-all, the pool blames whichever exit
> carried it, and that exit sits out a 30-minute cooldown. `/health` answers the
> same question for free.

### `build` — which binary is answering

```json
"build": { "commit": "9a09039", "built_at": "2026-11-14T02:35:54Z" }
```

| Field | Meaning |
|-------|---------|
| `commit` | Short git SHA the binary was built from |
| `built_at` | Build timestamp, RFC3339 UTC |

Both are injected at link time with `-ldflags -X` (`main.buildCommit`,
`main.buildAt`) and both default to the literal **`unknown`** — never `""` —
when the binary was not stamped, so a self-built or locally-`go run` binary is
readable as "nobody injected this" instead of looking broken. `-version` prints
the tag together with the same commit.

Exact reproducible build command (this is what the release workflow runs):

```bash
go build -trimpath \
  -ldflags="-s -w -X main.buildCommit=$(git rev-parse --short HEAD) -X main.buildAt=$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
  -o warp-minimal ./cmd/warp-minimal
```

---

## Exit facts API

`GET /exits` returns a JSON array of exit facts; `GET /exit/<id>` returns the
same object for a single exit (`404` if the pool has no such id). Both are
read-only with respect to the pool: asking for facts never enrols, rotates or
promotes an exit.

```bash
curl http://127.0.0.1:8789/exits
curl http://127.0.0.1:8789/exit/warp-18e5118a93b5c804
```

```json
[
  {
    "id": "warp-18e5118a93b5c804",
    "state": "in_use",
    "served": 7,
    "streams": 1,
    "created_at": 1786001204,
    "cooldown_until": 0,
    "in_use_since": 1786004812,
    "ip": "2a09:bac5:c4d2:1f3a::7b2",
    "family": "v6",
    "observed_at": 1786004901,
    "trace": { "ok": true, "at": 1786004901 }
  },
  {
    "id": "warp-18e5118b232db280",
    "state": "healthy",
    "served": 0,
    "streams": 0,
    "created_at": 1786001210,
    "cooldown_until": 0,
    "in_use_since": 0,
    "trace": {
      "ok": false,
      "error": "trace: request [2606:4700:4700::1111]:443: context deadline exceeded",
      "at": 1786004880
    }
  }
]
```

| Field | Meaning |
|-------|---------|
| `id` | Full exit id, shaped `warp-<hex>` |
| `state` | Exactly one of `healthy`, `in_use`, `draining`, `removing`, `cooldown`, `starting` (see below) |
| `served` | `CONNECT` tunnels this exit established. Monotonic per exit and never reset — a recycle replaces the exits, so a fresh exit starts its own count at `0` |
| `streams` | TCP flows in flight through this exit right now (exits are shared, so any number can ride one) |
| `created_at` | When the exit was created, epoch seconds |
| `enrolled_at` | When the enrollment (register + tunnel) completed, epoch seconds — omitted when unset |
| `error_class` | Classifies why a non-healthy exit is failing: `""` while healthy, otherwise `rate_limited`, `parse_1015`, `local_tls`, `local_proxy`, `network` or `unknown` |
| `retry_after_seconds` | Seconds to wait before retrying from Cloudflare's numeric `Retry-After` — **omitted unless** `error_class` is `rate_limited` or `parse_1015` and a numeric window was provided |
| `cooldown_until` | Epoch seconds when the cooldown lifts; `0` = not cooling down |
| `in_use_since` | Epoch seconds of the current acquisition; `0` = nothing in flight |
| `ip` | Egress address Cloudflare sees for this tunnel — **omitted when unknown** |
| `family` | `v4` or `v6`, derived from `ip` — **omitted when unknown** |
| `observed_at` | Epoch seconds when that `ip` was observed — **omitted when unknown** |
| `trace` | Result of the last egress-trace attempt — **absent when never attempted** |

Rules a consumer must code against:

- **Timestamps are epoch SECONDS, and `0` means "not applicable", never 1970.**
  Compare `cooldown_until` against your own clock; a `0` is "no cooldown", not
  "cooling since the epoch". The zero convention is what lets you tell "never"
  from "56 years ago".
- **`ip`, `family` and `observed_at` are omitted when unknown.** A live exit
  whose trace failed and which has no cached observation still reports its
  state, counters and timestamps; the address fields are simply absent. Treat
  "missing" as "no answer yet", not as an error and not as an empty string.
- **`healthy` means ELIGIBLE, not reachable.** It says the pool would hand this
  exit to the next request — tunnel up, not draining, not cooling down. An
  eligible exit that is already carrying flows reports `in_use` instead; both
  describe eligibility, neither is a reachability probe: traffic through a
  `healthy` exit can still fail upstream.
- `state` is exactly one of `healthy`, `in_use`, `draining`, `removing`,
  `cooldown`, `starting`, with precedence `removing > draining > cooldown >
  starting > in_use > healthy`. `draining` outranks `cooldown`, so an exit being
  swapped stays visible as `draining` even if its tunnel dies mid-swap.
- **`/exit/<id>` for an unknown id answers `404` with a plain-text body,
  `404 page not found`.** Read the status code, not the body: a body-shaped
  check will misread a missing route as success.
- **Methods**: `/exits` accepts `GET` (facts) and `POST` (add exits); `/exit/<id>`
  accepts `GET` (facts) and `DELETE` (remove). Any other method answers `405`;
  `POST /exits` and `DELETE /exit/<id>` answer `501` on a pool without the
  membership verbs (`capabilities.exit_control.add` / `.remove` absent).
- **A stack without this capability answers `404`, not `500`**, for both routes
  and for every method — check `capabilities.exits` in `/health` rather than
  interpreting the 404.

### `trace` — why an exit has no IP

`trace` publishes the last egress-trace attempt (`GET https://1.1.1.1/cdn-cgi/trace`
through the exit's own tunnel, whose `ip=` line is the only honest source of the
real egress address).

| Field | Meaning |
|-------|---------|
| `ok` | `true` when that attempt succeeded |
| `error` | Failure message of the last attempt — omitted when `ok` is `true` |
| `at` | Epoch seconds of that attempt |

`ip`, `family`, `observed_at` and `trace` all come from the same per-exit
observation, refreshed at most once every **45 seconds**: the first facts read
after the cache goes stale runs one trace through that exit (10s per attempt,
all exits under a 30s budget), and every read in between is answered from the
cache without a handshake. A facts poll is therefore cheap, but not free, and
`trace` always describes the same attempt as `ip`.

- **A failed trace keeps serving the last cached IP alongside the error.** If a
  previous success is cached, `ip`, `family` and `observed_at` stay populated
  while `trace.ok` is `false` with the reason — a stale address is actionable, a
  hole is not. Only when there is no cached observation at all do the address
  fields disappear.
- **A successful trace clears the previous error**: `trace.ok` describes the
  last attempt, not the worst one ever seen.
- **Absence of `trace` means "never attempted"**, which is different from a
  failed attempt (`ok: false`) — the second one carries an `at`, the first one
  carries nothing.

### `POST /recycle`

Re-enrols the whole pool so every exit gets a fresh WARP egress address. It is a
concurrent fan-out of per-exit swap operations: every eligible exit gets its own
op, is marked `draining`, drains its live streams (120s cap) and is re-enrolled
on its own; an exit already carrying an op is skipped instead of duplicated.
Async and idempotent: it always answers **`202 Accepted`**, both for the call
that starts the cycle and for any call that arrives while one is running.

```json
{
  "pool_size": 2,
  "active": 2,
  "healthy": 2,
  "cooling_down": 0,
  "exits": ["warp-18e5118a93b5c804 (healthy, served=7, streams=0)"],
  "recycling": true,
  "ok": true,
  "started": true
}
```

- `recycling` is the pool's **real** flag, read from the pool snapshot, so it is
  `true` only while a cycle genuinely is in flight. It is no longer forced to
  `true` by the handler. On the WireGuard pool, which has no such flag of its
  own, it mirrors `started` instead of inventing a rotation that did not begin.
- `started` is `true` only for the call that actually started the cycle — it is
  how you tell "I started it" from "one was already running".
- `ok` **equals** `started`: a `202` with `ok: false` means the cycle was already
  in progress, not that the request failed.

---

## Troubleshooting

| Symptom | Cause | Fix |
|---------|-------|-----|
| Requests hang, `/health` shows exits but proxies dead | Old process with a zombie QUIC session still listening | `taskkill /F /IM warp-minimal.exe` and start again (auto-replace now also handles session death in-process) |
| `healthy: 0` at startup | UDP 443 to `162.159.198.2` blocked, or register/enroll failed | Check firewall; look for `enroll failed` in logs |
| `PROTOCOL_VIOLATION (remote)` on some connects | Transient backend behavior (seen when CID length not set) | Fixed by `ConnectionIDLength: 20`; occasional races still occur and pool retries |
| Handshakes never arrive, only WG | You are hitting the WireGuard path | MASQUE is the default; the WG path only runs if explicitly configured |

---

## Network Requirements

| Requirement | Detail |
|-------------|--------|
| **UDP 443 outbound** | To `162.159.198.2` (or the enroll-assigned endpoint) — plain QUIC, no special ports |
| **HTTPS outbound** | To `api.cloudflareclient.com` (registration + enrollment) |
| **No root / TUN** | 100% userspace (quic-go + gVisor) |

---

## Architecture

```
┌─────────────────────────────────────────────────────────────┐
│                    warp-minimal :8789                        │
│  ┌─────────────┐  ┌─────────────┐  ┌─────────────┐         │
│  │  Exit 1     │  │  Exit 2     │  │  Exit N     │  Pool   │
│  │  IPv6 /64   │  │  IPv6 /64   │  │  IPv6 /64   │  (2+)   │
│  │  MASQUE     │  │  MASQUE     │  │  MASQUE     │         │
│  │  gVisor     │  │  gVisor     │  │  gVisor     │         │
│  └──────┬──────┘  └──────┬──────┘  └──────┬──────┘         │
│         │                │                │                 │
│         └────────────────┼────────────────┘                 │
│                          ▼                                  │
│              ┌─────────────────────┐                        │
│              │   HTTP Proxy        │                        │
│              │   (uTLS Bun)        │                        │
│              └──────────┬──────────┘                        │
└─────────────────────────┼───────────────────────────────────┘
                          │ HTTP CONNECT / forward
                          ▼
┌─────────────────────────────────────────────────────────────┐
│          Cloudflare WARP MASQUE (QUIC / UDP 443)             │
│  • Anonymous device registration (X25519)                    │
│  • MASQUE key enrollment (ECDSA P-256, PATCH /reg/<id>)      │
│  • CONNECT-IP over HTTP/3 :protocol=cf-connect-ip            │
│  • Raw IPv4/IPv6 packets as QUIC datagrams (context ID 0)    │
└─────────────────────────────────────────────────────────────┘
```

---

## Protocol reference

The MASQUE implementation was clean-roomed from public observations and the
protocol notes of [`Diniboy1123/usque`](https://github.com/Diniboy1123/usque)
(MIT) and its `connect-ip-go` fork:

| Piece | Value |
|-------|-------|
| Enrollment API | `PATCH api.cloudflareclient.com/v0a*/reg/<id>` |
| Client key | ECDSA P-256, DER/base64, cert self-signed (24 h client auth) |
| UP | `162.159.198.2:443` (from `peers[0].endpoint`) |
| SNI | `consumer-masque.cloudflareclient.com`, ALPN `h3` |
| QUIC | CID length 20, datagrams + `0x276`, InitialPacketSize 1242 + PMTUD, keepalive 30 s |
| CONNECT | `:protocol: cf-connect-ip`, `:authority: cloudflareaccess.com`, UA `` (empty), CF-Client-Version `a-6.35-4471` |
| Framing | Raw IP packets as QUIC datagrams with 1-byte context ID `0` |

> **TODO (security):** the endpoint certificate is currently not pinned.
> The pinning key arrives PEM-encoded in `peers[0].public_key` at enrollment;
> wire it into `tls.Config.VerifyPeerCertificate` like usque does.

---

## Fingerprint scope

| Layer | Technique |
|-------|-----------|
| Client → target | uTLS Bun ClientHello (JA4 `t13d1713h1`) |
| Local → Cloudflare | Go TLS (not fingerprinted against real browsers by design — Cloudflare only checks that the client cert matches the enrolled key) |

---

## License

**MIT** — see [LICENSE](LICENSE).

**NOTICE**: attribution for:
- Cloudflare WARP MASQUE protocol (reverse-engineered from 1.1.1.1 client; clean-room)
- `github.com/Diniboy1123/connect-ip-go` (protocol notes + datagram framing; check NOTICE)
- `github.com/quic-go/quic-go` (MIT, pinned v0.60.0 for the fork's API)
- `golang.zx2c4.com/wireguard` (MIT)
- `gvisor.dev/gvisor` (Apache-2.0)
- `github.com/refraction-networking/utls` (MIT)

---

## Contributing

1. Fork → feature branch → PR
2. `go test ./...`    (`inject_test.go` covers the inbound transport regression)
3. `go vet ./...`
4. Conventional commits: `feat:`, `fix:`, `docs:`, etc.

---

## Changelog

### v0.6.0 (2027-01-01)
- **Device-key rotation (`POST /rekey`, `capabilities.exit_control.rekey === true`)**: body `{"exit":"<id>"}` PATCHes a fresh key over the exit's existing Cloudflare registration (no new enrollment) and swaps in a new tunnel for the same device, so the exit id and egress IP do not change. `202 {"rekeying":true,"exit":"<id>","desired":<n>}`; a duplicate in flight answers 202 without duplicating work; an unknown exit answers plain-text `404`; never `407`. `/exits` and `/exit/<id>` add `rekeying: true` while the rotation owns the exit, and `/health` adds `exit_control.rekey_state` (`idle|rekeying|done|failed`) with `rekey_at` (epoch seconds)
- **Verified swap (`capabilities.exit_control.swap_verified === true`)**: the default make-before-break swap verifies the replacement's egress through its own tunnel (fresh trace, cache cleared) before retiring the old exit. A candidate is rejected when its egress IP equals the replaced exit's (`same_ip`) or when the verification trace fails (`verify_failed`); the old exit keeps serving. `/health` adds top-level `last_rejected: {exit, ip, reason, at}`, exit facts add `enrolled_at` (epoch seconds), and the replacement's `observed_at` is posterior to the rotation request
- **Anycast tunnel profile**: WireGuard keepalive moved from 25 s to 15 s and both stacks pin MTU 1280, matching the anycast endpoint model; endpoint hosts and ports are unchanged and no dead-peer probe was added

- **Registration failure classes (`error_class` + `retry_after_seconds`)**: `/exits` and `/exit/<id>` classify why a non-healthy exit is failing into `"" | rate_limited | parse_1015 | local_tls | local_proxy | network | unknown` (`""` while healthy) and publish `retry_after_seconds` only for `rate_limited` or `parse_1015`, and only when Cloudflare sent a numeric `Retry-After` (the field is omitted, never `null`, otherwise). `local_tls`/`local_proxy`/`network` cover control-plane TLS, local proxy/bind/socket and transport failures; a failed replacement enrollment classifies the cooldown exit waiting for it, and a candidate that never entered the pool does not appear. A client-side destination resolution error (DNS, loopback, unspecified, client request) is a target error and never marks an exit failed nor sets `error_class`; `/rekey` never answers `407`
- **Rotation history (`capabilities.exits_history === true`)**: a completed verified rotation (swap, recycle, or a rekey of the same exit with `ip_before == ip_after`) publishes top-level `last_rotation: {ip_before, ip_after, retry_after, at, exit, exit_before}` in `/health`; `ip_before`/`ip_after` are `null` when the trace could not observe them, `retry_after` is `null` unless that rotation was rate limited by `rate_limited`/`parse_1015`, and `exit_before` is omitted when the exit id did not change; a rejected or failed swap never overwrites the last verified rotation
- `-version` reports `v0.6.0 (<short commit>)`

### v0.4.0 (2026-11-14)
- **`GET /exits` and `GET /exit/<id>`: the HTTP surface now publishes per-exit facts as JSON**, not only the `"<id> (<state>, served=N, streams=N)"` strings embedded in `/health`. Each fact carries `state`, `served`, `streams`, `created_at`, `cooldown_until`, `in_use_since`, the observed egress `ip`/`family`/`observed_at`, and the last `trace`. Timestamps are epoch SECONDS where `0` means "not applicable"; `ip`, `family` and `observed_at` are omitted when unknown; `/exit/<id>` answers `404` for an unknown id and `405` for a non-`GET`; a stack without the capability answers `404`, never `500`
- **`/health` declares `capabilities.exits`**: the capability is advertised where reading it is free, because probing `/exits` on a build that lacks the route falls into the proxy catch-all, the pool blames the exit that carried it, and that exit takes a 30-minute cooldown. The key is absent, not `false`, when unsupported
- **`/health` publishes the build identity**: `build: {commit, built_at}`, injected with `-ldflags -X main.buildCommit` / `-X main.buildAt` (defaults `unknown`, never `""`), so "runs what was installed" is distinguishable from "runs something from three hours ago in memory". `buildVersion` became a `var` for the same `-X` reason, and the exact reproducible build command is documented
- **Per-exit `trace: {ok, error, at}`**: the last egress-trace attempt is now published from the 45s cache instead of being dropped, so a control plane can see *why* an exit has no IP. A failed trace keeps serving the last cached IP next to the error; absence of `trace` means "never attempted", and a success clears the previous error
- **Exit preference via `Proxy-Authorization: Basic base64("<exit-id>:")`**: the id travels as the Basic username and the password is ignored. An unknown, draining or cooling id falls back to normal acquisition silently — the proxy never answers `407`
- **`POST /recycle` no longer lies about being in flight**: it published `recycling: true` unconditionally, even when nothing had started. It now republishes the pool's real `recycling` flag and adds `started`, with `ok == started`; `202` is unchanged so existing callers keep working
- **Origin-form requests now dial their `Host` header**: `proxyRequest` read only `r.URL.Host`, which is empty for origin-form (`GET /path` — what browsers, probes and misaimed health checks send), so the address became `:80`, the dial failed and the failure was charged to the exit: 30 minutes of cooldown plus a replacement, which with `pool_size: 1` is a total outage. Origin-form now falls back to `r.Host`, and a request with no authority at all answers `400` without touching the pool. A real dial failure against a well-formed target still marks the exit, so dead-exit detection is not silenced
- `-version` reports `v0.4.0 (<short commit>)`

### v0.5.1 (2026-12-26)
- **WireGuard pool parity**: stream counting on `exitWG` (`Acquire`/`Release`) and `Swap`/`AddExits`/`RemoveExit` with the same HTTP contract, reasons and `membership.json` persistence; `capabilities.exit_control` declares `add`/`remove`/`swap_modes` (no `exits` facts, no `standby` on WireGuard)
- **Hot standby reserves (`standby: N` in config, default `0`)**: the pool keeps `N` enrolled, healthy reserves out of `exits[]`, eligible for no traffic and outside `desired`; a swap or an add promotes a reserve under the lock with no enrollment on the critical path, so capacity never drops below `desired`, and the reconciler replenishes the reserve in the background. A dead reserve is dropped and replaced without touching the membership. `/health` publishes `standby[]` and `capabilities.exit_control.standby`
- **Hot membership (`POST /exits`, `DELETE /exit/<id>`)**: the pool keeps a desired membership that survives restarts (`membership.json`, atomic write before memory changes, strict validation, invalid/absent falls back to `pool_size` with one log line). Adds and removes are async like `/swap`, drain only the affected exit (or cut it with `?drain=false`) and never touch the others; refusals are `404 unknown_exit`, `409 no_standby`, `409 op_in_progress`, `500 state_write_failed`. `/health` adds `desired`, `starting`, the `removing` state, and `capabilities.exit_control.add/remove`
- **`POST /swap` defaults to make-before-break**: the replacement is enrolled before the old exit is retired, and the old exit is closed only after its live streams drain (120s cap). If the enrollment fails the swap aborts and the old exit keeps serving, so the pool never loses capacity to a failed swap. `"mode":"drain-then-enroll"` keeps the previous drain-first sequence, an unknown mode answers `400 {"ok":false,"error":"invalid_mode"}`, and `/recycle` fans out the same make-before-break swap across every exit
- **`/health` declares `capabilities.exit_control.swap_modes`**: `capabilities.exits` stays the exact boolean `true` (an object there would turn preferred routing off in current relays), and the new verbs are announced in the sibling `exit_control` key; absent means legacy
- **`POST /swap` rotates one exit instead of the whole pool**: the target exit is marked `draining` (no new requests), its live streams finish up to a 120s cap, and only that exit is re-enrolled. `/recycle` fans out the same per-exit swap across every exit, so each drains its own streams instead of cutting them immediately; a swap burns one enrollment instead of one per exit. `409 no_standby` when the swap would leave no usable exit, `404 unknown_exit` for an id the pool does not have
- **Per-exit operations run in parallel**: `/swap` and `/recycle` are recorded as one op per exit, so two swaps on different exits proceed concurrently; a second swap on the same exit answers `409 {"ok":false,"error":"swap_in_progress"}` and a recycle skips an exit already carrying an op instead of duplicating it
- `-version` reports `v0.5.1 (<short commit>)`

### v0.5.0 (2026-12-21)

- **`CONNECT` replies carry `X-Warp-Exit: <full exit id>`**: for HTTPS the proxy only tunnels ciphertext and can never read the upstream status, so the reply is the only place it can attribute a request to an exit. A caller that sees a rate limit can now rotate the exit that caused it
- **`/health` reports a `draining` exit** and stops counting it as healthy, since it is not available for new work
- **Pool bootstrap no longer gives up**: enrollment is owned by a single reconciler that retries forever with exponential backoff (10s → 60s cap, logging thinned after 5 attempts), driven by `pool_size`. Previously each slot retried 3 times and then stopped for the life of the process, which is how a `pool_size: 2` pool ended up serving on one exit until a restart
- **One goroutine fills the pool**, which also removes the positional append/overwrite race: two concurrent slots could append one exit and overwrite it with the other, leaving `active: 1` while `healthy` still reported 2
- **Pool counters are derived, never hand-adjusted**: `healthy` and `cooling_down` are recomputed from the exits themselves (`recountLocked`) and `Fail` is idempotent, so a double fail can no longer report a negative `healthy`
- **`/health` exit labels carry the full exit id**: the previous 8-character truncation made two enrollments created nanoseconds apart read `warp-18e` twice, so a rotation was indistinguishable from no change
- `internal/warp/pool_test.go` adds the first pool tests (fill, retry after transient enrollment failure, counter truthfulness, id distinctness) through an injectable `exitFactory`, so pool behavior is pinned without WARP enrollment or a listening port
- **`Acquire` no longer reads the pool slice unlocked**: the header was shared with the goroutine appending an exit, so a live request could see a torn slice (detected by `-race`); the scan now holds the pool mutex, and `p.mu` → `t.mu` is the only lock order in play
- **An enrollment that finishes after `Close()` is torn down** instead of being appended to a closed pool with nobody left to close its tunnel
- **A permanently unreplaceable exit releases its seat**: after the bounded replacement retries are exhausted the exit is dropped and its tunnel closed, so the fill reconciler owns that slot again — previously a dead exit stayed in cooldown, occupied one of the `pool_size` seats, and the pool served degraded until a manual `POST /recycle`

### v0.2.3 (2026-11-03)
- **Config is now optional and the defaults are the working configuration**: `stack` defaults to MASQUE (`ipv6`), so a binary with no `config.json` starts on QUIC/UDP 443 instead of the WireGuard stack that silent-fails on networks blocking UDP 2408 (`acquire failed ... 10s` while `/health` still answered `ok`)
- Defaults moved into one source of truth (`defaultConfig`) and applied by the loader, so a partial `config.json` overrides only the fields it sets and explicit zero values fall back instead of running degraded
- `-print-config` prints the effective configuration as JSON and exits
- Startup log states the config source (`config file: <path>` or `none at <path>; using built-in defaults`) and the effective values
- `config.json` renamed to `config.example.json` (reference only) with a drift test pinning it to the built-in defaults
- Docs corrected: `log_path` documented, pool acquisition described as first-healthy-exit (exits are shared; there is no round-robin), MASQUE enrols the whole pool at start while WireGuard preloads half
- `-version` reports `v0.2.3`

### v0.2.1 (2026-11-02)
- **Large MASQUE uploads fixed (≥64KB no longer stall ~15s)**: QUIC path-MTU discovery enabled (1242B floor instead of fixed Mickey-Mouse packets), ICMP Packet-Too-Big relayed into the gVisor netstack, keepalive 10s → 30s; quic-go pinned v0.60.0
- **Self-healing pools made robust**: failed exit replacements retry registration with exponential backoff (10s → 60s, 20 attempts) — a transient failure (e.g. DNS blip during re-registration) can no longer leave the pool empty until restart
- Stack switch hardened: `masque` / `ipv6` / `warp` all select the MASQUE pool (previously `stack: "ipv6"` silently fell back to WireGuard)
- Idempotent `POST /recycle` MASQUE pool recycle (matches the WG pool behavior)
- Verified end-to-end through pi-free-bridge: relay `lastEgress: warp`, `cdn-cgi/trace` exits from the WARP reserved range (`2a09:bac1:...`), 200KB/1MB uploads OK

### v0.1.1 (2026-10-31)
- **Egress switched to MASQUE (QUIC Connect-IP) by default** — WireGuard falls back only if explicitly configured
- Registration captured `id`+`token`; MASQUE enrollment (ECDSA P-256 key, PATCH)
- Live endpoint from enrollment response; UA/CID/H3 settings replicated from the official client
- gVisor inbound bridge fixed (`ReserveHeaderBytes` + `buffer.NewViewWithData`) with regression test
- Self-healing pool: dead MASQUE sessions auto-replace exits
- Verified live: `cdn-cgi/trace` → `warp=on`, Google 200 via proxy

### v0.1.0 (2026-10-29)
- Functional skeleton: pool, health, config, graceful shutdown
- Stubs ready for: Cloudflare registration, WireGuard tunnel, uTLS proxy
- Release workflow: 6 targets + checksums + registry.json
- MIT license + NOTICE

---

## Documentación en español

Consulta la guía completa en español: [README.es.md](README.es.md)

