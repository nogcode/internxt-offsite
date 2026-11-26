# internxt-offsite: guía de usuario

Copia off-site de los datos del NAS en una cuenta Internxt, con restic a través
del proxy WebDAV oficial de Internxt. Esta guía cubre instalación, configuración,
operación y recuperación. La especificación técnica está en ADR-002, fuera del
repositorio.

## Convenciones

- `BASE` es el `base_dir` de la configuración. Los ejemplos usan
  `/srv/internxt-offsite`; sustitúyelo por tu ruta real.
- Todos los comandos se ejecutan como root por SSH.
- Dos variables evitan repetir rutas:

```sh
export BASE=/srv/internxt-offsite
export INTERNXT_OFFSITE_CONFIG=$BASE/etc/config.toml
$BASE/bin/internxt-offsite status
```

- `-c RUTA` y `INTERNXT_OFFSITE_CONFIG` son equivalentes. `-c` va antes del
  comando, nunca después.

## 1. Requisitos

- [ ] NAS NAS con NAS en x86_64, con acceso SSH como root.
- [ ] Docker (Container Manager) con `docker compose` v2.21 o superior, usable como root.
      Compruébalo con `docker compose version --short`; una versión anterior hace
      fallar `doctor` con `docker compose ps: json: cannot unmarshal array ...`.
- [ ] Volúmenes Btrfs para las fuentes con `snapshot = "btrfs"`.
- [ ] Binario `internxt-offsite` linux/amd64. `install` descarga `restic` 0.19.1 y
      `rclone` 1.76.0 con sha256 comprobado; si el NAS no tiene red, cópialos tú a `BASE/bin/`.
- [ ] Imagen `internxt/webdav:v1.6.10` fijada por digest (ADR-002 §2).
- [ ] Cuenta Internxt con 2FA: correo, contraseña, secreto TOTP, códigos de
      recuperación y mnemónico. El mnemónico se exporta desde la web; nunca con `whoami`.
- [ ] Cuenta Healthchecks.io con los 5 checks de la sección 6.
- [ ] Gestor de contraseñas para `restic.pw` y el kit de escrow.
- [ ] Para escrow: 2 YubiKey 5C con PIV y PIN, y `age-plugin-yubikey` en la
      máquina que exporta.

## 2. Instalación

`install` prepara la disposición. Los secretos y los hooks (opcionales) se crean a mano.

### 2.1 Instalar la disposición

En el repositorio, en una máquina Linux x86_64, compila el binario:

```sh
make build        # produce bin/internxt-offsite (linux/amd64 en un equipo x86_64)
```

Copia `bin/internxt-offsite` al NAS y, como root, ejecuta:

```sh
./internxt-offsite install --base-dir /srv/internxt-offsite
```

`install` es idempotente: puedes repetirlo sin riesgo. Hace lo siguiente:

- deja `BASE` en 0755 y crea `bin/`, `etc/`, `etc/hooks/`, `proxy/`, `logs/`,
  `escrow/` (0755) y `secrets/`, `proxy-home/`, `state/`, `cache/`, `tmp/`,
  `restore/` (0700);
- copia su propio binario a `BASE/bin/internxt-offsite`;
- descarga `restic` 0.19.1 y `rclone` 1.76.0 de sus publicadores y comprueba el
  sha256 antes de instalarlos. Si la comprobación falla, no toca nada. Necesita red;
- escribe `etc/compose.yaml` y `proxy/entrypoint.sh` desde el propio binario;
- crea `etc/config.toml` inicial si no existe: sin sets ni destinatarios de
  escrow, que completa `config`. Un `config.toml` existente se conserva;
- comprueba que los binarios, `etc/config.toml`, `etc/compose.yaml`,
  `proxy/entrypoint.sh` y sus directorios hasta `BASE` sean de root y sin
  escritura de grupo u otros. Si no, falla: `tick` los ejecuta como root.
  `doctor` repite la comprobación (línea `base_dir`);
- imprime los pasos siguientes.

`install` no crea secretos ni hooks: sigue con 2.2 y 2.3.
Todo el árbol es para root. El tool no respalda `BASE` ni `BASE/secrets`.
No pongas `BASE` dentro de una carpeta compartida de NAS (las ACL no se comprueban).

### 2.2 Secretos

Crea cada fichero con `umask 077` antes de escribir el secreto.

| Fichero | Contenido | Obligatorio |
|---|---|---|
| `secrets/internxt.env` | líneas `CLAVE='valor'` (formato abajo) | sí |
| `secrets/webdav.pw` | una línea: contraseña del proxy WebDAV local, sin `:` | sí |
| `secrets/restic.pw` | una línea: contraseña de restic (cifra los dos repos) | sí |
| `secrets/hc.url` (nombre libre bajo `secrets/`) | una línea por check (sección 6) | sí, si `notify.type = "healthchecks"` |

```sh
umask 077
cd "$BASE/secrets"
openssl rand -base64 32 > restic.pw     # copia YA esta línea al gestor de contraseñas
openssl rand -base64 24 > webdav.pw
```

`secrets/internxt.env`:

```sh
INXT_USER='usuario-en-minusculas@ejemplo.com'
INXT_PASSWORD='contraseña de Internxt'
INXT_OTPTOKEN='SECRETO_TOTP_EN_BASE32'   # vacío si no usas TOTP
OFFSITE_FOLDER_UUID=''                   # opcional; vacío = raíz de la unidad
```

No uses comillas simples dentro de los valores. `INXT_OTPTOKEN` es el secreto
TOTP, no el código de 6 dígitos.

`secrets/hc.url`: ver sección 6.

> Si pierdes `restic.pw`, pierdes los datos. Guárdala antes del primer `init`.

### 2.3 Hooks (opcionales)

Un set puede tener `pre_hook` (antes del snapshot) y `post_hook` (después), con rutas
relativas a `BASE` sin `..`, por ejemplo `etc/hooks/pre.sh`. La herramienta no trae
ninguno: los escribes tú para lo que el set necesite, como parar o volcar una app.

- Propiedad y modo: el script y cada directorio desde él hasta `BASE` deben ser de
  root y sin escritura de grupo ni de otros. Si no, el hook no se ejecuta y se informa como fallo.
- Entorno: `PATH` fijo (`/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin`),
  `HOME` y estas variables: `SET_NAME`, `SET_PATHS` (rutas del set separadas por `:`),
  `SNAPSHOT_PATH` (rutas que restic va a respaldar; en btrfs, dentro del snapshot),
  `BASE_DIR` y `STATE_DIR`. `post_hook` recibe además `HOOK_RESULT`: `ok` o `fail`.
- Si `pre_hook` falla, el set no se respalda y `post_hook` corre igualmente, con `HOOK_RESULT=fail`.
- `hook_timeout` por set (por defecto 30 min). Al expirar se mata el hook y se informa como fallo.
- Con `snapshot = "btrfs"`, `post_hook` corre en cuanto el snapshot está tomado, antes de
  subir nada. Sin btrfs, corre al terminar el backup.

## 3. Configuración

### 3.1 Asistente `config`

```sh
$BASE/bin/internxt-offsite config
```

| Tecla | Edita |
|---|---|
| `e` | `base_dir`, `drift_roots`, `drift_ignore`, `proxy.image`, modo papelera, `seed.tranche_target`, retención por defecto |
| `r` | repos: nombre y carpeta dentro de Internxt (p. ej. `offsite/restic-crit`) |
| `s` | sets: nombre, repo, orden, rutas, exclusiones, `btrfs`, hooks, sanity, retención propia |
| `c` | cron de `run`, `verify` y `maintenance` |
| `b` | `bandwidth.timetable` (sintaxis de rclone `--bwlimit`) y conexiones (1-8) |
| `n` | notificador (`healthchecks` o `none`) y fichero de URLs |
| `y` | destinatarios de escrow (`age1yubikey1...`) |
| `w` | valida y escribe `etc/config.toml` (0600); `q` sale sin guardar |

Reglas del asistente: Enter mantiene el valor entre corchetes; `-` borra un valor
opcional. Si la configuración no valida, muestra `Not written:` con
`fichero:línea` y sigue en el menú. La configuración no admite secretos en
línea: va en `secrets/`.

### 3.2 Ejemplo

Parte de `examples/config.example.toml`. Si prefieres copiarlo y editarlo en vez
de usar el asistente, sustituye todos los `<...>` y `/srv`.

| Clave | Valor de ejemplo | Nota |
|---|---|---|
| `general.base_dir` | `BASE` | absoluto; nunca se respalda |
| `general.drift_roots` | `["/srv"]` | cada entrada de primer nivel debe estar en un set, en la lista de nunca o en `drift_ignore` |
| `proxy.image` | `internxt/webdav:v1.6.10@sha256:<digest>` | digest obligatorio (ADR-002 §2) |
| `repos.crit` / `repos.main` | `offsite/restic-crit` / `offsite/restic-main` | dos repos, una contraseña |
| `bandwidth.timetable` | `"00:00,25M"` | cap de subida |
| `seed.tranche_target` | `"20h"` | tamaño de cada tramo del seed |
| `retention.default` | 14 / 4 / 12 / 2 | diario / semanal / mensual / anual |
| `[[set]] photos` | repo `main`, orden 2, `btrfs`, sanity; hooks comentados | copia el bloque de `examples/config.example.toml` |
| `notify` | `healthchecks`, `secrets/hc.url`, `exit-code` | el único payload permitido |
| `escrow.recipients` | dos `age1yubikey1...` | claves públicas, no secretos |

Sanity de un set: el set **no se respalda** (y el run acaba en exit 3) si la
fuente está vacía, tiene menos archivos o bytes que `min_files`/`min_bytes`, o
encoge más de `max_shrink_pct` % respecto al último éxito.

## 4. Primer arranque

### 4.1 Preflight

```sh
$BASE/bin/internxt-offsite doctor
```

Comprueba: configuración, versiones de restic y rclone, modos y dueño de
`secrets/`, marcador `AUTH_FAILED`, proxy y su configuración (host `0.0.0.0`,
papelera), listado de la raíz de Drive (entitlement), cuota, repos y rutas
btrfs. Antes de `init`, los repos aparecen como `FAIL ... not initialised`
y el resultado es exit 1. `doctor` deja el proxy levantado.

### 4.2 Crear repos (una sola vez)

```sh
$BASE/bin/internxt-offsite init crit
$BASE/bin/internxt-offsite init main
```

`init` falla sin tocar nada si el repo ya existe. `run` nunca crea un repo.
Vuelve a ejecutar `doctor`: los repos deben salir con `0 snapshots`.

### 4.3 Primer backup

Dos opciones:

1. Esperar al `tick` de las 04:30 (recomendado si no vas a vigilar).
2. Lanzarlo a mano. Un `run` manual no envía el ping diario, pero usa la misma
   ventana (hasta las 03:30 del día siguiente). Si la sesión SSH puede caerse,
   usa `nohup`: SIGHUP mata el proceso y deja un tramo a medias.

```sh
mkdir -p "$BASE/logs"
nohup $BASE/bin/internxt-offsite run > "$BASE/logs/primer-run.txt" 2>&1 &
```

### 4.4 Qué esperar en la salida del seed

| Línea (formato real) | Significa |
|---|---|
| `SEED  set X: dry run would add N bytes` | dimensionado del set; se fija el plan de tramos |
| `SEED  set X: tranche k/N started, about T` | empieza el tramo k de N |
| `OK    set X: snapshot ID, ..., tranche k/N` | el tramo quedó subido y tiene snapshot |
| `SEED  set X: tranche k/N needs about T, R left in the window; next run` | no cabe en la ventana; sigue en la próxima ejecución |
| `SEED  set X: window ended in tranche k/N; about B bytes to upload again` | corte a las 03:30; B bytes huérfanos se vuelven a subir |
| `SKIP  set X: no seed tranches this run (window closed or quota gate)` | sin tramos en esta ejecución |
| `FAIL  quota: P% of the plan used: no new seed tranches` | cuota por encima del 85 % |
| `OK    repo R read-back: ... packs unverified` | lectura de verificación de lo subido |

### 4.5 Cómo avanza el seed

- Cada set se parte en **tramos** de unas `seed.tranche_target` horas de subida
  a la velocidad medida. Cada tramo produce un snapshot `seed-partial`; el último
  queda como `seed-complete`.
- Cada noche (04:30) la ejecución hace primero las incrementales de lo ya
  admitido y después añade tramos mientras quepan en la ventana, que cierra a
  las 03:30 (una hora antes de la siguiente ejecución).
- Orden: por `order` y después por nombre. Pon `crit` primero (orden más bajo).
- Cuota: por encima del 85 % no se admiten tramos nuevos (exit 12). Por encima
  del 95 % solo corre el repo del primer set en orden (normalmente `crit`).
- El corte de la ventana interrumpe el tramo en curso. Lo subido desde el último
  guardado del índice (unos 10 min) queda huérfano y se sube otra vez. `status`
  muestra el presupuesto acumulado.
- El seed está completo cuando todos los tramos están subidos y todos los packs
  leídos de vuelta. `status` muestra `seed-complete (N/N)` y `unverified packs: 0`.

### 4.6 Durante el seed

- [ ] No actualices NAS. Una actualización de NAS reinicia el NAS.
- [ ] No cambies las rutas de un set. El plan de tramos guardado se niega a
      reutilizarse con otras rutas (`built for paths ...; delete ... to replan`).
- [ ] No ejecutes `forget` ni `prune`: el tool los rechaza hasta el seed completo.
- [ ] Revisa `status` cada semana: cuota, tramos, presupuesto huérfano.

## 5. Programador de tareas de NAS

Una sola entrada, cada 15 minutos, como root (`install` la imprime con tu ruta):

```sh
PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin /srv/internxt-offsite/bin/internxt-offsite -c /srv/internxt-offsite/etc/config.toml tick >> /srv/internxt-offsite/logs/tick.log 2>&1
```

- El `PATH` fijo evita que el programador dé otro distinto del de tu sesión SSH:
  `tick` llama a `docker` y a `btrfs`. Comprueba que ambos estén en él con
  `PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin command -v docker btrfs`.
- `logs/tick.log` guarda las líneas `FAIL`, `CRIT` y `ALERT` de cada ejecución.
  No rota; un `tick` sin nada que hacer no escribe nada.

- Los nombres de menú del Programador de NAS no están verificados: crea una
  tarea de script como root con periodicidad cada 15 minutos.
- `tick` no hace nada si no toca. Sale con 0 y no envía ping.
- Si otra acción tiene el lock, `tick` imprime `SKIP  tick: another run holds the lock` y sale con 0.

| Acción | Cuándo (defaults de `[schedule]`) | Qué hace |
|---|---|---|
| `run` | `30 4 * * *`: diario a las 04:30 | incrementales y tramos del seed hasta las 03:30 |
| `verify` | `0 6 * * 0`: domingos a las 06:00 | read-back, check y subconjunto semanal (sección 9) |
| `maintenance` | `0 7 * * 0` y día ≤ 7: primer domingo a las 07:00 | forget, prune y drill; nunca durante el seed |

Si una ejecución termina por transporte (exit 10) o un set falla con un error
fatal de restic, `tick` la reintenta a los 30 min con una conexión menos. Como
mucho 3 abortos por ranura. Un bloqueo (exit 11) se reintenta una vez a los 30 min.

## 6. Alertas Healthchecks

### 6.1 Checks

| Check | Periodo / gracia | Ping | Alerta si |
|---|---|---|---|
| `daily` | 1 d / 6 h (ADR: 30 h de gracia durante el seed) | inicio y resultado de `run` desde `tick` (no desde `run` manual) | resultado distinto de 0, o no llega ping (NAS apagado o tarea perdida) |
| `seed` | 1 d (sugerido) / 4 d | al confirmarse cada tramo; con el seed completo, en cada backup de un set que crea snapshot | 4 días sin ningún ping de `seed` |
| `verify` | 7 d / 2 d | inicio y resultado de la verificación semanal (también la del domingo dentro del seed) | error de check o de read-back, subconjunto atrasado |
| `monthly` | 31 d / 7 d | inicio y resultado de `maintenance` | forget, prune o drill con error, o no ejecutado |
| `tripwire` | 1 d / 6 h (sugerido) | en cada `run`: 0 si limpio, 13 si bloquea, 1 si su propio chequeo falla | borrados bloqueados (sección 8) |

El ADR fija las gracias; los periodos de `seed` y `tripwire` son sugerencias.

Tras el seed, el check `seed` se mantiene en verde con cada backup diario: no hay que pausarlo.

### 6.2 Fichero de URLs

`secrets/hc.url`, una línea por check, modo 0600:

```text
daily https://hc-ping.com/<uuid>
verify https://hc-ping.com/<uuid>
monthly https://hc-ping.com/<uuid>
tripwire https://hc-ping.com/<uuid>
seed https://hc-ping.com/<uuid>
```

- Nombres de check válidos: `daily`, `verify`, `monthly`, `tripwire`, `seed`.
- `daily` es obligatorio. Las URL deben ser https, sin query ni fragmento.
- Un check sin URL no se pinga y deja un `WARN notify` en la salida. No cambia el exit code.
- Un fichero con modo distinto de 0600 hace que `doctor` falle.

### 6.3 Payload

Los pings solo llevan el código de salida en el cuerpo (`0`, `1`, `3`, `10`...).
Los pings de inicio van vacíos. No se envían rutas, nombres de sets ni mensajes de error.

## 7. Códigos de salida

| Código | Significado | Qué hacer |
|---|---|---|
| 0 | OK | nada |
| 1 | Error: forget o prune rechazados, read-back o check con `CRIT`, drill o escrow con diferencias, contraseña de restic incorrecta (restic 12), restic 1 sin transporte | `status` muestra el error de cada informe; las líneas `FAIL` y `CRIT` completas están en `logs/tick.log`; ver secciones 9 y 10 |
| 2 | Uso o configuración inválida | `config` para corregir; `-h` para la sintaxis; `forget --force` sin terminal (10.1) |
| 3 | Parcial: algún set falló (fuente ilegible, drift, sanity, hook, restic 3) | `status` o `logs/tick.log`: línea `FAIL` del set; corrige la causa y vuelve a ejecutar `run <set>` |
| 10 | Transporte: proxy caído, red, 5xx, `proxy not ready` | `proxy status`; `tick` reintenta a los 30 min |
| 11 | Bloqueado: otra acción tiene el lock, o restic reporta un lock | espera a que termine; `status` muestra si hay algo en curso |
| 12 | Cuota: por encima del 85 %, sin tramos nuevos | revisa la cuota en Internxt; no fuerces nada |
| 13 | Tripwire: borrados bloqueados | sección 8 |
| 14 | Autenticación o entitlement: `AUTH_FAILED`, 401/402, `basic auth rejected` | corrige `secrets/internxt.env` o la cuenta; luego `proxy up` (sección 12) |

## 8. Tripwire

El tripwire audita cada `run` y bloquea `forget` y `prune` si encuentra algo
que no encaja con lo que la herramienta hizo. No bloquea los backups.

### 8.1 Cómo reconocerlo

- En `logs/tick.log` (o en la salida de un `run` manual): `ALERT tripwire: <motivo>`, y después
  `WARN  tripwire: forget and prune blocked: ...; investigate, then touch .../state/tripwire.ack`.
- En Healthchecks: el check `tripwire` recibe `/13`.
- En `forget`/`prune`: `FAIL  tripwire: deletes blocked: ...` y exit 13.
- En `status`: `tripwire: deletes BLOCKED` seguido de los motivos.

### 8.2 Motivos y qué hacer

| Motivo (texto) | Significado | Qué hacer |
|---|---|---|
| `snapshot ... not made by this tool: dated ..., in the future` | snapshot con fecha futura | trátalo como incidente hasta explicarlo |
| `snapshot ... not made by this tool: host "x"` / `unknown tag` / `paths ... are not set X's` | snapshot con host, etiqueta o rutas ajenas | igual que el anterior |
| `N of M recorded snapshots of set X disappeared outside the tool's forget` | snapshots desaparecidos fuera de `forget` | investiga; si fue una acción tuya, reconócelo |
| `pack count dropped from A to B outside a prune` | menos packs sin un `prune` | investiga; el umbral es el 2 % |
| `used space dropped from ... GiB outside a prune` | uso bajó más del 2 % (y al menos 50 GiB) | investiga; puede ser papelera de Internxt |
| `proxy delete mode: ...` | el proxy no está en modo papelera | corrige y reinicia (abajo). **El ack no basta** |
| `trash: repo-looking folder/file ...` | objetos de un repo en la papelera, pasadas las 72 h tras un borrado propio | revisa la papelera en la web de Internxt antes de reconocer |

Las alertas de sonda (`... probe failed`) avisan pero no bloquean.

### 8.3 Reconocer (ack)

1. Investiga la causa. Si es el modo del proxy, corrígelo: `proxy down` y luego `proxy up`.
2. Reconoce:

   ```sh
   touch $BASE/state/tripwire.ack
   ```

3. La siguiente auditoría (el próximo `run` o un `forget`) quita el bloqueo, borra
   `state/last.json` y toma el estado actual como nuevo normal.
4. Comprueba con `status`: `tripwire: deletes allowed`.

No reconozcas sin entender el motivo. El ack solo vale si su fecha es posterior al último motivo.

## 9. Verificación y simulacro

| Verificación | Cuándo | Qué comprueba | Salida correcta |
|---|---|---|---|
| read-back | cada `run` (seed: barrido con presupuesto diario) | cada pack nuevo se descarga y su sha256 coincide con su nombre | `OK    repo R read-back: N packs and M index/snapshot files match, K packs unverified` |
| check | cada `run` después del seed; cada `verify` | estructura de metadatos de restic | `OK    repo R check: structure consistent` |
| verify semanal | domingos 06:00 (o dentro del seed) | read-back, check y subconjunto `n/T` | `read-data n/T: passed, coverage age X of T weeks` |
| drill | `maintenance` (tras el seed) o a mano | restaura una muestra a `restore/` y la compara con el origen | `OK    drill set X: ... N files equal the source` |
| escrow | dentro del drill | config y keys de cada repo frente a la copia del kit | `OK    escrow R: config and keys equal the escrow copy` |

`CRIT` significa un fichero remoto cuyo sha256 no coincide con su nombre. Es
corrupción: investiga antes de borrar nada (no ejecutes `forget` ni `prune`
hasta tenerlo claro). La reparación es manual, con restic (`repair packs`).

- `verify.full_read` lista los repos que se leen enteros cada semana.
- `drill` no necesita el seed completo: funciona a mano en cualquier momento.
- Sin copia de escrow, el drill avisa `no escrow copy to compare: run escrow export`.

Simulacro manual:

```sh
$BASE/bin/internxt-offsite verify
$BASE/bin/internxt-offsite drill
```

## 10. Retención

- Política por defecto: 14 diarios, 4 semanales, 12 mensuales, 2 anuales. Un set
  puede tener la suya propia con `retention = { ... }` en su `[[set]]`; reemplaza la entera.
- Durante el seed no se borra nada.
- `forget` nunca borra un snapshot con la etiqueta `pre-upgrade` (la pones tú, con restic).
- Tras el seed, `maintenance` (primer domingo, 07:00) ejecuta `forget` por set,
  después `prune` solo de packs sin uso (`--max-repack-size 0`, nunca reempaqueta)
  y después `drill`.
- Tras cada `prune` sale el espacio sin uso. Si pasa del 15 % (`WARN unused space`),
  ejecuta una vez a mano `prune --max-repack-size 20G`: reempaqueta como mucho
  20 GiB (descarga y vuelve a subir). Pasa por los mismos frenos (tripwire y seed).

### 10.1 El primer forget necesita confirmación

El primer forget tras el seed casi siempre necesita `--force`. Además, en un terminal
hay que escribir una frase.

```sh
$BASE/bin/internxt-offsite forget          # aplica los sets que pasan el 25 % y rechaza el resto
$BASE/bin/internxt-offsite forget --force  # en un terminal, confirma cada set que lo supera
$BASE/bin/internxt-offsite prune
```

Primero ejecuta `forget` sin `--force` y lee las líneas `FAIL forget set X`, que
indican cuántos snapshots se borrarían (`N of T`). Después decide.

Con `--force`, la herramienta pregunta solo por los sets que superan el 25 %:

```text
set X (repo R): forget would remove N snapshots and keep K, more than 25% lost.
Type "forget X N" to continue:
```

- Para confirmar, escribe exactamente `forget X N` (mismo set, mismo N) y pulsa Enter.
  Cualquier otra respuesta, incluida una línea vacía o el fin de la entrada, omite
  ese set: `FAIL  forget set X: ... not confirmed; set skipped`. Los demás sets se
  aplican igual, y el comando sale con 1.
- Sin terminal (cron, scripts), `forget --force` sale con 2 antes de tocar nada.
- Mientras espera la respuesta, el comando retiene el bloqueo y el `tick` de esa hora
  sale con 11. No lo dejes esperando: Ctrl-C o Enter omiten el set.
- Los sets que no superan el 25 % no piden nada, con o sin `--force`.

Por qué: el seed crea un snapshot por tramo. La política por defecto conserva
como mucho 32 (14 + 4 + 12 + 2), así que el primer `forget` borra casi todo el
seed de golpe. El tool no tiene un `forget` anterior con el que comparar, y
compara con el total: si pierde más del 25 % lo rechaza. Ese freno existe para
un error de política o de etiquetas que vaciaría el historial, y el primer
forget tiene exactamente esa forma.

- A partir del primero, cada `forget` se compara con lo que dejó el anterior. El
  mensual funciona sin intervención.
- `tick` y `maintenance` nunca confirman. Si no haces el `forget --force` antes del
  primer domingo mensual, el check `monthly` se pondrá en rojo una vez. Es lo esperado.

Mientras el tripwire esté bloqueado, `forget` y `prune` salen con 13.

## 11. Escrow con YubiKey

El kit contiene lo necesario para restaurar sin el NAS: contraseña de restic,
credenciales de Internxt, mnemónico, códigos de recuperación, versiones, runbook
y copia de la config y las keys de cada repo. Va cifrado con `age` a las dos YubiKey.

1. **Destinatarios.** Pon las dos claves públicas `age1yubikey1...` en
   `escrow.recipients` (asistente, opción `y`).
2. **Exportar** (necesita terminal interactiva):

   ```sh
   $BASE/bin/internxt-offsite escrow export            # salida: $BASE/escrow/kit-AAAA-MM-DD.tar.age
   $BASE/bin/internxt-offsite escrow export -o RUTA.tar.age
   ```

   Pide, sin eco y dos veces cada una: los códigos de recuperación (una línea) y el
   mnemónico. El kit se arma en memoria; a disco solo llega el cifrado, con modo
   0600. Al terminar muestra su sha256.
3. **Copia fuera del NAS.** Guarda el kit y su sha256 en el gestor de contraseñas
   o en un equipo de confianza. Un kit que solo vive en el NAS no sirve si el NAS se pierde.
4. **Probar.** Con una YubiKey insertada:

   ```sh
   $BASE/bin/internxt-offsite escrow test                       # último kit de $BASE/escrow
   $BASE/bin/internxt-offsite escrow test -i identidad.txt RUTA.tar.age   # sin YubiKey
   ```

   Muestra `OK` por miembro y `N members match the manifest`. Repite el test con
   cada YubiKey por separado.
5. **Reexportar** cuando cambien repos, credenciales o la contraseña de restic.
   Hasta entonces, el drill avisa de que falta la copia de comparación.

El simulacro anual de DR (sección 12.3) es la prueba completa: restaurar en otra máquina con solo el kit.

## 12. Operación rutinaria

### 12.1 Estado

```sh
$BASE/bin/internxt-offsite status
```

Muestra: última ejecución y código de cada acción, últimos informes (con su
error si el código no es 0), progreso
del seed por set, presupuesto huérfano, cuota, cobertura de verificación,
packs sin verificar y estado del tripwire. Los informes viven en
`logs/runs/` (200 últimos), solo en el NAS.

### 12.2 Proxy

```sh
$BASE/bin/internxt-offsite proxy status   # 0 si corre; 10 si no; 14 si AUTH_FAILED
$BASE/bin/internxt-offsite proxy up
$BASE/bin/internxt-offsite proxy down
```

- `AUTH_FAILED`: el proxy dejó de poder iniciar sesión. Corrige
  `secrets/internxt.env` o la cuenta y ejecuta `proxy up`. Un corte de red también
  puede dejar el marcador; si el WebDAV responde, la herramienta lo acepta.
- Mientras `AUTH_FAILED` esté activo, los ticks no reinician el proxy, así no se repiten logins.
- Tras cambiar `secrets/webdav.pw`: `proxy down` y luego `proxy up`.

### 12.3 Calendario

| Cuándo | Hacer |
|---|---|
| Diario | nada; atender una alerta de `daily` |
| Semanal | `status`; comprobar que no hay checks en rojo |
| Mensual (tras el primer domingo) | revisar el check `monthly`; tras el primer `forget --force` debe quedar en verde |
| Mensual manual | entrar en la web de Internxt (recomendación del ADR §10; la herramienta no lo avisa) |
| Trimestral | revisar el aviso de espacio sin uso (sección 10) |
| Anual | simulacro de DR: restaurar en otra máquina con el kit y ambas YubiKey |

Durante el seed, no actualices NAS.

## 13. Restauración rápida

- `drill` demuestra que una muestra de cada set se puede restaurar y compararse
  con su origen. No restaura nada de forma real.
- La herramienta no tiene comando de restauración. Una restauración real usa
  restic contra el mismo proxy. Sigue el runbook de DR (`docs/runbook-dr.md`)
  y el `RUNBOOK.txt` dentro de cada kit de escrow.
- Orden de recuperación: `crit` primero y después el resto por `order` (runbook, secciones 6 y 7).
- Pérdida del NAS: la recuperación necesita solo el kit de escrow (con sus
  YubiKey) y una máquina con Docker. El kit ya contiene la contraseña de restic.

## 14. Estado de M8 y pendientes conocidos

Revisa esta sección tras cada cambio de código. Si algo queda resuelto, bórralo.

- **Instalador** (`install`): probado en local, pendiente de probar en el NAS.
  Criterio de M8: una instalación limpia en el NAS pasa `doctor`.
- **Por verificar en NAS**: que `docker` y `btrfs` estén en el PATH fijo de
  `tick` y de los hooks (`/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin`),
  y los nombres de menú del Programador de tareas.
