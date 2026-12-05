# Tasks

- [x] Replace a session the daemon no longer has
  - `sessionGone(err)` in `clients/runs/status.go`, beside `homeGone`: an `*goclient.RPCError` whose code is `protocol.CodeSessionNotFound`.
  - `observe()` in `clients/runs/runner.go`: a `d.State` error that is `sessionGone` returns `Outcome{Why: "the session is gone (…)"}` instead of the error, so `advance()` records it, `Transition` counts it as a failed try of the step, and the run stops being busy. `transition.go` needs no change: its arrow for a failed session step already parks the run waiting for a new session.
  - `fakeDaemon.State` answers an id it does not have the way `Handler.getSession` does — `*goclient.RPCError{Code: protocol.CodeSessionNotFound, Message: id}` — instead of dereferencing nil.
  - Tests: `TestARunWhoseSessionNoLongerExistsIsNotRetried` (one `Advance`: no error, waiting, not prompted, still `work`, `Attempt` 1, `Busy()` 0 and `Waiting()` 1, the loss logged once); `TestARunWhoseSessionNoLongerExistsIsReplacedAndCarriesOn` (one whole tick: a second session `S2` with the whole `work` prompt, the commit the lost session left is still the tip, what it did not commit is gone, the log names the old session).

  Commit it.

- [x] Show the freed slot reaches the run that was queued behind it
  - `TestARunWhoseSessionIsGoneDoesNotHoldTheSlot`: `MaxJobs` 1; run H1 prompted at `work`, run H2 requested and queued with no slot; H1's session removed from the fake daemon. The tick that used to fail with `-32001` now gives H1 a new session and leaves H2 queued; H1's new session finishes the work and the run ends; the next tick starts H2. Before the fix the poll errors and H2 is never started.
  - `fakeDaemon.session(id)`: `Events`, `EventsAfter` and `Stop` answer an id the daemon does not have with the same `-32001` as `State` does, instead of dereferencing nil. A run that lost its session names it in its history, and `digest` reads that history for the reflection — it already logs and goes without the log, but only if the read answers.

  Commit it.

- [x] Keep a state read that fails for another reason a retry
  - `stateErr` on `fakeDaemon`, returned by `State` for a session that exists: a daemon that is down or restarting.
  - `TestAStateReadThatFailsForAnotherReasonKeepsTheRunAsItIs`: two `Advance` calls each report the daemon's own error, and the run keeps its session id, stays prompted, stays busy, costs no attempt, and no new session is made — a session that is still on disk is not thrown away. The log never calls it a lost session.
  - `TestASessionThatEndsIsReplacedAndCarriesOn` (existing) keeps passing unchanged: a session that exists but is not promptable is still replaced by `begin()`, not by the gone path.

  Commit it.

- [ ] Gate
  - As `.github/workflows/ci.yml` runs it: `gofmt -l .` prints nothing; `go build ./...`; `go vet ./...`; `go test ./...`; and `bash scripts/build-release.sh <sha> linux/amd64 linux/arm64 windows/amd64 darwin/arm64 darwin/amd64`, the cross-compile CI's matrix asks for.
  - Fix whatever fails, in this commit.

  Commit it.
