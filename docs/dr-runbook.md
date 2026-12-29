# internxt-offsite: disaster recovery runbook

Recover the Internxt data on any Linux with the kit `kit-<date>.tar.age`,
a YubiKey and the Internxt credentials. The short version is in the kit
(`RUNBOOK.txt`, in `internal/escrow`); the commands are the same.

Rules for the whole process:

- Everything as root and in one shell: `$K`, `$D` and the `rs` function are lost with `sudo -i` or in another terminal.
- Restore only: no `backup`, `forget` or `prune` from this machine, and
  restic's rclone uses `--append-only`.
- Do not copy the NAS's `rclone.conf`: this machine does a new login, which does not invalidate the NAS's session.
- Secrets go in 0700 directories and 0600 files. Never in argv, chats or screenshots.

## Scenarios

| Scenario | Method | Alternative |
|---|---|---|
| E1. Planned migration (both NAS alive) | `btrfs send \| ssh new btrfs receive` per subvolume. Internxt is not involved | Restore from Internxt (slower; doubles as a DR rehearsal) |
| E2. NAS lost | Common procedure (sections 1-6), on any Linux | — |
| E3. Move or test a service | `restic restore latest:<path> --tag <set> --target …` (sections 6 and 9) + `docker compose up -d` | `restic mount` (FUSE) to browse |
| E4. NAS lost or encrypted, a rotated disk at hand | Plain files from the disk's `snap/<date>` (guide 15.4, `RESTORE.txt` on the disk); a stored disk only read-only, on another machine | The remote, sections 1-6 |

After E1 or E2, section 8 to keep backing up.

## Kit contents

| Member | What it is |
|---|---|
| `secrets/restic.pw` | restic password (one for all repos). The only file of `secrets/` in the kit; if it is lost, the data is lost |
| `etc/config.toml` and the `pre_hook`, `post_hook` and `exclude_file` of each set | The NAS's settings, for section 8. Kits from before v0.3.1 do not have them |
| `versions.txt` | `created = …`, `restic = …` and `rclone = …` with the sha256 of the NAS's binaries, and `repo <name> = rclone:inxt:<remote>` lines |
| `repos/<repo>/config`, `repos/<repo>/keys/<id>` | Original copies (restic-encrypted) |
| `RUNBOOK.txt` | Short version of this runbook |
| `MANIFEST.sha256` | sha256 of each member (`sha256sum` format) |

It does not hold `rclone.conf`, `hc.url` or `hc.key`. The owner keeps the Internxt
email, password and 2FA recovery codes apart. The set names are the snapshot
tags.

## 1. Requirements

- Linux x86_64 or arm64 with `bash`, `curl`, `bzip2`, `unzip` and `sha256sum`. Docker only
  to start the restored services.
- `age` ≥ 1.1, `age-plugin-yubikey` and `pcscd` running (if there is no package, the binary
  from the GitHub releases of `str4d/age-plugin-yubikey`).
- One YubiKey and its PIN; the kit and its sha256 (`recovery-kit create` prints `sha256 …`).
- Internxt email, password and 2FA, or a recovery code.
- Free disk: the size of what you restore, or twice that on the section 7 route.

## 2. If the NAS may be in someone else's hands

Its `secrets/rclone.conf` gives full access to the Internxt account: before anything else,
change the password and the 2FA in the web app. It is not tested that this invalidates
the NAS's token. Changing `restic.pw` protects nothing: the repo's master key does not change.

## 3. Open the kit (YubiKey + PIN)

```bash
sha256sum kit-<date>.tar.age                     # must match the one written down
age-plugin-yubikey --identity > ~/yk-id.txt      # stub of the inserted YubiKey; not a secret

umask 077
K=$(mktemp -d /dev/shm/kit.XXXXXX)               # in RAM: the plaintext never touches the disk
age -d -i ~/yk-id.txt kit-<date>.tar.age | tar -x -C "$K"   # asks for PIN and touch
(cd "$K" && sha256sum -c MANIFEST.sha256)        # all "OK"
```

Optional, without writing anything decrypted: `internxt-offsite -c <config.toml> recovery-kit test -i ~/yk-id.txt kit-<date>.tar.age`
(any valid config works, e.g. `examples/config.example.toml`).

## 4. restic 0.20.0 and rclone 1.76.1

```bash
D=/root/dr; mkdir -p "$D/bin"; cd "$(mktemp -d)"
ARCH=amd64                                       # or arm64
curl -fLO https://github.com/restic/restic/releases/download/v0.20.0/restic_0.20.0_linux_$ARCH.bz2
curl -fLO https://downloads.rclone.org/v1.76.1/rclone-v1.76.1-linux-$ARCH.zip
sha256sum restic_0.20.0_linux_$ARCH.bz2 rclone-v1.76.1-linux-$ARCH.zip   # = table below
bzip2 -dc restic_0.20.0_linux_$ARCH.bz2 > restic
unzip -p rclone-v1.76.1-linux-$ARCH.zip rclone-v1.76.1-linux-$ARCH/rclone > rclone
install -m 0755 restic rclone "$D/bin/"
export PATH="$D/bin:$PATH"                       # restic runs "rclone" from the PATH
```

| File | amd64 | arm64 |
|---|---|---|
| `restic_0.20.0_linux_<arch>.bz2` | `0ccd9fa7885074a24603b051e01bf9bd8b5e45d6a1791e9d9887e9e9372107f7` | `1188daded239bccb5952a01d2ad33e77a0d3dc34f9d9fc1e7fdda618d44938ef` |
| `rclone-v1.76.1-linux-<arch>.zip` | `76e009a1d5d9325eeec3f9e0f6140c48f7b06a8cc66cec4d8ce8f1024ffa6c31` | `3eef4b7ed3f71f9d8c37ab63939caafb35f61441819bb91c53b4ce5c1181c698` |

These are the publishers' SHA256SUMS (the same ones `install` checks).
`versions.txt` has the sha256 of the extracted binaries, for the NAS's architecture only:
`sha256sum "$D/bin/restic" "$D/bin/rclone"; grep -E '^(restic|rclone) =' "$K/versions.txt"`.

## 5. New login and snapshots

As root, with `umask 077`:

```bash
export RCLONE_CONFIG="$D/rclone.conf" RESTIC_PASSWORD_FILE="$K/secrets/restic.pw"   # NEW, empty conf
rclone config        # n → name: inxt → storage: internxt → email, password, 2FA code
rclone lsd inxt:     # the login works

# the tool's settings, always append-only
A="serve restic --stdio --append-only --timeout 15m --contimeout 1m"
A="$A --low-level-retries 10 --tpslimit 3 --tpslimit-burst 3"
rs() { restic --retry-lock 3h -o rclone.connections=4 -o "rclone.args=$A" "$@"; }

grep '^repo ' "$K/versions.txt"                  # repo <name> = rclone:inxt:<remote>
rs -r rclone:inxt:<remote> snapshots --host nas  # Tags = set (--tag <set> filters); Paths = snapshot path
```

- A set that now goes only to the disk (no `repo` in the config) still has its old snapshots here, under its tag (guide, 13.1).
- Tag `seed-partial`: that set never finished its initial backup and the restore will be incomplete.
- If 429s appear, change `rclone.connections=4` to `2`.
- If the NAS holds the exclusive lock (check after the daily backup, daily `verify`, `forget`/`prune`),
  restic waits and only prints `repo already locked, waiting up to 3h0m0s for the lock`: do not interrupt it.
  If it exits with 11 after 3 h, rerun the command.
- A NAS that died during such a task leaves its lock, and the restore then exits with 11 every time. When the NAS is gone
  or has been off for more than 30 minutes, run `rs -r rclone:inxt:<remote> unlock` once: it removes only locks older
  than 30 minutes. While the NAS may still be running, do not unlock. Never `unlock --remove-all`: it removes a live lock too.

## 6. Restore

restic stores the path of the Btrfs snapshot, `<vol>/.offsite-snap/<set>/<n>/…` (Paths
column). Restore by a subpath of that path, **as root**, to keep the numeric uid/gid
the containers expect:

```bash
rs -r rclone:inxt:<remote> ls <id> | head        # what is below it
rs -r rclone:inxt:<remote> restore <id>:<vol>/.offsite-snap/services/0/<project> \
  --target /srv/services/<project> --exclude-xattr 'security.*' --verify
(cd /srv/services/<project> && docker compose up -d)   # and check the service

# E3: the latest snapshot of a set
rs -r rclone:inxt:<remote> snapshots --host nas --tag <set>   # the latest must not be seed-partial; Paths gives the <n>
rs -r rclone:inxt:<remote> restore latest:<vol>/.offsite-snap/<set>/<n>/<project> --host nas --tag <set> \
  --target /srv/services/<project> --exclude-xattr 'security.*' --verify
```

- Order: `services` first, one project at a time; `clouds` after (`chown` to the new user if needed).
- `--exclude-xattr 'security.*'` always: the SMACK labels some NAS set make `restic restore` fail without it.
- `latest` always with `--tag <set>`: without it, it is the repo's latest snapshot, maybe of another
  set (`path …: not found`). With the NAS running, in the window of section 9.
- If it stops, rerun the same command: it resumes and skips what is already right.
- Each `restore … --verify` must exit with 0.
- Write down the duration and the MB/s (RTO).

## 7. Damaged `config` or `keys`

If restic does not open the repo with the right password ("no key found"), the kit's
copies are the originals:

```bash
rclone copy inxt:<remote> <disk>/<repo>          # repeat it until it copies nothing
cp "$K/repos/<repo>/config" <disk>/<repo>/config    # and the same with keys/<id>
restic -r <disk>/<repo> check --read-data
restic -r <disk>/<repo> restore <id>:<subpath> --target <target> --exclude-xattr 'security.*' --verify
```

## 8. Keep backing up from the new NAS

1. Disable the old NAS's scheduled `run-due` (`tick` before 0.5.0) **before** you enable the new one's: there can be only one writer.
2. Mount the data at the same paths: restic reuses the parent snapshot.
   If they change, the first backup rereads everything and uploads very little (deduplication), but the deletion check
   flags every earlier snapshot (`does not match this config: paths ... are not set X's`) and blocks
   `forget`/`prune` (exit 13): check they are the old NAS's and acknowledge (ack) them (guide, 8.2).
   With the initial backup half done, the batch plan refuses (guide, 4.6).
3. `internxt-offsite install --base-dir <BASE>` (guide, 2.1).
4. Copy `config.toml`, `secrets/` and `state/` from the old NAS.
   If the NAS was lost (E2) there is no `state/` and the start is not equivalent (the plan does not cover this case):
   - `restic.pw` from the kit; `etc/config.toml`, the hooks and the exclude files from the kit, at the same paths under `BASE`, owned by root and the hooks `chmod 755` (check `base_dir`, the data paths and the container names in them); with a kit from before v0.3.1, `config.toml` rebuilt with `config`, with the same remotes and set names; `secrets/hc.url` created again (it is not in the kit; without it `doctor` fails with `missing hc.url`).
   - The initial backup of each set is measured and planned again: it rereads everything and uploads very little.
   - All packs are unverified again. `forget` and `prune` delete nothing until all of them are read back, and every backup and `verify` exits with 1 (`packs unverified longer than verify.max_unverified_weeks`) while any pack uploaded more than 4 weeks ago is left.
   - Once the initial backups are planned again, every backup reads them back until its window ends (03:30); the `unverified packs` line of `status` goes away when it is done.
5. If `secrets/rclone.conf` does not come along: log in with `config`, `Internxt login` (guide, 2.3).
   With `[disk]`: `secrets/rclone-cloud.conf` is not in the kit either: `internxt-offsite rclone config` again (guide 15.1).
6. `doctor` green.
7. Schedule `run-due` every 15 min: `doctor --fix`, or a systemd timer or the NAS's task scheduler with the line `install` prints.
8. New `recovery-kit create`, `recovery-kit test` with both YubiKeys, and `restore-test`.
9. Delete the temporary material: `rm -rf "$K" ~/yk-id.txt` and `shred -u "$D/rclone.conf"`.

## 9. Yearly rehearsal

On a machine **other than the NAS** (live USB or VM) and with no access to the NAS. The first one when
the initial backup of `services` finishes; after that, once a year.

With the NAS running (this rehearsal, E1 from Internxt or E3), restore after
the daily backup passes its check (`OK    repo <R> check: no structural errors` in `logs/tick.log`;
while the repo is still in its initial backup there is no check), and finish before the next 04:30. Start when the
`verify` of 06:00 has ended, and never on a Sunday (`maintenance` at 07:00). With `--retry-lock` the restore
only waits for the NAS; the NAS pays the cost: while you restore it cannot take its exclusive lock, and its
check, `verify` or `prune` exit with 11, are retried once after 30 min and then fail (alert).
Nothing is lost.

- [ ] The kit's sha256 matches the one written down and it is the latest exported.
- [ ] **YubiKey A only**: `age-plugin-yubikey --identity` and `recovery-kit test -i` (or `age -d … | tar -t`) give OK.
- [ ] **YubiKey B only**: the same. Both PINs are known.
- [ ] Manual decryption (section 3) works without `internxt-offsite` and `sha256sum -c` gives all OK.
- [ ] The password manager holds the same `restic.pw` as the kit.
- [ ] The new login (section 5) works with the credentials kept apart, and the next day `doctor` is still green on the NAS.
- [ ] The kit's `repos/<repo>/config` and `keys/*` copies match the remote ones
      (`rclone cat inxt:<remote>/config | sha256sum`; `rclone lsf --files-only inxt:<remote>/keys`).
- [ ] A `services` project restores completely (section 6) and works with `docker compose up -d`.
- [ ] POSIX ACLs of the shared folders: `getfattr -d -m 'system.posix_acl' <file>` on the NAS and on the restored copy.
      If they are not restored, write it down in this section.
- [ ] `versions.txt` matches `sha256sum <BASE>/bin/{restic,rclone}` on the NAS; if not, a new `recovery-kit create`.
- [ ] Write down the date, the duration, the MB/s and the problems, and update this
      runbook and `RUNBOOK.txt` (`internal/escrow`).
- [ ] Cleanup: `rm -rf "$K" ~/yk-id.txt "$D"` (`shred -u` the `rclone.conf` first). If the machine is not yours, destroy the VM or the disk.
