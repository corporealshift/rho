# Tasks

- [ ] Replace a session the daemon no longer has
  - `sessionGone(err)` in `clients/runs/status.go`, beside `homeGone`: an `*goclient.RPCError` whose code is `protocol.CodeSessionNotFound`.
  - `lostSession` in `clients/runs/transition.go`: log the loss and return `rn.enter(r, waiting(r.Step))`, so the run goes back to the state it had before its session was made and keeps its step, worktree, commits and PR.
  - `observe()` in `clients/runs/runner.go`: a `d.State` error that is `sessionGone` returns that outcome instead of the error, so `advance()` writes it and the run stops being busy.
  - `fakeDaemon.State` answers an id it does not have the way `Handler.getSession` does — `*goclient.RPCError{Code: protocol.CodeSessionNotFound, Message: id}` — instead of dereferencing nil.
  - Tests: `TestARunWhoseSessionNoLongerExistsWaitsForANewOne` (one `Advance`: no error, waiting, no session id, not prompted, still `work`, `Busy()` 0, one log line naming the loss); `TestARunWhoseSessionNoLongerExistsCarriesOnWithANewSession` (`Start` makes a different session, re-sends the `work` prompt, `Busy()` back to 1, `r.Start` and the commits unchanged).

  Commit it.

- [ ] Show the freed slot reaches the run that was queued behind it
  - `TestARunWhoseSessionIsGoneDoesNotHoldTheSlot`: `MaxJobs` 1; run H1 prompted at `work`, run H2 requested and queued with no slot; H1's session removed from the fake daemon. The tick that used to fail with `-32001` now gives H1 a new session and leaves H2 queued; H1's new session finishes the work and the run ends; the next tick starts H2. Before the fix the poll errors and H2 is never started.

  Commit it.

- [ ] Keep a state read that fails for another reason a retry
  - `stateErr` on `fakeDaemon`, returned by `State` for a session that exists: a daemon that is down or restarting.
  - `TestAStateReadThatFailsForAnotherReasonLeavesTheRunAsItIs`: `Advance` reports the error, and the run keeps its session id, stays prompted, stays busy, and no new session is made — a session that is still on disk is not thrown away.
  - `TestASessionThatEndsIsReplacedAndCarriesOn` (existing) keeps passing unchanged: a session that exists but is not promptable is still replaced by `begin()`, not by the gone path.

  Commit it.

- [ ] Gate
  - As `.github/workflows/ci.yml` runs it: `gofmt -l .` prints nothing; `go build ./...`; `go vet ./...`; `go test ./...`; and `bash scripts/build-release.sh <sha> linux/amd64 linux/arm64 windows/amd64 darwin/arm64 darwin/amd64`, the cross-compile CI's matrix asks for.
  - Fix whatever fails, in this commit.

  Commit it.
