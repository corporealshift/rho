# Plan: a run whose session no longer exists moves on instead of retrying forever

## What the brief reports

Run `01M8QG5FMZNJ80Q81N24KBHEFZ` (mealemon #6) was prompted at its `work` step on
session `01M8QG5MBJVHY7RVV5G098R7ZH`. A daemon restart left the daemon without that
session. For four days, every poll logged:

```
runner: run 01M8QG5FMZNJ80Q81N24KBHEFZ: 01M8QG5MBJVHY7RVV5G098R7ZH (-32001)
```

The run never failed or moved on, and because it was still a session step that was not
waiting it counted as busy, so with `max_jobs: 1` it held the only slot and mealemon #7's
run sat queued from 2026-12-03.

## Where it goes wrong

`clients/runs/runner.go`, `observe()`, line 695:

```go
st, err := d.State(ctx, r.Session)
if err != nil {
    return Outcome{}, false, err
}
```

`advance()` (line 305) returns on any error from `observe` without recording or
transitioning anything, and `Advance` (line 146) wraps it as `runner: run %s: %w` — the
shape of the logged line above. The run stays prompted, at its step, and not waiting, so
the next poll reads the same session id and gets the same answer.

`-32001` (`protocol.CodeSessionNotFound`) is permanent for that id. `Store.Get`
(`daemon/session/store.go:98`) loads a session lazily from `<root>/sessions/<id>.jsonl`, so
the id is unknown only when its log is genuinely absent — archived (`Store.Archive`) or
deleted. A daemon restart does not lose a session that is on disk; it loses one that was
never there. So asking again is not waiting for anything.

Two things make this a slot hog rather than only a noisy log:

- `Start()` (line 415) begins only runs with `r.Waiting`, and this run is not waiting, so
  the one path that replaces a session is never reached.
- `Busy()` (line 94) counts a non-terminal session step that is not waiting, so the run
  keeps one of `MaxJobs` slots forever.

The brief's manual fix — dropping `start`/`prompted`/`stopped`/`nudged_at`/`nudges` and
setting `"waiting": true` — is what `enter()` (transition.go:124) writes for a failed
session step. That is the transition to reach, not a one-off repair.

## Why this fits the codebase

The runner already judges a session that cannot be used as a failed step, and already
replaces it. The missing part is one branch in `observe`.

- **A session that ended is already a failed try.** `observe`'s `default:` case
  (runner.go:734-740) returns `Outcome{Why: "the session ended <state> (session <id>)"}` for
  a session stopped from outside, out of turns, or broken. `Transition` (transition.go:57-69)
  counts it against the step's tries and returns `enter(r, r.Step, false)`, which sets
  `Waiting`, clears `Prompted`, `Start`, `Stopped` and the nudge counters, and keeps the
  session id. A session the daemon cannot read at all belongs on the same arrow.
- **The replacement already handles this error.** `begin()` (runner.go:463-473) reads the
  run's session before prompting it and, when that read fails for any reason — including
  `-32001` — logs that it cannot be prompted again, clears the id, hard-resets the worktree
  to `r.Start`, and makes a new session. Nothing new is needed once the run is waiting.
- **Reading a JSON-RPC code to decide this is already the pattern.** `homeGone(err)`
  (status.go:215) does `errors.As(err, &rpc) && rpc.Code == protocol.CodeSessionNotFound` for
  a `SetStatus` failure. `sessionGone` is the same check for the session itself.
- **The slot frees itself in the same poll.** `cmd/rho/runner.go` advances, then recomputes
  `free = MaxJobs - Busy() - Running()` and calls `Start` (lines 67-75); the rig's `tick()`
  mirrors that. A run that stops being busy is replaced in the same tick.

`clients/runs` stays a client: no daemon import, and the test uses the existing fake daemon.

## Files to change

| File | Change |
| --- | --- |
| `clients/runs/status.go` | `sessionGone(err error) bool` beside `homeGone`, same shape. |
| `clients/runs/runner.go` | `observe()`: a `d.State` error that is `sessionGone` returns a failed outcome instead of an error, so `advance` records it and `Transition` parks the run. |
| `clients/runs/runner_test.go` | `fakeDaemon.session(id)`: `State`, `Events`, `EventsAfter` and `Stop` answer an id the daemon does not have the way `Handler.getSession` does — `*goclient.RPCError{Code: protocol.CodeSessionNotFound, Message: id}` — instead of dereferencing nil; `stateErr` for a failure that is not that; the tests below. |

No protocol, schema, conformance-vector, config or CLI change: nothing on the wire changes,
and no new setting is added. `transition.go` needs no change: its arrows already do this.

## Order

1. `sessionGone`, the `observe` branch, the fake daemon's `-32001`, and the test that
   reproduces the incident. One commit: the helper is dead code without the branch.
2. The queue consequence, end to end.
3. The boundary: a `State` failure that is *not* `-32001` must leave the run as it is.
4. Full gate.

## Behaviors the tests must show

1. **`TestARunWhoseSessionNoLongerExistsIsNotRetried`** — the incident. A run prompted at
   `work`, its session removed from the fake daemon. One `Advance`: no error; `Waiting` true,
   `Prompted` false, `Attempt` 1, still `StepWork`; `Busy()` 0 and `Waiting()` 1; the loss
   logged once, not per poll.
2. **`TestARunWhoseSessionNoLongerExistsIsReplacedAndCarriesOn`** — the same run through a
   whole tick: a second session, `S2`, prompted with the whole work prompt; the commit the
   lost session left is still the tip and the uncommitted file is gone; the log says the old
   session cannot be prompted again.
3. **`TestARunWhoseSessionIsGoneDoesNotHoldTheSlot`** — `MaxJobs` 1, a second run queued
   behind it. The tick that used to fail now keeps the queue moving, and when the first run
   ends the second one starts.
4. **`TestAStateReadThatFailsForAnotherReasonKeepsTheRunAsItIs`** — a `State` failure that is
   not `-32001`: `Advance` reports it and the run keeps its session id, stays prompted,
   stays busy, and no new session is made.
5. **`TestASessionThatEndsIsReplacedAndCarriesOn`** (existing, runner_test.go:831) keeps
   passing unchanged: a session that exists but is not promptable is still replaced by
   `begin()`, not by the gone path.

## Risks

- **The loss costs one of the step's two tries.** A run that loses a session and then has
  its new session end short of the step fails at that step. That is how a session that ends
  short already behaves (`Attempt` 1, then 2, then `fail`), so it is consistent, but it is a
  change in how much patience a run has. See the first Decision.
- **A run that lost its session looks queued for one poll.** `enter` re-labels and re-statuses
  the home, so the home reads as a run waiting for a session. That is what a genuinely
  queued run shows, and for one poll it is true.
- **`send()` (line 536) also reads `State`.** It is reached only after `Create` or `begin`'s
  own check has just succeeded, so it can fail only if the daemon loses the session mid-`begin`.
  That case already recovers on the next poll: `begin` saves `Waiting = false` before sending,
  `Prompted` stays false, and `observe`'s `!r.Prompted` branch (line 687) calls `begin` again,
  which replaces the session. Left alone; the brief's failure is `observe`'s.
- **A run that cannot get a new session keeps trying.** `Start` returns the error and the run
  stays waiting, so it retries each poll. That is the existing behavior for a run queued with
  no slot, and a waiting run is not busy, so it cannot hog one.
- **`fakeDaemon.session` makes the fake strict** (an unknown id answers `-32001` instead of a nil dereference), which could surface a latent assumption in an existing test. It did, in the new slot test: a run that lost its session still names it in its history, and `digest` reads that history's logs for the reflection. `digest` already logs and goes without the log rather than holding up the run's end, so the fix was the fake's, not the runner's. The rest of the package passes unchanged.

## Decisions

**A failed try, like a session that ended.** The brief allows either ("make it waiting (or a
failed attempt)"). I chose the failed attempt: `observe` returns
`Outcome{Why: "the session is gone (…)"}`, which costs the step one of its `sessionTries`
(2) and lands the run in waiting for a new session. The alternative was a wait that costs
nothing, so a run could lose sessions forever without ever failing. Three things point the
other way: `observe` already treats a session that ended abnormally as a failed try; a
`Wait` outcome leaves the run at its step and still busy, because `Transition` returns the
run unchanged for `o.Wait`, which is the stuck state the brief is about; and a bounded count
is the only thing that turns "the daemon cannot hold sessions" into a run that says so
instead of one that quietly cycles. The run does end up waiting, which is what the brief's
manual repair wrote by hand.

**Only `-32001` counts as gone.** Any `State` failure could have been treated as a lost
session. I chose the narrow reading, matching `homeGone` for status writes: a daemon that is
down, restarting, or slow answers with a transport error, and a session that is still on disk
will be there at the next poll. Dropping it then would throw away a session that is still
working, which is worse than the noisy log the brief is about. Test 4 pins this.

**The session id stays in the run.** `enter` keeps it for every transition, and `begin()` is
the one place that decides whether a session can be reused — it already reads the state,
logs "session S1 cannot be prompted again (…); making a new one", and replaces it. Clearing
the id in `observe` would work too, but it would put that decision in two places and lose
the log line that names the reason a new session is being made. Test 2 asserts the line.

**Nothing else about the run is rolled back.** The step, worktree, commits, PR, history and
the `Sent` counter all stay; `begin`'s hard reset to `r.Start` discards only what the lost
session never committed, which is what a session that ends already gets. The alternative was
to restart the run at its first step. A person who watched four days of a stuck run would
expect their work to survive; the new session is told to carry on from the first unticked
task.

**A gone session is not a nudge.** `enter` clears `Nudges` and `NudgedAt`, and the new
session gets the step's full prompt. The alternative was to send the nudge prompt on, since
the run had already been asked to finish — but a nudge asks a session that is working to wrap
up, and a new session has never been asked; `prompt()` already gives a session new to the run
the whole work prompt.

**The freed slot is used by the same poll.** `observe` could make the replacement session
itself so the run is never idle. I chose not to: `Start`/`begin` is the only place that makes
a session, and it is where `MaxJobs` is enforced — making one from `observe` would let a run
open a session outside its slot. `cmd/rho/runner.go` advances before it computes `free`, so
the run that lost its session and the run queued behind it are handled in one tick.

**No new log line.** The loss is said by the line the runner already has for a step that did
not work — `run H1: work did not work: the session is gone (S1 (-32001))` — once per loss,
not once per poll, and it goes into the run's history as the record for that step. The
alternative was a dedicated line in `observe`; it would repeat what `begin`'s existing line
and the history record already say. Test 1 asserts it appears exactly once.
