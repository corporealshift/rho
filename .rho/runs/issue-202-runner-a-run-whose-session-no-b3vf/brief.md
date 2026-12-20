runner: a run whose session no longer exists retries forever and holds the job slot

## What happened
Run `01M8QG5FMZNJ80Q81N24KBHEFZ` (mealemon #6) was in its `work` step, prompted, on session `01M8QG5MBJVHY7RVV5G098R7ZH`. On 2026-12-01 the daemon and runner were restarted, and the daemon no longer had that session. From then until 2026-12-05 the runner logged this line on every poll, about 1,060 times:

```
runner: run 01M8QG5FMZNJ80Q81N24KBHEFZ: 01M8QG5MBJVHY7RVV5G098R7ZH (-32001)
```

The run never failed or moved on, and it counted as busy, so with `max_jobs: 1` it held the only slot:
- mealemon #7's run sat waiting from 2026-12-03.
- A comment on corporealshift/liftoff#95 asking for a review wasn't picked up.

It was cleared by hand: stop the runner, drop `start`/`prompted`/`stopped`/`nudged_at`/`nudges` from the run file and set `"waiting": true` (what `enter()` does), then start the runner again. `begin()` then saw the dead session and made a new one.

## Where
- `clients/runs/runner.go` `observe()`: the `d.State(ctx, r.Session)` error is returned as is, so `advance()` returns and the next poll does the same thing again. A `-32001` (`protocol.CodeSessionNotFound`) never changes.
- `Busy()` counts the run (session step, not waiting), so its slot is never given back.
- `begin()` already handles a session that can't be prompted ("cannot be prompted again … making a new one"). `observe()` has nothing equivalent.

## Expected
When the run's session is not found, the runner should either:
- put the run back to wait for a slot, as `enter()` does for its step, so `begin()` makes a new session from the last commit; or
- count it as a failed attempt of the step (the way an ended session is in `observe()`), so the retry and fail limits apply.

Either way it should log the reason once, not on every poll. Other errors from `State`, like the network or a daemon restart in progress, should keep retrying as now.

## Test
Add a fake daemon whose `State` returns `&goclient.RPCError{Code: protocol.CodeSessionNotFound}` for a prompted run at a session step. Then check that one or two `advance` calls make it waiting (or a failed attempt), and that `Busy()` drops to 0.

🤖 Generated with [Claude Code](https://claude.com/claude-code)

(From issue corporealshift/rho#202: https://github.com/corporealshift/rho/issues/202)
