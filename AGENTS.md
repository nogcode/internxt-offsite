# For coding agents (and people)

Build, test and lint commands: [README](README.md#build-and-test). Commit one step at a time; do not push or tag unless asked.

## Tests

- Test what the program does, in real use where it is cheap: exit codes, typed errors, files, reports, what
  restic, rclone or a server receive. Never our own sentences (they may be translated), a copy of a constant,
  or the text of a shipped file.
- Real thing first, then a fake, a mock last. No sleeps and no real clock: use `testing/synctest`. No order from a map.
- Few tests. Extend a table or a scenario before you write a new test. No test only to raise coverage or a mutation score.
- Never weaken or delete a test to make it pass. If a new test fails on correct-looking code, report the bug.
- Tests that protect data or secrets stay: append-only, the deletion check, prune and forget, the disk copy,
  restore, untrusted files, secrets in output.

## The weekly mutation report

`.github/workflows/mutation.yml` opens an issue when something got worse. For each line of it:

1. **A break no test notices.** Read the code. If the break would lose data, leak a secret, hide a failure or
   stop a backup, extend the closest test, then prove it: `make mutation ARGS="--mutant <id>"` must end in KILLED.
   Leave it alone if it changes nothing a user can see, only a constant or a message, or if `make integration` covers it.
   `flaky`: a test noticed it once and not the next time. Make that test check it every time.
2. **A test to look at.** Break by hand what the test claims to protect. If it fails, keep it. If it still
   passes, fix it, or delete it when another test covers the same behaviour.
3. Change only tests. Close the issue with one line for each thing left alone and why.

## Next: more kinds of break

Gremlins plans the kinds that found the most here when tried once with another tool:
[an `if` forced to true or false](https://github.com/go-gremlins/gremlins/issues/478) (v0.12.0),
[a call removed](https://github.com/go-gremlins/gremlins/issues/476) and
[a block emptied](https://github.com/go-gremlins/gremlins/issues/479) (v0.13.0). For each release that has one:

1. Raise `GREMLINS` in the Makefile, run `make mutation ARGS="--<flag> ./internal/... ./cmd/..."` and read only the new kind.
2. Handle what it finds as above. Most of it will be `if err != nil` on a full disk: leave that alone.
3. Add the flag to `make mutation` if at least one find was worth a test. If none was, write here why it stays off.
4. After the merge, start the workflow by hand and close its issue: it lists every old break of the new kind once.

Leave out changed texts: they only ask for tests of our sentences.
