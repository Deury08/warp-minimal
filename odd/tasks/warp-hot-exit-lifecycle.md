# warp-minimal: manejo de salidas en caliente (hot exits)

Feature branch: `feat/hot-exit-lifecycle`. Diseño: `odd/designs/warp-hot-exit-lifecycle.md`.
Estado: specs congeladas (S1-S14) con decisiones del dueño y confirmación del relay.

## Specs

- S1. `POST /exits` con body opcional `{"count": N}` (default 1) agrega salidas en
  caliente: responde `202 {"requested": N, "desired": M}` y las salidas nuevas
  aparecen en `GET /exits` sanas (`healthy` o `in_use`) cuando el enrolamiento
  termina; las salidas existentes no se tocan (mismos ids, streams y tráfico).
- S2. `DELETE /exit/<id>` da de baja una salida drenando sus streams (tope
  `drainTimeout` 120 s) y liberando el slot: responde `202 {"removed": "<id>",
  "desired": M}`; si es la última usable responde `409 no_standby`; id
  inexistente `404 unknown_exit`; método distinto de DELETE `405`.
- S3. `POST /swap` por defecto es make-before-break: la salida nueva queda usable
  antes de cerrar la vieja, y los streams vivos de la vieja no se cortan antes
  del tope de drenaje. `"mode": "drain-then-enroll"` conserva la secuencia
  anterior.
- S4. Si el enrolamiento del reemplazo falla en make-before-break, el swap
  aborta: la salida vieja vuelve a estado normal y sigue sirviendo; la capacidad
  no cambia.
- S5. Con `standby >= 1` (config), el swap promueve una reserva sin enrolar en el
  camino crítico; la capacidad nunca baja de `desired`; las reservas no reciben
  tráfico y no cuentan en `desired`.
- S6. Dos swaps sobre salidas distintas corren en paralelo; el segundo swap
  sobre la misma salida responde `409` con razón `swap_in_progress`.
- S7. `/recycle` conserva su contrato (`202`, `recycling`, `started`,
  `ok == started`) y rota todas las salidas como fan-out concurrente de swaps
  por salida (cada salida con su propia op); una llamada mientras hay reciclado
  en curso no duplica ops (`started=false`, `recycling=true`).
- S8. `/health` y `/exits` conservan el formato exacto de `exits[]`
  (`"<id> (<estado>, served=N, streams=N)"`) y todas las claves existentes;
  `desired`, `starting`, `standby[]` son claves aditivas.
- S9. `POST /swap` sigue rechazando `unknown_exit` (404), `no_standby` (409) y
  métodos no POST (405) igual que hoy; pool no swappable `501`.
- S10. El pool WireGuard expone swap, alta y baja con el mismo contrato (mismos
  códigos HTTP y razones).
- S11. La membresía sobrevive el reinicio: un alta/baja aceptada se guarda en
  `membership.json`; al arrancar con archivo válido manda su `desired`; con
  archivo inválido o ausente arranca con `pool_size` del config y no falla (log
  de una línea).
- S12. Si el guardado de la membresía falla, la API responde
  `500 state_write_failed` y el pool no cambia (ni en memoria).
- S13. `DELETE /exit/<id>?drain=false` corta solo los streams de esa salida; el
  default es `drain=true`.
- S14. `/health` conserva `capabilities.exits === true` booleano exacto y declara
  las operaciones nuevas en la clave hermana `capabilities.exit_control` (`add`,
  `remove`, `swap_modes`, `standby`); `exit_control` ausente = legacy para los
  verbos nuevos.

## Tasks

- T1 | S6, S7, S8, S9 | ops por salida y swap/recycle concurrentes (`internal/warp/pool.go`, `internal/warp/pool_test.go`) | commit `ffd9ca0`
- T2 | S3, S4, S14 | swap make-before-break por defecto y abortable (`internal/warp/pool.go`, `cmd/warp-minimal/main.go`) | commit `c03fd35`
- T3 | S1, S2, S8, S11, S12, S13, S14 | slots/`desired`, alta y baja dinámica + persistencia (`internal/warp/pool.go`, `internal/warp/membership.go`, `cmd/warp-minimal/main.go`) | commit `91650b0`
- T4 | S5, S14 | standby caliente y promoción (`internal/warp/pool.go`, `internal/warp/store.go`, `cmd/warp-minimal/main.go`) | commit `c323bbe`
- T5 | S10 | paridad WireGuard: conteo de streams + swap/alta/baja (`internal/warp/wg_pool.go`, `internal/warp/wg_lifecycle.go`, `internal/warp/wg_exit.go`, `cmd/warp-minimal/main.go`) | commit `1a49673`

## Log

- L1 (pedido original): "hoal tengo una pregunta , ccuando se hace el recicle se
  tumban todas las salidas , pero es posible ir cambiando de salidas encaliente
  sin tener que tumbar el proceso? la idea es para manejar las salidasy podeer
  levantar o cambiar una salida al vuelo, ese es la idea"
- L2: "armamos el diseno"
- L3 (decisiones del dueño): swap por defecto make-before-break; standby por
  defecto 0; la membresía dinámica persiste en disco y se recupera al reiniciar.
- L4: el agente del relay (`pi-free-bridge`) pidió alinear el contrato: alta
  reportando id/resultado/disponibilidad/IP, baja de una salida nombrada con
  drenaje opcional, facts en `/exits` y `/exit/<id>`, y capacidades declaradas
  en `/health` (ausente = legacy).
- L5 (confirmación del relay): parser tolera claves aditivas y estados
  `starting`/`removing` (solo `healthy|in_use` elegibles); `capabilities.exits`
  debe quedar en `true` booleano exacto y los verbos nuevos van como clave
  hermana `capabilities.exit_control`; confirma default `drain=true`; no necesita
  resultado por pedido (pollea `/exits`). Compromisos suyos: `sweepTargets`
  sumará `removing` y no elegirá `starting`; el rechazo de reciclado tratará
  `removing` como `draining`.
- L6: "continua" — autorización para congelar las specs como feature doc e
  implementar desde T1.
- L7 (evidencia T1): commit `ffd9ca0` en `feat/hot-exit-lifecycle` (código+tests
  275 líneas cambiadas; README y docs ODD en el mismo commit, límite de slice
  anotado en la orden de commit). RED observado antes del fix (3 tests de pool +
  1 de handler). `go vet ./...` y `go test -race ./...` verdes. `ops map[*Exit]*exitOp`
  reemplaza `swapping`/`swapTarget`; `Swap` devuelve `swap_in_progress` (409) para
  la misma salida y corre en paralelo entre salidas distintas; `RecycleAll` es
  fan-out por salida con drenaje (`completeOp`) y `recycling` se deriva de las ops.
  `config-8878.json` (untracked preexistente) no se commitea.
- L8 (evidencia T2): commit `c03fd35` en `feat/hot-exit-lifecycle`. `Swap(targetID, mode)`
  acepta `""`/`make-before-break` (default) y `drain-then-enroll`; modo desconocido
  responde `invalid_mode` (400) sin tocar el pool. MBB (`completeOp` → 
  `swapMakeBeforeBreak`): drena largos vivos mientras enrola el reemplazo, admite
  el reemplazo antes de retirar la vieja (`retireExit`), y si el enrolamiento falla
  `abortSwap` devuelve la vieja a servicio (o dispara `replaceExit` si murió en el
  intento). `Fail` suprime el auto-reemplazo cuando hay una op MBB sobre la salida;
  `replaceExit` ignora salidas ya fuera del pool. RED observado antes del fix
  (`TestSwapMakeBeforeBreakEnrollsBeforeDraining`, `TestSwapMakeBeforeBreakAbortsOnEnrollmentFailure`,
  `TestRecycleFansOutPerExitAndStaysIdempotent` con gate) y GREEN con `go vet`,
  `go test -race ./...` y `gofmt` limpios. `/health` suma
  `capabilities.exit_control.swap_modes` dejando `capabilities.exits` en `true`
  booleano exacto. Límite de slice anotado por la orden de commit (1280 líneas en
  3 commits desde `origin/main`). `config-8878.json` sigue sin commitear.
- L9 (evidencia T3): commit `91650b0` en `feat/hot-exit-lifecycle`. Tests escritos
  después de la implementación (el RED fue a nivel de compilación porque la API
  nueva no existía en el commit padre; se reporta la desviación de test-first).
  `Pool` suma `desired`, `starting`, `wake` (buffered(1)) y `membership`; `fill`
  pasa a ser el reconciliador `reconcile` que cuenta miembros (`membersLocked`
  excluye `removing`) y espera en `wake`. `AddExits(n)`: valida `[1, MaxPoolSize=64]`,
  persiste `desired+n` antes de mutar memoria (`state_write_failed` si falla),
  despierta al reconciliador. `RemoveExit(id, drain)`: `unknown_exit`,
  `op_in_progress`, `no_standby` (`desired<=1` o última usable), persiste
  `desired-1`, marca `removing`, lanza `completeRemove` (drena con `waitDrained`
  o corta con `drain=false`, luego `retireExit`). Estado `removing` con
  precedencia `removing > draining > cooldown > starting > in_use > healthy`;
  `recountLocked` y `usableLocked` excluyen `removing`. `membership.go`:
  `FileMembershipStore` con escritura atómica (temp+fsync+rename), carga estricta
  (`DisallowUnknownFields`, `version==1`, stack igual, desired en `[1,64]`, sin
  datos extra), log de una línea y fallback a `pool_size`; `main` resuelve la ruta
  por defecto `membership.json` junto al config (override `membership_file`) y
  pasa `Desired`+`Membership` al pool MASQUE. Handlers: `POST /exits` (body
  opcional `{"count":N}`, default 1) y `DELETE /exit/<id>` (`?drain=false`,
  default `true`); `capabilities.exit_control` suma `add: true, remove: true`.
  `/health` suma `desired` y `starting` (claves aditivas) y el estado `removing`.
  `go vet` y `go test -race ./...` verdes; README.md y README.es.md actualizados.
  `config-8878.json` sigue sin commitear.
- L10 (evidencia T4): commit `c323bbe` en `feat/hot-exit-lifecycle` (tests escritos
  después de la implementación; se reporta la desviación). `PoolConfig.Standby`
  (config `standby`, default 0, `normalize` clampa negativos; `config.example.json`
  suma `"standby": 0`). `Pool` suma `standby []*Exit`, `standbyTarget`,
  `takeStandbyLocked`, `promoteStandbyLocked` y `SupportsStandby() bool`.
  `reconcile` promueve reserva si hay lugar de miembro sin enrolar en el camino
  crítico, y repone reservas en segundo plano; al inscribir decide bajo lock si
  el resultado es miembro o reserva según lo que falte. `swapMakeBeforeBreak`
  promueve una reserva usable al inicio y despierta al reconciliador para reponer;
  sin reserva mantiene el enrolamiento MBB con aborto. `Fail` sobre una reserva
  la saca del set, cierra su túnel y despierta al reconciliador (nunca llama a
  `replaceExit`); `Close` cierra también las reservas. `/health` suma `standby[]`
  (mismo formato que `exits[]`) y `capabilities.exit_control.standby: true`
  vía `SupportsStandby()`. Tests nuevos `internal/warp/standby_test.go` (reservas
  fuera de tráfico y `desired`, swap promueve sin inscribir + repone una sola,
  alta promueve reserva primero, `Fail` de reserva repone sin tocar miembros,
  default vacío); capabilities test actualizado. `go vet` y `go test -race ./...`
  verdes. README.md y README.es.md actualizados. `config-8878.json` sin commitear.
- L11 (evidencia T5): commit `1a49673` en `feat/hot-exit-lifecycle` (tests
  escritos después de la implementación; desviación reportada). `exitWG` suma
  `streams int` bajo su mutex con `acquireStream`/`releaseStream`/`Streams()`;
  `wgPool.Acquire` incrementa y `Release` descuenta. `wgPool` suma `desired`,
  `membership`, `factory` (inyección de registro en tests), `starting`, `ops` y
  `removing`; `NewWGPool` acepta `Desired`/`Membership`/`Standby` (standby no
  soportado en WireGuard: log y se ignora), precarga sobre `desired`. Nuevo
  `internal/warp/wg_lifecycle.go`: `usableLocked`, `usableCountLocked`,
  `waitWGDrained` (tope `drainTimeout`), `dropWGExitLocked`, `Swap`
  (make-before-break inscribe reemplazo y reemplaza su lugar en `order`; aborta
  si el registro falla; `drain-then-enroll` legado), `AddExits`, `RemoveExit`
  (persiste antes de mutar; `drain=false` corta al instante) y
  `completeWGSwap`/`completeWGRemove`. Estados inyectados: `removing` en
  `Status`/`statusSnapshotLocked`; `/health` suma `desired` y `starting`.
  `main.go`: `exitsHandler`/`exitHandler` aceptan pools `manageable` sin
  `exitFacts` (POST /exits y DELETE /exit/<id> responden 202; GET sigue 404); el
  store de membresía se crea y carga antes del branch de stack y se pasa a
  ambos pools. `capabilities`: `exits` sigue ausente en WG y `exit_control`
  declara `add`/`remove`/`swap_modes` (sin `standby`). Tests nuevos
  `internal/warp/wg_parity_test.go` (streams, MBB reemplazo y drenado, aborto,
  swap_in_progress, alta/baja con persistencia y fallos, drain=false) y
  `cmd/warp-minimal/wg_parity_test.go` (rutas de toggle sin hechos + capability).
  `go vet ./...` y `go test -race ./...` verdes. README.md y README.es.md
  actualizados. `config-8878.json` sigue sin commitear.
  Rama `feat/hot-exit-lifecycle`: 9 commits, ~3750 líneas autorizadas desde
  `origin/main`; límite de slice ~400 excedido (ya anotado), forma de entrega a
  decidir al publicar; sin push por decisión del dueño. T1–T5 cerrados.
