# warp-minimal: adopción de ideas de LarpCode (lado proxy)

Feature: endurecer el proxy con lo exclusivo del warp del memo LarpCode y el
contrato acordado con la sesión del bridge (`pi-free-bridge`).
Rama: `feat/larpcode-warp-adoption` (desde `main` @ `f5f4693`).

## Specs

- **S1 — Rekey sin enrollment nuevo.** `POST /rekey` con body `{"exit":"<id>"}`
  rota la clave de dispositivo con PATCH sobre el registro Cloudflare existente
  (sin enrollment nuevo, vía `internal/warp/wg_registrar.go` / `masque.go`).
  Respuesta 202 `{"rekeying":true,"exit":"<id>","desired":<n>}`; un duplicado
  in-flight responde 202 sin duplicar trabajo; exit desconocido → 404 texto
  plano (igual que `/exit/<id>`); nunca 407. Capability aditiva
  `capabilities.exit_control.rekey === true` en `/health`. Estado de la
  operación aditivo: `rekeying: true` en la entrada de `/exits` y dentro de
  `exit_control` en `/health`: `rekey_state: idle|rekeying|done|failed` +
  `rekey_at` (epoch segundos). No cambia la IP de egreso ni el exit id.

- **S2 — Swap blue/green verificado (endurecimiento del make-before-break por
  defecto).** El swap make-before-break verifica el candidato (handshake +
  trace) antes de cortar el túnel vivo: si el enrolamiento o la verificación
  fallan, la salida vieja sigue sirviendo. Rechaza candidato con la misma IP de
  egreso que la salida reemplazada (`same_ip`), veredicto de salud de rotación;
  trace fallido del candidato → `verify_failed`. **Frontera agnóstica (L9):**
  el proxy no conoce cuota ni ledger; NO existe `avoid_prefixes` ni
  `avoided_prefix`; el filtro de IP/`/64` quemada es del bridge.
  `swap_modes` queda `[make-before-break, drain-then-enroll]`
  y los status codes de `/swap` no cambian (409 `no_standby` igual). Capability
  aditiva `capabilities.exit_control.swap_verified === true`. Campo aditivo
  top-level en `/health`: `last_rejected: {exit, ip, reason, at}` con
  `reason` ∈ `same_ip | verify_failed` (epoch segundos en `at`).
  Frescura: al enrolar la salida nueva se invalida la cache de trace y se expone
  `enrolled_at` (epoch segundos, aditivo) en `/exits` y `/exit/<id>`; el trace
  de verificación deja `observed_at` posterior a la petición de rotación.

- **S3 — Clasificación de fallas de registro.** `error_class` aditivo por
  salida en `/exits` y `/exit/<id>` con enum
  `"" | rate_limited | parse_1015 | local_tls | local_proxy | network | unknown`
  (`""` cuando sano) y `retry_after_seconds` (número, segundos) cuando
  `error_class` es `rate_limited` o `parse_1015`. Un error de resolución del
  cliente (DNS/loopback) nunca marca `failed` ni `error_class`.

- **S5 — Historial de última rotación.** Campo aditivo top-level en `/health`:
  `last_rotation: {ip_before, ip_after, retry_after, at}` (con `exit` /
  `exit_before` si es barato) y capability `capabilities.exits_history === true`.
  Aditivo del mismo camino de swap; después de W2.

- **S4 — Auditoría del pool de endpoints.** Verificar el pool de endpoints
  contra el modelo anycast (~24 hosts, override por env, MTU 1280, keepalive
  15, sin `CheckAlive`). Cualquier cambio de hosts/puertos de endpoints se avisa
  al bridge antes del release.

## Tasks

- T1 — W2: swap make-before-break verificado, rechazo same_ip/verify_failed, last_rejected, observed_at/enrolled_at frescos, capabilities swap_verified (S2). Ruta: inline (worker con quota 429). Commit: `3367fda`.
- T2 — W1: `POST /rekey` sobre registro existente, rekeying/rekey_state, capability rekey (S1). Ruta: inline. Commit: `9976ec7`.
- T3 — W3: error_class + retry_after_seconds en /exits y /exit/<id> (S3). Ruta: inline (worker con quota 429). Commit: `648b596`.
- T4 — W4: auditoría de endpoints anycast, sin cambio de contrato (S4). Ruta: inline. Commit: `e48bf44`.
- T5 — historial: `last_rotation` en `/health` + capability `exits_history` (S5). Ruta: inline. Commit: `648b596`.

## Log

- **L1** (pedido del dueño, verbatim): «si recuerda que tambien mi warp vive en
  otro repo si hay algo que es exclusivo del warp lo apuntamos para despues que
  en ese repo se trabaje eso».
- **L2** (origen): memo de exploración sobre `Tazmyan/LarpCode` (MIT, fork de
  OpenCode). Lo que corresponde al bridge —guardia de ruta directa vs túnel,
  verificación de exit fresco en la escalera, historial persistido de
  rotaciones, helper de reset, pid record endurecido, runner cancelable, smoke
  real/fake, rutas no tomadas— no va en este repo.
- **L3** (autorización, relayada por la sesión del bridge `01a2ceb4…`): el
  dueño autorizó aplicar estas mejoras; el bridge ya está implementando los 7
  ítems del lado `pi-free-bridge` (rama `feat/warp-adoption`).
- **L4** (contrato con el bridge, aceptado): orden de trabajo W2 → W1 → W3 → W4.
  El bridge gatea por `capabilities.exit_control.rekey`, `swap_verified` y
  espera `last_rejected` en `/health`, `avoid_prefixes` en `POST /swap`,
  `enrolled_at` en `/exits` y `/exit/<id>`, `error_class` + `retry_after_seconds`
  en `/exits` y `/exit/<id>`. Todo aditivo; ningún nombre/status existente
  cambia. El proxy no embebe política: la lista de `/64` quemados la pasa el
  bridge en `avoid_prefixes`.
- **L5** (aclaraciones del bridge aceptadas): `POST /swap` es asincrónico y no
  puede llevar el rechazo del candidato en el body 202; el rechazo queda en
  `/health` `last_rejected`. El enum de W3 queda
  `rate_limited | local_tls | local_proxy | parse | network` y el campo se
  llama `retry_after_seconds`. Se agrega S5/T5 (`last_rotation` + `exits_history`).
- **L6** (cierre de nombres con el bridge, definitivo): W3 vuelve a
  `error_class: "" | rate_limited | parse_1015 | local_tls | local_proxy | network | unknown`
  y `retry_after_seconds` (segundos). `avoid_prefixes` acepta IP exacta o
  CIDR (`/64`) en strings. `capabilities.exit_control.rekey === true` y
  `capabilities.exit_control.swap_verified === true` como booleanos exactos.
- **L7** (resolución final de fricción de nombres en W3): el bridge envió dos
  listas alternativas; se cierra con la última: `error_class` ∈
  `"" | rate_limited | local_tls | local_proxy | parse | network` y campo
  `retry_after` (segundos). `last_rejected` queda solo top-level en `/health`.
  Cualquier cambio posterior de nombre requiere campo aditivo nuevo.
- **L8** (cierre definitivo W3, pedido del bridge): vale L6: `error_class` ∈
  `"" | rate_limited | parse_1015 | local_tls | local_proxy | network | unknown`
  y `retry_after_seconds` (segundos) solo con `rate_limited`/`parse_1015`.
  El bridge parsea exactamente esos nombres y parkea IP solo con `rate_limited`
  y `parse_1015`. Resto de puntos (rekey, swap_verified, last_rejected,
  last_rotation, W4) según L6, sin cambios.
- **L9** (frontera agnóstica, pedido del dueño, verbatim): «OTRA COSA NO LIGUES
  COSAS DEL WARP EL WARP TINE SU ESCOPE Y SE FIJA DE LA SALUD DE LAS SALIDAS NO
  DE LA CUOTA ASI QUE DEJA BIEN ACOTADO Y AGNOSTICO EL TRABAJO QUE LE PONES
  PARA QUE NO SE LIGUEN LAS RESPONSABILIDADDES, YA QUE EL WARP PODIA ENLASARSE
  CON OTRO PYOYECTO Y DEBE FUNCIONAR AGNOSTICO , SI POR ALGUNA RASON TU
  NECESITAS QEU CAMBIEN UNA SALIDA O IP PERO ESTA SANA PAR EL WARP QUE SOLO
  SABE DE LA CONEXION EL NO DEBE ENTERARSE PORQUE TU LA CAMBIASTE». El proxy
  sólo sabe de salud de conexión/salidas: se retiran `avoid_prefixes` y
  `avoided_prefix`; el filtro de cuota/`/64` quemada vive sólo en el bridge, y
  el bridge puede retirar/reemplazar una salida sana sin informar motivo al
  proxy. Todo lo demás de L6/L8 queda igual.

- L10 (parent, T1 implementado): W2 implementado inline en `3367fda`
  (rama `feat/larpcode-warp-adoption`). `swapMakeBeforeBreak` sondea la IP de
  la salida vieja (best effort) y verifica el candidato (reserva o reemplazo
  nuevo) con un trace fresco (`invalidateTraceCache` + `ObserveEgressIP`) antes
  de drenar/retirar la vieja. Rechazo `same_ip` (IP verificada igual a la
  vieja) o `verify_failed` (trace sin IP o con error): se cierra el túnel del
  candidato, la vieja vuelve a servir y `/health` publica top-level
  `last_rejected: {exit, ip, reason, at}`. `capabilities.exit_control` suma
  `swap_verified: true` sólo en el pool MASQUE (interfaz
  `VerifiesSwapCandidate() bool`; WireGuard no la implementa). `Exit` y
  `ExitFact` suman `enrolled_at` (epoch s, `omitempty`; se fija en
  `Pool.createExit`). `avoid_prefixes`/`avoided_prefix` quedan fuera por L9.
  Chequeos: `gofmt` limpio en lo tocado, `go vet ./...` ok, `go test ./...` y
  `go test -race ./...` verdes. Desvío: el worker de T1 murió con 429
  (`FreeUsageLimitError`) sin editar nada; los tests de T1 se escribieron junto
  a la implementación inline, sin observar RED previo (misma salvedad que
  L9/v0.5.1).

- L11 (parent, T2 implementado): W1 implementado inline en `9976ec7`.
  `POST /rekey` body `{"exit":"<id>"}` → `202
  {"rekeying":true,"exit":"<id>","desired":<n>}`; duplicado in-flight
  `202` sin duplicar trabajo (`Rekey` devuelve started=false, reason="");
  exit desconocido `404` texto plano igual que `/exit/<id>`; método no POST
  `405`; body sin exit `400 missing_exit`; stack sin la capacidad `501`;
  `op_in_progress`/`no_standby` `409`; la ruta se registra en el mux antes del
  proxy catch-all, así que nunca responde `407`. La rotación usa el registro
  Cloudflare existente (`Exit` guarda `deviceID`/`token` sin publicarlos;
  `rotateKey` llama `NewMasqueTunnel` con esas credenciales → PATCH
  `/reg/<id>` con clave EC nueva, sin `POST /reg`): mismo dispositivo ⇒ mismo
  exit id y misma IP de egreso; el túnel nuevo se prepara mientras el viejo
  sigue sirviendo, se drena (tope 120 s) y se cambia bajo `Pool.mu`, cerrando
  el viejo e invalidando la cache de trace (`observed_at` fresco). Falla de la
  rotación: `rekey_state=failed`, túnel viejo intacto. Capability aditiva
  `capabilities.exit_control.rekey === true` + `rekey_state`
  (`idle|rekeying|done|failed`) + `rekey_at`; `/exits` y `/exit/<id>` suman
  `rekeying: true` (`omitempty`) mientras la operación es dueña de la salida.
  WireGuard no declara `rekey` (no implementa la interfaz). Chequeos:
  `gofmt` limpio en lo tocado, `go vet ./...` ok, `go test ./...` y
  `go test -race ./...` verdes. Desvío: tests escritos junto a la
  implementación inline (sin RED previo observado), igual que T1.

- L12 (parent, T4 auditoría): contra el modelo anycast (~24 hosts, override por
  env, MTU 1280, keepalive 15, sin `CheckAlive`) el perfil auditado queda: MTU
  1280 en ambos stacks (`tunnelMTU`, `buildMasqueStack` hardcodea 1280); sin
  `CheckAlive` en ningún perfil (la prontitud se prueba con trace real); keepalive
  WireGuard 25 s → 15 s (`keepAliveInterval`, extraído a `wgIPCConfig` y fijado
  por `TestTunnelProfileMatchesAnycastModel`); MASQUE conserva su
  `KeepAlivePeriod` QUIC de 30 s (otra capa, no es el perfil WG). Endpoints SIN
  cambio de hosts/puertos: MASQUE usa el peer que devuelve el PATCH de
  enrollment (`epV4`/`epV6`) con default `162.159.198.1:443`; WireGuard usa el
  endpoint del registro con default `162.159.193.10:2408`. El daemon no tiene
  pool de ~24 endpoints ni override por env (no existía; el stack desplegado es
  MASQUE y el peer lo asigna Cloudflare): se documenta como brecha conocida y se
  avisa al bridge que no hay cambio de hosts/puertos.

- L13 (parent, T3+T5): en un solo commit `648b596` porque `pool.go` y `main.go`
  concentran ambos campos; tests y docs van juntos. T3: `regclass.go` con
  `controlPlaneStatusError` (status/body/Retry-After) envuelto con `%w` en
  `register.go`/`wg_registrar.go` sin cambiar el texto de error existente;
  `ClassifyRegistrationError` y `ClassifyFailureReason` comparten enum
  `"" | rate_limited | parse_1015 | local_tls | local_proxy | network | unknown`;
  `retry_after_seconds` = header `Retry-After` si vino, si no 900 s
  (`rate_limited`) / 60 s (`parse_1015`). `error_class` viaja por salida en
  `/exits` y `/exit/<id>`: `""` cuando la salida está sana; para una salida en
  cooldown clasifica el fallo de runtime (`Fail` con dial 429/1015/TLS/proxy/red)
  o el fallo de enrollment del reemplazo que la mantiene en cooldown
  (`replaceExit`). Un error de resolución del cliente hacia el destino (loopback
  o unspecified agregados a `TargetError` en `tunnel.go`) nunca marca failed ni
  fija `error_class` (`TestLoopbackTargetDoesNotBlameTheExit`). T5:
  `last_rotation: {ip_before, ip_after, retry_after, at, exit, exit_before}` se
  publica en `/health` al completarse un swap verificado (promoción de standby o
  reemplazo fresco); `retry_after` = 0 cuando nada limita otra rotación;
  `capabilities.exits_history === true` solo en el pool MASQUE
  (`TracksExitHistory()`). Chequeos: `gofmt` limpio en lo tocado, `go vet ./...`
  ok, `go test ./...` y `go test -race ./...` verdes. Aviso de slice: 1873
  líneas autoradas en 7 commits desde `origin/main`; frontera declarada para el
  publish (PR encadenado o release por hitos T1/T2/T3+T5 según elija el dueño).

- L14 (entrega con PRs encadenados, pedido del dueño): «SI PUSH Y PRS ENCADENADO
  CON REVISION DIVIDE PARA QUE QUEPAN EN LA REVISION». Estrategia elegida:
  `feature-branch-chain` con tracker draft `feat/larpcode-warp-adoption` (contra
  `main` @ f5f4693) y 8 slices apilados, cada uno ≤400 líneas cambiadas
  (adiciones+deletas): 01 verified-swap (T1), 02 rekey-core (T2 interno), 03
  rekey-http (T2 handler+capability), 04 endpoint-audit (T4), 05 error-class
  (T3 clasificador+esquema de facts), 06 failure-wiring (T3 wiring de pool +
  target loopback/unspecified), 07 rotation-history (T5), 08 readme-docs
  (README.md/README.es.md de las cuatro features). El doc ODD viaja en el
  tracker; cada slice es buildable y verde por separado; los commits originales
  quedan en la rama local `backup/larpcode-warp-pre-split` (no se pushea).

- L15 (precisión de contrato del bridge, congelada): (1) `retry_after_seconds`
  presente SOLO con `rate_limited`/`parse_1015` y SOLO si Cloudflare dio un
  `Retry-After` numérico; si no hay valor confiable se omite (se quitaron los
  defaults 900/60). `error_class` aplica a salida viva que falla en runtime o a
  la salida en cooldown/recycling cuyo reemplazo falló; un candidato que nunca
  entró al pool no aparece; `local_proxy` cubre además bind/socket local.
  (2) `last_rotation`: `ip_before`/`ip_after` son `null` (clave presente) si el
  trace no pudo observarlas; `retry_after` es `null` salvo rate limit en esa
  rotación; `exit_before` se omite si el exit id no cambió; se actualiza en
  swap, recycle o rekey verificado (`ip_before == ip_after`, mismo exit), y un
  swap fallido/rechazado no pisa la última rotación verificada. Correcciones
  aplicadas en el slice 09 (contract-precision) sobre los slices 05–08; resto
  del contrato sin cambios.
