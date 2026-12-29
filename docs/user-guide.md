# internxt-offsite: user guide

Off-site copy of the NAS to Internxt: restic → `rclone serve restic --stdio --append-only` →
rclone's native `internxt` backend. Optional second copy to rotated disks: section 15.
End-to-end tests before production: `docs/manual-tests.md`.

## Conventions

- `BASE` is the `base_dir` of the configuration (in the examples, `/srv/internxt-offsite`).
- Everything runs as root over SSH. rclone is not in the NAS `PATH`: use `$BASE/bin/rclone`.
- `-c FILE` (`--config FILE`) is the same as `INTERNXT_OFFSITE_CONFIG` and goes before the command. With neither,
  the config comes from the real binary, with symlinks resolved: `$BASE/bin/internxt-offsite` reads
  `$BASE/etc/config.toml`, never the one in the current directory. With `go run` or a binary outside
  `$BASE/bin`, `-c` is needed:

```sh
export BASE=/srv/internxt-offsite
export INTERNXT_OFFSITE_CONFIG=$BASE/etc/config.toml
$BASE/bin/internxt-offsite status
```

## 1. Requirements

- [ ] NAS or Linux server, x86_64 or arm64, SSH as root. Btrfs only for sets with `snapshot = "btrfs"`.
- [ ] `btrfs-progs` in the scheduler's `PATH` (section 5) for sets with `snapshot = "btrfs"`.
- [ ] `internxt-offsite` binary for linux/amd64 or linux/arm64. `install` downloads `restic` 0.20.0 and
      `rclone` 1.76.1 with their sha256 checked; without network, copy them yourself to `BASE/bin/`.
- [ ] Docker is **not** a requirement of the tool: only your services and the hooks that call it use it.
- [ ] Internxt account whose plan includes rclone access, and 2FA. The email, the
      password and the 2FA recovery codes are kept elsewhere: the recovery kit does not hold them.
- [ ] A Healthchecks.io account: `setup` and `run-due` create the checks of section 6 from a project API key.
- [ ] Password manager for `restic.pw` and the recovery kit.
- [ ] Recovery kit: 2 YubiKeys with PIV and PIN, and `age-plugin-yubikey` on the machine that creates the kit.
- [ ] Portability requirements (section 14), before the initial backup.

## 2. Installation

`setup` does sections 2 to 5 in one go and asks only what it needs. As root, in a terminal:

```sh
./internxt-offsite-linux-amd64    # with no command, in a terminal, it runs setup
```

| Screen | Asks | Does by itself |
|---|---|---|
| 1 Install folder | the folder (`/srv/internxt-offsite` by default): new, empty (or holding only this program or `lost+found`) or an earlier install, only letters, digits and `/._-` (`install` sets its owner and mode); not asked when it runs as `$BASE/bin/internxt-offsite` | `install` (2.1). If `base_dir` in the config names another folder (it was moved), sets it to this one |
| 2 Internxt account | email, password and 2FA code, only when the login does not work | the login of 2.3 |
| 3 Backup password | whether there are backups from an earlier install. No: to paste the password it shows back, as proof that it is saved. Yes: their password, twice (checked at step 6 against the repos that exist; if it is wrong, delete `secrets/restic.pw` and run setup again) | `secrets/restic.pw` (new: 26 base32 characters, 130 bits) when there is none; an existing one is never replaced |
| 4 What to back up | the folders, one per line; which are the most important; that what lies next to them is not backed up | one set per folder, named after it. Important ones: repo `crit`, first in order and the only ones backed up above 95 % of the quota; the rest: `main`. `btrfs` snapshot when the folder passes the check of `doctor`, otherwise live files (it shows why). `monitored_folders`: the parent folders; `unmonitored_paths`: what lies next to the chosen folders. A running docker compose project with its compose files inside a folder gets `etc/hooks/<set>-pre.sh` (the project's running services to `state/hook-<set>-<project>.running`, then `docker compose -p <project> stop`) and `-post.sh` (`start` of those services only: not one-shot ones, nor ones stopped on purpose; a list it could not start stays for the next backup); without a snapshot it asks first, since the apps then stay stopped for the whole backup |
| 5 Alerts | a Healthchecks API key (read-write, from the project's Settings › API Access); skipping takes a second answer | creates the checks `ixo-daily`, `ixo-seed`, `ixo-verify`, `ixo-monthly` and `ixo-tripwire` (name and slug) with the periods of 6.1 and every integration of the project; a check with one of those slugs, hand-made too, is updated in place (same ping URL), not duplicated; writes `secrets/hc.url` and `secrets/hc.key`. With a valid `hc.url` and no `hc.key` (alerts made by hand) it asks for the key to recreate them; Enter keeps them as they are. |
| 6 Finish | nothing | validates and writes the config; `init` of each repo that does not exist; `doctor`, showing only what is not `OK` and stopping on a `FAIL`; the task of section 5, in place of any earlier `internxt-offsite … run-due` (or `… tick`) line of the crontab (if that fails, setup ends with an error that prints the command for the NAS scheduler). Nothing has run yet, so the first `run-due`, within 15 minutes, starts the first backup (output in `logs/tick.log`) |

- Run it again at any time: a step already done shows `✓` and is skipped. At step 4,
  `Keep these folders?` keeps the sets as they are, edits made with `config` included; choosing
  again rebuilds sets, repos, `monitored_folders` and `unmonitored_paths` (per-set excludes, expected size, retention and own hooks are lost).
- Ctrl-C stops it; every step is safe to repeat.
- One install per machine: `setup` or `doctor --fix` of a second install takes over the scheduled task of the first, which then never runs.
- Without root it warns and goes on (tests); on the NAS, run it as root.
- Schedule, bandwidth, retention, expected size and recovery kit keep their defaults: change them with `config` (3.1).
- The rest of this section and sections 3 to 5 describe what `setup` does, and the manual way.

### 2.1 Install the layout

```sh
make build                                                   # in the repo: bin/internxt-offsite
./internxt-offsite install --base-dir /srv/internxt-offsite   # on the NAS, as root
```

Instead of `make build`, a release binary (`internxt-offsite-linux-amd64`, or `-arm64`) will do
if it first passes `sha256sum -c SHA256SUMS --ignore-missing` and
`gh attestation verify internxt-offsite-linux-amd64 --repo nogcode/internxt-offsite`.

`install` is idempotent:

- creates `bin/`, `etc/`, `etc/hooks/`, `escrow/` (0755) and `secrets/`, `state/`, `logs/`,
  `cache/`, `tmp/`, `restore/` (0700), and fixes the mode of those that already exist; copies its binary to `bin/`;
- downloads restic and rclone and checks their sha256 before installing anything;
- writes an initial `etc/config.toml` if none exists (no sets or public keys); an existing one is kept;
- fails if `bin/internxt-offsite`, `bin/restic`, `bin/rclone`, `etc/config.toml` or their
  directories up to `BASE` are not owned by root or are writable by group or others (`run-due` runs them as root);
- prints the next steps.

To update, run the new binary's `install` on the same `BASE` while nothing runs (`status`), then `doctor`: it
replaces the three binaries and keeps the config, the secrets and the state. If `doctor` shows `WARN  schedule`, run `doctor --fix` (5). Then create the recovery kit again (11).

`BASE` is absolute and has no spaces, quotes, `\` or commas: restic splits the path of `bin/rclone` on them.

The tool does not back up `BASE`. Do not put `BASE` inside a NAS shared folder (ACLs are not checked).

### 2.2 Secrets

`secrets/` is 0700; each file is owned by root and no more open than 0600 (0600 or 0400).

| File | Content | Who creates it |
|---|---|---|
| `secrets/restic.pw` | one line: restic password (encrypts both repos) | you |
| `secrets/hc.url` (any name under `secrets/`) | one line per check (6.2) | `setup`, or you, if `alerts.type = "healthchecks"` |
| `secrets/hc.key` | Healthchecks project API key (read-write) | `setup`; `run-due` keeps the checks as the config needs them with it (6.1) |
| `secrets/rclone.conf` | `[inxt]`, `type = internxt`: email, obscured password, mnemonic and token | the login (2.3). 0600 and **writable**: rclone rewrites the token on every use |

```sh
umask 077
openssl rand -base64 32 > "$BASE/secrets/restic.pw"   # copy it NOW to the password manager
```

- If you lose `restic.pw`, you lose the data.
- `rclone.conf` gives full access to the Internxt account. Do not copy it off the NAS.

### 2.3 Internxt login

```sh
$BASE/bin/internxt-offsite config      # Internxt login
```

Needs `install` first. Uses the wizard's `base_dir` (`General`), even if not saved yet.

| Situation | The wizard asks | Runs (showing nothing from rclone) |
|---|---|---|
| No `secrets/rclone.conf` | `email`, `password` (no echo in a terminal), `2FA code` | `rclone config create inxt internxt --all --no-output` |
| A valid `[inxt]` already exists | only `2FA code` | `rclone config reconnect inxt:` |
| The conf is not 0600 or its `[inxt]` is not `internxt` | nothing: `...; login not started (for a new login, move the file away and choose Internxt login again)` | — |

- `2FA code` blank if the account has no 2FA. A blank email or password cancels without running anything.
- A password with leading or trailing spaces, or that is not UTF-8, does not start the login (`login not started: ...`): rclone would not receive it unchanged.
- The answers go to rclone on its standard input: the password does not show in the process list or on screen. rclone has 2 minutes.
- Then `logging in...` and one line: `login OK` (conf checked and remote listed), `login failed: <reason>` if rclone fails, or the error of the check (e.g. `rclone lsjson: ...`).
- If the first login fails, the wizard deletes the half-written conf: choose `Internxt login` again and everything is asked again.
- If a reconnect fails (except for a missing 2FA code), the line adds which conf to delete if the email or password changed.

### 2.4 Hooks (optional)

`pre_hook` (before the snapshot) and `post_hook` (after), with paths relative to `BASE`
without `..` (e.g. `etc/hooks/pre.sh`). You write them, for example to stop or dump an app.

- The script and its directories up to `BASE` must be owned by root and not writable by group or others; otherwise it does not run and counts as a failure.
- Environment: fixed `PATH` (`/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin`), `HOME`,
  `SET_NAME`, `SET_PATHS` (separated by `:`), `SNAPSHOT_PATH` (what restic backs up; on btrfs,
  inside the snapshot), `BASE_DIR` and `STATE_DIR`. `post_hook` also gets `HOOK_RESULT` (`ok` or `fail`).
- If `pre_hook` fails, the set is not backed up and `post_hook` runs with `HOOK_RESULT=fail`.
- `hook_timeout` per set (30 min by default); when it expires the hook is killed and counts as a failure.
- With `btrfs`, `post_hook` runs as soon as the snapshot is taken; without btrfs, when the backup ends.

Example: a `pre_hook` that dumps the SQLite databases of a container without stopping it. The image
needs `sqlite3`, and the dumps must land below a path of the set:

```sh
#!/bin/sh
set -eu
docker exec <container> sh -euc '
mkdir -p /config/db-dumps
for db in /config/app.db /config/users.db; do
  out=/config/db-dumps/${db##*/}
  sqlite3 -readonly "$db" ".timeout 30000" ".backup $out.tmp"
  mv "$out.tmp" "$out"
done'
```

```toml
pre_hook = "etc/hooks/dump.sh"   # in the [[set]]; chmod 755, owned by root
```

- It needs no `post_hook` or rotation: each backup replaces the dump, and restic keeps the older versions.
- Give two databases with the same file name different dump names.
- If `docker` is not in the fixed `PATH`, write its absolute path.
- If one dump fails (e.g. the container is stopped), the whole set is not backed up and the alert fires.
- To restore: stop the app, copy each dump over its database, delete the old `-wal` and `-shm` files next to it
  and give the file back to the app's user.

## 3. Configuration

### 3.1 `config` wizard

Arrow-key menus: `↑`/`↓` (or `k`/`j`) move, `Enter` or `Space` choose, `Esc`, `q` or `←`
go back. In the main menu, `Esc` only moves the cursor to `Quit without saving`.

| Menu | Edits |
|---|---|
| `General` | install folder (`base_dir`), monitored folders, unmonitored paths, time per batch of the initial backup, default retention |
| `Repos` | repos: name and folder inside the remote (e.g. `offsite/restic-crit`); `+ Add repo`, `Remove repo` |
| `Backup sets` | sets: name, repo, order, paths, excludes, `btrfs`, hooks, minimum files and bytes, shrink limit, custom retention; `+ Add backup set`, `Remove backup set` |
| `Schedule` | cron of the backup, the verification and the maintenance |
| `Bandwidth` | speed limits (`bandwidth.speed_limits`, rclone `--bwlimit` syntax) and connections (1-8) |
| `Alerts` | alert service (`healthchecks` or `none`) and ping URLs file |
| `Recovery kit` | public keys (`age1yubikey1...`) |
| `Internxt login` | Internxt login (2.3) |
| `Save and quit` | validates and writes `etc/config.toml` (0600); `Quit without saving` exits without saving |

- Each menu shows its fields with the current value; a field that does not validate has `! <error>` next to it.
- Choosing a field prompts on one line: a blank Enter leaves it as it was, `-` clears an
  optional value. A value that does not validate is asked again.
- `Btrfs snapshot` and `Custom retention` are `[ ]`/`[x]` checkboxes: `Space` toggles them.
- Lists (paths, monitored folders, unmonitored paths, public keys) show one value per row:
  choose one to change it (Enter keeps it, `-` removes it) or `+ add` to add another.
- `+ Add repo` and `+ Add backup set` ask for the name; blank cancels. Removing asks for confirmation and only
  changes the configuration: nothing is deleted from the remote.
- Renaming or removing a set, moving it to another repo or taking a path out of it leaves snapshots that no longer
  match the config: backups go on, but the deletion check blocks `forget` and `prune` until you review it (section 8).
  `Save and quit` says so (`Note: the snapshots that set "X" already has ...`).
- If the configuration does not validate, `Save and quit` shows `Not saved, fix this first:` with one
  `key: error` line per failure and stays in the menu. The configuration does not accept inline secrets.

### 3.2 Example

`examples/config.example.toml`; if you copy it, replace every `<...>` and `/srv`.

| Key | Example value | Note |
|---|---|---|
| `general.base_dir` | `BASE` | absolute, no spaces, quotes, `\` or commas; never backed up |
| `general.monitored_folders` | `["/srv"]` | every top-level entry must be in a set, in the never-backed-up list or in `unmonitored_paths`; otherwise you get an alert |
| `repos.crit` / `repos.main` | `offsite/restic-crit` / `offsite/restic-main` | two repos, one password |
| `bandwidth.speed_limits` | `"00:00,25M"` | cap; `[Day-]HH:MM,RATE` entries (`Mon`…`Sun`) separated by spaces, `M` = MiB/s, `upload:download` |
| `bandwidth.connections` | `4` | default; if 429s show up, lower it to 2 |
| `schedule.max_retries` | `5` | per scheduled time (section 5) |
| `initial_backup.batch_upload_time` | `"20h"` | upload time of each batch of the initial backup at the measured speed; each one leaves a snapshot |
| `retention.default` | 14 / 4 / 12 / 2 | daily / weekly / monthly / yearly |
| `[[set]] photos` | repo `main`, order 2, `btrfs`, `expected_size` | hooks commented out |
| `alerts` | `healthchecks`, `ping_urls_file = "secrets/hc.url"` | a ping carries only the exit code |
| `recovery_kit.public_keys` | two `age1yubikey1...` | public keys |

An entry without a day applies to all seven; each slot lasts until the next one, wrapping around the week.
Weekdays at 2 MiB/s upload from 08:00 to 20:00 and no limit the rest of the time:
`"Mon-08:00,2M:off Mon-20:00,off Tue-08:00,2M:off Tue-20:00,off Wed-08:00,2M:off Wed-20:00,off Thu-08:00,2M:off Thu-20:00,off Fri-08:00,2M:off Fri-20:00,off"`.

Expected size (`expected_size`): an empty source is **not backed up** (exit 3): it is how an unmounted share looks.
A source with fewer files or bytes than `min_files`/`min_bytes`, or that shrinks more than
`max_shrink_pct` % from the last success, is backed up and the set then ends in
`FAIL  set X: smaller than expected: ...` (exit 3, so the alert fires): the earlier versions stay in the repo.
A shrink is reported once: the next backup compares with this backup.

Excludes (`exclude_file`, a file under `BASE`): one restic pattern per line. A line applies only below the paths
of its set: `cache` leaves out every `cache` inside the set, and not the set itself when a folder above it has that name.
A line that starts with `/` or `$` goes to restic as written: if it names a path of the set or a folder above it, the whole set is left out.
The disk copy takes fewer kinds of line (15.2).
A folder that holds a valid `CACHEDIR.TAG` file is not copied to the remote, only that file (restic `--exclude-caches`); the disk copy holds all of it.

## 4. First start

### 4.1 Preflight: `doctor`

| Line | Checks |
|---|---|
| `config`, `restic`, `rclone` | valid config; versions 0.20.0 and 1.76.1 |
| `schedule` | cron is running, starts `run-due` every 15 minutes and still will after a reboot (section 5). `WARN` when not: ignore it if another scheduler starts `run-due`. Not shown without root |
| `secrets` | `secrets/` 0700, files owned by root no more open than 0600; requires `restic.pw` and the ping URLs file |
| `base_dir` | binaries, `etc/config.toml` and their directories writable only by root. If it fails, `restic`, `rclone` and `login` show `SKIP ... base_dir failed` (nothing in `bin/` is run), and every other command refuses with exit 1 before running anything |
| `alerts` | `OK    alerts: Healthchecks ping_urls_file valid`, and `WARN  alerts: no ping URL for <check>: Healthchecks cannot alert about it` for each check without a URL. A missing file, another mode, a non-https URL or no `daily` gives `FAIL` |
| `recovery kit` | `WARN  recovery kit: no public keys, ...` while `recovery_kit.public_keys` is empty: no recovery kit can be created (section 11) |
| `rclone conf` | `OK    rclone conf: mode 0600, [inxt] type = internxt`. If it fails, `login` and `quota` show `SKIP ... rclone conf failed` |
| `login` | `OK    login: Internxt answers`. If it fails: exit 14 (login rejected) or 10 (network), and `SKIP  repo <r>: login failed` |
| `quota` | `OK    quota: X used of Y (N%)` (`rclone about`) |
| `repo <r>` | `N snapshots`; before `init`, `FAIL ... not created in the remote yet` and exit 1 |
| `btrfs set <s>` | paths on btrfs, with no nested subvolumes or mounts below |

### 4.2 Create the repos (once)

```sh
$BASE/bin/internxt-offsite init crit
$BASE/bin/internxt-offsite init main
```

`init` fails without touching anything if the repo already exists; `start` never creates one. `doctor` must show `0 snapshots`.

### 4.3 First backup

- Measured on a NAS on 2026-12-02 (128 MiB packs, no cap, one large random file): about 30 MB/s up, limited by Internxt, and 75 MB/s down, the whole of a 600 Mbit/s line (`docs/manual-tests.md` §4). The default cap `25M` holds both at 26 MB/s. Many small files upload slower: write down the real speed of yours.
- The first `run-due` after the task of section 5 is added starts it, as nothing has run yet; later ones at 04:30. Or start it by hand (no daily ping, same window until 03:30).
  Without `nohup`, closing the terminal or losing ssh stops the backup like Ctrl-C (post_hook, Btrfs snapshot deleted, report, no restic lock left),
  but what was uploaded since the last index save (up to about 10 min; all of it if the batch had run for less) stays orphaned until the next prune.
  To keep it running after you disconnect, use `nohup` (or tmux/screen) and output to a file, not to a pipe
  (if the reader of a pipe dies, the backup goes on and writes its report, but the rest of its output is lost):

```sh
nohup $BASE/bin/internxt-offsite start > "$BASE/logs/first-run.txt" 2>&1 &
```

- Check in Healthchecks that each check leaves the "new" state: `daily` and `tripwire` after the first `run-due`, `seed` with the first batch uploaded, `verify` at its first 06:00 and `monthly` with the first `maintenance` (the first Sunday after the initial backup). If one is still "new" past that point, its URL is missing or wrong (`WARN  alerts` from `doctor`, 6.2).

### 4.4 Output of the initial backup

| Line | Means |
|---|---|
| `BATCH set X: batch k/N started, about S in T` | batch k of N starts: at most S to upload, in about T |
| `OK    set X: snapshot ID, N new and M changed files, S uploaded, batch k/N` | batch uploaded, with snapshot |
| `BATCH set X: batch k/N waits for the next backup: only T of the upload window left` | under 30 min left; continues on the next backup |
| `BATCH set X: batch k/N paused, the upload window ended; the next backup goes on (about S go up again)` | cut at 03:30; the next backup goes on with it |
| `SKIP  set X: no batches of the initial backup now: ...` | the window is over, or the quota is above 85 % |
| `FAIL  quota: P% of the remote is used (limit 85%): no new batches of the initial backup; ...` | exit 12 |
| `SKIP  set X: batch k/N (about S) waits: it would fill the remote to P% ...` | the batch would go past 85 %; the next backup tries again |
| `OK    repo R read-back: ... packs unverified` | read-back of what was uploaded |
| `...; only a sample, the rest is read once the initial backup is uploaded` | while the initial backup of a set is uploading, only 8 packs of the last day's uploads are read back |
| `...; out of time, the next backup goes on with the rest` | the read-back stopped at 03:30 |

### 4.5 How the initial backup progresses

- Each set is split into batches of about `initial_backup.batch_upload_time` hours at the measured speed.
  Each batch leaves a `seed-partial` snapshot; the last one, `seed-complete`.
- Uploading comes first. Every night: the incrementals of what is already admitted, a spot
  check (8 random packs of the last day's uploads, read back), then batches until the
  window closes (03:30, one hour before the next backup). Order: `order` and name.
- When nothing is left to upload (every batch landed, or the quota gate), the rest of each
  window reads back every pack not yet verified, oldest first, and stops at 03:30. An initial backup that
  uploads for longer than `verify.max_unverified_weeks` alerts until its read-back catches up: raise it for that time.
- A batch need not fit in what is left of the window: it starts with 30 min or more left,
  the window end cuts it and the next backup goes on with it. So `initial_backup.batch_upload_time` sets how
  often a snapshot lands, not how much is uploaded per day.
- `bandwidth.speed_limits` also caps the read-back's download: `"00:00,25M:off"` caps only the upload
  (measured: reading back at 75 MB/s instead of 26).
- Quota > 85 %: no new batches. > 95 %: only the repo of the first set in order.
  Before each batch the quota is read again: if used space plus the batch goes past 85 %, the initial backup continues on the next one.
  The batch counts with its size on disk; only if that does not fit, a restic dry run reads it to leave out what is excluded
  or already uploaded (hours for a large batch; the result is kept for 7 days).
- A cut leaves orphaned what was uploaded since the last index save (about 10 min); a prune frees it.
- Complete when `status` shows no `initial backup` line and `unverified packs: 0`.

### 4.6 During and at the end of the initial backup

- [ ] Do not update the NAS system (it reboots).
- [ ] Do not change the paths of a set: incremental and batches refuse (`the paths of set X changed after its initial backup was planned ...`)
  until you delete the `.plan` it names; the next backup still fails the incremental (`no plan`) and starts again from batch 1 (what is already uploaded is not repeated).
- [ ] Do not run `forget` or `prune`: they are refused until the initial backup is finished.
- [ ] `status` every week: quota, batches.

## 5. Task scheduler

One task as root every 15 minutes (cron, systemd timer or the NAS scheduler). `setup` and `doctor --fix` add it to cron, as below; `install` prints the command with your path:

```sh
PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin /srv/internxt-offsite/bin/internxt-offsite -c /srv/internxt-offsite/etc/config.toml run-due >> /srv/internxt-offsite/logs/tick.log 2>&1
```

- Many NAS lose root's crontab at a reboot, so the task goes to the first of these that the running cron reads and that is not in memory (other lines stay):

  | Where | Systems |
  |---|---|
  | `/etc/cron.d/internxt-offsite` | Ubuntu, Debian and NAS built on them (TOS 7), Fedora, Rocky, Arch |
  | `/etc/config/crontab` or `/etc/crontabs/root`, and the crontab | QNAP QTS; busybox systems (Alpine, TOS before 7) |
  | root's crontab | the rest; `WARN  schedule` if a reboot loses it |

- Where `doctor --fix` fails or the `WARN` stays (Synology DSM, Unraid), add the command to the NAS's own scheduler. On TrueNAS use its Cron Jobs too: an update replaces `/etc`.
- Run `doctor` after a system update: it may delete the task. To stop the schedule, delete it.
- With a systemd timer, a long disk copy delays the backup: a timer does not start `run-due` again while one runs, and cron does.
- Check `PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin command -v btrfs`, and `docker` if your hooks use it.
- `logs/tick.log` keeps the `FAIL`, `CRIT` and `ALERT` lines, each with its local date and time; it does not rotate. A `run-due` with nothing to do neither writes nor pings and exits with 0.
- With another action in progress it exits with 0 and logs nothing; at a terminal it prints `SKIP  run-due: another task is still running, ...` with what is running.
- It also keeps the Internxt session alive (12.2).

| Action | When (`[schedule]` defaults) | What it does |
|---|---|---|
| `backup` | `30 4 * * *`: daily at 04:30 | incrementals, read-back and check; during the initial backup, batches until 03:30 |
| `verify` | `0 6 * * *`: daily at 06:00 | read-back, check and reread of the next part (section 9) |
| `maintenance` | `0 7 * * 0`: Sundays at 07:00 | forget, prune and restore test; never during the initial backup |

Retries, at most `schedule.max_retries` (5) per scheduled time, then the action waits for its next one; `0`: none.

- Stopped by a signal, a crash or a reboot: at the next `run-due`. The disk copy too (15.2).
- Exit 10 or a fatal restic error: 30 min later with one connection less.
- Exit 11: once, 30 min later. Any other failure, exit 14 too, is not retried.

### 5.1 Connection check

Before `start`, `verify`, `forget`, `prune`, `restore-test` and `maintenance`, `inxt:` is listed;
if that fails, no snapshot is taken and no hook runs (`FAIL  connection: rclone lsjson: ...`).
During the action it repeats every 30 s; if all probes fail for 5 min, restic is stopped:

```text
FAIL  connection: the remote did not answer for 5m0s (<first line of the last failure>), stopped restic: ...
```

Exit 14 if the last failure was a login one; 10 otherwise.

## 6. Healthchecks alerts

### 6.1 Checks

| Check | Period / grace | Ping | Alerts if |
|---|---|---|---|
| `daily` | 1 d / 6 h (30 h during the initial backup and until `unverified packs: 0`: each backup then lasts almost a day) | start and result of the backup from `run-due` | result other than 0, or no ping arrives |
| `seed` | 1 d / 4 d | each batch; after the initial backup, each backup that creates a snapshot | 4 days without a ping |
| `verify` | 1 d / 2 d | start and result of `verify` from `run-due` | check or read-back error, reread behind schedule |
| `monthly` (`maintenance`) | 7 d / 7 d | start and result of `maintenance` | forget, prune or restore test with an error, or not run |
| `tripwire` | 1 d / 6 h | each backup: 0 clean, 13 blocks, 1 if its check fails or is incomplete | deletes blocked (section 8) |
| `disk` | 1 d / 1 d | start and result of the disk copy (15.2) | a copy that failed, or none: also when no disk is plugged in |
| `rotation` | 7 d / 7 d | a clean copy to another disk than the last one | the disks were not swapped for two weeks |

With `secrets/hc.key` (`setup` writes it) `run-due` keeps them so, before its backup and its disk copy: it creates
the missing ones, `disk` and `rotation` too once `[disk]` has a `schedule`, sets the periods to those of the
config's schedules and the `daily` grace to the state of the initial backup (before the backup only: the disk copy
keeps that grace and does not ask the remote), and writes the URLs to 6.2.

- It calls Healthchecks only when one of those changes (`OK    alerts: N Healthchecks checks fit the config; ...`), so a
  period you change on the website stays until then; delete `state/hc-checks.json` to set them all again.
  On failure `WARN  alerts: ...`, and again before the next copy.
- It finds a check by its slug, `ixo-<check>`. It never deletes one: after you remove `[disk]`, or if you had made
  a check by hand under another slug, delete that one on the website.
- Without the key the checks are yours to create, with the periods of the table.

### 6.2 Ping URLs file

`secrets/hc.url`, mode 0600 or 0400, one `<check> <url>` line per check:

```text
daily https://hc-ping.com/<uuid>
verify https://hc-ping.com/<uuid>
monthly https://hc-ping.com/<uuid>
tripwire https://hc-ping.com/<uuid>
seed https://hc-ping.com/<uuid>
```

- The disk's checks go in a file of their own: `secrets/hc-disk.url`, or `disk.ping_urls_file`.
- `daily` is required (`disk` in the disk's file). https URL, no query or fragment.
- A check without a URL is not pinged (`WARN  alerts` in `doctor`); it does not change the exit code.
- An invalid file makes `doctor` fail; a backup only warns (`WARN  alerts: ...; no alerts are sent this time`).
- Pings carry only the exit code (`0`, `1`, `3`, `10`...); start pings are empty.

## 7. Exit codes

| Code | Meaning | What to do |
|---|---|---|
| 0 | OK | nothing |
| 1 | Error: forget or prune refused, `CRIT` in read-back or check, restore test with differences or with nothing compared, recovery kit with differences, wrong backup password, repo not created | `status`; full lines in `logs/tick.log`; sections 9 and 10 |
| 2 | Usage error or invalid configuration | `config`; `-h`; `forget --ask` without a terminal (10.2) |
| 3 | Partial: some set failed (unreadable source, a folder in no set, smaller than expected, hook, restic 3) | the set's `FAIL` line; fix it and `start <set>` |
| 10 | Transport: network, 429 or 5xx after retries, remote not answering | `run-due` retries; if the 429s repeat, `bandwidth.connections = 2` |
| 11 | Locked: another task is running (the message says which and how far it is), or restic reports a lock | wait; `status` |
| 12 | Quota above 85 %: no new batches | review the quota; do not force anything |
| 13 | Deletion check: deletes blocked | section 8 |
| 14 | Login rejected (401, expired session, 2FA), or `status 402` | 401: reconnect (12.2). 402: the plan or the account has no rclone access; a reconnect does not help |

- Full account: Internxt rejects the upload with `status 420` and `Max space used`; restic
  retries for about 15 min and the set ends in `FAIL  set X: restic backup: the remote is full (status 420 "Max space used"): free space or upgrade the plan`.
  It is a restic exit 1 failure: `start` and `run-due` exit with 3 (failed set) and `run-due` does not retry;
  it is not 10 or 14 (14 = login rejected or plan without rclone access). Free up space or upgrade the plan.
  Inferred from Internxt's published server code; not reproduced live.

## 8. What protects the data

- **Daily append-only.** `start`, `verify`, `restore-test` and `restore` use `--append-only`: restic cannot
  delete packs or snapshots (`forget` gets `403 Forbidden`). Only `forget` and `prune` delete; their `--dry-run` also goes through append-only.
- **Deletes are permanent.** rclone deletes without a trash; Internxt's trash (30 days)
  only covers what is deleted from the web.
- **Deletion check.** Audits every backup, `forget` and `prune` and blocks deletes if something does not add up. It never blocks backups.

### 8.1 Blocks

| Reason | What to do |
|---|---|
| `repo R: snapshot ... does not match this config: ...` (future date, `host "x"`, `unknown tag`, `paths ... are not set X's`) | if you renamed, removed or changed that set, or deleted its `repo` (13.1), acknowledge (ack); otherwise, incident until explained |
| `repo R: N of M recorded snapshots of set "X" are missing and this tool did not delete them` | investigate; if it was your own action, acknowledge (ack) |
| `repo R: packs fell from A to B and this tool did not delete them` (more than 2 %) | investigate |
| `used space fell by D, from A to B, and no prune of this tool explains it` (more than 2 % and 50 GiB) | slow signal: `rclone about` takes hours to reflect a delete; it does not count until 72 h after the tool's own last `forget`/`prune` |

Where it shows: `ALERT deletion check: <reason>` and `WARN  deletion check: deletes BLOCKED (forget and prune), needs your review: ...`
in `logs/tick.log`; `/13` on the `tripwire` check; `FAIL  deletion check: deletes BLOCKED, needs your review: ...`
(exit 13) in `forget`/`prune`; `deletion check: deletes BLOCKED` in `status`.

- A failing probe warns (`WARN  deletion check: ... could not list the snapshots`, `could not count the packs`). If a listing
  of snapshots or packs fails, `forget` and `prune` refuse: `FAIL  deletion check: not finished: ...`.
- A `prune` or `forget` record of the tool's own dated more than 1 h in the future excuses nothing and warns
  (`WARN  deletion check: repo R: the prune record has a future date (...) and was ignored: check the NAS clock`).
- No reasons: `OK    deletion check: recorded snapshots and packs still there, no unknown snapshots`.

### 8.2 Acknowledge (ack)

1. Investigate the cause. Do not acknowledge without understanding it.
2. `touch $BASE/state/tripwire.ack` (only counts if it is newer than the last reason).
3. The next audit lifts the block and takes what it finds as the new normal, but only if it
   is complete and finds nothing larger than what it already alerted. A loss that grew after
   the alert alerts again and needs a new ack; with a failing listing the ack stays pending.
4. The next backup applies it (so do `forget` and `prune`). Until then `status`
   shows `deletion check: deletes BLOCKED; your review is noted: the next backup unblocks them if it finds nothing new`;
   afterwards, `deletion check: deletes allowed`.

## 9. Verification and restore test

| Verification | When | What it checks | Correct output |
|---|---|---|---|
| read-back | every backup (the initial one: a spot check, then everything once the uploads end) | sha256 of each new pack against its name | `OK    repo R read-back: N packs (S) and M index/snapshot files downloaded and intact, K packs unverified` |
| check | every backup after the initial one; every `verify` | restic structure | `OK    repo R check: no structural errors` |
| verify | daily 06:00 | read-back, check and reread of part `n` of `T` (`verify.reread_cycle_weeks`) | `reread n/T: passed, oldest reread: X weeks (limit T)` |
| restore test | `maintenance`, or by hand with `restore-test` | restores a sample to `restore/` and compares it with the source | `OK    restore-test set X: ... N files equal the source` |
| recovery kit | inside the restore test | config and keys of each repo against the last kit | `OK    recovery kit R: repo config and keys equal the last kit` |

- `CRIT`: a remote file does not match its name. It is corruption: do not run `forget` or `prune` until it is cleared up.
- With one part of 52 a day, all the data is reread every 52 days; each day downloads that part.
- `verify.full_reread_repos` lists the repos that every `verify` downloads and reads in full: only small ones.
- A `verify` cut by the network, a lock or a signal says nothing about the data: it is not recorded, and the same
  part is read next time. Only a check that finds something wrong blocks `forget` and `prune`.
- `restore-test` works by hand at any time; it restores with `--exclude-xattr 'security.*' --verify` (the SMACK labels some NAS set make restic fail without it).
- No kit yet: `no recovery kit yet: run recovery-kit create`.
- `FAIL  restore-test set X: nothing compared: N skipped; ...`: no file of the sample could be compared (all larger than `verify.restore_test_max_bytes`, changed since the snapshot, or empty source); the restore stays untested.

## 10. Retention

- By default 14 daily, 4 weekly, 12 monthly and 2 yearly; `retention = { ... }` in a `[[set]]` replaces it entirely.
- Nothing is deleted during the initial backup. `forget` never deletes a snapshot with the `pre-upgrade` tag (you set it).
- `maintenance` (Sundays, 07:00): `forget` per set, `prune` of unused packs only
  (`--max-repack-size 0`) and `restore-test`. After each `prune` the unused space is printed; above
  15 % (`WARN  unused space`), a `prune --max-repack-size 20G` by hand (10.3).

### 10.1 Check and reread green

`forget` and `prune` require, per repo, that the last structure check and the last
reread have passed. Otherwise:

```text
FAIL  forget set crit: retention: repo crit refused: nothing is deleted until a structure check and a reread have passed: no structure check yet: run verify
```

A repo that is not green makes `maintenance` fail (exit 1). So run
`verify` once after the initial backup is finished.

### 10.2 The first forget needs confirmation

The initial backup leaves one snapshot per batch and the policy keeps at most 32, so the
first `forget` loses more than 25 % and is refused. Later ones are compared with what the previous one left.

```sh
$BASE/bin/internxt-offsite forget          # applies the sets under 25 %; FAIL with "N of T" on the rest
$BASE/bin/internxt-offsite forget --ask    # in a terminal, asks for confirmation per set
$BASE/bin/internxt-offsite prune
```

```text
set X (repo R): N snapshots would be deleted for good and K kept: over the 25% limit.
Type "forget X N" to delete them, or just Enter to skip this set:
```

- Type exactly `forget X N`. Any other answer skips the set (`... was not confirmed; set skipped`) and the command exits with 1.
- Without a terminal, `forget --ask` exits with 2 without touching anything.
- While it waits, it holds the lock (`run-due` skips that pass with `SKIP`, exit 0): do not leave it waiting.
- `run-due` never confirms: without the `forget --ask`, `monthly` turns red at every `maintenance` until you do it.

### 10.3 Prune with repacking

`prune --max-repack-size 20G` repacks up to 20 GiB with the same safeguards. The replaced
packs are deleted for good, so afterwards it reads back what it wrote:

- Good: `OK    repo R read-back after repack: N packs and M index/snapshot files match`.
- Bad: `CRIT  repo R: N remote file(s) written by the repacking prune are damaged (content does not match the checksum): ...`,
  `FAIL  repo R read-back after repack: ...`, exit 1 and no other repo is repacked.

After the `CRIT`: `restic repair packs` with the profile that deletes (without `--append-only`) and
the ids of the `data/...` in the line; then `start` and `verify`.

```sh
A="serve restic --stdio --timeout 15m --contimeout 1m --low-level-retries 10 --tpslimit 3 --tpslimit-burst 3 --internxt-upload-cutoff 256M"
RCLONE_CONFIG=$BASE/secrets/rclone.conf RESTIC_PASSWORD_FILE=$BASE/secrets/restic.pw \
RESTIC_CACHE_DIR=$BASE/cache TMPDIR=$BASE/tmp RESTIC_PACK_SIZE=128 \
  $BASE/bin/restic -r rclone:inxt:<remote> -o rclone.program=$BASE/bin/rclone \
  -o rclone.connections=4 -o "rclone.args=$A" repair packs <id>...
$BASE/bin/internxt-offsite start
$BASE/bin/internxt-offsite verify
```

## 11. Recovery kit with YubiKey

From `secrets/` the kit holds only `restic.pw`. It also holds `etc/config.toml`, the `pre_hook`,
`post_hook` and `exclude_file` of each set, `versions.txt`, `RUNBOOK.txt`, `MANIFEST.sha256` and the
copy of `config` and `keys/*` of each repo, all encrypted with `age` to the two YubiKeys. Other files
in `etc/`, such as a script that a hook calls, do not enter. It does not hold `rclone.conf`: another machine does a new login with the email, the
password and the 2FA, which you keep elsewhere.

1. **Public keys**: the two `age1yubikey1...` keys in `recovery_kit.public_keys` (wizard, `Recovery kit`).
2. **Create**: asks nothing. Needs a valid login (reads `config` and `keys/` of each repo)
   and fails before starting if `secrets/rclone.conf` is missing.

   ```sh
   $BASE/bin/internxt-offsite recovery-kit create            # $BASE/escrow/kit-YYYY-MM-DD.tar.age
   $BASE/bin/internxt-offsite recovery-kit create -o FILE.tar.age
   ```

   Only the ciphertext reaches the disk (0600). Prints `OK    recovery kit <path> (2 public keys)` and `sha256 <sum>`.
3. **Copy off the NAS**: the kit and its sha256, in the password manager or on a trusted machine.
4. **Test** with each YubiKey separately (`OK` per member and `N members match the manifest`):

   ```sh
   $BASE/bin/internxt-offsite recovery-kit test                                 # last kit in $BASE/escrow
   $BASE/bin/internxt-offsite recovery-kit test -i identity.txt FILE.tar.age    # without a YubiKey
   ```

5. **Create it again** when repos, binaries, `restic.pw`, `config.toml`, a hook or an exclude file change.

## 12. Routine operation

### 12.1 Status

`status` starts with what is running: the action, its step and, for a backup or a read-back, the
percentage, the speed over the last 10 minutes and when it would end at that speed, renewed every
minute (a backup's percentage also counts what it only compares). The disk copy is shown there too. Then come the last run of each action with its
`FAIL` lines, also a scheduled one that failed or was cut before it, and one by hand of `forget`, `prune` or `restore-test` until a maintenance ends well; the initial
backup while a set has not finished it; the unverified packs, the quota as the last backup read it, and the deletion
check. `status` never asks the remote: `doctor` shows the quota now. Reports live in `logs/runs/` (last 200),
and `logs/tick.log` has the whole of each error, with the damaged files restic names.

### 12.2 Internxt session

- The token lasts 7 days; rclone rotates it and rewrites it in `secrets/rclone.conf` on every use. The daily backup of `run-due` keeps it alive; a `run-due` with nothing to do does not contact Internxt.
- With 2FA there is no automatic re-login. After more than 7 days powered off, or with exit 14 and `Internxt login failed`:

  ```sh
  RCLONE_CONFIG=$BASE/secrets/rclone.conf $BASE/bin/rclone config reconnect inxt:
  ```

  It asks for the 2FA code (same as `config`, `Internxt login`). Then `doctor`.
- `Internxt refused rclone access (status 402)`: the plan or the account has no rclone access; a reconnect does not help.

### 12.3 Calendar

| When | Do |
|---|---|
| Daily | nothing; act on a `daily` alert |
| Weekly | `status`; no check red |
| Monthly | `monthly` check green; log in to the Internxt web app |
| Quarterly | unused space warning (section 10) |
| Yearly | DR rehearsal on a machine other than the NAS (`docs/dr-runbook.md`, section 9) |

### 12.4 Names before 0.5.0

The old names still work. Back up `etc/config.toml` before you save it with 0.5.0 (`config` or `setup`):
saving writes the new names, which 0.4.0 does not read. `setup` and `doctor --fix` also put `run-due` in the scheduled task; a line
with `tick` keeps working.

| Before | Now |
|---|---|
| `run`, `tick`, `drill` | `start`, `run-due`, `restore-test` |
| `escrow export`, `escrow test` | `recovery-kit create`, `recovery-kit test` |
| `forget --force` | `forget --ask` |
| `[general]` `drift_roots`, `drift_ignore` | `monitored_folders`, `unmonitored_paths` |
| `[seed]` `tranche_target` | `[initial_backup]` `batch_upload_time` |
| `[schedule]` `run` | `backup` |
| `[bandwidth]` `timetable` | `speed_limits` |
| `[notify]` `url_file`, `payload` | `[alerts]` `ping_urls_file`; `payload` is gone |
| `[escrow]` `recipients` | `[recovery_kit]` `public_keys` |
| `[[set]]` `sanity` | `expected_size` |
| `[verify]` `seed_lag_weeks`, `subset_t`, `full_read` | `max_unverified_weeks`, `reread_cycle_weeks`, `full_reread_repos` |
| `[verify]` `drill_files`, `drill_bytes` | `restore_test_files`, `restore_test_max_bytes` |

In `status` and the log, a tranche is now a batch, the seed is the initial backup, the tripwire is the deletion check,
`TICK` is `START` and `SEED` is `BATCH`. Unchanged: the Healthchecks checks (`seed`, `tripwire`...), the snapshot tags,
the files in `state/` and `logs/tick.log`.

## 13. Restore

On the NAS, `restore` is an interactive browser of the copies; run it at a terminal as the user of the tool:

| Screen | Shows | Enter |
|---|---|---|
| Sets | the sets of the config | its versions |
| Versions | the set's snapshots, newest first: local date, ID and state (`incomplete: the initial backup was not finished`) | its folders |
| Folder | `[restore this whole folder]`, subfolders, files with size and date | opens the subfolder, or asks to restore |
| Confirmation | what, which version and where; `no` is preselected | `yes` restores |

- Keys: ↑↓ or `j`/`k`, enter, esc/`q`/← to go back, Ctrl-C to leave (during a read or a restore too: then exit 130).
- It never writes over the live data: a restore goes to `restore/<set>-<UTC date>-<id>/<path in the snapshot>`
  under `base_dir` (in a Btrfs set that path is `<vol>/.offsite-snap/<set>/<n>/…`). Copy it from there and delete it afterwards.
- It restores with `--exclude-xattr 'security.*' --verify` through `--append-only`, and shows no progress.
  An error ends it with its exit code (section 7); choosing the same item again resumes.
  A restore that wrote nothing is an error: a name that is not valid UTF-8 shows with `�` and cannot be
  chosen alone; restore the folder that holds it.
- It holds the run lock while it is open, so a `run-due` in that time skips: close it when done.
- Each screen is a read from the remote (a restic start): about 10 s on a small repo.
- Only the sets of the config that have a `repo` are listed; for one that lost it, 13.1.

Loss of the NAS, or a restore on another machine: restic and rclone directly following
`docs/dr-runbook.md` (and the kit's `RUNBOOK.txt`), with `--exclude-xattr 'security.*' --verify`.
The kit, one YubiKey, the Internxt credentials and any Linux are enough.

### 13.1 A set that no longer has `repo`

Deleting `repo` from a `[[set]]` (so that it goes only to the disk, section 15) deletes nothing in the
remote: its snapshots stay there and can be restored. What changes:

- `restore` and `restore-test` leave the set out, and `forget` no longer rotates its snapshots: they stay,
  and take up quota, until you delete them.
- The next backup finds them with an `unknown tag` and blocks `forget` and `prune` in every repo
  (exit 13); backups go on. Acknowledge it (8.2).
- Keep its `[repos.<name>]`, even with no set left in it: `verify` and the recovery kit cover only the
  repos of the config.

To restore it with the browser, use a copy of the config that has the `repo` line back. The real config
does not change, so the set is not backed up to the remote again:

```sh
cp $BASE/etc/config.toml $BASE/etc/restore.toml     # in the copy, put repo = "<name>" back in the set
$BASE/bin/internxt-offsite -c $BASE/etc/restore.toml restore
rm $BASE/etc/restore.toml
```

Or with restic directly, on the NAS, as root and in one shell. `<remote>` is the `remote` of its
`[repos.<name>]`. It is append-only: nothing here can delete a snapshot.

```sh
umask 077
export RCLONE_CONFIG=$BASE/secrets/rclone.conf RESTIC_PASSWORD_FILE=$BASE/secrets/restic.pw
export RESTIC_CACHE_DIR=$BASE/cache TMPDIR=$BASE/tmp
A="serve restic --stdio --append-only --timeout 15m --contimeout 1m --low-level-retries 10 --tpslimit 3 --tpslimit-burst 3"
rs() { "$BASE/bin/restic" -r "rclone:inxt:<remote>" --retry-lock 3h -o "rclone.program=$BASE/bin/rclone" \
  -o rclone.connections=4 -o "rclone.args=$A" "$@"; }

rs snapshots --tag <set>                 # ID, date and Paths of each version
rs ls <id> "<path>"                      # <path>: one of Paths, or a folder below it
rs restore "<id>:<path>" --target "$BASE/restore/<set>" --exclude-xattr 'security.*' --verify
```

- In a Btrfs set, Paths is `<vol>/.offsite-snap/<set>/<n>`, not the live path.
- `--target` gets the contents of `<path>`. Use a new folder, never the live data. It must exit with 0;
  if it stops, the same command resumes.
- `repo already locked, waiting`: a task of the tool is running; let it wait, never `unlock`.

Without the NAS: `docs/dr-runbook.md`, sections 3 to 6, with `--tag <set>`.

## 14. Portability requirements (before the initial backup)

- [ ] Each compose project in its own folder, with `compose.yaml`, `.env` and **bind mounts** inside. No named volumes (`docker volume ls`).
- [ ] Images pinned to a version (no `:latest`).
- [ ] The docker data-root (`docker info -f '{{.DockerRootDir}}'`) outside every set path.
- [ ] No subvolume nested below a set path, or each one as its own path: those are rejected. `btrfs subvolume list -o <path>` lists the ones of the whole subvolume; the ones beside the path do not count.
- [ ] No other file system mounted below a path of a btrfs set (`findmnt -rno TARGET | grep '^<path>/'` empty): the snapshot does not cross mounts, so the set is rejected.
- [ ] Sets: `services` (pre_hook `docker compose stop`, post_hook `start`, repo `crit`) and `clouds` (no hooks, at the end of the initial backup).
- [ ] If the future NAS may be ARM: `pg_dump`/`mysqldump` in the pre_hook for the important databases.

## 15. Disk copy

A second copy, of plain files, to rotated Btrfs disks: one plugged into the NAS, the others stored
elsewhere. They share a filesystem label and are told apart by their UUID. It has its own command,
lock (`state/locks/disk.lock`), state (`state/disk.json`) and checks: a disk that is absent, hung or
full never stops or delays the remote copy, nor the reverse. Nothing on the disk is encrypted, and
nothing under `base_dir` reaches it.

### 15.1 Setup

1. Format each disk yourself (the tool never formats): `mkfs.btrfs -L offline /dev/sdX1`.
2. `rsync`, `btrfs`, `lsblk`, `findmnt`, `nice` and `ionice` in the scheduler's `PATH` (section 5).
3. Cloud accounts: `$BASE/bin/internxt-offsite rclone config` writes `secrets/rclone-cloud.conf`
   (`rclone <args>` runs the tool's rclone on that file; the remote's `rclone.conf` is never used).
   OneDrive: add `delta = true` and `global.fast_list = true` to the account's section, by hand: rclone then asks
   for the whole list at once, not folder by folder (35,000 files: 3 min instead of 8, measured).
   OneNote notebooks in OneDrive are not copied: rclone hides them.
4. `[disk]` in `etc/config.toml`, by hand (`config` keeps it):

```toml
[disk]
label = "offline"
mount_point = "/mnt/offline"
sets = ["photos"]
cloud_accounts = ["<account>:", "<account2>:<folder>"]
cloud_exclude = ["/<private-folder>/**"]
schedule = "0 1 * * *"
retention = { daily = 30, weekly = 12, monthly = 6 }

[disk.names]                                     # optional
"<UUID of a disk, from status>" = "blue disk"
```

| Key | Note |
|---|---|
| `label` | required: the label every rotated disk carries |
| `mount_point` | absolute, not `/`, not overlapping `base_dir` or a set path |
| `sets` | the `[[set]]`s copied to the disk. A `[[set]]` without `repo` goes only to the disk and must be listed here; the remote copy skips it. Before you delete the `repo` of a set already in the remote: 13.1 |
| `cloud_accounts` | `name:` or `name:folder`, remotes of `secrets/rclone-cloud.conf` |
| `cloud_exclude` | rclone `--exclude` patterns, for every account |
| `schedule` | cron, 5 fields; empty: only `disk` by hand |
| `ping_urls_file` | optional: `secrets/hc-disk.url` if that file exists; format of 6.2, `disk <url>` (required) and `rotation <url>` |
| `retention` | daily / weekly / monthly snapshots of the disk; no yearly |
| `names` | a name for each disk, by its whole UUID: `status`, `doctor` and the log then show `"blue disk" (1234abcd)`. Write both in quotes and run `doctor` afterwards |

- An error in `[disk]` stops only `disk`, `eject` and the disk half of `run-due`, which logs one
  `WARN  disk: ...` line per tick and keeps the remote half's exit code. An error in a key of the
  remote copy (`repos`, `schedule`, `retention`, a set's `repo`...) stops only the remote commands.
  `base_dir`, `alerts.type`, the sets' other keys and a TOML syntax error stop both.
- With a `schedule` and the API key of `setup`, `run-due` creates the alerts `disk` and `rotation` (6.1).

### 15.2 What `disk` does

`$BASE/bin/internxt-offsite disk` by hand, or `run-due` once a time of `schedule` has passed since the
last copy started, or at once when the last copy was cut (a signal, a
reboot), at most `schedule.max_retries` times. One that failed waits for `schedule`:

1. Finds the one disk with the label (`lsblk`). None or several: exit 1 by hand; `run-due` does
   nothing at all, and the copy waits for a tick with one disk plugged in.
2. Takes `disk.lock`. Busy: exit 11 by hand; `run-due` skips.
3. Mounts it at `mount_point` (`noatime,nosuid,nodev`) unless something is mounted there. If `findmnt`
   then shows anything but that disk's Btrfs: exit 1, nothing written. Creates the `data` subvolume if
   missing and writes `RESTORE.txt`. Under 5 % free: exit 1, nothing copied or deleted.
4. Each set: hooks, Btrfs snapshot, empty source and expected size as for the remote (3.2), with their
   own snapshot and stats; then `rsync -aHAX --numeric-ids --delete --delete-excluded` of each path to
   `data/nas<path>/`. The hooks of a set never run for both copies at once: the second waits up to
   1 h, then that set fails. `exclude_file` may hold only names with `*` and no `/`, and absolute
   paths without wildcards; any other line fails the set (`doctor` names it).
5. Each account: if `rclone lsf` lists nothing, it fails and is not synced (that would empty its
   copy). Then `rclone sync` to `data/cloud/<name>/<folder>/`, first without writing: over
   1000 deletes, nothing is changed. It takes the time it needs.
6. `snap/<date>`, a read-only snapshot of `data`, once a day, also after failures.
7. Prune, only when everything was clean: the snapshots `retention` does not keep, at most 10 per
   run, never fewer than 3 left.
8. Scrub (`btrfs scrub`, the whole disk) every 30 days per disk; while it finds damage, every 7, and
   at once in a `disk` by hand. The copy already counts as clean before it, and a scrub that was cut goes on
   where it stopped in the next copy.
9. Unmounts, also a disk it found mounted there, saves `state/disk.json` and pings `disk`; after a
   clean copy to a disk other than the last clean one, also `rotation`.

- A failed set or account does not stop the others. rsync, rclone and the scrub run under
  `nice -n 10 ionice -c 2 -n 7`. Ctrl-C or SIGTERM: post hooks run, no snapshot, scrub cancelled (`PAUSE scrub: ...`), unmounted.
- `run-due` runs the remote half, then the disk half: a backup in progress delays the disk copy one
  tick at most. It exits with the remote half's code, else the disk half's.
- `--dry-run`: rsync `-n` of the live folders and rclone `--dry-run`; it mounts the disk but writes
  nothing on it; no hooks, no Btrfs snapshot of a set, no snapshot, prune, scrub, state or ping.
  Empty source and expected size are checked, and nothing of them is recorded.
- Exit codes: 0 clean, also with the scrub cut; 1 stopped by a signal before the end of the copy, disk
  unusable (none or several, mount check, space) or snapshot, prune or state failed; 2 config; 3 a set, account or scrub failed, expected size missed, mass change, damage; 11 busy.

| Line | Means |
|---|---|
| `OK    set X, <path>: N files, W written, D deleted` | path copied |
| `FAIL  set X: <path>: N of the M files on the disk were rewritten or deleted, more than a quarter: ...` | mass change (at least 100 files): ransomware or a mistake at the source looks like this. No snapshot is deleted; check the source. Reported once: the next copy compares with this one |
| `FAIL  account A: A lists nothing, so it is not synced: ...` | check the account or its login |
| `FAIL  account A: A: the sync would delete more than 1000 files, ...` and `FAIL  disk: the last scrub of this disk found uncorrectable errors: ...` | 15.5 |

### 15.3 `status`, `doctor` and `eject`

- `status` adds `disk copy:`: the last copy (start, duration, exit code and `FAIL` lines, or what was cut: the copy
  or only its scrub), and the disk plugged in now, or that a copy is due and waits for one. For each disk, by its name or UUID: its last clean
  copy and last scrub; the last copy without errors of each set and account, with its files and size; its
  snapshots and free space. A disk gets those details at its first copy with a version that records them.
- `doctor` adds `disk config`, `disk alerts` (`WARN` until the checks exist), `disk tools`, `disk` (none plugged in is `WARN`), `cloud account A`
  (lists something within 1 min) and `disk set X` (its `exclude_file` fits rsync). It mounts nothing.
- `eject` waits for a copy in progress (up to 24 h), unmounts the disk and powers it off:
  `OK    eject: the disk can be pulled out`.

### 15.4 Restore from the disk

`RESTORE.txt` at the top of each disk says the same. On any Linux with Btrfs:

```sh
mount -o ro /dev/sdX1 /mnt
ls /mnt/snap                    # one read-only snapshot a day; data/ is the latest copy
rsync -aHAX --numeric-ids '--filter=-x security.*' /mnt/snap/<date>/nas/<path>/ <destination>/
```

The filter leaves out the security labels some NAS kernels put on every file, which rsync cannot copy
back (exit 23).
The accounts are in `snap/<date>/cloud/<name>/<folder>/`. If ransomware or an intruder is suspected,
never plug the stored disk into the NAS: mount it `ro` on another machine.

### 15.5 When the copy stops

- **More than 1000 deletes in an account.** Nothing of it was copied or deleted. Check the account. If the deletes are wanted, sync it by
  hand with the disk mounted:

  ```sh
  mount -L offline /mnt/offline
  $BASE/bin/internxt-offsite rclone sync <name>:<folder> /mnt/offline/data/cloud/<name>/<folder> --exclude '<each cloud_exclude>'
  umount /mnt/offline
  ```

  Do it between copies: a copy that ends meanwhile unmounts the disk.

- **Damage found by the scrub.** `dmesg` names the files. Delete them from `data/`, and the read-only
  snapshots that hold them (`btrfs subvolume delete /mnt/offline/snap/<date>`, then `btrfs subvolume sync /mnt/offline`); the next copy rewrites
  the files. Every copy to that disk fails until a scrub ends clean: `disk` by hand scrubs at once,
  `run-due` 7 days after the last scrub.

### 15.6 Move from an earlier rotation script, and back

1. Turn off the script's scheduled task.
2. On each disk, move its cloud folder so that each account sits at `data/cloud/<name>/<folder>/`
   (`mv data/<old cloud folder> data/cloud`). The `data` subvolume and the `snap/<date>` snapshots stay.
3. `[disk]` without `schedule`, `doctor`, `disk --dry-run`, and the first `disk` by hand.
4. Then add `schedule`.

Back: delete `[disk]` and every set without `repo`, move the cloud folder back on each disk, and turn
the script's task on again.

## 16. Known pending items

- Clean install on the NAS that passes `doctor`; `btrfs` in the task scheduler's fixed `PATH`.
- Unattended session on the NAS not tested: if it fails, only 12.2 changes.
- Open risk: root on the NAS reads `rclone.conf` and can delete everything for good; append-only only protects the restic path.
