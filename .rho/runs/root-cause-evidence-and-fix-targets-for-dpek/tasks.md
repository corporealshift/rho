# Tasks

- [ ] 1. Name the new CI facts in ci.go
  `CIStarved` outcome, `infraStates` with `infraFailed(Check)`, and
  `fingerprint(checks)` (sorted `name|state|link`). `Classify` and `Failed`
  keep counting CANCELLED as a failure: the infra decision is the runner's,
  made with logs in hand. Tests: fingerprint sorts and distinguishes sets;
  infraFailed matches both states case-insensitively and nothing else; the
  existing Classify rows still pass.

- [ ] 2. Carry the judgment's head and checks, and the infra count, on the run
  `Run` gains `JudgedHead`, `JudgedFailed`, `InfraWaits` and `Stale`;
  `Transition` fails a run at `ci` on `CIStarved` with the outcome's reason;
  `Resume` clears `InfraWaits` and `Stale` the way it clears `CIFixes`.
  Tests: transition row for starved at ci (failed, reason kept, no ci-fix);
  resume from a ci failure clears the counters; existing transition rows pass.

- [ ] 3. Read the head with the checks, and rerun what never started
  `GH.PRChecks` also returns the PR's head sha (`headRefOid`, same call);
  new `GH.Rerun` (`gh run rerun <id> --failed`); `fakeGH` records reruns,
  serves a head per poll and empty logs on demand; `pollCI` threads the head
  through. Tests: PRChecks decodes the head; Rerun's gh args; the fake serves
  heads and empty logs.

- [ ] 4. Keep never-started checks out of ci-fix
  `ci()` detects a starved set — every failed check infra-state with no log
  content (`starved`) — asks for reruns, waits, counts `InfraWaits`, and
  returns `CIStarved` with a clear reason at `maxInfraWaits`; non-infra polls
  reset the count. Tests: a cancelled empty-log check consumes no ci-fix
  round, is rerun, and blocks the run at ci after the bound; a rerun that
  queues and then passes ends the run done.

- [ ] 5. Do not judge checks already judged on an unchanged head
  `ci()` waits — logging once via `Stale` — when the head sha and the failed
  fingerprint equal the last judgment's, and records head and fingerprint on
  every fail/pass judgment. Tests: after a real failure, the same checks on
  the same head do not re-enter ci-fix; a changed fingerprint (new run link)
  judges again; a pass after a fail is not gated by the fail's fingerprint.

- [ ] 6. Say "pushed a fix" only when commits went
  `perform(StepPush)` skips the push and logs "no new commits" when the
  worktree head equals `JudgedHead`, going to ci where the stale gate waits.
  Tests: a ci-fix that commits nothing logs no "pushed a fix", pushes
  nothing, and CI then waits instead of re-failing; a ci-fix that commits
  still pushes and logs the fix.

- [ ] 7. Full gate
  `go build ./... && go vet ./... && go test ./...` and `gofmt -l .` clean,
  the way CI runs them.