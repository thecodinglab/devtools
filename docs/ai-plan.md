| Harness-switch divider | Names the harness and model taking over, and what was carried; a warning when the summary failed. |# Plan: `devtools ai`

**Status: draft, revision 6, 2026-12-11.** Revision 4 took in the independent review and the user's answers to two rounds of questions, which are listed in section 11. Revision 5 took in the P0 results, recorded in `docs/ai-p0-results.md`; where the two disagree, the results win. This revision records P5 as built: the inputs and outputs of the wider tools in section 7 are those of `internal/ai/tools`, and section 10 says what moved to later phases.

`devtools ai` is a chat UI written in Go over terminal AI harnesses: Claude Code and Codex now, others later.
- It runs the real `claude` and `codex` binaries in their machine-readable modes and draws everything above them itself.
- It starts from any shell, inside or outside devtools.
- One conversation can switch harness midway.

It also gives the model a set of devtools tools (section 7). With them the model can find earlier conversations of either harness, start new conversations on another harness, and follow what they do.

Items marked **(U)** depend on harness behaviour that has not been verified yet. P0 resolved every one it checked; the one left belongs to P6b. The versions verified are Claude Code 2.1.336 and Codex 0.174.0.

How this plan was made:
1. Three agents investigated in parallel: the devtools code, Claude Code's stream-json and control protocol, and Codex's app-server protocol.
2. A fourth agent verified Codex live, after the user logged in.
3. An Opus agent drafted the design.
4. GPT Sol reviewed it independently against the code; its confirmed findings are in revision 4.
5. Four P0 spikes checked the open items live (`docs/ai-p0-results.md`); their results are in revision 5.
6. P5 was built against the fakes; revision 6 brings section 7 in line with the tool schemas it ended with.

## 1. What the investigation found

### Claude Code 2.1.336

The harness runs as:

```
claude -p --input-format stream-json --output-format stream-json --verbose \
  --include-partial-messages --permission-prompt-tool stdio \
  --permission-mode bypassPermissions [--resume <id>] [--mcp-config <file>] ...
```

**Process and framing**
- Messages are NDJSON in both directions.
- The process lives while its stdin is open and ends on EOF (verified).

**What the harness sends**
- `system/init`, at the start of every turn and not before the first user message (verified).
- `stream_event`: raw Messages API deltas.
- `assistant`: one frame per finished content block.
- `user`: carries `tool_result`.
- `result`: one per turn, with usage and cumulative cost. One `result` can cover several user messages (`user_message_uuids`).
- `command_lifecycle`: the state of each user message, from `queued` to `completed` or `cancelled`.
- `tool_progress`: a heartbeat every 30 s while a tool runs.
- `system/api_retry`: an API request failed and is retried after a delay (`attempt`, `max_retries`, `retry_delay_ms`, `error_status`, `error`); from the bundle's SDK schema, not seen in P0.

**Control protocol** (`control_request`, `control_response`, `control_cancel_request`)
- The client can send:
  - `initialize`, which returns commands, models, capabilities, the version and the pid.
  - `interrupt`.
  - `set_model`.
  - `set_max_thinking_tokens` `{max_thinking_tokens: integer or null, thinking_display?}`, answered with a success without a body (recorded after P0). It leaves the effort as it was (`get_settings` `applied.effort`), so the driver does not use it.
  - `apply_flag_settings` `{settings: {effortLevel}}`, answered with a success without a body; `get_settings` then reports the level as `applied.effort`. A level claude does not know is answered with a success too and changes nothing (recorded after P0).
  - `get_context_usage`.
  - `file_suggestions` `{query}`, answered with `{suggestions: [{path}], cwd?}`: paths relative to `cwd` (claude's spelling, `/private/tmp` for `/tmp`) or absolute, a directory ending in `/`, best first; empty while the file index is built (recorded after P0, without a model turn).
- The harness can send:
  - `can_use_tool`, which carries AskUserQuestion and any approval.
  - `mcp_message`.
  - `elicitation`.

**Input**
- Slash commands go in as plain user messages.
- Images go in as base64 content blocks.

**Configuration**
- `--mcp-config` adds MCP servers for one session.
- `--append-system-prompt` and `--append-system-prompt-file` add to the system prompt. The system prompt is frozen on the first request and reused on every resume (`--system-prompt-snapshot`, verified).
- `MCP_TOOL_TIMEOUT` in its environment sets the MCP tool timeout in milliseconds (verified).

**Stored transcripts**
- Path: `~/.claude/projects/<escaped cwd>/<session>.jsonl`. There is no index file.
- Each record carries `cwd` and `gitBranch`.
- The title is the first of: custom-title, ai-title, last-prompt, summary, first prompt.
- The directory name is the real path of the cwd with `/` and `_` replaced by `-`.
- Records other than the conversation can be large: lines of 100 KB and more (`api-request-shape`, `attachment`).

### Codex 0.174.0

Use `codex app-server`: JSON-RPC over stdio, NDJSON, without a `"jsonrpc"` field.
- It is marked experimental.
- `generate-json-schema` produces the exact schema of the installed version.
- `exec --json` is one-shot only.

**Verified live**
- **Turn sequence:** `turn/start`, then `item/*` deltas, then `item/completed`, then `thread/tokenUsage/updated`, then `turn/completed{status}`.
- **Interrupt:** after `turn/interrupt`, the item in progress gets no `item/completed`.
- **Search:**
  - `thread/list{cwd, searchTerm}` lists threads.
  - `thread/search` searches the full text and returns snippets.
- **Rollouts:** still written to `~/.codex/sessions/YYYY/MM/DD/rollout-*.jsonl`.
- **MCP for one thread:** dotted keys in `thread/start.config`, such as `"mcp_servers.devtools.command"`, add a server. The nested form drops the servers given with `-c`.
- **Approval requests:**
  - They carry their own `availableDecisions`.
  - With approval policy `never` none are sent.
- **Instructions:** `thread/start` takes `developerInstructions`.
- **Exit:** the app-server exits on stdin EOF within about 40 ms, even mid-turn, and takes its MCP children with it.
- **Questions:** `item/tool/requestUserInput` arrives only in plan mode, or with the feature `default_mode_request_user_input`.

**After P0**
- `fuzzyFileSearch` `{query, roots, cancellationToken}` (experimental) answers `{files: [{root, path, file_name, match_type: file|directory, score, indices}]}`: the root as given, the path below it, a directory without a trailing `/`, best score first; an empty query finds nothing (recorded without a thread). A search still running when another with its `cancellationToken` arrives answers no files, a success (0.174.0), so the driver sends the token as null: the searches of every view of a session run side by side.
- An `error` notification with `willRetry: true` is a retry Codex makes by itself; its message reads `Reconnecting... <retry>/<max>` (schema and binary only).

### devtools

Nothing in the repo speaks these protocols yet. The new code has to fit these rules:
- bubbletea may be imported only by `client`, `client/chrome` and `hub` (`internal/testkit/rules_test.go:97-102`).
- `os/exec` may be imported only by six packages (`internal/srccheck/exec_test.go:8-15`).
- No package may use `net/http`, and listeners may only be unix sockets (`internal/srccheck/network_test.go`).
- Every visible word lives in `internal/ui/words.go`.
- The hub has a scope bar cycled with `tab` (`internal/hub/hub.go:102-115`, `:389-399`); the conversation picker copies it.

## 2. Process topology

### Host and views

A conversation has one **host** and any number of **views**.
- The **host** (`internal/ai/host`) owns the harness process, the transcript, the endpoint and the MCP tools. It has no idea how it is shown.
- A **view** is the TUI. It talks to a `Conversation` interface (events, a snapshot, send, answer, interrupt, switch harness). That interface has two implementations:
  - **Local:** in the same process as the host. This is the normal case. Nothing goes over a socket.
  - **Remote:** over the host's unix endpoint (`ai.watch`, `ai.send`, `ai.answer`, `ai.interrupt`, `ai.switch`). It is used for attaching to a headless host and for viewing children.

`devtools ai` starts a host and a local view in one process. A host may also run **headless**, with no view. That happens in two cases:
1. The terminal of a conversation outside devtools closes. On SIGHUP the host keeps running, closes its view and logs to `<state>/ai/log/<id>.log`.
   - It moves fds 0, 1 and 2 to /dev/null and the log with `dup2`. It stays in its old session, which has lost its terminal, and needs no `setsid()` (verified).
   - After the hangup a write to the terminal returns `EIO` and a read returns EOF, at once. The view treats both as "the terminal is gone", never as fatal.
2. A conversation is spawned (see "Launchers"). It starts as `devtools ai host <id>`, in a session of its own (`setsid`), with its stdio on the log file.

A headless host keeps running as long as any of these holds:
- a turn is running
- a question is waiting
- a view or a `conversation_wait` is attached
- a background agent runs past its turn (see "Agent views")

After 30 minutes with none of these it ends. The conversation can still be resumed, so nothing is lost.

`devtools ai resume <id>` attaches a remote view when the host is live. Otherwise it starts a new host that resumes the conversation.

### What works where

Nothing requires the devtools server. Where there is no server, a feature either works in another way or is left out.

| Feature | In a devtools pane | Outside devtools, server on the machine | No server |
| --- | --- | --- | --- |
| Chat, harness switching, search, read, all MCP tools | yes | yes | yes |
| Survives its terminal closing | the pane stays | the host goes headless; `ai resume` re-attaches | the same |
| Keep-awake while working | the server's lock (unchanged) | the host holds its own lock: `caffeinate -i` or `systemd-inhibit`, through `platform` | the same |
| Spawned children run as | headless hosts, subagents of their parent | the same | the same |
| Children visible in | the parent's view (its cards, running agents and sidebar), the hub | the same | the parent's view, `ai list --live` |
| Status in the hub | yes | yes: the host registers with the server (P6a) | no |
| Resume after reboot or server restart | automatic | `ai resume <id>`, or the picker | the same |

### The harness process

The harness runs in a session of its own (`setsid`), so a hangup of the terminal does not reach it (verified). The host registers for SIGHUP before it starts the harness: a Go program without `signal.Notify(SIGHUP)` dies on a hangup and would leave the harness behind. The host decides what happens to the harness:
- **SIGHUP inside a devtools pane** (`DEVTOOLS_PANE` set): the pane is closing. The host ends the harness and exits. The stop sequence:
  1. It stops accepting `ai.hello` and removes its socket.
  2. It closes the harness's stdin and waits at most 200 ms. Both harnesses exit on EOF within milliseconds (verified).
  3. It sends SIGTERM to the harness's group and waits at most 200 ms.
  4. It sends SIGKILL and reaps the harness. EPERM and ESRCH from `kill` mean "gone or going"; `Wait` decides.

  The whole sequence is bounded by the host itself, because the pane may not escalate:
  - When the host is the pane leader (a pane whose command is the host itself), `Pane.Close` sends SIGTERM after 250 ms and SIGKILL after 500 ms (`internal/pane/pane.go:487`). Two waits of 200 ms fit; two of 300 ms were cut by the SIGKILL in P0 and orphaned the harness. A SIGTERM that arrives while the host is stopping means "keep stopping", not "start over".
  - When the host runs under a shell, which is the case when a user types `devtools ai` in a pane and in every resumed pane (`server/resume.go` runs `<shell> -i -c '<cmd> || true; exec <shell> -l'`), only SIGHUP reaches the host. `Pane.Close` returns once the shell is reaped, and the host may outlive it by its stop sequence.
- **SIGHUP outside devtools:** the host goes headless (above).
- **SIGTERM, or the user quitting:** the host ends the harness the same way and exits.

Because the harness is not in the pane's foreground group, the agent tracker sees only `devtools ai`.

If the host is killed outright, the harness sees EOF on its stdin within about 1 ms. Claude then exits, and so does Codex, within about 40 ms (both verified). A harness that ignores EOF is orphaned with no further signal on macOS. As a backstop:
- The run file records the harness pid, its start time and its argv, written as soon as the process exists, before the handshake. A later host for the same conversation ends a leftover harness after checking both (`platform.StartTime`, `platform.Procs`): every Codex runs `codex app-server`, so the argv alone would let a pid handed to another conversation's Codex pass.
- An exclusive `flock` on `<state>/ai/conversations/<id>.lock` lets only one host run per conversation. Views take no lock. The lock is released when its holder dies (verified).
- On Linux the host also sets `Pdeathsig` on the harness, so the kernel kills it with the host (verified in P1). macOS has no equivalent.

**A harness that exits by itself** while the host runs is started again, resuming its session, at most 3 times in 10 minutes (section 8, "A harness that goes wrong"). Only past that bound does the conversation end with it.

**A host that is still stopping.** After a cold restart the new server's resumed pane may run `devtools ai resume <id>` while the old host still holds the lock. `ai resume` therefore waits up to 2 s for the lock when the conversation has no endpoint, and only then reports the conversation as busy.

### Host endpoint

Each host has a unix socket at `<state>/ai/run/<key>.<gen>.sock`.
- `key` is 12 characters of the base32 SHA-256 of the conversation id, so the length of the path does not depend on the id. The run file maps it back to the id.
- The directory is 0700 and the socket 0600.
- A peer is accepted only when `PeerUID == getuid()`.
- `gen` grows with each start, so cleaning up a stale socket never removes its replacement.

The protocol uses the existing framing (`proto.WriteMsg`) with a message family of its own in `internal/ai/wire`:
- `ai.hello` (with a credential or as a view)
- `ai.state`
- `ai.watch`
- `ai.send`
- `ai.answer`
- `ai.interrupt`
- `ai.switch`
- `ai.rewind` `{item, interrupt}` (rewinds the conversation to before a message of the user; section 5)
- `ai.fork` `{item}`, replying `{conversation}` (forks the conversation before a message of the user, or whole for `""`, into a new one; section 5)
- `ai.title` `{title}` (renames the conversation: its record's title, and a title event to every view; a host older than it answers unsupported)
- `ai.tool`
- `ai.turn` (how the turn of a ref stands, for `conversation_status` and `conversation_wait`)
- `ai.cancel` (gives up an `ai.send`, `ai.switch`, control call or `ai.agent` that still waits in the host, when the context of the call ends)
- `ai.model` `{model, effort}` (sets the model and the effort of the next turns; `""` keeps either)
- `ai.compact` (compacts the harness's context)
- `ai.command` `{name, args}` (runs one of the harness's own slash commands)
- `ai.complete` `{prefix}`, replying `{paths}` (the files an `@` mention may complete to)
- `ai.agent` `{item, sub}`, replying `{doc}` (the transcript of a subagent, read from the harness; see "Agent views")
- `ai.unqueue` `{ref}`, replying `{text, images}` (takes one queued message back from the driver and the queue, for the view to edit or drop; one that went to the harness meanwhile is answered `not-queued`; a host older than it answers unsupported)
- `ai.stopagent` `{item}` (stops one running agent of the turn and leaves the turn running; see "Agent views")

The last four are the control calls, thin pass-throughs to the running harness session (`SetModel`, `Compact`, `Command`, `Complete` of `conv.Conversation` and of the `Session` of section 4). The host runs them like `ai.send`: off its reader, in the same line as the connection's messages, one at a time and in order. During a switch they wait for its end and reach the new harness; after the end they fail as ended. A harness that does not offer one (its driver returns `errors.ErrUnsupported`) is answered with the code `not-offered`, which the remote view returns as `errors.ErrUnsupported`, so that a view tells "this harness cannot" apart from a failure. The paths of `ai.complete` are cut in the host before they go on the wire: at most 200, each at most 4 KiB, control characters stripped.

Events carry item text truncated to fit the 4 MiB wire limit (`proto/limits.go:31`). A full item is read by id, in chunks of one snapshot named by its SHA-256, so an item that changes during the read is never read half old, half new. The texts of queued messages are cut on the wire too; the host keeps them whole.

A socket path may have at most 103 bytes on macOS and 107 on Linux (verified on both, the Linux fallback in P1). A longer path moves to `$XDG_RUNTIME_DIR/devtools/ai/` on Linux. On macOS that variable is unset and `$TMPDIR` is longer than the state directory, so the fallback is `/tmp/devtools-<uid>/ai/`, checked the way `remote/ssh.go` checks its control path: absolute, `Lstat`, owned by the user, mode 0700. If it is still too long, the conversation has no endpoint and cannot be attached or waited on. Tools say so.

### Concurrency inside the host

- One goroutine owns the session state.
- A single writer serializes everything sent to the harness.
- stdout and stderr are drained on goroutines of their own.
- Tool calls run off the reader and can be cancelled. A waiting `conversation_wait` therefore never blocks an interrupt or an answer.
- So do `ai.switch`, `ai.send` and the control calls (the messages and control calls of one connection one at a time, in order): a switch waits for the running turn, a message or a control call for the switch, and the turn may wait for an answer or an interrupt that comes on the same connection. A switch takes the queue back from the outgoing driver only once no message and no control call is on its way to it. A call that `ai.cancel` gave up while it waited is answered with its cancellation and never made. An error reply is cut to a few KiB so that it always fits the wire.
- Each connection's requests are read on a goroutine of their own, one ahead of the request being answered, so the end of the connection cancels its calls even while one is answered on the reader: an `ai.interrupt` whose harness never answers is given up as soon as its caller goes, and fails after 30 seconds otherwise.
- The queue is bounded: at most 32 queued messages, those on their way included, and 16 MiB of their text. A program that sends to a conversation blocked on a question cannot grow it without end.
- Every view and watcher has a bounded queue. One that falls behind is told to resync and reads `ai.state` again.
- Shutdown half-closes stdin first, then drains what the harness still sends.

### Records and locks

- Only its host writes a conversation's record.
- A spawn writes a spec, `<state>/ai/spawn/<id>.json`. The child host reads it and removes it.
- The per-machine limit is a reservation under `flock` on `<state>/ai/quota.lock`.
- Keep-awake outside a pane uses `platform.InhibitSleep`. Its helper survives the terminal's hangup and is gone within about 2 ms of the host's death (verified).
- The state directory is fixed once. The host passes it to the harness, the MCP child and headless children in `DEVTOOLS_AI_STATE`.

### Launchers: how spawned conversations start

A spawned conversation is a **subagent** of the one that spawned it. It opens no pane, tab or window anywhere: the spawn tool starts `devtools ai host <id>` of the parent's running image, detached (`internal/ai/spawn/headless.go`), and the parent's view shows the child as it shows the harness's own agents (below).

**Changed on 2026-12-21, by the user's decision.** Until then the tool asked launchers in turn: the devtools server (`ai.launch`, capability `ai-launch`), which opened the child in a tab or a split, then tmux, which opened it in a window, and headless only last. The request, the capability, mux's `Launch` and the `placement` input are gone. A devtools older than the change that still finds a server without `ai-launch` spawns headless too.

The spawn tool waits up to 10 s for the child's `ai.hello` on its endpoint. Only then does it report the spawn.
- The 10 s count from just before the spec is written, and the spec carries their end as `ready_by`. A child host that has not sent the prompt by then sends nothing and stops, so a spawn reported failed does not run on.
- A spawn that gives up takes the spec back under the quota lock. When the child had taken it already, the child may have sent the prompt in the last moment: the error is uncertain and gives the child's ref, so the caller looks before it spawns again.
- A spawn cancelled before the child's host is started starts none.

### Children in the parent's view

A parent's TUI shows a child as a subagent (`internal/ai/tui/spawned.go`):
- The card of the `conversation_spawn` call is an agent's card, with the child's state while it works or waits on a question. `enter` or a click on `open` opens the child in place.
- A child that works or waits on a question is a row among the running agents over the composer (`ctrl+g`, or `k` on the composer's first line).
- The sidebar lists every live child, with its harness, status and title.
- Opening a child opens a remote view of it in place. That is how a child's question gets answered. A child whose host has ended gets a headless host again first.
- `esc` goes back to the parent once the child's view has nothing open and its composer is out of insert mode. The parent's keys are where they were before: the sidebar or overlay with the same row chosen, or the line cursor on the same card, so a further `esc` never reaches the composer by surprise.

### Results back to the parent

- `conversation_status` and `conversation_wait` read the child over its endpoint. Both are bound to the turn that the spawn or send started (section 7).
- With `notify` (P5), a child tells its parent's host each time it finishes a turn (`ai.notify {child, turn}`). The parent checks the child's record and, only while it is idle, queues a short note composed from that record: the child's id, title, turn and status, and its final message cut to 2 KiB in a fence it cannot close, marked untrusted. A busy parent drops the note: one waiting with `conversation_wait` gets the result that way. Notes are never held for later.
- A child with `notify` also tells its parent when it starts to wait on the user (`ai.notify {child, asking}`, the request's id). The record keeps what it waits on (`Record.Asking`: the request, its kind, its title, and whether one of its agents asks); the parent checks it and its status, and while idle queues a note that the child waits for the user, the title fenced as untrusted, and that only the user can answer it in the child's view. Each request is noted once (kept per child beside its last noted turn), at most one note is on its way, and a turn's note goes first. Unlike a turn's note, a request's note that a busy parent refused is sent again at growing waits (5 s doubling up to 2 min) while the record still keeps that request: a parent busy with its own turn waits for nothing that ends when the child blocks. The TUI shows a toast when a child starts to wait, wherever the user is in the view, and, while a child is shown in place, when one of the conversation's own agents asks.

### Agent views

The agents a harness runs inside a conversation (claude's `Agent`/`Task` and `Workflow` tools, codex's child threads) are not conversations of devtools. Each shows as a **subagent item**, and its transcript stays where the harness keeps it.
- **`Item.Run`** (`harness.AgentRun`) is what the driver reports of the agent: its kind (`task`, `workflow` or `thread`), the harness's id of it (claude's `agentId` or a workflow's `runId`, codex's thread id), its model, the tokens it used and the tools it called so far, and its last step on one line (at most 200 bytes). It is a value of comparable fields, so a snapshot copies it whole. The wire cuts its strings like an item's texts.
- **Background agents** (claude's `async_launched`, `Run.Background`) outlive the call that started them: their item stays running past the end of its turn until the driver reports the agent's end. Such an item is no turn. It never reopens the turn in the ledger nor changes its final message, and it never makes the status working, so the pane, the hub and a parent see the conversation idle. A headless host does not idle out while one runs, and the host's keep-awake lock is held for it, inside a pane too, where the server's lock follows the idle status the view reports. When the harness session ends (a switch, the end of the host), every item still running is closed as interrupted, logged under its segment. While a switch asks the outgoing harness for a summary, the end of an agent it reports still reaches the conversation, and the turn claude starts by itself to take that end in is no summary: the switch takes only the turn of the message it sent.
- **`harness.AgentTranscripts`** is an optional capability of a `Session`: `AgentTranscript(ctx, run, sub)` reads the agent's transcript, or that of an agent below it (`sub`): one of a workflow's agents, or a nested agent at any depth (the `Run.ID` of a subagent item in a transcript read below it), from the harness's own storage of that session: claude's files under its session's directory, codex's `thread/read`. It finds the transcript from the id alone, never from a path anyone handed it, and refuses an id that is not one. It reads a nested agent only when that storage proves it is below `run`'s: claude keeps every nested agent in `subagents/`, whoever started it, and its `.meta.json` names its parent (`parentAgentId`); the chain of parents, at most 8 long and without a cycle, must lead to the item's agent, or for a workflow to one of its run's agents (whose files lie in the run's directory). Codex reads no agent below a thread. Claude's files are opened from a descriptor of the session's directory, a name at a time with `openat`, every directory on the way a directory and no symlink and the file a regular one, none followed nor waited on: a link, even one to another session's files, leads nowhere, and a fifo in any place holds nothing. It returns an `AgentDoc`: the title, the state, at most 2000 items (the newest, the rest counted as omitted) and for a workflow its phases and at most 1000 agents. Codex pages a child's turns newest first and stops once they fill the 2000; an older page that fails or does not come in time ends the read with the newer ones, and the turns not read count as one omitted. Its reads are taken back when their caller gives up, so an app-server that does not answer a view that reads again and again is left with no calls waiting nor lines queued. An agent without a transcript is `harness.ErrNoTranscript`.
- **`conv.AgentReader`** is what a view calls: `Agent(ctx, item, sub)`. The view names the subagent item, never a file. The host looks the item up in its state and asks the session that runs the conversation, within 5 s. The item must be a subagent whose agent the harness has named, of the harness that runs now; otherwise the answer is `harness.ErrNoTranscript`. A harness that keeps no transcripts answers `errors.ErrUnsupported`, an ended conversation `conv.ErrEnded`. During a switch the outgoing harness answers while the switch waits for its turn; once it swaps the harness, the read waits for the new one.
- Over the endpoint it is **`ai.agent`** `{item, sub}`, replying `{doc}`. The host runs it off the connection's reader, at most four at once per connection, and `ai.cancel` gives it up. Each item of the reply is cut to 32 KiB, the names `conv.Fit` leaves whole (cwd, server, tool, file paths) and the files of a change of too many included, then the oldest are dropped and counted as omitted until it fits the wire; an item that cannot be cut (an id past 32 KiB) is left out alone and counted too. The codes `no-transcript` and `not-offered` come back as `harness.ErrNoTranscript` and `errors.ErrUnsupported`, so a remote view tells "no transcript" and "this harness cannot" apart from a failure, as a local one does.
- **Agent views read; `x x` stops.** A view opens one in place, as it opens a child, and reads the transcript again while the agent runs. It never messages the agent. `x` pressed twice within two seconds, in the view or on the agent's row of the list above the composer, stops that agent alone (`conv.AgentStopper`, `ai.stopagent {item}`, the optional `harness.AgentStopper` of a `Session`): claude's driver sends the control request `stop_task {task_id}` for the agent's task (found in the binary of 2.1.353, "Stops a running task."; a task agent's `agentId` is its task id), and claude's `task_notification` then ends the item as interrupted. This is not yet checked against a live claude: no recorded session calls `stop_task`, the tests play its frames, and whether it stops a foreground `Agent` call as it does a background agent is unknown; the view says only that it asked, and the card changes once claude reports the end. The item must be a running agent of the harness that runs now (`no-agent`, `harness.ErrNoAgent`, otherwise). Codex's app-server (0.179) has no stop of one thread, only `turn/interrupt` of the thread's turn, so a codex view says it can't stop agents without asking, as it does for a nested agent, which no session names. `esc` goes back one level, `left` and `right` show the previous or next of its siblings in its place, and a nested agent's card in it, or a workflow's agent in its overview, opens one level deeper, at any depth, where its harness reads it: claude's nested agents, not a workflow started by an agent nor a codex thread's agents, whose cards open and close in place only; the bar settles on the agent's own end when the view above read it last while it still ran (a background agent), and going back reads that view once more; the header is a breadcrumb of the views above (section 8, "Keys").
- **A transcript never enters the conversation.** It is not in the state, the events, the item log, search or the context a switch or a continued spawn carries. Only the subagent item is, with its `Run`.

### Machines

- A conversation runs on one machine, and every result names its machine.
- The bridge relays the server protocol, not the AI sockets (`remote/bridge.go:25`).
- Search across machines is opt-in, per query (P6a): `ai list`/`ai search --machines`, the picker's `machines` scope and `conversations_search` with `machines: true`. Each machine of the config is asked over its bridge with `ai.search` (capability `ai-index`), which its server answers with its own image: its `devtools ai` records and its Claude Code sessions, not its Codex threads. A machine that cannot be asked is skipped with its reason.
- Reading and resuming stay on the machine that has the conversation; a row of another machine says where to resume it.
- The hub lists the conversations outside devtools of every machine, as their hosts register with their own server (section 6, "Status").

### Rejected alternatives

| Alternative | Why it was rejected |
| --- | --- |
| Host inside the devtools server | It needs the server, a live upgrade cannot hand over the pipes, and one crash ends every conversation. |
| Host and view always in separate processes | Doubles the processes and adds a socket hop to every keystroke in the common case. With the `Conversation` interface the split is there when it is needed. |
| A separate AI daemon | One more process to supervise and upgrade. Headless hosts give the same survival per conversation. |

## 3. How the harness reaches the devtools tools

**Decision: a stdio MCP server, `devtools ai mcp`, one per conversation, for both harnesses.**

There is one MCP implementation, in `internal/ai/mcp`.
- Each `tools/call` becomes an `ai.tool` request on the host's endpoint.
- The tools run in the host (`internal/ai/tools`), which knows the conversation, its depth and its children.

**What both harnesses expect of the server (verified)**
- They first send `server/discover` (MCP 2026-07-28). The server answers with a JSON-RPC error, method not found, and the harness falls back to `initialize` (2025-11-25 from Claude, 2025-06-18 from Codex). Any unknown request gets such an error; silence would stall the harness.
- A timed-out or interrupted call arrives as `notifications/cancelled{requestId}`. The server cancels the pending `ai.tool` request.
- Claude ends the server with SIGINT, not EOF. The server exits on EOF, SIGINT and SIGTERM.
- Claude defers MCP tools behind ToolSearch, so each tool's description is written for discovery.

**Injection**
- **Claude:** a `--mcp-config` file.
  - The file is 0600, under `<state>/ai/mcp/` (0700), and is removed when the harness ends.
  - It is never passed as inline JSON on argv.
  - It is passed again on every resume, which starts a new server process for the same session (verified).
  - claude also gets `MCP_TOOL_TIMEOUT=900000` in its environment (section 7).
- **Codex:** dotted keys on `thread/start` and again on `thread/resume`. The config does not persist in the thread: a resume without it starts no server (verified).
  - `"mcp_servers.devtools.command"`
  - `.args`
  - `.tool_timeout_sec`
  - `.env_vars: ["DEVTOOLS_AI_CRED"]`, which names the variable without its value (verified)
- Readiness: Claude reports the server in `system/init.mcp_servers`, Codex in `mcpServer/startupStatus/updated`. Codex's `mcpServerStatus/list` does not list servers injected per thread.

**Credential**
- The MCP process finds its conversation by a credential in its environment, `DEVTOOLS_AI_CRED`: 32 bytes from `crypto/rand`, new on every start, compared with `crypto/subtle`.
- The credential never goes into thread config or onto argv.
- **Claude:** the credential is an `env` entry of the server in the 0600 `--mcp-config` file, so only the MCP process sees it. claude's own environment would reach the server too (verified), but also every command the model runs.
- **Codex:** the credential is in the app-server's environment, and `env_vars` passes it to the MCP process. Codex clears every other variable of the MCP process to a fixed allowlist (verified). The commands Codex runs can see the credential; they already run with every permission.
- Both harnesses pass the variable through, so there is no fallback by process ancestry. The `_meta` that each harness adds to `tools/call` (Codex's thread and turn, Claude's tool use id) is used for logging, never as identity.

**Without a credential:** a `claude` or `codex` that the user configured with `devtools ai mcp` is "external".
- It gets the read-only tools.
- It can spawn too, but a child of an external caller has no parent to report to.

**Why stdio**
- It is one implementation for both harnesses.
- It survives a resume.
- `tool_timeout_sec` can be set per server.
- Nothing listens on TCP, so the srccheck network rule stays as it is.

**Fallbacks**
- Loopback HTTP is allowed by the user. It is kept as a fallback, with this hardening:
  - 127.0.0.1 only
  - bearer token
  - Host and Origin checks
  - one package allowed to import `net/http`
  - a symbol-resolving srccheck rule
  - a test of the bound address
- Codex `dynamicTools` (verified) and Claude SDK MCP (**(U)**, not checked in P0) are possible in-process optimizations later (P6b).

## 4. Harness abstraction

### Packages

| Package | What it holds | What it may import |
| --- | --- | --- |
| `internal/ai/harness` | interfaces, normalized events, `Fake` | stdlib, `session` |
| `internal/ai/harness/claude`, `internal/ai/harness/codex` | codecs over pipes; no exec | stdlib, `session`, `harness` |
| `internal/ai/proc` | starts the binaries | `os/exec`; added to `execAllowed` |

### Interfaces

```go
type Name string // "claude", "codex"

type Spawner interface {
    Start(ctx context.Context, argv, env []string, dir string) (Pipe, error)
}
type Pipe interface {
    io.ReadWriteCloser
    CloseWrite() error
    Pid() int
    Wait() error
    Kill() error
}

type Driver interface {
    Name() Name
    // Probe reports the version, whether the user is logged in (codex
    // account/read), and the models with their efforts.
    Probe(ctx context.Context, sp Spawner) (Info, error)
    Start(ctx context.Context, sp Spawner, o Options) (Session, error)
}

type Options struct {
    Cwd, Resume   string
    Fork          bool
    Model, Effort string
    MCP           []MCPServer // injected stdio servers (dotted keys for codex)
    Instructions  string      // claude --append-system-prompt-file, codex developerInstructions
    Preamble      []Item      // context carried over from another harness (section 5)
    CatchUp       []Item      // turns since this harness last held the conversation, sent before the next message
}

type Session interface {
    Events() <-chan Event                                // closed when the harness ends
    Send(ctx context.Context, in Input) (TurnRef, error) // Input{Text, Images, Delivery}
    Interrupt(ctx context.Context, cancelQueued bool) error
    Answer(ctx context.Context, requestID string, a Answer) error
    SetModel(ctx context.Context, model, effort string) error
    Compact(ctx context.Context) error
    Command(ctx context.Context, name, args string) error
    Complete(ctx context.Context, prefix string) ([]string, error) // @file
    Info() SessionInfo
    Close() error
}
```

### Permissions

There are no modes for now (section 11). Every start, and for Codex every turn, passes the harness's widest setting explicitly:
- Claude: `--permission-mode bypassPermissions`.
- Codex: `approvalPolicy: never` on `thread/start` and on every `turn/start`, and the sandbox `dangerFullAccess` on every `turn/start`. `thread/start` passes `sandbox: read-only`: with `danger-full-access` or `workspace-write`, Codex 0.174.0 writes the directory's repository into the user's `~/.codex/config.toml` as a trusted project, for good (found by a live test after P6). The first `turn/start` sets the thread to `dangerFullAccess`; `thread/resume` and `thread/fork` pass `danger-full-access` and write nothing. So devtools makes no trust decision for the user: Codex loads a project's own `.codex` config, hooks and exec policies only if the user trusts the project in Codex. A review started before the first turn runs read-only.

Passing it explicitly means a change in the user's own harness defaults changes nothing. Modes can be added later as one more field in `Options`, without changing the shape of anything else.

### Requests

**What remains with bypass on**
- **Questions:** Claude's AskUserQuestion, which arrives as `can_use_tool` with `requires_user_interaction`, and Codex's `item/tool/requestUserInput`.
- **Elicitations** from MCP servers.

**Any other request**
- If an approval arrives despite bypass, the host does not answer it by itself. A generic dialog shows it with exactly the options the harness offers.
- In P0 none arrived from either harness: not for shell commands, edits, writes outside the cwd, writes to `.claude/` or `.git/hooks/`, nor MCP calls. The dialog stays as a safety net, and each such request is counted.

**Refused without a request.** Codex's built-in exec policy refuses some commands, such as `rm -f`, with no item on the wire; only its stderr says so, and the model retries (verified). The driver therefore keeps the harness's stderr in a bounded ring buffer and shows it as a debug notice.

### Normalized events

`Event{Seq, At, Kind}` carries exactly one of:
- `Session`
- `Turn{ID, Ref, Phase, Status ok|interrupted|failed, Err, Class, Duration}`: `Class` (auth, limit, overloaded, context, network, or empty for other) is set on a failed turn from what the harness reports of the failure (Claude's error category and HTTP status, Codex's `codexErrorInfo`), and from the words of the error only when it reports neither; a retry's class counts only when nothing of the final failure places it. A view words each class as advice (log in, wait for the limit, compact); an empty class keeps the harness's words.
- `Item` (a full snapshot)
- `Delta{Item, Field text|thinking|output, Text}`
- `Request`
- `Resolved{ID}`
- `Usage{In, CachedIn, Out, ReasoningOut, ContextUsed, ContextMax, CostUSD *float64}`
- `Status`
- `Notice`
- `Limit{UsedPercent, Window, ResetsAt, Reached, Warning}`: the account's usage limit, as Claude's `rate_limit_event` and Codex's `account/rateLimits/updated` report it. The conversation's state keeps the last one, and a turn that failed for the limit marks it reached, until a turn ends ok; no harness says when it resets, so a view drops it at `ResetsAt`.

**Item types**
- user
- agent (`Phase final|commentary`)
- reasoning
- command
- file_change (`[]File{Path, Op, MovePath, Diff}`)
- mcp
- tool
- web_search
- plan
- compaction
- subagent

**Item states:** running, done, failed, declined, interrupted.

### What every driver does

- **Closing items:** at the end of a turn, items that are still running become `interrupted`. This is verified necessary for Codex. A background agent's item is the exception: it runs on until the harness reports the agent's end.
- **The user's queue** is held by the driver until the turn ends. Nothing queued is written to the harness before then, because Claude takes anything written mid-turn into the running turn (verified). `Withdraw(refs...)` gives held messages back: all of them for a switch, or only those named, which is how a view takes one queued message back to edit it (`ai.unqueue`) while the others keep their order. A steered message is the harness's already and cannot be withdrawn.
- **stderr** goes to a bounded ring buffer, shown as a debug notice.
- **Unknown frames** are tolerated and counted. They are kept in a ring buffer when `DEVTOOLS_AI_DEBUG` is set.
- **Line length:** NDJSON lines may be at most 64 MiB.
- **Version checks:** `Probe` refuses a version below the minimum, and shows a "provisional" notice for one newer than tested.
- **Turn references:** `Send` returns the `TurnRef` of the turn it started.
  - Claude: a `uuid` the driver generates and sets on the user message; Claude keeps it (verified). The turn's state follows `command_lifecycle` for that uuid. Because one `result` can cover several messages, a turn is done when its uuid is in a `result`'s `user_message_uuids`, not at the next `result`.
  - Codex: `turn.id`.

### Claude

- **Session info:** from the `initialize` response (version, pid, models, commands). `system/init` arrives at the start of every turn, not at startup, and only updates it.
- **Streaming:**
  - `stream_event` deltas.
  - `assistant` frames, grouped by `message.id`. Thinking blocks arrive with empty text.
  - `tool_result` completes its item.
  - `tool_progress` heartbeats update a running item's elapsed time; they are not items.
- **Tool mapping:**
  - Bash becomes command, from `tool_use_result{stdout, stderr, interrupted}`.
  - Edit and Write become file_change, from the top-level `tool_use_result` (verified): Edit gives `structuredPatch` hunks of unified-diff lines; Write gives `type: create` with `content`, or an update with hunks. `originalFile` can hold the whole file and is dropped.
  - `mcp__*` becomes mcp. An MCP error comes as a plain string.
- **Questions:** AskUserQuestion is answered as `allow` with `updatedInput: {questions, answers}`, where `answers` maps each question's text to the chosen label (verified).
- **Interrupt:** the turn ends with a synthetic user frame `[Request interrupted by user]` and `result{subtype: error_during_execution}`. The exit code that follows on EOF is then 1, which is not a crash.
- **Turn end:** `result` gives Turn and Usage, including cost. An API error that outlasts the retries, or a missing credential, ends the turn with a synthetic assistant message and `result{is_error: true, subtype: success, terminal_reason: api_error}`; the turn fails, and the exit code 1 that follows on EOF is not a crash either.
- **Effort:** `--effort <level>` on the command line at the start. Later, `SetModel` sends `set_model` and, once claude has taken it, `apply_flag_settings{settings: {effortLevel}}`. The driver refuses a level that is not one of low, medium, high, xhigh and max before claude sees it, at the start as in `SetModel`. Each answer is a Session event.
- **`@` completion:** `file_suggestions{query}`. The paths come back relative to the session's cwd; those outside it are dropped.
- **Retries:** `system/api_retry` becomes a warning Notice of code `retry` with the attempt and `max_retries`.
- **Failures:** the synthetic assistant message of a failed request carries Claude's category of it (`error`: `authentication_failed`, `rate_limit`, `billing_error`, `server_error` and others), `api_error_status` and `api_error_type` (`overloaded_error`), recorded with 2.1.336; they give the failed turn its class, then the result's `api_error_status`, then the error's words.
- **Usage limit:** `rate_limit_event{rate_limit_info{status allowed|allowed_warning|rejected, resetsAt, rateLimitType, utilization}}` becomes a Limit (provisional: none is recorded; the shape is read from the SDK types, every field may be missing, and `utilization` is a fraction).
- **Delivery** (verified):
  - `steer`: a plain user message, with no `priority`, written while the turn runs. Claude takes it in after the next tool result. When no tool call follows, it becomes the next turn.
  - `priority: "now"` is not steering: it ends the running turn at the next safe point (a running tool finishes; streaming text is cut) and runs the message as a new turn. It backs an "interrupt and send" action.

### Codex

- **Items:** `item/*` notifications map to items one to one. The final `agentMessage` has `phase: final_answer`.
- **Diffs:** the diff from `turn/diff/updated` is kept for the turn.
- **Context:** context % comes from `modelContextWindow`. Codex reports no cost.
- **`@` completion:** `fuzzyFileSearch` with the session's cwd as its one root, never another directory. The matches come back relative to the cwd, a directory ending in `/`, best score first.
- **Retries:** an `error` notification with `willRetry` becomes a warning Notice of code `retry`, with the numbers read from its message, and the status `retrying` until Codex streams again (provisional).
- **Failures:** the `codexErrorInfo` of an `error` notification (`unauthorized`, `usageLimitExceeded` and the spend limits, `serverOverloaded`, `contextWindowExceeded`, and the connection failures with their HTTP status) gives the turn that fails its class; without one, the words of the error do. The codes are cut from the 0.179.0 schema into the 0.174.0 subset (provisional).
- **Usage limit:** `account/rateLimits/updated` is sparse: each update is merged into the last (a null window keeps the one before), and the window used most becomes a Limit, reached when `rateLimitReachedType` names one or the window is used whole. Codex repeats it after every request; an update that changes nothing emits nothing.
- **Questions:** `item/tool/requestUserInput` arrives only in plan mode, or in default mode with the dotted key `"features.default_mode_request_user_input": true` on `thread/start`. That feature is under development, so the key is sent provisionally (section 11).
  - The answer maps each question `id` to `{answers: [label or free text]}`.
  - A question with `isBlocking: false` is shown the same way and does not stop the turn.
  - A question closes on `serverRequest/resolved`; it has no item of its own.
- **Plan:** `turn/plan/updated` becomes the turn's plan item. Codex 0.174.0 offers the model its `update_plan` tool only with the dotted key `"tools.update_plan.enabled": true`, so `thread/start`, `thread/resume` and `thread/fork` always send it (verified live: without it the model reports the tool unavailable and no plan comes).
- **Notifications to ignore:** `turn/moderationMetadata`, `account/updated`, `thread/readState/changed`, `remoteControl/status/changed` and others are counted like unknown frames.

### Tests and protocol drift

- **Golden transcripts:** in `harness/{claude,codex}/testdata/<scenario>.ndjson`.
  - `>` lines come from the client and `<` lines from the harness.
  - A hand-run `//go:build ignore` recorder records them and normalizes ids and timestamps.
  - The P0 recordings, normalized and stripped of account data, are in `testdata/p0/`. The first scenario goldens are cut from them.
- **Event goldens:** expected output events are kept in `<scenario>.events.golden` and updated with `-update`.
- **Fake binaries:**
  - `fake-claude` and `fake-codex` are testkit helpers in the test-only package `internal/ai/aitest`.
  - Tests link them onto PATH under the real names.
  - A fake replays a transcript and fails on any `>` line it does not expect.
  - The requests a view makes at any time are answered out of band where the transcript expects another line: `file_suggestions`, `set_model` and `apply_flag_settings` by `fake-claude`, `fuzzyFileSearch` by `fake-codex`, with the paths of `DEVTOOLS_AI_FAKE_FILES`. `fake-codex` fails a search of any root but its working directory.
- **Codex schema:**
  - The part of the schema we use is committed under `codex/testdata/schema/0.174.0/`.
  - A conformance test checks the Go structs against it.
  - `devtools ai harnesses --check` reports drift from the installed Codex.
- **Codex config keys:** Codex silently ignores unknown config keys (verified). A test therefore checks every dotted key we send against a list marked "Seen with Codex 0.174.0": `mcp_servers.<name>.command`, `.args`, `.tool_timeout_sec`, `.env_vars`, `features.default_mode_request_user_input`, and `tools.update_plan.enabled`.

## 5. Conversations, switching harness, and the index

### A conversation is a chain of segments

A devtools conversation has an id of its own and one or more **segments**. Each segment is one harness session:

```
{id, machine, cwd, project, worktree, parent, depth, title, origin: tui|spawn,
 created, updated, status_last, endpoint_gen, spawn_turn?,
 last_turn?: {ref, also?, ended?, status?, err?, final?, final_truncated?, usage?},
 turn_base?: {ref, tree, dir, top, started},
 continued_from?: {source, id}, forked?, forked_session?, notify_parent?,
 segments: [{harness, harness_session, model, from_turn, to_turn?,
             fork?: {session, cut?: {item, turn?}}, stale?, restarted?}]}
```

The record lives at `<state>/ai/conversations/<id>.json`: mode 0600, written atomically, and only by its host.

### Switching harness

`/harness codex`, or the harness picker, works in the middle of a conversation.
1. The current segment ends at the current turn. The harness process is closed.
2. The new segment starts with a **carried context**, built mechanically from the devtools transcript:
   - every user and agent message
   - for each tool call, one line naming the tool and its arguments, then a shortened result
   - the files changed so far
3. The carried context goes in as instructions: `--append-system-prompt-file` (0600, removed on exit, so the text stays off argv) for Claude, `developerInstructions` for Codex. It is fenced as untrusted and marked as an earlier part of the same conversation, held by another assistant.
   - P0 passed 50 KB to each (verified). Claude treated it as history; Codex used it but called it instructions, which is acceptable because it is labelled as earlier conversation.
   - Neither harness shows it as turns (`thread/read` does not), so the TUI draws the carried context from the devtools transcript itself.
   - It is bounded to a share of the new model's context window. When it does not fit, the oldest turns are summarized. The summary comes from the outgoing harness, asked for before it is closed.
   - While it summarizes, the host sends a `summarizing` notice (the status bar says so) and, when the summary fails, a `summary_failed` warning: those turns are dropped instead.
   - A marker of turns left out says where to read them: the turn range and the arguments of `conversation_read` (devtools MCP, present in every session) for the conversation's own id from the range's first turn (`harness.ReadBack`). `conversation_read` takes no last turn, so the marker says that the read goes on to the newest turn and past the range returns what is carried already. The ranges follow the index's turn numbering, counted over the whole log.
   - A switch while a turn runs waits for the end of the turn, or interrupts it first, which the user chooses.
   - The messages queued behind that turn go to the new harness, in order. A slash command queued behind it, such as Claude's `/compact`, belongs to the outgoing harness: the new one would take it as a prompt, so it is dropped and the views get a notice. A command that has started a turn the host has not yet seen start is waited for like a message.
4. **Switching back** to a harness the conversation has already used resumes that harness's own session (`--resume`, `thread/resume`). Only the turns since that segment ended are carried over. Nothing it already knows is repeated.
   - They cannot go in as instructions. Claude freezes its system prompt on the first request and ignores a different appended text on resume (verified), and whether Codex duplicates `developerInstructions` sent again on resume is unknown.
   - So for both harnesses the turns since go in as a fenced, untrusted block placed before the user's next message, the first message after the resume. It stays in the harness's transcript as user text.
5. The TUI shows one continuous transcript, with a thin divider at each switch that names the harness and model and what was carried: turns, how many summarized or dropped, and tokens against the budget (`store.Segment.Carried`, kept so a resumed view draws it again). A failed summary makes the divider a warning. A `/model` or effort change within a segment is a quiet line under the last item, not a divider.

**Forking** stays inside one harness: `--fork-session` or `thread/fork`. It creates a new devtools conversation.
- Claude finds a session only under the project directory of its cwd, so a Claude fork runs in the directory the session ran in, and a Claude fork into a worktree is refused (P5).
- `forked_session` is the source's session a fork was made from. A fork whose first segment has run no turn is forked again from it on a later start, since its harness may not have stored the new session yet (P5).
- A spawn that carries turns instead (`continue_from` without fork) keeps them in `<state>/ai/conversations/<id>.carried.json`, and every later session of the conversation that starts new rather than resumed (a switch, a start after a first segment without a turn) gets them first in its preamble. A foreign source is read from its end for them: the last 16 MiB of a Claude session's file, Codex's turns newest first (P5).
- `turn_base` is the git snapshot of the worktree taken before the latest turn that began from idle; `worktree_diff` with `last_turn` diffs from it (section 7). `top` is the top level of the worktree git took it of (`rev-parse --show-toplevel`), which tells a nested repository or a submodule from the worktree around it.

### Rewinding and forking

The user can take a conversation back to before one of their messages (**rewind**), or make a new conversation of what came before it (**fork**). Both cut the conversation before the message, and both go on from a fork of the harness session that message went to, cut before it inside the harness, so the model knows exactly what came before the cut and the session that went on past it stays as it was in its harness.

- **Cutting a session.** Claude: `--resume <session> --fork-session --resume-session-at <uuid>`, where the uuid is the nearest user or assistant record above the cut message in the session's file (verified live with 2.1.348: a truncated copy under a new id). Codex: `thread/fork`, then `thread/revert {threadId, beforeTurnId}` on the fork (verified live with 0.172 to 0.178; a fork keeps its source's turn ids). A harness that cannot cut reports `harness.ErrNoCut`.
- **The cut** is planned from the item log, by turn, since Codex cuts at turns. The item must be a message of the user. The cut is made before the turn the message ended in, at the message that began it: one steered or taken into a running turn is cut at the turn's own message, and one steered into a turn that then ran as a turn of its own is cut at that turn, the turn it was steered into kept; the harness cuts before the turn's first message. The turns that go are the cut turn and every turn first logged after it (a compaction's too, and those of messages steered in early). The log keeps only the items the plan kept: it leaves out the items of those turns, the items of no turn logged after the cut, and anything logged after the plan was made, and keeps an item of a kept turn logged later, such as a background agent that ended after (rewritten atomically). The record keeps the segments up to the cut's, and counts the turns that went as no longer had.
- **Going on.** The conversation goes on in a new segment of the cut item's harness and model. Its session is a fork of the cut item's session, cut before it, when that session holds something before the item. Otherwise (the item opened its session, or was the first message after a switch back), and when the harness cannot cut, it starts as a switch to that harness would: a new session with the turns before the cut carried.
- `fork` of a segment is the session and the cut it is forked from: until the segment has had a turn, a start forks again from them, as a spawned fork does. A fork of a whole conversation names no message, and its source may go on meanwhile, so it also keeps where the source's log stood (`from`, `after`, `logged`); made again (on a resume or a switch back), it is cut before the first message the source logged since, and if that log was rewound since, it starts from its own items. `stale` marks a session that went on past a rewind's cut: it is never resumed again.
- **A rewind** happens in place and runs as a switch does: it waits for the calls in progress, interrupts a running turn and drops the queue when asked to (the view asks to; it is refused otherwise), closes the harness and the items it left running, and plans the cut again with what they logged; a target that is no message of the user is refused before anything is interrupted. It writes the record first, with the segment that goes on pending, so that a host that ends before that session starts is resumed into the cut, never into a stale session. Then it cuts the log, leaves the items cut out of its state, tells the views (`conv.KindRewind`, after which a view takes the snapshot, and a remote view `ai.state`), and starts the session that goes on. The last turn's outcome and snapshot base are cleared. A rewind that cannot cut goes on with the harness it had.
- **A fork** makes a new conversation (`continued_from` the source, `forked`), its log the source's cut, and leaves the source alone; it is refused while a turn runs. It claims the source while it copies, as a switch does, so that the log and the record are of one moment. Its segments are the source's without their sessions, the last one forked as above on its first start, and it keeps the source's carried context. The view that forked ends and `devtools ai` opens the fork, the cut message in its composer.
- **Files are not touched.** The worktree stays as the cut turns left it; the view says so after a rewind.

### The index

The index lives in `internal/ai/index`.

**Sources**
- **Own records:** the segments map every harness session to its devtools conversation, so search results are deduplicated on the harness session.
- **Claude:**
  - A light parse reads the first and last 64 KiB of each `~/.claude/projects/*/*.jsonl`, through `LimitReader`.
  - Single records can be larger than a window (100 KB and more, verified), so a cut line at either edge of a window is dropped, and record types other than the conversation and its titles (`api-request*`, `attachment`, `queue-operation`, `cost-state` and the like) are skipped without decoding.
  - It extracts the title (SDK order), `cwd`, `gitBranch` and mtime.
  - Results are cached by path, size and mtime.
  - A second, bounded pass searches the full text of the sessions in the scope, newest first, so that the bounds and the cuts it reports are those of the scope: at most 8 MiB per file, 300 MB in total, 2 s.
  - The 2 s include the light parse that tells a session's cwd. The project directories Claude names after the scope's directories are listed first; the others only for half of the time then left, and the files that leaves unlisted are reported as a cut of their own, since they may hold a session of the scope whose cwd changed.
- **Codex:**
  - Listing and search use `thread/list` and `thread/search`, through a short-lived `codex app-server` or the host's own.
  - Codex's sqlite files are never read.

**Paths:** every `cwd` is made canonical with `filepath.EvalSymlinks` before comparing, because macOS reports `/tmp` as `/private/tmp`. A path that no longer exists is compared as written.

### Search scopes

The scopes follow the hub's scope bar:

| Scope | Matches conversations whose canonical cwd is |
| --- | --- |
| `worktree` | inside the current worktree |
| `project` | inside any worktree of the current project, found through `catalog` and `discovery` as the hub does |
| `directory` | inside a given directory; the default outside any project |
| `all` | anywhere on the machine |

**Default scope**
- Inside a worktree, `worktree` is the default.
- Outside any project, `directory` is the default, set to the current directory.

**In the picker**
- `tab` cycles through the scopes: `worktree`, `project`, `all`, plus `directory` when outside a project.
- The query is kept across scope changes, as in the hub (`hub/hub.go:396-399`).
- A live row shows its status glyph: `●` working, `◆` waiting on the user, `○` idle.
- From 120 columns a preview pane shows the last messages of the highlighted conversation of devtools, read from the end of its item log after a short debounce on a cancellable context (`tui.PreviewFunc`).
- `alt+x` pressed twice deletes the highlighted conversation of devtools with all its files (`store.Dir.Remove`, which refuses a running one with `ErrBusy`). A running, remote or foreign one is refused in the picker.

**Codex limits:**
- `thread/list` filters on one cwd only. It resolves symlinks of paths that exist, but returns each `cwd` as the thread was started with it; after a directory is deleted only that exact spelling matches (verified). For a deleted worktree devtools queries both the canonical and the literal path.
- For wider scopes, devtools lists with `searchTerm` and filters by path prefix itself, after making each returned `cwd` canonical.
- A thread is listed only after its first turn.
- `thread/search` searches every cwd. Its hits are filtered by scope, and the search follows Codex's cursor until enough hits are in the scope or a bound of hits read is reached, so that a narrow scope's hits are found behind those of other directories.
- `thread/read` with `includeTurns` answers with the whole thread in one line, 75.6 MB for 144 turns of 512 KiB (verified on 0.174.0 with a synthetic rollout), past the 64 MiB line bound. devtools reads the thread without its turns and pages them with `thread/turns/list` (`itemsView: "full"`, oldest first), which gives the same turns and items; `thread/items/list` answers "not supported yet" on 0.174.0.

## 6. Integration with devtools

### Agent kind

- Add `agent.AI = "ai"`.
- **`isAI`** matches only host invocations:
  - `devtools ai` with no subcommand or with a prompt.
  - `devtools ai resume <id>`.
  - The process is named `devtools` or `.devtools-wrapped`, or matches the argv forms of the installed wrapper.
- **Detection:** the harness runs in a session of its own (section 2), so the pane's foreground group holds only the host. The existing order in `kindOf` stays as it is.
- **Tracker:**
  - `source()` gains an `AI` case that uses reports only (`agent/tracker.go:99`).
  - `Report` applies reports for `AI` (`:140`).
- **Wire:** `proto.AgentAI` is added to `AgentEvent.normalize` (`proto/cross.go:206`), to `proto/state.go` and to `server/model/ops.go`.
- **Tests:**
  - A report arrives before the first poll.
  - A live upgrade happens while "needs you" is showing.
  - A cold restart happens before the first resume lookup.

### Status

- The host writes OSC 7501 `state=working`, `state=blocked` (a question is waiting) and `state=idle`.
- It sets the title with OSC 2.
- Outside devtools these sequences are harmless. Terminals ignore 7501 and show the title.
- Outside a devtools pane the host registers with the server of its machine instead (P6a, `internal/ai/host/register.go`), when one runs and `DEVTOOLS_AI_REGISTER` is not `0`:
  - a one-shot connection with no pane, claiming `ai-hosts`, made only when the process at the other end of the socket is of this user (`PeerUID == getuid()`, as for the host's endpoint): a peer of another uid is told nothing, logged once and not dialled again, and a peer whose uid cannot be read is logged once and dialled again later; a server whose welcome lacks `ai-hosts` is left alone after the welcome;
  - `ai.host {conversation, title, cwd, harness, status, since, pid}` at once and again on each change of status, title or harness, coalesced to the newest; a ping every 2.5 s, half the server's ping interval;
  - the server keeps one record per conversation (`proto.AIHost`, at most 256, each at most 8 KiB as JSON so that all of them take at most half of the wire's 4 MiB) as long as the connection lasts, never saves it, and sends it only to clients that claim `ai-hosts`; a connection whose conversation another connection registered after it is refused every later report, and the bridge marks every hello it relays remote, so a host of another machine is never taken for one of this machine;
  - the host dials again after 1 s, doubling to 30 s, when the connection ends while it runs (a restart, a live upgrade), and closes it when it stops, which removes the record. A headless host keeps its registration; a host in a pane never registers.
- The hub lists each record in the agents scope as an agent of the kind `ai` with no pane, and `agents --json` prints it with its `conversation`. Picking it jumps nowhere: the hub says `Runs outside devtools: devtools ai resume <id>.`, and a footer too narrow for the words cuts the words before the command first, then all but the command, and at last the command at its start, so that the id stays whole. A record without a title is named by the base of its directory with its control characters taken out.

### Resume

`resume.AI` reads `<state>/ai/run/<pid>.json`:
- `Valid` checks the id pattern.
- `Command` returns `devtools ai resume <id>`.

The host resumes the last segment's harness session.

### Server

Nothing: a spawned conversation needs no pane (section 2, "Launchers").

### Unchanged

The hub, `agents --json` and the server's keep-awake follow from the tracker. Outside a devtools pane the host holds its own keep-awake lock, through the code `platform` already has for the server; inside one it holds it only for the work its status does not show (background agents past their turn, a switch's hidden summary), and the hub and `agents --json` learn of it from its registration (see "Status"), which the tracker takes no part in.

### mux

Nothing: spawning never depends on a multiplexer (section 2, "Launchers").

### CLI

The commands live in `internal/cli/ai.go`.
- `devtools ai` itself needs no multiplexer and is listed in `noMultiplexer` (`cli/features_test.go:445`).

```sh
devtools ai [--harness claude|codex] [--model m] [prompt]
devtools ai resume <id>    # attaches to a live host, else resumes
devtools ai list|search [query] [--scope worktree|project|directory|all] [--dir d] [--live] [--json]
devtools ai read <id> [--json]
devtools ai send <id> <text>
devtools ai harnesses [--check]
devtools ai mcp            # stdio MCP server; started by the harness
devtools ai host <id>      # headless host; started by a spawn, hidden
```

### Config

Two directives: `ai-harness`, and `ai-spawn <depth> <per-conversation> <per-machine> [<per-minute>]`, whose optional fourth number is the spawn rate (section 9: every limit is configurable; a line of three leaves the rate at its default). Each needs:
- a `Config` field and a `parse` case
- `directiveRows`
- README text
- `nix/config-text.nix` and `nix/home-module.nix`
- a nix test

### Import and source rules

- `internal/client/screen` moves to `internal/screen` (a trial move in P0 built and passed). The rules that name it move with it:
  - The rule 1 fixture at `testkit/rules_test.go:441-464` uses the canvas as its forbidden import; it names another client package instead.
  - `rowsDir` in `screen/render_test.go:18` loses one `..`.
- Rule 3: `Only` += `devtools/internal/ai/tui`. `internal/widget` does not import bubbletea. It draws on `screen` and takes input events in its own types.
- Rule 6: `screen` and `widget` import no devtools package except `screen`, `ui` and `syntax`.
- Rule 5 is unchanged: the pseudo-package `C` only in `internal/vt`. `internal/syntax` needs no `import "C"`, because the grammar bindings hand it a pointer (verified).
- New rule 16: the tree-sitter modules (`github.com/tree-sitter/...`, `github.com/tree-sitter-grammars/...` and `github.com/mattn/go-pointer`) are imported only by `internal/syntax`.
- Rule 1: `Deny` += `devtools/internal/ai/...` and `devtools/internal/screen`, so the server stays free of the canvas after the move.
- New rule 14: `internal/ai/...` imports none of mux, backend, server, client or hub.
- New rule 15: `internal/ai/harness/...` imports only the stdlib, `session` and `internal/ai/harness`.
- `execAllowed` += `devtools/internal/ai/proc`.
- The network rule is unchanged.

### README

- Add a section "AI conversations" and a `### ai` section.
- Add the config lines.
- State plainly that both harnesses run with every permission (section 9).

## 7. Tools for the model

The tools come from the stdio MCP server, under the name `devtools`.
- Inputs are strict: unknown fields and ambiguous combinations are refused.
- A conversation is addressed by a typed reference `ref = {source: devtools|claude|codex, id}`.
- `/copy-ref` in the view copies the text form of a conversation's ref, `devtools:<id>`, for the user to paste into a message to another conversation; the server's instructions tell the model to read it with `conversation_read`.
- Every result names its machine.

**Read-only (P2)**

| Tool | Input | Output |
| --- | --- | --- |
| `conversations_search` | `{query?, scope?: worktree\|project\|directory\|all, dir?, harness?: claude\|codex, live_only?, limit? ≤ 50, cursor?, machines?}` | `{scope, conversations: [{ref, harnesses, title, snippet?, cwd, worktree, updated, parent?, live, status?, machine, local, also_on?}], next?, notices, untrusted, machines?}`. Snippets are untrusted. |
| `conversation_read` | `{ref, mode: summary\|transcript, from_turn?, max_bytes? ≤ 262144}` | `{ref, title, cwd, segments: [{harness, session?, model?}], turns: [{turn, role, harness, text, tools: [{name, brief}]}], truncated, next_turn?, untrusted: true}` |
| `harnesses_list` | `{}` | `{harnesses: [{harness, available, version?, logged_in, provisional?, models: [{id, efforts}], error?}]}` |

The default `scope` is the caller's worktree, or its directory outside a project.

**Spawn and results (P3)**

| Tool | Input | Output |
| --- | --- | --- |
| `conversation_spawn` | `{harness: claude\|codex, prompt, model?, effort?, title?}`. It runs in the caller's worktree, in the background, as a subagent. | `{ref, turn, harness, depth, machine}` |
| `conversation_status` | `{ref, turn?}`. It never blocks. | `{ref, status: working\|needs_you\|idle\|ended\|unknown\|unavailable, turn, turn_status?: ok\|interrupted\|failed, error?, final_message? (bounded), final_truncated?, usage?, pending_question?, live, note?}` |
| `conversation_wait` | `{refs[1..16], turn? (one ref only), until: done\|any\|needs_you, timeout_s ≤ 600}` | `{until, timed_out, conversations}`, the status of each ref. A ref still running at timeout reports `working`; one whose host runs but cannot be asked reports `unavailable`, which never counts as done. |

A ref of these tools, and of `conversation_send` and `conversation_interrupt`, is `{source: devtools, id}`.

**Wider tools (P5)**

| Tool | Input | Output |
| --- | --- | --- |
| `conversation_send` | `{ref, text, delivery: queue\|steer}`. Only to descendants. `now` is not offered: interrupt, then send. An ordinary message: it does not answer a `pending_question`. A send or interrupt whose answer is lost (timeout, closed connection) is reported as of unknown outcome, never as not done. | `{ref, turn, delivery, machine}` |
| `conversation_interrupt` | `{ref}`. Only to descendants. Messages queued for the target are kept. A turn its harness did not stop for an earlier interrupt is ended by ending the process, the session resumed (Interrupt). | `{ok, ref, machine}` |
| `conversation_spawn` (extended) | Adds `worktree?: {project, branch, from?}`, made with `devgit.AddWorktreeContext` under the project's root, or reused when that worktree is on that branch; `continue_from?: {source: devtools\|claude\|codex, id}` (carried context, section 5); `fork?: bool` (with `continue_from`); `preset?: review` with `review_base?: main\|upstream\|uncommitted` (main by default; `prompt` becomes optional, the focus); and `notify?: bool`. `fork` without `continue_from` or with `preset`, `review_base` without `preset`, and `notify` from an external caller are refused. | Adds `worktree?: {project, worktree, path, branch, created}`, `continued_from?`, `forked?` or `carried?`, `preset?` with `review?: {base, branch?, base_commit, files, insertions, deletions, truncated}`, and `notify?` |
| `worktree_diff` | `{project, worktree?, base: main\|upstream\|uncommitted\|last_turn, max_bytes? ≤ 262144}` | `{project, worktree, path, base, base_ref, last_turn?: {conversation, turn, started}, stat, diff, files, insertions, deletions, truncated, untrusted}` |
| `worktrees_list` | `{project?}` | `{project?, worktrees: [{project, worktree, path, branch, detached?, changed, ahead, behind, upstream?, error?}], truncated, notices?, untrusted}` |

- `send` and `interrupt` reach only strict descendants of the calling conversation, following the parents of the records. The caller itself, its parent, a sibling, another parent's child and every conversation of an external caller are refused before anything is dialled.
- `worktree_diff` diffs from the base to a fresh snapshot of the worktree, so untracked files that are not ignored count. The patch is 32 KiB by default; `files`, `insertions` and `deletions` count the whole diff.
- `last_turn` is the snapshot the host takes before a message starts a turn from idle (`turn_base`), whatever its `delivery`: a message sent with `queue` or `steer` to an idle conversation starts a turn at once and takes a new base. A message steered into a running turn or queued behind it, and a slash command, take none, so a steer leaves the base of the turn it joined. The base is the caller's own when the caller lies in that worktree and its snapshot's `top` is that worktree, and otherwise the newest of the records whose `top` is that worktree. With none, the tool says there is no recorded turn there; when the record listing was cut at its bound, it says the latest turn could not be determined.
- `worktrees_list` counts tracked files with changes in `changed`, and lists the caller's project by default, or every project outside one. Its `upstream` is the tracked branch, else `origin/<branch>`, and `worktree_diff` with `upstream` takes the same. Both tools refuse a worktree git does not take for a checkout of its own (its top level is another directory), and keep names, paths and git's messages inside the fence, in errors too.

### Turn semantics

- `spawn` and `send` return the `turn` they started, and `status` and `wait` answer for that turn. A wait can never return the previous turn's answer.
- A steer returns the turn it joined. For Codex that is the running turn's id; for Claude it is the message's own ref, which the running turn's `result` covers.
- `final_message` is the turn's last agent message: `phase: final_answer` for Codex, `result.result` for Claude. A message steered into a running turn shares that turn's result.

### Left out

- **`notify_user`:** the status already comes from turn state, and a notification the model starts invites noise.
- **Reading other panes' agents:** they cannot be reached, and screen text is a channel for prompt injection.

### Timeouts

- The tool timeout for `devtools` is 15 min in both harnesses: `tool_timeout_sec = 900` for Codex, and `MCP_TOOL_TIMEOUT=900000` in claude's environment. The Claude variable applies to every MCP server of that process.
- P0 found no short default in either harness: a 610 s call succeeded in Claude and a 75 s call in Codex. Both are set explicitly anyway.
- `conversation_wait` blocks at most 10 min; the model calls it again.

## 8. TUI

The TUI is a full-screen UI with panels, cards, a sidebar and dialogs, not a stream of text. This needs a layout and widget layer of its own, and it lives in devtools. The layer is drawn on the cell canvas devtools already has.

### Rendering stack

| Layer | Package | What it does |
| --- | --- | --- |
| Terminal I/O | bubbletea v2 | Keyboard (kitty protocol), mouse, paste, focus and resize input; diffing frames to the terminal. The hub already does this (`hub/standalone.go:163`). `tea.Raw` carries the image escapes. |
| Canvas | `internal/screen` (moved from `internal/client/screen`) | A grid of cells with styles, hyperlinks, wide graphemes, sub-canvases and painter's order. It is already used by the client and the hub. It moves so that `ai/tui` can import it without importing `client`. The import rules are updated to match. |
| Layout and widgets | `internal/widget` (new) | An element tree with layout, painting, hit testing and scrolling. |
| The AI UI | `internal/ai/tui` | Model, update and widgets specific to conversations. |

**Why not a renderer that writes to the terminal itself?** Writing escapes to the terminal and diffing frames are solved problems, already proven in the hub. What is missing is everything above the cell grid: layout, wrapping, widgets, hit testing and scrolling. That is where the custom code goes. The canvas stays independent of bubbletea. If profiling ever shows tea's frame diffing to be the bottleneck, the output stage can be replaced without touching a widget.

P0 measured the stack with 5,000 transcript items at 120x40 and 240x70: a frame is built (layout, paint and `Canvas.Render`) in about 1.1 to 2.3 ms p50, and tea's diff takes 0.3 to 0.9 ms p50. Rendering the canvas into `tea.View` is new (the hub builds its view from a string), and P0 checked it through the ghostty engine.

In real windows (P1, by hand, 5,000 items at 200 deltas per second) the view keeps 60 fps at 120x40 and 240x70 in Ghostty and in kitty. Ghostty takes a frame in within about 0.5 to 0.6 ms p50; kitty answers after about 4.2 ms, most of it its own `input_delay` of 3 ms (`docs/ai-p0-results.md`, section 4).

**What the output stage needs (verified in P0)**
- **tea calls `View()` after every message, not once per frame.** Streamed deltas are therefore batched into one message per frame, and `View()` returns its cached string when nothing changed. Batching cut CPU by about 40 %. The frame rate is 60; 120 doubles the writes for nothing.
- **Widths.** The canvas measures with `ansi.GraphemeWidth`. tea measures the same way only when the terminal reports mode 2027, as the ghostty engine of devtools panes and Ghostty do; otherwise it uses `WcWidth`, and VS16, skin-tone and ZWJ emoji take a different number of cells. When 2027 is not confirmed, `widget` draws a cluster whose two widths differ as `U+FFFD` padded to its canvas width.
- **Rows with wide cells are written again on every frame** by ultraviolet, even unchanged: 2 to 7 KB per frame instead of 11 bytes. It works; the cause is probably ultraviolet's `cellEqual`, which merits an upstream report. In P4 a newer ultraviolet was found (`v0.0.0-20261204153200-39a299002c94` against `v0.0.0-20261008173134-6b8d4baf91b4`) and not taken (`docs/ai-p0-results.md`, section 6). Half-block images and kitty placeholders have no wide cells and are not written again.
- Widgets overwrite their cells in place. Clearing first makes every row dirty in the canvas's row cache.

### `internal/widget`

**Element tree**
- Each frame the model builds the tree.
- Layout results are cached by element key, width and content version, so an unchanged transcript item is neither measured nor wrapped again.
- A streaming item caches its layout per paragraph, so a delta lays out only its last paragraph again. Laying out the whole growing item on every delta was most of the cost in P0.

**Layout** (a subset of flexbox)
- Rows and columns.
- Fixed, fill and fit sizes; minimum and maximum; gap; padding; alignment.
- Borders: rounded, thin, thick or none, each with an optional title.

**Text**
- Spans with style and link.
- Wrapping by grapheme width, using the canvas's measurement. Words break at spaces, and long tokens break anywhere.
- Text can be truncated with an ellipsis.
- Control characters are stripped from foreign text.

**Scroll views**
- Scroll views are virtualized: only visible children are laid out, and the heights of the others come from a cache per width.
- The scroll position is anchored to an element and a line within it. On resize the visible items are laid out first at the new width (about 2 to 3 ms in P0), and a reader stays at the same place, or at the bottom when they were following the stream. The heights of the other items are estimated and measured later in slices between frames; a full pass over 5,000 items takes about 40 ms, which would drop a frame.

**Overlays**
- Dialogs, menus, toasts and tooltips are painted last.
- An overlay traps focus.

**Input**
- A hit map from the layout's rectangles routes clicks, wheel events and hover to elements.
- A focus ring handles keyboard navigation.

**Text selection**
- The alternate screen takes the terminal's own selection away, so the transcript has a selection of its own: drag, or the keyboard.
- The selection is copied with OSC 52, through the window's clipboard path inside devtools.

**Animation**
- Spinners and elapsed timers tick only while something is running.
- Frames are coalesced to at most 60 per second, and streamed deltas are batched per frame.

**Images**
- The images of a user message (`Item.ImagePaths`) and of a Codex `imageView` (its path) are drawn under the item, at most a third of the screen's height tall and the item's width wide, scaled down and never up, keeping the aspect of a cell (one pixel across and two down per cell).
- Outside devtools, in a terminal that answers the kitty graphics query and is known to draw Unicode placeholders, images use kitty graphics with Unicode placeholders. The image is sent once through `tea.Raw`, and the placeholder cells go through the normal cell diff (verified, including a replay through the ghostty engine).
  - The view sends the query (`a=q`, an image of one pixel), XTVERSION and DA1 together as it starts; kitty is used only when the query's answer comes before DA1's and XTVERSION named kitty 0.28 or later (`kitty(0.35.2)`) or Ghostty 1.0 or later (`ghostty 1.1.3`). The query's OK says nothing of virtual placements (`U=1`): older kitty, WezTerm and Konsole take kitty images without drawing placeholders, and `q=2` would hide every error. An embedded engine answering `libghostty` does not count either: a multiplexer built on it may keep no images. The answer reaches `Update` as ultraviolet's `KittyGraphicsEvent` (`tea.Msg` is `uv.Event`), so `ai/tui` imports ultraviolet; besides it only the client does, for the colour scheme reports of the outer terminal (import rule 3).
  - A placeholder carries its image's id in its foreground colour, so kitty is used only on a terminal that reported 24-bit colour; a smaller profile would round the id.
  - A `tea.Raw` from `Init` is written before the alternate screen is entered. The transmit (`a=T,U=1,q=2`) is therefore sent three frames after a frame drew the image's cells, and again after the program comes back to the screen (`tea.ResumeMsg`), because kitty may keep images per screen. A new size in cells is a new image (its own id and transmit), at most four sizes per image.
  - Images over 4 KB are sent in chunks of 4,096 bytes of base64 (`m=1`, the last `m=0`).
  - An image is freed (`a=d`, `d=I`) when the cache lets it go: when no item shows it any more, or when its pixels or one of its sizes are evicted. Every image kitty has is freed before the view quits: bubbletea leaves the alternate screen before it writes what `tea.Raw` queued, so the quit waits three frames after the frees were taken, and only when there were images to free. A terminal may keep a screen's images past leaving it, and the next view's ids start at the same number.
  - The PNG of a transmit is made on a goroutine and handed back to `Update`, which writes it only if its image is still kept; one let go meanwhile is never sent and needs no free. Every kitty command goes out through one queue, one `tea.Raw` at a time, the next once `Update` saw the last come back as a `tea.RawMsg` (bubbletea hands the model a Raw after it queued its bytes): Raws of commands that run at once arrive in any order, and a free must not overtake the transmit of its image.
  - The ghostty engine (libghostty-vt 1.0.1) answers the query with `OK` before DA1, as kitty does (P4). Inside a devtools pane the view therefore asks only when the pane's server passes images on: `tui.Options.InPane`, which the cli sets from `host.InPane()`, and `tui.Options.PaneGraphics`, which it sets when the server's welcome to one one-shot hello (`backend.ServerCaps`, bounded to 1 s) lists `proto.CapGraphics`; any failure leaves it off. With it the view runs the same probe as outside, and the pane's XTVERSION answer `devtools <version> <host>` counts as drawing placeholders (`graphics.DrawsPlaceholdersIn`), there only. Such a server answers the query only while a window that draws images shows the pane and no window that draws none does (P6b; a window claims graphics only when its terminal draws placeholders and reports 24-bit colour, since one that claimed them without drawing would show the placeholders as blanks), so a pane shown in a plain terminal, alone or beside a graphics window, answers DA1 alone and draws half blocks. The windows of a pane change while the view runs, so in such a pane it asks again when the pane says that its answer changed (the view enables mode 2031 with its first query, and the pane repeats the colour scheme report then; a server without `proto.CapGraphicsReport` does not, and there the view asks 2 s after each DA1 answer) and follows the latest; a change of mode draws every image anew and, from kitty, frees what it sent (review of P6b: a view that decided once kept placeholders after a reattach from a plain terminal, which showed them as blanks). An older server answers OK from its engine but lacks the capability, so it never gets placeholders. The 24-bit requirement stays: a pane's `COLORTERM=truecolor` gives it.
- Everywhere else, including inside every devtools pane whose server does not pass images on or whose window does not draw them, images are drawn with half blocks (U+2580, the upper pixel as foreground and the lower as background): in true colour on a terminal that reported 24-bit colour, else in the nearest of the 16 colours. A terminal without colour, a locale that is not UTF-8, a file that cannot be read or decoded, and WebP (the standard library has no decoder, and the view takes no module for it) show the image's chip, `[image name]`.
- Item paths are foreign: a file is read as a regular file only, without following a symlink in its last element or waiting on a fifo, at most 20 MiB, and decoded only when its header gives at most 24 Mi pixels and an estimate of what the standard library's decoder allocates for it, from its header, is at most 128 MiB. Pixels alone do not bound that: a PNG of 16 bits a channel takes 8 bytes a pixel, and two buffers of a whole row, so one row of 16 Mi pixels costs 384 MiB; a progressive JPEG keeps 256 bytes of coefficients per block. Reads and decodes run beside the screen, two at a time; the pixels of at most 16 images are kept, at most 768 pixels on their longer side (more only while one frame draws more, until a frame draws fewer), and an image is read again when it is drawn again. A half-block image is as many pixels tall as its scale gives: the lower half of the last row of an odd height is left to the ground. A static image is not written again on later frames (P4: a key's frame was 18 bytes).
- Inside devtools, real images need the multiplexer to pass graphics through. **Built in P6b, on 2026-12-11** (section 10): each pane's server keeps the pane's kitty images (`internal/graphics.Store`, fed by `vt.Options.OnGraphics`) and sends them to the windows that claimed `proto.CapGraphics` (`image.put` in chunks of at most 1 MiB, `image.place`, `image.del`, `image.resend`); a window claims graphics only when its terminal named kitty 0.28 or later or Ghostty 1.0 or later, answered the kitty query before DA1 and reports 24-bit colour, and it passes each image on under an id of its own (from 0x100, per pane and program id) with its placeholder cells rewritten to that id. A window that falls behind keeps at most 192 MiB of image messages waiting in its fleet; past that they are dropped, the window frees every image, and the fleet asks again (`fleet.ImagesLost`); a resend asked for while a switch runs goes out when the view stays. A window writes no kitty command until bubbletea has entered the alternate screen, three frames after the start or a resume (bubbletea v2.1.1 writes what a `tea.Raw` queued before the frame of its tick, and enters that screen with its first frame); it frees its images on `SIGTERM` too (a filter turns bubbletea's `QuitMsg` into the client's own quit); it gives back the ids of images its terminal does not hold and no cell of the pane names, never handing out an id outside twice; it bounds the image messages it holds for a pane not yet shown by count as well as by data, and past either frees everything and asks again once the state is read; and it drops its images when the server showed another view between two of the same session (`fleet.Update.Anew`). A pane spawned again has every image the window holds of it deleted before the new store's images are sent, since the new store counts its gens anew. The guard's query goes out under a fresh id above 2^24 and only within the probe's deadline, writes included. So `devtools ai` in a pane draws placeholders while such windows alone show the pane, from its next probe on (above), and half blocks otherwise. Only Unicode placeholders are passed: direct placements, file media, image numbers and a cell's placement id are not. The e2e tests drive it through a fake outer terminal that records every kitty command (`internal/e2e/graphics_test.go`); no real kitty or Ghostty window has drawn a pane's image yet (section 10, P6b followups).

### Widgets

| Widget | What it shows |
| --- | --- |
| Message block | User and agent messages, across the whole width beside the sidebar (the reading column has no maximum width). Markdown is rendered with headings, lists, quotes, tables, inline code and links. |
| Code block | Syntax highlighting with tree-sitter (see "Syntax highlighting" below). The language name of the fence picks the grammar. A block with no grammar is drawn plain. |
| Turn | Results first. A turn that ended shows its prompt, one fold line under it, the cards of its agents and workflows (one line each, the way into their views) and its result: the final answer, or for a turn cut short its last message, or for a turn without a message its last item (a failed command, which a view attached after the turn ended sees as well); a failed turn keeps its error row while the view that saw it fail lasts, and then the error row stands for that last item. A fold line keeps up with an item that changes in place (a command that finishes). Everything else of the turn (tool cards, commands, file changes, reasoning, plans, the commentary between tools) is a step in the fold. The fold line says what the turn did: how many files it read or searched, commands it ran, other tools it called, web searches and agents, how many of its cards failed (in the error colour), the base names of the files it changed with the lines their diffs added and removed (the first three, then how many more) and their total when there are several, and how long the turn took when the view saw it end (neither the host nor the item log keeps the length of a turn, so a turn that ended before the view attached shows none); a turn whose steps are only reasoning and commentary says how many steps it has, and a turn without steps has no fold line. On a short line the parts that tell least go first: the reads, the tools, the web searches, the agents, the names of the files, then the commands and the time; the failures and the total go last. While a turn runs the fold line is its activity (a spinner and what runs now) and how long the turn has run, from when the view saw it start or, for a view attached later, from the host's start of its oldest running item; its running agents' cards show what they do, and its newest message streams. A fold opens per turn and stays as it was across redraws and resizes; new turns start folded. A click on the fold line, `ctrl+o` for the newest turn, or `enter`/`space` on the turn's prompt or result in the line cursor opens or closes it, and the search opens the fold of its match. An agent's view is folded the same way; a workflow's overview is not. |
| Tool card | A one-line header with an icon, the tool, its argument, a status (spinner, tick, cross, interrupted), the lines a file change's diffs add and remove, and its duration. A click, or `enter` or `space` on it in the line cursor, expands it. An open card caps its parts (40 lines of a text, a panel of output or diff, 2000 lines of a diff) and says how many lines it leaves out; `e` on it in the line cursor, or a click on such a line, shows it whole, and `e` again shows it capped. A card whose item a remote view got cut to fit the wire (`Event.Truncated`, `StateReply.Cut`) says `Cut to fit the connection`, open or closed; `e` or a click on that line reads the item whole with `Conversation.Item` once it no longer runs (a running item would fold its later deltas in twice). |
| Command output | ANSI colours kept, using the canvas's SGR reader (`screen/text.go:92`), with a capped height and its own scrolling. |
| Diff view | Unified diff on narrow screens, side by side from about 120 columns, with highlighted changes within a line. |
| Plan and todo list | A checklist that updates live. |
| Question card | Options as buttons, multi-select, a free-text field. Requests are asked one at a time, the oldest first; the card's title counts the requests waiting behind it (`+2 waiting`) and names the agent that asks a question when one of the agents does. A digit picks the option of its number, `[` or `shift+tab` goes back to the question before with its answer kept, and `ctrl+x` declines without interrupting: a question with no answers, an approval with its choice that leaves the turn running (`deny`, `decline`, `denied`), and on claude with a reason of one line (`Answer.Message`, added to the deny message; an older host ignores it). A card whose harness exited or whose conversation ended, or whose answer found the request no longer open, stays grayed out with why and takes no answer until enter or `esc` puts it away. |
| Status bar | Harness, model and effort; the usage limit while it is high or reached ("usage 85%", "limited until 14:30"); a context gauge; tokens, plus cost for Claude; queued messages; worktree or directory. |
| Children sidebar | Live children with harness, status and title (section 2). It can be toggled and is hidden on narrow screens. |
| Harness-switch divider | Names the harness and model taking over. |
| Pickers | Harness and model; conversations, with the scope bar of section 5. |
| Command palette | The `/` menu: harness commands plus `/harness`, `/model`, `/compact`, `/rewind`, `/fork`, `/resume`, `/copy-ref`, `/keys`, `/q`. |
| Toasts | Notices, retries and errors. |

Every word is in `ui/words.go`, and colours come from the `ui.Theme` roles. Every glyph has an ASCII fallback.

### Syntax highlighting

Code is highlighted with tree-sitter in package `internal/syntax`. It is used for:
- markdown code blocks
- diff views, where the file extension picks the grammar
- the contents of Write and Edit tool cards

**Bindings and grammars.**
- The bindings are `github.com/tree-sitter/go-tree-sitter` (v0.25.0 in P0, with `github.com/mattn/go-pointer`). They need cgo, and build in the Nix dev shell (verified).
- Each grammar comes from its upstream Go bindings, which carry their C sources, so no build step is added outside Go. The import path is `github.com/tree-sitter/tree-sitter-<lang>/bindings/go`; the module to require is `github.com/tree-sitter/tree-sitter-<lang>`.
- The starting set: Go, Rust, Python, JavaScript, TypeScript and TSX, JSON, YAML, TOML, Bash, C, Lua, HTML, CSS, Markdown and Diff. Fence aliases are mapped, for example `sh` and `zsh` to Bash, and `ts` to TypeScript.
  - P1 dropped three of the planned grammars. Nix has no Go bindings upstream (`nix-community/tree-sitter-nix` has neither `bindings/go` nor a `go.mod`), and binding it in `syntax` would need cgo outside `vt`. SQL (`DerekStride/tree-sitter-sql`, 13.5 MB stripped) and C++ (3.5 MB) were dropped for their size (see "Cost"). Their blocks are drawn plain.
  - Some grammars live outside `github.com/tree-sitter`: YAML, TOML, Lua, Markdown and Diff in `tree-sitter-grammars`. Markdown v0.5.1 is the last version with Go bindings; its block and inline grammars are two, and the inline grammar parses each inline node of the block tree on its own. Diff v0.2.0 declares its module path as `github.com/tree-sitter/tree-sitter-diff`, so `go.mod` requires that path and replaces it with the real repository.
  - `go mod vendor` leaves out the C sources (they lie outside the binding package), so the flake builds with `proxyVendor = true`.
- `go:embed` cannot reach a grammar module's `queries/highlights.scm`, which lies outside the binding package (verified). Each query is therefore copied to `internal/syntax/queries/<lang>/highlights.scm`, with the grammar's version noted, and embedded from there. Inherited queries are concatenated in the order of the grammar's `tree-sitter.json` (TypeScript after its own patterns takes JavaScript's, TSX also JSX's).
- go-tree-sitter evaluates `#eq?`, `#match?` and `#any-of?` (and their negations). It parses `#is-not? local` and `#set!` without evaluating them; the queries' only uses are annotated (JavaScript) or left out (Diff's `priority`), and a test fails on any other.
- Grammars and queries are listed with their licences in `THIRD_PARTY_NOTICES.md`.
- Without cgo (the cross vet runs with `CGO_ENABLED=0`), a `//go:build !cgo` stub, like `internal/vt/nocgo.go`, returns no spans, so every block is drawn plain.

**Capture names map to theme roles.**
- Each capture maps to one of the `ui.Theme` roles plus an attribute, by its longest matching prefix. For example: `keyword` maps to accent, `string` to strong, `comment` to comment, `function` to strong and bold, `type` to accent and italic, and `constant` and `number` to warning.
- `variable`, `operator` and `property` keep the default style. Upstream queries capture most identifiers as `variable`, so colouring them would colour almost everything.
- Captures overlap, such as `string` and `escape`; the innermost wins.
- Two captures of the same range tie. Upstream queries are written for two rules: older ones (Go, JSON, TypeScript) put the specific pattern first, newer ones (Python, YAML) put the catch-all first, because tree-sitter-highlight let the first pattern win before 0.22 and the last one since. So a capture of a pattern with context or a predicate beats one of a bare node pattern such as `(identifier) @variable`; then a capture that is not `variable`, `property`, `operator` or the like beats one that is; then the later pattern wins.
- In the palette tier only the 16 colours are used. Highlighting stays readable on light and dark backgrounds.

**API.**
- `syntax.Highlight(lang string, src []byte) []Span` returns styled byte ranges.
- A `syntax.Doc` keeps the tree. A code block that is still streaming appends text through tree-sitter's `Edit` and is parsed again incrementally, not from scratch, and only the appended range is highlighted again: from the start of the line the append began on, or from the start of the first range `ChangedRanges` reports, whichever is earlier (without the second, identifiers that become calls and strings that close are drawn wrong). In P0 that took about 35 to 70 µs for the parse and 6 µs for the highlight per appended line, so a streaming markdown code block is highlighted on every frame.
  - The edit starts at the first error or missing node of the old tree, not at its end, so the error recovery of unfinished text is never reused: reused, it kept a Rust string that the next append closed unhighlighted, where a fresh parse highlights it. The result equals a full parse span for span; a plain `Doc` (over the bounds, past its budget, or without a grammar) keeps only the length of its text.
  - Measured in P1 (Apple M4 Pro, a line appended inside a Go function that is still open): 55 µs per line for a block of 150 lines, 180 µs for 2,000 lines, of which about half is the parse and a third `ChangedRanges`. A full parse and highlight of 2,000 lines takes 7.4 ms.
  - The cache of `Highlight` keeps the Docs of the most recent results (8 at most, 1 MiB of text between them). A source that only grew since is appended to the Doc of its prefix, so the TUI can call `Highlight` with the whole block on every frame.
  - go-tree-sitter v0.25.0 routes every allocation of the C library through a Go callback; its master branch calls `malloc` directly, which P1 measured at 20 to 40 % less per append. It also keeps one go-pointer entry per `ParseWithOptions` (and its master of November 2025 still does) and leaks the C buffer of every match of `QueryCursor.Captures` (`syntax` uses `Matches`). Both are worth reporting upstream. The first never frees the options of a parse nor the byte go-pointer allocates for it, and markdown parses once per inline node (350 entries for 50 Docs of the Go sample and 50 of the markdown one), so `syntax` does not call `ParseWithOptions` (below).
- go-tree-sitter sets no finalizers. Every parser, tree, query and cursor is closed explicitly, and the cache closes a `Doc`'s tree when it evicts it.

**Bounds and caching.**
- Results are cached by language and content hash.
- A parse gets a timeout of 50 ms and source of at most 1 MiB. Beyond either, the block is drawn plain.
  - The timeout uses `SetTimeoutMicros` with `ParseWith`, which tree-sitter checks at the same point as a `ProgressCallback` but which hand go-pointer no handle. Both are deprecated and go in 0.26; a move to 0.26 has to bring back the `ProgressCallback` with a release of its handle (`TestAParseLeavesNoHandleBehind` fails otherwise).
  - Tree-sitter checks the timeout only after 100 parser operations, so a short parse never does: `syntax` also checks the deadline before each parse and after it, and drops a tree that ended late. The parse of a markdown block and of all its inline nodes share one budget.
  - A full parse of 1 MiB took 133 ms for Go and 65 ms for Python, so in practice Go blocks over about 400 KB are drawn plain.
- A parse that fails gives plain text, never an error on screen.

**Rules.**
- Rule 5 stays as it is; new rule 16 allows the tree-sitter modules only in `internal/syntax` (section 6).
- `syntax` imports no devtools package except `ui`, so it stays at the bottom of the graph.

**Cost.**
- Stripped, the core adds 0.21 MB, the Go grammar 0.23 MB and the Python grammar 0.45 MB (P0). Core, Go and Python together add 7 %.
- P1 measured every grammar of the planned set (stripped, darwin/arm64, each alone with the core): SQL 13.5 MB, C++ 3.5 MB, TypeScript and TSX together 2.9 MB (one binding package), Bash 1.4 MB, Rust 1.1 MB, Markdown block and inline 0.79 MB, C 0.66 MB, Python 0.48 MB, JavaScript 0.43 MB, Go 0.25 MB, YAML 0.22 MB, the core 0.20 MB, CSS 0.15 MB, Lua and Diff 0.08 MB each, TOML and HTML 0.03 MB each, JSON 0.02 MB.
- The whole planned set made `cmd/devtools` 37.8 MB instead of 12.0 MB stripped (+215 %). SQL and C++ were dropped; the set as built adds 8.9 MB (12.0 to 20.9 MB stripped, +74 %). The next candidates, if that is still too much, are Bash, Rust and C.
- A cold build compiles the C sources once: about 4.5 s of wall time (34 s of CPU) more than the package's Go dependencies on an M4 Pro.

### Composer

- The composer is a multi-line editor of our own, built on `widget`. It grows up to a third of the screen.
- The composer has vim's two modes. It starts in insert mode, where keys type, `enter` sends, and `shift+enter` or `alt+enter` starts a new line; `esc` goes to normal mode. Normal mode has vim's motions (`h j k l w b e W B E 0 ^ $ gg G`), operators (`d c y` with a motion, `dd cc yy D C x X s S r p P`), counts (at most 9999), and undo and redo (`u`, `ctrl+r`); a paste is one change to undo in normal mode, and a put that would make the draft hold more than eight images, or a counted put of more than 1 MiB, changes nothing; `i a I A o O` go back to insert mode. The cursor is a bar in insert mode and a block in normal mode, and the status bar names the mode. `k` on the first line goes up into the transcript (see Keys), `:` opens the palette over the draft, which comes back after the command or at once on `esc`, and `:q` quits. `ctrl+j` is pane navigation inside devtools (`client/keys/table.go:59`).
- `@` completes paths.
- `/` opens the palette.
- In insert mode, up on the first line of an empty composer recalls the conversation's earlier messages (its user items, notes of devtools left out), newest first, and down walks forward and finally back to the draft in progress; a recalled message of several lines moves between its lines first, and an edit makes it a draft. Normal mode does not recall: `k` on the first line goes up into the transcript.
- A send that fails puts its message, text and image chips, back into the composer, or in front of what was typed since with a blank line between; a send a second `ctrl+c` dropped during a switch is not put back.
- The draft of each conversation is written to `<state>/ai/drafts/<id>.json` (0600, atomically) a second after its last change and when the view closes, and removed when the composer is emptied. A view reads it when it opens the conversation; the draft a fork hands its view takes precedence. Two views of one conversation write over each other, the last write winning. A send of the composer that has not started when the view closes (one held behind a switch) is never made then, and its message goes in front of the draft written. A draft keeps a conversation that never had a message in the conversation picker (`store.Dir.Empty`). `store.Dir.Remove` deletes it with its conversation, and the cleanup removes the old drafts of conversations without a record.
- `/title <title>` renames the conversation (`ai.title` over the endpoint): the host keeps the first line, cut as a first message's title is, in the record, and every view gets a title event. `/title` alone shows the title.
- Typing while a turn runs queues the message; `ctrl+s` steers.
- Images:
  - A pasted image path, which is what `prefix ]` pastes, becomes an image chip.
  - `ctrl+v` reads the clipboard through `platform.Clipboard` and `clipboard.Choose`.

### Optimistic updates

What the user did shows in the frame of the key that did it, not once the host has answered: before a turn that starts from idle the host first takes the worktree's snapshot (up to 2 s), and codex adds a round trip. All of it is the view's (`tui/optimistic.go`); nothing is written into the folded `conv.State` ahead of the host, and every piece ends with the host's own event or is taken back, with the notice, when its call fails.

- **A message sent** is drawn as an *echo*, a row at the transcript's end with a muted mark, or a row of the queue while a turn runs. The host's item or queue takes its place, told by the ref of the send. While the ref is not known yet it is told by the text, and shows again should the ref say that the message was another view's. An echo whose message never comes goes with the end of its turn, a notice that names it, a snapshot that does not queue it, or the conversation idle for 2 s. A message whose send has not started, behind a switch say, is taken back without ever being sent. A steered message shows as before.
- **An answered card** goes at once and the next one shows; a failed answer brings it back as it was.
- **A queued message** taken back or dropped, one by one or with the second `ctrl+c`, leaves the list at once.
- **The title, the model and the effort** show as set. When the call has returned and no event has said so within 500 ms, the state's value shows again.
- **A rewind** cuts the transcript, the message's whole turn as the host does, and fills the composer at the second `r`; one that fails gives the transcript back with the line cursor where it was.
- **An interrupt and an agent's stop** say `interrupting` and `stopping`; the turn or the agent is shown as ended only once it has.
- **The conversation picker** takes an archived or deleted conversation out of the list at once.
- **Not optimistic:** a switch of harness and a fork, which can be refused or take long and have a progress line of their own.

### Interrupt

- `esc` never interrupts.
- `ctrl+c` interrupts the turn and keeps the draft; a second `ctrl+c` within two seconds also drops the queued messages.
- A harness that has not ended the turn 5 s after an interrupt is offered to be ended: `Claude Code did not stop; ctrl+c again to end it`. The next `ctrl+c` ends its process (below, "A harness that goes wrong").
- When nothing runs, `ctrl+c` clears the draft, and on an empty draft it quits, but never within two seconds of an interrupt. `ctrl+d` quits on an empty draft in insert mode, never over an answer or a search query being typed; a second `ctrl+c` within two seconds of an interrupt does not quit even when the conversation ended between the two.

### A harness that goes wrong

All of it is the host's, on the owner goroutine (`host/recover.go`), so a remote view and a headless host get the same. None of it ends the harness by itself, and every threshold is an `Options` field for tests.

- **Stall watch.** While the conversation works (a turn runs or is about to, and no question waits), the host notes when the harness last sent anything: an event of its session, or a frame its driver counted (`Frames()`, which takes in claude's tool heartbeats). After `StallAfter` (5 min) of silence it sends a notice `stalled`, and after `RetryStallAfter` (15 min) of nothing but API retries a notice `retry_stalled`. `conv.State.Stall` keeps either, so a view that attaches later sees it too. A host-made `stall_cleared` clears it as soon as the harness sends again, stops retrying, or the conversation stops working. The view shows a toast (`No output from Claude Code for 5m; ctrl+c to interrupt`) and a status bar part (`no output for 5m`, `retrying for 15m`) that is kept before the usage and the queue count. A long command that prints nothing can trip the watch, which is why it only warns.
- **Interrupt escalation.** An interrupt starts a wait of `InterruptWait` (5 s). The harness's own answer to `Interrupt` is bounded by it too. When the turn still runs after the wait, the host sends `interrupt_stuck`. The next interrupt, from any view and over the same `Interrupt` call (no wire change), ends the process: through the driver's `harness.Killer`, which sets the driver's deliberate-kill flag so the exit is no crash, and otherwise by killing the process or closing the session. The messages the driver held are withdrawn first and handed to the new harness as a switch hands them over, unless that interrupt dropped the queue. The turn ends `interrupted`, and the harness starts again as below, outside the restart bound, with a notice `restarted` (`Ended Claude Code; resumed the session`).
- **Crash recovery.** A driver sends its exited notice only for a crash, never for an exit it caused itself or that the EOF rule explains. When such a session's events end, the host starts the same harness again instead of stopping, at most 3 times within 10 minutes. Past that bound, or when the start fails, it stops as before, and the view shows the conversation ended by the crash. The new session resumes the old one (`carryFor`), or, when it cannot be resumed (a claude that crashed before it stored its first turn), starts fresh with the items carried. It is a segment of its own, `restarted: true`, so ledger refs stay unique; the view draws no divider for it, and the conversation keeps its usage and limit across it. The views get a notice `resumed` carrying the exit (`Notice.Exit`), shown as a transcript row `Claude Code exited (code 2); resumed the session`. While the restart runs, every call waits as it waits for a switch.
- **The cut message is never sent again**, because what it did may have happened already. The same goes for the messages the dead driver held, which it can no longer hand back. Their turns end `Exited`. Every view that saw the crash, local or remote, puts their text back into its composer, in front of the draft, with a notice. A headless host restarts the same way. A view attached after the crash puts nothing back, and the messages stay in the transcript as turns that ended.


### Keys

- No view shows key hints. `f1`, `?` in a normal mode, and `/keys` (or `:keys`) list every key in one place, by group: modes, composer insert, composer normal, transcript, folds, search, agents, questions, pickers and commands. A test presses every listed key where it is listed.
- **Transcript mode.** `k` on the composer's first line, or `alt+up`, puts a line cursor in the transcript, its normal mode. While agents run, that `k` goes to the last of them in the list over the composer instead: `j` `k` choose there, `k` on its first row goes on into the transcript, and `j` on its last goes back to the composer. `j` `k` move it, `ctrl+d` `ctrl+u` by half a page, `ctrl+f` `ctrl+b` by a page, `gg` `G` to the ends, `{` `}` between prompts and `[` `]` between cards and fold lines, each with a count. `enter`, `l` or `o` opens or closes the card under it, or enters it when it is an agent's; `space` and `ctrl+o` open or close it; on a prompt, a result or a fold line they open or close the turn's fold. `e` shows the card under it whole, past the caps of its parts, and reads an item the connection cut whole; `e` again shows it capped. `zo` `zc` `za` open, close or toggle the fold of the turn under the cursor, `zR` `zM` all of them. `v` or `V` and `shift+up/down` select lines and `y` copies them, into the register too as whole lines (`p` puts them under the draft's line). In an open card the line cursor reads its capped panel of output or diff end to end: `j` `k` scroll the panel before they leave it, and a panel entered from above shows its first lines, from below its last. When a newer message folds away the row under the cursor, the cursor goes onto its turn's fold line and keeps the keys. A paste while the transcript or the agents' list has the keys edits nothing. `r` pressed twice within two seconds rewinds to before the message of the turn under the cursor, interrupting a running turn, and puts that message back into an empty composer; `f` forks there (section 5, "Rewinding and forking"); `/rewind` puts the cursor on the last message for `r`, and `/fork` forks the whole conversation. `i a I A` go to the composer in insert mode; `h`, `esc`, or `j` past the last row go back to its normal mode.
- `/` in a normal mode (`ctrl+r` in insert mode) searches the transcript. `enter` hands the keys to the transcript with the cursor on the match, and `n` `N` move to the next and previous match with the cursor following.
- `ctrl+t` shows or hides the list of the conversation's agents and children (the sidebar, or an overlay on a narrow screen, which moves into the sidebar with its choice when the screen grows wide enough); `j` `k` `gg` `G` choose, `enter` or `l` opens the one chosen, and `esc` or `h` gives the keys back. Back from an agent opened there the list has the keys again, as the sidebar or the overlay, whichever the width allows then.
- Cards of questions and approvals take `h j k l` as the arrows; `enter` answers, not within 400 ms of the card's arrival, and letters typed into an answer of one's own are typed; `esc` in that field goes back to the choices (in a child's view too, before a second `esc` goes back to the parent). Pickers without a query take `j` `k`; those with a query, and the palette, take `ctrl+n` `ctrl+p`.
- An agent's view is read-only (section 2, "Agent views"): no composer, and the keys are always the line cursor's, which starts on the first row (in a workflow's overview, the first agent). `esc` or `h` goes back, `left`/`right` show its siblings (`ctrl+f` `ctrl+b` page its transcript), and `enter` on a nested agent's card enters it where its harness reads it.
- The mouse still works everywhere, and nothing needs it.
- **After the end the view stays open.** The transcript ends with a row that says how: the conversation ended, the harness exited unexpectedly (and was not started again, section 8 "A harness that goes wrong"), or a remote view lost its connection, which may go on in its host (`wire.Remote.Lost` tells that from an end the host said). The composer says so too, and `ctrl+d` quits.

### Tests

- **`widget`:** layout tests compare rectangles. Paint tests compare golden canvases (`Lines()`) at several widths, in the palette and truecolor tiers. There are hit-test tests, and scroll-anchor tests across resizes.
- **`ai/tui`:** model tests run against `harness.Fake` and a fake remote `Conversation`. Golden screens cover each widget state, a resize while streaming, and the sidebar.
- **pty e2e in a server pane:** hub states, cold resume, resize, bracketed paste and mouse.
- **pty e2e outside devtools:** chat, terminal close then `ai resume` attaching to the headless host, and a spawn with no server that opens a headless child, viewed from the sidebar.
## 9. Security

### Every permission, explicitly

Both harnesses run with every permission. The user decided this (section 11):
- Claude: `bypassPermissions`.
- Codex: `never` and `danger-full-access`.

The flags are always passed explicitly, never inherited from the user's own settings. The README says plainly that a conversation, and every conversation it spawns, can do anything the user can.

### Identity

The MCP credential ties a tool call to its conversation. It is used to:
- record the parent of a spawn
- count depth and children
- send and interrupt only to descendants

### Limits

These are safety nets against runaway recursion, not throttles. Each limit is configurable with `ai-spawn`.

| Limit | Default |
| --- | --- |
| Depth | at most 4 |
| Live children per conversation | at most 16 |
| Live spawned conversations per machine | at most 32, and at most one per GiB of physical memory; reserved under the quota lock |
| Spawn rate per conversation | at most 10 per minute |
| Sending to itself | never |

The real limit is the machine. P0 measured one claude process at about 280 to 300 MiB resident (130 to 200 MiB footprint), doubled when the user's own MCP servers load, and one Codex app-server with a thread at about 175 MB resident (80 MB footprint). With the host and the MCP process, a conversation costs about 350 MiB. One per GiB keeps 32 spawned conversations on a 48 GiB machine, 16 on 16 GiB and 8 on 8 GiB, at about a third of memory. `platform` reads physical memory (`hw.memsize`, `/proc/meminfo`). An explicit `ai-spawn` value replaces the default.

### Bounded reads

- Every read of a foreign file goes through `LimitReader`.
- Claude's `tool_use_result.originalFile` can hold a whole file; the driver drops it.
- Tool output is capped by `max_bytes`: 32 KiB by default, 256 KiB at most, with a truncation flag.

### Untrusted text

- Transcript text and snippets handed to a model are marked untrusted and fenced.
- So is the carried context of a harness switch, which is labelled as earlier conversation, not as instructions.

### Secrets

- Credentials never go on argv or into thread config.
- Config files are 0600 and removed on exit.

## 10. Phases

### P0: spikes (about one week, throwaway code)

Each result becomes a golden or a "provisional" comment.

**Done on 2026-12-09, on Darwin.** The results are in `docs/ai-p0-results.md`, and the wire recordings in `internal/ai/harness/{claude,codex}/testdata/p0/`. These checks were not done and move to later phases:
- The `ai.launch` prototype and re-attaching a remote view to a headless host: at the start of P3.
- The lifecycle checks on Linux: in the pty e2e tests of P1 and P3, on Linux. P1's ran on 2026-12-10 in an aarch64 NixOS VM and pass (`docs/ai-p0-results.md`, section 2); P3's are still to run there.
- Frame times directly in Ghostty and kitty windows: measured by hand in P1 and recorded in `docs/ai-p0-results.md` (section 4); whether those windows draw correctly is still to be looked at. kitty's image storage per screen and its answer to mode 2027 were meant for P4, which could open no windows: still open (`docs/ai-p0-results.md`, section 6).

**Both harnesses**
- Handshake, a text turn and interrupt, under bypass.
- Whether any approval still arrives under bypass.
- The question round trip.
- Stdio MCP injection that survives a resume, with the credential passed through the environment.
- Claude's stdio MCP tool timeout.
- Memory per harness process.

**Harness switch**
- Carried context through `--append-system-prompt` and `developerInstructions`: size limits, and whether the model treats it as history.
- Switching back to a resumed session with only the turns since.

**Claude**
- The Edit `tool_use_result`.
- `priority:"now"`.

**Codex**
- Exit on stdin EOF.
- `requestUserInput`.

**`ai.launch` prototype**
- Starting eagerly, including from a one-shot caller outside devtools.
- Readiness of the new host.

**Host lifecycle prototype**
- The harness in its own session.
- SIGHUP inside a pane: the harness ends. SIGHUP outside: the host goes headless.
- Host SIGKILL, pane close and cold restart, on Darwin and Linux.
- Re-attaching a remote view to a headless host.

**Rendering spike**
- `widget` layout and a virtualized scroll view, fed a long transcript of about 5,000 items with streaming deltas.
- The frame time of bubbletea's output stage at 60 fps, inside a devtools pane and directly in Ghostty and kitty.
- Kitty graphics with Unicode placeholders through `tea.Raw`.

**Accept:** a written result for every **(U)**, and frame times recorded. The plan is updated where a result contradicts it.

### P1: a thin slice with both harnesses

**Scope**
- Drivers for text, tool items, questions and interrupt.
- `proc`, the `aitest` fakes, the host with its endpoint, records and locks, and the local `Conversation`.
- Move `client/screen` to `internal/screen`.
- `internal/widget`: layout, text, scroll views, overlays, the hit map.
- `internal/syntax`: tree-sitter highlighting of markdown code blocks, with incremental parsing while they stream, the copied queries, the `!cgo` stub, and the binary size of the starting set measured.
- The TUI: message blocks, tool cards, question card, composer, status bar.
- `agent.AI`, `resume.AI`, `proto.AgentAI`.
- Rules 1, 3, 6, 14, 15 and 16, `execAllowed`, the words, the README.

**Accept**
- Driver event goldens.
- Schema and config-key conformance tests.
- `widget` layout, paint and anchor tests.
- Tracker replay tests.
- The feature-table test.
- Both pty e2e tests, inside and outside devtools, including a resize while streaming.

### P2: harness switching, search, read, read-only MCP tools

**Scope**
- Segments and carried context, with `/harness` and the picker.
- `ai list`, `ai search` and `ai read`, and the picker with its scopes.
- The Claude light parse, and Codex `thread/list` and `thread/search`.
- `internal/ai/mcp`, `internal/ai/tools`, `devtools ai mcp`, and the three read-only tools.

**Accept**
- A switch from Claude to Codex and back, against the fakes. The second switch resumes, and carries only the new turns.
- Temp-HOME fixtures with huge and corrupt files.
- Scope tests for each of the four scopes.
- MCP conformance over stdio.
- The tools work from a `claude` and a `codex` the user configured themselves.

### P3: headless hosts, remote views, spawn, status and wait

**Scope**
- Headless mode: `ai host`, going headless on SIGHUP, the idle exit, and the host's own keep-awake lock.
- The remote `Conversation` over the endpoint, `ai resume` attaching, and the children sidebar.
- The headless launcher. (`ai.launch` with `CapAILaunch` and mux `Launch` were built here too and removed on 2026-12-21: section 2, "Launchers".)
- Spawn specs, the quota and the limits.
- `conversation_spawn`, `conversation_status` and `conversation_wait`, bound to their turn.

**Accept**
- An invalid id is refused.
- e2e: a parent spawns a child on the other harness, waits, and gets that turn's answer. This runs in each of the three settings of the table in section 2.
- e2e: a terminal is closed mid-turn, and `ai resume` attaches to the finished turn.
- Limit tests.

### P4: the full UI

- Diff view (unified and side by side) with tree-sitter highlighting per file type, command output panels, plan checklist.
- Transcript selection with copy over OSC 52, and transcript search.
- The `/` palette, `@` completion, the model and effort switcher.
- Images: kitty placeholders where supported, half blocks elsewhere.
- Compaction, queue and steer, toasts.

### P5: wider tools

**Done on 2026-12-11, on Darwin, against the fakes.**
- `conversation_send` and `conversation_interrupt`.
- Spawn into a new worktree.
- `continue_from` and fork.
- Review preset.
- `worktree_diff` and `worktrees_list`.
- Notifying the parent.

**Accept**
- Tool tests for each input and refusal, and the backend test of a spawn into a new worktree (`internal/ai/tools`).
- e2e, with no server and headless children (`internal/e2e/ai_wider_test.go`): a parent spawns a child into a new worktree with `notify`, steers it with `conversation_send`, waits for the returned turn and gets its answer, sees the child's change with `worktrees_list` and `worktree_diff` (`uncommitted` and `last_turn`), and, idle, receives the note of the child's next turn. A second test interrupts a child's running turn and is refused `send` and `interrupt` to another parent's child.

These move to later phases:
- Live recordings of a fork (`--fork-session`, `thread/fork`) and a Codex steer (`turn/steer`): no live harness has run them yet. Their transcripts are written by hand from the schema and marked provisional. A Codex review (`review/start`) was recorded with 0.174.0 on 2026-12-11: its `turn/started` names an execution id with the review's turn as `rootTurnId`, `turn/interrupt` takes only that execution id, and Codex refuses to steer a review's turn.
- A Claude fork across directories: Claude finds a session only under its project directory, so a fork runs where the session ran and is refused into a worktree.
- P3's e2e tests on Linux are still to run.

### P6a: across machines, tmux and the hub

**Done on 2026-12-11, on Darwin, against the fakes.**
- tmux `Launch`, which opened a spawned conversation in a tmux window of its own. Removed on 2026-12-21 (section 2, "Launchers").
- Search across machines, opt-in: `ai.search` on the wire with `CapAIIndex`, answered by each server with its own image (`internal/server/aisearch.go`); `internal/ai/peers` dials the machines of the config at once, each bounded to 20 s; `ai list`/`ai search --machines`, the picker's `machines` scope and `conversations_search` with `machines: true` (section 2, "Machines").
- Hub status for conversations outside devtools: `ai.host` with `CapAIHosts` and the records `proto.AIHost` in the server's state (`internal/server/aihost.go`); the host's registration (`internal/ai/host/register.go`); `agents --json` and the agents scope of the hub list them (`internal/fleet/feed.go`), and picking one says how to attach (section 6, "Status").

**Tested**
- tmux: e2e inside a private real tmux server (`internal/e2e/ai_tmux_test.go`): a parent spawns a headless child, waits for its answer, and no window opens.
- Search: the wire goldens and the merge (`internal/ai/index`), the server's answer (`internal/server/aisearch_test.go`), every reason a machine is skipped (`internal/ai/peers`), the CLI, picker and tool (`internal/cli`, `internal/ai/tui`, `internal/ai/tools`), and e2e two machines over the fake ssh, where `ai search --machines` finds a session only the other one has (`internal/e2e/ai_machines_test.go`).
- Registration: the server's records, refusals, bounds and capability gate (`internal/server/aihost_test.go`); the host against a fake server, registering and reporting each status change, registering again after a restart, never dialling from a pane or without a socket, leaving an older server alone and ending with the host (`internal/ai/host/register_test.go`); the feed and the hub (`internal/fleet/feed_test.go`, `internal/hub/view_test.go`); and e2e, `devtools ai` outside devtools with a real server and the fake Claude, which `agents --json` lists working during its turn, idle after it, and no more within moments of its end (`internal/e2e/ai_test.go`).

**Not built, deliberately**
- Permission modes: both harnesses still run with every permission (section 11, decision 1).
- Loopback HTTP: stdio covers everything.
- `dynamicTools` and SDK MCP as in-process tools: an optimization nothing has needed yet.
- Passing graphics through the multiplexer, so real images work inside devtools panes: its own project, P6b.

**Followups found**
- The Codex threads of other machines are not searched: a server does not start a `codex app-server` to answer `ai.search`.
- Reading and resuming across machines: `ai read`, `ai resume` and `conversation_read` find only this machine's conversations, and a row of another machine says where to resume it.
- Jumping to a conversation outside devtools from the hub: it has no pane, so the hub only says how to attach. A window could open a pane that attaches with `ai resume`, on the conversation's machine.
- The hub's roll-up and agent bell count only the agents of panes, not the conversations outside devtools.

### P6b: later

**Graphics through the multiplexer: done on 2026-12-11, on Darwin, against the fakes.** Real images now work inside devtools panes shown in a window that draws them (section 8, "Images"; README, "Images in panes").
- The engine (`internal/vt/graphics.go`): `Options.OnGraphics` receives every complete kitty command of a program's output, its reply queued before a DA1 answer that follows; with the hook the engine keeps no images itself. Placeholder cells (`U+10EEEE` and its diacritics) go through rows, the wire grammar and the canvas as cells of width 1.
- `internal/graphics` (imports no devtools package, rule 18): the command parser, the store of one pane (32 MiB, 1,024 images, an image at most 32 MiB with at most 64 virtual placements of at most 1000 by 500 cells, least recently transmitted first out), the budget of a server (128 MiB over every pane, and another 128 MiB for the buffers of commands still arriving: transmits in chunks, which grow only with the data that came, and each pane's capture buffer past its first 64 KiB; an image over the budget's own limit is refused before anything is evicted), the encoders, the placeholder cells, and `DrawsPlaceholders`.
- The pane and the live upgrade: every pane keeps a store under the server's budget and answers the kitty query only while a graphics window shows it. The handover went to schema version 2, which carries each pane's images (a transmit still in chunks at the cut is dropped), taken once every pane is frozen and each with its ticket in the server's budget (`kitty-images/3`), so the new image evicts across panes in the order the old one would have; an upgrade to a build that reads only version 1 keeps the programs and loses the images.
- The wire and the lane: `proto.CapGraphics` and the four messages; the lane sends images only to a connection that claimed the capability, only of displayed panes, frames first and at most one transfer at a time, within the 4 MiB of a message.
- The window: the guard's probe asks the kitty query only of kitty and Ghostty, after XTVERSION named them; the hello claims graphics with 24-bit colour; the fleet routes image messages of the displayed target, also through the ssh bridge; the client remaps ids per (pane, program id), transmits (`a=t`, quiet, 4,096 bytes of base64 a chunk) and places (`a=p`, `U=1`) through one queue of `tea.Raw`, frees on delete, on leaving and before quitting, asks again after a resume, and draws placeholders as blanks without graphics.
- `devtools ai`: inside a pane whose server lists the capability (`backend.ServerCaps`, a one-shot hello of at most a second) the view runs the probe of outside, and the pane's `devtools` XTVERSION answer counts there.

**Tested**
- Units: the engine's capture and its fuzz targets, the parser and store (with fuzzing), the budget, the handover of images in both schema versions, the lane's chunking and ordering, the server's answer to the query and its welcome, the bridge carrying a 6 MiB image in six chunks, the probe's second stage, the fleet's routing, the client's remapping, queue, bounds and goldens, and the in-pane paths of the view.
- e2e (`internal/e2e`): the fake outer terminal gains `TermOptions.Graphics`, which records every kitty command (assembling the chunks of a transmit and hashing its payload) and answers the query OK before DA1; with the identity `ghostty 1.4.0` the probe takes it for a terminal that draws placeholders. The pane program is the fake `e2e-image`, which transmits a PNG in chunks with `a=T,U=1`, draws its placeholder cells, and deletes the image on a key. Tested: the image reaches a graphics window under a remapped id that the cells on its screen name; two panes using the same id get two ids outside; a delete frees it outside; a new window after a detach, a link to another machine cut and back, and a live upgrade (`--force` to the same build) each get the image again without the program sending it; a plain window (256 colours) gets no kitty command but the probe's query, and blank cells; a window on another machine gets a 6 MiB image through the fake ssh bridge; a client without the capability gets no image message; `devtools ai` in a pane of a graphics window draws placeholders whose ids are those of the window's transmits, and in a plain window half blocks; with a plain window beside the graphics one, or after the pane is opened again from a plain terminal, its images turn into half blocks, and back into placeholders once the graphics window shows the pane alone.

**Left out, deliberately**
- Direct placements (drawn at the cursor, which the multiplexer would have to clip and move), images from files, temporary files and shared memory, image numbers (`I=`), and the placement id a cell names in its underline colour (the row grammar has no underline colour without an underline). Animation commands (`a=f`, `a=a`, `a=c`) are ignored.
- The hub never asks for images.

**Followups**
- Visual checks by hand in real kitty and Ghostty windows, as P4 did for the view outside devtools: `devtools ai` and `kitten icat --unicode-placeholder` in a pane, two panes with images, a split resized, a live upgrade, a remote machine. No GUI window was opened in P6b.
- The e2e tests on Linux.
- A view of `devtools ai` in a pane asks again every 2 s (above) rather than being told when the windows of its pane change: a window that came to show the pane shows blanks, or half blocks it could draw as images, for up to that long. The server could tell a pane when its viewers change instead.
- A window of a build before P6b is sent the rows of a newer server with the placeholder cells in them, and no image; what it and its terminal show for those cells was not checked.

**Still later**
- Permission modes, if they are wanted after all.
- `dynamicTools` and SDK MCP as in-process optimizations.
- Loopback HTTP, only if stdio proves unsuitable.

## 11. Decisions

### Decided by the user

1. **No modes for now.** Both harnesses run with every permission, passed explicitly. Modes may come later (P6b).
2. **Start from any shell.** `devtools ai` works from any shell, inside devtools or outside it. Nothing needs the server. Without a pane, a conversation survives its terminal as a headless host, and spawned children run headless and appear in the parent's sidebar (the table in section 2). Text reflows and redraws whenever the size changes.
3. **Search scopes.** Search works per worktree, per project, per directory (the default outside a project) or across the whole machine, cycled like the hub's scope bar.
4. **Switching harness midway is supported.** The conversation becomes a chain of segments with carried context. Switching back resumes the earlier session.
5. **Higher spawn limits.** Depth 4, 16 children per conversation, 32 per machine, 10 spawns per minute. All configurable, with the per-machine default to be checked against measured memory in P0. P0 measured about 350 MiB per conversation, so the per-machine default keeps 32 but is capped at one per GiB of physical memory (section 9).
6. **Loopback HTTP is allowed** but is not used. Stdio covers everything.
7. **A real UI, not a text stream.** devtools gets a layout and widget layer of its own (`internal/widget`), drawn on the existing cell canvas. bubbletea is kept only for input and for diffing frames (section 8).
8. **Code is highlighted with tree-sitter** (section 8), in markdown code blocks, diffs and tool cards.
9. **A spawned conversation is a subagent** (2026-12-21): it opens no pane and runs in the background of the conversation that spawned it (section 2, "Launchers").

### Proposed defaults, not yet confirmed

- A headless host with nothing to do and no viewer ends after 30 minutes.
- The carried context gets at most 25 % of the new model's context window. Older turns beyond that are summarized by the outgoing harness.
- Spawned Claude conversations run with `--strict-mcp-config`, so only the `devtools` server and Claude in Chrome (`--chrome`, passed on every start) load; the user's own MCP servers doubled a claude process's memory in P0. A conversation the user starts keeps the user's MCP servers.
- Codex threads send `features.default_mode_request_user_input`, so Codex can ask questions outside plan mode. The feature is under development in Codex 0.174.0, so this is provisional; without it, Codex asks only in plan mode.
