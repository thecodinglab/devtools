import Foundation

// The methods of `devtools phone call`: internal/phone/phonewire/call.go and
// worktree.go, where every member is explained.

/// The version of the contract with `devtools phone`.
public let phoneVersion = 1

/// One method. `seconds` is how long the machine works on it at most; the
/// app waits `callGrace` longer.
public protocol CallRequest: WireRequest {
    static var seconds: Int { get }
}

public let callGrace = 10

public struct Info: CallRequest {
    public static let type = "info", seconds = 25
    public typealias Reply = InfoReply
    @Field public var probe: Bool
    public init() {}
}

public struct InfoReply: Message {
    @Field public var `protocol`: Int
    @Field public var version: String
    @Field public var machine: String
    @Field public var os: String
    public var device = DeviceInfo()
    @Field public var methods: [String]
    @Field public var harnesses: [HarnessInfo]
    public var server = ServerInfo()
    @Field public var notifies: Bool
    @Field public var notifies_not: NotifiesNot
    public init() {}
}

public struct NotifiesNot: Word {
    public let rawValue: String
    public init(rawValue: String) { self.rawValue = rawValue }
    public static let noKey: Self = "no-key", noServer: Self = "no-server", oldServer: Self = "old-server"
}

public struct DeviceInfo: Message {
    @Field public var id: String
    @Field public var name: String
    @Field public var paired: Int64
    public init() {}
}

public struct HarnessName: Word {
    public let rawValue: String
    public init(rawValue: String) { self.rawValue = rawValue }
    public static let claude: Self = "claude", codex: Self = "codex"
}

public struct HarnessInfo: Message {
    @Field public var harness: HarnessName
    @Field public var available: Bool
    @Field public var version: String
    @Field public var logged_in: Bool
    @Field public var models: [ModelInfo]
    @Field public var error: String
    public init() {}
}

public struct ModelInfo: Message {
    @Field public var id: String
    @Field public var efforts: [String]
    public init() {}
}

public struct ServerInfo: Message {
    @Field public var running: Bool
    @Field public var version: String
    public init() {}
}

public struct Items: CallRequest {
    public static let type = "items", seconds = 20
    public typealias Reply = ItemsReply
    @Field public var conversation: String
    @Field public var before: String
    @Field public var limit: Int
    @Field public var bytes: Int
    @Field public var item: String
    public init() {}
}

public struct ItemsReply: Message {
    @Field public var items: [Item]
    @Field public var first: Int
    @Field public var cut: [String]
    @Field public var segments: [Segment]
    public var conversation = ConversationInfo()
    public init() {}
}

public struct ConversationInfo: Message {
    @Field public var id: String
    @Field public var title: String
    @Field public var cwd: String
    @Field public var project: String
    @Field public var worktree: String
    @Field public var harness: HarnessName
    @Field public var model: String
    @Field public var status: ConversationStatus
    @Field public var updated: Int64
    @Field public var live: Bool
    @Field public var parent: String
    public var last_turn: LastTurn?
    public init() {}
}

public struct LastTurn: Message {
    @Field public var ref: String
    @Field public var ended: Bool
    @Field public var status: TurnStatus
    @Field public var err: String
    @Field public var final: String
    @Field public var truncated: Bool
    public init() {}
}

public struct PushSet: CallRequest {
    public static let type = "push.set", seconds = 20
    public typealias Reply = PushSetReply
    @Field public var revision: Int64
    public var notifications: PushTarget?
    @Field public var follow: [String]
    @Field public var activities: [PushActivity]
    public init() {}
}

public struct PushTarget: Message {
    @Field public var token: String
    @Field public var environment: PushEnvironment
    @Field public var topic: String
    public init() {}
}

public struct PushEnvironment: Word {
    public let rawValue: String
    public init(rawValue: String) { self.rawValue = rawValue }
    public static let production: Self = "production", development: Self = "development"
}

public struct PushActivity: Message {
    @Field public var id: String
    @Field public var conversation: String
    @Field public var token: String
    @Field public var environment: PushEnvironment
    @Field public var topic: String
    public init() {}
}

public struct PushSetReply: Message {
    @Field public var applied: Bool
    @Field public var notifies: Bool
    @Field public var notifies_not: NotifiesNot
    public init() {}
}

public struct PushTest: CallRequest {
    public static let type = "push.test", seconds = 40
    public struct Reply: Message {
        public var delivery = Delivery()
        public init() {}
    }
    public init() {}
}

public struct PushStatus: CallRequest {
    public static let type = "push.status", seconds = 10
    public struct Reply: Message {
        @Field public var notifies: Bool
        @Field public var notifies_not: NotifiesNot
        public var last: Delivery?
        public var last_activity: Delivery?
        public init() {}
    }
    public init() {}
}

public struct Delivery: Message {
    @Field public var at: Int64
    @Field public var state: DeliveryState
    @Field public var status: Int
    @Field public var reason: String
    @Field public var attempts: Int
    public init() {}
}

public struct DeliveryState: Word {
    public let rawValue: String
    public init(rawValue: String) { self.rawValue = rawValue }
    public static let sent: Self = "sent", failed: Self = "failed"
}

public struct AIStart: CallRequest {
    public static let type = "ai.start", seconds = 40
    @Field public var conversation: String
    @Field public var cwd: String
    @Field public var harness: HarnessName
    @Field public var model: String
    @Field public var effort: String
    @Field public var prompt: String
    @Field public var images: [String]
    @Field public var title: String
    public struct Reply: Message {
        @Field public var pane: String
        @Field public var started: Bool
        @Field public var why: NotStarted
        @Field public var text: String
        /// Whether the host answered or not; the last reply counts.
        @Field public var first: FirstMessage
        /// Nothing of a conversation that was not started was sent, or may
        /// have been.
        @Field public var unsent: Bool
        public init() {}
    }
    public init() {}
}

/// What became of a first message that did not simply go; "" when the one
/// asked for is the one that was or will be sent.
public struct FirstMessage: Word {
    public let rawValue: String
    public init(rawValue: String) { self.rawValue = rawValue }
    /// It may have been sent, and nothing sends it again; the conversation
    /// began with another one, and this one was not sent.
    public static let uncertain: Self = "uncertain", other: Self = "other"
}

public struct NotStarted: Word {
    public let rawValue: String
    public init(rawValue: String) { self.rawValue = rawValue }
    public static let timeout: Self = "timeout", failed: Self = "failed", shell: Self = "shell"
}

public struct WorktreeAdd: CallRequest {
    public static let type = "worktree.add", seconds = 60
    @Field public var root: String
    @Field public var project: String
    @Field public var branch: String
    @Field public var from: String
    public struct Reply: Message {
        @Field public var path: String
        @Field public var branch: String
        @Field public var created: Bool
        public init() {}
    }
    public init() {}
}

/// The bytes follow the request (`MachineLink.upload`).
public struct ImagePut: CallRequest {
    public static let type = "image.put", seconds = 120
    @Field public var name: String
    @Field public var size: Int64
    public struct Reply: Message {
        @Field public var path: String
        public init() {}
    }
    public init() {}
}

/// The bytes follow the reply (`MachineLink.download`).
public struct ImageGet: CallRequest {
    public static let type = "image.get", seconds = 120
    @Field public var conversation: String
    @Field public var item: String
    @Field public var index: Int
    public struct Reply: Message {
        @Field public var name: String
        @Field public var media_type: String
        @Field public var size: Int64
        public init() {}
    }
    public init() {}
}

public struct WorktreeDiff: CallRequest {
    public static let type = "worktree.diff", seconds = 30
    @Field public var path: String
    @Field public var base: DiffBaseKind
    @Field public var file: String
    public struct Reply: Message {
        public var base = DiffBase()
        @Field public var files: [DiffFile]
        @Field public var omitted: Int
        @Field public var additions: Int
        @Field public var deletions: Int
        public init() {}
    }
    public init() {}
}

public struct DiffBaseKind: Word {
    public let rawValue: String
    public init(rawValue: String) { self.rawValue = rawValue }
    public static let main: Self = "main", upstream: Self = "upstream", uncommitted: Self = "uncommitted"
}

public struct DiffBase: Message {
    @Field public var kind: DiffBaseKind
    @Field public var ref: String
    @Field public var commit: String
    public init() {}
}

public struct DiffFile: Message {
    @Field public var path: String
    @Field public var old_path: String
    @Field public var op: DiffOp
    @Field public var additions: Int
    @Field public var deletions: Int
    @Field public var binary: Bool
    @Field public var truncated: Bool
    @Field public var hunks: [DiffHunk]
    public init() {}
}

public struct DiffOp: Word {
    public let rawValue: String
    public init(rawValue: String) { self.rawValue = rawValue }
    public static let add: Self = "add", delete: Self = "delete", modify: Self = "modify", rename: Self = "rename"
}

public struct DiffHunk: Message {
    @Field public var old_start: Int
    @Field public var old_lines: Int
    @Field public var new_start: Int
    @Field public var new_lines: Int
    @Field public var section: String
    @Field public var lines: [DiffLine]
    public init() {}
}

public struct DiffLine: Message {
    @Field public var op: LineOp
    @Field public var old: Int
    @Field public var new: Int
    @Field public var text: String
    @Field public var spans: [DiffSpan]
    @Field public var emph: [DiffSpan]
    public init() {}
}

public struct LineOp: Word {
    public let rawValue: String
    public init(rawValue: String) { self.rawValue = rawValue }
    public static let context: Self = " ", add: Self = "+", delete: Self = "-"
}

/// A range of the UTF-8 of `DiffLine.text`: `Array(text.utf8)[start..<end]`.
/// `class` holds words apart by a space: ink, strong, muted, comment, accent,
/// warning, error, and bold, italic, underline.
public struct DiffSpan: Message {
    @Field public var start: Int
    @Field public var end: Int
    @Field public var `class`: String
    public init() {}
}

public struct WorktreePlan: CallRequest {
    public static let type = "worktree.plan", seconds = 60
    @Field public var path: String
    public struct Reply: Message {
        @Field public var project: String
        @Field public var branch: String
        @Field public var head: String
        @Field public var main_branch: String
        @Field public var main_path: String
        @Field public var main: String
        @Field public var base: String
        @Field public var commits: [PlanCommit]
        @Field public var count: Int
        @Field public var behind: Int
        @Field public var files: Int
        @Field public var additions: Int
        @Field public var deletions: Int
        @Field public var blockers: [Blocker]
        @Field public var conflicts: [MergeConflict]
        @Field public var message: String
        public init() {}
    }
    public init() {}
}

public struct PlanCommit: Message {
    @Field public var commit: String
    @Field public var subject: String
    @Field public var author: String
    @Field public var at: Int64
    public init() {}
}

public struct Blocker: Message {
    @Field public var kind: BlockKind
    @Field public var style: MergeStyle
    @Field public var path: String
    @Field public var count: Int
    @Field public var text: String
    @Field public var conversation: String
    @Field public var pane: String
    @Field public var title: String
    @Field public var status: AgentStatus
    @Field public var since: Int64
    public init() {}
}

public struct BlockKind: Word {
    public let rawValue: String
    public init(rawValue: String) { self.rawValue = rawValue }
    public static let mainDirty: Self = "main-dirty", worktreeDirty: Self = "worktree-dirty", agent: Self = "agent"
    public static let detached: Self = "detached", main: Self = "main", mergeCommits: Self = "merge-commits"
    public static let nothing: Self = "nothing", operation: Self = "operation", unknown: Self = "unknown"
}

public struct MergeConflict: Message {
    @Field public var file: String
    @Field public var kind: String
    @Field public var lines: [LineRange]
    public init() {}
}

public struct LineRange: Message {
    @Field public var start: Int
    @Field public var end: Int
    public init() {}
}

public struct MergeStyle: Word {
    public let rawValue: String
    public init(rawValue: String) { self.rawValue = rawValue }
    public static let rebase: Self = "rebase", squash: Self = "squash"
}

public struct WorktreeMerge: CallRequest {
    public static let type = "worktree.merge", seconds = 300
    @Field public var path: String
    @Field public var head: String
    @Field public var main: String
    @Field public var style: MergeStyle
    @Field public var message: String
    @Field public var remove: Bool
    public struct Reply: Message {
        @Field public var main: String
        @Field public var branch: String
        @Field public var commits: Int
        @Field public var removed: Bool
        @Field public var unfinished: [Unfinished]
        @Field public var repeated: Bool
        public init() {}
    }
    public init() {}
}

public struct Unfinished: Message {
    /// "reset" or "remove".
    @Field public var step: String
    @Field public var text: String
    public init() {}
}

// The messages of a pairing (enroll.go).

public struct EnrollKeys: WireRequest {
    public static let type = "enroll.keys"
    @Field public var ssh_key: Data
    @Field public var push_key: Data
    @Field public var name: String
    @Field public var app: String
    public struct Reply: Message {
        @Field public var challenge: Data
        @Field public var sign_key: Data
        public init() {}
    }
    public init() {}
}

public struct EnrollProof: WireRequest {
    public static let type = "enroll.proof"
    public typealias Reply = Done
    @Field public var signature: Data
    public init() {}
}

/// Comes without an id once the user confirmed on the machine.
public struct EnrollDone: Message {
    public static let type = "enroll.done"
    @Field public var device: String
    @Field public var name: String
    public init() {}
}

public struct EnrollRefused: Message {
    public static let type = "enroll.refused"
    @Field public var code: String
    @Field public var text: String
    public init() {}
}
