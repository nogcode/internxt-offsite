# internxt-offsite: pruebas manuales

Cómo probar la herramienta de punta a punta antes de ponerla en producción.
Los bloques 1 y 2 se ensayaron el 2026-11-27 (commit `4be07b1`) contra un remote
local; las salidas de las tablas son las de ese ensayo. Contra Internxt real va más
lento (3 peticiones por segundo).

El bloque 2 entero (2.1-2.8) pasó el 2026-11-28 en el portátil contra Internxt real
(commit `9cc8803`): mismas salidas que las tablas; `run` unos 70 s, `verify` unos 65 s.

El test en vivo (2.7) pasó el 2026-11-27 en el NAS bajo `inxt:probe/` (133 s) y el
2026-11-28 en el portátil bajo `inxt:dev/` (130 s, commit `9cc8803`).

El bloque 3 (btrfs, hooks, señales, SMACK) se ensayó el 2026-11-30 en un NAS con Btrfs
contra un remote local (§3).

No ensayado: los errores reales de Internxt (2FA mal, sesión caducada, 402, cuenta llena 420)
y, en el NAS, la tarea del programador, Healthchecks, `docker compose up -d` sobre datos
restaurados y un set que es una carpeta normal de un subvolumen con subvolúmenes anidados (§3).

## 1. Pruebas automáticas (portátil, sin tocar Internxt)

```sh
make test          # unitarias con -race
make test-umask    # las mismas con umask 002 y 077
make lint
make integration   # unos 4 min, remote local simulado
```

## 2. Prueba manual con la cuenta real (portátil, unos 20 min)

Todo queda bajo `inxt:dev/ixo-prueba/`; no toca `offsite/`.

### 2.1 Preparar

```sh
make build && bin/internxt-offsite install --base-dir ~/ixo-prueba
ixo() { ~/ixo-prueba/bin/internxt-offsite -c ~/ixo-prueba/etc/config.toml "$@"; }
mkdir -p ~/ixo-prueba-datos/fotos/sub
echo hola > ~/ixo-prueba-datos/fotos/a.txt
head -c 3000000 /dev/urandom > ~/ixo-prueba-datos/fotos/sub/b.bin
(umask 077; openssl rand -base64 32 > ~/ixo-prueba/secrets/restic.pw)
```

`install` avisa de que no eres root (`WARN  install: not running as root`); en el
portátil es lo esperado. Repetir `install` actualiza el binario de `~/ixo-prueba/bin`.

### 2.2 Config de prueba

Sustituye la que escribe `install`, que apunta a `offsite/` y a Healthchecks:

```sh
cat > ~/ixo-prueba/etc/config.toml <<EOF
[general]
base_dir = "$HOME/ixo-prueba"
drift_roots = ["$HOME/ixo-prueba-datos"]

[repos.crit]
remote = "dev/ixo-prueba/restic-crit"

[[set]]
name = "fotos"
repo = "crit"
order = 1
paths = ["$HOME/ixo-prueba-datos/fotos"]

[notify]
type = "none"
EOF
chmod 600 ~/ixo-prueba/etc/config.toml
```

### 2.3 Login

`ixo config`, `Internxt login` (flechas y Enter) y salir con `Quit without saving`:

```text
email> 
password>                (no se ve al escribir)
2FA code (blank if the account has none)> 
  logging in...
  login OK
```

Si falla sale una sola línea: `login failed: <motivo>` o, si rclone terminó bien, el error de la comprobación (p. ej. `rclone lsjson: ...`).

### 2.4 Flujo completo

Uno a uno:

| Comando | Debe salir |
|---|---|
| `ixo doctor` | todo `OK`, un `WARN` por no ser root y `FAIL  repo crit: not initialised` (exit 1) |
| `ixo init crit` | `OK    repo crit: initialised at rclone:inxt:dev/ixo-prueba/restic-crit` |
| `ixo doctor` | `OK    repo crit: 0 snapshots`, exit 0 |
| `ixo run` | `SEED  set fotos: tranche 1/1 started` y `OK    set fotos: snapshot ...` |
| `ixo status` | `seed-complete (1/1)`, cuota real, `tripwire: deletes allowed` |
| `ixo verify` | `check: structure consistent` y `read-data n/52: passed` |
| `ixo drill` | `2 files equal the source` y `WARN  escrow crit: no escrow copy to compare` |
| `ixo run` y `ixo verify` otra vez | `0 packs unverified` |
| `ixo forget` | `OK    forget set fotos: removed 0 of 2 snapshots` |
| `ixo prune` | `pruned with --max-repack-size 0`, `unused space repo crit: 0.0%` |

Un `forget` sin la segunda pasada de `run` y `verify` se rechaza con
`FAIL  seed: not complete: nothing is deleted until every set is seed-complete and every pack read back`.
Es el freno, no un fallo.

### 2.5 Escrow sin YubiKey (opcional)

```sh
(umask 077; go run filippo.io/age/cmd/age-keygen -o ~/ixo-prueba/id.txt)   # desde el repo; imprime la clave pública
```

| Paso | Debe salir |
|---|---|
| `ixo config`, `Escrow` › `recipients` › `+ add`, pegar la clave `age1...`, volver con `Esc` y `Save and quit` | config escrita |
| `ixo escrow export` | `OK    escrow kit .../kit-AAAA-MM-DD.tar.age (1 recipients)` y su sha256 |
| `ixo escrow test -i ~/ixo-prueba/id.txt` | un `OK` por miembro y `5 members match the manifest` |
| `ixo drill` | `OK    escrow crit: config and keys equal the escrow copy` |

### 2.6 Restauración manual (como `docs/runbook-dr.md` §5 y §6)

```sh
export RCLONE_CONFIG=~/ixo-prueba/secrets/rclone.conf RESTIC_PASSWORD_FILE=~/ixo-prueba/secrets/restic.pw
A="serve restic --stdio --append-only --timeout 15m --contimeout 1m --low-level-retries 10 --tpslimit 3 --tpslimit-burst 3"
rs() { ~/ixo-prueba/bin/restic --retry-lock 3h -r rclone:inxt:dev/ixo-prueba/restic-crit -o rclone.program=$HOME/ixo-prueba/bin/rclone -o rclone.connections=4 -o "rclone.args=$A" "$@"; }
rs snapshots
rs restore latest --tag fotos --target ~/ixo-prueba/restore/manual --exclude-xattr 'security.*' --verify
diff -r ~/ixo-prueba-datos/fotos ~/ixo-prueba/restore/manual$HOME/ixo-prueba-datos/fotos && echo IGUAL
```

### 2.7 Test en vivo

Unos 3 min. Crea y borra su propia carpeta `inxt:dev/ixo-live-<unix>-<pid>/`; si
`inxt:dev/` no existía, queda creada y vacía.

```sh
make live                                                               # remote inxt de ~/.config/rclone/rclone.conf
IXO_LIVE_RCLONE_CONFIG=$HOME/ixo-prueba/secrets/rclone.conf make live   # o el conf de la prueba (2.3)
```

### 2.8 Limpiar

El borrado en Internxt es definitivo. Con el `RCLONE_CONFIG` exportado en 2.6:

```sh
~/ixo-prueba/bin/rclone purge inxt:dev/ixo-prueba
```

## 3. NAS (como root)

Ensayado el 2026-11-30 en un NAS con Btrfs (btrfs-progs 5.16.2, binario del commit `46bf53e`)
en una instalación desechable cuyo remote `inxt` era un alias local (sin Internxt); todo se
borró al acabar. Cada comando, con el `PATH` del programador:
`env -i PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin`.

| Prueba | Resultado |
|---|---|
| `install`, `doctor`, `init`, `run` (seed de un tramo) e incremental | OK; `btrfs` estaba en `/usr/bin`; la config por defecto junto al binario vale sin `-c` |
| Snapshot | de solo lectura en `<vol>/.offsite-snap/<set>/0`; restic respalda `…/0/<subruta>`; se borra al acabar. Quedan los directorios vacíos `<vol>/.offsite-snap/<set>/` (a propósito) |
| Hooks | entorno de la guía §2.4 (`SNAPSHOT_PATH` dentro del snapshot, `PATH` fijo); `post_hook` corre justo tras el snapshot y ve su contenido |
| `pre_hook` con exit distinto de 0 | set sin respaldar, `post_hook` con `HOOK_RESULT=fail`, exit 3 |
| Hook con escritura de grupo | no se ejecuta, exit 3 |
| tmpfs montado bajo la ruta de un set | `doctor` FAIL y `run` exit 3 con `mounts below it at …`; OK tras desmontarlo |
| Subvolumen anidado | `doctor` FAIL; OK tras borrarlo |
| SIGTERM a mitad del backup | borra el snapshot, exit 1 |
| SIGKILL a mitad del backup | el snapshot queda; el `run` siguiente lo borra y respalda bien |
| SMACK: `restore … --exclude-xattr 'security.*' --verify` (runbook §6) | exit 0 y el fichero igual al origen; sin la opción restic falla (`xattr.LSet … security.SMACK64: operation not permitted`) |

- SIGHUP también dejaba el snapshot con ese binario; ahora se trata como SIGINT salvo que
  estuviera ignorada al arrancar (p. ej. con `nohup`).
- Con el remote local, cada subida cortada dejó un pack truncado con su nombre final y la
  relectura lo marcó (`CRIT … do not match their sha256 name`): es cosa del backend local de
  rclone; con Internxt una subida cortada no deja fichero (comprobado antes en la cuenta real).
- Los ficheros restaurados toman la etiqueta SMACK del directorio de destino (transmute), no la
  del proceso que restaura.

Pendiente:

1. Restaurar un proyecto compose a una carpeta nueva con el comando de `docs/runbook-dr.md` §6
   y hacer `docker compose up -d`. Si el contenedor no puede leer sus datos, hay que corregir la
   etiqueta SMACK antes de dar el runbook por bueno.
2. La tarea del programador (guía §5) y Healthchecks (guía §6).
3. Un set cuya ruta es una carpeta normal de un subvolumen con subvolúmenes de sistema anidados:
   hoy `doctor` lo rechaza como "nested subvolumes". Comprueba cada ruta con
   `stat -c '%i %n' <ruta>`: 256 es que es un subvolumen propio.
