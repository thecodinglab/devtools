import Foundation
import Observation
import Wire

// What the screens see. Two things give it: the live source, over the
// machines' links, the cache and the outbox, and the app's `DemoWorld` with
// fixed contents, in debug builds. A screen takes `any DataSource` and never a connection.
//
// Everything here is on the main actor and observable: a view that reads a
// property is drawn again when it changes. A method that asks a machine
// returns once it has answered and throws LinkError; what a method changes
// is seen in the properties, not in its result.

/// A conversation on a machine.
public struct ConversationRef: Codable, Hashable, Sendable {
    public var machine: String
    public var conversation: String
    public init(machine: String, conversation: String) {
        self.machine = machine
        self.conversation = conversation
    }
}

/// The app's data, one for the whole app.
@MainActor
public protocol DataSource: AnyObject, Observable {
    var machines: [MachineRow] { get }
    /// Every agent of every machine, those that wait first, then failed,
    /// finished, working and idle, each by `since`. Of a machine that
    /// cannot be reached the last known ones, `stale`.
    var agents: [AgentRow] { get }
    var projects: [ProjectRow] { get }
    /// Asks the machines for their projects again.
    func refreshProjects() async

    /// The conversation, the same object for as long as somebody holds it.
    /// It connects while `open` was called more often than `close`.
    func conversation(_ ref: ConversationRef) -> any ConversationModel
    /// Sends the answer to a request shown in the list or in a
    /// notification. `AgentRow.answering` follows it. One that is not on its
    /// way by `end`, or soon without one, is not sent.
    func answer(_ ref: ConversationRef, _ answer: Answer, by end: ContinuousClock.Instant?) async

    /// Results as the machines answer; the array is whole each time. End
    /// the reading task to give a search up.
    func search(_ text: String) -> AsyncStream<SearchResults>
    func harnesses(on machine: String) async throws -> [HarnessInfo]
    func addWorktree(on machine: String, project: ProjectRow, branch: String, from: String) async throws -> String
    /// Uploads the photos and starts; the prompt is sent once whatever
    /// happens to the connection. Throws `StartError` when no host answered.
    /// A screen that lets the user try again asks `StartAttempt` what for.
    func start(_ new: NewConversation) async throws -> ConversationRef
    /// The starts of new conversations whose end nobody knows, the oldest
    /// first, also of an earlier run of the app. Each stays until a `start`
    /// of it settles it, or the user gives it up.
    var doubts: [NewConversation] { get }
    func giveUp(_ conversation: String)
    /// What the last conversation was started with, for the next one.
    var lastStart: LastStart { get set }

    func diff(_ place: WorktreeRef, base: DiffBaseKind, file: String) async throws -> WorktreeDiff.Reply
    func plan(_ place: WorktreeRef) async throws -> WorktreePlan.Reply
    /// The caller has asked for Face ID once more.
    func merge(_ place: WorktreeRef, _ merge: WorktreeMerge) async throws -> WorktreeMerge.Reply

    /// The terminals in a worktree, for `watch`; none while its machine is
    /// not connected.
    func terminals(in place: WorktreeRef) -> [TerminalRow]
    /// One pane, as its server knows it now.
    func pane(_ id: String, on machine: String) -> PaneKnown
    func watch(machine: String, session: String, pane: String) async throws -> any PaneWatch

    var notifications: NotificationSettings { get set }
    /// Where Apple delivers this phone's notifications, nil while the user
    /// allows none. The app sets it once iOS gave the token, at each start.
    /// Every machine is told of a change here, as of one of `followed` and
    /// of `activities` (`push.set`), now or when it is reached again.
    var pushTarget: PushTarget? { get set }
    /// The Live Activities on this phone with the tokens iOS gave them. The
    /// app sets an entry anew when its token changes and removes it when the
    /// activity has ended.
    var activities: [ConversationRef: PushActivity] { get set }
    /// Sends a test push from the machine and gives what became of it.
    func testNotification(on machine: String) async throws -> Delivery
    func deliveries(on machine: String) async throws -> PushStatus.Reply

    /// A pairing; when it finishes, `add` keeps the machine.
    func pair() -> any Pairing
    func add(_ machine: PairedMachine)
    /// Dials one machine anew, and leaves the others alone.
    func redial(_ machine: String) async
    /// Forgets the machine on this phone alone: its key line stays until
    /// `devtools pair remove`.
    func forget(machine: String)

    /// After Face ID: shows what the phone last knew, then connects. Before
    /// the app leaves the screen: writes the cache and closes every
    /// connection (docs/mobile-plan.md, section 3). The rows and models stay
    /// as they are, stale, so that a transcript opens where it was: the app
    /// covers them, and shows nothing until the next Face ID.
    func unlock() async
    func lock() async
}

extension DataSource {
    public func answer(_ ref: ConversationRef, _ answer: Answer) async { await self.answer(ref, answer, by: nil) }
}

public struct MachineRow: Hashable, Sendable, Identifiable {
    public var id: String
    public var name: String
    public var reach: Reach
    public var info: InfoReply?
    public var server: ServerWelcome?
    /// When it was last heard.
    public var seen: Date?
    public init(id: String, name: String, reach: Reach, info: InfoReply? = nil, server: ServerWelcome? = nil, seen: Date? = nil) {
        self.id = id
        self.name = name
        self.reach = reach
        self.info = info
        self.server = server
        self.seen = seen
    }
}

public enum Reach: Hashable, Sendable {
    case connecting, online
    case notReachable(since: Date)
    /// Something the user has to do: pair again, update.
    case needsYou(LinkError)
}

public struct AgentRow: Hashable, Sendable, Identifiable {
    /// The conversation, or "<machine>/<pane>" without one.
    public var id: String
    public var machine: String
    public var pane: String
    public var session: String
    /// nil for a Claude or Codex without devtools ai, which has no
    /// transcript here.
    public var conversation: ConversationRef?
    public var kind: AgentKind
    public var status: RowStatus
    public var title: String
    public var project: String
    public var branch: String
    public var cwd: String
    public var since: Date
    public var stale: Bool = false
    /// The open request, once the host told it, and the text before it.
    public var request: OpenRequest?
    public var before: String = ""
    public var answering: Answering = .none
    /// The start of the final message of a finished turn, or the error.
    public var outcome: String = ""
    public var parent: String = ""
    /// Which harness runs the conversation, nil until somebody said.
    public var harness: HarnessName?

    public init(id: String, machine: String, pane: String = "", session: String = "", conversation: ConversationRef?, kind: AgentKind, status: RowStatus, title: String, project: String, branch: String, cwd: String, since: Date) {
        self.id = id
        self.machine = machine
        self.pane = pane
        self.session = session
        self.conversation = conversation
        self.kind = kind
        self.status = status
        self.title = title
        self.project = project
        self.branch = branch
        self.cwd = cwd
        self.since = since
    }
}

public enum RowStatus: Int, Hashable, Sendable, Comparable {
    case needsYou, failed, done, working, idle
    public static func < (a: Self, b: Self) -> Bool { a.rawValue < b.rawValue }
}

public enum Answering: Hashable, Sendable {
    case none, sending
    /// The machine took it.
    case answered
    /// The reply was lost; the same answer may be sent again.
    case notConfirmed(Answer)
    /// It was answered elsewhere, or replaced: nothing was answered.
    case superseded
    /// The reply was lost, and by the time it was sent again the request was
    /// no longer open: this answer closed it, or somebody else's did.
    case closed
    case refused(LinkError)
}

/// An answer to one request. `token` ties it to the very request it was
/// made for; without one (an older host) it is sent only from the open
/// conversation.
public struct Answer: Hashable, Sendable {
    public var request: String
    public var token: String
    /// By the id of the question: the labels chosen, or the own words.
    public var answers: [String: [String]] = [:]
    /// Of an approval or a form.
    public var decision: String = ""
    public var content: JSONValue?
    public var message: String = ""
    public init(request: String, token: String) {
        self.request = request
        self.token = token
    }
}

public struct ProjectRow: Hashable, Sendable, Identifiable {
    public var id: String { machine + root + "/" + name }
    public var machine: String
    public var root: String
    public var name: String
    public var worktrees: [WorktreeRow]
    /// A repository as git clones it, whose directory is its main worktree.
    /// devtools adds worktrees only to one laid out by `devtools clone` or
    /// `devtools migrate`, which has them all below its directory.
    public var isPlain: Bool { worktrees.contains { $0.path == (root.hasSuffix("/") ? root : root + "/") + name } }
    public init(machine: String, root: String, name: String, worktrees: [WorktreeRow]) {
        self.machine = machine
        self.root = root
        self.name = name
        self.worktrees = worktrees
    }
}

public struct WorktreeRow: Hashable, Sendable, Identifiable {
    public var id: String { path }
    public var name: String
    public var path: String
    public var git: GitStatus?
    public init(name: String, path: String, git: GitStatus? = nil) {
        self.name = name
        self.path = path
        self.git = git
    }
}

public struct WorktreeRef: Codable, Hashable, Sendable {
    public var machine: String
    public var path: String
    public init(machine: String, path: String) {
        self.machine = machine
        self.path = path
    }

    /// Whether a directory of its machine is the worktree or lies in it.
    /// "/dev/orchard/fix" does not hold "/dev/orchard/fix-login".
    public func holds(_ directory: String) -> Bool { directory == path || directory.hasPrefix(path.hasSuffix("/") ? path : path + "/") }
}

/// What became of a merge whose reply was lost.
public enum MergeOutcome: Hashable, Sendable {
    case merged, notMerged, unknown

    /// By the heads of the plan it was asked with and of one read since. The
    /// machine may be at it still.
    public init(_ before: WorktreePlan.Reply, _ now: WorktreePlan.Reply) {
        if now.main != before.main, now.blockers.contains(where: { $0.kind == .nothing }) {
            self = .merged
        } else if now.main == before.main, now.head == before.head, !now.blockers.contains(where: { $0.kind == .operation }) {
            self = .notMerged
        } else {
            self = .unknown
        }
    }
}

public struct SearchResults: Hashable, Sendable {
    public var found: [Found] = []
    /// The names of the machines that have not answered, and of those that
    /// failed or cannot be reached.
    public var waiting: [String] = []
    public var failed: [String] = []
    public init() {}

    public struct Found: Hashable, Sendable {
        public var machine: String
        public var conversation: FoundConversation
        public init(machine: String, conversation: FoundConversation) {
            self.machine = machine
            self.conversation = conversation
        }
    }
}

/// A photo, converted to JPEG, PNG, GIF or WebP by whoever made it.
public struct Photo: Codable, Hashable, Sendable, Identifiable {
    public let id: UUID
    public var name: String
    public var data: Data
    public init(id: UUID = UUID(), name: String, data: Data) {
        self.id = id
        self.name = name
        self.data = data
    }
}

/// `id` is the new conversation's: a version 4 UUID in lower case, made
/// once, so that a second `start` with it finds the first.
public struct NewConversation: Codable, Hashable, Sendable {
    public internal(set) var id: String
    public var machine: String
    public var cwd: String
    public var harness: HarnessName
    public var model: String = ""
    public var effort: String = ""
    public var prompt: String = ""
    public var photos: [Photo] = []
    public init(id: String = UUID().uuidString.lowercased(), machine: String, cwd: String, harness: HarnessName) {
        self.id = id
        self.machine = machine
        self.cwd = cwd
        self.harness = harness
    }
}

/// The conversation was given to the machine, and no host answered.
public struct StartError: Error, Hashable, Sendable {
    public var why: NotStarted
    public var text: String
    /// Whose terminal can be offered.
    public var pane: String
    /// The first message may have reached an agent all the same.
    public var mayBeSent: Bool
    /// The machine says that nothing of it was sent, by no try.
    public var unsent: Bool
    public init(why: NotStarted, text: String, pane: String, mayBeSent: Bool = false, unsent: Bool = false) {
        self.why = why
        self.text = text
        self.pane = pane
        self.mayBeSent = mayBeSent
        self.unsent = unsent
    }
}

/// The tries to start one conversation. A machine that has the id of a try
/// goes on with what that try asked for, so a try that asks for something
/// else needs an id of its own; and one whose end nobody knows has to be
/// repeated as it was, else there may be two conversations.
public struct StartAttempt: Sendable {
    private var id = UUID().uuidString.lowercased()
    private var last: NewConversation?
    /// A try may have started the conversation.
    public private(set) var isUnsure = false
    public init() {}
    /// Goes on with one of `DataSource.doubts`.
    public init(doubt: NewConversation) { self.init(doubt, isUnsure: true) }
    init(_ last: NewConversation, isUnsure: Bool) {
        id = last.id
        self.last = last
        self.isUnsure = isUnsure
    }

    /// What is repeated as it was, whatever the user wants now.
    public var doubt: NewConversation? { isUnsure ? last : nil }

    /// What to start now, of what the user wants now.
    public mutating func next(_ want: NewConversation) -> NewConversation {
        if isUnsure, let last { return last }
        var new = want
        new.id = id
        if let last, last != new {
            id = UUID().uuidString.lowercased()
            new.id = id
        }
        last = new
        return new
    }

    /// Takes in why the last try gave no conversation. That it did not get
    /// through, or was refused, says nothing of a try before it: a doubt
    /// stays until the machine says that nothing was sent.
    public mutating func failed(_ error: any Error) {
        let start = error as? StartError
        if isUnsure {
            isUnsure = start?.unsent != true
        } else {
            isUnsure = start?.why == .timeout || start?.mayBeSent == true || (error as? LinkError)?.isUncertain == true
        }
    }

    /// The user wants another conversation, whatever became of this one.
    public mutating func giveUp() { self = StartAttempt() }
}

/// What a conversation was started with; kept on the phone, with the cache.
public struct LastStart: Codable, Hashable, Sendable {
    public var machine = ""
    /// `ProjectRow.id`.
    public var project = ""
    public var harness = HarnessName.claude
    public var model = ""
    public init() {}
}

/// What the user chose; kept on the phone.
public struct NotificationSettings: Codable, Hashable, Sendable {
    /// Shows the question itself, not only the project, on the Lock Screen.
    /// The extension reads it from the app group.
    public var showsQuestions = false
    public var followed: Set<ConversationRef> = []
    public init() {}
}

/// One conversation.
@MainActor
public protocol ConversationModel: AnyObject, Observable {
    var ref: ConversationRef { get }
    /// As the app last knew it, at once; then live.
    var state: ConversationState { get }
    /// The older items read so far, before `state.items`.
    var older: [Item] { get }
    var hasOlder: Bool { get }
    /// Ids of items that are cut: `whole(_:)` reads them.
    var cut: Set<String> { get }
    var connection: ConversationConnection { get }
    /// When what is shown was heard, while it is not live.
    var seen: Date? { get }
    var features: Set<Feature> { get }
    /// What was written here and is not in `state` yet, the oldest first.
    var outbox: [Outgoing] { get }
    var answering: Answering { get }
    /// Stop was pressed and the host has not said yet that it did.
    var stopping: Bool { get }
    var followed: Bool { get set }

    func open()
    func close()
    func loadOlder() async throws
    func whole(_ item: String) async throws -> Item
    func image(_ item: String, _ index: Int) async throws -> Data
    func agent(_ item: String, sub: String) async throws -> AgentDoc

    /// Adds to `outbox` and sends it when it can: never twice.
    func send(_ text: String, photos: [Photo], delivery: Delivering)
    /// What the user decided about a message that is `uncertain` or
    /// `movedOn`: send it now, as a new message, or drop it.
    func resend(_ id: String)
    func discard(_ id: String)
    /// Takes a message out of `outbox` to change it: its text and photos for
    /// the composer. nil when it is being sent or is gone, and then it stays
    /// as it is.
    func takeBack(_ id: String) -> (text: String, photos: [Photo])?
    /// Takes a queued message back; gives its text for the composer, and how
    /// many photos it had, which are on the machine and do not come back.
    func unqueue(_ ref: String) async throws -> (text: String, photos: Int)
    func answer(_ answer: Answer) async
    func stop() async

    func stopAgent(_ item: String) async throws
    func setModel(_ model: String, effort: String) async throws
    func switchHarness(_ harness: HarnessName, model: String) async throws
    func compact() async throws
    func rename(_ title: String) async throws
    func rewind(to item: String) async throws
    func fork(before item: String) async throws -> ConversationRef
}

public enum ConversationConnection: Hashable, Sendable {
    case connecting, live
    /// No host runs it: it can be read, and a message resumes it.
    case ended
    case offline(LinkError)
}

/// A message on its way. `id` is its `client`.
public struct Outgoing: Codable, Hashable, Sendable, Identifiable {
    public var id: String
    public var text: String
    public var photos: Int
    public var steer: Bool
    public var made: Date
    public var step: Step
    public enum Step: Codable, Hashable, Sendable {
        /// Kept until there is a connection.
        case waiting
        /// Written while offline, and the conversation went on since: the
        /// user has to say so.
        case movedOn
        case uploading, sending
        /// It has a ref, and is not in the state yet.
        case taken(ref: String)
        /// It may have been sent.
        case uncertain
        case refused(String)
    }
    public init(id: String, text: String, photos: Int = 0, steer: Bool = false, made: Date, step: Step) {
        self.id = id
        self.text = text
        self.photos = photos
        self.steer = steer
        self.made = made
        self.step = step
    }
}
