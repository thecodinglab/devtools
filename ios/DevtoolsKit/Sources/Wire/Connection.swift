import Foundation

// What Link gives and Store uses. Nothing here knows ssh, so Store, the
// screens and their tests run against any implementation.

/// A machine this phone is paired with. `id` is the device id the machine
/// gave the phone: it is unique among machines, and new after each pairing.
public struct PairedMachine: Codable, Hashable, Sendable, Identifiable {
    public var id: String
    public var name: String
    public var user: String
    public var port: Int
    /// In the order to try them.
    public var addresses: [String]
    /// Raw ed25519: the only host key the app accepts.
    public var hostKey: Data
    /// Raw ed25519: signs this machine's pushes.
    public var signKey: Data

    public init(id: String, name: String, user: String, port: Int, addresses: [String], hostKey: Data, signKey: Data) {
        self.id = id
        self.name = name
        self.user = user
        self.port = port
        self.addresses = addresses
        self.hostKey = hostKey
        self.signKey = signKey
    }
}

/// Why something with a machine did not work. The words for the user are
/// the app's, but for the texts, which are the machine's and foreign.
public enum LinkError: Error, Hashable, Sendable {
    /// No address answered.
    case notReachable
    /// The machine showed another host key than the pinned one.
    case hostKeyChanged
    /// The login was refused.
    case loginRefused
    /// The app is locked, or Face ID did not give the key.
    case locked
    /// The key is gone for good: a face was added. Pair again.
    case keyLost
    /// An error line of `devtools phone`; code as in ssh.go.
    case phone(code: String, text: String)
    /// No ready line: devtools is missing or too old there.
    case noDevtools
    /// The machine speaks a newer version than this app.
    case appTooOld
    /// An `err` reply: nothing was changed, unless the code says otherwise.
    case refused(code: String, text: String)
    /// The connection ended, or the wait did, before the reply came: what
    /// was asked may have been done.
    case replyLost
    /// The connection ended before the request was sent, or it cannot be
    /// sent now.
    case notSent
    /// The peer sent something that is no message.
    case malformed(String)
}

/// How a machine stands.
public enum LinkStatus: Hashable, Sendable {
    /// Not asked to connect, or the app is locked.
    case idle
    case connecting
    /// `info` has answered. `server` is nil while no devtools server runs.
    case online(info: InfoReply, server: ServerWelcome?)
    /// It is dialled again after a while by itself.
    case offline(LinkError, since: Date)
    /// Not dialled again: hostKeyChanged, keyLost, appTooOld, noDevtools,
    /// or phone with revoked or unknown-device.
    case stopped(LinkError)
}

/// One connection to one machine: at most one ssh connection, redialled by
/// itself, and the eight channels on it (one bridge, four relays, three
/// calls; what is over waits its turn). The implementation is an actor of
/// Link; every method may be called at any time and from anywhere.
///
/// A stream gives its current value first. Any number of readers may ask
/// for one; a reader that ends its task ends its stream.
public protocol MachineLink: Sendable {
    var machine: PairedMachine { get }

    /// Dials, and goes on dialling until `stop`. A second call dials at
    /// once instead of waiting for the next try.
    func start() async
    /// Closes the connection and forgets the key.
    func stop() async
    func statuses() async -> AsyncStream<LinkStatus>

    /// The state of the server, whole after every change; nil while there
    /// is no server or no connection.
    func serverStates() async -> AsyncStream<ServerState?>
    /// A request to the server; throws LinkError.
    func ask<R: WireRequest>(_ request: R) async throws -> R.Reply
    /// The projects and worktrees; ends when the scan does.
    func catalog() async -> AsyncThrowingStream<CatalogUpdate, any Error>
    /// Watches a pane without changing anything at the desk; one at a time,
    /// a second one ends the first.
    func watch(session: String, pane: String) async throws -> any PaneWatch

    /// One method of `devtools phone call`; throws LinkError.
    func call<C: CallRequest>(_ request: C) async throws -> C.Reply
    /// image.put with its bytes; gives the path on the machine.
    func upload(name: String, _ data: Data) async throws -> String
    /// image.get with its bytes.
    func download(_ request: ImageGet) async throws -> (ImageGet.Reply, Data)

    /// The host of a conversation. Throws `phone` with no-host when none
    /// runs, and `refused` with "wrong-conversation" when the host at the
    /// other end names another one.
    func relay(to conversation: String) async throws -> any ConversationRelay
}

/// The shared state of a server, by id. Agents have the id of their pane,
/// hosts that of their conversation.
public struct ServerState: Hashable, Sendable {
    public var rev: UInt64 = 0
    public var sessions: [String: ServerSession] = [:]
    public var tabs: [String: ServerTab] = [:]
    public var panes: [String: ServerPane] = [:]
    public var agents: [String: ServerAgent] = [:]
    public var hosts: [String: OutsideHost] = [:]
    public init() {}
}

public enum CatalogUpdate: Hashable, Sendable {
    case entries([CatalogEntry])
    case git(path: String, GitStatus)
    case failed(path: String, text: String)
}

/// A pane shown passively.
public protocol PaneWatch: Sendable {
    /// The frames as they come, pieces put together. Ends with the pane, the
    /// connection, or the next `watch`.
    var frames: AsyncStream<Frame> { get }
    /// The clipboard of the pane, only after `wantClipboard(true)`.
    var clipboard: AsyncStream<Data> { get }
    func send(_ input: TerminalInput) async throws
    func wantClipboard(_ on: Bool) async throws
    /// Takes the size of the session: the desktop follows. nil gives it
    /// back.
    func fit(cols: Int, rows: Int) async throws
    func giveBack() async throws
    func close() async
}

/// A connection to the host of a conversation. It has said hello; the relay
/// keeps it alive (ai.turn every 20 s) until `close`.
public protocol ConversationRelay: Sendable {
    var welcome: AIWelcome { get }
    /// Watches, takes the state within the bounds where the host can bound
    /// it, and gives it, then every event after it in order, and the state
    /// again whenever that is needed (docs/mobile-protocol.md, section 6).
    /// Ask once.
    func updates(limit: Int, bytes: Int) async -> AsyncStream<ConversationUpdate>
    /// Any request but ai.hello, ai.watch and ai.state; throws LinkError.
    func ask<R: WireRequest>(_ request: R) async throws -> R.Reply
    /// The whole item, put together from its chunks.
    func item(_ id: String) async throws -> Item
    func close() async
}

public enum ConversationUpdate: Hashable, Sendable {
    /// Replaces all there was. `cut` holds the ids of items that are not
    /// whole.
    case state(ConversationState, cut: Set<String>, queueCut: Bool)
    case event(ConversationEvent)
    /// The last one. nil: the host ended the conversation; else the
    /// connection did, and the conversation may go on.
    case ended(LinkError?)
}

/// The five minutes of a pairing on the phone's side.
public protocol Pairing: Sendable {
    /// From the scanned or pasted `devtools-pair-1.` code to the words;
    /// throws LinkError. Face ID is asked for the signature.
    func begin(code: String, deviceName: String) async throws -> [String]
    /// Waits until the user confirmed on the machine. When the connection was
    /// lost meanwhile, as in a phone that was put away, the phone's own key
    /// tells how it ended, which needs Face ID: `locked` says that it is
    /// missing, and ends nothing. Then it can be asked again.
    func finish() async throws -> PairedMachine
    /// The `devtools-keys-1.` code, for `devtools pair --key`.
    func keysCode(deviceName: String) async throws -> String
    /// Takes the `devtools-machine-1.` code it answered with.
    func manual(machineCode: String) throws -> PairedMachine
    func cancel() async
}
