# internxt-offsite

Off-site backup of a NAS to an Internxt Drive account.

The tool is data-agnostic: it backs up the paths listed in its configuration with
[restic](https://restic.net), which talks to Internxt through
`rclone serve restic --stdio --append-only` and [rclone](https://rclone.org)'s native
`internxt` backend. No docker. It compensates for Internxt's limits in code: read-back
verification of every uploaded pack, resumable seeding in tranches, rate-limit aware
scheduling, a deletion tripwire and dead-man alerts.

## Layout

| Path | What |
|---|---|
| `cmd/internxt-offsite/` | Command entry point, one file per subcommand |
| `internal/` | Packages: config, wizard, engine (restic), transport (rclone remote), sets, snapshot, seed, verify, tripwire, retention, notify, escrow, state, schedule, hooks, exitcode |
| `examples/` | Example config, checked by a test |
| `docs/` | User guide, DR runbook and manual tests (Spanish) |
| `test/integration/` | Integration tests against a local rclone remote |
| `scripts/dev-tools.sh` | Installs the pinned restic 0.19.1 and rclone 1.76.0 into `.tools/bin` |

## Build and test

```sh
make build         # bin/internxt-offsite (and the linux/arm64 build)
make test          # unit tests, with -race
make test-umask    # the same under umask 002 and 077
make tools         # pinned restic and rclone into .tools/bin
make integration   # about 4 min, never cached; needs make tools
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

## Release

Push a `vX.Y.Z` tag of a commit on `main`. `.github/workflows/release.yml` runs the whole CI,
builds both binaries without any cache, checks that each reports the tag (`go version -m`),
and publishes them with `SHA256SUMS` and a signed build provenance attestation. To check a download:

```sh
sha256sum -c SHA256SUMS --ignore-missing
gh attestation verify internxt-offsite-linux-amd64 --repo NGarate/internxt-offsite
```

## Docs

- [docs/guia-usuario.md](docs/guia-usuario.md): install, Internxt login, first run, alerts, exit codes, retention, escrow.
- [docs/runbook-dr.md](docs/runbook-dr.md): restore on another machine with the escrow kit.
- [docs/pruebas-manuales.md](docs/pruebas-manuales.md): end-to-end tests by hand before production (laptop, then NAS).
- Design records (outside this repository): ADR-002 "Internxt-only Off-site Backup" and
  ADR-003 "Transporte nativo", which replaces ADR-002's transport.

## Rules for this repository

- No secrets, credentials, real paths, hostnames or personal data. Configuration
  examples use placeholders; real configuration files are git-ignored.
- A gitleaks pre-commit hook is enabled with `git config core.hooksPath .githooks`.
