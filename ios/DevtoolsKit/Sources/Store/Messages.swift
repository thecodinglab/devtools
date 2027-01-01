import Foundation
import Wire

/// A message of the outbox as it is kept on the disk.
struct StoredMessage: Codable, Hashable, Sendable, Identifiable {
    var outgoing: Outgoing
    var delivery: Delivering
    var photos: [StoredPhoto] = []
    /// The conversation as the user saw it who wrote without a connection.
    var basis: Basis?
    /// It was given to a connection at least once, so it may have been sent.
    var attempted = false
    /// Whether it then went with its id. A host that got it without one takes
    /// a repeat for another message, also after an update. nil in a file of
    /// an earlier version, which did not say.
    var named: Bool?
    var id: String { outgoing.id }

    /// Whether it can go out without the user saying anything more.
    var isDue: Bool { outgoing.step == .waiting || outgoing.step == .uploading || outgoing.step == .sending }
}

struct StoredPhoto: Codable, Hashable, Sendable {
    /// Its file in the outbox.
    var file: String
    var name: String
    /// Where image.put laid it on the machine, and when: the machine
    /// removes it after half a day.
    var path: String?
    var uploaded: Date?
}

/// The end of a conversation as somebody saw it. When it has another one
/// later, the conversation has moved on. Text that is still being written
/// into the last item is no other end.
struct Basis: Codable, Hashable, Sendable {
    var last: String
    var turn: String

    init(_ state: ConversationState) {
        last = state.items.last?.id ?? ""
        turn = state.turn
    }
}

extension LinkError {
    /// Whether what was asked may have been done.
    var isUncertain: Bool { self == .replyLost }

    /// One sentence for a message that was refused: the machine's, else one
    /// of ours.
    var reason: String {
        switch self {
        case .refused(_, let text) where !text.isEmpty, .phone(_, let text) where !text.isEmpty: text
        case .refused(let code, _), .phone(let code, _): "The machine refused it (\(code))."
        case .malformed: "The machine gave an answer this app cannot read."
        default: "The machine could not be reached."
        }
    }

    static func wrap(_ error: any Error) -> LinkError { error as? LinkError ?? .replyLost }

    /// What a peer that lacks a method, a feature or a capability would say.
    static let unsupported = LinkError.refused(code: "unsupported", text: "")
}

extension MachineRow {
    /// Whether the machine has this method. One it lacks is shown disabled,
    /// with the machine to update (docs/mobile-plan.md, section 9). True
    /// while the machine has not said yet.
    public func offers<C: CallRequest>(_: C.Type) -> Bool { info.map { $0.methods.contains(C.type) } ?? true }

    /// Whether its panes can be watched without changing anything there.
    public var showsTerminals: Bool { server?.caps.contains(.viewPassive) ?? false }
}
