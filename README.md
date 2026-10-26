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
| `phase0/` | Measurement kit run on the NAS before any real seed (Spanish README) |
| `tools/` | Read-only helpers: NAS inventory and Internxt account probe |

The tool itself (Go) is being built; the design record lives outside this
repository.

## Rules for this repository

- No secrets, credentials, real paths, hostnames or personal data. Configuration
  examples use placeholders; real configuration files are git-ignored.
- A gitleaks pre-commit hook is enabled with `git config core.hooksPath .githooks`.
