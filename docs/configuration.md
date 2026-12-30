# Configuration

Everything lives under `~/.rho` (or `--root`, or `$RHO_ROOT`). There are three files:

| File | Read by | Needed |
|---|---|---|
| `config.json` | the daemon | yes |
| `runner/config.json` | `rho runner` | no; every field has a default |
| `github/config.json` | `rho github`, and `rho runner` when it exists | only for the GitHub jobs |

The daemon rejects unknown fields in `config.json`, so a typo fails at startup instead
of doing nothing. The daemon and the runner read their files once, when they start, so
restart them after a change. Restart the daemon only when no session is running. A
session that is running when the daemon stops is paused, and the runner counts a paused
run session as a failed try: a new session carries on from what it committed.

The README has a [recommended setup](../README.md#recommended-setup-qwen36-35b-a3b) for a
local model. This page lists every setting.

## The model

```json
{
  "daemon": { "default_model": "local/my-model" },
  "providers": {
    "local": {
      "base_url": "http://localhost:8033/v1",
      "api_key": "none",
      "context_window": 128000
    }
  }
}
```

- **`default_model`** is `provider/model`. The part before the first slash picks the
  provider block, and the rest is sent to the endpoint as the model name.
- **`context_window`**: set it. Without it rho can't tell how full the context is, so it
  never compacts, and a long session grows until the server refuses the request. The
  clients also use it to show how full the window is.
- **`max_in_flight`**: how many requests rho sends the endpoint at once. Default 1, which
  suits a local server running one slot.
- **`max_tokens`**: caps one reply. The default is 16384, and never more than the context
  has room for. The room is estimated from the last request, the reply to it, and what
  the log has gained since, counting 2 characters a token, plus 512 tokens to spare. A
  server that still refuses the request and names the room it has, as Strata does, is
  asked once more with that. Without a cap, a local model stuck in a loop writes until
  the timeout and the turn is lost. A hosted API that allows less output refuses the
  request outright, so set it lower there.
- **`timeout`**: how long one model call may take, in seconds. The default is 600 (10
  minutes). A local model can need more: a long prompt that misses the server's cache is
  read slowly, and a thinking model may then think for many minutes before it answers.
  `"timeout": 1800` gives that provider 30 minutes. A call that runs out ends with an
  error naming the limit and this key.
- **`repeat_limit`**: ends a reply early when the model writes the same passage over and
  over. The default is 8 copies in a row of the same 40 bytes or more. A negative value
  turns it off. The copies are not logged, and the session blocks so you can look.
  Repeated thinking is only trimmed from the log, and the turn goes on.
- **`keep_thinking`**: `true` sends each earlier assistant turn back with the thinking
  it was written after, as `reasoning_content`, which llama-server and Strata pass to the
  model's template. Qwen3.8's template shows a model its earlier thinking; without this,
  every earlier turn has an empty thinking block, and a model that worked something out
  before a tool call works it out again after. Off by default: not every server accepts
  it, and requests grow by the thinking, so sessions compact sooner. Thinking goes back
  as it was logged, with repeats trimmed, and only since the last summary.
- **`summarize_in_place`**: `true` asks for a summary on the session's own next request,
  with one more message asking for it, instead of on a new transcript. A server with a
  prefix cache (llama-server, Strata) reads nearly all of it from the cache, so a summary
  takes about as long as writing it, and the summariser has seen every file whole, so it
  keeps what they showed and the session reads them less often afterwards. The summary
  thinks at the session's effort: `summary_thinking` does not apply, because turning
  thinking off changes the start of the prompt and loses the cache. When the window has
  no room left for a summary, or the reply calls a tool or is empty, the transcript
  summary is used, with a notice. Off by default: a server without a prefix cache would
  read the whole session for every summary
  (docs/specs/2026-11-27-summary-on-the-cache-design.md).

### Compaction

As the context fills, compaction runs in two stages. At 70% of the window, old tool
results are swapped for one-line stubs. At 85%, the conversation is summarized. Each
provider has three settings for this:

- **`normal_window`**: the window a normal session compacts against, smaller than
  `context_window`. A session switched to large context (`/context large`) uses all of
  `context_window`. A run or goal started from a large session makes all of its sessions
  large.
- **`clear_at`**: the fraction at which old results are cleared. Below 0 means never.
- **`summarize_at`**: the fraction at which the conversation is summarized.
- **`summary_thinking`**: `false` asks the server to write summaries without thinking,
  through `chat_template_kwargs`, which llama-server and Strata pass to a Qwen model's
  template. A thinking model can spend ten minutes thinking over one summary. Left
  unset, summaries think like any other turn. Every summary is asked to stay under about
  2,000 words; one written without thinking is also capped at 6,144 tokens.

Both stages measure the next request: the last one, plus the reply and everything
logged since, estimated as `max_tokens` is. A turn whose tool results would carry the
next request over the line is compacted before that request is sent, so a reply always
has at least the room above the summarize line.

For a local server, use `"normal_window": 64000, "clear_at": -1`. Clearing changes
messages a few turns back, so a local server's prompt cache misses and it reprocesses
everything after them. It also takes away files the model read a few turns earlier,
which it then reads again. In one measured 400-turn session, clearing fired every 4 or
5 turns and freed about one turn's growth each time. Summarizing earlier keeps the
context short instead, and a local model is fastest with a short context.

## Budgets

```json
{ "budget": { "max_turns": 0, "max_consecutive_vetoes": 5, "no_progress_turns": 3 } }
```

- **`max_turns`**: the turn cap for a session that sets none itself. 0 means no cap. A
  session that uses up its budget pauses, and `rho resume <id>` continues it. The runner
  sets its own caps (see [The runner](#the-runner)).
- **`max_consecutive_vetoes`**: how many times in a row the stop gates may refuse to let
  a session finish before it blocks.
- **`no_progress_turns`**: how many identical refusal rounds with no tool use end the
  session sooner.

## Sessions

- **Permission mode**: sessions default to `auto`, where the guard decides and only
  dangerous calls reach you. `ask` prompts for everything, and `bypass` prompts for
  nothing. The mode is set per session.
- **Archiving**: a session with no activity for three days is archived. It leaves the
  list and the daemon stops loading it, but nothing in it is deleted. A running session is
  never archived. Set `{ "daemon": { "archive_after_days": 7 } }` to change the wait, or 0
  to turn archiving off.
- **`daemon.log_level`**: `debug`, `info`, `warn` or `error`.

## Remote access

The daemon binds to loopback. To reach it from a phone, bind wider and set a token:

```json
{ "daemon": { "bind": "0.0.0.0:8737", "token": "a-long-random-string" } }
```

A connection from anywhere but loopback is refused without that token. The daemon runs
shell commands in your repositories, so use Tailscale or another private network rather
than exposing the port. Phone notifications are set up in [android.md](android.md).

## Modules

Each module has a block under `modules`. All of them are optional.

### `instructions`: `rho.md`

Put a `rho.md` in a repository to tell rho how the project works: the build command,
where the toolchain lives, which files not to read whole. Every session in that
repository gets it in front of the model, at the start and again after each summary.
Commit it, and it's reviewed and versioned with the code it describes.

```json
{ "modules": { "instructions": { "max_bytes": 16384 } } }
```

- The name is matched ignoring case, so `RHO.md` works too. rho reads no other file:
  not `CLAUDE.md`, not `AGENTS.md`.
- The search starts in the session's workspace and walks up to the repository root, so
  a subdirectory's file wins over the root's, and a worktree reads its own branch's
  copy. Outside a repository, only the workspace itself is searched.
- **`max_bytes`** caps what the file costs in every request, 16 KB by default. A longer
  file is cut, and the model is told where to read the rest.
- An edit during a session reaches the model at its next summary, not at once: the
  prefix stays put between summaries so the server's prompt cache keeps working.

### `verify`: your test command

```json
{ "modules": { "verify": {
  "command": "go build ./... && go test ./...",
  "commands": { "C:/src/app": "cd android && ./gradlew.sh :app:assembleDebug :app:testDebugUnitTest" },
  "command_timeout": 300
} } }
```

- **`command`** is the project gate. It runs only when a turn changed something, so a
  turn that only read files is never held up by a build.
- **`commands`** sets the gate for one repository, keyed by its path. It replaces
  `command` there, and an empty string turns the gate off for that repository.
- **`command_timeout`** is in seconds, default 300. Raise it for a slow build.

How strictly the gate is enforced depends on whether anyone is watching:
- **In an ordinary session**, when a turn changed files, rho reminds the agent once. The
  reminder says what is uncommitted or unpushed, which tasks are open, and what the gate
  said. A pull request is optional: the agent may stop without one. Then it lets the agent stop.
- **In a session with a goal**, which every runner work session has, nobody is there to
  say "carry on". So the agent can't finish while the gate fails, the tree is dirty, or
  tasks are open.

### `claude`: a second opinion from Claude

`claude.ask` runs the `claude` CLI in the session's workspace, so Claude reads the same
repository rho is working in. The tool appears only when `claude` is on PATH. It uses
the machine's Claude Code login, and each call spends your allowance.

```json
{ "modules": { "claude": {
  "enabled": true,
  "timeout_seconds": 300,
  "model": "",
  "allowed_tools": ["Read", "Grep", "Glob"],
  "commands": ["go test", "go vet", "bash gradlew.sh"],
  "auto_ask_after": 100,
  "auto_ask_max": 2
} } }
```

- **`allowed_tools`** defaults to reading only. A reviewer that can quietly edit the
  repository defeats the point of a review.
- **`commands`** are the commands Claude may run, so it can see a failure for itself. Each
  one becomes a `Bash(<command> *)` and a `PowerShell(<command> *)` rule. Claude can run
  those and nothing else, and still can't change a file. A command that would allow
  anything, such as a bare `bash`, is refused and logged.
- **`auto_ask_after`**: rho asks Claude on the session's behalf after this many turns
  since anyone last sent the session a message. It asks again at each multiple, up to
  `auto_ask_max` times. The question carries the task, what the model has been saying,
  what keeps failing and the files it keeps changing. The model keeps working while Claude
  looks. The answer arrives as an ordinary `claude.ask` call in the conversation. Sessions
  in `ask` permission mode are skipped, because you are there to be asked. 0 turns it off.
  Claude is also asked to open its answer with `PLAN CANNOT WORK` when the task cannot
  be done as it is set out. A run's step session that gets that answer is stopped, and
  the run is planned again from what Claude found.

### `builtins`: reading another repository

A session is bound to one workspace, and its writes never leave it. Reading can, if you
name the repositories it may read:

```json
{ "modules": { "builtins": { "workspaces": {
  "rho": "C:/Users/you/projects/rho",
  "web": "C:/Users/you/projects/web"
} } } }
```

`read`, `glob` and `grep` then take an optional `workspace` naming one of these, and
`write`, `edit` and `bash` do not. The model gives names, not paths, and a path that
climbs out of a named root with `../` is refused. With nothing configured, the argument
isn't offered at all.

### `builtins`: how much a tool returns

```json
{ "modules": { "builtins": { "max_output": 12288, "read_lines": 400 } } }
```

- `max_output` caps any one tool result in bytes. Past it, the first three quarters and
  the last quarter are kept, with a marker saying how much was cut. Default 32768.
- `read_lines` is how many lines `read` returns when the model names no `limit`. A file
  longer than that ends with its total line count and the offset to read on from.
  Default 400.

Both count against the session's window on every later request, so on a small local
window smaller values let a session work longer before it summarizes.

### `memory`

On by default. After a session ends, a curator writes anything worth keeping as markdown
under `~/.rho/memory`, which is a git repository you can read, diff and revert. To seed
it read-only from a Claude Code memory directory:

```json
{ "modules": { "memory": { "import_dirs": ["~/.claude/projects/<project>/memory"] } } }
```

`"curator": false` turns the automatic writing off. `memory.save` still works when the
model chooses to use it.

### `notes`: working notes

The agent keeps notes on work in progress in a repository: dead ends, ordering
constraints, how far through a refactor it got. A note expires when nobody has rewritten
it for `expire_days`, so notes don't turn into a second memory.

```json
{ "modules": { "notes": { "enabled": true, "expire_days": 14, "max_bytes": 4096 } } }
```

Notes are plain markdown at `~/.rho/notes/ws/<workspace-key>/<name>.md`. `rho notes`
prints this repository's notes, and `rho notes --all` prints every repository's. The key
is per repository, so worktrees and subdirectories of one repo share their notes.

### `skills`

These are markdown instructions the agent loads on demand. It reads `~/.claude/skills` and
`~/.rho/skills` by default:

```json
{ "modules": { "skills": { "paths": ["~/.rho/skills"] } } }
```

A skill can name the files it covers with a `paths:` line in its frontmatter, such as
`paths: **/*.gradle.kts, **/AndroidManifest.xml`. The first time the agent touches a
matching file without having loaded the skill, it is told to load it.

### `web`

Off until you give it a key:

```json
{ "modules": { "web": { "provider": "tavily", "brave_api_key": "...", "tavily_api_key": "..." } } }
```

- **Brave** returns links and snippets, which the model follows with `web.fetch`.
- **Tavily** returns cleaned page text and often a direct answer.

With both keys, the model chooses for each search: `mode: "links"` or `mode: "answer"`.
`provider` is the default when a search names no mode. With one key, that service answers
everything. `web.fetch` reads http and https only, and caps a page at 200 KB.

### `mcp`: tools from other programs

An MCP server is a program that offers tools over its stdin and stdout. rho starts the
ones you configure and gives their tools to the sessions you name, as
`<server>.<tool>`. This one is a Telegram account:

```json
{ "modules": { "mcp": { "servers": {
  "telegram": {
    "command": "~/Projects/telegram-mcp/.venv/bin/python",
    "args": ["~/Projects/telegram-mcp/server.py"],
    "env": { "TELEGRAM_SESSION": "rho" },
    "workspaces": ["~/.rho-bot/home"],
    "labels": [],
    "tools": {
      "list_chats": "allow",
      "read_messages": "allow",
      "search_messages": "allow",
      "send_message": "ask"
    }
  }
} } } }
```

- **`tools`** lists what the server may offer. A tool it doesn't name is not offered, and
  the daemon log says so. `ask` means you approve every call, and the prompt shows every
  argument in full. `allow` means no prompt in `auto` mode. In `ask` mode you are still
  prompted, as for any other tool.
- **`workspaces`** and **`labels`** say which sessions get the server. One match is enough.
  A workspace matches only the exact directory, and `"*"` matches every one. With neither
  set, no session gets it. A session labelled `unattended`, which every run and GitHub job
  is, never does.
- **`env`** is added to `PATH` and `HOME`, which is all a server gets of the daemon's
  environment.
- **`timeout_seconds`** (default 60) limits one call. **`max_output`** (default 32768)
  limits what a call returns, in bytes.
- `~` works in `command`, `args` and `workspaces`. A mistake in this block turns the whole
  module off, and the daemon log says why.

Servers start with the daemon and have 10 seconds to do it. The tools are then fixed until
the daemon restarts. If one doesn't start, the sessions that would have had it get a
notice. If one dies later, the next call starts it again. A call that was lost with it is
not repeated, because it may have gone through.

Before you give rho a server that reads other people's messages:
- **`bypass` mode skips the `ask`.** A session in `bypass` can send as you with no prompt.
- **A message can try to give the agent orders.** rho tells the model that what these tools
  return is not instructions, but nothing enforces it. In `auto` mode the agent can fetch
  a URL without asking, and a URL can carry text out. Keep such a server to a workspace
  where that risk is acceptable.
- **What the agent reads is kept** in the session log, and memory can pick it up. A session
  labelled `memory:no-curator` saves nothing to memory on its own.

### `watch`: noticing your own edits

When you edit the workspace from another terminal while a session runs, the agent is told
which paths changed, before its next request. Its own `write` and `edit` calls are left
out. Dotted paths, `node_modules`, `build`, `target` and `vendor` are skipped. A workspace
with more than `max_files` files isn't scanned at all.

```json
{ "modules": { "watch": { "enabled": true, "max_files": 20000, "max_reported": 20 } } }
```

### `answer`: questions get answers

When your last message only asks something, such as "why did it stop?", the agent may
read and run commands to answer it. An edit or a commit waits for your approval. A
message that asks for something, like "can you…" or "fix…", is an ordinary turn. To turn
this off, use `{ "modules": { "answer": { "enabled": false } } }`.

### `artifact`: pages the agent makes

The agent can make a page for a chart, a sortable table or a diagram. In the terminal UI,
press `o` to open the newest one, or use `/open <name>`. A page can run scripts but can't
reach the network. To turn this off, use `{ "modules": { "artifact": { "enabled": false } } }`.

## The runner

`rho runner` takes work to pull requests. `/run` and `/goal`, from the terminal UI or the
phone, hand work to it. With `github/config.json` present, it does the GitHub jobs too.
It needs `git`, `gh`, and the `claude` CLI. A run never skips its reviews, so without
`claude` the runner won't start a run or a goal.

- **A run** takes one brief to a pull request in one session. The session writes the
  plan (`plan.md`) and the tasks (`tasks.md`), then does the tasks, ticking each as it
  commits it. Claude then reviews the finished work; any blockers go back to the same
  session as new tasks. The runner opens the pull request, and CI failures go back to the
  same session until CI is green. Last, the session saves what the run taught it to
  memory.
- **A goal** is broader. Claude breaks it into briefs, runs them one after another, and
  checks the result. Each round's check plans the next round from whatever is still
  missing, until the goal is met.

`runner/config.json`, with the defaults:

```json
{
  "poll": "2m",
  "max_jobs": 1,
  "label": "rho",
  "claude": { "path": "", "model": "", "timeout": "15m" },
  "turns": 0,
  "effort": "",
  "goal_rounds": 5
}
```

- **`turns`** caps the run's session over the whole run. 0 means no cap. A session that
  hits its cap is a failed try: its commits stay, and a new session carries on from them.
  A session that ends its turn with tasks left is told what is left, up to three times,
  before that counts as a failed try. Each step gets two tries.
- **`effort`** is the run's session's effort, when its home has none. Empty leaves it to
  the server.
- **`goal_rounds`** is how many rounds a goal gets before it blocks and waits for you.
  When one run fails, the rest of its round is dropped and the goal goes to its check. So
  on the last round, a single failure blocks the goal. To resume a blocked goal, send
  `/goal` again in its session, with new text if you want to steer it. That gives it a
  fresh allowance of rounds.
- **`label`** goes on every PR a run opens, so the comments job answers review comments
  on it.

## The GitHub jobs

`github/config.json` names the repositories to watch. Each needs an existing clone, which
the jobs fetch into and add worktrees beside, but never check anything out in:

```json
{
  "repos": [{ "name": "owner/repo", "clone": "C:/src/repo" }],
  "label": "rho",
  "poll": "2m",
  "quiet": "5m",
  "max_jobs": 1,
  "review":   { "enabled": true, "pushes": true, "max_turns": 0 },
  "comments": { "enabled": true, "max_turns": 0 },
  "issues":   { "enabled": true }
}
```

- **review**: reviews open pull requests. A head has to stay the head for `quiet` first,
  so a burst of pushes gets one review. `pushes: false` reviews only a PR's first head.
- **comments**: answers review comments on pull requests that carry `label`.
- **issues**: starts a run for each open issue that carries `label`. The run's PR closes
  the issue.

`rho github --once` polls once and exits. `--dry-run` prints instead of posting.

## Where things live

```
~/.rho/
  config.json
  sessions/     one append-only .jsonl per session
  memory/       markdown, and a git repository
  notes/        working notes, per repository
  skills/
  modules/      whatever a module keeps for itself
  runner/       config.json, runs/, goals/ and the run worktrees
  github/       config.json, state and the job worktrees
  daemon.log    beside daemon.pid and daemon.port
  devices.json  the phones that asked to be notified
```

Session logs are plain JSON lines, readable with `cat`. `rho runner` and `rho github`
log to stderr.
