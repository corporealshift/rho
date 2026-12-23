# Tasks — issue 207

- [x] Generalize the answer store to PromptAnswers
  Rename `ui/PermissionAnswers.kt` to `PromptAnswers.kt`; the stored answer
  carries `reply: JsonElement` instead of `approve: Boolean`, so permission
  and question answers share one store. Update `PermissionAnswersTest.kt` →
  `PromptAnswersTest.kt`: existing five behaviors payload-adjusted (unsent
  until taken, re-ask answered under the new id, unknown prompt shown, deny
  remembered as deny, bounded memory) plus a text answer kept as given.
  No caller changes beyond the rename yet — RhoViewModel builds
  `permissionReply(approve)` at record time.

- [ ] Route question answers through the store in RhoViewModel
  One `promptAnswers` store; `unsentPermissionAnswers` renamed
  `unsentPromptAnswers`. `answerQuestion` records the reply first, nudges the
  loop and keeps the popup when there is no client, and otherwise runs
  `sendAnswers`. `sendAnswers` responds with the stored reply and only on
  success marks it sent, closes the matching permission prompt, and removes
  the matching question from `_asks`. `pump`'s `Incoming.Ask` re-sends a
  stored answer instead of re-showing the popup. Covered by the store tests
  and by the wiring staying behavior-identical for permissions (existing
  suite green).

- [ ] Show a question's answer waiting, and test the sheet
  `AskSheet` takes `waiting`: choices and Send disabled, `WAITING_NOTE`
  shown. `MainActivity` passes `waiting = req.requestId in
  unsentPromptAnswers`. New `AskSheetTest.kt` (Robolectric, modelled on
  `PermissionSheetTest`): tapping a choice answers, typing and Send answers
  with the typed text, Send disabled on blank input, and while waiting the
  note shows and no choice tap or Send answers.

- [ ] Finish: the full gate
  `go build ./... && go vet ./... && go test ./... && gofmt -l .` (CI has no
  Android job) plus `clients/android` unit tests offline; fix and commit
  anything that fails.