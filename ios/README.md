# devtools for iPhone and iPad

The app of [docs/mobile-plan.md](../docs/mobile-plan.md); its screens are [docs/mobile/screens.html](../docs/mobile/screens.html). What crosses the wire is [docs/mobile-protocol.md](../docs/mobile-protocol.md).

**Status.** All of it is built and is checked on the Mac and in simulators of an iPhone and an iPad, against the real devtools over a real sshd. It has not run on a device yet, so these are untried: the Secure Enclave and a real face, the camera reading a code, and everything Apple's push service has a part in, which is the notification extension and an activity that moves while the app is closed.

## Build and test

Xcode 27 and XcodeGen are needed. The project is generated and not committed.

```sh
ios/generate.sh                         # again after a file was added or removed

# The modules, on the Mac, without a simulator:
swift test --package-path ios/DevtoolsKit

# The app, for the simulator, without a team:
xcodebuild -quiet -project ios/Devtools.xcodeproj -scheme Devtools \
  -destination 'generic/platform=iOS Simulator' ARCHS=arm64 build
```

Two builds at once need a `-derivedDataPath` each, two `swift test` a `--scratch-path` each. The build for the simulator is signed ad hoc, which gives it its app group and keychain group; do not pass `CODE_SIGNING_ALLOWED=NO` when you want to run it.

`LinkTests` start a private sshd on 127.0.0.1 with a stand-in for `devtools phone` behind it. Two of its suites use the real program instead, with a home, a state directory, a server and a push service of their own: `RealDevtools` pairs and uses `Link`, and `EndToEnd` is a day with the whole of `Link` and `Store`, over a cable that is cut in the middle of a message, a start and a merge, with hosts that are killed in a send and in the first one. They run when two programs are named, which this builds and names, in the dev shell:

```sh
XCODE=/Applications/Xcode-beta.app/Contents/Developer ios/e2e.sh
```

It also builds the last devtools before the phone, and holds the app to what it says to a server and to conversations of that build. `ios/e2e.sh --app` drives the app itself over such a machine, in a simulator of its own: it pairs with the pasted code, answers, writes, starts, merges, types into a terminal, loses the connection and the machine, by its own screens (`App/LiveCheck`), and looks through the release builds, one for the simulator and one for a device, for debug code; the one for a device must hold no key outside the Secure Enclave either. The question of iOS about notifications is left out, since only a finger can answer it.

`simctl push` delivers a notification without starting the extension: that one needs a push of Apple's service.

The tests read the examples of the Go packages where they lie in this repository (`Tests/WireTests/ExamplesTests.swift`). None is copied. A test holds that each message type says everything its example says, so a member added in Go fails here until Swift has it.

## On your device

You need a Mac with Xcode, an iPhone or iPad with iOS 26 or later, a cable for the first time, and a paid membership of the Apple Developer Program: a free account cannot sign an app that gets pushes. If your membership is one of a company, the role has to be Account Holder or Admin for the steps below.

**1. Your account.** In Xcode, Settings, Accounts, add your Apple Account. Your team id, ten letters and digits, is at [developer.apple.com/account](https://developer.apple.com/account) under Membership details.

**2. Your names.** Write `ios/Local.xcconfig`, which git ignores. The prefix is a domain of yours, reversed; nobody else can take the names made of it, and changing it later makes another app, which has to be paired anew.

```
DEVELOPMENT_TEAM = TEAM123456
BUNDLE_PREFIX = com.example
```

The app is then `com.example.devtools`.

**3. The device.** Connect it, unlock it, trust the Mac. Then on the device turn on Settings, Privacy & Security, Developer Mode, which restarts it. The entry is there once Xcode has seen the device.

**4. Build and install.** Run `ios/generate.sh`, open `ios/Devtools.xcodeproj`, choose the scheme Devtools and your device, and press Run. Xcode makes what Apple has to know of the app by itself. When it cannot, it says so under Signing & Capabilities of the targets; then make it by hand at developer.apple.com, Certificates, Identifiers & Profiles, Identifiers:

| Identifier | Kind | Capabilities |
| --- | --- | --- |
| `group.<prefix>.devtools` | App Group | |
| `<prefix>.devtools` | App ID | Push Notifications, App Groups with that group |
| `<prefix>.devtools.push` | App ID | App Groups with that group |
| `<prefix>.devtools.activity` | App ID | App Groups with that group |

The keychain group `<prefix>.devtools.shared` needs nothing there, and Live Activities neither. Run installs a debug build. For everyday use install a release build, with Product, Scheme, Edit Scheme, Run, Build Configuration, or without opening Xcode:

```sh
xcrun devicectl list devices
xcodebuild -project ios/Devtools.xcodeproj -scheme Devtools -configuration Release \
  -destination 'generic/platform=iOS' -derivedDataPath /tmp/devtools-ios -allowProvisioningUpdates build
xcrun devicectl device install app --device <name or id> \
  /tmp/devtools-ios/Build/Products/Release-iphoneos/Devtools.app
```

The app stops opening when its profile ends, after a year at most; install it again then. What it keeps stays.

**5. The key for notifications.** Without it all works but notifications and the activity while the app is closed. At developer.apple.com, Certificates, Identifiers & Profiles, Keys, add a key with Apple Push Notifications service (APNs). Where it asks, choose the environment Sandbox & Production, since a debug build uses the first and a release build the second. The file, `AuthKey_<key id>.p8`, can be downloaded **once**; keep a copy where you keep passwords. Whoever has it can send notifications to your apps, so it goes only on your machines, readable by you alone, never into git or the Nix store:

```sh
install -m 600 ~/Downloads/AuthKey_ABCDE12345.p8 ~/.config/devtools/AuthKey.p8
```

Then add the line to `~/.config/devtools/config`, with the key id and the team id, on every machine that is to notify:

```text
phone-push ~/.config/devtools/AuthKey.p8 ABCDE12345 TEAM123456
```

With home-manager it is `programs.devtools.phone.push`. A devtools from before the phone refuses the line, so update the machine first, and see with `devtools server status` that its server runs the new build.

**6. Pair.** The machine needs a sshd that lets you in with a key, on a Mac System Settings, General, Sharing, Remote Login, and the device has to reach it: in the same network, or over a VPN such as Tailscale or WireGuard. In a terminal on the machine, not through a script:

```sh
devtools pair iphone                    # a name of your choice: another for the iPad
```

Point the app's camera at the code, compare the three words, and say in the terminal whether they are the same. Allow the app the local network and notifications when iOS asks. Do this on each machine. [A phone](../README.md#a-phone) has the options, what to do where Nix declares the keys, and what a pairing allows.

**7. See that it works.** Ask an agent something that makes it ask back, lock the device, and leave the machine alone: a notification comes at once, or after a minute if you used a window of devtools in the last two.

| It does not work | Look at |
| --- | --- |
| The machine is not reachable | `ssh <address>` from another machine of that network; `devtools pair iphone --address <name or address>` puts another address in the code; Settings, Privacy & Security, Local Network on the device |
| Pairing says that keys are declared elsewhere | [Keys that Nix declares](../README.md#keys-that-nix-declares) |
| No notification | the machine's screen in the app; This iPhone, Notifications in the app; the line `phone-push`; the environment of the key |
| The app asks to pair again | a face or finger was added or removed on the device: the keys are bound to those there were, and whoever added one could be somebody else. All the app keeps on the device is erased first, messages that were not sent too; the app says so and asks. The machines keep theirs, and each has to be paired again |

**To remove it**, first `devtools pair remove --machines iphone` on a machine that knows the others, then delete the app. The order matters: iOS keeps an app's keychain when the app is deleted, so an app installed again would still have its keys and machines. The same command is for a device you lost.

## Modules

| Module | Holds | Imports |
| --- | --- | --- |
| `Wire` | the messages, framing, deltas, folding, codes and words of a pairing, opening a push and what is kept of it; the interfaces of connections | Foundation, CryptoKit, Security |
| `Link` | ssh, one actor for each machine, channels, redial, pairing, the ssh key and Face ID | `Wire`, NIOSSH, NIOTransportServices |
| `Store` | cache, outbox, observable models, what is filled in for a question or a form | `Wire` |
| `Transcript` | the list of a conversation | `Wire` |
| `Terminal` | rows as `internal/client/rowfilter` reads them, their drawing, moving and selecting, keys, the key row, the small map; the rules of a pane that is watched | `Wire` |
| `App/` | the screens, the lock, the keys | all |
| `Push/`, `Activity/` | the notification service; the widgets and the Live Activity | `Wire`, and `Activity` the colours and marks of `Transcript` |
| `Shared/` | what the app and the extensions compile alike | `Wire` |

swift-nio-ssh is pinned to 0.15.5 and imported by `Link` alone. State flows one way: `Link`, `Store`, screens.

## Interfaces

They are Swift source; this says who implements and who uses them.

| Interface | File | Implemented in | Used by |
| --- | --- | --- | --- |
| `MachineLink`, `ConversationRelay`, `PaneWatch`, `Pairing`, `LinkError`, `LinkStatus` | `Wire/Connection.swift` | `Link` | `Store`, and its tests with stand-ins |
| `WireRequest`, `CallRequest`: a request knows its type and its reply | `Wire/Field.swift`, `Wire/Phone.swift` | `Wire` | everybody: `try await link.call(Items.with { $0.conversation = id })` |
| `KeyProvider`, `LoginKey` | `Link/Identity.swift` | `DeviceKeys` in `Link` (Secure Enclave, Face ID) | `Link` |
| `DeviceKeys`: `unlock(reason:)`, `lock()`, `confirm(reason:)`, `publicKeys()`, `hasKey()`, `renew()`, which also erases the `PushVault`, `UnlockError` | `Link/DeviceKeys.swift` | `Link` | the app's lock and its pairing |
| `PushVault`: the push key and the list of paired machines, in the shared keychain group | `Wire/Keychain.swift` | `Wire` | `App`, `Push` |
| `PairedList`: that list for the app, which tells one that cannot be read from an empty one and never writes over it | `Wire/Keychain.swift` | `Wire` | `App` |
| `PushInbox`: waits of each machine, events seen, `showsQuestions`, in the app group. What the app shows of that choice it reads there | `Wire/PushInbox.swift` | `Wire` | `Push`, `App`, the widget |
| `PushNotice`, `PushShown`, `PushTap`: what a notification says, what is shown of a push that may be a stranger's, and what a tap asks for | `Wire/PushNotice.swift` | `Wire` | `Push` shows `PushShown`, `App` reads `PushTap(userInfo:action:text:key:)` |
| `DataSource`, `ConversationModel` and their rows | `Store/Interfaces.swift` | `LiveSource` in `Store`, and `DemoWorld` in `App/Demo` | the screens, as `any DataSource` |
| `TranscriptContent`, `TranscriptActions` | `Transcript/Interfaces.swift` | | the conversation screen gives them; `loadOlder` throws when it failed, and the list asks again |
| `TerminalActions` | `Terminal/Interfaces.swift` | `TerminalSession` | `TerminalView` |
| `TerminalSession`: watches passively first and after every break, the size, the leave to type, what is sent in which order | `Terminal/TerminalSession.swift` | `Terminal` | the terminal screen |
| `RequestForm`: what is filled in for an open request, and its `Answer`; never stored | `Store/RequestForm.swift` | `Store` | the screens with a question, an approval or a form |
| `StartAttempt`: which request the next try to start a conversation makes, also of one in `DataSource.doubts` | `Store/Interfaces.swift` | `Store` | the sheet for a new conversation |
| `MergeOutcome`: what became of a merge whose reply was lost, by the heads | `Store/Interfaces.swift` | `Store` | the sheet of a merge |
| `TerminalModel`, `TerminalKeyRow`, `TerminalMap`, `TerminalPalette` | `Terminal/TerminalModel.swift`, `TerminalKeyRow.swift`, `Palette.swift` | `Terminal` | the terminal screen |

The entry points:

```swift
// Wire
public struct FrameDecoder {
    public init(); public mutating func add(_ data: Data) throws -> [Envelope]
    // For a channel where bytes follow a message (image.get):
    public mutating func append(_ data: Data); public mutating func next() throws -> Envelope?; public mutating func rest() -> Data
}
public struct Envelope: Sendable { public var type: String; public var id: UInt64?; public var body: Data }
public func encode<M: Message>(_ message: M, type: String, id: UInt64?) throws -> Data   // framed
extension ConversationState { public mutating func fold(_ event: ConversationEvent, cut: inout Set<String>) }
extension ConversationEvent { public var needsState: Bool }     // ask for ai.state instead of folding it
extension ServerState {
    public init(_ snapshot: StateSnapshot)
    public mutating func apply(_ delta: StateDelta) -> Bool   // false: ask for state.get
}
public func clientID(at: Date) -> String                       // a version 7 UUID in lower case
public struct PairingCode: Hashable, Sendable { public init(_ text: String) throws }
public struct EnrollTranscript: Sendable {                      // phonewire.Transcript
    public init(pairing: Data, hostKey: Data, throwaway: Data, sshKey: Data, pushKey: Data, signKey: Data, challenge: Data, name: String)
    public var hash: Data { get }; public var words: [String] { get }; public var proofInput: Data { get }
}
public enum PushOpener {
    public static func open(_ push: SealedPush, key: Curve25519.KeyAgreement.PrivateKey,
                            machines: [PairedMachine], now: Date, seen: Set<String>) throws -> PushPayload
}

// Link
public actor SSHLink: MachineLink { public init(_ machine: PairedMachine, keys: any KeyProvider) }
public actor SSHPairing: Pairing { public init(keys: any KeyProvider, sshKey: Data, pushKey: Data, appVersion: String) }
// The app: let vault = PushVault(group: Identifiers.keychainGroup)
//          let keys = DeviceKeys(group: Identifiers.privateKeychainGroup, vault: vault)
//          let (ssh, push) = try keys.publicKeys()          // for SSHPairing
// lock():  keys.lock(), then await source.lock(), which stops the links

// Store
public final class LiveSource: DataSource {
    public init(directory: URL, machines: [PairedMachine],
                link: @escaping @Sendable (PairedMachine) -> any MachineLink,
                pairing: @escaping @Sendable () -> any Pairing)
    public var paired: [PairedMachine] { get }                  // the app keeps the list (PushVault)
    public var isOpen: () -> Bool                               // the app's lock: nothing goes out once it is false but push.set
}
// The app sets source.pushTarget once iOS gave its token, and source.activities as they come and go.

// Transcript, Terminal: SwiftUI views over UIKit, iOS only (#if canImport(UIKit))
public struct TranscriptView<Footer: View>: View { public init(content: TranscriptContent, actions: TranscriptActions, place: TranscriptPlace? = nil, @ViewBuilder footer: () -> Footer) }
// The footer scrolls with the list below its last row: the open question. It gets no environment by itself.
public struct TerminalView: UIViewRepresentable { public init(frames: AsyncStream<Frame>, actions: TerminalActions, model: TerminalModel? = nil) }
// A pane of a machine, which is what the app uses:
// @State var session = TerminalSession(machine: id) { try await source.watch(machine: id, session: s, pane: p) }
//   .task(id: seen) { if seen { await session.run() } }   its end gives everything back
//   TerminalView(session: session)                        one view through every break; no key goes to a screen that was not drawn since (takesKeys)
//   session.type { await app.lock.confirm("…") }          Face ID, once for each time the screen is opened
//   session.fit(true)                                     the size of session.model.room, again when that changes
//   session.phase                                         .lost is tried again; .over(why) after session.again()
//   session.close()                                       the pane is gone: DataSource.pane(id, on:), since the server just stops sending
// A machine shows one pane at a time: the screen that asked last has it, the other says so.
// With frames of your own:
// A stream is read once: give the view of another PaneWatch another .id().
// @State var model = TerminalModel()
//   model.isTyping = true         after Face ID: shows the keyboard; nothing but a scroll is sent before
//   TerminalKeyRow(model: model)  above the keyboard while isTyping
//   TerminalMap(model: model)     which part is seen; also model.part, model.size
//   model.room                    for PaneWatch.fit(cols:rows:); ask again when it changes while fitted
//   model.link                    was tapped: show the address, open it when asked to, set it to nil
//   model.problem                 a frame was refused: say so, and watch again
//   model.showEnd()               while !model.follows
```

Rules that no type can hold:

- **Members have the names of the wire**, underscores and all, so that a search finds both sides. Every member has a blank value; a message is made with `.with { ... }`. A word (`AgentStatus`, `ItemType`) may be one this build does not know: give every `switch` a default that shows something plain.
- **Errors.** Only `LinkError.replyLost` leaves open whether something was done. `Store` repeats a send with the same `client`, an answer with the same `token`, `ai.start` with the same id and a merge with the same heads, and nothing else. **A repeat is whole**, photos too, since it may be the first the other side sees; a photo that is not on the machine any more goes up again, and when that cannot be, the message is one that may have been sent. It is sent only once the disk has kept that it was tried, and with an id only if the first try had it. A refusal of a repeat says nothing of the first one: the doubt stays. A machine goes on with what an id of `ai.start` was first asked for, so a try that asks for something else needs another id, and one whose end nobody knows is repeated as it was (`StartAttempt`). Such a start is kept (`DataSource.doubts`) until the machine says that it runs or that nothing was sent (`unsent`), or the user begins another one; the sheet for a new conversation begins with it. When its reply says that the first message may have been sent, or that the conversation began with another one, the message lies in the outbox of the conversation and waits for the user.
- **An answer nobody confirmed** goes again only as long as the form says the same (`RequestForm.again`); another choice is an answer of its own.
- **A machine** is its host key, the account and the key it signs with: only one that is the same in all three is taken over by a new pairing, and `Link` uses no machine that knows this phone by another id.
- **Every wait on a machine ends.** So does that for a channel (`SSHConnection.givesUp`), which closes the connection, and `Link` dials anew.
- **The lock** (`AppLock`). Each window covers itself when it leaves the screen, whatever another one does; only below a question of the system that the app brought up itself (`asked`, for Face ID and for leave to notify, never around work on the network) one that stays on the screen is not covered. A machine is saved only behind a proven face (`AppModel.add`). A lost key, or none beside machines that are kept, opens nothing: `startOver` erases what is kept, the keys last, so that an erasing that broke off begins again. What the app learns to keep belongs into `AppModel.erase`.
- **What a screen of a terminal hides** (concealed text, as a password that is asked for) is blanks from `Screen` on: in what is copied, in links and for VoiceOver. Text in the colour of its background is the opposite case: it is copied with the rest, so it is drawn in a colour that can be read.
- **Coming and going.** `unlock` and `lock` of the source, `start` and `stop` of a machine may be called while the one before is still at work: the last one counts. `Pairing.finish` throws `locked` when the phone was put away meanwhile, and is asked again after Face ID.
- **What the user wrote** is never replaced: a message that is taken back goes before the draft, with its photos. Those of a queued message lie on the machine and do not come back, which the app says.
- **Notifications.** What the extension could not verify, or not in time, it replaces with a sentence of its own that leads nowhere. What it did verify gets a code over its target, made with a key derived from the push key (`PushNotice.userInfo`): a tap without it only opens the app. A push that iOS shows without running the extension keeps the words it came with.
- **Foreign text** (titles, questions, output, errors) is shown as text, never as markup that can load or open something. A link shows its address before it opens.
- **Files.** The cache is written with complete protection, and so are the starts in doubt (`starts/`). In the app group lie only what the extensions need: the last waits of each machine, the choice of what the Lock Screen shows, the events seen. The push key and the machines' `signKey` lie in the shared keychain group, readable after the first unlock, on this device only.
- **The desk stays as it is** unless the user fits a pane. Nothing but `TerminalSession` calls `PaneWatch.fit`, and every end of it closes the watch, which gives the size back.
- **Terminals of a worktree** are `DataSource.terminals(in:)`, read out of the state of the machine's server (`Store/Terminals.swift`).

## Windows and widths

- **The width decides the layout**, not the device: tabs with a path each (`PhoneRoot`), or a sidebar with one path beside it (`PadRoot`). `Navigator` is the place of one window and takes it from one layout to the other (`turn`); what a screen must not lose then is held by it, such as the place in a transcript, the lines chosen in a diff and the terminal shown last.
- **Beside or instead**: `Navigator.side` is what the user wants beside the conversation. Without room for both it is shown only when it was asked for there, in place of the conversation (`instead`); `sideShown` is what is on the screen.
- **Several windows** are known to `Windows`: a notification goes to the one that shows its conversation, else to the one used last. `Places` keeps where each was, by the id iOS gives it, in a file protected like the cache. The demo does so only with `-places YES`.
- **The menu bar** is `App/Commands`. A screen says what applies to it with a focused value (`commands`, `terminal`, `mainAction`), a sheet with `mainAction(of:)`, since its focused values do not reach the menus. UIKit drops a whole menu when one shortcut or one name in it is taken twice; it says so in the log, under `MenuBuilder`.

## Large text

Every screen is made for the accessibility sizes too: rows put below each other what is beside each other (`dynamicTypeSize.isAccessibilitySize`), a symbol in a button of a fixed size stops growing with `.glyph()`, and code is set without hyphens. Look at one with `simctl ui <device> content_size accessibility-extra-large`.

The line below a title is `.subtitle(_:)`, not `navigationSubtitle`, whose grey is too faint. Words for Face ID come from `Biometry`: some iPads have Touch ID.

## The demo, pictures and checks

A debug build shows the demo when it is started with `-demo`, and one screen of [screens.html](../docs/mobile/screens.html) with `-screen`, by the id the screen has there (`App/Demo/DemoStage.swift`):

```sh
xcrun simctl launch --terminate-running-process <device> <bundle id> -demo -screen merge-conflict
xcrun simctl io <device> screenshot merge-conflict.png
```

`-check` uses the app from inside, by what VoiceOver sees: it finds elements by their label, activates them, writes, and looks at what came of it (`App/Demo/DemoChecks.swift`, `CareChecks.swift` for what must not get lost, and `App/Machines/LockChecks.swift` for the lock). `ios/checks.sh` builds the app and runs all of them, each from its screen, in a simulator of its own; `ios/checks.sh agents:start` runs one. With `DEVICE="iPad Pro 11-inch (M5)"` the same ones run on an iPad; `agents:windows` and `agents:lock-asked` try two windows there, and `ipad-terminal:terminal-aside` the terminal beside a conversation. `-check audit` prints the elements of a screen in their order, with those that have no name or are smaller than 44 points. `-screen long -check smooth` measures the frames of a conversation of 5,000 items that goes on growing; measure an optimized build (`SWIFT_OPTIMIZATION_LEVEL=-O`). `-screen terminal-fast -check terminal-smooth` does the same for a program that changes every row 60 times a second. `-check terminal-keys` prints what a hardware keyboard writes into the terminal within 12 seconds. The simulator has to serve accessibility:

```sh
for k in ApplicationAccessibilityEnabled AutomationEnabled AccessibilityEnabled; do
  xcrun simctl spawn <device> defaults write com.apple.Accessibility $k -bool true; done
xcrun simctl launch --console-pty --terminate-running-process <device> <bundle id> -demo -screen agents -check answer-in-list
```

`agents:key-lost` and `pair:pair-face` use the keychain and the files of the simulator, beside the demo, and refuse to where it is paired.

`-check lock` and `-check pair-face` wait for a face; give them one, about every second, until they end:

```sh
xcrun simctl spawn <device> notifyutil -s com.apple.BiometricKit.enrollmentChanged 1
xcrun simctl spawn <device> notifyutil -p com.apple.BiometricKit.enrollmentChanged
xcrun simctl spawn <device> notifyutil -p com.apple.BiometricKit_Sim.pearl.match
```

### Outside the app

`-demo -glance <name>` brings the Lock Screen, the Home Screen and the Dynamic Island into one state (`App/Follow/GlanceDebug.swift`): `working`, `needs-you`, `done`, `failed`, `ended`, `stale-working` (iOS shows it two minutes later at the earliest), `alert`, `waits` and its variants, `ask`, and `answers`, which prints the notification of a question for `simctl push`. `-glance checks` tries the rules of the activity, the numbers and the answers of notifications, and prints `CHECK glance ok`; `ios/checks.sh` runs it too. A picture has the island only with `simctl io <device> screenshot --mask=black`.

- **One activity**, about one turn: of the conversation the user last wrote to, or tapped Follow for while it worked or waited (`Follower`). It ends once the app has shown how the turn ended, and is started anew when the app is opened after four hours, since iOS ends one after eight. A call of `app.sent(ref)` belongs behind every `send` of a message.
- **It names the project** and what the agent does, and has no title: a machine makes that of the first words that were sent, and anybody can read the Lock Screen.
- **An answer from a notification** waits 20 seconds for its machine, gets its channel within them or is not sent, goes out once, and is never sent later by itself (`PushReply`). When the app is left before Face ID came, the next one leads to the question and asks before the answer is given.
- **Taps** on widgets and the activity are addresses of `GlanceTarget`, whose scheme is not registered.
