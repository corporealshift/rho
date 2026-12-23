# Plan — issue 205: create a new session from the TUI's sessions screen

## The problem

The TUI's session picker (opened with `s`) can list, attach, archive and
restore sessions, but it has no way to *create* one. The reporter can get
back into other sessions but must close and re-run `rho` to start fresh.
The daemon already offers everything needed: `rho.session.create
{workspace}` (protocol/spec.md 7.3) returns a `session_id`, and the TUI's
connection goroutine already supports switching sessions mid-connection
(`actAttach`/`actRestore` return a session id from `perform`, which ends
the connection and makes `connectLoop` reconnect to the new one — issue 102
fixed exactly this path for idle sessions).

So this is a client-side change confined to `clients/go-tui/`: no protocol,
schema or vector changes.

## The change

1. **The model learns the session's workspace.** `SessionData` (the first
   event of every log, required by the validator) carries `Workspace`, and
   the model already parses that event for `ContextWindow`, `Parent` and
   `Labels`. Add a `workspace` field, set it there, and clear it in
   `reset` alongside the others.

2. **A `n` key in the picker starts a new session.** In `onPickerKey`,
   `n` (only when not viewing the archive) closes the picker and emits a
   new `actNew` action carrying the model's workspace. Add `actNew` and an
   `action.workspace` field in commands.go. The picker's help line gains
   `n new`, and the empty-list message points at `n` instead of only
   `rho run`.

3. **`perform` creates and switches.** The `actNew` case calls
   `rho.session.create` with the action's workspace (falling back to the
   process working directory when the model never saw one — the same
   default `rho` uses at launch, and it keeps `Update` pure). On success it
   returns the id, which is the existing "switch session" signal: `attach`
   ends, `connectLoop` reconnects and replays the new session's events. On
   failure the existing `errMsg` path reports it.

4. **`connectLoop` announces the switch, and the view attaches.** Once
   `attach` returns, the old stream has ended, so `connectLoop` sends a new
   `switchedMsg{sessionID}` into the program before reconnecting — no event
   of the old session can land in the new transcript afterwards. `Update`
   resets the model to the new session id (clearing the old transcript,
   cursor and options — `reset` already does all of that in one operation)
   and notes `now in session <short id>`. Attach and restore reset on the
   keypress, so for them the message is a no-op when the id matches.

## Files to change, in order

- `clients/go-tui/model.go` — `workspace` field; set from `SessionData`;
  cleared in `reset`.
- `clients/go-tui/commands.go` — `actNew` kind; `workspace` on `action`.
- `clients/go-tui/update.go` — `switchedMsg` type and case; `n` in
  `onPickerKey`.
- `clients/go-tui/tui.go` — `actNew` case in `perform`; `switchedMsg` sent
  from `connectLoop` once `attach` returns.
- `clients/go-tui/view.go` — picker help line and empty-list message.
- Tests: `clients/go-tui/drive_test.go` (picker unit tests),
  `clients/go-tui/tui_test.go` (real-daemon test next to
  `TestAttachingLeavesAnIdleSession`).

## Behaviors the tests must show

- With a workspace known, `n` in the picker emits `actNew` carrying that
  workspace and closes the picker.
- `n` does nothing in the archive view.
- The picker's help line advertises the new key.
- `switchedMsg` resets the model to the new session: id changed, old
  transcript gone, cursor and workspace empty, picker closed, a note
  recorded.
- `switchedMsg` for the session already on screen is a no-op, so attach and
  restore (which reset on the keypress) keep their view.
- Against a real daemon: an `actNew` action creates a session in the given
  workspace (verifiable via `rho.session.list` from a second client), and the
  loop switches to it and reports connected again.
- The existing gate stays green: `gofmt -l .`, `go build ./...`,
  `go vet ./...`, `go test ./...`.

## Risks

- **Straggler events from the old session landing in the new transcript.**
  Sending `switchedMsg` from `connectLoop` — after `attach` returns, so the
  old stream has ended — is exactly what avoids this for a new session: no
  event of the old session can arrive after the reset. The pre-existing
  `actAttach` race (the model resets on the keypress while the old connection
  may still deliver) is unchanged and out of scope; the event cursor and the
  reconnect's fresh subscription bound it.
- **Workspace unknown.** If the session event never arrived (defensive;
  every log has one), `perform` falls back to the process working directory
  rather than failing, matching what `rho` does when it launches the TUI.
- **Key conflicts.** `n` is unused in the picker's key map (esc/s/q, arrows,
  hjkl, tab, a, r/enter, ctrl+c are taken), and the picker takes precedence
  over the transcript, so nothing else regresses.

## Decisions

- **Where the new session is created:** in the *current* session's
  workspace. The alternative was the workspace of the session under the
  cursor, or a workspace browser like the Android app's. The cursor's
  project is visible on its row, but the default cursor sits on the newest
  session, which may be a different project — creating there would be
  surprising. "A new session in my project" is what restarting `rho` does,
  and that is the behaviour the issue is missing.
- **How it is triggered:** the `n` key inside the picker, advertised in its
  help line. The alternatives were a "+ new session" pseudo-row in the list
  (complicates cursor, fold and archive arithmetic for one action) and a
  `/new` composer command (a second path the issue did not ask for; the
  issue names the sessions screen). The key matches the picker's existing
  single-letter actions (`a` archive).
- **What happens after creation:** the picker closes and the TUI attaches to
  the new session immediately, the old session keeps running on the daemon
  (switching never ends one — the package's stated contract). The
  alternative was keeping the picker open until the daemon answered; the
  attach-on-enter behaviour is the established pattern and creation is one
  fast RPC.
- **The new session's options:** none — a plain session with no parent and
  no labels. Making it a child of the current session would nest it under a
  run's home or a goal, which is the runner's business, not the user's.
- **The empty-picker message** changes from "start one with `rho run`" to
  pointing at `n`, since the screen can now do it; the sessions view's help
  line gains `n new`. The archive view's help line stays as it was: `n` is
  off there, and advertising a key that does nothing would mislead.