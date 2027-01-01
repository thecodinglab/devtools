import Foundation

// The part of the server protocol the app speaks: internal/proto, where
// every member is explained.

/// Capabilities of a server, `welcome.caps`.
public struct Capability: Word {
    public let rawValue: String
    public init(rawValue: String) { self.rawValue = rawValue }
    public static let catalog: Self = "catalog", agents: Self = "agents"
    public static let aiNotices: Self = "ai-notices", aiOpen: Self = "ai-open", viewPassive: Self = "view-passive"
    /// Claimed by the app: the conversations outside panes then come too.
    public static let aiHosts: Self = "ai-hosts"
}

/// The first message on a bridge. It is answered by `welcome` or `refuse`,
/// neither of which has an id.
public struct ServerHello: Message {
    public static let type = "hello"
    @Field public var gen: Int
    @Field public var version: String
    @Field public var caps: [Capability]
    @Field public var kind: String
    @Field public var remote: Bool
    public init() {
        gen = 1
        kind = "interactive"
        remote = true
        caps = [.aiHosts]
    }
}

public struct ServerWelcome: Message {
    public static let type = "welcome"
    @Field public var gen: Int
    @Field public var version: String
    @Field public var caps: [Capability]
    @Field public var boot: String
    @Field public var host: String
    @Field public var pid: Int
    @Field public var client: String
    @Field public var clients: Int
    @Field public var installed: String
    public init() {}
}

public struct AgentStatus: Word {
    public let rawValue: String
    public init(rawValue: String) { self.rawValue = rawValue }
    public static let idle: Self = "idle", working: Self = "working", blocked: Self = "blocked", done: Self = "done"
}

public struct AgentKind: Word {
    public let rawValue: String
    public init(rawValue: String) { self.rawValue = rawValue }
    public static let claude: Self = "claude", codex: Self = "codex", ai: Self = "ai"
}

public struct ServerSession: Message {
    @Field public var id: String
    @Field public var dir: String
    @Field public var label: String
    @Field public var tabs: [String]
    @Field public var current: String
    @Field public var shown: Int64
    public init() {}
}

public struct ServerTab: Message {
    @Field public var id: String
    @Field public var session: String
    @Field public var index: Int
    @Field public var panes: [String]
    @Field public var split: String
    @Field public var focused: String
    public var layout: LayoutNode?
    @Field public var zoomed: String
    public init() {}
}

/// A pane, or nodes that share the space by weight along `split` ("right"
/// or "down").
public struct LayoutNode: Message {
    @Field public var pane: String
    @Field public var split: String
    @Field public var weight: Int
    @Field public var nodes: [LayoutNode]
    public init() {}
}

public struct ServerPane: Message {
    @Field public var id: String
    @Field public var tab: String
    @Field public var session: String
    /// dormant, running or exited.
    @Field public var state: String
    @Field public var cwd: String
    @Field public var program: String
    @Field public var editor: Bool
    @Field public var busy: Bool
    @Field public var title: String
    public var exit: PaneExit?
    public init() {}
}

public struct PaneExit: Message {
    @Field public var code: Int
    @Field public var signal: String
    @Field public var text: String
    public init() {}
}

/// An agent in a pane. `conversation` is "" while the server does not know
/// it, and for one without devtools ai.
public struct ServerAgent: Message {
    @Field public var pane: String
    @Field public var tab: String
    @Field public var session: String
    @Field public var kind: AgentKind
    @Field public var status: AgentStatus
    @Field public var title: String
    @Field public var cwd: String
    @Field public var since: Int64
    @Field public var conversation: String
    public init() {}
}

/// A conversation whose host runs outside every pane.
public struct OutsideHost: Message {
    @Field public var conversation: String
    @Field public var title: String
    @Field public var cwd: String
    @Field public var harness: HarnessName
    @Field public var status: AgentStatus
    @Field public var since: Int64
    public init() {}
}

public struct StateSnapshot: Message {
    public static let type = "state.snapshot"
    @Field public var rev: UInt64
    @Field public var sessions: [ServerSession]
    @Field public var tabs: [ServerTab]
    @Field public var panes: [ServerPane]
    @Field public var agents: [ServerAgent]
    @Field public var hosts: [OutsideHost]
    public init() {}
}

/// A delta applies to the state of `rev - 1`. After any other the app asks
/// for `state.get`. A change of a kind it does not know is skipped.
public struct StateDelta: Message {
    public static let type = "state.delta"
    @Field public var rev: UInt64
    @Field public var changes: [StateChange]
    public init() {}
}

public struct StateChange: Message {
    /// put or del.
    @Field public var op: String
    /// session, tab, pane, agent (id: its pane) or aihost (id: its
    /// conversation).
    @Field public var kind: String
    @Field public var id: String
    public var value: JSONValue?
    public init() {}
}

// The catalog: catalog.item, catalog.git and catalog.error come with the id
// of the watch, catalog.done ends it.

public struct CatalogEntry: Message {
    /// worktree, repo or bookmark.
    @Field public var kind: String
    @Field public var project: String
    @Field public var worktree: String
    @Field public var label: String
    @Field public var path: String
    @Field public var root: String
    @Field public var session: String
    public init() {}
}

public struct GitStatus: Message {
    @Field public var changes: Int
    @Field public var ahead: Int
    @Field public var behind: Int
    @Field public var has_upstream: Bool
    @Field public var detached: Bool
    @Field public var branch: String
    public init() {}
}

/// ai.search.
public struct Search: WireRequest {
    public static let type = "ai.search"
    @Field public var text: String
    @Field public var harness: HarnessName
    @Field public var live_only: Bool
    @Field public var limit: Int
    @Field public var cursor: String
    public struct Reply: Message {
        @Field public var machine: String
        @Field public var conversations: [FoundConversation]
        @Field public var next: String
        public init() {}
    }
    public init() {}
}

/// `ref` is "<source>:<id>"; one of source devtools can be opened.
public struct FoundConversation: Message {
    @Field public var ref: String
    @Field public var harnesses: [HarnessName]
    @Field public var title: String
    @Field public var snippet: String
    @Field public var cwd: String
    @Field public var worktree: String
    @Field public var updated: String
    @Field public var parent: String
    @Field public var live: Bool
    @Field public var status: ConversationStatus
    public init() {}
}

// Terminals.

/// view.set as the app sends it. Passive, or, to fit this screen, with
/// `cols` and `rows`.
public struct ViewSet: WireRequest {
    public static let type = "view.set"
    @Field public var session: String
    @Field public var tab: String
    @Field public var pane: String
    @Field public var cols: Int
    @Field public var rows: Int
    @Field public var passive: Bool
    @Field public var clipboard: Bool
    /// Its type is view.ok, not ok.
    public struct Reply: Message {
        @Field public var session: String
        @Field public var dir: String
        @Field public var tab: String
        @Field public var panes: [String]
        public init() {}
    }
    public init() {}
}

public struct Frame: Message {
    public static let type = "frame"
    @Field public var pane: String
    @Field public var seq: UInt64
    @Field public var cols: Int
    @Field public var rows: Int
    @Field public var full: Bool
    @Field public var more: Bool
    @Field public var lines: [FrameLine]
    public var cursor = TerminalCursor()
    public var modes = TerminalModes()
    public var top: Int64?
    @Field public var first: Int64
    @Field public var base: Int64
    public init() {}
}

/// One row; `s` is text with the escape sequences of
/// internal/client/rowfilter and no others.
public struct FrameLine: Message {
    @Field public var y: Int
    @Field public var s: String
    public init() {}
}

public struct TerminalCursor: Message {
    @Field public var x: Int
    @Field public var y: Int
    @Field public var visible: Bool
    /// block, underline or bar.
    @Field public var shape: String
    @Field public var blink: Bool
    public init() {}
}

public struct TerminalModes: Message {
    @Field public var alt: Bool
    @Field public var mouse: String
    @Field public var keys: Int
    public init() {}
}

/// What goes to a pane without a reply.
public enum TerminalInput: Hashable, Sendable {
    /// The name of a key and its modifiers (internal/proto/keys.go), and the
    /// text it types.
    case key(String, modifiers: Int, text: String)
    case paste(String)
    /// The line at the top of the view, nil for the live screen.
    case scroll(top: Int64?)
}
