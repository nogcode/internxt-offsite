# Runbook DR: NAS perdido → máquina nueva solo con el kit de escrow

Recuperar los datos de Internxt en cualquier Linux x86_64/arm64 con Docker usando
solo el kit `kit-<fecha>.tar.age` y una de las dos YubiKeys. La versión corta en
inglés va dentro del kit (`RUNBOOK.txt`). Los marcadores ⚠️ señalan pasos que no se
han probado contra la cuenta real ni a escala.

Reglas que valen para todo el proceso:

- **Nunca** ejecutes `internxt whoami` (imprime el mnemónico). **Nunca** arranques
  el proxy con el entrypoint de la imagen: su keepalive ejecuta `whoami` cada 30 s.
- Solo restaurar: desde esta máquina no se hace `backup`, `forget` ni `prune`, y el
  rclone de restic usa `--append-only`.
- Los secretos van en directorios 0700 y ficheros 0600. Nunca en argv, chats ni
  capturas de pantalla.

## Contenido del kit

| Miembro | Qué es |
|---|---|
| `secrets/restic.pw` | Contraseña de restic (una para todos los repos). Si se pierde, se pierden los datos |
| `secrets/internxt.env` | `INXT_USER`, `INXT_PASSWORD`, `INXT_OTPTOKEN` (secreto TOTP en base32), `OFFSITE_FOLDER_UUID` |
| `secrets/recovery-codes.txt` | Códigos de recuperación 2FA de Internxt |
| `secrets/mnemonic.txt` | Mnemónico de la cuenta (exportado desde la app web) |
| `deploy/compose.yaml`, `deploy/entrypoint.sh` | La única forma soportada de arrancar el proxy |
| `rclone.conf` | Remote `[inxt]` (`http://127.0.0.1:3005/`, usuario `offsite`) sin `pass` |
| `versions.txt` | `proxy image = <imagen@digest>`, restic y rclone con el sha256 de cada binario, líneas `repo <nombre> = rclone:inxt:<remote>` |
| `repos/<repo>/config`, `repos/<repo>/keys/<id>` | Copias originales (ya cifradas por restic) |
| `RUNBOOK.txt` | Versión corta de este runbook |
| `MANIFEST.sha256` | sha256 de cada miembro (formato `sha256sum`) |

**No** contiene `config.toml`, `webdav.pw` (se crea de nuevo) ni `hc.url`. Los
nombres de los sets son las etiquetas de los snapshots (paso 6).

## 1. Requisitos

- Linux x86_64 o arm64 con Docker y Compose v2, `bash`, `curl`, `bzip2`, `unzip`,
  `sha256sum`.
- `age` ≥ 1.1, `age-plugin-yubikey` y `pcscd` en marcha. ⚠️ Los nombres de paquete
  cambian según la distribución. Si no hay paquete, usa el binario de las releases
  de GitHub `str4d/age-plugin-yubikey`.
- Una YubiKey y su PIN.
- El fichero del kit y su sha256, apuntado al exportarlo (`escrow export` imprime
  `sha256 …`).
- Disco libre: el tamaño de lo que se vaya a restaurar, o el doble si usas la vía en
  bloque (paso 9).
- Opcional: el binario `internxt-offsite`, solo para `escrow test`.

## 2. Si el NAS puede estar en manos de otro

Quien sea root en el NAS controla la cuenta de Internxt: `proxy-home/` guarda la
sesión y el mnemónico descifrado. Antes de nada, cambia la contraseña de Internxt y
el 2FA desde la app web, con `recovery-codes.txt` si hace falta. Después del paso 4,
pon los valores nuevos en `<base_dir>/secrets/internxt.env` (`INXT_PASSWORD`,
`INXT_OTPTOKEN`). ⚠️ No está comprobado que cambiar la contraseña cierre la sesión
del CLI en el NAS robado. Cambiar `restic.pw` no protege nada, porque la clave
maestra del repo no cambia.

## 3. Abrir el kit (YubiKey + PIN)

```bash
sha256sum kit-<fecha>.tar.age                    # debe coincidir con el apuntado
age-plugin-yubikey --identity > ~/yk-id.txt      # stub de la YubiKey insertada; no es secreto

# opcional: comprueba sin escribir nada descifrado (cualquier config válida sirve, p. ej. examples/config.example.toml)
internxt-offsite -c <config.toml> escrow test -i ~/yk-id.txt kit-<fecha>.tar.age

umask 077
K=$(mktemp -d /dev/shm/kit.XXXXXX)               # en RAM: el texto plano no toca el disco
age -d -i ~/yk-id.txt kit-<fecha>.tar.age | tar -xf - -C "$K"   # pide PIN y toque
(cd "$K" && sha256sum -c MANIFEST.sha256)        # todo "OK"
```

`escrow test` solo comprueba el kit. Extraerlo siempre se hace con `age` + `tar`,
con o sin la herramienta.

## 4. Estructura y proxy

```bash
B=<base_dir>                                     # p. ej. /srv/internxt-offsite
umask 077
mkdir -p "$B"/{bin,etc,proxy,secrets,proxy-home,state/proxy,cache,tmp,restore}
install -m 0600 "$K/secrets/restic.pw" "$K/secrets/internxt.env" "$B/secrets/"
install -m 0600 "$K/deploy/compose.yaml" "$B/etc/compose.yaml"
install -m 0600 "$K/deploy/entrypoint.sh" "$B/proxy/entrypoint.sh"
tr -dc 'A-Za-z0-9' </dev/urandom | head -c 32 > "$B/secrets/webdav.pw"   # nueva; solo protege el proxy local

export BASE_DIR="$B" WEBDAV_USERNAME=offsite PROXY_TRASH_MODE=1
export INXT_WEBDAV_IMAGE="$(sed -n 's/^proxy image = //p' "$K/versions.txt")"   # imagen fijada por digest
docker compose -p internxt-offsite -f "$B/etc/compose.yaml" up -d
docker logs -f inxt-webdav      # espera "logged in" y "WebDAV server started"; Ctrl-C
```

- El entrypoint inicia sesión una sola vez. Si falla, escribe
  `$B/state/proxy/AUTH_FAILED` y se queda dormido; no reintenta en bucle.
- Para leer el motivo: `cat "$B/state/proxy/AUTH_FAILED"`. El fichero
  `state/proxy/login-last.log` contiene el email.
- Con TOTP inválido o 2FA perdido: entra en la app web con un código de
  `recovery-codes.txt`, activa el 2FA de nuevo, pon el secreto nuevo en
  `INXT_OTPTOKEN` y vuelve a crear el contenedor con `docker compose … down` y
  después `up -d`.
- Un `401`/`402` en el log significa que el acceso del CLI está revocado: ve al
  paso 10.
- ⚠️ Que el login desde una máquina nueva no dispare verificaciones extra de
  Internxt no está probado.

## 5. Cliente: restic, rclone y `rclone.conf`

```bash
cd "$(mktemp -d)"
A=amd64                                          # o arm64
curl -fLO https://github.com/restic/restic/releases/download/v0.19.1/restic_0.19.1_linux_$A.bz2
curl -fLO https://downloads.rclone.org/v1.75.2/rclone-v1.75.2-linux-$A.zip
sha256sum restic_0.19.1_linux_$A.bz2 rclone-v1.75.2-linux-$A.zip   # = SHA256SUMS oficiales (o los de scripts/dev-tools.sh)
bzip2 -dc restic_0.19.1_linux_$A.bz2 > restic
unzip -p rclone-v1.75.2-linux-$A.zip rclone-v1.75.2-linux-$A/rclone > rclone
install -m 0755 restic rclone "$B/bin/"
sha256sum "$B/bin/restic" "$B/bin/rclone"; grep -E '^(restic|rclone) =' "$K/versions.txt"   # iguales si es la arquitectura del NAS

install -m 0600 "$K/rclone.conf" "$B/state/rclone.conf"
{ printf 'pass = '; "$B/bin/rclone" obscure - < "$B/secrets/webdav.pw"; } >> "$B/state/rclone.conf"   # la contraseña no pasa por argv

export RCLONE_CONFIG="$B/state/rclone.conf" RESTIC_PASSWORD_FILE="$B/secrets/restic.pw" \
       RESTIC_CACHE_DIR="$B/cache" TMPDIR="$B/tmp" PATH="$B/bin:$PATH"
# mismos ajustes que la herramienta, siempre append-only
rs() { r=$1; shift; restic -r "rclone:inxt:$r" -o rclone.connections=2 \
  -o "rclone.args=serve restic --stdio --append-only --timeout 15m --contimeout 1m --low-level-retries 10 --tpslimit 3 --tpslimit-burst 3" "$@"; }

rclone lsd inxt:                                 # el proxy responde
grep '^repo ' "$K/versions.txt"                  # repo <nombre> = rclone:inxt:<remote>
```

`rclone.connections` puede subir a 3 o 4 si no aparecen 429. No lo subas por
encima de 4.

## 6. `crit` primero

```bash
rs <remote-crit> snapshots --host nas --latest 1           # columnas Tags (= set) y Paths
rs <remote-crit> restore latest --host nas --tag <set> --target "$B/restore/<set>" --verify
```

- Los ficheros quedan bajo `--target` con su ruta original, que en sets btrfs es
  `<volumen>/.offsite-snap/<set>/<n>/…`. Para quitar ese prefijo usa
  `restore "latest:<ruta de Paths>" …`.
- Si se corta, repite el mismo comando: reanuda y omite lo que ya está bien.
- Si el snapshot más reciente lleva la etiqueta `seed-partial`, ese set nunca
  terminó el seed y la restauración saldrá incompleta.
- Si restic no abre el repo con la contraseña correcta ("no key found",
  `config`), compara las copias del kit:

  ```bash
  rclone cat inxt:<remote>/config | sha256sum; sha256sum "$K/repos/<repo>/config"
  rclone lsf --files-only inxt:<remote>/keys; ls "$K/repos/<repo>/keys"
  ```

  Si no coinciden, ve a la vía en bloque (paso 9) y repón allí los ficheros. Último
  recurso, y única escritura remota de este runbook:
  `rclone copyto "$K/repos/<repo>/config" inxt:<remote>/config`.

## 7. app

Este es el orden. Los hooks de copia están en `examples/hooks/app-pre.sh` y
`examples/hooks/app-post.sh`, y las exclusiones en `examples/app.exclude`.

1. Desde la restauración de `crit`, recupera el `docker-compose.yml` y el `.env` de
   app con la versión exacta y el digest de Postgres, y el
   `app-db-backup-*.sql.gz` más reciente. ⚠️ La herramienta no los guarda por sí
   sola: solo están si el set `crit` los incluye.
2. Restaura el set de app en el `UPLOAD_LOCATION` nuevo:

   ```bash
   rs <remote-main> snapshots --host nas --tag <set-app> --latest 1
   rs <remote-main> restore "latest:<ruta de Paths>" --host nas --tag <set-app> \
     --target <UPLOAD_LOCATION> --verify
   ```

3. Copia el dump a `<UPLOAD_LOCATION>/backups/`. El set de app excluye
   `backups/*` y solo conserva el marcador.
4. Comprueba los seis marcadores `.app` (`library upload thumbs encoded-video
   profile backups`) con `find <UPLOAD_LOCATION> -maxdepth 2 -name .app`. Crea con
   `touch` los que falten.
5. Despliega app con esa versión exacta y carga la base de datos desde la
   pantalla de onboarding "Restore from backup". ⚠️ Viene del ADR y de la
   documentación de app; aquí no se ha probado.
6. Lanza Admin → Jobs: Generate Thumbnails **ALL** y Transcode Videos **ALL**
   (miniaturas y transcodificaciones no se copian).

## 8. Resto de sets

Sigue el orden de prioridad. Sin `config.toml`, sácalo de las etiquetas:
`rs <remote> snapshots --host nas --latest 1`. Para cada set, usa el mismo
`restore … --verify` del paso 6.

## 9. Alternativa en bloque (copiar el repo y restaurar en local)

Sirve para restauraciones grandes, o si hay que reparar `config` o `keys` sin
escribir en remoto.

```bash
rclone copy inxt:<remote> <disco>/<repo> --transfers 2 --checkers 4 --tpslimit 3 --tpslimit-burst 3 \
  --timeout 15m --contimeout 1m --low-level-retries 10 -P   # reanudable: repítelo hasta que no copie nada
rclone check inxt:<remote> <disco>/<repo> --one-way          # el proxy no da hashes: compara tamaños
# si hace falta: cp "$K/repos/<repo>/config" <disco>/<repo>/config (y lo mismo con keys/<id>)
restic -r <disco>/<repo> check --read-data                   # este es el control de verdad
restic -r <disco>/<repo> restore latest --host nas --tag <set> --target <destino> --verify
```

Tiempo: tamaño entre la velocidad de descarga medida (S4). Con TB, son días. ⚠️ El
RTO real aún no está medido.

## 10. CLI revocado (401/402, el proxy no inicia sesión)

1. Descarga la carpeta `<remote>` completa con la app de escritorio de Internxt, o
   con la web si es pequeña (la web la descarga en zip). ⚠️ No está probado a escala
   (S8). Esto es lo que justifica la copia offline del propietario.
2. Comprueba que estén `config`, `keys/`, `index/`, `snapshots/` y `data/`. Restic
   vuelve a crear `locks/` por sí solo.
3. Ejecuta `restic -r <descarga> check --read-data` y después restaura como en el
   paso 9.

## 11. Verificación después de restaurar

- Cada `restore … --verify` ha terminado con código 0.
- El resumen `Restored N files/dirs (X)` coincide con
  `rs <remote> stats latest --host nas --tag <set>` (Total File Count y Total
  Size). Puede faltar algún directorio padre si usaste `latest:<ruta>`.
- app: inicia sesión, abre originales y vídeos al azar (incluidos `-MP.mp4`) y
  comprueba que los jobs de miniaturas y transcodificación terminan sin errores.
- Resto: abre una muestra de cada set y, si existe, compárala con la copia offline
  (`sha256sum`).
- Anota la duración y los MB/s en el vault (RTO).

Después, a producción:

1. Instala el NAS según la guía de usuario.
2. Copia `restic.pw` e `internxt.env` desde el kit.
3. Rehaz `config.toml` con el asistente, con **los mismos** remotes y nombres de set
   y, a ser posible, las mismas rutas. Si cambian, restic relee todo, aunque no
   vuelve a subir los datos.
4. Ejecuta `doctor`.
5. Haz `escrow export` y `escrow test` con las dos YubiKeys.
6. Borra el material temporal: `docker compose -p internxt-offsite -f "$B/etc/compose.yaml" down`
   y `rm -rf "$K" ~/yk-id.txt`.

## 12. Ensayo anual (las dos YubiKeys)

Hazlo en una máquina limpia (live USB o VM) sin acceso al NAS y fuera del primer
domingo del mes: el `prune` de mantenimiento toma un lock exclusivo.

- [ ] El sha256 del kit coincide con el apuntado, y el kit es el último exportado
      tras el último cambio de secretos, imagen o binarios.
- [ ] **Solo la YubiKey A**: `age-plugin-yubikey --identity` y `escrow test -i`
      (o `age -d … | tar -t`) dan OK.
- [ ] **Solo la YubiKey B**: lo mismo. Se conocen los dos PIN. ⚠️ Los reintentos se
      pueden ver con `ykman piv info`, si está instalado.
- [ ] El descifrado manual (paso 3) funciona sin `internxt-offsite`, y
      `sha256sum -c` da todo OK.
- [ ] El gestor de contraseñas y la copia en papel contienen la misma
      `restic.pw` que el kit.
- [ ] El proxy arranca con el kit (paso 4), `rclone lsd inxt:` responde y no se
      ejecuta `whoami` en ningún momento. ⚠️ No está comprobado que un segundo
      login no afecte a la sesión del NAS: al día siguiente revisa
      `internxt-offsite proxy status` en el NAS y las alertas.
- [ ] Las copias `repos/<repo>/config` y `keys/*` del kit coinciden con las remotas
      (`rclone cat … | sha256sum`).
- [ ] `crit` se restaura completo con `--verify` y el dump más reciente de app
      tiene fecha de ayer o de hoy.
- [ ] Una muestra de `main`
      (`restore latest --host nas --tag <set> --include '<patrón>' --target … --verify`)
      es igual a los originales del NAS (`sha256sum`).
- [ ] La vía en bloque (paso 9) funciona con el repo `crit`.
- [ ] `versions.txt` coincide con el NAS: `proxy.image` de `config.toml` y
      `sha256sum <base_dir>/bin/{restic,rclone}`. Si no coincide, haz un `escrow export`
      nuevo.
- [ ] Apunta en el vault la fecha, la duración, los MB/s y los problemas, y
      actualiza este runbook y `RUNBOOK.txt` (`internal/escrow`).
- [ ] Limpieza: `docker compose … down`, `docker image rm <imagen>` y
      `rm -rf "$B" "$K" ~/yk-id.txt`. Si la máquina no es tuya, destruye la VM o
      el disco.
