# internxt-offsite: manual tests

How to test the tool end to end before putting it into production.
Blocks 1 and 2 were run on 2026-11-27 (commit `4be07b1`) against a local
remote; the outputs in the tables come from that run. Against real Internxt it is
slower (3 requests per second).

All of block 2 (2.1-2.8) passed on 2026-11-28 on the laptop against real Internxt
(commit `9cc8803`): same outputs as the tables; `run` about 70 s, `verify` about 65 s.

The live test (2.7) passed on 2026-11-27 on the NAS under `inxt:probe/` (133 s) and on
2026-11-28 on the laptop under `inxt:dev/` (130 s, commit `9cc8803`).

Block 3 (btrfs, hooks, signals, SMACK) was run on 2026-11-30 on a NAS with Btrfs
against a local remote (§3).

Blocks 1-3 were run before the seed order changed (2026-12-02: uploads first, a spot check, then
the read-back of everything in the same `run` once nothing is left to upload); in 2.4 the first
`run` now ends with `0 packs unverified`. Not run again by hand since.

Speeds, the upload path and a login during a run were measured against real Internxt on
2026-12-01 and 2026-12-02 (§4). The seed order of 2026-12-02 was run on the NAS against real
Internxt that same day, with 24 GiB in three short windows (§4.6).

Not tested: a seed of real size over several days, real Internxt errors (wrong 2FA, expired
session, 402, account full 420) and, on the NAS, the task scheduler task, Healthchecks and
`docker compose up -d` on restored data (§3).

## 1. Automatic tests (laptop, without touching Internxt)

```sh
make test          # unit tests with -race
make test-umask    # the same under umask 002 and 077
make lint
make integration   # about 3 min, simulated local remote
```

## 2. Manual test with the real account (laptop, about 20 min)

Everything stays under `inxt:dev/ixo-test/`; it does not touch `offsite/`.

### 2.1 Prepare

```sh
make build && bin/internxt-offsite install --base-dir ~/ixo-test
ixo() { ~/ixo-test/bin/internxt-offsite -c ~/ixo-test/etc/config.toml "$@"; }
mkdir -p ~/ixo-test-data/photos/sub
echo hello > ~/ixo-test-data/photos/a.txt
head -c 3000000 /dev/urandom > ~/ixo-test-data/photos/sub/b.bin
(umask 077; openssl rand -base64 32 > ~/ixo-test/secrets/restic.pw)
```

`install` warns that you are not root (`WARN  install: not running as root`); on the
laptop that is expected. Running `install` again updates the binary in `~/ixo-test/bin`.

### 2.2 Test config

Replace the one `install` writes, which points to `offsite/` and to Healthchecks:

```sh
cat > ~/ixo-test/etc/config.toml <<EOF
[general]
base_dir = "$HOME/ixo-test"
drift_roots = ["$HOME/ixo-test-data"]

[repos.crit]
remote = "dev/ixo-test/restic-crit"

[[set]]
name = "photos"
repo = "crit"
order = 1
paths = ["$HOME/ixo-test-data/photos"]

[notify]
type = "none"
EOF
chmod 600 ~/ixo-test/etc/config.toml
```

### 2.3 Login

`ixo config`, `Internxt login` (arrow keys and Enter), and exit with `Quit without saving`:

```text
email> 
password>                (not shown as you type)
2FA code (blank if the account has none)> 
  logging in...
  login OK
```

If it fails, it prints a single line: `login failed: <reason>` or, if rclone exited without error, the error from the check (e.g. `rclone lsjson: ...`).

### 2.4 Full flow

One at a time:

| Command | Expected output |
|---|---|
| `ixo doctor` | all `OK`, one `WARN` for not being root and `FAIL  repo crit: not initialised` (exit 1) |
| `ixo init crit` | `OK    repo crit: initialised at rclone:inxt:dev/ixo-test/restic-crit` |
| `ixo doctor` | `OK    repo crit: 0 snapshots`, exit 0 |
| `ixo run` | `SEED  set photos: tranche 1/1 started` and `OK    set photos: snapshot ...` |
| `ixo status` | `seed-complete (1/1)`, real quota, `tripwire: deletes allowed` |
| `ixo verify` | `check: structure consistent` and `read-data n/52: passed` |
| `ixo drill` | `2 files equal the source` and `WARN  escrow crit: no escrow copy to compare` |
| `ixo run` and `ixo verify` again | `0 packs unverified` |
| `ixo forget` | `OK    forget set photos: removed 0 of 2 snapshots` |
| `ixo prune` | `pruned with --max-repack-size 0`, `unused space repo crit: 0.0%` |

A `forget` without the second pass of `run` and `verify` is refused with
`FAIL  seed: not complete: nothing is deleted until every set is seed-complete and every pack read back`.
That is the brake, not a failure.

### 2.5 Escrow without a YubiKey (optional)

```sh
(umask 077; go run filippo.io/age/cmd/age-keygen -o ~/ixo-test/id.txt)   # from the repo; prints the public key
```

| Step | Expected output |
|---|---|
| `ixo config`, `Escrow` › `recipients` › `+ add`, paste the `age1...` key, go back with `Esc` and `Save and quit` | config written |
| `ixo escrow export` | `OK    escrow kit .../kit-YYYY-MM-DD.tar.age (1 recipients)` and its sha256 |
| `ixo escrow test -i ~/ixo-test/id.txt` | one `OK` per member and `6 members match the manifest` |
| `ixo drill` | `OK    escrow crit: config and keys equal the escrow copy` |

### 2.6 Manual restore (as in `docs/dr-runbook.md` §5 and §6)

```sh
export RCLONE_CONFIG=~/ixo-test/secrets/rclone.conf RESTIC_PASSWORD_FILE=~/ixo-test/secrets/restic.pw
A="serve restic --stdio --append-only --timeout 15m --contimeout 1m --low-level-retries 10 --tpslimit 3 --tpslimit-burst 3"
rs() { ~/ixo-test/bin/restic --retry-lock 3h -r rclone:inxt:dev/ixo-test/restic-crit -o rclone.program=$HOME/ixo-test/bin/rclone -o rclone.connections=4 -o "rclone.args=$A" "$@"; }
rs snapshots
rs restore latest --tag photos --target ~/ixo-test/restore/manual --exclude-xattr 'security.*' --verify
diff -r ~/ixo-test-data/photos ~/ixo-test/restore/manual$HOME/ixo-test-data/photos && echo SAME
```

### 2.7 Live test

About 3 min. Creates and deletes its own folder `inxt:dev/ixo-live-<unix>-<pid>/`; if
`inxt:dev/` did not exist, it is left created and empty.

```sh
make live                                                             # inxt remote from ~/.config/rclone/rclone.conf
IXO_LIVE_RCLONE_CONFIG=$HOME/ixo-test/secrets/rclone.conf make live   # or the test's conf (2.3)
```

### 2.8 Clean up

Deletion in Internxt is final. With the `RCLONE_CONFIG` exported in 2.6:

```sh
~/ixo-test/bin/rclone purge inxt:dev/ixo-test
```

## 3. NAS (as root)

Run on 2026-11-30 on a NAS with Btrfs (btrfs-progs 5.16.2, binary from commit `46bf53e`)
in a throwaway install whose `inxt` remote was a local alias (no Internxt); everything was
deleted at the end. Each command ran with the task scheduler's `PATH`:
`env -i PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin`.

| Test | Result |
|---|---|
| `install`, `doctor`, `init`, `run` (one-tranche seed) and incremental | OK; `btrfs` was in `/usr/bin`; the default config next to the binary works without `-c` |
| Snapshot | read-only at `<vol>/.offsite-snap/<set>/0`; restic backs up `…/0/<subpath>`; deleted at the end. The empty directories `<vol>/.offsite-snap/<set>/` remain (on purpose) |
| Hooks | environment of guide §2.4 (`SNAPSHOT_PATH` inside the snapshot, fixed `PATH`); `post_hook` runs right after the snapshot and sees its contents |
| `pre_hook` with a non-zero exit | set not backed up, `post_hook` with `HOOK_RESULT=fail`, exit 3 |
| Group-writable hook | not run, exit 3 |
| tmpfs mounted under a set's path | `doctor` FAIL and `run` exit 3 with `mounts below it at …`; OK after unmounting it |
| Nested subvolume | `doctor` FAIL; OK after deleting it |
| Set on a plain folder of the volume's root subvolume, which holds system subvolumes (2026-12-01, commit `283bd30`) | `doctor` OK; still OK with a subvolume beside the path; FAIL naming only a subvolume below the path; OK after deleting both |
| SIGTERM mid-backup | deletes the snapshot, exit 1 |
| SIGKILL mid-backup | the snapshot stays; the next `run` deletes it and backs up fine |
| SMACK: `restore … --exclude-xattr 'security.*' --verify` (runbook §6) | exit 0 and the file equal to the source; without the option restic fails (`xattr.LSet … security.SMACK64: operation not permitted`) |

- SIGHUP also left the snapshot with that binary; it is now handled as SIGINT unless it
  was ignored at start (e.g. with `nohup`).
- With the local remote, each interrupted upload left a truncated pack under its final name and
  the read-back flagged it (`CRIT … do not match their sha256 name`): this comes from rclone's
  local backend; with Internxt an interrupted upload leaves no file (checked earlier on the real account).
- Restored files take the SMACK label of the target directory (transmute), not the one
  of the process that restores.

Pending:

1. Restore a compose project to a new folder with the command in `docs/dr-runbook.md` §6
   and run `docker compose up -d`. If the container cannot read its data, fix the
   SMACK label before taking the runbook as good.
2. The task scheduler task (guide §5) and Healthchecks (guide §6).

## 4. Measurements against real Internxt (2026-12-01 and 2026-12-02)

Run with restic 0.19.1, rclone 1.76.0 and the tool's own rclone settings (`--tpslimit 3`, 4
connections, 128 MiB packs), on random data under the account's test folders. Everything was
deleted at the end.

### 4.1 Login while a run uploads

Laptop, 300 MB capped at 1 MiB/s. Two minutes into a 7 min `run`, `config` › `Internxt login`
with a 2FA code.

| Check | Result |
|---|---|
| The `run` in progress | went on for 4.5 min and ended with exit 0 |
| `doctor` afterwards | all `OK`, `login: inxt: lists` |
| `verify` afterwards | exit 0 |
| `secrets/rclone.conf` | rewritten 40 times in 9 min, before and after the login |

What it means: a new login does not disturb a run that is uploading, so the wizard needs no lock
against it. rclone rewrites its config file all the time, so comparing that file before and after
proves nothing. Not covered: a token renewal in the middle of a run, and two writes of the file at
the same instant.

### 4.2 How a pack is uploaded

| Check | Result |
|---|---|
| 128 MiB file, rclone defaults | multipart: 5 parts (4 of 30 MiB and 1 of 8 MiB) |
| 64 MiB file, rclone defaults | one request |
| 140 MiB file with `--internxt-upload-cutoff 256M` | one request, accepted, sha256 equal after download |
| restic backup with that option | no multipart upload in rclone's log; without it, one per pack |

What it means: rclone's Internxt backend uploads every file of 100 MiB or more in parts, so every
128 MiB pack took that path. One report (internxt/cli#313, not confirmed by Internxt) describes
multipart objects stored with the right size and the wrong content. The tool now passes the option
and each pack goes up in one request.

### 4.3 Speeds

| Where | Upload, one request | Upload, multipart | Read-back download |
|---|---|---|---|
| Laptop on WiFi, 4 × 2 GiB | 25.5 and 26.6 MB/s | 26.4 and 27.2 MB/s | 36 MB/s (9.2 GB in 255 s) |
| NAS on a wired 600 Mbit/s line, 4 × 5 GiB | 29.5 and 29.8 MB/s | 28.9 and 30.2 MB/s | 74.6 MB/s (21.5 GB in 288 s) |

No bandwidth cap in either. The download is the read-back's own command
(`rclone hashsum sha256 --download --checkers 4`).

What it means:

- Uploading a pack in one request costs no speed: the two modes differ less than two equal runs do.
- The upload is limited by Internxt, at about 30 MB/s whatever the line; the download takes the whole line.
- The default cap `25M` holds both at 26 MB/s, so reading everything back takes as long as uploading
  it. `"00:00,25M:off"` caps only the upload.
- These are best-case figures: one large random file. Many small files upload slower.

### 4.4 Integrity

All 240 packs of the two benches were downloaded and hashed (76 from the laptop, 164 from the NAS;
224 of them of 100 MiB or more, about half uploaded by each path): every sha256 equals its name.

What it means: no corruption was seen. That only bounds the failure rate below about 1 pack in 80
(none in 240, at 95 %); it does not show that uploads never fail, which is why every pack is still
read back.

### 4.5 What the speeds mean for the seed

Until 2026-12-02 each run read back the 7-day average of the uploads before its tranches, with no
time limit, and a tranche started only if it fitted the rest of the window. With download and
upload at the same speed that left room for a 20 h tranche on about 2 days of 7.

With the order of 2026-12-02 (uploads first, a spot check, everything read back when nothing is
left to upload), 10 TB at the capped 26 MB/s take about 5 days to upload and 5 more to read back,
or under 2 days to read back with `25M:off`. These are sums from the measured speeds, not a real seed.

### 4.6 The seed order, three runs in a row

NAS, commit `2c8fee3`, one set of 24 files of 1 GiB of random data, `bandwidth.timetable = "6M:8M"`
and `seed.tranche_target = "45m"`, which gives two tranches (15 and 9 GiB). Before each `run` the
schedule was rewritten so that the window ended 38, 80 and 90 minutes later. `run` was started by
hand, not by `tick`.

| Run | Output | What it shows |
|---|---|---|
| 1, 38 min | `tranche 1/2 started, about 42m40s`, then `window ended in tranche 1/2; about 3774873600 bytes to upload again`; exit 0 at the second the window ended | A tranche that does not fit starts anyway and the end of the window cuts it. 91 packs (11.4 GiB) were up |
| 2, 80 min | `read-back: 8 packs and 3 index/snapshot files match, 83 packs unverified; spot check, the rest waits for the seed uploads to end` | The spot check reads 8 packs before the uploads and does not wait for the rest |
| | `tranche 1/2`: `4331325280 bytes added`; `tranche 2/2`: `9664676211 bytes added`; `status`: `seed-complete (2/2)` | The cut tranche went on from restic's last index save: only the 4 GiB that were missing went up |
| | `read-back: 119 packs and 7 index/snapshot files match, 71 packs unverified; the window ended, the rest waits for the next run`; exit 0 | With nothing left to upload, the rest of the window reads back, and the end of the window cuts it without an error |
| 3, 90 min | `0 bytes added`, `read-back: 71 packs and 1 index/snapshot files match, 0 packs unverified`, `check: structure consistent`; exit 0 after 27 min | The next run finishes the read-back and the structural check starts |
| `verify` | read-back with nothing left, `check` and `read-data 6/52` passed; exit 0 in 8 min | The repo is sound after two cuts |

What it means:

- The three rules hold against real Internxt: upload first, a small spot check each day, everything
  read back in the time left over. No run failed because a window ended.
- All 198 packs match their sha256. restic uploaded each in one request (§4.2).
- The cut cost less than the estimate: the folder ended at 24.5 GiB for 24.0 GiB of data, so about
  0.5 GiB went up twice, where `status` reserves 3.5 GiB (10 minutes at the full rate). The estimate
  is a ceiling.
- Found: after run 1 `status` showed `unverified packs: 0` with 91 packs up and none read. A run
  counts before its uploads and `status` dates that count at the end of the run, so during a seed
  the figure lacks that day's uploads. Only the display: `forget`, `prune` and the lag alarm list
  the repo again. Fixed since: a run whose window ends while it uploads lists the repo again at the
  end, without reading, and reports that count (`TestVerifyRecount`).

Not covered: `tick` and the scheduler, a window that ends during the spot check, several sets or
repos seeding at once, a cap that changes during the run, and a seed long enough for the lag alarm.

## 5. Disk copy

Run on 2026-12-25 on the NAS of section 3, with a Btrfs image on a loop device instead of a disk and a folder
instead of a cloud account: all of the table but `eject` of a real disk, `run-due` and the restore on
another machine (done on the NAS), plus damage in the image and its repair. It found that the copy, and the restore of the guide, failed on the SMACK labels; both
are fixed since 0.6.0. The same day, a copy to a real disk with a cloud account: equal to the source, but a SIGTERM
during its scrub was not obeyed for 1 h 38 min; fixed since 0.6.1. `eject` and the swap of two disks went well.

For 0.7.0, again with an image on a loop device: `run-due` cut in the scrub and in rsync, the damage before a cut
and the 1000 deletes, all as in the table. An account that takes over 6 h is only in `make test`.

`make test` and `make integration` cover a copy end to end with fake `lsblk`, `findmnt`, `mount`,
`umount` and `btrfs scrub` on a Btrfs folder. By hand, as root, with a spare USB disk
(`mkfs.btrfs -L ixo-test`), a test install with `[disk]` `label = "ixo-test"`, a small set and one
test cloud account (guide §15):

| Test | Expected |
|---|---|
| `doctor` with the disk out, then in | `WARN  disk: no disk with the label ...`, then `OK    disk: /dev/sdX1, filesystem <uuid>` |
| `disk --dry-run` | no `FAIL`, no hook ran, nothing new on the disk, `state/disk.json` unchanged |
| `disk`, twice | `snap/<today>` read-only (`btrfs property get`), `RESTORE.txt`; the second copy writes 0 files |
| Delete 150 of 400 files of a set without `expected_size`, `disk` | `FAIL  set X: ... more than a quarter`, exit 3, no prune; next `disk` exit 0 |
| Empty the test account's folder, `disk` | `FAIL  account A: A lists nothing ...`, its copy untouched |
| Two disks with the label plugged in | exit 1, `leave only one` |
| `disk` and `eject` at once | `WAIT  eject: ...`, then `OK    eject: ...` when the copy ends; the disk is gone from `lsblk` |
| `run-due` with `schedule` due, disk in, a `start` running | the disk copy runs anyway |
| SIGTERM during rsync | post hook ran, no `snap/<today>`, unmounted, exit 1 |
| SIGTERM right after `START scrub`, and later in it | `PAUSE scrub`, unmounted within seconds; `status`: `not complete`, with a clean copy of today; the next `run-due` ends the scrub (`btrfs scrub status`: `finished`) |
| The same, with a file of the disk broken before the part that was read (`uncorrectable_errors: 1` after the cut) | the next `run-due` reports the damage, exit 3 |
| SIGKILL during rsync, then `run-due` | it copies again at once, exit 0 |
| Delete over 1000 files of the test account, `disk` | `FAIL  account A: ...`, its copy untouched |
| Restore of guide §15.4 on another machine | files equal to the source |
