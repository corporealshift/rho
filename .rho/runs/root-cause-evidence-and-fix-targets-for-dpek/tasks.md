# Tasks

- [x] 1. Name the new CI facts in ci.go
  `CIStarved` outcome, `infraStates` with `infraFailed(Check)`, and
  `fingerprint(checks)` (sorted `name|state|link`). `Classify` and `Failed`
  keep counting CANCELLED as a failure: the infra decision is the runner's,
  made with logs in hand. Tests: fingerprint sorts and distinguishes sets;
  infraFailed matches both states case-insensitively and nothing else; the
  existing Classify rows still pass.

- [x] 2. Carry the judgment's head and checks, and the infra count, on the run
  `Run` gains `JudgedHead`, `JudgedFailed`, `InfraWaits` and `Stale`;
  `Transition` fails a run at `ci` on `CIStarved` with the outcome's reason;
  `Resume` clears `InfraWaits` and `Stale` the way it clears `CIFixes`.
  Tests: transition row for starved at ci (failed, reason kept, no ci-fix);
  resume from a ci failure clears the counters; existing transition rows pass.

- [x] 3. Read the head with the checks, and rerun what never started
  `GH.PRChecks` also returns the PR's head sha (`headRefOid`, same call);
  new `GH.Rerun` (`gh run rerun <id> --failed`); `fakeGH` records reruns,
  serves a head per poll and empty logs on demand; `pollCI` threads the head
  through. Tests: PRChecks decodes the head; Rerun's gh args; the fake serves
  heads and empty logs.

- [x] 4. Keep never-started checks out of ci-fix
  `ci()` detects a starved set — every failed check infra-state with no log
  content (`starved`) — asks for reruns, waits, counts `InfraWaits`, and
  returns `CIStarved` with a clear reason at `maxInfraWaits`. Pending polls
  do not reset the count; the same cancellation is counted once via
  `InfraSeen`/`InfraAt`, counting again only after `infraRetry` has passed
  (which also paces a refused rerun). `Resume` clears the last judgment too.
  Tests: a cancelled empty-log check alternating with pending polls consumes
  no ci-fix round, is rerun, and blocks the run at ci after the bound; the
  same cancelled check twice in a row counts once; a refused rerun still
  blocks; a rerun that queues and then passes ends the run done; resume rows.
- [ ] 5. Do not judge checks already judged on an unchanged head
  `ci()` waits — logging once via `Stale` — when the head sha and the failed
  fingerprint equal the last judgment's, and records head and fingerprint on
  every fail judgment. A pass is never gated and clears the infra fields.
  Tests: after a real failure, the same checks on the same head do not
  re-enter ci-fix; a changed fingerprint (new run link) judges again; a pass
  after a fail is not gated by the fail's fingerprint.
- [ ] 6. Say "pushed a fix" only when commits went
  `perform(StepPush)` reads the worktree head, still pushes, and logs "the
  fix made no new commits" when that head equals `JudgedHead`, "pushed a fix"
  otherwise; `CISince` is reset after a successful push and in the
  rejected/reset path. Tests: a ci-fix that commits nothing logs no "pushed a
  fix" and CI then waits instead of re-failing; a ci-fix that commits still
  pushes and logs the fix.

- [ ] 7. Full gate
  `go build ./... && go vet ./... && go test ./...` and `gofmt -l .` clean,
  the way CI runs them.