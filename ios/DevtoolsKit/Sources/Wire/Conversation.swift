import Foundation

// The conversation protocol: internal/ai/wire, internal/ai/conv and
// internal/ai/harness, where every member is explained. Durations are
// nanoseconds, as Go writes them; `at`, `started` and `resets_at` are RFC
// 3339 with up to nine decimals, kept as text.

public struct ConversationStatus: Word {
    public let rawValue: String
    public init(rawValue: String) { self.rawValue = rawValue }
    public static let working: Self = "working", blocked: Self = "blocked", idle: Self = "idle", ended: Self = "ended"
}

/// conv.State: a conversation after the event `seq`.
public struct ConversationState: Message {
    @Field public var id: String
    @Field public var seq: UInt64
    @Field public var status: ConversationStatus
    @Field public var title: String
    @Field public var harness: HarnessName
    public var session = SessionInfo()
    @Field public var turn: String
    @Field public var items: [Item]
    @Field public var history: Int
    @Field public var omitted: Int
    @Field public var requests: [OpenRequest]
    @Field public var queue: [Queued]
    public var usage: Usage?
    @Field public var segments: [Segment]
    @Field public var mcp_failed: String
    public var limit: UsageLimit?
    public var stall: Notice?
    public init() {}
}

public struct SessionInfo: Message {
    @Field public var harness: HarnessName
    @Field public var id: String
    @Field public var version: String
    @Field public var pid: Int
    @Field public var cwd: String
    @Field public var model: String
    @Field public var effort: String
    @Field public var commands: [SlashCommand]
    public init() {}
}

public struct SlashCommand: Message {
    @Field public var name: String
    @Field public var description: String
    @Field public var args: String
    public init() {}
}

public struct Segment: Message {
    @Field public var harness: HarnessName
    @Field public var model: String
    @Field public var reported: Bool
    @Field public var at_item: Int
    @Field public var restarted: Bool
    public var carried: Carried?
    public init() {}
}

public struct Carried: Message {
    @Field public var turns: Int
    @Field public var summarized: Int
    @Field public var dropped: Int
    @Field public var tokens: Int
    @Field public var budget: Int
    @Field public var summary_failed: Bool
    public init() {}
}

public struct Queued: Message {
    @Field public var ref: String
    @Field public var text: String
    public init() {}
}

public struct Usage: Message {
    @Field public var `in`: Int64
    @Field public var cached_in: Int64
    @Field public var out: Int64
    @Field public var reasoning_out: Int64
    @Field public var context_used: Int64
    @Field public var context_max: Int64
    public var cost_usd: Double?
    public init() {}
}

public struct UsageLimit: Message {
    @Field public var used_percent: Int
    @Field public var window: Int64
    @Field public var resets_at: String
    @Field public var reached: Bool
    @Field public var warning: Bool
    @Field public var name: String
    public init() {}
}

public struct Notice: Message {
    @Field public var level: String
    @Field public var code: String
    @Field public var text: String
    @Field public var ref: String
    @Field public var attempt: Int
    @Field public var max_retries: Int
    public var exit: ExitInfo?
    public init() {}
}

public struct ExitInfo: Message {
    @Field public var code: Int
    @Field public var signal: String
    public init() {}
}

public struct Item: Message, Identifiable {
    @Field public var id: String
    @Field public var turn: String
    @Field public var type: ItemType
    @Field public var state: ItemState
    @Field public var text: String
    @Field public var phase: AgentPhase
    @Field public var images: Int
    @Field public var image_paths: [String]
    @Field public var command: String
    @Field public var cwd: String
    @Field public var output: String
    public var exit_code: Int?
    @Field public var files: [ChangedFile]
    @Field public var server: String
    @Field public var tool: String
    @Field public var input: String
    @Field public var result: String
    @Field public var err: String
    @Field public var query: String
    @Field public var steps: [PlanStep]
    @Field public var trigger: String
    @Field public var before: Int64
    @Field public var agent: String
    public var run: AgentRun?
    @Field public var duration: Int64
    @Field public var started: String
    public init() {}
}

public struct ItemType: Word {
    public let rawValue: String
    public init(rawValue: String) { self.rawValue = rawValue }
    public static let user: Self = "user", agent: Self = "agent", reasoning: Self = "reasoning"
    public static let command: Self = "command", fileChange: Self = "file_change", mcp: Self = "mcp"
    public static let tool: Self = "tool", webSearch: Self = "web_search", plan: Self = "plan"
    public static let compaction: Self = "compaction", subagent: Self = "subagent"
}

public struct ItemState: Word {
    public let rawValue: String
    public init(rawValue: String) { self.rawValue = rawValue }
    public static let running: Self = "running", done: Self = "done", failed: Self = "failed"
    public static let declined: Self = "declined", interrupted: Self = "interrupted"
}

public struct AgentPhase: Word {
    public let rawValue: String
    public init(rawValue: String) { self.rawValue = rawValue }
    public static let final: Self = "final", commentary: Self = "commentary"
}

public struct ChangedFile: Message {
    @Field public var path: String
    /// add, update or delete.
    @Field public var op: String
    @Field public var move_path: String
    @Field public var diff: String
    public init() {}
}

public struct PlanStep: Message {
    @Field public var text: String
    /// pending, in_progress or completed.
    @Field public var status: String
    @Field public var active: String
    public init() {}
}

/// The agent behind a subagent item. `kind` is task, workflow or thread.
public struct AgentRun: Message {
    @Field public var kind: String
    @Field public var id: String
    @Field public var model: String
    @Field public var background: Bool
    @Field public var tokens: Int64
    @Field public var tools: Int
    @Field public var last: String
    public init() {}
}

/// harness.Request: something the harness waits on the user for.
public struct OpenRequest: Message {
    @Field public var id: String
    @Field public var kind: RequestKind
    @Field public var item: String
    @Field public var title: String
    @Field public var text: String
    @Field public var reason: String
    @Field public var subagent: Bool
    @Field public var agent: String
    @Field public var questions: [Question]
    @Field public var decisions: [String]
    @Field public var schema: String
    @Field public var token: String
    public init() {}
}

public struct RequestKind: Word {
    public let rawValue: String
    public init(rawValue: String) { self.rawValue = rawValue }
    public static let question: Self = "question", approval: Self = "approval", elicitation: Self = "elicitation"
}

public struct Question: Message {
    @Field public var id: String
    @Field public var header: String
    @Field public var text: String
    @Field public var options: [QuestionOption]
    @Field public var multi: Bool
    @Field public var other: Bool
    @Field public var secret: Bool
    @Field public var blocking: Bool
    public init() {}
}

public struct QuestionOption: Message {
    @Field public var label: String
    @Field public var description: String
    public init() {}
}

// Events.

/// conv.Event: exactly the member `kind` names is set.
public struct ConversationEvent: Message {
    @Field public var seq: UInt64
    @Field public var kind: EventKind
    public var harness: HarnessEvent?
    @Field public var status: ConversationStatus
    @Field public var title: String
    @Field public var queue: [Queued]
    public var segment: Segment?
    public var rewind: RewoundTo?
    @Field public var truncated: Bool
    public init() {}
}

public struct EventKind: Word {
    public let rawValue: String
    public init(rawValue: String) { self.rawValue = rawValue }
    public static let harness: Self = "harness", status: Self = "status", title: Self = "title", queue: Self = "queue"
    public static let segment: Self = "segment", rewind: Self = "rewind", resync: Self = "resync"
}

public struct RewoundTo: Message {
    @Field public var item: String
    public init() {}
}

/// harness.Event: exactly the member `kind` names is set.
public struct HarnessEvent: Message {
    @Field public var seq: UInt64
    @Field public var at: String
    @Field public var kind: HarnessEventKind
    public var session: SessionInfo?
    public var turn: Turn?
    public var item: Item?
    public var delta: ItemDelta?
    public var request: OpenRequest?
    public var resolved: ResolvedRequest?
    public var usage: Usage?
    public var status: HarnessStatus?
    public var notice: Notice?
    public var limit: UsageLimit?
    public init() {}
}

public struct HarnessEventKind: Word {
    public let rawValue: String
    public init(rawValue: String) { self.rawValue = rawValue }
    public static let session: Self = "session", turn: Self = "turn", item: Self = "item", delta: Self = "delta"
    public static let request: Self = "request", resolved: Self = "resolved", usage: Self = "usage"
    public static let status: Self = "status", notice: Self = "notice", limit: Self = "limit"
}

public struct Turn: Message {
    @Field public var id: String
    @Field public var ref: String
    /// started or ended.
    @Field public var phase: String
    @Field public var covers: [String]
    @Field public var status: TurnStatus
    @Field public var err: String
    @Field public var duration: Int64
    /// auth, limit, overloaded, context, network, or "" for any other.
    @Field public var `class`: String
    @Field public var final: String
    @Field public var exited: Bool
    public init() {}
}

public struct TurnStatus: Word {
    public let rawValue: String
    public init(rawValue: String) { self.rawValue = rawValue }
    public static let ok: Self = "ok", interrupted: Self = "interrupted", failed: Self = "failed"
}

public struct ItemDelta: Message {
    @Field public var item: String
    /// text, thinking or output.
    @Field public var field: String
    @Field public var text: String
    public init() {}
}

public struct ResolvedRequest: Message {
    @Field public var id: String
    public init() {}
}

public struct HarnessStatus: Message {
    @Field public var state: String
    @Field public var text: String
    public init() {}
}

// Requests to the host of a conversation. A relay sends them
// (ConversationRelay.send).

public struct Feature: Word {
    public let rawValue: String
    public init(rawValue: String) { self.rawValue = rawValue }
    public static let stateLimit: Self = "state-limit", clientID: Self = "client-id", requestToken: Self = "request-token"
}

public struct AIHello: WireRequest {
    public static let type = "ai.hello"
    public typealias Reply = AIWelcome
    @Field public var version: Int
    @Field public var role: String
    public init() {
        version = 1
        role = "view"
    }
}

public struct AIWelcome: Message {
    @Field public var version: Int
    @Field public var conversation: String
    @Field public var gen: UInt64
    @Field public var harness: HarnessName
    @Field public var spawn_turn: String
    @Field public var images: Bool
    @Field public var features: [Feature]
    public init() {}
}

public struct AIState: WireRequest {
    public static let type = "ai.state"
    @Field public var limit: Int
    @Field public var bytes: Int
    public struct Reply: Message {
        public var state = ConversationState()
        @Field public var cut: [String]
        @Field public var queue_cut: Bool
        public init() {}
    }
    public init() {}
}

public struct AIWatch: WireRequest {
    public static let type = "ai.watch"
    public typealias Reply = Done
    public init() {}
}

/// ai.event, without an id.
public struct AIEvent: Message {
    public static let type = "ai.event"
    public var event = ConversationEvent()
    public init() {}
}

public struct AISend: WireRequest {
    public static let type = "ai.send"
    @Field public var text: String
    @Field public var images: [String]
    @Field public var delivery: Delivering
    @Field public var client: String
    public struct Reply: Message {
        @Field public var ref: String
        public init() {}
    }
    public init() {}
}

/// Blank is queue: after this turn. `steer` is into this turn.
public struct Delivering: Word {
    public let rawValue: String
    public init(rawValue: String) { self.rawValue = rawValue }
    public static let queue: Self = "", steer: Self = "steer", now: Self = "now"
}

public struct AIAnswer: WireRequest {
    public static let type = "ai.answer"
    public typealias Reply = Done
    @Field public var request: String
    @Field public var answers: [String: [String]]
    @Field public var decision: String
    public var content: JSONValue?
    @Field public var message: String
    @Field public var token: String
    public init() {}
}

public struct AIInterrupt: WireRequest {
    public static let type = "ai.interrupt"
    public typealias Reply = Done
    @Field public var cancel_queued: Bool
    public init() {}
}

public struct AIItem: WireRequest {
    public static let type = "ai.item"
    @Field public var item: String
    @Field public var offset: Int64
    @Field public var sum: String
    public struct Reply: Message {
        @Field public var item: String
        @Field public var offset: Int64
        @Field public var total: Int64
        @Field public var sum: String
        @Field public var data: Data
        public init() {}
    }
    public init() {}
}

public struct AITurn: WireRequest {
    public static let type = "ai.turn"
    @Field public var turn: String
    public struct Reply: Message {
        /// working, needs_you, idle or ended.
        @Field public var status: String
        @Field public var turn: String
        @Field public var turn_status: TurnStatus
        @Field public var err: String
        @Field public var final_message: String
        @Field public var final_truncated: Bool
        public var usage: Usage?
        public var pending_question: PendingQuestion?
        public init() {}
    }
    public init() {}
}

public struct PendingQuestion: Message {
    @Field public var kind: RequestKind
    @Field public var title: String
    @Field public var text: String
    @Field public var questions: [Question]
    @Field public var truncated: Bool
    @Field public var request: String
    @Field public var token: String
    public init() {}
}

/// Gives up the request with this id. `request` is the envelope's id.
public struct AICancel: WireRequest {
    public static let type = "ai.cancel"
    public typealias Reply = Done
    @Field public var request: UInt64
    public init() {}
}

public struct AISwitch: WireRequest {
    public static let type = "ai.switch"
    public typealias Reply = Done
    @Field public var harness: HarnessName
    @Field public var model: String
    @Field public var interrupt: Bool
    @Field public var wait_ms: Int64
    public init() {}
}

public struct AIModel: WireRequest {
    public static let type = "ai.model"
    public typealias Reply = Done
    @Field public var model: String
    @Field public var effort: String
    public init() {}
}

public struct AICompact: WireRequest {
    public static let type = "ai.compact"
    public typealias Reply = Done
    public init() {}
}

public struct AICommand: WireRequest {
    public static let type = "ai.command"
    public typealias Reply = Done
    @Field public var name: String
    @Field public var args: String
    public init() {}
}

public struct AIRewind: WireRequest {
    public static let type = "ai.rewind"
    public typealias Reply = Done
    @Field public var item: String
    @Field public var interrupt: Bool
    public init() {}
}

public struct AIFork: WireRequest {
    public static let type = "ai.fork"
    @Field public var item: String
    public struct Reply: Message {
        @Field public var conversation: String
        public init() {}
    }
    public init() {}
}

public struct AITitle: WireRequest {
    public static let type = "ai.title"
    public typealias Reply = Done
    @Field public var title: String
    public init() {}
}

public struct AIUnqueue: WireRequest {
    public static let type = "ai.unqueue"
    @Field public var ref: String
    public struct Reply: Message {
        @Field public var text: String
        @Field public var images: [String]
        public init() {}
    }
    public init() {}
}

public struct AIStopAgent: WireRequest {
    public static let type = "ai.stopagent"
    public typealias Reply = Done
    @Field public var item: String
    public init() {}
}

/// The transcript of the agent of a subagent item, or of `sub` below it.
public struct AIAgent: WireRequest {
    public static let type = "ai.agent"
    @Field public var item: String
    @Field public var sub: String
    public struct Reply: Message {
        public var doc = AgentDoc()
        public init() {}
    }
    public init() {}
}

public struct AgentDoc: Message {
    @Field public var title: String
    @Field public var state: ItemState
    @Field public var items: [Item]
    @Field public var omitted: Int
    @Field public var phases: [String]
    @Field public var agents: [WorkflowAgent]
    public init() {}
}

public struct WorkflowAgent: Message {
    @Field public var id: String
    @Field public var label: String
    @Field public var phase: String
    @Field public var type: String
    @Field public var model: String
    @Field public var state: ItemState
    @Field public var tokens: Int64
    @Field public var tools: Int
    @Field public var duration: Int64
    @Field public var result: String
    @Field public var err: String
    public init() {}
}
