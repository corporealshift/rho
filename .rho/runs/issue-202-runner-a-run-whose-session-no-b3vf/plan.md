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

`advance()` (line 290) returns as soon as `observe` reports an error, so the run's state is
never written and the next poll reads the same session id and gets the same answer.
`-32001` (`protocol.CodeSessionNotFound`) is permanent for that id: `Store.Get`
(`daemon/session/store.go:98`) loads a session lazily from `<root>/sessions/<id>.jsonl`, so
the id is unknown only when its log is genuinely absent — archived
(`Store.Archive`, same file) or deleted. A daemon restart does not by itself lose a session;
it loses one it never had on disk. So retrying the same read is not waiting for anything.

Two things make this a slot hog rather than just a noisy log:

- `Start()` (line 415) only begins runs with `r.Waiting`, and this run is not waiting, so
  the one path that replaces a session is never reached.
- `Busy()` (line 94) counts a non-terminal session step that is not waiting, so the run
  keeps one of `MaxJobs` slots forever.

The brief's manual fix — dropping `start`/`prompted`/`stopped`/`nudged_at`/`nudges` and
setting `"waiting": true`, which is exactly what `enter()` writes — then let `begin()` make
a new session. That is the behavior to encode, not a one-off repair.

## Why this fits the codebase

The runner already has every piece; the missing part is one branch in `observe`.

- **The transition exists.** `enter(r, waiting(step))` (transition.go:141) is how the runner
  parks a run that needs a session and a slot. It clears `Session`, `Prompted`, `Fresh`,
  `Stopped` and the nudge counters, sets `Waiting`, records history only when the step
  changes, and saves. `advance` already routes an outcome with `Wait: true` through it
  (line 320).
- **The replacement exists.** `begin()` (line 463) already treats a session it cannot prompt
  — including one whose `State` read fails — as a session to replace: it logs, clears
  `r.Session`, hard-resets the worktree to `r.Start`, and creates a new session. So once the
  run is waiting, nothing new is needed. Spec §5 of
  `docs/specs/2026-11-25-single-session-runs-design.md` says the same: "A session that ends
  is replaced: the runner makes a new one and re-sends the current step's prompt."
- **Reading a JSON-RPC code to decide this is already the pattern.** `homeGone(err)`
  (status.go:215) does `errors.As(err, &rpc) && rpc.Code == protocol.CodeSessionNotFound`
  for a `SetStatus` failure. `sessionGone` is the same helper for the session itself.
- **The slot frees itself in the same poll.** `cmd/rho/runner.go` advances, then recomputes
  `free = MaxJobs - Busy() - Running()` and calls `Start` (lines 67-75), and the rig's
  `tick()` mirrors that. A run that stops being busy is replaced by the queued run in the
  same tick.

`clients/runs` stays a client: no daemon import, and the test uses the existing fake daemon.

## Files to change

| File | Change |
| --- | --- |
| `clients/runs/status.go` | `sessionGone(err error) bool` next to `homeGone`, same shape. |
| `clients/runs/transition.go` | `lostSession` — log the reason, return `rn.enter(r, waiting(r.Step))`. |
| `clients/runs/runner.go` | `observe()`: a `State` error that is `sessionGone` returns that outcome instead of the error. |
| `clients/runs/runner_test.go` | `fakeDaemon.State` answers an unknown id the way the daemon does (`*goclient.RPCError` with `protocol.CodeSessionNotFound`, message = the id), plus `stateErr` for a failure that is not that; the tests below. |

No protocol, schema, conformance-vector, config or CLI change: nothing on the wire changes,
and no new setting is added.

## Order

1. `sessionGone` + `lostSession` + the `observe` branch, with the test that reproduces the
   incident. This is the fix; it lands as one commit because the helper is dead code without
   the branch that uses it.
2. The tests that hold the boundary: a `State` failure that is *not* `-32001` must keep the
   run exactly as it is, and the session that ends on its own must still be replaced the way
   `TestASessionThatEndsIsReplacedAndCarriesOn` already shows.
3. Full gate.

## Behaviors the tests must show

1. **`TestARunWhoseSessionNoLongerExistsWaitsForANewOne`** — the incident. A run prompted at
   `work`, its session removed from the fake daemon. One `Advance`: no error, `r.Waiting` is
   true, `r.Session` is empty, `r.Prompted` is false, `Busy()` is 0, and the step is still
   `work`. The log says the session is gone and the run waits.
2. **`TestARunWhoseSessionNoLongerExistsCarriesOnWithANewSession`** — the same run through
   `Start`: a new session id, the `work` prompt sent to it, `Prompted` true, `Busy()` back to
   1, and the run's commits and `r.Start` unchanged, so the new session resumes from what is
   committed rather than from the dropped one.
3. **`TestARunWhoseSessionIsGoneDoesNotHoldTheSlot`** — the queue consequence the brief
   reports: with `MaxJobs` 1, a prompted run whose session is gone plus a second requested
   run; after one `tick` the first is waiting with a new session and the second has been
   started. Before the fix the tick would fail with the `-32001` error and the second run
   would never start.
4. **`TestAStateReadThatFailsForAnotherReasonLeavesTheRunAsItIs`** — `stateErr` set to a
   plain error (a daemon that is down or restarting): `Advance` reports it, the run keeps its
   session id, `Prompted` stays true, `Busy()` stays 1, no new session is made. This is what
   keeps the fix from throwing away a session that is still there.
5. **`TestASessionThatEndsIsReplacedAndCarriesOn`** (existing, at runner_test.go:831) keeps
   passing unchanged: a session that ends but still exists is replaced by `begin()` without
   going through the gone path.

## Risks

- **A run that lost its session looks queued for one poll.** `enter` re-statuses and
  re-labels the home, so the home briefly reads as a run waiting for a session. That is the
  same status a genuinely queued run shows, and it is honest: for one poll it is one.
- **`send()` (line 536) also reads `State`.** It is reached only after `Create` or `begin`'s
  own check has just succeeded, so it can fail only if the daemon loses the session mid-`begin`.
  That case already recovers on the next poll: `begin` saves `Waiting = false` before sending,
  `Prompted` stays false, and `observe`'s `!r.Prompted` branch (line 687) calls `begin` again,
  which replaces the session. Left alone; the brief's failure is `observe`'s.
- **A run that cannot get a new session keeps trying.** `Start` returns the error and the run
  stays waiting, so it retries each poll. That is the existing behavior for a run that is
  queued with no slot, and a waiting run is not busy, so it cannot hog a slot.
- **`fakeDaemon.State` becoming strict** (unknown id → `-32001` instead of a nil dereference)
  could surface a latent assumption in an existing test. Checked: no test reads the state of a
  session it did not create, and no test deletes a session.
- **`MaxJobs` is not re-checked inside `observe`.** The gone path does not create a session;
  only `Start` does, so `MaxJobs` is still the only gate on how many sessions exist.

## Decisions

**Waiting, not a failed attempt.** The brief allows either ("make it waiting (or a failed
attempt)"). I chose waiting: the run goes back to the state it had before its session was
made, and the next poll gives it a fresh session on the same step. The alternative was to
count it against `sessionTries` (2) and fail the run when they run out. A lost session is not
evidence the run's work is wrong — the work is in its commits — and the codebase already
replaces a session it cannot prompt (`begin`, line 463) and says a session that ends is
replaced (spec §5). The brief's own manual repair did exactly this, so the fix encodes what
was already done by hand rather than a new rule.

**Only `-32001` counts as gone.** Any `State` failure could have been treated as a lost
session. I chose the narrow reading, matching `homeGone` for status writes: a daemon that is
down, restarting, or slow answers with a transport error, and a session that is still on disk
will be there at the next poll. Dropping it then would throw away a session that is still
working, which is worse than the noisy log the brief is about. Test 4 pins this.

**The session id is dropped from the run.** Keeping it and letting `begin()` rediscover that
it is gone would also work, and `begin()`'s replacement path stays as the safety net for a
session that exists but cannot be prompted. I chose to clear it where the loss is noticed,
because keeping it is what makes the loop: the runner keeps asking the daemon about a session
the daemon has said it does not have, and the run stays busy while it does.

**Nothing else about the run is rolled back.** The step, worktree, `Start`, commits, PR,
history and the `Sent` counter all stay; only the session is dropped, and the new session is
told to carry on from what is committed (spec §5). The alternative was to restart the run at
its first step. A person who watched four days of a stuck run would expect their work to
survive, and the hard reset in `begin` already discards only what was never committed.

**A gone session is not a nudge, and the nudge counters are cleared.** The alternative was to
send the nudge prompt to the new session, since the run had already been asked to finish. I
chose not to: a nudge asks a session that is working to wrap up, and a new session has never
been asked — it gets the step's full prompt instead, which is what `prompt()` gives a session
new to the run. `enter` clears `Nudges` and `NudgedAt` for the same reason.

**The freed slot is used by the same poll.** `observe` could make the replacement session
itself so the run is never idle. I chose not to: `Start`/`begin` is the only place that makes
a session, and it is where `MaxJobs` is enforced — making one from `observe` would let a run
open a session outside its slot. `cmd/rho/runner.go` advances before it computes `free`, so
the run whose session was lost and the run that was queued behind it are handled in one tick.

**One log line, at the moment of the change.** The alternative was to log nothing and let
`begin()`'s existing "session … cannot be prompted again; making a new one" line carry it. I
chose a line at `observe` because that is where the run stops being busy, and the incident was
visible only as a log line: `run <home>: session <id> is gone (<daemon's message>); the run
waits for a new one`. It appears once per loss, not once per poll.
