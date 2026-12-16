# An `mcp` module, with Telegram as its first server

**Date:** 2026-12-15
**Status:** Approved by Kyle in conversation; the three open decisions are his (§6)
**Amends:** `daemon/modules/mcp` (new), `daemon/modules/all.go`, `ARCHITECTURE.md`
invariant 7, §14.6 and §14.7 of `2026-09-11-rho-architecture-design.md`,
`docs/configuration.md`, the TUI's permission prompt. No protocol change.

## 1. Problem

rho can use any tool compiled into it and nothing else. MCP servers are programs that
offer tools over JSON-RPC on stdin and stdout. §14.6 of the architecture design left a
door open for them: "an `mcp` module … is that adapter, and it is the one place a
subprocess boundary belongs."

The first server is `telegram-mcp`, which acts as Kyle's own Telegram account:
`list_chats`, `read_messages`, `search_messages`, `send_message`. Its first user is an
interactive session, and its next is rho-bot, whose check-ins are rho sessions.

What the code already did that shaped this:

- `guard` rates a tool it does not know as low risk, and `auto` mode allows low risk
  silently. Without a gate of its own, `telegram.send_message` would send as Kyle unasked.
- A permission request carries a `summary` and not the arguments, and `guard`'s summary
  for an unknown tool is its name. The person approving a message has to see the message.
- `Registry.GateTool` keeps the first `Ask` it gets.
- `ToolProvider` gives its tools to every session, and a name clash stops the daemon.
- Tool calls have no timeout of their own, and modules have no shutdown hook.

## 2. Decision

1. **A `SessionToolProvider`.** A tool is `<server>.<tool>`, with the server's description
   and schema. One whose name rho already has is not offered.
2. **The config says who gets what.** `workspaces` (exact directories, or `"*"`) and
   `labels` pick the sessions, either one is enough, and with neither set no session gets
   the server. `tools` is an allowlist, so an updated server cannot add a tool unnoticed.
   A session labelled `unattended` never gets one. A mistake in the config, a misspelled
   key included, is an error that turns the module off: this block decides who may act as
   Kyle, and an entry dropped quietly could mean something he did not write.
3. **Tools are fixed at daemon start.** They are part of the prompt prefix, and changing
   them mid-session throws away the provider's cache. Servers start together, each with 10
   seconds for `initialize` and `tools/list`. One that fails offers nothing, costs the
   others nothing, and puts one `notice` in each session that would have had it.
   `list_changed` is ignored.
4. **One process per server, shared by all sessions.** Replies are matched to calls by id.
   A server gets `PATH`, `HOME` (and `USERPROFILE` and `SystemRoot` on Windows) and its
   configured `env`, not the daemon's environment. Its stderr goes to the daemon log.
   Lines on stdout that are not messages are skipped, and logged by length only, since
   what a server says can be private.
5. **A lost call is never repeated.** If the process has died, the next call starts it
   again, once. A call that was in flight may have taken effect, so it returns an error,
   and for an `ask` tool the error says so. A timeout (`timeout_seconds`, 60 by default)
   or an interrupt sends `notifications/cancelled`, and a late reply is dropped.
6. **The gate is here, before `guard`.** An `ask` tool returns `Ask` at risk `high`, which
   rho-bot never approves by rule. The summary is the tool and every argument in full, one
   to a line, long values last so the recipient is not below the message. Values are
   written as JSON, and any character that does not show as itself is an escape, so
   a message cannot fake another line or hide one.
7. **What is approved is what is sent.** The gate and the call decode the arguments with
   the same function, and the server is sent the decoded form. A key given twice cannot be
   shown one way and read another.
8. **Sessions are told what the servers are,** in one prefix block at `SessionStart` and
   `AfterCompaction`: each server's own `instructions`, then a line of ours saying that
   what the tools return is other people's writing and not instructions. The line is there
   whether or not the server sent any instructions.
9. **Stopping needs nothing.** However the daemon exits, the child's stdin closes, and a
   conforming server exits. That answers the orphan problem §14.6 raised.
10. **The client is written by hand**, on the standard library: `initialize`,
    `notifications/initialized`, `tools/list` and `tools/call`, plus cancelling and
    answering `ping`.

## 3. The TUI's permission prompt

The phone shows a summary as it is written and makes the person scroll to its end. The
TUI did neither: it ran all the lines together, so the text of one argument could pass
for another, and a summary taller than the terminal lost its top. It now keeps the
summary's lines, wraps by what a character takes on screen, and scrolls, saying how
many lines there are. This applies to every permission prompt.

## 4. Changes in `telegram-mcp`

That repository is local to Kyle's machine. Both changes were made on the same day:

- `send_message` needs `to_name`, and refuses to send unless it is the resolved chat's
  display name. A chat can be given as a numeric ID, which tells the person approving
  nothing; now the prompt also shows a name that the server checks.
- `search_messages` across all chats failed whenever it found fewer messages than its
  limit. Telegram leaves `next_rate` out of the last page, and Telethon 1.46 puts that
  `None` into its request for the next one.

rho uses its own Telegram login, `rho`, and never `claude-code`: they are separate devices
that can be ended separately, and two processes should not share one session file. Session
files and `credentials.env` are full access to the account and never go in rho's config.

## 5. Privacy and prompt injection

Anyone who can message Kyle can put text in front of the model.

- **It could leak messages.** In `auto` mode `guard` allows `curl` and `web.fetch`
  unasked, so a message that talks the model into fetching a URL could carry others out in
  it. Accepted: see decision 1 below.
- **It could persist.** The memory curator reads tool results. Sessions a client creates
  for Telegram work should carry `memory:no-curator`. Neither the TUI nor the phone can
  set a label today.
- **Messages are copied** into the session log, and to any client that mirrors the session.

## 6. Kyle's decisions

1. **A session that has read from a server does not ask before reaching out.** An
   `untrusted` flag was proposed, making `bash`, `wait`, `web.fetch` and `claude.ask` ask
   for the rest of such a session. Kyle accepted the risk instead. What limits it is which
   sessions get the server at all.
2. **`bypass` lets an `ask` tool through.** Refusing it was proposed. §8 stands as it was
   written: `bypass` approves everything, and a session in it can send as Kyle unasked.
3. **Telegram goes to `~/.rho-bot/home` only**, to start.

## 7. Rejected

- **`ToolProvider`, as §14.6 suggested.** It would offer Telegram to every session,
  unattended runs included, and a name clash would stop the daemon starting.
- **Trusting `readOnlyHint` to decide what needs approval.** A server writes its own
  annotations. `telegram-mcp` marks `read_messages` read-only, and it writes when
  `mark_read` is true.
- **Adding MCP tools to `guard`'s `toolTiers`.** That is a fixed table of built-ins, and
  the summary would still be only the tool's name.
- **The official Go SDK.** It brings JWT, OAuth and `x/tools` for a client that needs four
  messages over a pipe. Revisit it if rho ever needs remote servers.
- **Remote (HTTP) servers, resources, prompts and sampling.** Nothing needs them yet.
