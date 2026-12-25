# internxt-offsite

Off-site backup of a NAS to an Internxt Drive account. Not affiliated with Internxt.

The tool is data-agnostic: it backs up the paths listed in its configuration with
[restic](https://restic.net), which talks to Internxt through
`rclone serve restic --stdio --append-only` and [rclone](https://rclone.org)'s native
`internxt` backend. No docker. It compensates for Internxt's limits in code: read-back
verification of every uploaded pack, a resumable initial backup in batches, rate-limit aware
scheduling, a deletion check and dead-man alerts.

Optional second copy: plain files and daily read-only Btrfs snapshots on rotated disks,
with cloud accounts synced by rclone (`disk`, `eject`, `rclone`; user guide section 15).

## Status

Beta: used by its author on one NAS. Commands, configuration keys and
output may still change between releases. Do a test restore yourself before you rely on
it (`restore-test`, `restore`, and `docs/dr-runbook.md`).

## Requirements

- Linux, x86_64 or arm64, and root.
- Btrfs only for sets with `snapshot = "btrfs"`; other sets back up the live files. The disk copy
  needs Btrfs disks, `btrfs-progs`, `rsync` and `util-linux`.
- An Internxt account whose plan includes rclone access.
- restic 0.20.0 and rclone 1.76.1: `setup` (or `install`) downloads them from their upstream
  releases and checks their sha256. They are not redistributed here.

## Install from a release

Download `internxt-offsite-linux-amd64` (or `-arm64`) and `SHA256SUMS` from the
[releases page](https://github.com/nogcode/internxt-offsite/releases), then, as root:

```sh
sha256sum -c SHA256SUMS --ignore-missing
chmod +x internxt-offsite-linux-amd64
./internxt-offsite-linux-amd64
```

With no command, in a terminal, it runs `setup`: six screens (install folder, Internxt
sign-in, backup password, folders to back up, email alerts, start) and the backups are
scheduled. Run it again at any time: what is done shows ✓, the rest is asked again.
The user guide (section 2) has what each screen does, and the manual way (`install`,
`config`, `init`).

## Layout

| Path | What |
|---|---|
| `cmd/internxt-offsite/` | Command entry point, one file per subcommand |
| `internal/` | Packages: config, wizard, engine (restic), transport (rclone remote), sets, snapshot, seed, verify, tripwire, retention, notify, escrow, state, schedule, hooks, exitcode, disk |
| `examples/` | Example config |
| `docs/` | User guide, DR runbook and manual tests |
| `test/integration/` | Integration tests against a local rclone remote |

## Build and test

```sh
make build         # bin/internxt-offsite (and the linux/arm64 build)
make test          # unit tests, with -race
make test-umask    # the same under umask 002 and 077
make mutation      # Gremlins on what the branch changed: breaks no unit test notices (Linux, needs bwrap)
make tools         # pinned restic and rclone into .tools/bin
make integration   # about 3 min, never cached; needs make tools
make live          # optional: IXO_LIVE=1 against the real account, see below
```

`make live` uses the `inxt` remote of the developer's main rclone config
(`IXO_LIVE_RCLONE_CONFIG` for another file) and works only under `inxt:dev/`
(`inxt:probe/` with `IXO_LIVE_DIR=probe`). It is run by hand before a release or an
rclone upgrade, never in CI.

`.github/workflows/ci.yml` runs on every branch push and pull request: `make test`,
`make test-umask`, `make vuln`, `make lint`, `make integration` (after `make tools`), gitleaks
and `make build` (both binaries kept 14 days as a run artifact). Actions are pinned by SHA;
Dependabot bumps them and the Go modules weekly, 7 days after each upstream release.

`.github/workflows/mutation.yml` runs Gremlins on all the code every Monday and opens an issue only when
something got worse since the last run: a break in the code that no test notices, or a test that catches
nothing. It never fails a build. [AGENTS.md](AGENTS.md) has the rules for tests and what to do with the issue.

`make lint` runs golangci-lint, which also fails on Go files not formatted with gofumpt and
goimports, and checks the workflows with actionlint and zizmor, both at a pinned version (zizmor
as a docker image). `make lint:write` rewrites the Go files with those formatters (GNU make).

## Release

Push a `vX.Y.Z` tag of a commit on `main`. `.github/workflows/release.yml` runs the whole CI,
builds both binaries without any cache, checks that each reports the tag (`go version -m`),
and publishes them with `SHA256SUMS` and a signed build provenance attestation. The job waits for
approval in the `release` environment. To check a download on a machine with `gh`:

```sh
gh attestation verify internxt-offsite-linux-amd64 --repo nogcode/internxt-offsite
```

## Docs

- [docs/user-guide.md](docs/user-guide.md): install, Internxt login, first run, alerts, exit codes, retention, recovery kit, disk copy.
- [docs/dr-runbook.md](docs/dr-runbook.md): restore on another machine with the recovery kit.
- [docs/manual-tests.md](docs/manual-tests.md): end-to-end tests by hand before production (laptop, then NAS).

## Rules for this repository

- No secrets, credentials, real paths, hostnames or personal data. Configuration
  examples use placeholders; real configuration files are git-ignored.
- A gitleaks pre-commit hook is enabled with `git config core.hooksPath .githooks`.
