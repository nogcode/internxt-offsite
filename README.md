# internxt-offsite

Off-site backup of a NAS to an Internxt Drive account that is reachable only
through the official Internxt CLI and its WebDAV server.

The tool is data-agnostic: it backs up the paths listed in its configuration
with [restic](https://restic.net), using [rclone](https://rclone.org) only as a
WebDAV client of the official `internxt/webdav` container. It compensates for
Internxt's limits in code: read-back verification of every uploaded pack,
resumable seeding in tranches, rate-limit aware scheduling, a deletion
tripwire and dead-man alerts.

## Layout

| Path | What |
|---|---|
| `cmd/internxt-offsite/` | Command entry point, one file per subcommand |
| `internal/` | Packages: config, wizard, engine (restic), transport (proxy), sets, seed, verify, tripwire, retention, notify, escrow, state, schedule, exitcode |
| `deploy/` | Proxy compose file and entrypoint, installed under the base directory |
| `examples/` | Example config, checked by a test |
| `docs/` | User guide and DR runbook (Spanish): install, first run, alerts, exit codes, recovery |
| `phase0/` | Measurement kit run on the NAS before any real seed (Spanish README) |
| `tools/` | Read-only helpers: NAS inventory and Internxt account probe |

Milestones M0-M8 are implemented: the installer, the user guide and the DR
runbook. M8's check on the NAS (a fresh install passes `doctor`) is pending.
The design record (ADR-002) lives outside this repository.

## Usage

```sh
make build                                       # bin/internxt-offsite
make test                                        # unit tests, with -race
bin/internxt-offsite -c etc/config.toml config   # interactive config wizard
bin/internxt-offsite -c etc/config.toml doctor   # preflight on the NAS
```

`forget --force` asks for confirmation only at a terminal: for each set that would
lose more than 25% of its snapshots, type `forget <set> <N>`, where N is the number of
snapshots it would remove. Any other answer skips that set (exit 1). Without a terminal
the command exits 2 and changes nothing.

Installation, first run, alerts and the exit-code table are in
[docs/guia-usuario.md](docs/guia-usuario.md) (Spanish).

## CI

`.github/workflows/ci.yml` runs on every push and pull request: unit tests (`make test`),
`govulncheck` (`make vuln`), `golangci-lint` (`make lint`), the integration tests
(`make integration`, after `make tools`) and gitleaks over the full history.

## Rules for this repository

- No secrets, credentials, real paths, hostnames or personal data. Configuration
  examples use placeholders; real configuration files are git-ignored.
- A gitleaks pre-commit hook is enabled with `git config core.hooksPath .githooks`.
