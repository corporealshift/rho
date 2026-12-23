# Plan — resume a goal from the Android app (issue #206)

## The gap

Issue #206: "there's no way to resume a goal from the app and there should be."

Resuming a goal is relabeling its home `goal:requested`; the runner's `pickUpGoals`
(`clients/runs/goalrunner.go`) then resumes the blocked goal, and if the session's
description changed, that text becomes the new goal (docs/specs/2026-10-06-goals-design.md,
"Blocked, and resuming"). The Android client already has every piece:

- `goalLabels()` and `RunDialog(goalText = …)` in `ui/Runs.kt` — the dialog's "Resume this
  goal?" mode with the text offered for editing.
- `RhoViewModel.startGoal(sessionId, text, labels)` — sends the request, with the runner's
  empty-text rule for a session that is not a goal yet.

What is missing is a way in from a goal's own page. A goal's home opens on `GoalPage`
(`ui/GoalPage.kt`), which shows the blocked reason (`status.why`) but offers nothing to act
on. The only entries are typing `/goal` in the home's chat, or Chat → menu → an item labelled
just "Run" — neither says "resume", and the goal page is where the blocked reason lives.

## The change (Android client only)

1. **`ui/Runs.kt`** — next to `skipLabels`, add:

   ```kotlin
   /** Whether a home's labels say its goal is blocked: the only state a resume takes up. */
   fun goalBlocked(labels: List<String>): Boolean = labelStep(labels, GOAL_PREFIX, "round:") == "blocked"
   ```

2. **`ui/GoalPage.kt`** — add an `onResume: ((String) -> Unit)?` parameter and a
   `goalText: String` (the text to offer for editing). When `onResume != null`, show a
   "Resume goal" TextButton under the `status.why` block. The button opens the existing
   `RunDialog(goalText = goalText, onRun = {}, onGoal = { onResume(it) }, …)` — same pattern
   as `SkipCheck`'s confirmation, no new dialog.

3. **`MainActivity.kt`, `StatusPage`** — mirror how `onSkip` is offered (connected only):

   ```kotlin
   val onResume: ((String) -> Unit)? = if (connected && com.rho.client.ui.goalBlocked(labels)) {
       { text -> vm.startGoal(home, text, labels) }
   } else null
   ```

   Pass it, and the home's `options.description` (falling back to `parsed.status.text` when
   blank), to `GoalPage` in the `ParsedStatus.Goal` branch.

4. **`ui/Screens.kt`, `sessionMenuItems`** — a last parameter `goalBlocked: Boolean = false`;
   the `MenuItem.Run` entry reads "Resume goal" when true. At the call, pass
   `goalBlocked(view.options.labels)`. The item already opens the right dialog, so this only
   names what it does.

The runner, protocol and repository layer are untouched: the backend already resumes.

## Order

1. Plan (this file) — commit.
2. Tasks — commit.
3. Task 1: resume button on the goal page (steps 1–3 + GoalsTest case) — commit with tick.
4. Task 2: menu label (step 4 + SessionMenuTest case) — commit with tick.
5. Finish: `cd clients/android && bash gradlew.sh :app:testDebugUnitTest`, then repo-root
   `gofmt -l .`, `go build ./...`, `go vet ./...`, `go test ./...` as CI runs them.

## Behaviors the tests must show

- `goalBlocked` is true for `["goal:blocked", "goal:round:3"]` and `["goal:round:3", "goal:blocked"]`
  (label order does not matter); false for `goal:runs`, `goal:requested`, `goal:done`,
  `run:failed`, and an empty list.
- The session menu of a blocked goal says "Resume goal", and its item is still
  `MenuItem.Run`; other menus are unchanged (existing tests keep passing).
- The `RunDialog` resume mode and `startGoal` wire calls are already covered
  (`RunsTest.kt`, `GoalsTest.kt`); no duplicates.

## How it is checked

CI (`.github/workflows`) has no Android job; it runs the Go gate. The Android check is
`bash gradlew.sh :app:testDebugUnitTest` under `clients/android` (the toolchain under
`~/android-toolchain` exists and tests pass on this box; `--offline` works). The Go gate is
run unchanged at the end.

## Risks

- **Low.** Everything new is client-side UI over an existing backend contract; the only new
  logic is `goalBlocked`, a one-line predicate mirroring `skipLabels`' step extraction.
- The button disappears once tapped because the labels become `goal:requested`, which
  `goalBlocked` does not match — same self-hiding behavior as the skip button.
- If the daemon is disconnected, no resume is offered — as with skip today; a label set
  offline would be one nobody reads.

## Decisions

- **Resume is offered only while the goal is blocked.** The alternative — always offering it
  on a goal's page — is wrong for a running or done goal: the runner ignores the request
  (it just relabels, or logs "already done"), so a button that appears to do nothing would
  be worse than none. The labels are the app's source of truth for the step, and the page
  refreshes from them.
- **It opens the editable dialog, not a one-tap resume.** The spec is explicit that the edit
  is how the owner adds guidance ("the same action offers the current text for editing"),
  and `RunDialog` already implements exactly this mode. A bare "Resume" button would strand
  the owner with no way to say what to do differently.
- **It is offered only while connected**, like skip: starting a goal offline would set a
  label no runner reads, and today's flows say "not connected" through the error channel,
  which the goal page does not show.
- **A failed resume shows no message on the goal page.** The goal page has no error surface
  (skip is the same today); the error goes to `_error`, visible in chat. Adding one here is
  beyond the issue.
- **The transcript menu item is renamed, not duplicated.** A blocked goal's home can be
  opened to chat, where the menu's "Run" item already opens the resume dialog; labelling it
  "Resume goal" there makes the same path findable from the second entry point, and the item
  is one for every session, so a new item would clutter non-goal menus.