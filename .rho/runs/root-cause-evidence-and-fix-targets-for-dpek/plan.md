# Plan: root cause, evidence, and fix targets for the ci-fix loop

## The failure, from the brief and the code

Run 01MAGF48XRGFF3DVFA7T2VBPJR (PR #209) failed at CI for an infrastructure
reason: the `gate (macos-latest)` job was queued, never got a runner, and was
cancelled after exactly 15 minutes with zero steps and empty logs. The loop
then misread that as a code failure and burned five ci-fix sessions on it:

- `clients/runs/ci.go` `failedStates` counts `CANCELLED` and `STARTUP_FAILURE`
  as ordinary failures, so `Classify` returns `CIFail` and
  `transition.go` sends the run to `StepCIFix`.
- `clients/runs/runner.go` `perform(StepPush)` logs "pushed a fix" after any
  successful `git push`, including one that pushed no commits — the fix
  sessions had nothing to fix, so the head never moved (a70826d, every round).
- `pollCI` re-read the same `statusCheckRollup` each poll. With an unchanged
  head sha, the rollup still holds the old CANCELLED check, so CI was
  re-judged `CIFail` 1.5–2s after each no-op push, straight back into
  ci-fix, until `MaxCIFixes` ended the run.

The brief's three fixes map onto those three places.

## What changes

### 1. Infrastructure failures never enter ci-fix (`ci.go`, `runner.go`, `transition.go`)

- `ci.go` gains `CIStarved` (a CI outcome: the checks never ran),
  `infraStates` (`CANCELLED`, `STARTUP_FAILURE`) with an `infraFailed(Check)`
  helper, and `fingerprint(checks)` — the sorted `name|state|link` of a check
  set, so two polls can be compared for "the same checks".
- `runner.go`'s `ci()` gains a `starved()` check: when every failed check is
  in `infraStates` and none has log content (Actions log empty or unreadable;
  non-Actions checks have no log by definition), the run does not go to
  ci-fix. Instead it asks GitHub to rerun each Actions run behind those checks
  (new `GH.Rerun`, `gh run rerun <id> --failed`, best effort, logged), waits
  (`Outcome{Wait}`, free like every pending poll), and counts the detections
  in a new `Run.InfraWaits`. When `maxInfraWaits` (3) detections have
  happened — each one having asked for a rerun — `ci()` returns
  `Outcome{CI: CIStarved, Why: ...}` and `Transition` fails the run at
  `StepCI` with a clear reason naming the checks and the starvation, so
  `CIFixes` stays 0 and no session is spent. A poll that is not an infra
  detection (pending, real fail, pass) resets `InfraWaits`.
- `Resume` clears `InfraWaits`/`Stale` so a resumed run gets its attempts
  again, as it does `CIFixes`.

This supersedes the old spec's rejection of re-running checks
(`docs/specs/2026-09-30-run-ci-watch-design.md`, "Not doing"): that rejection
was about flaky *code* checks; the brief asks specifically for reruns of
checks whose job never started, bounded, and blocking rather than looping.

### 2. A no-op push cannot re-fail CI from stale checks (`state.go`, `runner.go`)

- `Run` gains `JudgedHead` (the PR head sha a CI judgment was about, read
  from `headRefOid` in the same `gh pr view` call — `PRChecks` grows a `head`
  return), `JudgedFailed` (the failed-check fingerprint at that judgment),
  `InfraWaits`, and `Stale` (a log-once flag for the stale wait).
- `ci()`: before judging `CIFail` or `CIPass`, if the PR head sha is
  unchanged since the last judgment **and** the failed-check fingerprint is
  identical, the checks are the ones already judged — return `Wait` instead
  of judging, logging once (`Stale`). A rerun or any new run changes the
  fingerprint (new job link, new state), and any new commit changes the head
  sha; either lets the next poll judge. Judgments (fail or pass) record
  `JudgedHead`/`JudgedFailed`. An empty head sha (gh that does not report
  `headRefOid`) never gates — the old behaviour.
- The stale wait is unbounded, like every pending-check wait: it ends the
  moment anything new appears (a push from Kyle or the comments job, a rerun,
  a re-queued check). The alternative — bounding it and then failing or
  re-judging — would re-fail from stale checks or kill a run that recovers
  the moment someone pushes; see Decisions.

### 3. "pushed a fix" only when a commit was pushed (`runner.go`)

- `perform(StepPush)` reads the worktree head first. When it equals
  `JudgedHead` (and that is not empty), the fix produced no new commits: the
  remote already has this head, so the push is skipped and logged as "no new
  commits", and the run goes to `ci`, where the stale gate waits for checks
  new since the last judgment. Otherwise the push happens as before and only
  then logs "pushed a fix".

## Files, in order

1. `clients/runs/ci.go` — `CIStarved`, `infraStates`/`infraFailed`,
   `fingerprint`; tests in `ci_test.go`.
2. `clients/runs/state.go` — the four `Run` fields.
   `clients/runs/transition.go` — the `CIStarved` row, `Resume` reset;
   tests in `transition_test.go`.
3. `clients/runs/ports.go`, `clients/runs/exec.go` — `PRChecks` returns the
   head sha; new `Rerun`; `runner.go` `pollCI`/`ci`/`starved`; `runner_test.go`
   `fakeGH` (head in polls, rerun recording, empty-log support) and the
   cancelled-check and stale-check tests; `ci_test.go` decode and rerun-args
   tests.
4. `clients/runs/runner.go` `StepPush` no-op detection; test that a no-op
   push logs no "pushed a fix" and that CI then waits instead of re-failing.

Each task ends green on `go build ./... && go vet ./... && go test ./...`
and `gofmt -l .`, which is the CI gate (`.github/workflows` runs exactly
this). No daemon or protocol change, so no schema/vector work; the runs
client keeps importing only what `boundary_test.go` allows.

## Behaviours the tests must show

- A CANCELLED check with an empty log consumes no ci-fix round
  (`CIFixes == 0`, no session prompted), asks GitHub to rerun the run, and
  after `maxInfraWaits` detections fails the run at `ci` with a reason that
  names the checks and says the runner never started; a rerun that gets the
  check queued and passing ends the run `done` along the way.
- A real failure followed by a ci-fix that commits nothing: the push step
  logs no "pushed a fix", and the next CI poll over the same head sha and the
  same checks does not re-enter ci-fix (stays at `ci`, `CIFixes` unchanged);
  when the checks change (new run link) the loop judges again.
- `Classify` still counts CANCELLED as a failure (existing test row keeps
  passing): the infra decision is the runner's, made with the logs in hand,
  not `Classify`'s.
- `Transition`: `CIStarved` fails at `ci` with the outcome's reason; `Resume`
  from that failure clears the infra counter.

## Risks

- `gh run rerun --failed` on a run whose job was cancelled before starting:
  if gh refuses, the call is logged and the bounded wait still applies — the
  failure mode is the clear block, not a loop.
- `statusCheckRollup`'s `headRefOid` is a standard `gh pr view` field; if a
  gh build lacks it the head is empty and the stale gate stands down (old
  behaviour), which is safe.
- `InfraWaits`/`Stale` are mutated on wait polls, which are saved only when
  the park state changes, so a daemon restart mid-saga restarts the count.
  The bound is per-poll and the outcome is a clear block either way; not
  worth changing the save policy shared with every pending poll.
- Treating an unreadable log on an infra-state check as "never started" can
  block a run whose check actually ran (bounded, clear reason, resumable).
  The alternative feeds the brief's exact no-op loop into ci-fix. Chosen the
  former; recorded in Decisions.

## Decisions

- **What counts as an infrastructure failure.** A check whose conclusion is
  `CANCELLED` or `STARTUP_FAILURE` *and* which shows no log content — an
  Actions log that is empty or could not be read, or a check that is not an
  Actions run at all. The alternative was to treat those conclusions as
  failures outright, or to require a readable-but-empty log; the brief
  describes the evidence as "empty logs / no steps", and an unreadable log
  cannot confirm the job ran either. A cancelled check that *has* log content
  (a job that ran and was cancelled) still goes to ci-fix as before.
- **Unreadable log on an infra-state check.** Counted as "never started",
  not as a code failure. The alternative — real failure — is what fed the
  five-round no-op loop in the evidence; the chosen reading can only cost a
  bounded rerun-and-wait and a clear, resumable block, never fix sessions.
- **The bound.** `maxInfraWaits = 3` detections of a never-started check,
  each having asked GitHub for a rerun, then the run fails at `ci` with a
  reason naming the checks. The alternative was a wall-clock bound; poll
  counting matches how the runner already bounds things (`ciTries`,
  `MaxCIFixes`) and counts what the brief counts — attempts to get the check
  started. Pending polls in between (a rerun that did queue) are free, as
  every pending poll is.
- **The stale wait is unbounded.** When the head sha and the failed-check
  fingerprint are both unchanged since the last judgment, CI waits — like a
  pending check — until a new commit, a rerun, or any check change lets it
  judge. The alternatives were to bound the wait and then fail, or to bound
  it and re-judge; both would end the run or re-fail from the very checks the
  brief says must not judge it. The wait recovers the moment anyone pushes or
  reruns, and logs once so the run does not look frozen.
- **A no-op push is detected by head sha, not by git's output.** The push is
  skipped when the worktree head equals the head CI last judged, because that
  head is already on the remote; the log then says the fix had no new
  commits. The alternative was parsing `git push`'s "Everything up-to-date";
  comparing shas uses state the runner already has and is directly testable.
  The consequence either way: "pushed a fix" is logged only when commits
  actually went.
- **A starved run fails at `ci`, not `ci-fix`.** Nothing about it is a failed
  fix; `Resume` from that failure returns to watching CI with the counters
  cleared, so asking again re-attempts the reruns rather than starting a
  fix round.
- **Reruns use `gh run rerun <id> --failed`.** Only the jobs that did not
  complete are rerun, not the whole run's matrix; a refusal is logged and
  the bounded wait proceeds.