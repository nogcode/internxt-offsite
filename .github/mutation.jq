# Compares this week's Gremlins report with the state the last run saved.
# in: the report; $tests: `go test -list Test -json`; $last: the last state, [] in the first run.
# out: {state, new, summary}; new is the issue text, "" when nothing got worse.
def short: ltrimstr("github.com/nogcode/internxt-offsite/");
def bullets: map("- `\(.)`") | join("\n");

[.files[].mutations[]] as $mutants
| ([$mutants[] | select(.status == "LIVED" or .status == "NOT COVERED" or .status == "FLAKY") | {key: .id, value: .}] | from_entries) as $alive
# gremlins stops at the first test that fails, so together these can go without losing a kill
| ([$tests[] | select(.Action == "output" and (.Output | startswith("Test"))) | "\(.Package).\(.Output | rtrimstr("\n"))"]
   - [$mutants[].killed_by[]?] | map(short) | sort) as $idle
| {survivors: ($alive | keys), idle: $idle} as $state
| ($state.survivors - ($last[0].survivors // $state.survivors)) as $newAlive
| ($idle - ($last[0].idle // $idle)) as $newIdle
| {
    state: $state,
    summary: "\(.mutants_killed) breaks caught, \(.mutants_lived) not noticed, \(.mutants_flaky) noticed only sometimes, \(.mutants_not_covered) in code no unit test runs, \(.mutants_timed_out + .mutants_run_timed_out + .mutants_errored) without a verdict (time or memory). \($idle | length) tests to look at.",
    new: ([
      (if $newAlive != [] then "### Breaks the unit tests do not notice, or only sometimes (flaky)\n\n" + ($newAlive | map(
        "- `\(.)`" + ($alive[.] | " (line \(.line), \(.status | ascii_downcase))" + if .tests_run then ": reached by " + (.tests_run[:3] | map("`\(short)`") | join(", ")) else "" end)
      ) | join("\n")) else empty end),
      (if $newIdle != [] then "### Tests to look at: Gremlins sees them catch nothing that another test does not catch first\n\nNot a list to delete: Gremlins changes operators, not calls, texts or arguments.\n\n" + ($newIdle | bullets) else empty end)
    ] | join("\n\n"))
  }
