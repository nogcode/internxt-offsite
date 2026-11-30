# internxt-offsite: guía de usuario

Copia off-site del NAS en Internxt: restic → `rclone serve restic --stdio --append-only` →
backend nativo `internxt` de rclone. Decisión y pruebas: ADR-003 "Transporte nativo" (vault).
Pruebas de punta a punta antes de producción: `docs/pruebas-manuales.md`.

## Convenciones

- `BASE` es el `base_dir` de la configuración (en los ejemplos, `/srv/internxt-offsite`).
- Todo se ejecuta como root por SSH. rclone no está en el `PATH` del NAS: usa `$BASE/bin/rclone`.
- `-c RUTA` equivale a `INTERNXT_OFFSITE_CONFIG` y va antes del comando. Sin ninguno de los dos,
  la config sale del binario real, con symlinks resueltos: `$BASE/bin/internxt-offsite` lee
  `$BASE/etc/config.toml`, nunca la del directorio actual. Con `go run` o un binario fuera de
  `$BASE/bin` hace falta `-c`:

```sh
export BASE=/srv/internxt-offsite
export INTERNXT_OFFSITE_CONFIG=$BASE/etc/config.toml
$BASE/bin/internxt-offsite status
```

## 1. Requisitos

- [ ] NAS o servidor Linux x86_64 con Btrfs, SSH como root.
- [ ] `btrfs-progs` en el `PATH` del programador (sección 5) para los sets `snapshot = "btrfs"`.
- [ ] Binario `internxt-offsite` linux/amd64. `install` descarga `restic` 0.19.1 y
      `rclone` 1.76.0 con sha256 comprobado; sin red, cópialos tú a `BASE/bin/`.
- [ ] Docker **no** es requisito de la herramienta: solo lo usan tus servicios y los hooks que lo llamen.
- [ ] Cuenta Internxt con acceso de rclone (la Ultimate lo tiene) y 2FA. El email, la
      contraseña y los códigos de recuperación del 2FA se guardan aparte: el kit de escrow no los lleva.
- [ ] Healthchecks.io con los 5 checks de la sección 6.
- [ ] Gestor de contraseñas para `restic.pw` y el kit de escrow.
- [ ] Escrow: 2 YubiKey 5C con PIV y PIN, y `age-plugin-yubikey` en la máquina que exporta.
- [ ] Requisitos de portabilidad (sección 14), antes del primer seed.

## 2. Instalación

### 2.1 Instalar la disposición

```sh
make build                                                   # en el repo: bin/internxt-offsite
./internxt-offsite install --base-dir /srv/internxt-offsite   # en el NAS, como root
```

En vez de `make build` vale el binario de una release (`internxt-offsite-linux-amd64`, o `-arm64`)
si antes pasa `sha256sum -c SHA256SUMS --ignore-missing`.

`install` es idempotente:

- crea `bin/`, `etc/`, `etc/hooks/`, `escrow/` (0755) y `secrets/`, `state/`, `logs/`,
  `cache/`, `tmp/`, `restore/` (0700), y corrige el modo de los que ya existen; copia su binario a `bin/`;
- descarga restic y rclone y comprueba su sha256 antes de instalar nada;
- escribe un `etc/config.toml` inicial si no existe (sin sets ni destinatarios); uno existente se conserva;
- falla si `bin/internxt-offsite`, `bin/restic`, `bin/rclone`, `etc/config.toml` o sus
  directorios hasta `BASE` no son de root o tienen escritura de grupo u otros (`tick` los ejecuta como root);
- imprime los pasos siguientes.

`BASE` es absoluto y sin espacios, comillas, `\` ni comas: restic parte en ellos la ruta de `bin/rclone`.

El tool no respalda `BASE`. No pongas `BASE` dentro de una carpeta compartida del NAS (las ACL no se comprueban).

### 2.2 Secretos

`secrets/` es 0700; cada fichero, de root y no más abierto que 0600 (0600 o 0400).

| Fichero | Contenido | Quién lo crea |
|---|---|---|
| `secrets/restic.pw` | una línea: contraseña de restic (cifra los dos repos) | tú |
| `secrets/hc.url` (nombre libre bajo `secrets/`) | una línea por check (6.2) | tú, si `notify.type = "healthchecks"` |
| `secrets/rclone.conf` | `[inxt]`, `type = internxt`: email, contraseña ofuscada, mnemonic y token | el login (2.3). 0600 y **con escritura**: rclone reescribe el token en cada uso |

```sh
umask 077
openssl rand -base64 32 > "$BASE/secrets/restic.pw"   # cópiala YA al gestor de contraseñas
```

- Si pierdes `restic.pw`, pierdes los datos.
- `rclone.conf` da acceso completo a la cuenta Internxt. No lo copies fuera del NAS.

### 2.3 Login de Internxt

```sh
$BASE/bin/internxt-offsite config      # Internxt login
```

Necesita `install` antes. Usa el `base_dir` del asistente (`General`), aunque aún no esté guardado.

| Situación | El asistente pregunta | Ejecuta (sin mostrar nada de rclone) |
|---|---|---|
| No hay `secrets/rclone.conf` | `email`, `password` (sin eco en un terminal), `2FA code` | `rclone config create inxt internxt --all --no-output` |
| Ya hay un `[inxt]` válido | solo `2FA code` | `rclone config reconnect inxt:` |
| El conf no es 0600 o su `[inxt]` no es `internxt` | nada: `...; login not started (for a new login, move the file away and choose Internxt login again)` | — |

- `2FA code` en blanco si la cuenta no tiene 2FA. Un email o contraseña en blanco cancela sin ejecutar nada.
- Una contraseña con espacios al principio o al final, o que no es UTF-8, no inicia el login (`login not started: ...`): rclone no la recibiría igual.
- Las respuestas van a rclone por su entrada estándar: la contraseña no aparece en la lista de procesos ni en pantalla. rclone tiene 2 minutos.
- Luego `logging in...` y una línea: `login OK` (conf comprobado y remote listado), `login failed: <motivo>` si falla rclone, o el error de la comprobación (p. ej. `rclone lsjson: ...`).
- Si falla el primer login, el asistente borra el conf a medias: elige `Internxt login` otra vez y se pide todo de nuevo.
- Si falla un reconnect (salvo por falta del código 2FA), la línea añade qué conf borrar si cambiaron el email o la contraseña.

### 2.4 Hooks (opcionales)

`pre_hook` (antes del snapshot) y `post_hook` (después), con rutas relativas a `BASE`
sin `..` (p. ej. `etc/hooks/pre.sh`). Los escribes tú, por ejemplo para parar o volcar una app.

- El script y sus directorios hasta `BASE` deben ser de root y sin escritura de grupo u otros; si no, no se ejecuta y cuenta como fallo.
- Entorno: `PATH` fijo (`/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin`), `HOME`,
  `SET_NAME`, `SET_PATHS` (separadas por `:`), `SNAPSHOT_PATH` (lo que respalda restic; en btrfs,
  dentro del snapshot), `BASE_DIR` y `STATE_DIR`. `post_hook` recibe además `HOOK_RESULT` (`ok` o `fail`).
- Si `pre_hook` falla, el set no se respalda y `post_hook` corre con `HOOK_RESULT=fail`.
- `hook_timeout` por set (30 min por defecto); al expirar se mata el hook y cuenta como fallo.
- Con `btrfs`, `post_hook` corre en cuanto el snapshot está tomado; sin btrfs, al terminar el backup.

## 3. Configuración

### 3.1 Asistente `config`

Menús con flechas: `↑`/`↓` (o `k`/`j`) mueven, `Enter` o `Espacio` eligen, `Esc`, `q` o `←`
vuelven. En el menú principal, `Esc` solo lleva el cursor a `Quit without saving`.

| Menú | Edita |
|---|---|
| `General` | `base_dir`, `drift_roots`, `drift_ignore`, `seed.tranche_target`, retención por defecto |
| `Repos` | repos: nombre y carpeta dentro de Internxt (p. ej. `offsite/restic-crit`); `+ add repo`, `delete repo` |
| `Sets` | sets: nombre, repo, orden, rutas, exclusiones, `btrfs`, hooks, sanity, retención propia; `+ add set`, `delete set` |
| `Schedule` | cron de `run`, `verify` y `maintenance` |
| `Bandwidth` | `bandwidth.timetable` (sintaxis de rclone `--bwlimit`) y conexiones (1-8) |
| `Notify` | notificador (`healthchecks` o `none`) y fichero de URLs |
| `Escrow` | destinatarios de escrow (`age1yubikey1...`) |
| `Internxt login` | login de Internxt (2.3) |
| `Save and quit` | valida y escribe `etc/config.toml` (0600); `Quit without saving` sale sin guardar |

- Cada menú muestra sus campos con el valor actual; un campo que no valida lleva `! <error>` al lado.
- Al elegir un campo se pide en una línea: Enter en blanco lo deja como estaba, `-` borra un
  valor opcional. Un valor que no valida se vuelve a pedir.
- `btrfs snapshot` y `own retention` son casillas `[ ]`/`[x]`: `Espacio` las cambia.
- Las listas (rutas, `drift_roots`, `drift_ignore`, recipients) muestran un valor por fila:
  elige uno para cambiarlo (`-` lo quita) o `+ add` para añadir otro.
- `+ add repo` y `+ add set` piden el nombre; en blanco cancela. Borrar pide confirmación.
- Si la configuración no valida, `Save and quit` muestra `Not written:` con una línea
  `clave: error` por fallo y sigue en el menú. La configuración no admite secretos en línea.

### 3.2 Ejemplo

`examples/config.example.toml`; si lo copias, sustituye todos los `<...>` y `/srv`.

| Clave | Valor de ejemplo | Nota |
|---|---|---|
| `general.base_dir` | `BASE` | absoluto, sin espacios, comillas, `\` ni comas; nunca se respalda |
| `general.drift_roots` | `["/srv"]` | cada entrada de primer nivel debe estar en un set, en la lista de nunca o en `drift_ignore` |
| `repos.crit` / `repos.main` | `offsite/restic-crit` / `offsite/restic-main` | dos repos, una contraseña |
| `bandwidth.timetable` | `"00:00,25M"` | cap; entradas `[Día-]HH:MM,RATE` (`Mon`…`Sun`) separadas por espacios, `M` = MiB/s, `subida:bajada` |
| `bandwidth.connections` | `4` | por defecto; si aparecen 429, bájalo a 2 |
| `seed.tranche_target` | `"20h"` | tamaño de cada tramo del seed |
| `retention.default` | 14 / 4 / 12 / 2 | diario / semanal / mensual / anual |
| `[[set]] photos` | repo `main`, orden 2, `btrfs`, sanity | hooks comentados |
| `notify` | `healthchecks`, `secrets/hc.url`, `exit-code` | el único payload permitido |
| `escrow.recipients` | dos `age1yubikey1...` | claves públicas |

Una entrada sin día vale para los siete; cada franja dura hasta la siguiente, dando la vuelta a la semana.
Laborables a 2 MiB/s de subida de 08:00 a 20:00 y el resto sin límite:
`"Mon-08:00,2M:off Mon-20:00,off Tue-08:00,2M:off Tue-20:00,off Wed-08:00,2M:off Wed-20:00,off Thu-08:00,2M:off Thu-20:00,off Fri-08:00,2M:off Fri-20:00,off"`.

Sanity: el set **no se respalda** (exit 3) si la fuente está vacía, tiene menos
archivos o bytes que `min_files`/`min_bytes`, o encoge más de `max_shrink_pct` % respecto al último éxito.

## 4. Primer arranque

### 4.1 Preflight: `doctor`

| Línea | Comprueba |
|---|---|
| `config`, `restic`, `rclone` | config válida; versiones 0.19.1 y 1.76.0 |
| `secrets` | `secrets/` 0700, ficheros de root no más abiertos que 0600; exige `restic.pw` y el fichero de URLs |
| `base_dir` | binarios, `etc/config.toml` y sus directorios solo escribibles por root. Si falla, `restic`, `rclone` y `login` salen `SKIP ... base_dir failed` (no ejecuta nada de `bin/`), y `run` y `tick` se niegan con exit 1 |
| `notify` | `OK    notify: healthchecks url_file valid`, y `WARN  notify: no <check> ping URL in url_file: that check is never pinged` por cada check sin URL. Un fichero que falta, con otro modo, una URL no https o sin `daily` da `FAIL` |
| `rclone conf` | `OK    rclone conf: mode 0600, [inxt] type = internxt`. Si falla, `login` y `quota` salen `SKIP ... rclone conf failed` |
| `login` | `OK    login: inxt: lists`. Si falla: exit 14 (login rechazado) o 10 (red), y `SKIP  repo <r>: login failed` |
| `quota` | `OK    quota: X GiB used of Y GiB (N%)` (`rclone about`) |
| `repo <r>` | `N snapshots`; antes de `init`, `FAIL ... not initialised` y exit 1 |
| `btrfs set <s>` | rutas en btrfs, sin subvolúmenes anidados ni montajes debajo |

### 4.2 Crear repos (una sola vez)

```sh
$BASE/bin/internxt-offsite init crit
$BASE/bin/internxt-offsite init main
```

`init` falla sin tocar nada si el repo ya existe; `run` nunca crea uno. `doctor` debe dar `0 snapshots`.

### 4.3 Primer backup

- Medido en el NAS con packs de 64 MiB: 16-17 MB/s (8,5 TB en unos 6 días). Los repos nuevos usan 128 MiB, ~1,6x más rápido en el banco del 2026-11-28; apunta la velocidad real de tu seed.
- Espera al `tick` de las 04:30 (tarea de la sección 5), o lánzalo a mano (sin ping diario, misma ventana hasta las 03:30).
  Sin `nohup`, cerrar el terminal o perder ssh para el `run` como Ctrl-C (post_hook, snapshot Btrfs borrado, informe, sin lock de restic),
  pero lo subido desde el último guardado del índice (hasta unos 10 min; todo si el tramo llevaba menos) queda huérfano hasta el próximo prune.
  Para que siga tras desconectarte, `nohup` (o tmux/screen) y salida a un fichero, no a una tubería:

```sh
nohup $BASE/bin/internxt-offsite run > "$BASE/logs/primer-run.txt" 2>&1 &
```

- Comprueba en Healthchecks que cada check deja el estado "new": `daily` y `tripwire` tras el primer `tick` de las 04:30, `seed` con el primer tramo subido, `verify` el primer domingo y `monthly` con el primer `maintenance` (primer domingo de mes con el seed terminado). Si uno sigue en "new" pasado ese punto, su URL falta o está mal (`WARN  notify` de `doctor`, 6.2).

### 4.4 Salida del seed

| Línea | Significa |
|---|---|
| `SEED  set X: dry run would add N bytes` | dimensionado; se fija el plan de tramos |
| `SEED  set X: tranche k/N started, about T` | empieza el tramo k de N |
| `OK    set X: snapshot ID, ..., tranche k/N` | tramo subido, con snapshot |
| `SEED  set X: tranche k/N needs about T, R left in the window; next run` | no cabe; sigue en la próxima ejecución |
| `SEED  set X: window ended in tranche k/N; about B bytes to upload again` | corte a las 03:30; B bytes se vuelven a subir |
| `SKIP  set X: no seed tranches this run (window closed or quota gate)` | sin tramos en esta ejecución |
| `FAIL  quota: P% of the plan used: no new seed tranches` | cuota por encima del 85 % (exit 12) |
| `SKIP  set X: quota U of L GiB used, tranche k/N of about T GiB would reach P% (above 85%); next run` | el tramo pasaría del 85 %; sigue en la próxima ejecución |
| `OK    repo R read-back: ... packs unverified` | lectura de verificación de lo subido |

### 4.5 Cómo avanza el seed

- Cada set se parte en tramos de unas `seed.tranche_target` horas a la velocidad medida.
  Cada tramo deja un snapshot `seed-partial`; el último, `seed-complete`.
- Cada noche: primero las incrementales de lo ya admitido, después tramos hasta que cierra
  la ventana (03:30, una hora antes de la siguiente ejecución). Orden: `order` y nombre.
- Cuota > 85 %: sin tramos nuevos. > 95 %: solo el repo del primer set en orden.
  Antes de cada tramo se vuelve a leer la cuota: si lo usado más el tramo pasa del 85 %, el seed sigue en la próxima ejecución.
- Un corte deja huérfano lo subido desde el último guardado del índice (unos 10 min); `status` lo acumula.
- Completo cuando `status` muestra `seed-complete (N/N)` en cada set y `unverified packs: 0`.

### 4.6 Durante y al final del seed

- [ ] No actualices el sistema del NAS (lo reinicia).
- [ ] No cambies las rutas de un set: incremental y tramos se niegan (`built for paths ...; delete ... to replan`)
  hasta que borres ese `.plan`; la siguiente ejecución aún falla la incremental (`no plan`) y vuelve a sembrar desde el tramo 1 (lo ya subido no se repite).
- [ ] No ejecutes `forget` ni `prune`: se rechazan hasta el seed completo.
- [ ] `status` cada semana: cuota, tramos, presupuesto huérfano.
- [ ] Con el seed completo, ejecuta `verify` una vez antes del primer domingo mensual (10.1).

## 5. Programador de tareas

Una tarea como root cada 15 minutos (cron, timer de systemd o el programador del NAS; `install` imprime la línea con tu ruta):

```sh
PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin /srv/internxt-offsite/bin/internxt-offsite -c /srv/internxt-offsite/etc/config.toml tick >> /srv/internxt-offsite/logs/tick.log 2>&1
```

- Comprueba `PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin command -v btrfs`, y `docker` si tus hooks lo usan.
- `logs/tick.log` guarda las líneas `FAIL`, `CRIT` y `ALERT`; no rota. Un `tick` sin nada que hacer no escribe ni pinga y sale con 0.
- Con otra acción en curso: `SKIP  tick: another run holds the lock`, exit 0.
- El tick también mantiene viva la sesión de Internxt (12.2).

| Acción | Cuándo (defaults de `[schedule]`) | Qué hace |
|---|---|---|
| `run` | `30 4 * * *`: diario a las 04:30 | incrementales y tramos del seed hasta las 03:30 |
| `verify` | `0 6 * * 0`: domingos a las 06:00 | read-back, check y subconjunto semanal (sección 9) |
| `maintenance` | `0 7 * * 0` y día ≤ 7: primer domingo a las 07:00 | forget, prune y drill; nunca durante el seed |

Reintentos: tras exit 10 o un error fatal de restic, a los 30 min con una conexión
menos (como mucho 3 abortos por ranura); tras exit 11, una vez a los 30 min. Exit 14 no se reintenta.

### 5.1 Watchdog

Antes de `run`, `verify`, `forget`, `prune`, `drill` y `maintenance` se lista `inxt:`;
si falla, no se toma ningún snapshot ni corre ningún hook (`FAIL  remote: rclone lsjson: ...`).
Durante la acción se repite cada 30 s; si todas las sondas fallan 5 min, se para restic:

```text
FAIL  watchdog: remote unreachable for 5m0s (<primera línea del último fallo>), stopped restic: ...
```

Exit 14 si el último fallo fue de login; 10 en otro caso.

## 6. Alertas Healthchecks

### 6.1 Checks

| Check | Periodo / gracia | Ping | Alerta si |
|---|---|---|---|
| `daily` | 1 d / 6 h (ADR-002: 30 h durante el seed) | inicio y resultado de `run` desde `tick` | resultado distinto de 0, o no llega ping |
| `seed` | 1 d (sugerido) / 4 d | cada tramo; tras el seed, cada backup que crea snapshot | 4 días sin ping |
| `verify` | 7 d / 2 d | inicio y resultado de la verificación semanal | error de check o de read-back, subconjunto atrasado |
| `monthly` | 31 d / 7 d | inicio y resultado de `maintenance` | forget, prune o drill con error, o no ejecutado |
| `tripwire` | 1 d / 6 h (sugerido) | cada `run`: 0 limpio, 13 bloquea, 1 si su chequeo falla o queda incompleto | borrados bloqueados (sección 8) |

### 6.2 Fichero de URLs

`secrets/hc.url`, modo 0600 o 0400, una línea `<check> <url>` por check:

```text
daily https://hc-ping.com/<uuid>
verify https://hc-ping.com/<uuid>
monthly https://hc-ping.com/<uuid>
tripwire https://hc-ping.com/<uuid>
seed https://hc-ping.com/<uuid>
```

- `daily` es obligatorio. URL https, sin query ni fragmento.
- Un check sin URL no se pinga (`WARN  notify` en `doctor`); no cambia el exit code.
- Un fichero inválido hace fallar `doctor`; `run` solo avisa (`WARN  notify: ...; no pings this run`).
- Los pings llevan solo el código de salida (`0`, `1`, `3`, `10`...); los de inicio van vacíos.

## 7. Códigos de salida

| Código | Significado | Qué hacer |
|---|---|---|
| 0 | OK | nada |
| 1 | Error: forget o prune rechazados, `CRIT` en read-back o check, drill con diferencias o sin nada comparado, escrow con diferencias, contraseña de restic incorrecta, repo sin inicializar | `status`; líneas completas en `logs/tick.log`; secciones 9 y 10 |
| 2 | Uso o configuración inválida | `config`; `-h`; `forget --force` sin terminal (10.2) |
| 3 | Parcial: algún set falló (fuente ilegible, drift, sanity, hook, restic 3) | línea `FAIL` del set; corrige y `run <set>` |
| 10 | Transporte: red, 429 o 5xx tras los reintentos, watchdog | `tick` reintenta; si se repiten los 429, `bandwidth.connections = 2` |
| 11 | Bloqueado: otra acción tiene el lock, o restic reporta un lock | esperar; `status` |
| 12 | Cuota por encima del 85 %: sin tramos nuevos | revisar la cuota; no forzar nada |
| 13 | Tripwire: borrados bloqueados | sección 8 |
| 14 | Login rechazado (401, sesión caducada, 2FA), o `status 402` | 401: reconnect (12.2). 402: el plan o la cuenta no tiene acceso de rclone; un reconnect no sirve |

- Cuenta llena: Internxt rechaza la subida con `status 420` y `Max space used`; restic
  reintenta unos 15 min y el set acaba en `FAIL  set X: restic backup: Internxt account is full (status 420 "Max space used"): free space or upgrade the plan`.
  Es un fallo de restic exit 1: `run` y `tick` salen con 3 (set fallido) y el tick no reintenta;
  no es 10 ni 14 (14 = login rechazado o plan sin acceso de rclone). Libera espacio o amplía el plan.
  Deducido del código publicado del servidor de Internxt; no reproducido en vivo.

## 8. Qué protege los datos

- **Append-only diario.** `run`, `verify` y `drill` usan `--append-only`: restic no
  puede borrar packs ni snapshots (`forget` recibe `403 Forbidden`). Solo `forget` y `prune` borran; sus `--dry-run` también van por append-only.
- **Los borrados son permanentes.** rclone borra sin papelera; la de Internxt (30 días)
  solo cubre lo borrado desde la web.
- **Tripwire.** Audita cada `run`, `forget` y `prune` y bloquea los borrados si algo no encaja. Nunca bloquea los backups.

### 8.1 Bloqueos

| Motivo | Qué hacer |
|---|---|
| `repo R: snapshot ... not made by this tool: ...` (fecha futura, `host "x"`, `unknown tag`, `paths ... are not set X's`) | incidente hasta explicarlo |
| `repo R: N of M recorded snapshots of set "X" disappeared outside the tool's forget` | investigar; si fue acción tuya, ack |
| `repo R: pack count dropped from A to B outside a prune` (más del 2 %) | investigar |
| `used space dropped from A to B GiB outside a prune` (más del 2 % y 50 GiB) | señal lenta: `rclone about` tarda horas en reflejar un borrado; no cuenta hasta 72 h tras el último `forget`/`prune` propio |

Dónde aparece: `ALERT tripwire: <motivo>` y `WARN  tripwire: forget and prune blocked: ...`
en `logs/tick.log`; `/13` en el check `tripwire`; `FAIL  tripwire: deletes blocked: ...`
(exit 13) en `forget`/`prune`; `tripwire: deletes BLOCKED` en `status`.

- Una sonda que falla avisa (`WARN  tripwire: ... probe failed`). Si falla un listado
  de snapshots o packs, `forget` y `prune` se niegan: `FAIL  tripwire: audit incomplete: ...`.
- Un registro propio de `prune` o `forget` fechado más de 1 h en el futuro no excusa nada y avisa
  (`WARN  tripwire: repo R: prune record dated ..., in the future, ignored`).
- Sin motivos: `OK    tripwire: recorded snapshots and packs still there, no foreign snapshots`.

### 8.2 Reconocer (ack)

1. Investiga la causa. No reconozcas sin entenderla.
2. `touch $BASE/state/tripwire.ack` (solo vale si es posterior al último motivo).
3. La siguiente auditoría quita el bloqueo y toma el estado actual como nuevo normal.
4. El siguiente `run` o `tick` lo aplica (también `forget` o `prune`). Hasta entonces `status`
   muestra `tripwire: deletes BLOCKED; ack pending: the next run or tick applies it`; después,
   `tripwire: deletes allowed`.

## 9. Verificación y simulacro

| Verificación | Cuándo | Qué comprueba | Salida correcta |
|---|---|---|---|
| read-back | cada `run` (seed: con presupuesto diario) | sha256 de cada pack nuevo frente a su nombre | `OK    repo R read-back: N packs and M index/snapshot files match, K packs unverified` |
| check | cada `run` tras el seed; cada `verify` | estructura de restic | `OK    repo R check: structure consistent` |
| verify semanal | domingos 06:00 | read-back, check y subconjunto `n/T` | `read-data n/T: passed, coverage age X of T weeks` |
| drill | `maintenance` o a mano | restaura una muestra a `restore/` y la compara con el origen | `OK    drill set X: ... N files equal the source` |
| escrow | dentro del drill | config y keys de cada repo frente al último kit | `OK    escrow R: config and keys equal the escrow copy` |

- `CRIT`: un fichero remoto no coincide con su nombre. Es corrupción: no ejecutes `forget` ni `prune` hasta aclararlo.
- `verify.full_read` lista los repos que se leen enteros cada semana.
- `drill` funciona a mano en cualquier momento; restaura con `--exclude-xattr 'security.*'` (las etiquetas SMACK que ponen algunos NAS hacen fallar restic sin él).
- Sin kit exportado: `no escrow copy to compare: run escrow export`.
- `FAIL  drill set X: nothing compared: N skipped; ...`: ningún fichero de la muestra se pudo comparar (todos mayores que `verify.drill_bytes`, cambiados desde el snapshot u origen vacío); la restauración queda sin probar.

## 10. Retención

- Por defecto 14 diarios, 4 semanales, 12 mensuales y 2 anuales; `retention = { ... }` en un `[[set]]` la reemplaza entera.
- Durante el seed no se borra nada. `forget` nunca borra un snapshot con la etiqueta `pre-upgrade` (la pones tú).
- `maintenance` (primer domingo, 07:00): `forget` por set, `prune` solo de packs sin uso
  (`--max-repack-size 0`) y `drill`. Tras cada `prune` sale el espacio sin uso; por encima
  del 15 % (`WARN unused space`), un `prune --max-repack-size 20G` a mano (10.3).

### 10.1 Check y subset en verde

`forget` y `prune` exigen, por repo, que el último check estructural y el último
subconjunto `read-data` hayan pasado. Si no:

```text
FAIL  forget set crit: retention: repo crit refused: nothing is deleted until a structural check and a read-data subset have passed: no structural check recorded
```

Un repo que no está en verde hace fallar el `maintenance` mensual (exit 1). Por eso,
`verify` una vez tras el seed completo.

### 10.2 El primer forget necesita confirmación

El seed deja un snapshot por tramo y la política conserva como mucho 32, así que el
primer `forget` pierde más del 25 % y se rechaza. Los siguientes se comparan con lo que dejó el anterior.

```sh
$BASE/bin/internxt-offsite forget          # aplica los sets bajo el 25 %; FAIL con "N of T" en el resto
$BASE/bin/internxt-offsite forget --force  # en un terminal, pide confirmación por set
$BASE/bin/internxt-offsite prune
```

```text
set X (repo R): forget would remove N snapshots and keep K, more than 25% lost.
Type "forget X N" to continue:
```

- Escribe exactamente `forget X N`. Otra respuesta omite el set (`... not confirmed; set skipped`) y el comando sale con 1.
- Sin terminal, `forget --force` sale con 2 sin tocar nada.
- Mientras espera, retiene el lock (el `tick` se salta esa pasada con `SKIP`, exit 0): no lo dejes esperando.
- `tick` nunca confirma: sin el `forget --force`, el `monthly` se pone en rojo cada mes hasta que lo hagas.

### 10.3 Prune con reempaquetado

`prune --max-repack-size 20G` reempaqueta hasta 20 GiB con los mismos frenos. Los packs
reemplazados se borran para siempre, así que después relee lo que escribió:

- Bien: `OK    repo R read-back after repack: N packs and M index/snapshot files match`.
- Mal: `CRIT  repo R: N remote file(s) written by the repacking prune do not match their sha256 name: ...`,
  `FAIL  repo R read-back after repack: ...`, exit 1 y ningún otro repo se reempaqueta.

Tras el `CRIT`: `restic repair packs` con el perfil que borra (sin `--append-only`) y
los id de los `data/...` de la línea; después `run` y `verify`.

```sh
A="serve restic --stdio --timeout 15m --contimeout 1m --low-level-retries 10 --tpslimit 3 --tpslimit-burst 3"
RCLONE_CONFIG=$BASE/secrets/rclone.conf RESTIC_PASSWORD_FILE=$BASE/secrets/restic.pw \
RESTIC_CACHE_DIR=$BASE/cache TMPDIR=$BASE/tmp RESTIC_PACK_SIZE=128 \
  $BASE/bin/restic -r rclone:inxt:<remote> -o rclone.program=$BASE/bin/rclone \
  -o rclone.connections=4 -o "rclone.args=$A" repair packs <id>...
$BASE/bin/internxt-offsite run
$BASE/bin/internxt-offsite verify
```

## 11. Escrow con YubiKey

El kit lleva un solo secreto, `secrets/restic.pw`, más `versions.txt`, `RUNBOOK.txt`,
`MANIFEST.sha256` y la copia de `config` y `keys/*` de cada repo, cifrado con `age` a las
dos YubiKey. No lleva `rclone.conf`: otra máquina hace un login nuevo con el email, la
contraseña y el 2FA, que guardas tú aparte.

1. **Destinatarios**: las dos claves `age1yubikey1...` en `escrow.recipients` (asistente, `Escrow`).
2. **Exportar**: no pregunta nada. Necesita un login válido (lee `config` y `keys/` de cada repo)
   y falla antes de empezar si falta `secrets/rclone.conf`.

   ```sh
   $BASE/bin/internxt-offsite escrow export            # $BASE/escrow/kit-AAAA-MM-DD.tar.age
   $BASE/bin/internxt-offsite escrow export -o RUTA.tar.age
   ```

   A disco solo llega el cifrado (0600). Imprime `OK    escrow kit <ruta> (2 recipients)` y `sha256 <suma>`.
3. **Copia fuera del NAS**: el kit y su sha256, en el gestor de contraseñas o un equipo de confianza.
4. **Probar** con cada YubiKey por separado (`OK` por miembro y `N members match the manifest`):

   ```sh
   $BASE/bin/internxt-offsite escrow test                                 # último kit de $BASE/escrow
   $BASE/bin/internxt-offsite escrow test -i identidad.txt RUTA.tar.age   # sin YubiKey
   ```

5. **Reexportar** cuando cambien repos, binarios o `restic.pw`.

## 12. Operación rutinaria

### 12.1 Estado

`status` muestra la última ejecución y el código de cada acción, los últimos informes
con su error, el seed por set, el presupuesto huérfano, la cuota (`rclone about`; si la
sonda falla, `live probe failed: <motivo>`), la cobertura de verificación, los packs sin
verificar y el tripwire. Los informes viven en `logs/runs/` (200 últimos).

### 12.2 Sesión de Internxt

- El token dura 7 días; rclone lo rota y lo reescribe en `secrets/rclone.conf` en cada uso. Lo mantiene vivo el `run` diario que lanza el tick; un tick sin nada que hacer no contacta con Internxt.
- Con 2FA no hay re-login automático. Tras más de 7 días apagado, o con exit 14 e `Internxt login failed`:

  ```sh
  RCLONE_CONFIG=$BASE/secrets/rclone.conf $BASE/bin/rclone config reconnect inxt:
  ```

  Pide el código 2FA (equivale a `config`, `Internxt login`). Después, `doctor`.
- `Internxt refused rclone access (status 402)`: el plan o la cuenta no tiene acceso de rclone; un reconnect no sirve.

### 12.3 Calendario

| Cuándo | Hacer |
|---|---|
| Diario | nada; atender una alerta de `daily` |
| Semanal | `status`; ningún check en rojo |
| Mensual | check `monthly` en verde; entrar en la web de Internxt (ADR-002 §10) |
| Trimestral | aviso de espacio sin uso (sección 10) |
| Anual | ensayo de DR en una máquina distinta del NAS (`docs/runbook-dr.md`, sección 9) |

## 13. Restauración

La herramienta no restaura: `drill` solo prueba una muestra. Una restauración real usa
restic y rclone directamente según `docs/runbook-dr.md` (y el `RUNBOOK.txt` del kit),
con `--exclude-xattr 'security.*' --verify`. Pérdida del NAS: basta el kit, una
YubiKey, las credenciales de Internxt y cualquier Linux.

## 14. Requisitos de portabilidad (antes del primer seed)

- [ ] Cada proyecto compose en su carpeta, con `compose.yaml`, `.env` y **bind mounts** dentro. Sin volúmenes con nombre (`docker volume ls`).
- [ ] Imágenes fijadas a una versión (sin `:latest`).
- [ ] El data-root de docker (`docker info -f '{{.DockerRootDir}}'`) fuera de cualquier ruta de un set.
- [ ] `btrfs subvolume list -o <ruta>` vacío en cada ruta de un set, o cada subvolumen como ruta propia (se rechazan subvolúmenes anidados).
- [ ] Ningún otro sistema de ficheros montado debajo de una ruta de un set btrfs (`findmnt -rno TARGET | grep '^<ruta>/'` vacío): el snapshot no cruza montajes, así que se rechaza el set.
- [ ] Sets: `services` (pre_hook `docker compose stop`, post_hook `start`, repo `crit`) y `clouds` (sin hooks, al final del seed).
- [ ] Si el NAS futuro puede ser ARM: `pg_dump`/`mysqldump` en el pre_hook para las bases de datos importantes.

## 15. Pendientes conocidos

- Instalación limpia en el NAS que pase `doctor`; `btrfs` en el `PATH` fijo del programador de tareas.
- Sesión desatendida en el NAS sin probar: si falla, solo cambia 12.2.
- Riesgo abierto: root en el NAS lee `rclone.conf` y puede borrarlo todo para siempre; el append-only solo protege el camino de restic.
