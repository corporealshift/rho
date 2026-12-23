# Tasks — resume a goal from the Android app

- [x] Resume a blocked goal from its page
  `goalBlocked(labels)` in `ui/Runs.kt` beside `skipLabels`; an `onResume` callback and
  editable `RunDialog` on `GoalPage`; wired in `MainActivity.StatusPage` for a blocked
  goal's home while connected. Tests: GoalsTest — `goalBlocked` true for
  `goal:blocked` with `goal:round:3` in either order, false for `goal:runs`,
  `goal:requested`, `goal:done`, `run:failed`, empty.

- [x] Name the resume in the session menu
  `sessionMenuItems` takes `goalBlocked: Boolean = false` and the `MenuItem.Run` entry
  reads "Resume goal" when true; the transcript call passes `goalBlocked(view.options.labels)`.
  Tests: SessionMenuTest — a blocked goal's menu says "Resume goal" with item `MenuItem.Run`;
  existing tests pass unchanged.

- [x] Finish: run the checks
  `bash gradlew.sh :app:testDebugUnitTest` under `clients/android`, then repo-root
  `gofmt -l .`, `go build ./...`, `go vet ./...`, `go test ./...` as CI runs them.
  No new tests; the commit fixes anything that fails.