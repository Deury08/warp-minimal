# warp-minimal: manejo de salidas en caliente (hot exits)

Documento de diseño (no es todavía la spec de feature).

Base: rama actual del repo, con `POST /swap` por salida ya implementado
(`odd/tasks/warp-per-exit-swap.md`).

## 1. Problema

Hoy el plano de control puede:

- `POST /recycle` — rota **todas** las salidas del pool (`Pool.RecycleAll`).
- `POST /swap` — rota **una** salida, pero como un solo slot global
  (`swapping`/`swapTarget`), mutuamente excluyente con `/recycle`, y con
  secuencia *drain-then-enroll*: primero drena y recién después enrola.
- Leer `/exits`, `/exit/<id>`, `/health`.

Y no puede:

1. **Levantar una salida nueva**: `fill` reconcilia `len(exits)` contra
   `config.PoolSize`; el comentario de `fill` lo dice explícitamente ("Nothing
   removes an exit, so reaching pool_size is terminal"). El único alta es el
   arranque.
2. **Dar de baja una salida**: no hay ruta; `releaseSlot` solo existe para
   fallos permanentes y `fill` la re-enrola enseguida.
3. **Cambiar una salida sin quedar corto de capacidad**: el swap actual drena la
   salida objetivo antes de enrolar el reemplazo, así que durante el registro
   (hasta `registrationTimeout = 30s`) el pool opera con una salida menos.
4. **Cambiar dos salidas a la vez**: `swapping` es global.
5. **Nada de lo anterior en WireGuard**: `wgPool` no implementa `Swap`, no
   cuenta streams (`Acquire` no incrementa, `Release` es no-op).

Restricciones reales que el diseño tiene que respetar:

- Un stream vivo está atado al túnel de **su** salida: `Acquire` incrementa
  `exit.streams`, el tráfico sale por `exit.DialContext`, y cerrar el túnel
  (`finishReplacement`) mata todos los flujos de esa salida. Drenar es
  best-effort: `drainTimeout = 120s`.
- El plano de control (relay en `pi-free-bridge`) parsea `statusLocked()`:
  `exits[]` con formato exacto `"<id> (<estado>, served=N, streams=N)"`, y las
  claves `pool_size`, `recycling`, `active`, `healthy`, `cooling_down`.
  `stateLocked()` publica `draining` como señal de "swap en progreso".
  Ese contrato no se rompe; las novedades son aditivas.
- El servidor de control escucha en `127.0.0.1:8789` por defecto
  (`defaultListen`); `/swap` y `/recycle` ya son rutas privilegiadas sin auth
  propia (solo el binding loopback). Las rutas nuevas siguen ese mismo modelo.

## 2. Objetivo

Poder administrar la membresía de salidas **en caliente**, sin reiniciar el
proceso y sin cortar el tráfico que no corresponde a la salida operada:

- levantar una salida nueva al vuelo;
- dar de baja una salida al vuelo;
- cambiar una salida sin bajar de capacidad (make-before-break), con opción de
  reemplazo instantáneo mediante una salida caliente en reserva (standby);
- operar salidas distintas en paralelo;
- misma capacidad en el pool WireGuard.

No-objetivos (explícitos): balanceo por peso, health-check activo por salida más
allá del `onDead`/`Fail` actual, y autenticación nueva en el plano de control.

Decidido por el dueño: el swap por defecto es make-before-break; `standby`
default 0 (opt-in por config); la membresía dinámica **sí** persiste entre
reinicios (§4.7).

## 3. Concepto central: slot, instancia y membresía

El pool deja de ser "un slice que se llena hasta `PoolSize`" y pasa a tener
**slots** con estado deseado:

```
Slot
  wanted     bool        // está en la membresía deseada
  current    *Exit       // instancia que recibe tráfico nuevo (nil mientras enrola)
  draining   *Exit       // instancia saliente que todavía sirve streams vivos
  removing   bool        // slot en baja: al drenar se elimina
```

- `Pool.desired` = cantidad de slots con `wanted` (arranca en `config.PoolSize`).
- `Pool.exits` (vista pública y `statusLocked`) se **deriva** de los slots:
  todas las instancias visibles (`current` + `draining`).
- `Release(exit)` sigue descontando `exit.streams` sobre la instancia: los
  streams viven en `*Exit`, no en el slot, y no cambia nada para el proxy.
- `Acquire`/`AcquirePrefer` recorren solo instancias `usable` de slots (nunca
  `draining`, `removing`, `standby` ni en cooldown): el criterio actual se
  mantiene.
- `Pool.ops map[string]*exitOp` reemplaza `swapping`/`swapTarget` globales:
  una operación por salida a la vez, salidas distintas en paralelo. `recycling`
  se conserva como hecho publicado ("hay un /recycle en curso") y `/recycle`
  pasa a ser un fan-out de swaps por salida (mismo contrato de respuesta:
  `202`, `recycling`, `started`, `ok == started`).
- Un único reconciliador (`reconcile`, reemplaza a `fill`) converge:
  `slots wanted` con `current == nil` → enrolar; `standbyTarget` (config
  `standby`, default 0) → mantener reservas enroladas y sanas.

Nada de esto cambia el proceso: todo es estado en memoria del pool.

## 4. Operaciones

### 4.1 Swap make-before-break (reemplazo de una salida)

Objetivo: que la capacidad nunca baje de `desired` y que los streams vivos de la
salida saliente terminen sobre su túnel viejo (hasta `drainTimeout`).

**Con standby caliente** (hay una reserva sana en `Pool.standby`):

1. Bajo `mu`: validar (existe, usable, hay otra salida usable → si no
   `409 no_standby`; sin op activa sobre esa salida → si no `409
   swap_in_progress`). Tomar la reserva del set standby, ponerla como `current`
   del slot, marcar la instancia vieja como `draining`. `op = {kind: swap}`.
2. Fuera de `mu`: drenar la vieja (`waitDrained`: poll de `streams` a 0, tope
   `drainTimeout`), cerrar su túnel, soltarla.
3. `reconcile` repone la reserva en segundo plano.

Resultado: capacidad mínima durante la operación = `desired`. Gap de tráfico 0.

**Sin standby** (enrolamiento fresco):

1. Bajo `mu`: mismas validaciones; marcar la instancia vieja como `draining`
   (deja de recibir tráfico nuevo) pero **no** se suelta nada todavía:
   `op = {kind: swap, phase: enrolling}`.
2. Fuera de `mu`: `buildExit` (mismo factory, timeout `registrationTimeout`).
   **Si falla, la operación aborta**: se limpia `draining`, la salida vieja
   vuelve a estado normal y sigue sirviendo. Es una propiedad del MBB: el
   reemplazo no puede romper lo que ya funcionaba.
3. Bajo `mu`: el slot suma la instancia nueva como `current`; la vieja queda en
   `draining` hasta terminar de drenar.
4. Drenar, cerrar, soltar (igual que el caso con standby).

Resultado: sin corte de streams; la capacidad puede quedar en `desired - 1`
durante el registro (igual que hoy), pero **no hay break antes del make**: un
fallo de registro no degrada nada. Mientras drenan ambas instancias, `active`
puede verse en `desired + 1` de forma transitoria (ver §7, riesgo R1).

Modo `drain-then-enroll` se conserva seleccionable (`"mode"` en el body) para
poder volver al comportamiento actual sin desplegar.

### 4.2 Alta dinámica

`POST /exits` con body opcional `{"count": N}` (default 1):

- Primero se persiste la membresía nueva (§4.7); si el guardado falla, responde
  `500 state_write_failed` y **no** cambia nada en memoria.
- Bajo `mu`: `desired += N`; despertar al reconciliador.
- Respuesta `202 {"requested": N, "desired": M}`. El alta es asíncrona, como
  `/swap` y `/recycle`: la salida aparece en `GET /exits` cuando el enrolamiento
  termina (≤ `registrationTimeout`), con su id nuevo `warp-<hex>`.
- **Disponibilidad para el relay**: `GET /exits` informa `desired`, `starting`
  (enrolamientos en curso) y, ya enrolada, la salida con su `id` y `state`;
  `healthy` o `in_use` = lista para recibir tráfico. La IP de egreso se observa
  por el camino de facts ya existente (`/exit/<id>` y `trace`) cuando el túnel
  está arriba. Un alta que no aparece en `registrationTimeout` se reintenta por
  el reconciliador (sin reintento del lado del relay).
- Si hay reservas en standby, el reconciliador promueve primero y repone
  reservas después (misma primitiva que §4.1).

### 4.3 Baja dinámica

`DELETE /exit/<id>` (query opcional `?drain=false`, default `drain=true`):

- Validar y persistir la baja (§4.7); si el guardado falla → `500
  state_write_failed` sin cambios.
- Bajo `mu`: validar (existe → si no `404 unknown_exit`; usable o no, pero si es
  la última usable → `409 no_standby`; sin op activa → `409 op_in_progress`).
  Marcar el slot `removing`, `desired--` (para que el reconciliador no lo
  reponga), `op = {kind: remove}`.
- Fuera de `mu`: con `drain=true`, drenar (`waitDrained`, tope `drainTimeout`),
  cerrar túnel, soltar el slot, cerrar op. Con `drain=false` (corte inmediato
  pedido por el plano de control), cerrar el túnel de esa salida ya mismo y
  soltar el slot: solo se cortan los streams de ESA salida.
- Respuesta `202 {"removed": "<id>", "desired": M}`.

`desired` nunca baja de 1: la baja de la última salida es el mismo
`409 no_standby` que protege al swap. La baja afecta solo a esa salida: los
streams de las demás siguen sobre sus propios túneles.

### 4.4 Standby caliente

- `PoolConfig.Standby int` (config `"standby"`, default 0 = apagado).
- Los standbys son instancias enroladas, con túnel vivo y sanas, que **no**
  reciben tráfico nuevo: no están en `exits` sino en `standby[]` (clave nueva,
  aditiva, en `/health` y `/exits`).
- `Fail` sobre un standby no dispara `replaceExit` de miembro: lo saca del set,
  cierra el túnel y despierta al reconciliador para reponerlo.
- La promoción es la de §4.1: mover del set standby al slot bajo `mu`, sin
  enrolamiento en el camino crítico.

### 4.5 Paralelismo y `/recycle`

- `Pool.ops` por id de salida: dos `POST /swap` sobre salidas distintas corren
  en paralelo; sobre la misma salida, el segundo recibe `409 swap_in_progress`.
- `/recycle` se implementa como "swap MBB de todas las salidas miembros,
  concurrente", con `recycling = true` mientras quede alguna op de reciclado.
  El contrato externo (`202`, `recycling`, `started`, `ok == started`) no
  cambia. Una salida que ya tiene op activa se salta (no se duplica).
- `swapTarget` del body de `/swap` se conserva; `swapping` se publica como
  "hay al menos una op de swap activa".

### 4.6 Paridad WireGuard

- `exitWG` suma contador de streams bajo su mutex (`Acquire` incrementa,
  `Release` descuenta) — hoy `Release` es no-op y `Acquire` no cuenta.
- `wgPool` implementa `Swap`, `Add`, `Remove` contra el mismo contrato de
  handler. El standby queda sujeto a que el registro WG sea lo bastante barato
  como para mantener una reserva; si no lo es, `wgPool` declara standby no
  soportado (`standby` ignorado con log) y conserva swap/add/remove.

### 4.7 Persistencia de la membresía (decidido: sí persiste)

Archivo de estado `membership.json` junto al config cargado (ruta override por
config `membership_file`; vacío = default al lado del config).

```json
{ "version": 1, "stack": "ipv6", "desired": 3, "standby": 0 }
```

- **Solo hechos sin secretos**: `desired` y `standby` (nunca ids, claves,
  tokens ni IPs).
- **Escritura atómica y ordenada**: serializada por el mutex de membresía;
  escribir a temporal en el mismo directorio, `fsync`, `rename` sobre el
  destino. La escritura ocurre **antes** de aplicar el cambio en memoria: si
  falla, la API responde `500 state_write_failed` y el pool queda como estaba
  (no se muta memoria por un cambio que no se pudo guardar).
- **Lectura y validación al arrancar**: `DisallowUnknownFields`, `version ==
  1`, `desired` entero en `[1, maxPoolSize]` (tope duro, p. ej. 64),
  `stack` igual al stack configurado. Cualquier fallo (archivo ausente,
  corrupto, versión desconocida, campo inválido, stack distinto) → se ignora y
  arranca con `pool_size`/`standby` del config, con un log de una línea; nunca
  impide el arranque del proxy.
- **Precedencia**: si el archivo es válido, su `desired` manda sobre
  `pool_size` del config; para volver al config se borra el archivo (documentado
  en README). `standby` no se persiste: lo manda el config.
- Cambios que se persisten: `POST /exits` y `DELETE /exit/<id>` (sobre `desired`).
  `/swap` y `/recycle` no cambian la membresía y no escriben el archivo.

## 5. Interfaces

### 5.1 API HTTP (plano de control, loopback)

| Ruta | Método | Cuerpo | Respuestas |
| --- | --- | --- | --- |
| `/exits` | GET | — | 200 (existente + `standby[]`, `desired`) |
| `/exits` | POST | `{"count": N}` opcional | `202 {requested, desired}` · 400 · 405 · 501 |
| `/exit/<id>` | GET | — | 200 (existente) |
| `/exit/<id>` | DELETE | query `?drain=false` opcional | `202 {removed, desired}` · 404 `unknown_exit` · 405 · 409 `no_standby`/`op_in_progress` · 500 `state_write_failed` |
| `/swap` | POST | `{"exit": "<id>", "mode": "make-before-break"\|"drain-then-enroll"}` | como hoy (`202`, 404, 409, 405, 501) + `409 swap_in_progress` |

Por defecto `/swap` usa `make-before-break`. **`capabilities.exits` sigue siendo
el booleano exacto `true`** (el relay actual lee `true` o `legacy`: reemplazarlo
por un objeto apagaría su routing preferido). Las operaciones nuevas se declaran
como clave **hermana** bajo `capabilities`:

```json
"capabilities": {
  "exits": true,
  "exit_control": {
    "add": true,
    "remove": true,
    "swap_modes": ["make-before-break", "drain-then-enroll"],
    "standby": false
  }
}
```

`exit_control` ausente = legacy para verbos nuevos; el relay no llama add/remove
si no está declarado.

Códigos de razón nuevos: `swap_in_progress`, `op_in_progress`. Se conservan
`unknown_exit` y `no_standby`. `capabilities.exits` declara las operaciones
nuevas para que el relay las descubra sin probar.

### 5.2 Tipos y contratos internos

- `warp.Pool`: `slots []*slot`, `desired int`, `standby []*Exit`,
  `standbyTarget int`, `ops map[string]*exitOp`, `wake chan struct{}`;
  se eliminan `swapping`, `swapTarget` globales.
- `swappable` (hoy en `main.go`) se extiende a `manageable`:
  `Swap(id, mode)`, `Add(n)`, `Remove(id)`, `Status()`, `RecycleAll()`,
  `Close()`. `wgPool` lo implementa.
- `stateLocked()` suma el estado `removing` con precedencia
  `removing > draining > cooldown > starting > in_use > healthy`; `standby` se
  publica en su propia lista, no en `exits`.

## 6. Invariantes

- I1. Ninguna salida con `streams > 0` se cierra antes de `drainTimeout`; el
  único cierre forzado es el vencimiento del drenaje (misma política
  best-effort de hoy).
- I2. Una op por salida a la vez; salidas distintas operan en paralelo.
- I3. Nunca se acepta swap ni baja que deje el pool sin otra salida usable
  (`409 no_standby`).
- I4. El swap MBB sin standby es abortable hasta la promoción del reemplazo:
  fallo de enrolamiento ⇒ la salida vieja se restaura y sigue sirviendo.
- I5. `desired >= 1`; las reservas standby no cuentan en `desired` ni reciben
  tráfico.
- I6. El proceso nunca se reinicia por estas operaciones; el reconciliador
  converge tras cualquier fallo (red, registro, túnel muerto).
- I7. Contratos externos intactos: formato de `exits[]`, claves de `/health`,
  códigos y claves de `/swap` y `/recycle`; las novedades son aditivas.
- I8. La membresía persistida nunca se aplica si no valida; un archivo
  corrupto/ajeno cae a config con log y no inventa salidas. Un cambio no
  persistido no se aplica en memoria.

## 7. Riesgos y verificaciones abiertas

- **R1 (contrato con el relay) — CONFIRMADO por el agente del relay.**
  `warpExitSnapshot` lee estado = primer token y `served=`/`streams=` por
  nombre; ignora claves extra. `parseWarpExits` (GET /exits) conserva
  id/state/ip/observed_at e ignora `desired`, `starting`, `standby[]`. Solo
  `healthy|in_use` son elegibles para ruteo, así que `starting`/`removing`
  nunca se prefieren. `isRotationConfirmed` depende de ids + `seenRecycling`,
  no de estados; la atribución por `served` usa el id y no se toca. En MBB
  `active`/`healthy` pueden superar `pool_size` transitoriamente: aceptado.
  Compromisos del lado del relay (no de warp): (a) `sweepTargets` sumará
  `removing` a las exclusiones y no elegirá `starting`; (b) el chequeo de
  motivo de rechazo de reciclado tratará `removing` igual que `draining`.
  `capabilities.exits` debe quedar en `true` booleano exacto; los verbos nuevos
  van como sibling `capabilities.exit_control` (§5.1).
- **R1b (estado `removing` en el relay actual).** Mientras el relay no
  despliegue sus dos ajustes, una salida en `removing` no está en
  `ELIGIBLE` (solo `healthy|in_use`), pero podría ser candidata de
  `sweepTargets` o leerse como "no es swap en progreso" en el rechazo de
  reciclado. No bloquea el diseño; se coordina el orden de despliegue.
- **R2.** `waitDrained` hoy hace polling tomando `Pool.mu` cada 20ms; con N ops
  concurrentes conviene moverlo a un canal/condición por salida para no
  multiplicar el polling.
- **R3.** `fill` serializa enrolamientos; con `POST /exits {"count": N}` o
  reservas múltiples conviene un límite de concurrencia acotado (p. ej. 2).
- **R4.** `wgPool` sin contador de streams no puede drenar: la paridad requiere
  primero el conteo y tests que lo fijen.
- **R5.** Tests existentes que fijan `swapping`/`recycling`/`swapTarget`
  (`pool_test.go`, `cmd/warp-minimal/recycle_test.go`,
  `facts_test.go`) hay que releerlos y adaptarlos sin aflojar ninguna
  aserción.

## 8. Fases (slices de revisión, ~400 líneas cada una)

| # | Slice | Contenido | Depende de |
| --- | --- | --- | --- |
| F1 | Slots + ops por salida | modelo de slots/`desired`, `ops map`, swap y `/recycle` concurrentes por salida, contrato externo intacto | — |
| F2 | Swap make-before-break | enrolar-antes-de-drenar, abortable, `"mode"` en `/swap` | F1 |
| F3 | Membresía dinámica | `POST /exits`, `DELETE /exit/<id>`, reconciliador con `wake` | F1 |
| F4 | Standby caliente | config `standby`, set de reservas, promoción instantánea, refill | F3 |
| F5 | Paridad WireGuard | conteo de streams en `wgPool`, `manageable` | F1 |

Cada fase lleva sus tests (pool_test / handler_test) y la actualización de
README (secciones de API y Changelog) en el mismo slice.

## 9. Decisiones abiertas

| # | Decisión | Recomendación |
| --- | --- | --- |
| D1 | Modo por defecto de `/swap` | **Decidido: make-before-break**; drain-then-enroll queda por `mode` |
| D2 | `standby` por defecto | **Decidido: 0** (opt-in por config) |
| D3 | ¿La membresía dinámica sobrevive un reinicio? | **Decidido: sí**, archivo `membership.json` (§4.7) |
| D4 | ¿`/recycle` pasa a ser fan-out de swaps MBB? | Recomendado sí, mismo contrato externo |
| D5 | ¿Dónde se declaran los verbos nuevos? | **Decidido con el relay**: `capabilities.exits` queda en `true`; sibling `capabilities.exit_control` (ausente = legacy) |
| D6 | Default de `?drain` en `DELETE /exit/<id>` | **Decidido con el relay**: `drain=true` (no corta respuestas a mitad de stream); `drain=false` disponible |

## 10. Specs propuestas (borrador, a congelar con el dueño)

- S1. `POST /exits` agrega salidas en caliente: acepta, responde `202` y las
  salidas nuevas aparecen en `GET /exits` sanas; las existentes no se tocan.
- S2. `DELETE /exit/<id>` da de baja una salida drenando sus streams (tope
  120 s) y liberando el slot; si es la última usable responde `409 no_standby`.
- S3. `POST /swap` make-before-break: la salida nueva queda usable antes de
  cerrar la vieja; los streams vivos de la vieja no se cortan antes del tope.
- S4. Si el enrolamiento del reemplazo falla, el swap aborta y la salida vieja
  sigue sirviendo (capacidad sin cambios).
- S5. Con `standby >= 1`, el swap promueve la reserva sin enrolar en el camino
  crítico; la capacidad nunca baja de `desired`.
- S6. Dos swaps sobre salidas distintas corren en paralelo; sobre la misma
  salida el segundo responde `409 swap_in_progress`.
- S7. `/recycle` conserva su contrato y rota todas las salidas como fan-out de
  swaps MBB.
- S8. `/health` y `/exits` conservan el formato de `exits[]` y las claves
  existentes; `standby[]` y `desired` son aditivas.
- S9. `POST /swap` sigue rechazando `unknown_exit`, `no_standby` y métodos no
  POST con los códigos actuales.
- S10. El pool WireGuard expone swap, alta y baja con el mismo contrato.
- S11. La membresía sobrevive el reinicio: un alta/baja aceptada se guarda en
  `membership.json`; al arrancar con archivo válido manda su `desired`; con
  archivo inválido o ausente arranca con `pool_size` del config y no falla.
- S12. Si el guardado falla, la API responde `500 state_write_failed` y el pool
  no cambia (ni en memoria).
- S13. `DELETE /exit/<id>?drain=false` corta solo los streams de esa salida.
  El default es `drain=true`.
- S14. `/health` conserva `capabilities.exits === true` booleano exacto y
  declara alternativas aditivas en `capabilities.exit_control` (`add`,
  `remove`, `swap_modes`, `standby`); `exit_control` ausente = legacy para los
  verbos nuevos.

## 11. Log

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
  en `/health` (ausente = legacy). Aceptado y reflejado en §4.2, §4.3, §5.1.
- L5 (confirmación del relay): parser tolera claves aditivas y estados
  `starting`/`removing` (solo `healthy|in_use` son elegibles); pide mantener
  `capabilities.exits === true` y declarar los verbos nuevos como claves
  hermanas bajo `capabilities` (venía de reemplazarlo por un objeto y apagar el
  routing preferido); confirma default `drain=true`; no necesita resultado por
  pedido: pollea `/exits`. Compromisos suyos: `sweepTargets` sumará `removing`
  y no elegirá `starting`; el rechazo de reciclado tratará `removing` como
  `draining`. Reflejado en §5.1, §7 (R1/R1b), §9 (D5/D6), §10 (S14).
