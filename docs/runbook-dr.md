# Runbook DR: restaurar en otro entorno

Recuperar los datos de Internxt en cualquier Linux con el kit `kit-<fecha>.tar.age`,
una YubiKey y las credenciales de Internxt. La versión corta, en inglés, va en el kit
(`RUNBOOK.txt`, en `internal/escrow`); los comandos son los mismos.

Reglas para todo el proceso:

- Todo como root y en una sola shell: `$K`, `$D` y la función `rs` se pierden con `sudo -i` o al abrir otra terminal.
- Solo restaurar: desde esta máquina no se hace `backup`, `forget` ni `prune`, y el
  rclone de restic usa `--append-only`.
- El `rclone.conf` del NAS no se copia: esta máquina hace un login nuevo, que no invalida la sesión del NAS.
- Los secretos van en directorios 0700 y ficheros 0600. Nunca en argv, chats ni capturas de pantalla.

## Escenarios

| Escenario | Método | Alternativa |
|---|---|---|
| E1. Migración planificada (los dos NAS vivos) | `btrfs send \| ssh nuevo btrfs receive` por subvolumen. Internxt no interviene | Restaurar desde Internxt (más lento; sirve de ensayo DR) |
| E2. NAS perdido | Procedimiento común (secciones 1-6), en cualquier Linux | — |
| E3. Mover o probar un servicio | `restic restore latest:<ruta> --tag <set> --target …` (secciones 6 y 9) + `docker compose up -d` | `restic mount` (FUSE) para navegar |

Después de E1 o E2, sección 8 para seguir haciendo backups.

## Contenido del kit

| Miembro | Qué es |
|---|---|
| `secrets/restic.pw` | Contraseña de restic (una para todos los repos). Es el único secreto del kit; si se pierde, se pierden los datos |
| `versions.txt` | `created = …`, `restic = …` y `rclone = …` con el sha256 de los binarios del NAS, y líneas `repo <nombre> = rclone:inxt:<remote>` |
| `repos/<repo>/config`, `repos/<repo>/keys/<id>` | Copias originales (cifradas por restic) |
| `RUNBOOK.txt` | Versión corta de este runbook |
| `MANIFEST.sha256` | sha256 de cada miembro (formato `sha256sum`) |

No contiene `rclone.conf`, `config.toml` ni `hc.url`. El email, la contraseña y los
códigos de recuperación del 2FA de Internxt los guarda el owner aparte. Los nombres de
los sets son las etiquetas de los snapshots.

## 1. Requisitos

- Linux x86_64 o arm64 con `bash`, `curl`, `bzip2`, `unzip` y `sha256sum`. Docker solo
  para arrancar los servicios restaurados.
- `age` ≥ 1.1, `age-plugin-yubikey` y `pcscd` en marcha (si no hay paquete, el binario
  de las releases de GitHub `str4d/age-plugin-yubikey`).
- Una YubiKey y su PIN; el kit y su sha256 (`escrow export` imprime `sha256 …`).
- Email, contraseña y 2FA de Internxt, o un código de recuperación.
- Disco libre: el tamaño de lo que se restaure, o el doble con la vía de la sección 7.

## 2. Si el NAS puede estar en manos de otro

Su `secrets/rclone.conf` da acceso completo a la cuenta Internxt: antes de nada,
cambia la contraseña y el 2FA desde la app web. No está comprobado que eso invalide
el token del NAS. Cambiar `restic.pw` no protege nada: la clave maestra del repo no cambia.

## 3. Abrir el kit (YubiKey + PIN)

```bash
sha256sum kit-<fecha>.tar.age                    # debe coincidir con el apuntado
age-plugin-yubikey --identity > ~/yk-id.txt      # stub de la YubiKey insertada; no es secreto

umask 077
K=$(mktemp -d /dev/shm/kit.XXXXXX)               # en RAM: el texto plano no toca el disco
age -d -i ~/yk-id.txt kit-<fecha>.tar.age | tar -x -C "$K"   # pide PIN y toque
(cd "$K" && sha256sum -c MANIFEST.sha256)        # todo "OK"
```

Opcional, sin escribir nada descifrado: `internxt-offsite -c <config.toml> escrow test -i ~/yk-id.txt kit-<fecha>.tar.age`
(cualquier config válida sirve, p. ej. `examples/config.example.toml`).

## 4. restic 0.19.1 y rclone 1.76.0

```bash
D=/root/dr; mkdir -p "$D/bin"; cd "$(mktemp -d)"
ARCH=amd64                                       # o arm64
curl -fLO https://github.com/restic/restic/releases/download/v0.19.1/restic_0.19.1_linux_$ARCH.bz2
curl -fLO https://downloads.rclone.org/v1.76.0/rclone-v1.76.0-linux-$ARCH.zip
sha256sum restic_0.19.1_linux_$ARCH.bz2 rclone-v1.76.0-linux-$ARCH.zip   # = tabla de abajo
bzip2 -dc restic_0.19.1_linux_$ARCH.bz2 > restic
unzip -p rclone-v1.76.0-linux-$ARCH.zip rclone-v1.76.0-linux-$ARCH/rclone > rclone
install -m 0755 restic rclone "$D/bin/"
export PATH="$D/bin:$PATH"                       # restic ejecuta "rclone" desde el PATH
```

| Archivo | amd64 | arm64 |
|---|---|---|
| `restic_0.19.1_linux_<arch>.bz2` | `f415415624dcc452f2a02b8c33641791a8c6d6d3b65bbb3543fcf9a25151585c` | `a5f64aaab53d51e311fa3829124c5b703f2d14cf187d8640b6be3b2b49376465` |
| `rclone-v1.76.0-linux-<arch>.zip` | `b00f00b3266c3764413afe599d3ec316f6f43b3e0ea8a0bc1d186d2133e46df7` | `ee169016675e23a69d77240565133ff7dbc9b33d16fa8f7053d4af39f1eaeb78` |

Son los SHA256SUMS de los publicadores (los mismos que comprueba `install`).
`versions.txt` tiene el sha256 de los binarios ya extraídos, solo de la arquitectura del NAS:
`sha256sum "$D/bin/restic" "$D/bin/rclone"; grep -E '^(restic|rclone) =' "$K/versions.txt"`.

## 5. Login nuevo y snapshots

Como root, con `umask 077`:

```bash
export RCLONE_CONFIG="$D/rclone.conf" RESTIC_PASSWORD_FILE="$K/secrets/restic.pw"   # conf NUEVO y vacío
rclone config        # n → name: inxt → storage: internxt → email, contraseña, código 2FA
rclone lsd inxt:     # el login funciona

# los ajustes de la herramienta, siempre append-only
A="serve restic --stdio --append-only --timeout 15m --contimeout 1m"
A="$A --low-level-retries 10 --tpslimit 3 --tpslimit-burst 3"
rs() { restic --retry-lock 3h -o rclone.connections=4 -o "rclone.args=$A" "$@"; }

grep '^repo ' "$K/versions.txt"                  # repo <nombre> = rclone:inxt:<remote>
rs -r rclone:inxt:<remote> snapshots --host nas  # Tags = set (--tag <set> filtra); Paths = ruta del snapshot
```

- Tag `seed-partial`: ese set nunca terminó su seed y la restauración saldrá incompleta.
- Si aparecen 429, cambia `rclone.connections=4` por `2`.
- Si el NAS tiene el lock exclusivo (check tras el `run` diario, `verify` del domingo, `forget`/`prune`),
  restic espera y solo imprime `repo already locked, waiting up to 3h0m0s for the lock`: no lo interrumpas.
  Si a las 3 h sale con 11, repite el comando. Nunca `unlock` desde aquí: no quita el lock vivo
  del NAS (solo los caducados) y `unlock --remove-all` sí lo quitaría.

## 6. Restaurar

restic guarda la ruta del snapshot Btrfs, `<vol>/.offsite-snap/<set>/<n>/…` (columna
Paths). Restaura por subruta de esa ruta, **como root**, para conservar los uid/gid
numéricos que esperan los contenedores:

```bash
rs -r rclone:inxt:<remote> ls <id> | head        # qué hay debajo
rs -r rclone:inxt:<remote> restore <id>:<vol>/.offsite-snap/services/0/<proyecto> \
  --target /srv/servicios/<proyecto> --exclude-xattr 'security.*' --verify
(cd /srv/servicios/<proyecto> && docker compose up -d)   # y comprueba el servicio

# E3: el último snapshot de un set
rs -r rclone:inxt:<remote> snapshots --host nas --tag <set>   # el último no es seed-partial; Paths da el <n>
rs -r rclone:inxt:<remote> restore latest:<vol>/.offsite-snap/<set>/<n>/<proyecto> --host nas --tag <set> \
  --target /srv/servicios/<proyecto> --exclude-xattr 'security.*' --verify
```

- Orden: `services` primero, proyecto a proyecto; `clouds` después (`chown` al usuario nuevo si hace falta).
- `--exclude-xattr 'security.*'` siempre: las etiquetas SMACK que ponen algunos NAS hacen fallar `restic restore` sin él.
- `latest` siempre con `--tag <set>`: sin él es el último snapshot del repo, quizá de otro
  set (`path …: not found`). Con el NAS en marcha, en la ventana de la sección 9.
- Si se corta, repite el mismo comando: reanuda y omite lo que ya está bien.
- Cada `restore … --verify` debe terminar con 0.
- Anota la duración y los MB/s en el vault (RTO).

## 7. `config` o `keys` dañados

Si restic no abre el repo con la contraseña correcta ("no key found"), las copias del
kit son las originales:

```bash
rclone copy inxt:<remote> <disco>/<repo>         # repítelo hasta que no copie nada
cp "$K/repos/<repo>/config" <disco>/<repo>/config   # y lo mismo con keys/<id>
restic -r <disco>/<repo> check --read-data
restic -r <disco>/<repo> restore <id>:<subruta> --target <destino> --exclude-xattr 'security.*' --verify
```

## 8. Seguir haciendo backups desde el NAS nuevo

1. Desactiva el tick del NAS viejo **antes** de activar el del nuevo: solo puede haber un escritor.
2. Monta los datos en las mismas rutas: restic reutiliza el snapshot padre.
   Si cambian, el primer backup relee todo y sube muy poco (deduplicación), pero el tripwire
   marca cada snapshot anterior (`not made by this tool: paths ... are not set X's`) y bloquea
   `forget`/`prune` (exit 13): comprueba que son los del NAS viejo y haz un ack (guía, 8.2).
   Con el seed a medias, el plan de tramos se niega (guía, 4.6).
3. `internxt-offsite install --base-dir <BASE>` (guía, 2.1).
4. Copia `config.toml`, `secrets/` y `state/` del NAS viejo.
   Si el NAS se perdió (E2) no hay `state/` y el arranque no es equivalente (el plan no cubre este caso):
   - `restic.pw` del kit; `config.toml` rehecho con `config`, con los mismos remotes y nombres de set; `secrets/hc.url` creado de nuevo (no va en el kit; sin él `doctor` falla con `missing hc.url`).
   - El seed de cada set se mide y se planifica otra vez: relee todo y sube muy poco.
   - Todos los packs vuelven a estar sin verificar. `forget` y `prune` no borran nada hasta releerlos todos, y cada `run` y `verify` termina con 1 (`packs unverified longer than verify.seed_lag_weeks`) mientras quede alguno subido hace más de 4 semanas.
   - Con `verify.seed_daily_gb = "auto"` se lee un pack por ejecución: pon un número de GB al día en `config.toml` hasta que `status` muestre `unverified packs: 0`.
5. Si `secrets/rclone.conf` no viene: login con `config`, `Internxt login` (guía, 2.3).
6. `doctor` en verde.
7. Programa `tick` cada 15 min (cron, timer de systemd o el programador del NAS) con la línea que imprime `install`.
8. `escrow export` nuevo, `escrow test` con las dos YubiKey y `drill`.
9. Borra el material temporal: `rm -rf "$K" ~/yk-id.txt` y `shred -u "$D/rclone.conf"`.

## 9. Ensayo anual

En una máquina **distinta del NAS** (live USB o VM) y sin acceso al NAS. El primero, cuando termine
el seed de `services`; después, una vez al año.

Con el NAS en marcha (este ensayo, E1 desde Internxt o E3), restaura entre semana, después de que
el `run` diario pase su check (`OK    repo <R> check: structure consistent` en `logs/tick.log`;
con el repo aún en seed no hay check) y acabando antes de las 04:30 siguientes. Nunca en domingo
(`verify` a las 06:00; `maintenance` el primero, a las 07:00). Con `--retry-lock` la restauración
solo espera al NAS; el coste es del NAS: mientras restauras no puede tomar su lock exclusivo, y su
check, `verify` o `prune` salen con 11, se reintentan una vez a los 30 min y después fallan (alerta).
Un check fallido bloquea `forget`/`prune` hasta el siguiente en verde. No se pierde nada.

- [ ] El sha256 del kit coincide con el apuntado y es el último exportado.
- [ ] **Solo la YubiKey A**: `age-plugin-yubikey --identity` y `escrow test -i` (o `age -d … | tar -t`) dan OK.
- [ ] **Solo la YubiKey B**: lo mismo. Se conocen los dos PIN.
- [ ] El descifrado manual (sección 3) funciona sin `internxt-offsite` y `sha256sum -c` da todo OK.
- [ ] El gestor de contraseñas contiene la misma `restic.pw` que el kit.
- [ ] El login nuevo (sección 5) funciona con las credenciales guardadas aparte, y al día siguiente `doctor` sigue en verde en el NAS.
- [ ] Las copias `repos/<repo>/config` y `keys/*` del kit coinciden con las remotas
      (`rclone cat inxt:<remote>/config | sha256sum`; `rclone lsf --files-only inxt:<remote>/keys`).
- [ ] Un proyecto de `services` se restaura completo (sección 6) y funciona con `docker compose up -d`.
- [ ] ACLs POSIX de las carpetas compartidas: `getfattr -d -m 'system.posix_acl' <fichero>` en el NAS y en lo restaurado.
      Si no se restauran, anótalo en esta sección.
- [ ] `versions.txt` coincide con `sha256sum <BASE>/bin/{restic,rclone}` del NAS; si no, `escrow export` nuevo.
- [ ] Apunta en el vault la fecha, la duración, los MB/s y los problemas, y actualiza este
      runbook y `RUNBOOK.txt` (`internal/escrow`).
- [ ] Limpieza: `rm -rf "$K" ~/yk-id.txt "$D"` (el `rclone.conf` con `shred -u` antes). Si la máquina no es tuya, destruye la VM o el disco.
