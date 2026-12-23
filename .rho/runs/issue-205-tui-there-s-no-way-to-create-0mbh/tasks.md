# Tasks — issue 205: create a new session from the TUI's sessions screen

- [x] The picker's `n` key starts a new session in the current workspace
  Adds the `workspace` field to the model (set from `SessionData`, cleared in
  `reset`), the `actNew` action kind and `action.workspace`, the `n` case in
  `onPickerKey` (inactive in the archive view), and the picker help line and
  empty-list message. Tests: `TestPickerNewSessionActionCarriesTheWorkspace`
  (n emits actNew with the session's workspace and closes the picker),
  `TestPickerNewSessionIsOffInTheArchive` (n does nothing there),
  `TestPickerHelpAdvertisesTheNewKey` (help line lists it).

- [x] Creating from the picker reaches the daemon and attaches to the result
  The `actNew` case in `perform` (rho.session.create in the action's
  workspace, fallback to the working directory, return the id to switch), and
  `connectLoop` sends `switchedMsg` once `attach` returns; its `Update` case
  resets the model to the new session and notes it. Tests:
  `TestSwitchedMsgAttachesTheNewSession` (model resets to the new id, old
  transcript gone, picker closed, note recorded),
  `TestSwitchedMsgToTheCurrentSessionKeepsTheView` (a switchedMsg for the
  current session is a no-op),
  `TestNewSessionReachesTheDaemon` (real daemon: actNew creates a session in
  the workspace, the loop switches to it and connects).