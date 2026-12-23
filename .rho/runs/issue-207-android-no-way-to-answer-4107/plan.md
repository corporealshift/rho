# Issue 207 — Android: no way to answer questions

## What is broken

The question popup ("The agent is asking") shows, but answering it can do
nothing, and the phone gives no sign of why:

- `RhoViewModel.answerQuestion` starts with `val c = client ?: return`. With
  no connection — Android froze the app, the socket died unnoticed, the loop
  is in its backoff — tapping a choice or Send silently drops the answer. The
  dialog is deliberately not dismissible, so the popup just sits there while
  every tap does nothing. That is exactly "the answer question pop up doesn't
  work".
- If the socket is dead but not yet noticed, `c.respond` throws inside
  `runCatching`, which swallows it — and the question is removed from `_asks
  anyway, so the popup closes with the answer lost.
- When the daemon re-sends a still-open question on reconnect (same
  `request_id`), the popup asks the person again even though they already
  answered.

This is the identical failure that commit 305e328 fixed for permission
prompts ("keep a permission answer until a connection takes it"): answers go
through `PermissionAnswers` — recorded before sending, kept unsent until a
connection takes them, re-sent automatically when the daemon asks again — and
`sendAnswers` runs first on every reconnect. Questions never got that
treatment.

The daemon side needs no change and no protocol change: it re-sends open
questions with the same `request_id` on subscribe (spec 7.18), and takes an
answer by that id from any connection.

(While tracing this I confirmed two daemon gaps that are *not* this issue and
are left alone: a question that timed out is never re-sent to a phone that
wakes later — that shows as no popup, not a broken one — and spec 7.18's
"blocked"/late-answer resume is not implemented. Both are separate work.)

## The fix

Generalize the permission-answer store to carry any reply, and route question
answers through it the same way:

1. **`PermissionAnswers` → `PromptAnswers`** (`ui/PermissionAnswers.kt`):
   the stored answer becomes `reply: JsonElement` instead of
   `approve: Boolean`, so one store holds both kinds. Permissions record
   `permissionReply(approve)`; questions record `askReply(answer)`. The
   `unsent` flow, `record`/`pending`/`sent`/`answerFor` semantics are
   unchanged.

2. **`RhoViewModel`**:
   - one `promptAnswers` store replaces `permissionAnswers`;
     `unsentPermissionAnswers` is renamed `unsentPromptAnswers` (request ids
     are unique per request, so the permission sheet's membership check is
     unaffected).
   - `answerQuestion`: record the reply first; with no client, `loop.nudge()`
     and keep the popup up (it shows it is waiting); with a client, run
     `sendAnswers(c)`. The question leaves `_asks` only when the answer has
     actually gone out.
   - `sendAnswers`: respond with the stored reply; on success mark it sent,
     close the matching permission prompt if any, and remove the matching
     question from `_asks` if any.
   - `pump`, on `Incoming.Ask`: if the store already holds an answer for the
     `request_id`, re-send it under the new rpc id instead of showing the
     popup again — the daemon's re-ask answered automatically, mirroring the
     permission path.

3. **`AskSheet`** (`ui/Ask.kt`): a `waiting` flag, like `PermissionSheet`'s.
   While the answer is unsent the choices and Send are disabled and the sheet
   says so with the existing `WAITING_NOTE` ("Not connected. Your answer will
   be sent when rho reconnects.") instead of looking ignored. `MainActivity`
   passes `waiting = req.requestId in unsentPromptAnswers`.

## Files

- `clients/android/app/src/main/java/com/rho/client/ui/PermissionAnswers.kt`
  → renamed `PromptAnswers.kt`, reply payload.
- `clients/android/app/src/main/java/com/rho/client/ui/RhoViewModel.kt`
  — store, answerQuestion, sendAnswers, pump.
- `clients/android/app/src/main/java/com/rho/client/ui/Ask.kt` — waiting state.
- `clients/android/app/src/main/java/com/rho/client/MainActivity.kt` — wire.
- Tests: `PermissionAnswersTest.kt` → `PromptAnswersTest.kt` (updated for the
  payload, plus a text-answer case); new `AskSheetTest.kt` (Robolectric, like
  `PermissionSheetTest`).

## Order

1. PromptAnswers + its tests (no behavior change yet; permission flow keeps
   working through the renamed store).
2. ViewModel wiring (record-before-send, nudge, auto-answer, close-on-success).
3. AskSheet waiting state + MainActivity + AskSheetTest.
4. Full gate: Go gate (CI has no Android job) plus Android unit tests.

## Behaviors the tests must show

- `PromptAnswers`: an answer stays unsent until a connection takes it; a
  prompt asked again gets the answer already given, under its new id; an
  answer nobody gave is shown, not answered; only the most recent N are kept
  (existing tests, payload-adjusted); a text answer is kept as given.
- `AskSheet` (Robolectric): tapping a choice answers; typing and Send answers
  with the typed text; Send is disabled on blank input; while waiting, the
  note shows and neither a choice tap nor Send produces an answer.

## Risks

- The permission flow is refactored alongside (shared store): kept behavior-
  identical — same record/send/answerFor semantics, `permissionReply` built at
  record time — and its tests are updated in the same commit.
- `sendAnswers` now iterates both kinds; the per-kind cleanup is guarded by
  request-id membership, so a permission answer cannot close a question.
- The shared `unsent` set drives both sheets' waiting notes; ids are unique
  per request, so there is no cross-talk.
- A question answered on another client while this phone's socket is dead
  stays in `_asks` until the answer goes out or the popup's question is
  re-asked — no worse than today, and the stale-popup cleanup needs a daemon
  "request closed" signal, which is a protocol change and out of scope.

## Decisions

- **An answer given with no connection is kept, not dropped.** The popup stays
  up and says the answer will go when rho reconnects, and the answer goes on
  the next connection (auto-sent on connect, and on nudge). The alternative —
  dropping it and closing the popup — is what made this look broken; the
  permission prompt already made the opposite choice in 305e328, and people
  expect the same behavior from the same app.
- **A re-asked question is answered automatically** when this phone already
  answered it, rather than shown again. The alternative (ask the person twice)
  is what the permission path deliberately fixed; a second popup for the same
  question reads as a bug.
- **The waiting note is the permission prompt's existing wording**, reused
  verbatim, rather than new copy: one promise, one phrasing, and it has
  already been read by people who hit the permission case.
- **Timed-out questions stay out of scope.** A question the daemon gave up on
  is not re-sent by it, so there is nothing for the phone to show; surfacing
  those needs a protocol change (spec 7.18 already promises more than the
  daemon does) and is separate work. The issue's popup-then-nothing symptom is
  fully fixed without it.