# Security policy

## Reporting a vulnerability

Report it privately through GitHub's private vulnerability reporting for this
repository: the **Security** tab, then **Report a vulnerability**. Do not open a
public issue for it.

Only the latest release is supported; fixes go into a new release.

## In scope

- Getting code run as root by someone who is not root. The tool runs as root and
  executes `bin/restic`, `bin/rclone` and the set hooks from `base_dir`; it refuses
  them unless they and their directories are owned by root and not writable by group
  or others, and `install` checks the sha256 of restic and rclone before installing them.
- Leaking what `secrets/` holds (the restic password, `rclone.conf` with full access
  to the Internxt account, the Healthchecks URLs) through logs, notifications, the
  process list, file modes or the escrow kit.
- Deleting backups past the protections: append-only access for `run`, `verify` and
  `drill`, and the tripwire that blocks `forget` and `prune`.

## Out of scope

- Bugs in restic, rclone or Internxt themselves: report them upstream.
- Attacks that need root on the machine already.
