# Plan: devtools on iPhone and iPad

**Status: revision 4, 2026-12-29.** The machine's side is built, and the app's modules and most of its screens; [ios/README.md](../ios/README.md) says what is missing. Nothing has run on a device or against Apple yet, so every **(U)** and every phase's acceptance by hand is open. What crosses the wire is fixed in [mobile-protocol.md](mobile-protocol.md), which wins where the two differ. The code was read at commit 59c9b4b. Revision 2 takes in an independent review by GPT 6.3 Astra, whose findings were checked in the code: merging, sending, starting, pairing, revoking and notifying changed. Revision 3 takes in the user's first decisions (section 16): the app and its key are locked with Face ID, so an answer from a notification goes through the app. Revision 4 corrects what building it proved wrong: how a view names its conversation, "done" of a plain Claude or Codex, and the refreshing of Live Activities.

**Recommendation.** Build a native Swift app that talks to each machine directly over ssh, through one new restricted command, `devtools phone`. The app speaks the protocols devtools already has: the server protocol for status and terminals, and the conversation protocol for transcripts, questions and messages. The Go side gains that command, three server capabilities, a few additions to the conversation protocol, and a push sender. Most of the work is in making starting, sending and notifying reliable, not in transport. No devtools process listens on the network.

**Rewrite in another language? No.** The phone needs a protocol, not the host's code. A rewrite would replace 147,436 lines of Go and 158,090 lines of tests, and the phone could do nothing more afterwards. The gaps that matter (reaching a conversation from another machine, starting one, being notified) are missing features. They would have to be designed in any language. Only the app is written in a new language, Swift, because the Secure Enclave, notifications, Live Activities and text input are Swift interfaces.

The screens are in [mobile/screens.html](mobile/screens.html). This document covers everything behind them.

Items marked **(U)** are unverified. M0 checks the ones the design depends on.

## 1. What the investigation found

| Fact | Where | Consequence |
| --- | --- | --- |
| A connection that never sends `view.set` gets live sessions, tabs, panes, agents and outside conversations, and changes nothing for the desktop | `server/focus.go`, `server/size.go` | The list of agents works today over `devtools bridge` |
| Each conversation has its own unix socket. The bridge connects only to the server's | `remote/bridge.go` | Reading, answering and sending need a relay |
| The conversation protocol is complete: state, events, send, queue, steer, answer, interrupt, switch, rewind, fork | `ai/wire/wire.go` | No new conversation API is needed |
| Any `view.set`, key or scroll takes the size and colours of the session, and `view.set` with a tab changes the current tab for everyone | `server/view.go` | Watching a terminal needs a passive view |
| `tab.new` makes the tab current, and its program starts only once somebody displays the session | `server/model/ops.go` | Work cannot be started from a phone with today's requests |
| The server already knows which conversation runs in which pane, so that it can resume it after a restart, but does not send it | `server/resume.go` | One added field lets the phone open the conversation of a pane |
| `ai.state` sends up to 5,000 items or 4 MiB, with no smaller limit | `ai/conv/conv.go`, `ai/wire/wire.go` | Reconnecting over cellular needs a bound |
| `ai.send` has no id made by the client, and the harness gets the message before the host records its ref | `ai/wire/wire.go`, `ai/host/local.go` | A retry after a lost reply can send twice |
| The id of a question comes from the harness (for Codex, a number of its session), and `ai.turn` leaves it out | `ai/harness/codex/items.go`, `ai/wire/wire.go` | An answer from a notification could reach a later question |
| A failed squash leaves the index of main changed; after a rebase, a refused fast-forward leaves the branch rewritten | `devgit/git.go` | Merging from the phone needs its own way of doing it |
| The sleep lock is held while an agent works, and released when it asks or finishes | `server/loop.go`, `ai/host/awake.go` | The machine may fall asleep before you answer |
| iOS suspends an app soon after it leaves the screen. No socket survives | [Apple](https://developer.apple.com/forums/thread/685525) | Being notified needs a push through Apple |

Both harnesses run with every permission. **Whoever can send one message can run anything as you.** The design treats the phone as a key to every machine it is paired with.

## 2. Topology and transport

```
 iPhone / iPad                                   each machine (Mac, Linux)
+---------------------------+                   +----------------------------------------------+
| app (Swift)               |   ssh over your   | sshd                                         |
|  Secure Enclave key ------+-- VPN or LAN -----+--> devtools phone --device <id>              |
|  one connection           |                   |      (the only command the key may run)      |
|  per machine              |                   |      |- bridge ------> server.sock           |
|                           |                   |      |- relay <uuid> -> ai/run/<key>.sock    |
|                           |                   |      '- call <method> -> git, records, files |
|  notification extension   |                   |                                              |
|  (decrypts)               |                   | devtools server                              |
+-------------^-------------+                   |      '- runs: devtools phone push            |
              |                                 +----------------------|-----------------------+
              |            Apple Push Notification service             |
              +---------------- (sees ciphertext) <------ curl, HTTP/2 +
```

ssh carries several channels on one connection. Each channel runs `devtools phone`, which reads the requested words from `SSH_ORIGINAL_COMMAND`, accepts only the three below, and never starts a shell with them.

| Word | What it does |
| --- | --- |
| `bridge` | Today's bridge, unchanged (172 lines). |
| `relay <uuid>` | Checks the id with `store.Valid`, finds the host, and copies bytes both ways. It takes an id, never a path. It tells `no-host` from `no-endpoint` (a host whose socket path is too long or already removed): `store.Dir.Live` answers the same for both, so it asks `LiveRun` first. The app checks that the welcome names the conversation it asked for. |
| `call <method>` | One JSON request on stdin, one JSON reply on stdout, then exit. |

- **Ready line.** Each channel first writes `devtools-phone-ready 1`, so that output of a shell profile is skipped, as with the bridge.
- **Silence.** `relay` ends after 60 s without input, like the bridge. Otherwise a phone that vanished would keep an idle host alive, since each `ai.watch` counts as use until its connection ends. The conversation protocol has no ping, so the app sends `ai.turn` every 20 s.
- **Channel budget.** sshd allows 10 sessions on a connection by default (`MaxSessions`). The app uses at most eight: the bridge, four relays, three calls.
- **Placement.** The code goes in `internal/phone`, imported only by `cli`. The server stays free of `internal/ai` (import rule 1).

**One stated rule changes.** Today no byte the bridge reads names where it connects. `relay` lets the caller name a conversation of this machine by id. This needs your agreement (section 16).

**Reaching the machines.** The phone uses your existing VPN, or the LAN, and the sshd that already runs on each machine with keys only. A key line can also be limited to the VPN's addresses with `from=`.

**Several machines.** The app dials every paired machine at once and merges the lists itself, as the desktop does. There is no central machine, so one sleeping machine never hides the others.

**Also useful at the desk.** `docs/ai-plan.md` (P6a) lists reading and resuming conversations of other machines as missing. `relay` and `ai.start` are what that needs.

## 3. Keys, pairing and a lost phone

### Pairing

1. `devtools pair iphone`, on the machine, writes a throwaway ssh key to `~/.ssh/authorized_keys`, with `restrict` and an expiry of five minutes. It can run only `devtools phone enroll`, which checks the expiry itself too, because sshd checks it only at login. The terminal shows a QR code with the user, addresses, port, the machine's ed25519 host key and the throwaway key, and below it the same code as text to paste.
2. The app scans or pastes it and pins the host key. It never trusts a host key on first use.
3. The app makes its own keys, once per device: a P-256 key for ssh in the Secure Enclave, usable only after Face ID, and an X25519 key for pushes in the keychain. It sends the public halves. The machine sends its own public key for signing pushes.
4. Only then does the machine send a fresh random challenge, which the app signs with its new ssh key. This proves that it holds the key, and nobody can search for keys that give the same words.
5. Both screens show the same three words, taken from a list of 2,048 and derived from the host key, the throwaway key, the public keys and the challenge. You confirm on the machine. There is one enrolment at a time and one attempt: a second one, or a "no", ends the pairing, and you start again. This stops somebody who photographed the code from pairing first.
6. The machine removes the throwaway line and writes the permanent one, for exactly the key that was confirmed:

```
restrict,command="<profile>/bin/devtools phone --device <enrolment id>" ecdsa-sha2-nistp256 AAAA... devtools:iphone
```

The path is the profile's link, never a store path, so an update does not break it. The enrolment id is random and never used again, also not for the same phone.

**Where Nix owns `authorized_keys`**, the throwaway line cannot be written. sshd reads a second file, `<state>/phone/authorized_keys`, which you add once to `AuthorizedKeysFile` in the system's sshd configuration (NixOS or nix-darwin; home-manager cannot). Pairing then works the same way. Without that file, `devtools pair --key '<public keys>'` takes the keys the app shows, prints the line to declare, and prints a code with the host key and the machine's push key for the app to scan.

`<state>/phone/devices.json` lists the paired devices, and `devtools phone` refuses a device that is not in it. A key therefore needs both the line and the entry.

### On the phone

**The app is locked with Face ID** (Touch ID on an iPad that has it). It locks as soon as it leaves the screen, and shows nothing until Face ID succeeds. The picture iOS keeps for the app switcher is covered.

**The lock is on the key, not only on the screen.** The ssh key is made with `biometryCurrentSet`, so the Secure Enclave signs only after Face ID. Without it the app cannot log in to any machine, whatever a bug in its screens allows.
- One Face ID opens the app and is handed to the key (`LAContext`), so that the logins to all machines and later reconnects do not ask again **(U)**. Locking the app throws that approval away and closes the connections.
- The passcode is not accepted instead. Somebody who has seen you type it could otherwise open the app.
- When a face is added or Face ID is set up again, iOS makes the key useless for good. The phone then has to be paired again at a machine. That is intended. The app then opens nothing it kept: it says what will be lost and erases transcripts, unsent messages and its keys. Otherwise somebody who knows the passcode could add a face and read them.

The app asks once more before it merges, removes a worktree or types into a shell, in case it was left open in somebody's hands. That check is the app's alone.

### Revoking, and a lost phone

`devtools pair remove iphone` records the enrolment id as revoked for good, ends its running channels, forgets its push tokens and deletes the key line. It works at once, before any Nix switch. With `--machines` it does the same on every machine of the config over the existing ssh, and names those it could not reach.

Deleting a key line does not end an ssh connection that is already logged in. So revoking does not rely on it: every channel registers itself under a lock and checks the revocation under the same lock before it does anything. A connection that stays open can only start `devtools phone` with a revoked id, which refuses.

For a lost phone:
1. Run `devtools pair remove iphone --machines`. This is the step that counts.
2. Remove the phone from the VPN. That also covers the machines step 1 could not reach, except for somebody on their LAN.
3. If it may have been unlocked in someone else's hands, treat the machines as compromised, and what they can log in to. Revoking stops the phone. It does not undo what was run.

The ssh key cannot be copied off the device. Cached transcripts are written with complete file protection, set for each file, so iOS encrypts them while the phone is locked. The key that decrypts pushes has to work on the Lock Screen: it lies in a keychain group shared with the extension, is readable after the first unlock since a restart, and never leaves the device.

### What a paired phone can reach

Everything you can. The three words limit what a mistake can do, not what the holder can do:
- `bridge` is the whole server protocol. It opens sessions in any directory, types into any pane and closes them.
- A message to a conversation runs with every permission.
- With an `ssh-agent` line in the config, programs in the panes use the agent of the window you worked in last. A conversation started from the phone can therefore log in to other machines and push to a git remote while a desktop window with an agent is connected.
- `ai.send` takes any absolute path of an image on the machine.

A narrower bridge (no `session.open` outside the workspace roots, no `pane.close`) would not change this, since typing into a shell does the same. It is left out rather than claimed as protection.

### What this does and does not protect against

| Threat | Answer |
| --- | --- |
| Someone on the network | No new listener; ssh keys only; pinned host keys |
| A stolen, locked phone | The key and the cache are unusable; remove the device |
| A stolen, unlocked phone, also with its passcode known | The app and the key need your face. What notifications and widgets show can be read; remove the device |
| A phone taken while the app is open | **Whoever holds it can run anything as you** until the app leaves the screen. Then remove the device and treat the machines as compromised |
| A bug in the app | No sftp, no forwarding and no shell on the ssh login itself, and changes carry the state they expect. Nothing more: see above |
| Apple, or whoever reads a push | Sees ciphertext (section 7) |
| Someone who can send pushes, with a stolen `.p8` | The app shows only what a paired machine signed, and a generic sentence of its own for anything else. A tap leads only where the extension vouched for |
| Hostile text in a transcript | Drawn as text. The app has no web view, and links open only after showing their address. |

`devtools phone` logs the device, the word and the method of each channel, never the content.

## 4. Protocol additions

Everything is added so that older peers keep working. Server features are capabilities, as today. No new kind enters the state deltas, because an older client fails on one (`proto/state.go`).

| Where | Message | Change | Announced by | Phase |
| --- | --- | --- | --- | --- |
| Server | `Agent` | `conversation`: the id of the `devtools ai` conversation in the pane, `""` when not known yet (the server looks it up at most every 5 s). A pane that only shows the view of a host running elsewhere has no run file of its own, and the report of its status carries no id, so the view keeps the id in a file for the server (`<state>/ai/views/<pid>.json`) | the field | M1 |
| Server | `ai.notice {conversation, event, id, turn}` | A host reports a question, a failure or the end of a turn, each once and with its own id (section 7) | `ai-notices` | M2 |
| Server | `ai.open {conversation, cwd}` → `{pane}` | Starts a pane for the conversation, or names the one that is reserved for it (section 6) | `ai-open` | M3 |
| Server | `view.set {session, tab, pane, passive: true}` | Shows one pane on this connection only (section 5) | `view-passive` | M5 |
| Conversation | `ai.hello` reply | `features: [...]`, beside today's `images`, which stays | itself | M1 |
| Conversation | `ai.state {limit, bytes}` | The newest items within both bounds. Open questions are complete, the texts of the queue are cut as today (it may hold 16 MiB, a message 4); `omitted` counts the rest | `state-limit` | M1 |
| Conversation | `ai.send {..., client}` | A UUID made by the app, so that a repeat never sends twice (below) | `client-id` | M1 |
| Conversation | A question gains `token`, also in `ai.turn`; `ai.answer {..., token}` | A random id the host gives each question. An answer with the token of a question that is no longer open is refused as `superseded` | `request-token` | M1 |

The methods of `devtools phone call`:

| Method | Request → reply | Built on | Phase |
| --- | --- | --- | --- |
| `info` | → version, methods, harnesses | | M1 |
| `items` | `{conversation, before, limit}` → older items, also of a conversation without a host | the item log, `store.ScanItems` | M1 |
| `push.set`, `push.test`, `push.status` | tokens and choices; a test push; the last delivery and its error | section 7 | M2 |
| `ai.start` | `{conversation, cwd, harness, model, effort, prompt, images}` → `{pane}` once the host answers its hello, or why it did not. With only the id it resumes | a prepared conversation (new), `ai.open` | M3 |
| `worktree.add` | `{project, branch, from}` → `{path}` | `devgit.AddWorktreeContext` | M3 |
| `image.put` | `{name}` and the bytes → `{path}` | `store.SaveImage` | M3 |
| `image.get` | `{conversation, item, index}` → bytes. The path comes from the item, never from the phone | item log | M3 |
| `worktree.diff` | `{path, base, file}` → stat, patch (at most 256 KiB), highlighting as style classes | `devgit.Diff`, `internal/syntax` | M4 |
| `worktree.plan` | `{path}` → commits, both heads, blockers, and for each conflict the file and its lines | new | M4 |
| `worktree.merge` | `{path, head, main, style, message, remove}` → the new head of main, and what could not be finished after it | new (section 6) | M4 |

Paths are accepted only when they are a worktree of a configured workspace root.

Every request that changes something can be repeated safely: sends by `client`, answers by `token`, a new conversation by its id, a merge by the two heads it expects.

**A message is sent at most once, and the app says when it cannot know.** Exactly once is not possible, since the harness has no such promise: a host can die between handing over a message and writing down that it did.
- The host's owner goroutine admits a `client` id. A repeat that arrives while the first is under way waits for the first.
- The id is written to the record as pending before the message goes to the harness. If that write fails, the message is refused.
- Afterwards the record keeps the ref. A repeat gets the same ref. The last 64 are kept, and an id is refused as too old rather than sent again once it could have been dropped (the app's ids carry their time).
- A host that starts and finds a pending id answers a repeat with `uncertain`. The app then shows "May have been sent" beside the transcript, and only you can send it again.

**Size.** The one basis is the nearest existing code. `ai.search`, where the server also runs its own image off the loop, is 333 lines plus tests; the bridge is 172.

## 5. How the phone gets what it shows

| Thing | Way |
| --- | --- |
| Agent status | `bridge`: snapshot and deltas, without a `view.set` |
| Question in the list | A short `relay` to each waiting conversation: `ai.state {limit: 5}` gives the question, its options and the text before it |
| Projects and worktrees | `catalog.watch`. It is a scan, not a feed, so it runs on opening and on pulling down |
| Transcript | `relay`: `ai.hello`, `ai.watch`, `ai.state {limit: 60}`, then the events after its `seq`. Older items through `items` |
| Answer | `ai.answer` with the question's `token`. The first answer wins; a question answered at the desk is shown as answered there |
| Send, queue, steer, unqueue | `ai.send`, `ai.unqueue`. The message shows as sending, then queued or taken |
| Stop | `ai.interrupt`. The button says "Stopping" until the host reports a new status |
| Subagents | `ai.agent` for those of the harness; a spawned conversation opens like any other |
| Search | `ai.search`, on submit and never while typing, since each call starts a process |
| Diff | The file cards in the transcript, or `worktree.diff` for the whole worktree |
| Terminal | `bridge` with a passive view |

**Questions** come in every form the harness has: several in one request, asked one after the other and sent together; several choices for one question; free text; hidden fields, which the app never stores; and the forms of tool servers. Every request can be declined, with a reason where the harness takes one (Claude does, Codex does not).

**A finished conversation** shows the start of its final message in the list. The app asks `ai.turn` for it, or `items` when the host has ended, once per finished turn, and caches it.

**A conversation whose host has ended** is read with `items`. It is resumed only when you send something, so reading an old conversation starts nothing.

**Claude or Codex started without `devtools ai`** shows its status and title only. Its text is a terminal, readable from M5.

### Passive view

A connection with `passive: true`:
- keeps a tab of its own, so the session's current tab, focus and zoom stay as they are
- is skipped when the server decides the size and colours (`owner`), what the user has seen (`watching`) and whether programs may draw images (`answering`)
- may send keys and pastes to the pane it shows, which do not count as interaction either
- never opens a session or starts a pane, so enter on an exited pane does not start it again
- gets the clipboard of the pane it shows only when you ask for it, and never counts for `event.agent.shown`: both look at the session's current tab today

The phone draws the pane at the desktop's width, and you zoom and pan. **Fit to this screen** is an ordinary `view.set`: it takes the size and says that the desktop follows. Going back to the passive view returns it: to the size of a desktop window that shows the session, and when there is none, to the size it had before, which the server therefore remembers.

This is the most invasive server change. The displayed set of a connection is tied to the session's current tab in several places (`displayed`, `stale`, `show`). That is why it comes late.

## 6. Starting, continuing and merging work

### A new conversation

1. Choose the machine, and a project from the catalog.
2. Choose a worktree, or name a branch: `worktree.add` creates it from main without touching the desktop's tree.
3. Dictate or type the prompt, and attach photos. The app converts HEIC and sends the bytes with `image.put`.
4. The app makes the conversation's id and calls `ai.start`. When that returns, the host runs, and the app opens a `relay`.

`ai.start` writes the prepared conversation, asks the server to open its pane, and waits up to 20 s for the hello of its host. The server cannot tell whether the conversation started: the pane's command falls back to a shell when `devtools ai resume` fails. If no host answers, the app says so and offers the terminal of that pane.

The work goes on even if the phone loses its connection after step 4. A repeat with the same id finds the pane and the conversation instead of starting a second one, since the server reserves the pane for the id before it starts anything.

**The prepared conversation is a file of its own**, `<state>/ai/prepared/<id>.json`, not a spawn spec. A spec looks close but is wrong here: it is made for a child that must answer within ten seconds, expires after sixty, counts against the spawn limits, needs a depth, marks the conversation as spawned by another agent, and carries no images. A prepared conversation:
- counts as yours, loads your own MCP servers, and counts against no limit
- waits up to a day, and is then removed
- carries the images by the names `image.put` gave them
- stays until its first message has a ref. That message is sent with the conversation's id as its `client`, so a host that dies in between does not send it twice

### Where it runs

**Decision: in a new tab of the worktree's session, not made current.** The server starts the pane as it does after a restart: your login shell, direnv, then `devtools ai resume <id>`.

- The harness gets your `PATH`, direnv and, on the Mac, the login session of the server. A harness started from an ssh login may not reach the keychain **(U)**.
- The conversation is waiting in its worktree when you are back at the desk.
- A live upgrade of the server keeps it running. After a cold restart its pane sleeps like every other until somebody opens it, at the desk or with `ai.start`; the app shows it as not running.

This needs one new operation in the server's model: add a tab without selecting it, and start its pane although nobody displays the session. If a pane that has not started yet already holds the conversation, that pane is started instead. As with resuming today, it works only when no `shell` is configured for the server.

### Merging

1. `worktree.plan` lists the commits, the two heads and what stands in the way: uncommitted changes in either tree, a working agent, conflicts.
2. You read the diff and confirm.
3. `worktree.merge` prepares the result away from both trees, then publishes it:
   - **Prepare.** In a temporary worktree it rebases the commits onto main, or squashes them with the message from the app (today's form opens an editor). A conflict, a hook or a failed signature ends here. The temporary worktree is removed, and nothing you can see has changed.
   - **Publish.** It checks again that both heads are the expected ones, both trees are clean and no agent works there. Then it fast-forwards main, which git does or refuses as a whole.
   - **Finish.** It moves the branch to the new commits with `git reset --keep`, or removes the worktree if you asked. If this step fails, main is merged and the branch still has its old commits. The app says exactly that; nothing is lost.
4. After a conflict the app offers to send the file and lines to the agent.

`devtools merge` has the weaknesses this avoids (section 1). It should move to the same function.

If you sign commits with a key that lives in an agent, signing may fail in an ssh login **(U)**. The merge then ends in "Prepare" and says why.

Removing the worktree afterwards is a switch. It is refused while the worktree has uncommitted files or a working agent, and never forced. The app never pushes, since its own ssh login carries no agent for your git remote. An agent or a terminal in a pane can (section 3).

## 7. Notifications and Live Activities

### Who sends

**The conversation's host reports, the server decides, and a short-lived child sends.** The server runs its own image, `devtools phone push`, as it does for `ai.search`. There is no second service to supervise.

The status the server has today is made for drawing and is not enough. "Done" is dropped when a focused window shows the pane, reports from outside panes are merged and do not say how a turn ended, and a second question right after the first changes no status.

1. **Report.** The host of a `devtools ai` conversation, in a pane or outside, sends `ai.notice` for each question, failure and finished turn, with an id. After a reconnect it reports the open question and the last turn again, and the server drops the ids it knows. Plain Claude or Codex in a pane has no host: there the tracker's change to "needs you" or out of working is used, taken before a window can mark it as seen. A failure looks like "done" there, and neither is told: only a `devtools ai` conversation can be followed.
2. **Decide.** "Needs you" and "failed" always notify. "Done" notifies only for a conversation you follow: Follow is in the conversation's menu and is stored with `push.set` on its machine. A finished conversation that another one spawned sends nothing, since its parent reads the result. One that asks does, since only you can answer.
3. **Are you at this machine?** If a window on this server had input in the last two minutes, the server waits 60 s and sends only if the question is still open or the turn is still the last. It does not use `event.agent.shown`, which stays true when you walk away from a focused window.
4. **Ask.** The child asks the conversation's host with `ai.turn` for the question with its token, or the final message.
5. **Send.** It signs and encrypts the text for each device and posts to Apple with `curl` through `internal/platform`. The payload and token go in on stdin, never on the command line, and `curl` runs with `-q`, so that a `~/.curlrc` changes nothing. Device tokens are accepted only as hexadecimal.
6. It tries three times within two minutes, then stores the error for `push.status`.

A machine without a running devtools server sends no notifications. The app says so.

The app shows the last delivery and its error for each machine, with a button for a test push.

### What leaves the machine

| Part | Who can read it |
| --- | --- |
| "An agent needs you", an opaque id, the time, the size, the device token | Apple |
| Machine, project, title, question and options, cut so that the whole encoded payload stays below 4 KB | Only the phone. HPKE with its X25519 key: `crypto/hpke` in Go, CryptoKit on the phone |
| Live Activity: state, since when, a random id | Apple |

- **Signed.** Go's HPKE has only the mode that does not say who sent a message, and the phone's public key is no secret. So the machine signs the text with its own Ed25519 key, pinned at pairing, together with the enrolment id, the event's id and the time. The extension ignores what is not signed, meant for another device, already seen or older than an hour.
- The notification extension decrypts the text. If it cannot, it shows a generic sentence of its own, and a tap on it only opens the app.
- The question appears on the Lock Screen only if you allow it. By default the notification names the project.
- The signing key (`.p8`) can be [limited to this app](https://developer.apple.com/documentation/usernotifications/establishing-a-token-based-connection-to-apns). It lies outside the Nix store, on every machine that notifies, and the config names its file. Whoever takes it can send generic notifications to the app, but not read or forge a question; Apple can revoke it. The signed token is cached, since Apple wants it renewed every 20 to 60 minutes and no more often.
- `net/http` stays forbidden. macOS ships a `curl` with HTTP/2; the Linux package names its own.

### Answering from a notification

One question with a single choice of at most three gets a button for each, and Reply for your own words. Anything else opens the conversation.

A button opens the app. Face ID unlocks it, and the app sends the chosen answer with the question's token and shows the conversation. The choice was made in the notification, so it is not asked again. A late answer never reaches a newer question.

**Nothing is sent in the background.** An answer runs with every permission, so it needs the same lock as the app, and a phone that is merely unlocked is not enough. This also means that no answer depends on the few seconds iOS gives an app in the background. If the machine does not confirm, the app is open and says so: "Not confirmed", with a button to try again, which is safe because of the token.

One thing is **(U)**: whether the extension can label the buttons with the options. If not, the notification has one button, Answer, which opens the question.

### Live Activities

One activity follows one conversation. It starts on the phone when you send a message or tap Follow, and shows the name of the project, never a title: a title is made from the first line of what you wrote, and the Lock Screen shows it to anybody. The conversation's machine updates it on a change of state, and every 20 minutes while it works. Each update has a stale date 30 minutes ahead, and the app draws the stale state itself: a sleeping machine does not leave "working" on the screen, and a long turn does not look stale. iOS ends an activity after eight hours.

Each activity has its own push token, which iOS may replace at any time. The app sends the new one to the machine with `push.set` when it runs; until then updates are lost and the activity goes stale. An activity raises its own alert when the conversation needs you. The server therefore sends no notification for a conversation with a live activity, unless Apple refused the update.

There is no live activity across machines, since no process sees them all. The widget draws from what the phone last heard: the last decrypted push or the last visit to the app. It says when that was. For the badge, each encrypted payload carries its machine's number of waits, and the extension adds up the last number of each. The app corrects it on opening.

**A push is a hint, never the state.** Apple keeps only one notification per app for a phone that is offline, and one that was answered at the desk stays until the app opens. On opening, the app always asks the machines.

## 8. Offline, reconnecting, asleep

**Opening the app.** After Face ID the last known list and transcript appear at once, marked with their time. Behind them the app dials every machine and takes the snapshot and the bounded state.

| Situation | Behaviour |
| --- | --- |
| Written while offline | Stays on the phone with its `client` id and is sent on reconnect. If the conversation moved on, the app asks first |
| Reply lost | The app repeats the same `client`. If the host answers `uncertain`, or is too old for `client`, it says "May have been sent" and you decide |
| Answer | Cannot be given without a connection and is never kept for later. Sent only for the question it was made for, by `token` |
| Stop, merge, remove | Never kept for later |
| Host started again | `ai.hello` gives a new `gen`; the app takes the state again |
| Server upgraded itself | Connections drop for about half a second; the app redials |

**A machine that sleeps cannot be reached or woken by any of this.** After a push the server therefore keeps the machine awake for 30 minutes, for conversations outside panes too. That stops idle sleep only, not a closed lid. The app cannot tell a sleeping machine from one without a network, so it says "Not reachable since 14:02".

## 9. Version skew

The app and the machines are updated separately, and a running conversation keeps the build it started with.

| Pair | Rule |
| --- | --- |
| App and `devtools phone` | `info.methods`. A machine without the command says so, and the app asks for an update there |
| App and server | `welcome.caps` |
| App and conversation host | `features`, and `unsupported` for each request. An older host ignores a field it does not know and answers ok, so the app uses `limit`, `client` and `token` only when the feature is named. Without them it takes the whole state, never repeats a send, and answers only from the open conversation |
| Unknown fields, messages, item types, delta kinds | Skipped or shown as a plain row, never an error. After an unknown event the app takes the bounded state again |

An action a machine lacks is shown disabled, with the machine to update.

The conversation protocol is young: it changed in 11 commits between 10 and 21 December. The app follows it, so it lives in this repository, and a protocol change and its Swift part go into the same commit.

## 10. The app

| Module | Holds |
| --- | --- |
| `Wire` | Framing, `Codable` messages, state deltas, folding of conversation events. No UI |
| `Link` | SwiftNIO SSH, host key pinning, redial, channel budget. One actor per machine |
| `Store` | Cache, outbox, observable models; files protected by iOS |
| `Transcript` | A UIKit list inside SwiftUI |
| `Terminal` | The row view, the key row, hardware keys |
| `App` | SwiftUI screens, one compact and one regular layout for every device |
| `Push`, `Activity` | The notification extension, the Live Activity and widget |

- **State** flows one way: `Link`, `Store`, views. A view never talks to a connection.
- **Transcript renderer.** Finished items are laid out once, off the main thread, and only the last one grows. SwiftUI markdown libraries dropped many frames while text streamed in [one benchmark](https://forums.swift.org/t/tried-to-make-a-fast-markdown-library-for-streaming-llm-text/90297), by the author of a competing library.
- **Terminal renderer.** No terminal emulator. devtools sends rendered rows in a small closed grammar; the app parses them and draws glyph runs with CoreText. Keys go back by name, and dictation as a paste.
- **ssh.** [SwiftNIO SSH](https://github.com/apple/swift-nio-ssh) takes a Secure Enclave key directly. It is a 0.x library of building blocks and has no post-quantum key exchange yet. M0 tests one pinned release.
- **Size.** The Go counterparts of `Wire` and the row parser are `proto` (2,466 lines), `ai/wire` (2,243, both sides), `ai/conv` (1,095) and `rowfilter` (375). From these, that part is estimated at 3,000 to 5,000 lines of Swift. The screens have no counterpart to estimate from.

## 11. Testing

- **Shared examples.** The 106 server and 44 conversation messages and the row files in `testdata` run as Swift tests too.
- **Folding.** A new Go test feeds the 47 recorded harness scenarios through `conv.State` and writes the resulting states. Swift must arrive at the same ones. This is the guard against drift.
- **End to end on the Mac.** `Link` against a private sshd, a real server and the fake harnesses of `aitest`. The connection is cut at every message boundary, and no message, answer, conversation or merge may happen twice. The host is killed at every step of a send, and the app may say "may have been sent" but never sends again by itself.
- **Go.** Two connections sending the same `client` at once; a merge that fails at each step, by conflict, hook, signature and a moved head, with both trees compared before and after; a channel opened while its device is being removed; an enrolment with a second phone; the words and their refusals; `relay` with an invalid id, a dead host and a silent client; `pair` and `remove` with open sessions; the push rules against a fake `curl`; a passive view that changes neither size, colours, tab, focus nor "done".
- **By hand, on devices.** Notifications, the Lock Screen, a sleeping VPN, dictation.

## 12. Distribution

| Stage | Way | Limits |
| --- | --- | --- |
| M0 | Development install from Xcode, with the existing company account | The devices have to be registered in the team |
| From M1 | Internal TestFlight | A build lasts 90 days; your Apple account has to be a user of the team |

The account belongs to a company, which has consequences:
- Registering the app and making the push key needs the role Account Holder or Admin, or a developer role with access to certificates and identifiers.
- Whoever has such a role in the team can also make push keys and sign a build of this app. They cannot use your ssh key without your face, but the team is part of what you trust.
- The app id cannot simply be taken along if you leave the team. Moving to another team means pairing the devices again.

The App Store brings review and no benefit for one user. Nix supplies XcodeGen and the shell but cannot build or sign the app. The full screen of the iPhone Duo needs the 27.1 SDK; the installed Xcode beta has 27.0.

## 13. Phases

There are no durations, because nothing here gives a basis for them. Each phase is useful without the next.

| After | You can | You cannot yet |
| --- | --- | --- |
| M1 | See every agent on every machine, read, answer, send, queue, steer, stop, search | Be notified, start or resume a conversation, see the diff of a worktree |
| M2 | Be notified, and answer from the notification | Start or resume |
| M3 | Start work in a new worktree, resume, send photos | Review a whole worktree, merge |
| M4 | Read the diff, merge, remove the worktree | See a terminal |
| M5 | Watch and use terminals; work beside them on an iPad | Follow a turn on the Lock Screen |
| M6 | Follow a conversation as a Live Activity | |

### M0: the unknowns

**Scope:** throwaway code only.
- ssh from a real iPhone with a Secure Enclave key, to the Mac and to a Linux machine.
- One Face ID for the logins to several machines and for a reconnect ten minutes later.
- From a notification button to an answered question with the VPN asleep, and buttons labelled by the extension.
- One encrypted push through `curl`.
- `claude` and `codex` started from an ssh login and by the server, on the Mac.
- A rebase of signed commits from an ssh login, if you sign commits.
- Folding the recorded scenarios in Swift.
- A push decrypted and its signature checked on a locked phone after a restart.

**Accept:** a written result for every **(U)**. Twenty measured starts each on Wi-Fi and cellular, from Face ID to live data.
- Face ID is asked once per opening. If the approval cannot be shared between logins, the app keeps one login per machine open for as long as it is on the screen, and the design is looked at again.
- Start: if the median on cellular is above three seconds, transport is decided again before M1.

### M1: see and answer

**Scope:** `devtools pair`, `devtools phone` with `bridge`, `relay`, `info` and `items`; `Agent.conversation`; the four additions to the conversation protocol; the app with its lists, transcript, questions, composer and search, in both layouts.

**Accept**
- A question asked on a Linux machine is answered from the phone, and the turn goes on at the desk.
- The connection is cut while a message is sent: it arrives once. The host is killed while a message is sent: it arrives at most once, and the app says that it may have been sent.
- An answer to a question that was replaced meanwhile is refused, also when the harness gave both the same id.
- A second phone with a photographed code cannot be paired.
- Without Face ID nothing is shown and no login succeeds, also with the right passcode. After a face is added, the phone has to be paired again.
- `devtools pair remove` ends the open channels, and the ssh connection that is left can start nothing.
- With the app open all day, no pane on the desktop changes size and no "done" disappears.

### M2: be notified

**Scope:** `ai.notice`, Follow, `devtools phone push`, signing and encryption, the extension, answers from notifications, the 30 minutes awake, delivery status and test.

**Accept**
- A question in a pane and one in a conversation outside a pane both reach a locked phone.
- Leaving the desk with that very window focused still brings the notification.
- A captured payload holds no title, name or question in clear text.
- A wrong key shows its error in the app.
- Two questions right after each other bring two notifications, and a reconnect of the host brings none.
- A button in a notification on an unlocked phone sends nothing before Face ID.
- A push with a wrong signature, or one sent a second time, shows no text.

### M3: start and continue

**Scope:** `ai.start` with prepared conversations, `ai.open`, `worktree.add`, images both ways, and the menu: switch harness, model, compact, rename, rewind, fork.

**Accept**
- A new branch, conversation and photo from the phone, with the desktop's current tab unchanged.
- The reply to `ai.start` is lost and the request repeated: one conversation and one pane exist, and the prompt was sent once.
- A harness that does not start is reported as such, not as a running conversation.
- Yesterday's conversation is continued, and is found at the desk in its worktree.

### M4: review and merge

**Scope:** `worktree.diff`, `worktree.plan`, `worktree.merge`.

**Accept**
- An idea becomes a merged branch without a desk.
- A merge after main has moved is refused. One that ends in a conflict, a hook or a failed signature leaves both trees as they were.
- When the last step fails, main is merged, the branch keeps its commits and the app says so.

### M5: terminals, and the iPad

**Scope:** the passive view, the row view, the key row, hardware keyboard, panes side by side, the menu bar.

**Accept**
- Watching changes neither size, colours, tab, focus nor "done" on the desktop.
- Neovim and Claude Code are usable on an iPad with a keyboard.

### M6: at a glance

**Scope:** Live Activity, widget, several windows on the iPad.

**Accept:** the activity of a machine that fell asleep goes stale instead of saying "working".

## 14. Risks

| Risk | Answer |
| --- | --- |
| The phone's key gives full control of every paired machine | Section 3. It cannot be designed away while harnesses run with every permission |
| Locking at once is a nuisance when you change apps often | Face ID takes a moment only. If it annoys, a short grace period is one setting, at the price of an open door for as long |
| Reconnecting after each change of app is slow: Face ID, VPN, ssh, state | The cache is shown first and the state is bounded; measured in M0 |
| The VPN drains the battery or gets switched off | There is no fallback. If this happens in practice, an encrypted relay is the next design |
| The Swift folding drifts from `conv.State` | The folding suite, one repository, and taking the state again when in doubt |
| Notifications stop without anyone noticing | Delivery status and test in the app |
| SwiftNIO SSH is 0.x | Few parts are used, behind `Link` |
| The host's part is larger than the phone's: tokens, pending sends, notices, prepared conversations | Each is useful at the desk too, and each is announced as a feature, so the phases can ship one at a time |
| Tabs pile up at the desk from phone work | They are ordinary tabs. If it annoys, the headless alternative (section 15) needs no change of protocol |
| A yearly fee, and builds that expire | Accepted |
| One person maintains two languages | The app holds no logic that a machine could hold: git, search, highlighting and push rules stay in Go |

## 15. Rejected alternatives

| Alternative | Why it was rejected |
| --- | --- |
| Rewrite devtools in Rust or Swift | Replaces working code, and the phone gains nothing. The client logic the phone needs is 17,745 lines, 12 % of the code |
| Compile the Go client packages into the app | It builds for iOS and would end drift, but adds a second runtime, a C boundary and Swift copies of the types anyway, to save mostly event folding and row parsing. Reconsider if the folding suite keeps breaking |
| A gateway on each machine with an API of its own | A third protocol and a resident process. Each feature would be built twice, and the desktop would gain nothing. The best reason for it, resuming from a sequence number, is met well enough by a bounded state. Reconsider for a second kind of client |
| HTTPS or WebSocket on the VPN | Breaks the rule that nothing listens, and needs certificates and a login of its own |
| A web app | Can push without a paid account, but offers no Live Activities and weak answers from notifications. A script injected through a transcript would act as you. Its login could not be tied to Face ID in the Secure Enclave the same way |
| A relay server of our own | A service to run and secure, needed only without ssh or a VPN |
| React Native or Flutter | The transcript, terminal, ssh key and extensions would be native code anyway, and there is no Android device to serve |
| An ssh terminal app plus a notification service | Works today, but typing into a terminal UI on glass is the experience to avoid |
| `devtools ai mcp` over ssh as the protocol | It refuses to send or answer for outside callers, and its texts are made for a model |
| A separate notification service | One more process that can stop unnoticed. The server always runs |
| Conversations from the phone as headless hosts | They end after 30 idle minutes, are not in a tab at the desk, and on Linux end with the server's unit |
| A weaker "answer only" device | An answer is free text to an agent with every permission. It would promise a limit it does not have |
| Answering in the background, without opening the app | It needs a key that works without Face ID, which anyone holding the unlocked phone could use. It also depends on a VPN and ssh waking within seconds |
| The passcode as a way around Face ID | It can be watched, and it is the first thing a thief of an unlocked phone learns |

## 16. Decisions

### Decided by the user

1. **Apple account.** The existing paid developer account of the user's company is used. Notifications are possible from the start (section 12).
2. **Face ID.** The app is locked with Face ID. This plan takes it strictly: the key needs Face ID too, the app locks as soon as it leaves the screen, and an answer from a notification goes through the app (sections 3 and 7).
3. **Access.** Behind that lock the phone may do on the machines whatever the user can, including what the `ssh-agent` line lets panes reach.
4. **Transport.** sshd already runs with keys only and is reached through the existing VPN.

### Proposed defaults, not yet confirmed

| # | Decision | Recommended default |
| --- | --- | --- |
| 1 | May a device that logs in over ssh name a conversation by id and be connected to its host? This relaxes the bridge's rule. | Yes, by id only, never by path |
| 2 | Do conversations started or resumed from the phone open a tab at the desk? | Yes, never made current |
| 3 | How long does a machine stay awake after it asked you something? | 30 minutes. For a Mac that stays at home, turning idle sleep off on mains power is more reliable |
| 4 | Which events notify? | "Needs you" and "failed" always; "done" only for conversations you follow |
| 5 | Is the question's text shown on the locked screen? | No, only the project |
| 6 | May `devtools pair` write to `~/.ssh/authorized_keys`? | Yes. Where Nix owns that file, declare a second one that devtools may write (section 3) |
| 7 | Push through `curl`, or an exception for `net/http` in one package? | `curl`; the source rule stays whole |
| 8 | Does the app live in this repository, under `ios/`? | Yes |
| 9 | Should `devtools merge` move to the merge that is prepared in a temporary worktree? | Yes, and it is worth doing without the phone |
