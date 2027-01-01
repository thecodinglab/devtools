import Foundation

// What a push holds (internal/phone/phonewire/push.go;
// docs/mobile-protocol.md, section 9).

/// The payload as the machine signed and encrypted it.
public struct PushPayload: Message {
    @Field public var v: Int
    @Field public var device: String
    @Field public var event: String
    @Field public var at: Int64
    @Field public var kind: PushKind
    @Field public var machine: String
    @Field public var project: String
    @Field public var worktree: String
    @Field public var title: String
    @Field public var conversation: String
    @Field public var pane: String
    @Field public var waits: Int
    public var question: PushQuestion?
    @Field public var final: String
    @Field public var error: String
    @Field public var cut: Bool
    public init() {}
}

public struct PushKind: Word {
    public let rawValue: String
    public init(rawValue: String) { self.rawValue = rawValue }
    public static let question: Self = "question", failed: Self = "failed", done: Self = "done", test: Self = "test"
}

public struct PushQuestion: Message {
    @Field public var request: String
    @Field public var token: String
    @Field public var id: String
    @Field public var text: String
    @Field public var options: [String]
    /// What each of `options` means, "" for one that says nothing; empty
    /// when the machine told none.
    @Field public var details: [String]
    @Field public var multi: Bool
    @Field public var more: Bool
    public init() {}
}

/// The members of a notification beside `aps`.
public struct SealedPush: Message {
    @Field public var v: Int
    /// The event, HPKE's additional data.
    @Field public var e: String
    /// HPKE's encapsulated key.
    @Field public var k: Data
    /// The signature and the payload, encrypted.
    @Field public var c: Data
    public init() {}
}

/// The state of a Live Activity, as it comes through Apple in clear. Its
/// members are plain, since the system decodes it.
public struct ActivityState: Codable, Hashable, Sendable {
    /// working, needs-you, done, failed or ended.
    public var state: String
    /// Unix seconds.
    public var since: Int
    public var id: String

    public init(state: String, since: Int, id: String) {
        self.state = state
        self.since = since
        self.id = id
    }
}
