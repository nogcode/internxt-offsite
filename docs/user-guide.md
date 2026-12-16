# internxt-offsite: user guide

Off-site copy of the NAS to Internxt: restic → `rclone serve restic --stdio --append-only` →
rclone's native `internxt` backend.
End-to-end tests before production: `docs/manual-tests.md`.

## Conventions

- `BASE` is the `base_dir` of the configuration (in the examples, `/srv/internxt-offsite`).
- Everything runs as root over SSH. rclone is not in the NAS `PATH`: use `$BASE/bin/rclone`.
- `-c FILE` is the same as `INTERNXT_OFFSITE_CONFIG` and goes before the command. With neither,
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
- [ ] `internxt-offsite` binary for linux/amd64 or linux/arm64. `install` downloads `restic` 0.19.1 and
      `rclone` 1.76.0 with their sha256 checked; without network, copy them yourself to `BASE/bin/`.
- [ ] Docker is **not** a requirement of the tool: only your services and the hooks that call it use it.
- [ ] Internxt account whose plan includes rclone access, and 2FA. The email, the
      password and the 2FA recovery codes are kept elsewhere: the escrow kit does not hold them.
- [ ] A Healthchecks.io account: `setup` creates the 5 checks of section 6 from a project API key.
- [ ] Password manager for `restic.pw` and the escrow kit.
- [ ] Escrow: 2 YubiKeys with PIV and PIN, and `age-plugin-yubikey` on the machine that exports.
- [ ] Portability requirements (section 14), before the first seed.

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
| 4 What to back up | the folders, one per line; which are the most important; that what lies next to them is not backed up | one set per folder, named after it. Important ones: repo `crit`, first in order and the only ones backed up above 95 % of the quota; the rest: `main`. `btrfs` snapshot when the folder passes the check of `doctor`, otherwise live files (it shows why). `drift_roots`: the parent folders; `drift_ignore`: what lies next to the chosen folders. A running docker compose project with its compose files inside a folder gets `etc/hooks/<set>-pre.sh` (the project's running services to `state/hook-<set>-<project>.running`, then `docker compose -p <project> stop`) and `-post.sh` (`start` of those services only: not one-shot ones, nor ones stopped on purpose; a list it could not start stays for the next run); without a snapshot it asks first, since the apps then stay stopped for the whole backup |
| 5 Alerts | a Healthchecks API key (read-write, from the project's Settings › API Access); skipping takes a second answer | creates the checks `ixo-daily`, `ixo-seed`, `ixo-verify`, `ixo-monthly` and `ixo-tripwire` (name and slug) with the periods of 6.1 and every integration of the project; a check with one of those slugs, hand-made too, is updated in place (same ping URL), not duplicated; writes `secrets/hc.url` and `secrets/hc.key`. With a valid `hc.url` and no `hc.key` (alerts made by hand) it asks for the key to recreate them; Enter keeps them as they are. |
| 6 Finish | nothing | validates and writes the config; `init` of each repo that does not exist; `doctor`, showing only what is not `OK` and stopping on a `FAIL`; the line of section 5 in root's crontab, in place of any earlier `internxt-offsite … tick` line (if `crontab` fails, setup ends with an error that prints the line for the NAS scheduler). Nothing has run yet, so the first `tick`, within 15 minutes, starts the first backup (output in `logs/tick.log`) |

- Run it again at any time: a step already done shows `✓` and is skipped. At step 4,
  `Keep these folders?` keeps the sets as they are, edits made with `config` included; choosing
  again rebuilds sets, repos and drift lists (per-set excludes, sanity, retention and own hooks are lost).
- Ctrl-C stops it; every step is safe to repeat.
- Without root it warns and goes on (tests); on the NAS, run it as root.
- Schedule, bandwidth, retention, sanity and escrow keep their defaults: change them with `config` (3.1).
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
- writes an initial `etc/config.toml` if none exists (no sets or recipients); an existing one is kept;
- fails if `bin/internxt-offsite`, `bin/restic`, `bin/rclone`, `etc/config.toml` or their
  directories up to `BASE` are not owned by root or are writable by group or others (`tick` runs them as root);
- prints the next steps.

`BASE` is absolute and has no spaces, quotes, `\` or commas: restic splits the path of `bin/rclone` on them.

The tool does not back up `BASE`. Do not put `BASE` inside a NAS shared folder (ACLs are not checked).

### 2.2 Secrets

`secrets/` is 0700; each file is owned by root and no more open than 0600 (0600 or 0400).

| File | Content | Who creates it |
|---|---|---|
| `secrets/restic.pw` | one line: restic password (encrypts both repos) | you |
| `secrets/hc.url` (any name under `secrets/`) | one line per check (6.2) | `setup`, or you, if `notify.type = "healthchecks"` |
| `secrets/hc.key` | Healthchecks project API key (read-write) | `setup`; only used to lower the `daily` grace after the seed (6.1) |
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

- It needs no `post_hook` or rotation: each run replaces the dump, and restic keeps the older versions.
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
| `General` | `base_dir`, `drift_roots`, `drift_ignore`, `seed.tranche_target`, default retention |
| `Repos` | repos: name and folder inside Internxt (e.g. `offsite/restic-crit`); `+ add repo`, `delete repo` |
| `Sets` | sets: name, repo, order, paths, excludes, `btrfs`, hooks, sanity, own retention; `+ add set`, `delete set` |
| `Schedule` | cron of `run`, `verify` and `maintenance` |
| `Bandwidth` | `bandwidth.timetable` (rclone `--bwlimit` syntax) and connections (1-8) |
| `Notify` | notifier (`healthchecks` or `none`) and URL file |
| `Escrow` | escrow recipients (`age1yubikey1...`) |
| `Internxt login` | Internxt login (2.3) |
| `Save and quit` | validates and writes `etc/config.toml` (0600); `Quit without saving` exits without saving |

- Each menu shows its fields with the current value; a field that does not validate has `! <error>` next to it.
- Choosing a field prompts on one line: a blank Enter leaves it as it was, `-` clears an
  optional value. A value that does not validate is asked again.
- `btrfs snapshot` and `own retention` are `[ ]`/`[x]` checkboxes: `Space` toggles them.
- Lists (paths, `drift_roots`, `drift_ignore`, recipients) show one value per row:
  choose one to change it (`-` removes it) or `+ add` to add another.
- `+ add repo` and `+ add set` ask for the name; blank cancels. Deleting asks for confirmation.
- If the configuration does not validate, `Save and quit` shows `Not written:` with one
  `key: error` line per failure and stays in the menu. The configuration does not accept inline secrets.

### 3.2 Example

`examples/config.example.toml`; if you copy it, replace every `<...>` and `/srv`.

| Key | Example value | Note |
|---|---|---|
| `general.base_dir` | `BASE` | absolute, no spaces, quotes, `\` or commas; never backed up |
| `general.drift_roots` | `["/srv"]` | every top-level entry must be in a set, in the never-backed-up list or in `drift_ignore` |
| `repos.crit` / `repos.main` | `offsite/restic-crit` / `offsite/restic-main` | two repos, one password |
| `bandwidth.timetable` | `"00:00,25M"` | cap; `[Day-]HH:MM,RATE` entries (`Mon`…`Sun`) separated by spaces, `M` = MiB/s, `upload:download` |
| `bandwidth.connections` | `4` | default; if 429s show up, lower it to 2 |
| `seed.tranche_target` | `"20h"` | upload time of each seed tranche at the measured speed; each one leaves a snapshot |
| `retention.default` | 14 / 4 / 12 / 2 | daily / weekly / monthly / yearly |
| `[[set]] photos` | repo `main`, order 2, `btrfs`, sanity | hooks commented out |
| `notify` | `healthchecks`, `secrets/hc.url`, `exit-code` | the only payload allowed |
| `escrow.recipients` | two `age1yubikey1...` | public keys |

An entry without a day applies to all seven; each slot lasts until the next one, wrapping around the week.
Weekdays at 2 MiB/s upload from 08:00 to 20:00 and no limit the rest of the time:
`"Mon-08:00,2M:off Mon-20:00,off Tue-08:00,2M:off Tue-20:00,off Wed-08:00,2M:off Wed-20:00,off Thu-08:00,2M:off Thu-20:00,off Fri-08:00,2M:off Fri-20:00,off"`.

Sanity: an empty source is **not backed up** (exit 3): it is how an unmounted share looks.
A source with fewer files or bytes than `min_files`/`min_bytes`, or that shrinks more than
`max_shrink_pct` % from the last success, is backed up and the set then ends in
`FAIL  set X: sanity: ...` (exit 3, so the alert fires): the earlier versions stay in the repo.
A shrink is reported once: the next run compares with this backup.

## 4. First start

### 4.1 Preflight: `doctor`

| Line | Checks |
|---|---|
| `config`, `restic`, `rclone` | valid config; versions 0.19.1 and 1.76.0 |
| `secrets` | `secrets/` 0700, files owned by root no more open than 0600; requires `restic.pw` and the URL file |
| `base_dir` | binaries, `etc/config.toml` and their directories writable only by root. If it fails, `restic`, `rclone` and `login` show `SKIP ... base_dir failed` (nothing in `bin/` is run), and every other command refuses with exit 1 before running anything |
| `notify` | `OK    notify: healthchecks url_file valid`, and `WARN  notify: no <check> ping URL in url_file: that check is never pinged` for each check without a URL. A missing file, another mode, a non-https URL or no `daily` gives `FAIL` |
| `escrow` | `WARN  escrow: no recipients, ...` while `escrow.recipients` is empty: no recovery kit can be exported (section 11) |
| `rclone conf` | `OK    rclone conf: mode 0600, [inxt] type = internxt`. If it fails, `login` and `quota` show `SKIP ... rclone conf failed` |
| `login` | `OK    login: inxt: lists`. If it fails: exit 14 (login rejected) or 10 (network), and `SKIP  repo <r>: login failed` |
| `quota` | `OK    quota: X GiB used of Y GiB (N%)` (`rclone about`) |
| `repo <r>` | `N snapshots`; before `init`, `FAIL ... not initialised` and exit 1 |
| `btrfs set <s>` | paths on btrfs, with no nested subvolumes or mounts below |

### 4.2 Create the repos (once)

```sh
$BASE/bin/internxt-offsite init crit
$BASE/bin/internxt-offsite init main
```

`init` fails without touching anything if the repo already exists; `run` never creates one. `doctor` must show `0 snapshots`.

### 4.3 First backup

- Measured on a NAS on 2026-12-02 (128 MiB packs, no cap, one large random file): about 30 MB/s up, limited by Internxt, and 75 MB/s down, the whole of a 600 Mbit/s line (`docs/manual-tests.md` §4). The default cap `25M` holds both at 26 MB/s. Many small files upload slower: write down the real speed of your seed.
- The first `tick` after the task of section 5 is added starts it, as nothing has run yet; later ones at 04:30. Or start it by hand (no daily ping, same window until 03:30).
  Without `nohup`, closing the terminal or losing ssh stops the `run` like Ctrl-C (post_hook, Btrfs snapshot deleted, report, no restic lock left),
  but what was uploaded since the last index save (up to about 10 min; all of it if the tranche had run for less) stays orphaned until the next prune.
  To keep it running after you disconnect, use `nohup` (or tmux/screen) and output to a file, not to a pipe
  (if the reader of a pipe dies, the run goes on and writes its report, but the rest of its output is lost):

```sh
nohup $BASE/bin/internxt-offsite run > "$BASE/logs/first-run.txt" 2>&1 &
```

- Check in Healthchecks that each check leaves the "new" state: `daily` and `tripwire` after the first `tick`, `seed` with the first tranche uploaded, `verify` on the first Sunday and `monthly` with the first `maintenance` (first Sunday of the month with the seed finished). If one is still "new" past that point, its URL is missing or wrong (`WARN  notify` from `doctor`, 6.2).

### 4.4 Seed output

| Line | Means |
|---|---|
| `SEED  set X: tranche k/N started, about S in T` | tranche k of N starts: at most S to upload, in about T |
| `OK    set X: snapshot ID, N new and M changed files, S uploaded, tranche k/N` | tranche uploaded, with snapshot |
| `SEED  set X: tranche k/N waits for the next run: only T of the upload window left` | under 30 min left; continues on the next run |
| `SEED  set X: tranche k/N paused, the upload window ended; the next run goes on (about S go up again)` | cut at 03:30; the next run goes on with it |
| `SKIP  set X: no seed tranches in this run: ...` | the window is over, or the quota is above 85 % |
| `FAIL  quota: P% of the Internxt account is used (limit 85%): no new seed tranches; ...` | exit 12 |
| `SKIP  set X: tranche k/N (about S) waits: it would fill the Internxt account to P% ...` | the tranche would go past 85 %; the next run tries again |
| `OK    repo R read-back: ... packs unverified` | read-back of what was uploaded |
| `...; only a sample, the rest is read once the seed is uploaded` | while a set seeds, only 8 packs of the last day's uploads are read back |
| `...; out of time, the next run goes on with the rest` | the read-back stopped at 03:30 |

### 4.5 How the seed progresses

- Each set is split into tranches of about `seed.tranche_target` hours at the measured speed.
  Each tranche leaves a `seed-partial` snapshot; the last one, `seed-complete`.
- Uploading comes first. Every night: the incrementals of what is already admitted, a spot
  check (8 random packs of the last day's uploads, read back), then tranches until the
  window closes (03:30, one hour before the next run). Order: `order` and name.
- When nothing is left to upload (every tranche landed, or the quota gate), the rest of each
  window reads back every pack not yet verified, oldest first, and stops at 03:30. A seed that
  uploads for longer than `verify.seed_lag_weeks` alerts until its read-back catches up: raise it for that time.
- A tranche need not fit in what is left of the window: it starts with 30 min or more left,
  the window end cuts it and the next run goes on with it. So `seed.tranche_target` sets how
  often a snapshot lands, not how much is uploaded per day.
- `bandwidth.timetable` also caps the read-back's download: `"00:00,25M:off"` caps only the upload
  (measured: reading back at 75 MB/s instead of 26).
- Quota > 85 %: no new tranches. > 95 %: only the repo of the first set in order.
  Before each tranche the quota is read again: if used space plus the tranche goes past 85 %, the seed continues on the next run.
  The tranche counts with its size on disk; only if that does not fit, a restic dry run reads it to leave out what is excluded
  or already uploaded (hours for a large tranche; the result is kept for 7 days).
- A cut leaves orphaned what was uploaded since the last index save (about 10 min); `status` adds it up.
- Complete when `status` shows `seed-complete (N/N)` on every set and `unverified packs: 0`.

### 4.6 During and at the end of the seed

- [ ] Do not update the NAS system (it reboots).
- [ ] Do not change the paths of a set: incremental and tranches refuse (`built for paths ...; delete ... to replan`)
  until you delete that `.plan`; the next run still fails the incremental (`no plan`) and seeds again from tranche 1 (what is already uploaded is not repeated).
- [ ] Do not run `forget` or `prune`: they are refused until the seed is complete.
- [ ] `status` every week: quota, tranches, orphaned budget.
- [ ] With the seed complete, run `verify` once before the first monthly Sunday (10.1).

## 5. Task scheduler

One task as root every 15 minutes (cron, systemd timer or the NAS scheduler). `setup` adds it to root's crontab; `install` prints the line with your path:

```sh
PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin /srv/internxt-offsite/bin/internxt-offsite -c /srv/internxt-offsite/etc/config.toml tick >> /srv/internxt-offsite/logs/tick.log 2>&1
```

- Check `PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin command -v btrfs`, and `docker` if your hooks use it.
- `logs/tick.log` keeps the `FAIL`, `CRIT` and `ALERT` lines, each with its local date and time; it does not rotate. A `tick` with nothing to do neither writes nor pings and exits with 0.
- With another action in progress it exits with 0 and logs nothing; at a terminal it prints `SKIP  tick: another task is still running, ...` with what is running.
- The tick also keeps the Internxt session alive (12.2).

| Action | When (`[schedule]` defaults) | What it does |
|---|---|---|
| `run` | `30 4 * * *`: daily at 04:30 | incrementals, read-back and check; while seeding, tranches until 03:30 |
| `verify` | `0 6 * * 0`: Sundays at 06:00 | read-back, check and weekly subset (section 9) |
| `maintenance` | `0 7 * * 0` and day ≤ 7: first Sunday at 07:00 | forget, prune and drill; never during the seed |

Retries: after exit 10 or a fatal restic error, 30 min later with one connection
less (at most 3 aborts per slot); after exit 11, once 30 min later. Exit 14 is not retried.

### 5.1 Watchdog

Before `run`, `verify`, `forget`, `prune`, `drill` and `maintenance`, `inxt:` is listed;
if that fails, no snapshot is taken and no hook runs (`FAIL  remote: rclone lsjson: ...`).
During the action it repeats every 30 s; if all probes fail for 5 min, restic is stopped:

```text
FAIL  watchdog: remote unreachable for 5m0s (<first line of the last failure>), stopped restic: ...
```

Exit 14 if the last failure was a login one; 10 otherwise.

## 6. Healthchecks alerts

### 6.1 Checks

| Check | Period / grace | Ping | Alerts if |
|---|---|---|---|
| `daily` | 1 d / 6 h (30 h during the seed and until `unverified packs: 0`: its `run` lasts almost a day). With `secrets/hc.key`, a `tick` sets it before the start ping of its `run`: to 6 h once the seed is uploaded and read back (`OK    healthchecks: daily grace set to 6h0m0s, ...`), and back to 30 h when a set has a seed to upload (folders added); on failure `WARN` and again before the next `run` | start and result of `run` from `tick` | result other than 0, or no ping arrives |
| `seed` | 1 d / 4 d | each tranche; after the seed, each backup that creates a snapshot | 4 days without a ping |
| `verify` | 7 d / 2 d | start and result of the weekly verification | check or read-back error, subset behind schedule |
| `monthly` | 31 d / 7 d | start and result of `maintenance` | forget, prune or drill with an error, or not run |
| `tripwire` | 1 d / 6 h | each `run`: 0 clean, 13 blocks, 1 if its check fails or is incomplete | deletes blocked (section 8) |

### 6.2 URL file

`secrets/hc.url`, mode 0600 or 0400, one `<check> <url>` line per check:

```text
daily https://hc-ping.com/<uuid>
verify https://hc-ping.com/<uuid>
monthly https://hc-ping.com/<uuid>
tripwire https://hc-ping.com/<uuid>
seed https://hc-ping.com/<uuid>
```

- `daily` is required. https URL, no query or fragment.
- A check without a URL is not pinged (`WARN  notify` in `doctor`); it does not change the exit code.
- An invalid file makes `doctor` fail; `run` only warns (`WARN  notify: ...; no pings this run`).
- Pings carry only the exit code (`0`, `1`, `3`, `10`...); start pings are empty.

## 7. Exit codes

| Code | Meaning | What to do |
|---|---|---|
| 0 | OK | nothing |
| 1 | Error: forget or prune refused, `CRIT` in read-back or check, drill with differences or with nothing compared, escrow with differences, wrong restic password, repo not initialised | `status`; full lines in `logs/tick.log`; sections 9 and 10 |
| 2 | Usage error or invalid configuration | `config`; `-h`; `forget --force` without a terminal (10.2) |
| 3 | Partial: some set failed (unreadable source, drift, sanity, hook, restic 3) | the set's `FAIL` line; fix it and `run <set>` |
| 10 | Transport: network, 429 or 5xx after retries, watchdog | `tick` retries; if the 429s repeat, `bandwidth.connections = 2` |
| 11 | Locked: another task is running (the message says which and how far it is), or restic reports a lock | wait; `status` |
| 12 | Quota above 85 %: no new tranches | review the quota; do not force anything |
| 13 | Tripwire: deletes blocked | section 8 |
| 14 | Login rejected (401, expired session, 2FA), or `status 402` | 401: reconnect (12.2). 402: the plan or the account has no rclone access; a reconnect does not help |

- Full account: Internxt rejects the upload with `status 420` and `Max space used`; restic
  retries for about 15 min and the set ends in `FAIL  set X: restic backup: Internxt account is full (status 420 "Max space used"): free space or upgrade the plan`.
  It is a restic exit 1 failure: `run` and `tick` exit with 3 (failed set) and the tick does not retry;
  it is not 10 or 14 (14 = login rejected or plan without rclone access). Free up space or upgrade the plan.
  Inferred from Internxt's published server code; not reproduced live.

## 8. What protects the data

- **Daily append-only.** `run`, `verify`, `drill` and `restore` use `--append-only`: restic cannot
  delete packs or snapshots (`forget` gets `403 Forbidden`). Only `forget` and `prune` delete; their `--dry-run` also goes through append-only.
- **Deletes are permanent.** rclone deletes without a trash; Internxt's trash (30 days)
  only covers what is deleted from the web.
- **Tripwire.** Audits every `run`, `forget` and `prune` and blocks deletes if something does not add up. It never blocks backups.

### 8.1 Blocks

| Reason | What to do |
|---|---|
| `repo R: snapshot ... not made by this tool: ...` (future date, `host "x"`, `unknown tag`, `paths ... are not set X's`) | incident until explained |
| `repo R: N of M recorded snapshots of set "X" disappeared outside the tool's forget` | investigate; if it was your own action, acknowledge (ack) |
| `repo R: pack count dropped from A to B outside a prune` (more than 2 %) | investigate |
| `used space dropped from A to B GiB outside a prune` (more than 2 % and 50 GiB) | slow signal: `rclone about` takes hours to reflect a delete; it does not count until 72 h after the tool's own last `forget`/`prune` |

Where it shows: `ALERT tripwire: <reason>` and `WARN  tripwire: forget and prune blocked: ...`
in `logs/tick.log`; `/13` on the `tripwire` check; `FAIL  tripwire: deletes blocked: ...`
(exit 13) in `forget`/`prune`; `tripwire: deletes BLOCKED` in `status`.

- A failing probe warns (`WARN  tripwire: ... probe failed`). If a listing
  of snapshots or packs fails, `forget` and `prune` refuse: `FAIL  tripwire: audit incomplete: ...`.
- A `prune` or `forget` record of the tool's own dated more than 1 h in the future excuses nothing and warns
  (`WARN  tripwire: repo R: prune record dated ..., in the future, ignored`).
- No reasons: `OK    tripwire: recorded snapshots and packs still there, no foreign snapshots`.

### 8.2 Acknowledge (ack)

1. Investigate the cause. Do not acknowledge without understanding it.
2. `touch $BASE/state/tripwire.ack` (only counts if it is newer than the last reason).
3. The next audit lifts the block and takes what it finds as the new normal, but only if it
   is complete and finds nothing larger than what it already alerted. A loss that grew after
   the alert alerts again and needs a new ack; with a failing listing the ack stays pending.
4. The next `run` or `tick` applies it (so do `forget` and `prune`). Until then `status`
   shows `tripwire: deletes BLOCKED; ack pending: the next run or tick applies it`; afterwards,
   `tripwire: deletes allowed`.

## 9. Verification and drill

| Verification | When | What it checks | Correct output |
|---|---|---|---|
| read-back | every `run` (seed: a spot check, then everything once the uploads end) | sha256 of each new pack against its name | `OK    repo R read-back: N packs (S) and M index/snapshot files downloaded and intact, K packs unverified` |
| check | every `run` after the seed; every `verify` | restic structure | `OK    repo R check: structure consistent` |
| weekly verify | Sundays 06:00 | read-back, check and subset `n/T` | `read-data n/T: passed, coverage age X of T weeks` |
| drill | `maintenance` or by hand | restores a sample to `restore/` and compares it with the source | `OK    drill set X: ... N files equal the source` |
| escrow | inside the drill | config and keys of each repo against the last kit | `OK    escrow R: config and keys equal the escrow copy` |

- `CRIT`: a remote file does not match its name. It is corruption: do not run `forget` or `prune` until it is cleared up.
- `verify.full_read` lists the repos that are read in full every week.
- `drill` works by hand at any time; it restores with `--exclude-xattr 'security.*' --verify` (the SMACK labels some NAS set make restic fail without it).
- No exported kit: `no escrow copy to compare: run escrow export`.
- `FAIL  drill set X: nothing compared: N skipped; ...`: no file of the sample could be compared (all larger than `verify.drill_bytes`, changed since the snapshot, or empty source); the restore stays untested.

## 10. Retention

- By default 14 daily, 4 weekly, 12 monthly and 2 yearly; `retention = { ... }` in a `[[set]]` replaces it entirely.
- Nothing is deleted during the seed. `forget` never deletes a snapshot with the `pre-upgrade` tag (you set it).
- `maintenance` (first Sunday, 07:00): `forget` per set, `prune` of unused packs only
  (`--max-repack-size 0`) and `drill`. After each `prune` the unused space is printed; above
  15 % (`WARN  unused space`), a `prune --max-repack-size 20G` by hand (10.3).

### 10.1 Check and subset green

`forget` and `prune` require, per repo, that the last structural check and the last
`read-data` subset have passed. Otherwise:

```text
FAIL  forget set crit: retention: repo crit refused: nothing is deleted until a structural check and a read-data subset have passed: no structural check recorded
```

A repo that is not green makes the monthly `maintenance` fail (exit 1). So run
`verify` once after the seed is complete.

### 10.2 The first forget needs confirmation

The seed leaves one snapshot per tranche and the policy keeps at most 32, so the
first `forget` loses more than 25 % and is refused. Later ones are compared with what the previous one left.

```sh
$BASE/bin/internxt-offsite forget          # applies the sets under 25 %; FAIL with "N of T" on the rest
$BASE/bin/internxt-offsite forget --force  # in a terminal, asks for confirmation per set
$BASE/bin/internxt-offsite prune
```

```text
set X (repo R): forget would remove N snapshots and keep K, more than 25% lost.
Type "forget X N" to continue:
```

- Type exactly `forget X N`. Any other answer skips the set (`... not confirmed; set skipped`) and the command exits with 1.
- Without a terminal, `forget --force` exits with 2 without touching anything.
- While it waits, it holds the lock (the `tick` skips that pass with `SKIP`, exit 0): do not leave it waiting.
- `tick` never confirms: without the `forget --force`, `monthly` turns red every month until you do it.

### 10.3 Prune with repacking

`prune --max-repack-size 20G` repacks up to 20 GiB with the same safeguards. The replaced
packs are deleted for good, so afterwards it reads back what it wrote:

- Good: `OK    repo R read-back after repack: N packs and M index/snapshot files match`.
- Bad: `CRIT  repo R: N remote file(s) written by the repacking prune do not match their sha256 name: ...`,
  `FAIL  repo R read-back after repack: ...`, exit 1 and no other repo is repacked.

After the `CRIT`: `restic repair packs` with the profile that deletes (without `--append-only`) and
the ids of the `data/...` in the line; then `run` and `verify`.

```sh
A="serve restic --stdio --timeout 15m --contimeout 1m --low-level-retries 10 --tpslimit 3 --tpslimit-burst 3 --internxt-upload-cutoff 256M"
RCLONE_CONFIG=$BASE/secrets/rclone.conf RESTIC_PASSWORD_FILE=$BASE/secrets/restic.pw \
RESTIC_CACHE_DIR=$BASE/cache TMPDIR=$BASE/tmp RESTIC_PACK_SIZE=128 \
  $BASE/bin/restic -r rclone:inxt:<remote> -o rclone.program=$BASE/bin/rclone \
  -o rclone.connections=4 -o "rclone.args=$A" repair packs <id>...
$BASE/bin/internxt-offsite run
$BASE/bin/internxt-offsite verify
```

## 11. Escrow with YubiKey

From `secrets/` the kit holds only `restic.pw`. It also holds `etc/config.toml`, the `pre_hook`,
`post_hook` and `exclude_file` of each set, `versions.txt`, `RUNBOOK.txt`, `MANIFEST.sha256` and the
copy of `config` and `keys/*` of each repo, all encrypted with `age` to the two YubiKeys. Other files
in `etc/`, such as a script that a hook calls, do not enter. It does not hold `rclone.conf`: another machine does a new login with the email, the
password and the 2FA, which you keep elsewhere.

1. **Recipients**: the two `age1yubikey1...` keys in `escrow.recipients` (wizard, `Escrow`).
2. **Export**: asks nothing. Needs a valid login (reads `config` and `keys/` of each repo)
   and fails before starting if `secrets/rclone.conf` is missing.

   ```sh
   $BASE/bin/internxt-offsite escrow export            # $BASE/escrow/kit-YYYY-MM-DD.tar.age
   $BASE/bin/internxt-offsite escrow export -o FILE.tar.age
   ```

   Only the ciphertext reaches the disk (0600). Prints `OK    escrow kit <path> (2 recipients)` and `sha256 <sum>`.
3. **Copy off the NAS**: the kit and its sha256, in the password manager or on a trusted machine.
4. **Test** with each YubiKey separately (`OK` per member and `N members match the manifest`):

   ```sh
   $BASE/bin/internxt-offsite escrow test                                 # last kit in $BASE/escrow
   $BASE/bin/internxt-offsite escrow test -i identity.txt FILE.tar.age    # without a YubiKey
   ```

5. **Export again** when repos, binaries, `restic.pw`, `config.toml`, a hook or an exclude file change.

## 12. Routine operation

### 12.1 Status

`status` starts with what is running: the action, its step and, for a backup or a read-back, the
percentage, the speed over the last 10 minutes and when it would end at that speed, renewed every
minute (a backup's percentage also counts what it only compares). Then it shows the last run and the code of each action, the latest reports
with their error, the seed per set, what cut uploads left over, the quota (`rclone about`; if the
probe fails, `live probe failed: <reason>`), verification coverage, unverified packs
and the tripwire. Reports live in `logs/runs/` (last 200).

### 12.2 Internxt session

- The token lasts 7 days; rclone rotates it and rewrites it in `secrets/rclone.conf` on every use. The daily `run` started by the tick keeps it alive; a tick with nothing to do does not contact Internxt.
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

## 13. Restore

On the NAS, `restore` is an interactive browser of the copies; run it at a terminal as the user of the tool:

| Screen | Shows | Enter |
|---|---|---|
| Sets | the sets of the config | its versions |
| Versions | the set's snapshots, newest first: local date, ID and tags (`seed-partial`: an unfinished seed, incomplete) | its folders |
| Folder | `[restore this whole folder]`, subfolders, files with size and date | opens the subfolder, or asks to restore |
| Confirmation | what, which version and where; `no` is preselected | `yes` restores |

- Keys: ↑↓ or `j`/`k`, enter, esc/`q`/← to go back, Ctrl-C to leave (during a read or a restore too: then exit 130).
- It never writes over the live data: a restore goes to `restore/<set>-<UTC date>-<id>/<path in the snapshot>`
  under `base_dir` (in a Btrfs set that path is `<vol>/.offsite-snap/<set>/<n>/…`). Copy it from there and delete it afterwards.
- It restores with `--exclude-xattr 'security.*' --verify` through `--append-only`, and shows no progress.
  An error ends it with its exit code (section 7); choosing the same item again resumes.
  A restore that wrote nothing is an error: a name that is not valid UTF-8 shows with `�` and cannot be
  chosen alone; restore the folder that holds it.
- It holds the run lock while it is open, so a `tick` in that time skips: close it when done.
- Each screen is a read from Internxt (a restic start): about 10 s on a small repo.
- Only the sets of the config are listed.

Loss of the NAS, or a restore on another machine: restic and rclone directly following
`docs/dr-runbook.md` (and the kit's `RUNBOOK.txt`), with `--exclude-xattr 'security.*' --verify`.
The kit, one YubiKey, the Internxt credentials and any Linux are enough.

## 14. Portability requirements (before the first seed)

- [ ] Each compose project in its own folder, with `compose.yaml`, `.env` and **bind mounts** inside. No named volumes (`docker volume ls`).
- [ ] Images pinned to a version (no `:latest`).
- [ ] The docker data-root (`docker info -f '{{.DockerRootDir}}'`) outside every set path.
- [ ] No subvolume nested below a set path, or each one as its own path: those are rejected. `btrfs subvolume list -o <path>` lists the ones of the whole subvolume; the ones beside the path do not count.
- [ ] No other file system mounted below a path of a btrfs set (`findmnt -rno TARGET | grep '^<path>/'` empty): the snapshot does not cross mounts, so the set is rejected.
- [ ] Sets: `services` (pre_hook `docker compose stop`, post_hook `start`, repo `crit`) and `clouds` (no hooks, at the end of the seed).
- [ ] If the future NAS may be ARM: `pg_dump`/`mysqldump` in the pre_hook for the important databases.

## 15. Known pending items

- Clean install on the NAS that passes `doctor`; `btrfs` in the task scheduler's fixed `PATH`.
- Unattended session on the NAS not tested: if it fails, only 12.2 changes.
- Open risk: root on the NAS reads `rclone.conf` and can delete everything for good; append-only only protects the restic path.
