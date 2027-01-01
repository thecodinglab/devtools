# The protocol between the phone and a machine

This is the contract behind [mobile-plan.md](mobile-plan.md): what crosses the ssh connection, the additions to the two protocols devtools has, and what a push holds. The Go side and the Swift side are each written against it.

The types are the authority for names and bounds. This document says what they mean together, and what each side must do.

| Part | Types | Examples, read by the tests of both languages |
| --- | --- | --- |
| ssh, pairing, calls, files, pushes | `internal/phone/phonewire` | `internal/phone/phonewire/testdata/{wire,files,push,vectors}` |
| Server protocol | `internal/proto`; the additions in `phone.go` | `internal/proto/testdata/wire/*.json` |
| Rows of a terminal | the package comment of `internal/client/rowfilter` | `internal/proto/testdata/rows/{valid,invalid}.txt`, one Go-quoted string per line; widths and clusters in `internal/client/rowfilter/testdata`, from which `ios/widths.sh` makes the app's table |
| Conversation protocol | `internal/ai/wire`, `internal/ai/conv`, `internal/ai/harness` | `internal/ai/wire/testdata/*.golden` |
| Folding of events | `conv.State.Apply`, and `State` of `internal/ai/wire/remote.go` | `internal/ai/wire/testdata/folding/*.json` |

`go test <package> -update` writes the examples of a package again. An example is never edited by hand, and a change of one is a change of the protocol.

**Status.** Both sides are written. `ios/e2e.sh` runs the app's modules against the real devtools behind a private sshd: a pairing, a question, an answer, messages over a connection that is cut, a start, a merge, a terminal, a push and a removal. A capability, feature or method is announced only by a build that does what it says; any other request is answered `unsupported`.

## 1. Rules for every message

- **Frame.** Four bytes of length, big-endian, and one JSON object of that length, 1 byte to 4 MiB (`proto.MaxMessage`). A length of 0 or above the bound ends the connection.
- **Envelope.** `t` is the type; `id`, a positive integer, is in a request and its reply, and absent elsewhere. Replies are `{"t":"ok","id":N,...result}` and `{"t":"err","id":N,"code":"...","text":"..."}`. `text` is one sentence for the user.
- **Optional members** are left out when empty, `0` or `false`. A receiver takes a missing member as that value, takes `null` as missing, and ignores members it does not know. The machine writes `[]`, never `null`, for a list that is not optional.
- **Unknown values.** An unknown `t` without an id is ignored. Unknown words of an enumeration (a status, an item type, a blocker) are shown as something plain, never an error. Codes the app does not know are shown by their text.
- **Times** are unix milliseconds, except where the member is Apple's or says seconds (`expires`, `content-state.since`, `iat`).
- **In the conversation protocol and `ai.search`** the members `at`, `started`, `resets_at` and `updated` are RFC 3339 text with up to nine decimals, and durations (`duration`, `window`) are nanoseconds.
- **Bytes** inside JSON are base64 with the standard alphabet and padding.
- **Ids.** A conversation is a version 4 UUID in lower case (`store.Valid`). Devices, pairings, events, activities and tokens of questions are 32 lower case hex digits.
- **Text** from a transcript, a branch, a file or a harness is foreign. It is drawn as text, without control characters.

## 2. The ssh side

### The login

The app logs in as the user with its P-256 key (`ecdsa-sha2-nistp256`), whose line in `authorized_keys` allows one command:

```
restrict,command="<profile>/bin/devtools phone --device <device>" ecdsa-sha2-nistp256 AAAA... devtools:<name>
```

`<profile>/bin/devtools` is the absolute link of the profile, never a store path. `from="<patterns>"` follows `restrict` when the pairing was asked for it. The app checks the host key, raw ed25519, against the one it pinned, and accepts no other kind. It offers `ssh-ed25519` first and prefers it; its library names the ECDSA kinds after it, and a machine that shows one of those is refused like one with another key.

Each command is one session channel with an `exec` request, without a terminal, environment or forwarding. `devtools phone` takes its words from `SSH_ORIGINAL_COMMAND`, at most 256 bytes, separated by single spaces, of `[a-z0-9.-]` only (`phonewire.ParseCommand`). No word reaches a shell.

| Words | Channel |
| --- | --- |
| `bridge` | the server protocol, until either side ends |
| `relay <conversation>` | the conversation protocol of the host that runs it |
| `call <method>` | one request, one reply (section 8) |
| `enroll` | a pairing, with the throwaway key alone (section 4) |

### The first line

The first line of output is `devtools-phone-ready 1` or `devtools-phone-error <code> <text>`, ended by a line feed. After an error line the program ends with status 1. The app skips everything before the line that begins with one of the two prefixes, at most 64 KiB, and gives up after 15 s. The number is the version of this contract; the app refuses one above its own and asks for an update of itself.

| Code | Meaning | The app |
| --- | --- | --- |
| `revoked` | the device was removed | says so, stops dialling, deletes the machine's cache |
| `unknown-device` | the device is not in `devices.json` | says that the phone has to be paired again |
| `usage`, `invalid` | not the words, or not an id | an error of the app |
| `no-host` | relay: no host runs the conversation | reads it with `items` |
| `no-endpoint` | relay: a host runs and has no socket that answers | shows it as running, offers its terminal |
| `expired` | enroll: the pairing is over | starts again with a new code |
| `busy` | 16 channels of the device run | waits a second and tries again |
| `internal` | anything else | shows the text |

A channel that ends without either line, with exit status 127 or 126, is a machine whose devtools is missing or older than `devtools phone`.

### Before the ready line

Under the lock `<state>/phone/lock` the program finds the device in `devices.json`, checks that it is not revoked, counts the channels, and writes `channels/<pid>.json`. Only then does it do anything else. `devtools pair remove` revokes under the same lock and then ends every process whose file names a device that is not paired. So a channel either sees the revocation or is seen by it. The file of a process that may still run stays, and a second removal, by the name or by the id of the device, tries again to end it.

### Each channel

- **bridge** runs `remote.Bridge` unchanged. Its own line follows: `devtools-bridge-ready 1`, or `devtools-bridge-error no-server <text>`. The app sends `hello` with `kind` `interactive`, no `env`, `tty` or `agent`, and pings every 5 s. The bridge ends after 60 s without input.
- **relay** checks the id with `store.Valid`, then `store.Dir.LiveRun`, which tells `no-host`, then `Live` and the connection, which tell `no-endpoint`; it connects only to a socket of its own user. The ready line comes once the socket is connected. Then bytes are copied both ways untouched. The first message of the app is `ai.hello`, and it checks that the welcome names the conversation it asked for. The relay ends after 60 s without input, so the app sends `ai.turn` with an empty ref every 20 s; an err to it is an answer too.
- **call** is section 8.

The app has at most eight channels on a connection: the bridge, four relays, three calls. sshd allows ten by default. A connection that ends ends its channels.

`devtools phone` logs the device, the word, the method and the result of each channel to `<state>/phone/log`, never content.

## 3. Files of the phone

All lie in `<state>/phone`, where `<state>` is `proto.StateDir()`. The types are in `phonewire/files.go`, the examples in `testdata/files`.

| File | Holds | Written by |
| --- | --- | --- |
| `lock` | the flock for all of these | |
| `devices.json` | the paired devices; the ids of removed ones for good, with their name, the hash of their key and the machines that still have to remove them | `devtools pair` |
| `channels/<pid>.json` | one running channel | `devtools phone` |
| `push.json` | what each device asked for, its tokens, its last deliveries | `push.set`, `devtools phone push` |
| `wanted.json` | the same without devices and tokens, for the server (`proto.PushWanted`) | whoever changes `push.json` |
| `sign.key` | the machine's ed25519 seed, 32 bytes | the first pairing |
| `apns.json` | the cached token for Apple's service | `devtools phone push` |
| `merges.json` | the last 32 merges, for repeats | `worktree.merge` |
| `authorized_keys` | the key lines, where Nix owns `~/.ssh/authorized_keys` | `devtools pair` |
| `pair.sock` | a pairing in progress | `devtools pair` |

A file that is missing is empty. One that cannot be read or parsed is an error and refuses the login; it is never taken as empty.

## 4. Pairing

### The code

`devtools pair <name>` makes a throwaway ed25519 key and a random pairing id, writes this line, and shows the code as a QR code (byte mode, error correction M) and as text:

```
restrict,expiry-time="YYYYMMDDHHMMSS",command="<profile>/bin/devtools phone enroll --pairing <pairing>" ssh-ed25519 AAAA... devtools-pair:<pairing>
```

`expiry-time` is in the machine's local time, as sshd reads it. `phone enroll` checks the expiry of five minutes itself too.

The three codes are a prefix and base64url without padding. Integers are big-endian; a string is one byte of length and its UTF-8, never empty; the last four bytes are the first four of the SHA-256 of all before them. Blanks and line breaks are ignored when reading.

| `devtools-pair-1.` | Bytes |
| --- | --- |
| version, 1 | 1 |
| pairing id | 16 |
| expiry, unix seconds | 4 |
| host key, raw ed25519 | 32 |
| throwaway key, the ed25519 seed | 32 |
| port | 2 |
| user, at most 64 | 1 + n |
| name of the machine, at most 64 | 1 + n |
| number of addresses, 1 to 8 | 1 |
| each address, at most 255: a name, IPv4 or IPv6 without brackets | 1 + n |
| checksum | 4 |

`devtools-keys-1.` (app to machine): version, ssh key (65, X9.63 uncompressed), push key (32, X25519), name, checksum.
`devtools-machine-1.` (machine to app): version, device (16), host key (32), signing key (32), port, user, name, addresses, checksum.

### The exchange

```
app      logs in with the throwaway key, checks the host key against the code
app      exec "enroll"
machine  devtools-phone-ready 1
app      {"t":"enroll.keys","id":1,"ssh_key":..,"push_key":..,"name":"iPhone","app":"0.1 (1)"}
machine  {"t":"ok","id":1,"challenge":..,"sign_key":..}
app      {"t":"enroll.proof","id":2,"signature":..}
machine  {"t":"ok","id":2}                          both show the three words
machine  {"t":"enroll.done","device":..,"name":"iphone"}   after the user said yes on the machine
```

The challenge is made after the keys have arrived, so that nobody can search for keys that give the same words. A pairing takes the first `enroll.keys` and no other: once they came, a second channel, a wrong signature, a "no" or the end of the channel before the yes ends the pairing, removes the throwaway line, and says so on both sides (`err` or `enroll.refused`, with `expired`, `invalid`, `refused` or `internal`). A channel that ends before it sent keys is no matter: the app may have changed to another address.

`devtools phone enroll` is only the messenger: it passes the messages to the running `devtools pair` over `pair.sock`, which holds the state, asks the user and writes the files. The first message on that socket is its own, `enroll.begin {pairing}`, and never leaves the machine. Without that program there is no pairing.

**Transcript.** The concatenation of these, each as four bytes of length and its bytes: `devtools-enroll-1`, pairing id, host key, throwaway public key, ssh key, push key, signing key, challenge, name. H is its SHA-256.

**Words.** The first 33 bits of H, eleven each, most significant first, as indexes into the 2,048 words of BIP-39's English list (`phonewire/words.txt`).

**Signature.** ECDSA P-256 with SHA-256 over `devtools-enroll-proof-1`, a line feed and the 32 bytes of H; r and s as 32 bytes each. Face ID is asked for it once.

After the yes, the machine writes the device to `devices.json`, then its key line, then removes the throwaway line, then sends `enroll.done`. If the app loses the connection after the words, it logs in with its own key: `info` gives it its device id.

`testdata/vectors/enroll.json` has fixed keys, the three codes, the transcript, the words and a signature.

### Where Nix owns `authorized_keys`

When `~/.ssh/authorized_keys` leads into the Nix store, `devtools pair` writes both lines to `<state>/phone/authorized_keys`, provided that the user has declared it as a second `AuthorizedKeysFile` and made it. Once that file exists the lines go there, wherever the first one leads. Otherwise it explains the two ways: declare that file, or `devtools pair <name> --key '<devtools-keys-1...>'`, which adds the device, prints the line to declare and the `devtools-machine-1.` code. By hand the user compares nothing: the keys were carried by the user in both directions.

### Removing

`devtools pair remove <name>` moves the device's id to `revoked`, drops its entry of `push.json`, writes `wanted.json`, ends its channels and deletes its key line, in this order. It fails while a channel may still run. `--machines` runs `devtools pair remove --key-hash <SHA-256 of the ssh key, hex> <name>` over ssh on each machine of the config, which removes the devices with that name or that key; exit status 4 says that there was none.

The machines that have not confirmed it are kept with the hash of the key, and `devtools pair list` names them. `devtools pair remove --machines` with the name, or the id, asks those again, by `--key-hash` alone: another phone may have the name by then. Only exit status 0 or 4 confirms it. "unknown command" does not: the devtools on the PATH there may be older than the one the phone's line names (`--program`). `devtools pair remove --forget <machine>`, with the name or the id, drops a machine from those without asking it.

Every edit of `authorized_keys` by devtools is made under `lock`. An edit of another program is lost only when it lands between the last look at the file and the rename that follows at once. Whatever line comes back, a device that is not in `devices.json` is refused.

## 5. Additions to the server protocol

All are in `internal/proto`. Each needs its capability in `welcome.caps`, but for the one member.

The `hello` of the app claims `ai-hosts` beside what else it reads, so that the server tells it of the hosts outside of a pane.

**`agents[].conversation`** is the id of the conversation of `devtools ai` in the pane, absent while it is not known. The server looks it up at most every 5 s: the run file of the pane's process, else its view file `<state>/ai/views/<pid>.json` (`store.ViewFile`), which a view of a host elsewhere keeps. A change is an ordinary delta of the agent. *Older server:* absent; the app shows status and title only.

**`ai.notice`** (`ai-notices`) comes from a host on this machine, never through a bridge. The request, ids, bounds and the rule for a repeat are at `proto.AIHostNotice`; the reply is `{"known":bool}`. Order: a host sends its notices in the order they happened, one request at a time. A host that sends no `ai.host`, one in a pane, connects only while a notice waits for its answer, and closes the connection after it. *Older server:* the host sends none, and `info` answers `notifies_not: "old-server"`.

**`ai.open`** (`ai-open`): `{conversation, cwd, name?}` → `{pane, tab, session, started}`, at `proto.AIOpen`. Codes `invalid`, `no-dir`, `limit`, `unsupported`. A session opened for the conversation has it in its first pane. A pane that only shows the conversation, as a view of a host elsewhere does, is not taken for it. At most 64 conversations at a time have a pane and were not seen in it yet; one more is `limit`. *Older server:* `ai.start` answers `no-server`.

**`view.set` with `passive`** (`view-passive`): `{session, pane, passive:true, clipboard?}` → `view.ok`, then `frame` messages at the size of the pane.
- `session` and `pane` are required, `cols` and `rows` are sent as 0 and ignored. A pane that has never started is `no-pane`; one whose program ended is shown as it is.
- `view.ok` names the pane as the only one of `panes`. The size is in the frames (`cols`, `rows`): the first is whole (`full`), and so is the one after the desktop changed the size.
- `input.key`, `input.paste` and `input.mouse` go to that pane and count as nothing else. `pane.scroll` scrolls this view alone. `input.focus` and `view.colors` are ignored.
- An ordinary `view.set` on the same connection takes the size, as any window. A passive one, `view.clear` or the end of the connection gives it back: to the size of a window that shows the session, else to the size the session had before; the same holds for the colours. The server knows the app by the passive `view.set` it sent earlier on the connection, so after every connect the app sends a passive one before an ordinary one.

*Older server:* the app does not offer terminals. It never sends `passive` to it, since that server would take it for a window's.

The app never sends any other `view.set`, except for "Fit to this screen".

## 6. Additions to the conversation protocol

`ai.hello`'s reply gains `features`, a list. A host names one once it does all of it. The app uses a member only when its feature is named.

| Feature | Members | Without it |
| --- | --- | --- |
| `state-limit` | `ai.state {limit, bytes}` | the app takes the whole state |
| `client-id` | `ai.send {client}` | the app never repeats a send; a lost reply is "May have been sent" |
| `request-token` | `token` of a request, in the state, in events and in `ai.turn`; `ai.answer {token}` | the app answers only from the open conversation, by `request` |

**`ai.state {limit, bytes}`** → the newest items within both. `state.omitted` counts what was left out in front, and `history` fits the items that came. The `at_item` of a segment counts from the start of the conversation whatever was left out: its divider goes before `items[at_item - omitted]`. Open requests are whole whatever the bounds; the queue is cut as without them (`queue_cut`). `cut` lists the ids of items sent cut; `ai.item` reads one whole. The app asks with `limit` 60 and `bytes` 524,288 for a conversation, and with 5 and 131,072 for a list.

**Taking the state.** `ai.watch` first, then `ai.state`. Events with a `seq` up to that of the state are dropped, later ones applied in order. The numbers have no gaps. A gap, an event of kind `resync`, or one the app does not know: take the state again. After `rewind` too, though it can be folded at once: the host's cut may differ from what the app makes of the items it holds. What an event does to the state is what `testdata/folding` says: each file has a start, events, and the state after some of them with the ids that are cut. One rule is not in the files, for their size: above 5,000 items the first 500 are dropped and counted in `omitted` (`conv.MaxItems`).

**`ai.send {text, images?, delivery?, client}`** → `{ref}`. `client` is a version 7 UUID in lower case, made when the user pressed send, or the conversation's own id for the first message of a prepared conversation.
- The host admits an id once. A repeat while the first is under way waits for it and gets its answer; a later one gets the same `ref`, also when its images are gone by then: of an id the host knows, the other members are not looked at.
- A repeat is the whole message again, with its text and its images. The first may never have come, and then the repeat is the message. When an image cannot be brought any more, the app does not repeat: the message is "May have been sent".
- It writes the id as pending to the record, then hands the message to the harness, then writes the ref. If the first write fails: `internal`, and nothing was sent.
- `uncertain`: the host ended between the two, or the harness did while it was handed the message, or `ai.cancel` came after that, or `ai.cancel` ended a repeat whose first is still under way. It may have been sent; nothing is sent now. The user looks at the transcript and sends it again as a new message, or not.
- `client-too-old`: the id is not among the last 64 and not newer than the newest one dropped. Treated like `uncertain`.
- `no-image`: the file of an image is not there, and nothing was sent. The app uploads the images again and sends the message under the same id. A host of before says `internal`.
- Any other err: it was not sent, and the same id may be used again.

**`token`** is 32 hex digits the host gives each request when it first folds it. `ai.answer {request, token, ...}` answers the request of that token whatever `request` says. `superseded`: it is no longer open, whether answered, withdrawn or replaced; nothing was answered. The app then shows the current state. `ai.turn` gives `pending_question.request` and `.token` too.

The answers themselves are unchanged: `answers` maps the id of each question to the labels chosen or the text written; `decision` for an approval or an elicitation is one of `decisions`; `content` is the object an elicitation's `schema` asks for; `message` is a reason for a decline, which Claude takes and Codex does not.

## 7. The prepared conversation

`<state>/ai/prepared/<id>.json`, `store.Prepared`: written by `ai.start` under the lock of the conversation, and only where none that can be sent is there, so that of several starts at once one alone writes; read by `devtools ai resume <id>` when there is no record of the id, and removed by the host once its first message has a ref. That message is sent with the conversation's id as `client`, so it goes through the same pending write as any other, and a host started a second time sends it once or not at all. When the host before it ended after the pending write, the message may have been sent or not: the host starts without it, nothing ever sends it again, and `ai.start` says `first: "uncertain"`. `first` of the file, which the host copies to the record, holds two SHA-256 sums, of the text with the paths of its images and of the text with the images themselves: by them a repeat is told from another message. Without a prompt or an image the file is removed when the record exists. One older than a day is not started and is removed by the next `ai.start`.

A start that fails, because the harness does not run or does not take the first message, leaves both the prepared conversation, for the next start, and the reason in `<state>/ai/prepared/<id>.failed` (`store.StartFailure`), which `ai.start` answers with as `failed`. The next start that succeeds removes it.

## 8. Calls

After the ready line, the app writes one framed request, whose `t` is the method and whose `id` is 1, and reads one framed reply. Bytes of an image follow the frame, exactly `size` of them, unframed. The end of the app's input does not cancel a call. The app waits ten seconds longer than the method's time and then takes the reply as lost.

A request whose `t` is not the word of the channel is `invalid`. A method the build lacks is `unsupported`, also when the app did not look at `info.methods`.

Paths must be worktrees of a configured root as the catalog names them (`no-worktree` otherwise), compared after symlinks are resolved.

| Method | Seconds | Request → ok | Its own codes |
| --- | --- | --- | --- |
| `info` | 25 | `{probe?}` → `InfoReply` | |
| `items` | 20 | `{conversation, before?, limit?, bytes?}` or `{conversation, item}` → `ItemsReply` | `no-conversation`, `no-item` |
| `push.set` | 20 | `PushSet` → `{applied, notifies, notifies_not?}` | |
| `push.test` | 40 | `{}` → `{delivery}` | `no-key`, `no-token` |
| `push.status` | 10 | `{}` → `PushStatusReply` | |
| `ai.start` | 40 | `AIStart` → `AIStartReply` | `no-conversation`, `no-worktree`, `no-server`, `no-dir`, `limit` |
| `worktree.add` | 60 | `{root?, project, branch, from?}` → `{path, branch, created}` | `exists`, `no-branch` |
| `image.put` | 120 | `{name, size}` and the bytes → `{path}` | |
| `image.get` | 120 | `{conversation, item, index}` → `{name, media_type, size}` and the bytes | `no-conversation`, `no-item` |
| `worktree.diff` | 30 | `{path, base?, file?}` → `WorktreeDiffReply` | `no-worktree` |
| `worktree.plan` | 60 | `{path}` → `WorktreePlanReply` | `no-worktree` |
| `worktree.merge` | 300 | `WorktreeMerge` → `WorktreeMergeReply` | `moved`, `blocked`, `conflict`, `hook`, `sign`, `busy`, `no-worktree` |

All members, with their bounds, are at the types in `phonewire/call.go` and `phonewire/worktree.go`. What goes beyond them:

- **`info`** is the first call on each connection. With `probe` it starts each harness, so the app asks for it only when a new conversation is composed, and keeps the answer for the visit.
- **`items`** reads the log, which holds finished items only. For a conversation that runs, the app takes the end from `ai.state` and pages backwards from its first finished item. The order is that of first writing. In a list each item is at most 64 KiB of JSON, as in `ai.state`; a longer one is named in `cut` and read whole with `item`. `at_item` of a segment is relative to the items of the reply.
- **`push.set`** says everything the device wants, each time. It is sent on every connection, and when a choice, a token or the followed conversations of that machine change. A `revision` below the kept one changes nothing. What a notification shows on the Lock Screen is a choice of the phone, kept in the app group and applied by the extension; it is not sent.
- **`ai.start`** in order: a conversation with a live host is `started`; one with a record is resumed in the record's directory; one with a prepared file goes on with it; else the prepared file is written. Then `ai.open` with the project and worktree as the name, then up to 20 s of waiting for the host's hello. An ok with `started: false` has `why` `timeout`, `failed` or `shell`, a `text`, and the `pane`, which the app offers as a terminal. When the server says that a pane runs the conversation already and that pane shows a shell, the conversation has just ended and the server has not looked since: `ai.start` asks it again, once a second, until it starts the conversation. `first` says what became of the message of the request, whether `started` or not, and the last reply counts:
  - none: it is the message the conversation begins with, or the request had none.
  - `uncertain`: it may have been sent, and nothing sends it again. It stays so until a turn has ended or another message has come. The app shows the conversation with the text and the images of the message marked "May have been sent" above the composer, and says to look at the transcript. "Send again" is `ai.send` on the relay with the same text and images and a new version 7 UUID as `client`, which a repeat of that send keeps. Neither `ai.start` nor an `ai.send` with the conversation's id sends it: the second one answers `uncertain`.
  - `other`: the conversation began with a message another request brought, and this one was not sent. The app opens the conversation and leaves the text and the images in the composer; sending them is an `ai.send` as above.

  With `started: false`, `unsent` says that nothing of the conversation was sent, that nothing may have been, and that nothing will be before the next `ai.start`. Only that ends a doubt: once a start gave no answer, or `timeout`, or `uncertain`, the app repeats that very request until the conversation is `started` or `unsent`, also after it was ended itself, or until the user starts another one. *Older `devtools`:* it never says so, and the doubt stays.

  A repeat at any time does the same steps and finds what is there; right after the start it waits up to 6 s for the server to see the conversation in its pane, so an empty `pane` with `started` is a conversation outside every pane. A prepared conversation that has an image which is gone, or that ran out after a day, is replaced by what a repeat with `harness` brings, also when a start that failed left a record, as long as the record says that nothing was sent and nothing may have been.
- **`worktree.add`** answers a branch that has its worktree already with `created: false`.
- **`image.put`** looks at the first bytes, never at the name: PNG, JPEG, GIF or WebP. The app converts HEIC before.
- **`worktree.diff`** goes from the base to the files as they lie there, uncommitted and untracked ones included. A file with `truncated` is asked for alone.
- **`worktree.plan`** tells conflicts for a squash and a rebase alike, as one three-way merge of the two heads would give them. The lines are those of the branch's version, the file that lies in the worktree, so an agent there can be sent to them. A rebase can still stop at a commit in between; its `conflict` then names the files without lines.
- **`worktree.merge`** is refused unless `head` and `main` are the plan's. An err means that nothing visible changed. An ok means that main is merged; `unfinished` says what was not done after it: `reset` (the branch keeps its old commits) or `remove`. A repeat with the same path, heads and style gets the first reply with `repeated`. The time of the method ends what comes before main moves, and nothing after: a merge that is moving main then goes on until it knows what became of it, keeps that for a repeat, and answers late. Until then a repeat is `busy`. A file that git ignores is never written over: in the checkout of main it makes the merge `blocked`, with the file in the text, and in the worktree it leaves `reset` unfinished, as does a tracked file that was changed there, or a file added to the index, while main moved. A removal is never forced; beside files that are not committed, an agent, a lock and a new commit, a submodule that is or was checked out in the worktree leaves `remove` unfinished, as with `git worktree remove`; so does a branch that another worktree uses, which stays when its own worktree is removed. Ignored files go with the worktree, as they do there.

## 9. Pushes

### From the event to the job

1. The host sends `ai.notice`. For Claude or Codex without `devtools ai`, the server takes the tracker's change to `blocked` (question) or out of `working` (done), before a window can mark it seen. Such a `done` is told to nobody: `follow` names conversations of `devtools ai` alone.
2. The server drops an id it knows, a repeat older than ten minutes, `done` of a conversation that another spawned, `done` of one not in `wanted.json`'s `follow`, and everything while `wanted.json` wants nothing.
3. If a window of this server had input in the last two minutes, it waits 60 s and goes on only if the question is still open, or the turn still the last.
4. It runs `devtools phone push` with a `proto.PushJob`. After a result with `sent` above 0 it keeps the machine awake for 30 minutes.

A change of the status of a conversation in `wanted.json`'s `activities` is a job of kind `activity`, at once, and every 20 minutes while it works.

The program picks the devices, asks the host for the text, and sends to each: the final message or the error with `ai.turn`, and the question with `ai.state {limit: 1}`, where it is the request whose token is in the notice's id, since `ai.turn` names only the first open one. A host without `state-limit` and `request-token` is asked with `ai.turn`. For a notice about a conversation with a live activity on a device it updates the activity with an alert, and sends the notification only if Apple refused that. A question that the host no longer gives, and a turn that is no longer the last, are `skipped: "answered"`; the notice names a turn by the newest message it covered, as `ai.turn` names the last one. It tries three times within two minutes, and looks before each try whether the device is still paired and still asks for it by that token; a token Apple calls gone is forgotten.

`phone-push <path of the .p8> <key id> <team id>` in the config names the key. Without it nothing is sent and `notifies_not` is `no-key`.

### The request to Apple

`POST https://<host>/3/device/<token>` over HTTP/2 with `curl -q`, configuration and body on its standard input.

| Header | Notification | Live Activity |
| --- | --- | --- |
| `authorization` | `bearer <JWT>`, ES256, `kid`, `iss` = team, `iat`; used for 45 minutes | the same |
| `apns-topic` | the bundle id | the bundle id and `.push-type.liveactivity` |
| `apns-push-type` | `alert` | `liveactivity` |
| `apns-priority` | 10 | 10 with an alert, else 5 |
| `apns-expiration` | now + 3600 | now + 3600 |
| `apns-id` | a UUID, the same for each try | the same |

Right before every request, also the one with a new JWT after `ExpiredProviderToken`, the program looks up again whether the device is paired and still asks for that token.

The host is `api.push.apple.com` for `environment` `production` and `api.sandbox.push.apple.com` for `development`.

### The notification

```json
{"aps":{"alert":{"title":"devtools","body":"An agent needs you"},"mutable-content":1,"sound":"default","category":"event"},"v":1,"e":"<event>","k":"<enc>","c":"<ciphertext>"}
```

At most 4,096 bytes. The clear part is the same whatever happened. `e` is the first 32 hex digits of the SHA-256 of the notice's id, a NUL and the device id.

- **Encryption.** HPKE (RFC 9180), base mode, DHKEM(X25519, HKDF-SHA256), HKDF-SHA256, ChaCha20-Poly1305; info `devtools-push-1`, additional data the 32 characters of `e`; to the device's push key. In CryptoKit: `HPKE.Ciphersuite.Curve25519_SHA256_ChachaPoly`.
- **Plain text.** 64 bytes of Ed25519 signature, then the JSON of `phonewire.Payload`, at most 2,700 bytes.
- **Signature.** By the machine's `sign_key`, over `devtools-push-1`, a line feed and the bytes of that JSON as they are.

The extension opens it with its push key, and tries the `sign_key` of each paired machine whose device id is the payload's `device`. It shows the text only if the signature holds, `event` is `e`, the event is not among the last 512 shown, and `at` is at most an hour old and at most five minutes ahead. Otherwise, and when it has no time left, it shows `devtools`, `An agent needs you` and nothing of what came: no text, category, sound or member, since whoever has a push key and the token can send any of them. The members it leaves for a tap carry an authentication code (HMAC-SHA256, whose key both derive from the push key with HKDF), and the app goes nowhere for a tap on a notification without it: also when iOS showed one without running the extension. Texts too long are cut on the machine, with `cut` set.

`question.details` says what each of `options` means, one line of at most 160 bytes for each and `""` for one that says nothing; it is absent when none does, for an approval, and when the payload would be too long with it, since it is the first to be dropped. The notification then has a line for each answer under the question, where it has buttons for them. An app of before does not look at it.

Buttons are possible for a question with `options`, neither `multi` nor `more`, and at most three options. A button opens the app with the `conversation`, `request`, `token`, the question's `id` and the label, and the app sends `ai.answer` after Face ID. For an approval (`id` empty) the label is the `decision`.

`waits` is the machine's number of agents that wait. The extension keeps the last one of each machine in the app group, and the badge is their sum.

`testdata/vectors/push.json` has fixed keys, bodies that open, one signed by another machine and one whose `e` was changed.

### The Live Activity

```json
{"aps":{"timestamp":<s>,"event":"update","content-state":{"state":"working","since":<s>,"id":"<activity id>"},"stale-date":<s>,"alert":{...}}}
```

`state` is `working`, `needs-you`, `done`, `failed` or `ended`; an unknown one is drawn as stale. `since` is an integer of unix seconds, so the Swift type holds an `Int` and no `Date`. `id` is the activity's own, random. The title, project, machine and conversation are attributes the app gives the activity when it starts it, and never leave the phone. `alert` is there when the state becomes `needs-you` or `failed`, also on a device that takes no notifications, and with `done` on a device that takes notifications and follows the conversation (`push.set`'s `follow`), in place of the notification. `stale-date` is 30 minutes ahead. `ended` comes with `event: "end"`; once it was sent, the machine forgets the activity and its token. The app never sends a token to start an activity from outside.

## 10. Which peer may be older

| Older | What happens |
| --- | --- |
| devtools on the machine without `devtools phone` | the forced command fails: no ready line. The app asks for an update there |
| `devtools phone` without a method | `info.methods` lacks it; the action is shown disabled, with the machine to update |
| server | the capability is missing (section 5) |
| host of a conversation, which keeps its build while it runs | the feature is missing (section 6); an unknown request is `unsupported` |
| app | it ignores members, events and words it does not know; a ready line or welcome with a higher version asks for an update of the app |
