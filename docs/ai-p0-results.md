# P0 results: `devtools ai`

**Status: recorded 2026-12-09.** This document holds the results of the P0 spikes of `docs/ai-plan.md` (section 10). Where it disagrees with the plan, this document wins; the plan has been updated to match (revision 5).

Four spikes ran on one machine, a Darwin 27.2 arm64 laptop with 48 GiB of memory:
- `claude`: Claude Code 2.1.336 under stream-json and the control protocol, model haiku, about 18 short turns.
- `codex`: Codex 0.174.0 `app-server`, model gpt-6-luna at effort low, 11 turns. Every thread the spike created was deleted afterwards.
- `lifecycle`: the host and harness process lifecycle, with a Go prototype host and a stand-in harness in a real pty.
- `render`: the widget layer, the bubbletea output stage, kitty graphics, the canvas move, and tree-sitter.

Linux was not run in P0; P1 ran the lifecycle checks on Linux afterwards (section 2, "Host lifecycle on Linux (P1)"). All spike code was throwaway; the wire samples that later phases need are kept as goldens (see "Goldens").

## 1. The (U) items of the plan

| Plan item | Answer | Evidence |
| --- | --- | --- |
| Codex's behaviour when the host is killed and its stdin closes (section 2) | **Codex exits on stdin EOF, with code 0.** Idle: 11 ms. With a thread loaded: 44 ms. During a running turn: 42 ms; its MCP children and the `codex-code-mode-host` helper are killed, and no orphans remain. The rollout records the turn as `turn_aborted`, reason `interrupted`, and a later `thread/read` shows that turn as `interrupted` with only its `userMessage`. The in-flight `mcpToolCall` item is not persisted. | codex `eof-midturn`, `eof-after-read` |
| Passing the credential to Codex's MCP process through the environment (section 3) | **`mcp_servers.devtools.env_vars: ["DEVTOOLS_AI_CRED"]` passes the variable from the app-server's environment.** Codex clears the MCP process's environment to a fixed allowlist (`CPATH HOME LANG LIBRARY_PATH LOGNAME MANPATH PATH SDKROOT SHELL TERM TMPDIR USER __CF_USER_TEXT_ENCODING`) plus the names in `env_vars` plus the `env` map. An unlisted variable does not arrive. The `env` map works too but puts the value into thread config. | codex `mcp-server-side`, `mcp-server-env-bare` |
| Claude SDK MCP as an in-process optimization (section 3) | **Not tested.** It was not a P0 check; it belongs to P6. The `system/init` capabilities list `sdk_mcp_tools_list_changed` and `sdk_mcp_manifests`, which suggests it exists. | none |
| The shape of Claude's Edit and Write `tool_use_result` (section 4) | **Known.** The `user` frame carrying the `tool_result` has a top-level `tool_use_result`. Edit: `{filePath, oldString, newString, originalFile, structuredPatch: [{oldStart, oldLines, newStart, newLines, lines}], userModified, replaceAll}`, where `lines` are unified-diff lines with ` `, `-` or `+`. Write of a new file: `{type: "create", filePath, content, structuredPatch: [], originalFile: null}`. Read: `{type: "text", file: {filePath, content, numLines, startLine, totalLines}}`. Bash: `{stdout, stderr, interrupted, isImage, noOutputExpected}`. An MCP error is a plain string. `originalFile` can be the whole file and must not be kept. | claude `handshake-text-interrupt-tools` |
| Steering with `priority:"now"` (section 4) | **Contradicted.** `now` does not steer: it ends the running turn at the next safe point (a running tool is allowed to finish; streaming text is cut at once) and runs the new message as a new turn. The first turn ends with `result{subtype: "success", terminal_reason: "aborted_tools"}` or `"aborted_streaming"`. **A plain user message without `priority`, written while a turn runs, steers**: it is injected after the next tool result into the same turn, and one `result` then covers both messages (`num_turns: 2`, `user_message_uuids: [u1, u2]`). With no further tool call it becomes the next turn instead. `priority:"next"` behaves like no priority. | claude `steer-*`, `queue-plain-during-text` |
| Claude's stdio MCP tool timeout (section 7) | **No short default; `MCP_TOOL_TIMEOUT` (milliseconds) in claude's environment sets it.** Calls of 30 s, 130 s and 610 s succeeded with no variable set. With `MCP_TOOL_TIMEOUT=5000` a 20 s call failed after 5 s with an error `tool_result`, and the server got `notifications/cancelled{reason: "SdkError: Request timed out"}`. The variable applies to every MCP server of that claude process. While a call blocks, claude sends `tool_progress{heartbeat: true, elapsed_time_seconds}` every 30 s. | claude `mcp-timeout-env`, `mcp-long-calls` |

## 2. The other P0 checks

### Both harnesses

**Handshake, text turn and interrupt under bypass.** Both work as the plan describes, with these details:
- Claude answers `initialize` in about 0.25 s with `commands, agents, models, account, pid, claude_code_version, capabilities`, which is what `Probe` needs. The user's SessionStart hooks, plugins, skills, agents and MCP servers load first.
- **Claude sends `system/init` only after the first user message, and again at the start of every turn**, not once at startup.
- Claude also sends frames the plan does not list: `system/status`, `system/thinking_tokens`, `system/commands_changed`, `system/task_started`, `system/task_notification`, `system/hook_started`, `system/hook_response`, `tool_progress` and `command_lifecycle`. Thinking blocks arrive with empty text and only a signature.
- A Claude interrupt is acknowledged in about 6 ms (`still_queued: []`). Then come the partial `assistant` frame, a synthetic `user` frame `[Request interrupted by user]` (or `... for tool use]`, with an error `tool_result` for the running tool), and `result{subtype: "error_during_execution"}`. The process takes the next turn. Its exit code on EOF is 1 when the last turn ended that way, so the exit code is not a crash signal.
- Codex: after `turn/interrupt` the running item gets no `item/completed` (already verified). Notifications the driver must tolerate: `turn/moderationMetadata` (large and frequent), `account/rateLimits/updated`, `account/updated`, `thread/readState/changed`, `thread/settings/updated`, `remoteControl/status/changed`, `thread/goal/cleared`, `deprecationNotice`, `warning`.

**Approvals under bypass: none arrive from either harness.**
- Claude: Bash, Read, Edit, Write outside the cwd, Write to `.claude/settings.local.json` and to `.git/hooks/pre-commit`, and MCP calls produced no `can_use_tool`. Each `tool_result` carries `permission_decision{decision: "accept", source: "config", reason_type: "mode"}`. The only `can_use_tool` was AskUserQuestion.
- Codex under `never` and `danger-full-access`: a shell command, an apply_patch and an MCP call produced no server request at all.
- **Codex refuses some commands silently.** Its built-in exec policy rejected `rm -f gone.txt; ...` with "rm -f style commands are not permitted". The rejection appears only on the app-server's stderr; no item reaches the wire, and the model retries. `~/.codex/rules` did not exist, so this is built in.

**The question round trip.**
- Claude: AskUserQuestion arrives as `can_use_tool` with `requires_user_interaction: true` and a UUID `request_id`. The answer `allow` with `updatedInput: {questions, answers: {<question text>: <option label>}}` works. The `tool_use` block streams before the request; the request is the one to answer. A multi-select answer is its labels joined by `, ` and a free-text answer is the text in place of a label; claude takes both (recorded live with 2.1.336 on 2026-12-11, `claude/testdata/ask-multi-other.ndjson`). When every answer is option labels the `tool_result` starts "Your questions have been answered:", otherwise "The user answered:". Under `--replay-user-messages` claude echoes the client's `control_response` on stdout.
- Codex: `item/tool/requestUserInput` arrives **only in plan mode** (`collaborationMode: {mode: "plan", ...}` on `turn/start`), or in default mode when `thread/start` sends the dotted key `"features.default_mode_request_user_input": true`, a feature marked under development. In default mode without it the tool is unavailable. The request id is an integer; questions carry `id, header, question, isOther, isSecret, options`; the answer is `{answers: {<question id>: {answers: [<label or text>]}}}`. Plan mode sent `isBlocking: true`, default mode with the flag `isBlocking: false`. After the answer comes `serverRequest/resolved{requestId}`; the question has no `item/*` of its own.

**Stdio MCP injection that survives a resume, with the credential in the environment.**
- Claude: a 0600 `--mcp-config` file with `--strict-mcp-config` works, and the same file passed again with `--resume` starts a new server process for the same session. Both the file's `env` entries and claude's own environment reach the server. The server is a direct child of claude. On exit claude sends the server **SIGINT**, not EOF. MCP tools are deferred: the model first calls ToolSearch (`select:mcp__p0__probe`), so tool descriptions matter for discovery. `--strict-mcp-config` keeps the user's own MCP servers out.
- Codex: the dotted keys on `thread/start` spawn the server before the first turn, ready in about 50 ms, reported by `mcpServer/startupStatus/updated`. `mcpServerStatus/list` does not list thread-injected servers. **The config does not persist in the thread**: a `thread/resume` without it starts no server; with the keys sent again (and a new credential) it works.
- Both harnesses first send **`server/discover`** (MCP protocol 2026-07-28) and fall back to `initialize` only after a JSON-RPC error; Claude then uses protocol 2025-11-25, Codex 2025-06-18. Silence would stall them. Codex adds `_meta["x-codex-turn-metadata"]` (thread, turn, session, model) and `_meta.threadId`, Claude `_meta["claudecode/toolUseId"]` to every `tools/call`; these attribute a call but are not a credential. Both cancel a timed-out or interrupted call with `notifications/cancelled`.

**Memory per harness process** (section 4 below).

### Harness switch

- **Claude `--append-system-prompt` with 52 KB of carried context** (60 synthetic turns, fenced as untrusted earlier conversation held by Codex) is accepted on argv and costs 35,409 cache-creation tokens. The model recalled facts from turns 3, 30 and 59, attributed them to the earlier assistant, and treated them as history. `--append-system-prompt-file <path>` also exists and keeps the text off argv.
- **On a Claude resume the appended text is frozen.** With the default `--system-prompt-snapshot on`, the system prompt including the appended text is recorded on the first request and reused verbatim on every resume; a different `--append-system-prompt-file` on resume is silently ignored. With `--system-prompt-snapshot off` the new text replaces the old completely. So "switching back with only the turns since" cannot go through the system prompt.
- **Codex `developerInstructions` of 50 KB** are accepted (26,001 input tokens against a 258,400-token window), and the model uses them, but it describes them as "text inside system/developer instructions", not as earlier turns. They are stored in the rollout as a developer message and do not appear as turns in `thread/read`. Whether sending them again on `thread/resume` duplicates them was not tested.

### Claude

- **`--replay-user-messages`** echoes each user message with `isReplay: true`. **A client-supplied top-level `uuid` is echoed verbatim.** The echo comes when the message is taken into a request, which for a steered message is seconds after it was written. `command_lifecycle{command_uuid, state: queued|started|completed|cancelled}` frames track a message from receipt, and `result.user_message_uuids` lists every message one `result` covers.
- **Frames recorded live after P0** (2.1.336, model haiku, 2026-12-11; the scenarios `compact`, `compact-not-enough`, `todo-write`, `task-tools`, `ask-multi-other` and `fork` in `claude/testdata/`):
  - A manual `/compact` sends `system/status{status: "compacting"}`, runs the `SessionStart:compact` hook, ends with `system/status{status: null, compact_result: "success"}`, then a `system/init`, then `system/compact_boundary{compact_metadata: {trigger, pre_tokens, post_tokens, cumulative_dropped_tokens, duration_ms}}`: the boundary comes after the status that ends the compaction. The summary follows as a user frame with `isSynthetic: true`, then two replays (`<local-command-stdout>Compacted </local-command-stdout>`, and the `/compact` message under the client's uuid as `<command-name>/compact</command-name>...`), and a `result` with `local_command: "compact"` and no model call of its own. In a new session claude refuses at once: `compact_result: "failed"`, `compact_error: "Not enough messages to compact."`, and a synthetic assistant message (model `<synthetic>`) with that text.
  - **Neither TodoWrite nor the task tools are offered to a current model by default.** Claude Code 2.1.336 offers them to older models only, or with `CLAUDE_CODE_ENABLE_TODO_TOOLS=true`; then it offers TaskCreate and TaskUpdate unless `CLAUDE_CODE_ENABLE_TASKS` is false, and TodoWrite instead when it is. The driver therefore starts claude with `CLAUDE_CODE_ENABLE_TODO_TOOLS=true` unless the environment sets that variable. Both are deferred tools: the model first calls ToolSearch. Their inputs and `tool_use_result`s are as the bundle's schemas say (TodoWrite `{oldTodos, newTodos}`; TaskCreate `{task: {id, subject, description}}`; TaskUpdate `{success, taskId, updatedFields, statusChange: {from, to}}`).
  - `--resume <id> --fork-session` runs the `SessionStart:fork` hook and carries the new session id in every frame, the hook frames before `initialize` is answered among them; the old id appears only in the argv. The forked session answers from the old one's history.
  - `set_model` answers `{model: <the resolved model>}` (`claude-sonnet-5-5` for `sonnet`), and a refusal `{subtype: "error", error, error_code: "check_rejected", model: <the model kept>}`. **`set_max_thinking_tokens` does not change the effort**: `get_settings` reports the same `applied.effort` before and after it (31999, 0 and null alike); `apply_flag_settings{settings: {effortLevel}}` does change it.
  - `system/api_retry{attempt, max_retries, retry_delay_ms, error_status, error}` comes before the replay of the user message; `error` is a category string (`"overloaded"` for an HTTP 529, `"unknown"` for a refused connection, with `error_status: null`). When the retries run out claude writes a synthetic assistant message with the error, a `result` with `is_error: true`, `subtype: "success"`, `terminal_reason: "api_error"` and `api_error_status`, and **exits with code 1 on stdin EOF**, as after an interrupted turn.
- **Stored transcripts** hold large non-conversation records: `api-request-shape` (97 KB lines), `api-request`, `api-request-blob`, `attachment` (up to 118 KB per line), `queue-operation`, `atis-latch`, `cost-state`, `mode`, `last-prompt`, `tools-used`. A one-turn session with 50 KB of carried context made a 400 KB file. The directory name is the real path of the cwd (`/var/...` becomes `/private/var/...`) with both `/` and `_` replaced by `-`.

### Codex

- **`thread/list` with a cwd** resolves symlinks of existing paths: `/tmp/X` and `/private/tmp/X` both match, once, as does a trailing slash. The stored and returned `cwd` keeps the spelling the client sent. After the directory is deleted only the exact stored spelling matches. A thread becomes listable only after its first turn; before that it has no rollout, and `thread/delete` fails with "no rollout found".
- An MCP call blocking past `tool_timeout_sec` fails its item (`status: failed`, "timed out awaiting tools/call after 20s") and the turn continues. There is no progress notification while a call blocks.
- Item ids look like `exec-<uuid>` and `msg_...`. The final `agentMessage` has `phase: "final_answer"`. In the EOF run the MCP call went through Codex's code mode, and the app-server still emitted a normal `mcpToolCall` item.

### Host lifecycle prototype (Darwin only)

- **A setsid harness is not reached by a terminal hangup**, whether the host is the session leader or a job of an interactive zsh. The host goes headless by moving fds 0 to 2 to /dev/null and the log with `dup2`; it needs no `setsid()` of its own. After the hangup a tty write returns `EIO` at once and a read returns EOF; neither may be treated as fatal.
- **A Go host must register `signal.Notify(SIGHUP)` before it starts the harness**; otherwise a hangup during startup kills the host and leaves a setsid harness behind.
- **Host SIGKILL: the harness sees stdin EOF within about 1 ms.** The `flock` is free right after the kill. `platform.Lock` already has these semantics and is close-on-exec.
- **Keep-awake: `platform.InhibitSleep` (`caffeinate -i cat` on a stdin pipe) works.** The assertion is gone within about 2 ms of the host's SIGKILL, and the helper survives the terminal hangup while the host is headless.
- **`Pane.Close` grants the host its grace only when the host is the pane leader** (the argv the server builds for an `ai.launch` child): SIGHUP, then SIGTERM after 250 ms, then SIGKILL after 500 ms. A stop sequence with two waits of 200 ms finishes in time; two waits of 300 ms are cut by the SIGKILL and orphan a harness that ignores EOF and SIGTERM.
- **Under a shell, the host gets only SIGHUP.** That covers a user typing `devtools ai` in a pane and every resumed pane, because `server/resume.go` runs `<shell> -i -c '<cmd> || true; exec <shell> -l'`. The shell is reaped within 5 ms, `Pane.Close` returns, and no SIGTERM or SIGKILL ever reaches the host's group; in the test the host went on for 800 ms and stopped its harness by itself. A cold restart can therefore find the old host still stopping when `devtools ai resume <id>` runs in the new pane.
- `kill(-pgid)` returned EPERM once while the group's only member was exiting; ESRCH and EPERM both mean "gone or going".
- **Unix socket paths: at most 103 bytes on macOS** (104 with the NUL). `XDG_RUNTIME_DIR` is unset on macOS, and `$TMPDIR` (48 bytes here) is longer than `<state>/ai/run/` (44 bytes). With a UUID id and a 6-digit generation, the state-dir path fits only while the state dir is at most 47 bytes, which means a HOME of about 25 bytes.

### Host lifecycle on Linux (P1)

Run on 2026-12-10 in a NixOS VM (`darwin.linux-builder` of nixpkgs under qemu with hvf on the same laptop: Linux 6.18.66, aarch64, 8 vCPUs, 12 GiB, systemd and logind, `XDG_RUNTIME_DIR=/run/user/1000`), in the dev shell of the flake with Go 1.26.11 and libghostty-vt built for aarch64-linux. x86_64 Linux was not run; nothing in these paths differs by architecture.
- **The pty e2e tests of P1 pass on Linux unchanged**: `go test -run TestAi ./internal/e2e`, three runs in a row. They cover a chat, a question and an interrupt outside devtools, quitting ending the host and its harness, the view in a devtools pane, resize, paste and click, and the cold restart, in which the host, a job of the pane's shell, gets only its hangup. That test now also checks that the old host and its harness end and that the host removes its run file by itself.
- **`go test ./internal/ai/...` found one difference of the platform.** A host that refuses a peer (another uid) closes the connection without reading its hello; on Linux the unix socket then resets the client (`ECONNRESET`), where macOS ends it with EOF. The wire client reported the reset as an error of its own instead of `wire.ErrClosed`, and `TestAPeerOfAnotherUidIsRefused` failed on every run. The client now treats a reset as the end of the connection (`TestAHostThatClosesWithTheRequestUnreadEndsTheClientWithErrClosed`).
- **`Pdeathsig` is set and works**: a harness that ignores EOF and SIGTERM is killed by the kernel as soon as a host that started it through `proc.Start` is killed outright (`TestOnLinuxAHarnessThatIgnoresEOFAndSIGTERMDiesWithAHostKilledOutright`, `internal/ai/proc`). On Linux a host killed outright therefore leaves no harness for `EndLeftover`; the run file check stays for macOS.
- **The socket fallback to `$XDG_RUNTIME_DIR/devtools/ai` works**: with a state directory too long for 107 bytes, a real host makes both directories 0700, listens there, names the socket in its run file, answers `ai.hello` over it and removes it when it stops (`TestOnLinuxASocketTooLongForTheStateDirectoryGoesToTheRuntimeDirectory`, `internal/ai/host`).
- **The stop sequence passes its tests, but `Pane.Close`'s deadline is not verified on Linux.** The stop tests of `internal/ai/proc` and the SIGHUP tests of `internal/ai/host` pass with their macOS limits, which are looser than that deadline: `Stop` of a harness that ignores EOF and SIGTERM may take up to 600 ms (its budget of 2 × 200 ms plus 200 ms of slack), and the host's stop after its SIGHUP up to 1.4 s. No test runs a host as the pane leader under `Pane.Close`'s escalation (SIGTERM after 250 ms, SIGKILL after 500 ms), and the cold restart test runs it under a shell, which gets only the SIGHUP. That a host leading its pane finishes its stop before the SIGKILL rests on the macOS prototype of P0 (section 2) and the budget, not on a Linux run.
- **Keep-awake**: the inhibition and sleep-guard tests of `internal/platform` and `internal/server` pass, against the `systemd-inhibit` argv; they run stand-ins, not a real inhibitor lock.
- Two tests of P1 were flaky, on Linux more than on macOS, and were fixed as tests: `TestAViewThatFallsBehindIsToldToResync` (about 1 run in 8 on Linux; its "fast" view had a producer of its own that could run a whole queue ahead) and `TestAClientThatStopsReadingItsEventsStillGetsItsRepliesAndCloses` (about 1 in 13 on macOS; its second burst raced the test's first read). `TestTheStartTimeOfAProcessStaysAndALaterOneStartedLater` started `/bin/sleep`, which NixOS and the Linux build sandbox do not have.
- Under `-race`, `internal/ai/tui` reports a data race inside `muesli/cancelreader` v0.2.2 on Linux (its epoll reader calls `File.Fd` while bubbletea's shutdown closes the file), in two of six runs of the whole package. It is in the library's Linux reader only and was left alone; the suite does not run with `-race`.

### Rendering spike

- **Layout and a virtualized scroll view over 5,000 items with streaming deltas are cheap.** Only 4 to 14 items are laid out per frame. Most of the follow-mode cost is laying out the growing streaming item again on every delta. **A full height pass over all items at a new width takes 37 to 41 ms**, one dropped frame; laying out only the visible items after a resize takes 1.8 to 2.9 ms.
- **bubbletea calls `View()` after every `Msg`**, not once per frame. Batching deltas per frame is therefore required: it cut CPU from 31 % to 19 % at 120x40 and from 52 % to 36 % at 240x70. `WithFPS(120)` doubles the writes for no visible gain.
- **Rows that contain a wide cell (CJK, emoji) are written again on every flushed frame**, even unchanged: 2,238 bytes against 11 bytes for an ASCII-only static view at 120x40. The cause is probably `cellEqual` in ultraviolet treating the continuation cell as unequal; not verified.
- **Clear-then-draw costs more than overwriting in place** (59 against 26 µs in `Canvas.Render` at 120x40) for identical output bytes.
- **Width agreement.** The canvas measures with `ansi.GraphemeWidth`; bubbletea uses `ansi.WcWidth` unless the terminal reports DECRQM mode 2027. `❤️`, skin-tone and ZWJ emoji then differ (canvas 2, WcWidth 1, 4 or 6) and later diffs land in the wrong columns. The ghostty engine (devtools panes) and Ghostty report 2027.
- **kitty graphics through `tea.Raw` work.** The transmit arrives verbatim in a write of its own before the frame of the same tick, the `U+10EEEE` placeholder cells go through the cell diff as width-1 clusters, and a replay through `internal/vt` matches the canvas after every step. But a `tea.Raw` from `Init` is written before the alternate screen is entered.
- **The canvas move to `internal/screen` works** (trial move: build clean, tests pass) with three fixes: `rowsDir` in `screen/render_test.go:18`, the rule 1 fixture in `testkit/rules_test.go:441-464`, and rule 3. 32 files import the canvas.
- **tree-sitter** (go-tree-sitter v0.25.0, tree-sitter-go and tree-sitter-python v0.25.0, all MIT, plus `github.com/mattn/go-pointer` v0.0.1, MIT) builds with cgo in `nix develop`; `CGO_ENABLED=0` fails. Findings:
  - `go:embed` cannot reach a grammar module's `queries/highlights.scm`, which lies outside the binding package. The queries must be copied into the repo.
  - The import path is `github.com/tree-sitter/tree-sitter-<lang>/bindings/go`, but the module is `github.com/tree-sitter/tree-sitter-<lang>`.
  - `internal/syntax` does not need to import `"C"`, because `ts.NewLanguage` takes the binding's pointer; rule 5 and `TestNoFileOutsideTheEngineSpellsTheCgoImport` still pass.
  - `SetTimeoutMicros` and `ParseCtx` are deprecated and removed in 0.26. `ParseWithOptions` with a `ProgressCallback` cancels at the deadline (5.01 ms for a 5 ms deadline) and returns a nil tree. (P1: every `ParseWithOptions` leaks a go-pointer handle, so `syntax` uses `SetTimeoutMicros` after all; see section 8 of the plan.)
  - go-tree-sitter sets no finalizers: every `Parser`, `Tree`, `Query` and `QueryCursor` must be closed.
  - Upstream queries capture most identifiers as `@variable` (3,668 of 9,844 Go spans) and every operator as `@operator`. Captures overlap (`string` and `escape`); the innermost must win. Only the `#match?` predicate is used, and go-tree-sitter evaluates it.
  - **Streaming code blocks can be highlighted on every frame**: an incremental parse after appending a line takes 35 to 69 µs p50, and highlighting only the appended range about 6 µs.

### Images (P4)

Checked on 2026-12-11 on Darwin, by the tests of `internal/ai/tui` and `internal/e2e`, not in real windows.
- **The ghostty engine answers the kitty graphics query.** libghostty-vt 1.0.1 answers `a=q` with `\x1b_Gi=31;OK\x1b\\` before its DA1 answer, as kitty does, and takes a transmit with `q=2` without a word. So the plain terminal of the pty e2e tests draws images with kitty graphics in 24-bit colour, and half blocks only with fewer colours (`TestAiOutsideDevtoolsDrawsAnImageWithKittyGraphicsOrInHalfBlocks`). A devtools pane answers the same, but its multiplexer keeps no images: the view takes `InPane` from the cli and does not ask there (`TestAiInADevtoolsPaneDrawsAnImageInHalfBlocks`).
- **The transmit lands on the alternate screen** when it is sent three frames after a frame drew the image's cells; on a pty the first `a=T` comes after `\x1b[?1049h`.
- **A replay of placeholders through the ghostty engine matches the canvas**, row for row, but for the `\x1b[0m` the canvas writes after a styled last cell and the engine's rows leave out.
- **A static image is not written again**: half-block rows hold no wide cells, and with the image on screen a key's frame wrote 18 bytes (`TestAStaticImageIsNotWrittenAgainOnEveryFrame`).

## 3. Contradictions and what changed in the plan

| Plan said | P0 found | The plan now says |
| --- | --- | --- |
| Steering uses `priority:"now"` | `now` aborts the turn; a plain mid-turn message steers at the next tool boundary | `steer` is a plain message written mid-turn; `now` is reserved for "interrupt and send" |
| The user's queue is held until the turn ends | Claude takes in anything written to stdin mid-turn | The driver holds queued messages and writes none to stdin until the turn's `result` |
| `TurnRef` is the echoed uuid | One `result` can cover several messages | The driver sets the uuid; a turn's state is keyed on `command_lifecycle` and membership in `result.user_message_uuids` |
| Claude sends `system/init` at startup | Only per turn, starting with the first | `Probe` and session info use the `initialize` response; `system/init` is a per-turn update |
| Switching back carries only the turns since, as instructions | Claude freezes the appended system prompt on resume; Codex treats developer instructions as instructions | The turns since go in as a fenced, untrusted block before the first user message after the resume, for both harnesses; carried context for a new session goes through `--append-system-prompt-file` and `developerInstructions` |
| The MCP process falls back to process ancestry | Both harnesses pass the credential | No ancestry fallback; Claude gets it through the config file's `env`, Codex through `env_vars` |
| Codex questions arrive as `item/tool/requestUserInput` | Only in plan mode, or with an under-development feature flag | Codex threads send `features.default_mode_request_user_input`, provisionally; `isBlocking: false` is handled and a question closes on `serverRequest/resolved` |
| A long socket path moves to `$XDG_RUNTIME_DIR` | Unset on macOS, and `$TMPDIR` is longer | The socket name is a short hash of the id; the fallback is `XDG_RUNTIME_DIR` on Linux and `/tmp/devtools-<uid>/ai/` on macOS |
| `Pane.Close` grants the host its kill grace | Only when the host is the pane leader | The host bounds its own stop (two waits of at most 200 ms); `ai resume` waits up to 2 s for a stopping host |
| 32 live spawned conversations per machine | About 300 MiB per Claude process | The default is 32, but at most one per GiB of physical memory |
| On resize the whole tree is laid out again | 40 ms at 5,000 items | Visible items first, the other heights later in slices |
| `highlights.scm` is embedded from the grammar | `go:embed` cannot reach it | Copies under `internal/syntax/queries/<lang>/` |
| Rule 5 becomes "cgo only in vt and syntax" | `syntax` needs no `import "C"` | Rule 5 stays; a new rule allows `github.com/tree-sitter/...` only in `internal/syntax`, and a `!cgo` stub draws plain |
| A 50 ms parse timeout | The timeout API is deprecated | `ParseWithOptions` with a `ProgressCallback` |
| 0.5 to 3 MB per grammar | 0.21 to 0.45 MB stripped | The numbers are updated; the full set is still measured in P1 |
| (silent) | bubbletea calls `View()` per `Msg`; widths disagree without mode 2027; kitty transmits from `Init` land on the main screen | Added to section 8 |

## 4. Numbers

### Memory

Measured with `proc_pid_rusage` (resident size and macOS physical footprint), because `ps -o rss` needs an entitlement here. A Go probe on Darwin needs the same call; on Linux `/proc/<pid>/status` works.

| Process | State | Resident | Footprint |
| --- | --- | --- | --- |
| claude, `--strict-mcp-config` | idle after initialize | 273 MiB | 194 MiB |
| | during and after a short turn | 283 MiB | 129 MiB |
| claude with the user's own MCP server (rea) | after a turn, whole tree of 3 processes | 547 MiB | 324 MiB |
| codex app-server | idle, no thread | 70 MB | 24 MB |
| | one thread loaded | 159 to 164 MB | 67 to 75 MB |
| | during a turn, peak | 176 MB | 79 MB |
| codex tree during a turn | app-server, `codex-code-mode-host` (23 to 28 MB), a Python MCP fake (15 MB) | 213 MB | |

Long sessions grow; that was not measured. The host and the `devtools ai mcp` process were not measured either, because they do not exist yet.

### Frame times (rendering spike, 5,000 items)

| Measure | 120x40 | 240x70 |
| --- | --- | --- |
| layout and paint, following a stream at 60 fps, p50 / p95 | 397 / 799 µs | 623 / 1,020 µs |
| `Canvas.Render`, same, p50 | 55 µs | 183 µs |
| bubbletea's output stage (uv diff), same, p50 / p95 | 282 / 358 µs | 887 / 1,160 µs |
| frame build in the real program under a pty, batched, p50 / p95 / max | 1,134 / 2,251 / 3,733 µs | 2,307 / 3,490 / 5,425 µs |
| CPU at 200 deltas per second, batched / not batched | 19 % / 31 % | 36 % / 52 % |
| bytes per write, mean (p95) | 1,876 (3,159) | 4,957 (8,868) |
| ghostty engine taking in one frame, p50 / p95 | 178 / 319 µs | 476 / 625 µs |
| full height pass at a new width | 37 to 41 ms | 37 to 41 ms |

### Frame times in Ghostty and kitty windows (P1, by hand)

Measured on 2026-12-10 on the same laptop (a 1920x1080 display) in Ghostty 1.4.0, with the user's config at font size 14 and 10, and in kitty 0.51.1 from nixpkgs with `--config NONE`, one window per row, by `TestFrameTimesInThisTerminal` (`internal/ai/tui/frames_test.go`). It runs the view of P1 itself, `tui.Run` with its pacer and bubbletea at 60 fps, on the window's `/dev/tty`, while the last of 5,000 items streams 200 deltas per second for 10 s. Every write is followed by a cursor position query (DSR 6), which a terminal answers only once it has parsed every byte before it; "answer" is the time from the start of the write to that answer, the time the terminal took to take the frame in. It does not include drawing the window, which both terminals do on a renderer thread of their own at most once per display refresh. The reports are in `internal/ai/tui/testdata/frames/`, and `TestTheFrameTimesOfGhosttyAndKittyAreRecordedInTheResults` checks that this table quotes them. Durations are µs.

| Report | Terminal | Size | Writes | Bytes per write, mean (p95) | Write call, p50 / p95 / max | Answer, p50 / p95 / p99 / max | CPU |
| --- | --- | --- | --- | --- | --- | --- | --- |
| ghostty-120x40 | ghostty 1.4.0 | 120x40 | 579 (57.9/s) | 3,292 (3,862) | 172 / 383 / 1,168 | 500 / 844 / 1,374 / 2,099 | 32 % |
| ghostty-240x70 | ghostty 1.4.0 | 240x70 | 580 (58.0/s) | 6,328 (7,720) | 225 / 735 / 2,242 | 640 / 1,208 / 1,873 / 2,599 | 42 % |
| kitty-120x40 | xterm-kitty | 120x40 | 585 (58.5/s) | 3,292 (3,857) | 157 / 294 / 1,496 | 4,182 / 4,647 / 5,322 / 7,821 | 29 % |
| kitty-240x70 | xterm-kitty | 240x70 | 579 (57.9/s) | 6,327 (7,728) | 229 / 475 / 2,357 | 4,340 / 4,802 / 6,243 / 8,408 | 43 % |

- **Both terminals keep up at 60 fps at both sizes.** Every write of the 10 s was answered and none backed up: 58 writes per second, the pacer's rate, and the slowest answer, 8.4 ms in kitty at 240x70, is half a frame.
- **Ghostty takes a frame in within 0.5 to 0.64 ms at p50** and 0.8 to 1.2 ms at p95, about three times the ghostty engine of a devtools pane on the spike's smaller frames (section "Frame times", above).
- **kitty answers after 4.2 to 4.3 ms at p50 at either size**, because it waits `input_delay` (3 ms by default) after a read before it parses. The same run at 120x40 with `-o input_delay=0` answered after 1.1 ms p50 and 2.4 ms p95. The delay is kitty's own batching, not the cost of the frame; it adds about 3 ms to every frame and every echo of a key there, which the view cannot change and need not.
- The write call itself takes 0.16 to 0.23 ms at p50 and at most 2.4 ms: the copy into the pty.
- A frame of the P1 view is 3.3 KB at 120x40 and 6.3 KB at 240x70, against the spike's 1.9 and 5.0 KB: the view draws cards, a status bar and the colours of a truecolor terminal, where the spike ran under `xterm-256color`. It was not broken down further.
- CPU is that of the test process (the view and the fake conversation): 22 to 32 % at 120x40 across the runs in Ghostty and kitty, and 42 to 43 % at 240x70, against the spike's 19 % and 36 % under a pty. Other work ran on the machine during the runs, so these are upper bounds; the host of a real conversation runs in a process of its own.
- The windows ran unattended: nobody looked at them, and a window that is covered may draw less often, which these numbers would not show. Visual correctness in either terminal is still unchecked (section 6).

### tree-sitter

| | Go, 1,992 lines (62.6 KB) | Python, 2,000 lines (74 KB) |
| --- | --- | --- |
| query compile | 0.9 to 2.7 ms | 2.6 ms |
| full parse, p50 | 7.8 to 8.2 ms | 4.5 ms |
| highlight the whole file | 4.0 to 4.3 ms | 3.9 ms |
| incremental parse after appending a line, p50 / p95 | 59 to 69 / 85 to 101 µs | 35 / 120 to 145 µs |
| full parse of 1 MiB | 133 ms | 65 ms |

A 50 ms budget therefore covers about 380 KB of Go or 800 KB of Python. A cold compile of the C sources (core, Go, Python) takes 4.3 s.

### Binary size of `cmd/devtools`

| Build | default | `-s -w` |
| --- | --- | --- |
| baseline | 16.85 MB | 12.04 MB |
| + go-tree-sitter core | +464 KB | +213 KB |
| + Go grammar | +249 KB | +231 KB |
| + Python grammar | +463 KB | +446 KB |
| core, Go and Python together | +1.18 MB (+7 %) | +0.89 MB (+7.4 %) |

### Timeouts and timings

| What | Measured |
| --- | --- |
| Claude stdio MCP call, no `MCP_TOOL_TIMEOUT` | 610 s succeeded; no default timeout seen |
| Claude with `MCP_TOOL_TIMEOUT=5000` | the call fails after 5 s |
| Claude `tool_progress` heartbeat | every 30 s |
| Codex MCP call, no `tool_timeout_sec` | 75 s succeeded |
| Codex `tool_timeout_sec` 20 / 150 | a 30 s call fails at 20.0 s / a 120 s call succeeds |
| Codex MCP server ready after `thread/start` | about 50 ms |
| Claude `initialize` answered | about 0.25 s |
| Claude interrupt acknowledged | about 6 ms |
| Codex exit on stdin EOF | 11 ms idle, 44 ms with a thread, 42 ms mid-turn |
| harness sees EOF after a host SIGKILL | about 1 ms |
| keep-awake released after a host SIGKILL | about 2 ms |
| `Pane.Close` from SIGHUP to SIGKILL, host as pane leader | 500 ms (2 × KillGrace of 250 ms) |
| longest unix socket path, macOS | 103 bytes |

## 5. Goldens

The wire samples are in `internal/ai/harness/claude/testdata/p0/` and `internal/ai/harness/codex/testdata/p0/`. They are raw material for the scenario goldens of P1 and P2, not goldens of any test yet.
- Lines starting with `>` come from the client, lines starting with `<` from the harness, and `#` lines are notes: the scenario, the argv, exit codes and stderr. In the `mcp-server-*` files, `>` lines are what the harness sent to the MCP server.
- Every id, uuid, path, pid and timestamp is normalized consistently within a file. Account data, the user's own skills, agents, plugins and MCP servers, and the contents of non-conversation records in the stored Claude transcripts are removed.
- The Codex recorder trimmed strings longer than 400 characters; the Claude samples are untrimmed apart from the 50 KB argv of `append-system-prompt-50k`.
- `transcript-*.jsonl` are stored Claude transcripts of two spike sessions, for the index's light parse.

The full JSON schema bundle of Codex 0.174.0 (`codex app-server generate-json-schema --experimental`) was produced in the spike; P1 commits the part it uses under `codex/testdata/schema/0.174.0/`, as the plan says.

## 6. Still unknown

- **Linux, in part.** The lifecycle checks of P1 ran on aarch64 Linux in a VM (section 2). Still unrun there: x86_64, a real terminal emulator's hangup (the tests use a pty), a real `systemd-inhibit` lock, and the pty e2e tests of P3.
- **The `ai.launch` prototype**: eager start from a pane and from a one-shot caller outside devtools, and the readiness of the new host. It was not built.
- **Re-attaching a remote view to a headless host**, covered only by reading code. (A cold restart end to end is now covered by the pty e2e tests of P1, on macOS and Linux; section 2.)
- **Visual correctness in real Ghostty and kitty windows**, of the transcript and now of its images (P4: kitty placeholders and half blocks). The frame times there were measured in P1 (section 4), but unattended: nobody has compared what the windows show with the canvas. The ghostty engine replay covers the vt level only (P4 replays a frame with kitty placeholders through it, `TestAReplayThroughTheGhosttyEngineMatchesTheCanvasWithPlaceholders`, and it matches but for the reset the canvas writes after a styled last cell). P4 could open no windows, so this stays open.
- Whether kitty keeps separate image storage for the main and the alternate screen, and whether kitty answers DECRQM 2027. Both were meant for P4, which could not run a kitty window: still open. The view sends every image again after a resume as if kitty kept them per screen, and transmits only after a frame, on the alternate screen.
- The cause of ultraviolet writing wide-cell rows again, and whether a newer version fixes it. Checked in P4 on 2026-12-11 with `go list -m -u github.com/charmbracelet/ultraviolet`: the module is at `v0.0.0-20261008173134-6b8d4baf91b4` and `v0.0.0-20261204153200-39a299002c94` is newer. It was not taken in P4 and not tried against the wide-cell rows; bubbletea v2.1.1 requires the older one. Since P4, `internal/ai/tui` imports ultraviolet itself, for `KittyGraphicsEvent` and `PrimaryDeviceAttributesEvent`, so `go.mod` requires it directly at the same version.
- Whether re-sending `developerInstructions` on `thread/resume` duplicates them.
- What a non-blocking Codex `requestUserInput` does when it is left unanswered.
- Whether claude reads its `--mcp-config` file again after start (on an MCP reconnect), so whether the file may be removed before the harness ends.
- The exact default MCP tool timeouts of both harnesses; both are set explicitly anyway.
- Memory of long sessions, of the host and of `devtools ai mcp`.
- The binary size of the full starting grammar set (P1).
- Claude SDK MCP (P6).
