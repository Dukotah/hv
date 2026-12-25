# hv agent API — driving agents from a script or another agent

`hv` runs coding agents in daemon-owned panes. This document is the contract
for driving them **without a terminal**: from a shell script, a CI job, or an
orchestrating AI agent that supervises a fleet of other agents.

| Command | What it does |
| --- | --- |
| `hv status [-json] [name\|id...]` | state of every agent, or of the named ones |
| `hv peek <name\|id> [-lines N] [-scrollback N] [-json] [-ansi]` | what is on an agent's screen right now |
| `hv peek <name\|id> -grep <pattern> [-regex] [-scrollback N] [-json]` | the lines of an agent's screen and history that match |
| `hv send <name\|id> [-no-submit] [-force] [-confirm D] [-json] [--] <text...>` | type into an agent and submit (`-` reads stdin) |
| `hv send -option <label> <name\|id>` | answer the menu on an agent's screen by naming an option |
| `hv send -queue <name\|id> <text...>` | hold the text until the agent is at rest, then deliver it once |
| `hv queue [-json] [name\|id...]`, `hv queue cancel <name\|id> <id\|all>` | list held messages and what became of them; take one back |
| `hv wait [name\|id...] [-for C] [-timeout D] [-edge] [-settle D] [-interval D] [-json]` | sleep until an agent reaches a state |
| `hv mcp` | all of the above as an MCP server on stdio |

The same code (`internal/agentapi`) answers the CLI and the MCP server, so
they never disagree about an agent's state or about when typing is safe.

## Agents, names and state

An **agent** is a daemon-owned session — anything started with `hv new`,
`hv open`, `n` in the Console, or `start_agent` — addressed by its **id** or its
**name**, as `hv ls` shows them. A unique prefix of either also works. A name
two sessions share (two agents started in the same directory get the same
name) is refused as ambiguous: use the id. The agent is the session's *first*
pane; splits added later are ignored.

The process-keyed ids `hv -json` prints for an agent (`pid:41822`, or
`pid:41822@lq2x9k0` once its start time is known — the qualifier keeps a reused
pid from inheriting an identity) work as references too: they name the session
whose agent pane is that **running** process. A pane that has exited is never
matched by pid, since its number may already belong to another process.

Sessions that `hv` does not own (a `claude` running in another terminal) are
listed by `hv -json` but are not agents here: there is no screen to read and
no input path to type into.

**State** is read the way `hv -json` reads it: the pane's screen is classified
by the [tuios.dev/harness](https://tuios.dev) manifest that identifies the
pane's command (Claude Code, Codex, Gemini CLI and ~20 more are bundled), and a
report from Claude Code's own hook (`hv hooks install`) wins when there is one.

| `state` | `bucket` | Meaning |
| --- | --- | --- |
| `working` | `working` | busy; leave it alone |
| `needs_input` | `waiting` | stopped on a question or permission prompt — waiting on you |
| `limit_reached` | `waiting` | stopped on a usage limit |
| `idle` | `finished` | finished its turn; at its prompt, ready for a task |
| `done` | `finished` | finished (a manifest's own "done" reading) |
| `exited` | `exited` | the pane's process ended; its last screen can still be peeked |
| `gone` | `exited` | (`wait` only) the session was killed or closed while being watched |
| `unknown` | `unknown` | no rule could read the screen (see `why`) |

A command no bundled manifest identifies has state `unknown`. Put a manifest
for it in a directory and point `$HV_HARNESS_DIR` (a path list) at it; the
format is tuios.dev/harness's, and `internal/agentapi/agentapitest` has a
small complete example.

## Exit codes

Shared by `status`, `peek`, `send` and `wait`:

| Code | Meaning |
| --- | --- |
| `0` | success; for `wait`, the condition held |
| `1` | any other failure: the daemon unreachable for a reason other than "not running", a write that failed part-way |
| `2` | usage: bad flags, missing arguments, empty or unsafe text, unknown condition |
| `3` | no such agent, an ambiguous name, or no daemon running when an agent was named |
| `4` | `send` refused: the agent is not in a state where typing is safe; **nothing was typed** |
| `5` | `wait` timed out |

Errors go to stderr as one `hv: ...` line. Nothing here ever starts a daemon:
`hv status` with no daemon prints `no hv daemon running` (and
`{"schema":1,"daemon":false,"agents":[]}` with `-json`) and exits 0.

## JSON

Every document has `"schema": 1`. The schema number changes only when a field is
removed or changes meaning; new fields may appear at any time, so ignore fields
you do not know.

### Agent

Embedded in every other document.

```json
{
  "id": "s-3f9a1c",
  "name": "api",
  "paneId": "p-1",
  "pid": 41822,
  "cwd": "/home/me/src/api",
  "command": ["claude"],
  "harness": "claude-code",
  "state": "needs_input",
  "bucket": "waiting",
  "why": "harness claude-code rule 0 reports needs_input (approval): ... — on screen: Do you want to proceed?",
  "source": "screen",
  "exited": false,
  "attached": 0,
  "createdAt": "2026-12-08T10:41:07Z"
}
```

`harness` is `""` when no manifest identified the command. `source` is where the
state came from: `screen`, `hook`, `exit` or `none`. `exitCode` appears only once
`exited` is true (`-1` when unknown or signalled): `0` means the agent
**finished**, anything else that it **failed**, and `why` says which first —
`finished: exit 0`, `failed: exit 3`, `failed: signal: killed`. `exitReason`
carries the platform's own words when it ended badly (`signal: killed`; on
Windows a crash status is spelled out, e.g.
`exit status 0xC000013A (STATUS_CONTROL_C_EXIT: …)`). `pid` is omitted when unknown.
`lastChange` (RFC 3339) and `sinceSeconds` say when the agent entered its
current state and how long ago, when something knows: a hook's event time, the
moment the process ended, or — in `hv wait` — the poll that saw the change.
Both are absent when nothing does. `queued` is how many messages
`hv send -queue` holds for the agent (absent when none).
`worktree` appears only when the agent works in a git worktree hv made
(`hv new -worktree`, `start_agent` with `worktree`):

```json
"worktree": { "name": "api", "branch": "hv/api", "path": "/home/me/src/app/.hv/worktrees/api",
              "repo": "/home/me/src/app", "by": "user", "created": "2026-12-24T10:00:00Z" }
```

`branch` is what is checked out there now (`""` when HEAD is detached); `by` is
`user` or `overseer`.

### `hv status -json`

```json
{ "schema": 1, "daemon": true, "agents": [ Agent, ... ] }
```

Agents are ordered by name, then id. Without names, when a daemon is running,
the response also includes an optional `keepAwake` object read from the live
`hv keep-awake` state file in the cache directory (or `off` when no
`hv keep-awake` process is running):

```json
{ "mode": "off", "held": false, "wanted": false, "degraded": false, "line": "keep-awake: off" }
```

`wanted` describes policy and `held` reports the actual hold. If `wanted` is
true and `held` is false, the machine can still sleep. `degraded` signals a
platform limitation. Use `line` for display. The field is absent for named
queries and when no daemon is running.

### `hv peek -json`

```json
{
  "schema": 1,
  "agent": Agent,
  "cols": 120, "rows": 40,
  "cursor": { "x": 2, "y": 31, "visible": true },
  "altScreen": true,
  "scrollback": ["older line", "..."],
  "lines": ["visible row 0", "visible row 1", "..."],
  "prompt": {
    "kind": "approval",
    "text": "Do you want to proceed?",
    "options": [ { "number": 1, "label": "Yes", "selected": true }, { "number": 2, "label": "No" } ],
    "reason": "harness claude-code screen rule 0 reports needs_input ..."
  },
  "ansi": ["\u001b[0;1mstyled\u001b[0m row", "..."]
}
```

`lines` is the visible screen, top first, trailing blank rows removed.
`scrollback` is present only with `-scrollback N`; `ansi` only with `-ansi`;
`prompt` only when the agent is blocked and its manifest read the prompt.
`-lines N` keeps the last N lines of scrollback-plus-screen. Text output prints
`scrollback` then `lines`, one per line (or the `ansi` rows with `-ansi`).

`-grep <pattern>` searches the screen and the history above it — `-scrollback N`
lines of it, or 10,000 when `-scrollback` is not given — and text output prints
each matching line once, oldest first, as grep does. The pattern is literal
text unless `-regex` (Go RE2 syntax), and the case is smart: a pattern with no
capital letter matches either case, one with any capital matches exactly. A word
the terminal soft-wrapped is found across the wrap when the backend records
wraps, and a wide (CJK, emoji) character counts as two columns. The alternate
screen is never searched. `-lines` does not narrow the search; `-grep` with
`-ansi` is a usage error, as is a pattern that does not compile. Nothing
matching is not an error: the exit code is `0` and nothing is printed. With
`-json` the screen object carries:

```json
"grep": {
  "pattern": "error", "regex": false, "searched": 2040,
  "matches": [ { "line": -12, "col": 4, "endLine": -12, "endCol": 9, "text": "an error here" } ],
  "capped": false
}
```

`line` counts from the top row of the visible screen: `0` is that row and
negative numbers are history (`-1` is the line just above the screen), so a
number names the same line however much history was read. `col`/`endCol` are
cells, `endCol` exclusive; `endLine` is past `line` only for a match across a
soft wrap; `text` is the whole line the match starts on. A search stops at 1,000
matches and says `"capped": true`.

### `hv send -json`

```json
{
  "schema": 1,
  "agent": Agent,
  "sent": true,
  "submitted": true,
  "bytes": 42,
  "forced": false,
  "rest": "harness claude-code screen rule 4 reports idle with an empty input box",
  "stateAfter": "working",
  "confirmed": true
}
```

A message held by `-queue` carries `"queued": true`, `"queueId"` (for
`hv queue cancel`) and `"pending"` (how many are held now, this one included),
with `"sent": false`.

`agent` is the agent as read just **before** typing. A forced option number
that answered a menu (below) carries `"answered": true` and `"keys"`, the keys
pressed, instead of a paste. `stateAfter`/`confirmed`
report the `-confirm` window (below).

### `hv wait -json`

```json
{
  "schema": 1,
  "condition": "stopped",
  "matched": true,
  "timedOut": false,
  "agent": Agent,
  "previous": "working",
  "elapsedMs": 48210,
  "agents": [ Agent, ... ]
}
```

`agent` is the one that matched (first by name if several matched at once);
`previous` is its state before it matched (`""` on the first look). `agents` is
every watched agent as last seen. On a timeout the document is still printed,
with `timedOut: true` and no `agent`, and the exit code is `5`.

## `hv send` — safe typing

`hv send api "fix the failing test in parser_test.go"` types the text into the
agent's input box as **one paste**, then presses the agent's submit key once.

- **It only types into an agent at rest**: idle at an *empty* prompt, by the
  agent's own manifest. Typing into a working agent interrupts it; typing into
  a permission prompt can approve something nobody read; typing into a
  half-written draft mangles it. A suggested prompt the agent draws faint in
  an empty box (Claude Code's `❯ commit this` after a turn) is not a draft.
  Under `NO_COLOR` nothing is faint, so on a screen with no styling at all hv
  blanks the agent's known empty-box placeholder (Claude Code's
  `❯ Try "…"`) instead; any other text in the box is still a draft.
  Anything else is refused with exit `4` and nothing is typed. `-force`
  overrides this — use it only after `hv peek`, when you know what the
  keystrokes will do.
- **Hooks decide when the turn ended.** With `hv hooks install`, the state
  Claude Code's own hook reported (a `Stop`, a prompt submitted) decides
  whether the agent is at rest, as it does in `hv status`; the screen is the
  fallback. The screen is still read for an unsent draft in the input box, and
  a menu or form on the screen keeps the agent from rest whatever the hook last
  said; a hook's `needs_input` (Claude Code's idle reminder is one) leaves the
  decision to the screen. `rest` names which source decided.
- **Answering a menu.** `hv send -force api 1`, on an agent whose screen shows
  a numbered menu hv can read (`hv peek` lists its `prompt.options`), presses
  that option's key — the one the agent's manifest names — and nothing else:
  no paste, no Enter. A menu does not read a paste as a key press, so pasting
  "1" would leave the question open and queue "1" as the agent's next prompt.
  A number the menu does not offer is refused with exit `4`.
- **Answering a menu by label.** `hv send -option "Yes, I trust this folder" api`
  answers the menu on the screen with the option of exactly that label (case
  aside; never a prefix). It is the way through a menu whose options carry no
  numbers, such as Claude Code's folder-trust dialog, where the cursor starts
  on "No, exit". hv moves the cursor with the arrow keys, reads the screen again,
  and presses Enter only once it sees the cursor on the named option; if it does
  not see that within 2 s it exits `1` without pressing Enter. On a numbered
  menu it presses the option's key, as above. An option the menu does not list,
  or an agent not on a menu, is refused with exit `4` and nothing is typed.
  Trusting a folder lets the agent run code from it; hv never picks an option
  the caller did not name. The label depends on where the agent runs: in a
  plain folder Claude Code says "Yes, I trust this folder"; in a git repository,
  including a worktree made by `hv new -worktree`, it says "Yes, I trust this
  repository". `hv peek` shows the labels on the screen, and a refused label is
  answered with the ones the menu has.
- **The paste gate always holds**, `-force` or not: multi-line text is sent as a
  bracketed paste, and is refused if the program in the pane has not enabled
  bracketed paste (each line would otherwise submit separately), or if the
  agent's manifest forbids pasting.
- **Text** may span lines. Other control characters (escape, etc.) are refused
  with exit `2`; CRLF becomes LF and trailing whitespace is dropped. `-` reads
  the text from stdin (up to 1 MiB); `--` ends flags so text may start with `-`.
- **At most once.** `hv send` never retries. Exit `1` with "may have reached the
  agent" means the write failed part-way: check with `hv peek` before resending.
- **`-confirm D`** (default `3s`): after submitting, wait up to D to see the agent
  start working, and report it in `stateAfter`. This is what makes a following
  `hv wait -for idle` mean "the end of *this* task" rather than returning at
  once because the agent had not started yet. `-confirm 0` skips it.
- `-no-submit` pastes without pressing submit.

## `hv send -queue` and `hv queue` — hold a message until the agent is at rest

`hv send -queue api "now open a PR"` returns at once. If `api` is at rest and
nothing is already held for it, the text is sent now, as above. Otherwise it is
**held**, and the daemon types it — as one paste and one submit — the first
time it reads the agent at rest with an empty input box (it looks every 2 s).
Messages for one agent go in the order they were queued, one per rest: each
delivery starts a turn, and the next waits for that turn to end.

- **At most once.** A message is marked as being delivered on disk before a
  byte is typed, and is never retried. If hv stops in the middle, it is written
  off as `abandoned` rather than sent a second time.
- **Never silently dropped.** A message whose agent exits, or whose session
  closes, is settled `undelivered`. `hv queue` lists what is held and what
  became of the last few (`delivered`, `cancelled`, `undelivered`,
  `abandoned`, `failed`), and `hv status <agent>` says how many are held.
- **The same gates.** A held message is typed only when `hv send` would type it
  without `-force`. The paste gate is checked when the message is queued (a
  multi-line message for a pane without bracketed paste is refused, exit `4`)
  and again before delivery, when a refusal leaves it held.
  `-queue` cannot be combined with `-force` or `-no-submit`.
- **Keyed to the agent's process**, not only its session id: ids are reused
  after a daemon restart, and a message is never delivered to a different
  agent that got the same id.
- `hv queue cancel <agent> <id>` takes a held message back (`all` for every
  one); exit `3` if it is not held (already delivered, or never queued). One
  already being typed cannot be cancelled.
- Queues are files in hv's cache directory (`queue/`, or `queue-<name>` under
  `HV_INSTANCE`), so they survive the CLI process, but only the daemon
  delivers.

`hv queue -json`:

```json
{
  "schema": 1,
  "queues": [
    {
      "agent": Agent,
      "key": "s1-41822",
      "pending": [ { "id": "a3b81737035f725d", "text": "now open a PR", "queued_at": "2026-12-24T15:38:14Z" } ],
      "history": [ { "item": { "id": "…", "text": "…", "queued_at": "…" }, "at": "…", "outcome": "delivered", "detail": "…" } ]
    }
  ]
}
```

`agent` is absent for a session that no longer exists; `claimed` appears while
a message is being typed.

## `hv wait` — sleep instead of polling

`hv wait` blocks until one watched agent satisfies the condition, prints
`NAME<TAB>STATE<TAB>WHY`, and exits `0`.

| `-for` | Matches states |
| --- | --- |
| `stopped` (default) | `needs_input`, `limit_reached`, `idle`, `done`, `exited`, `gone` — no longer working |
| `waiting` | `needs_input`, `limit_reached` |
| `idle` | `idle`, `done` |
| `done` | `exited`, `gone` |
| `any-change` | any change of state from the first reading (`unknown` readings are ignored); an agent appearing counts |
| `needs_input` | `needs_input` only |
| `limit_reached` | `limit_reached` only |

- With names, only those agents are watched; they are resolved to ids once, so a
  new session reusing a name is not mistaken for the old one. With no names,
  every agent is watched, including ones started while waiting.
- Level-triggered: an agent already in the state matches at once. `-edge` waits
  for the *next* time — the agent must first be seen outside the state.
- `-settle D` requires the state to hold continuously for D before it counts.
- `-timeout D` gives up with exit `5`; default is no limit (ctrl-c ends it).
- Waiting `-for waiting` or `-for idle` on named agents that have all gone
  fails at once with exit `3` instead of sleeping until the timeout.

## `hv usage -json`

Every agent chat on the machine, heaviest first, **including ones in windows hv
did not start**. `list_chats` returns the same document.

```json
{
  "schema": 1,
  "chats": [
    {
      "id": "pid:4242", "name": "api work", "cwd": "/w/api",
      "state": "working", "why": "working · started 2h ago", "inHv": false,
      "usage": {
        "tokens": { "input": 62, "cacheWrite": 223438, "cacheRead": 4813574, "output": 40877 },
        "replies": 29, "recentTokens": 5120, "model": "claude-opus-5-6",
        "lastReplyAt": "2026-12-22T20:00:00Z", "subagents": 2,
        "repeatTool": "Bash", "repeats": 7
      }
    }
  ]
}
```

- `inHv`: whether the other commands can act on it. A chat outside hv can be
  watched, not read, typed into or stopped.
- `usage` is read from the transcript Claude Code keeps, subagents included, and
  is absent when there is none (an agent nobody has typed into, or another CLI).
  `cacheRead` is the conversation being read again on every reply; it is the
  largest number and the cheapest, so hv never adds it to the others.
- `recentTokens`: new tokens (input, cache write, output) in the last 5 minutes.
- `repeatTool` / `repeats`: present when the chat's latest tool calls are the
  same call, with the same arguments, at least 6 times in a row.

## `hv mcp` — the MCP server

`hv mcp` speaks the Model Context Protocol (JSON-RPC 2.0, one message per line)
on stdin/stdout, protocol revision `2025-06-18` (and `2025-03-26`, `2024-11-05`
for older clients). Register it with Claude Code:

```sh
claude mcp add hv -- hv mcp
```

For a non-default daemon instance, give the server its environment:
`claude mcp add hv -e HV_INSTANCE=dev -- hv mcp`.

| Tool | Arguments | Acts on a live agent? |
| --- | --- | --- |
| `list_agents` | — | no (read-only) |
| `list_chats` | — | no (read-only) |
| `agent_status` | `agent` | no (read-only) |
| `peek_agent` | `agent`, `lines?`, `scrollback?`, `grep?`, `regex?` | no (read-only) |
| `wait_for_agent` | `agents?[]`, `for?`, `timeout_seconds?` (default 120, max 3600), `edge?`, `settle_seconds?`, `interval_seconds?` | no (read-only) |
| `send_to_agent` | `agent`, `text`, `submit?` (default true), `force?`, `option?` (instead of `text`), `queue?` | **yes** — `destructiveHint` |
| `list_queued` | `agent?` | no (read-only) |
| `cancel_queued` | `agent`, `id` (or `all`) | takes back a held message; types nothing |
| `start_agent` | `dir`, `prompt?`, `name?`, `worktree?` (`"auto"`, or a name) | starts one (and the daemon, if needed) |
| `stop_agent` | `agent`, `force?` | **yes** — `destructiveHint` |
| `list_worktrees` | `dir` | no (read-only) |
| `remove_worktree` | `dir`, `name`, `force?` | no, but can lose work — `destructiveHint` |
| `start_recording` | `agent`, `path?` (absolute) | no — writes everything the agent prints to a file (docs/HV.md, "Recording an agent's pane") |
| `stop_recording` | `agent` | no |

Each result carries the same JSON documents as the CLI's `-json` (as
`structuredContent`, and as text after a one-line summary for clients that only
read text). Failures — no such agent, a refused send — are tool results with
`isError: true` and a message the model can act on, not protocol errors. A
`wait_for_agent` that times out is a normal result with `timedOut: true`: call
it again to keep waiting. Long waits send `notifications/progress` when the
client supplies a progress token, and honour `notifications/cancelled`.

`start_agent` with a `prompt` starts the configured agent command (`hv config`)
in `dir`, waits up to 90 s for it to be ready, then sends the prompt as
`send_to_agent` would. If the agent stops on a question first — Claude Code's
folder-trust dialog in a directory it has never seen — `promptSent` is false and
`promptError` says why; `peek_agent` shows the question, and `send_to_agent`
with `option` (the label: `"Yes, I trust this folder"`, or `"Yes, I trust this
repository"` in a git repository or a `worktree`) answers it.

`start_agent` with `worktree` starts the agent in a new git worktree of the
repository `dir` is in, on a new branch `hv/<name>`, so agents sharing a
repository do not edit each other's files. `true` picks a free name from `name`
(or the command); a string is the name, and an existing branch or directory of
that name is an error. `list_worktrees` lists the worktrees hv made, with what
removing each would lose (`changes.dirty`, `changes.unmerged`) and the agents
working there; `remove_worktree` removes one under the rules of `hv worktree rm`
(docs/HV.md). Under `hv overseer`, `remove_worktree` removes only worktrees the
overseer made, and counts as serious in its modes, like `stop_agent`.

`start_recording` records an agent's pane to an asciicast v2 file in the
daemon, until `stop_recording` or the agent exits; the result is
`{"schema":1,"agent":…,"recording":{"path","bytes","gaps","active",…}}`. The
file holds everything the agent prints, secrets included, and is readable only
by the user. Under `hv overseer`, `start_recording` counts as serious.

Only `start_agent` ever starts a daemon. Every other tool answers "the hv daemon
is not running" instead.

## Worked example: an orchestrator with two workers

An orchestrating agent (or this shell script) starts two workers, sleeps until
either needs input, reads its screen, and answers.

```sh
# Two workers, each in its own project, each with a task.
hv new -d -name api -dir ~/src/api
hv new -d -name web -dir ~/src/web
hv wait api -for idle -timeout 2m               # wait returns when ANY named agent
hv wait web -for idle -timeout 2m               # matches, so wait for each in turn
hv send api "Add pagination to GET /users; run the tests."
hv send web "Make the users table use the new paginated endpoint."

while :; do
  # Sleep until either one stops working.
  out=$(hv wait api web -for stopped -json) || break
  name=$(jq -r .agent.name <<<"$out")
  state=$(jq -r .agent.state <<<"$out")

  case $state in
    needs_input)
      hv peek "$name" -lines 15          # read the question
      # ...decide; here, approve option 1 of the menu that was just read:
      hv send -force "$name" 1 ;;
    idle)
      hv peek "$name" -lines 30          # its report
      hv send "$name" "Now write a changelog entry for that." ;;
    exited)
      echo "$name exited"; break ;;
  esac
done
```

The same loop as MCP tool calls, as an orchestrating model would make them:

1. `start_agent {"dir": "/home/me/src/api", "prompt": "Add pagination to GET /users; run the tests."}`
2. `start_agent {"dir": "/home/me/src/web", "prompt": "Make the users table use the paginated endpoint."}`
3. `wait_for_agent {"agents": ["api", "web"], "for": "stopped", "timeout_seconds": 600}` → `{"matched": true, "agent": {"name": "api", "state": "needs_input", ...}}`
4. `peek_agent {"agent": "api", "lines": 15}` → the screen, plus `prompt.options` `1. Yes` / `2. No`
5. `send_to_agent {"agent": "api", "text": "1", "force": true}` — an answer to the menu it just read
6. back to 3.
