import Foundation
import Wire

/// What the transcript draws. The screen makes one from a ConversationModel
/// each time that changes; the list compares it with the last and lays out
/// only what differs.
public struct TranscriptContent: Hashable, Sendable {
    /// The older items and those of the state, in order.
    public var items: [Item]
    /// How many items of the conversation come before `items`.
    public var omitted: Int
    /// `at_item` counts from the start of the conversation: the divider of a
    /// segment goes before `items[at_item - omitted]`.
    public var segments: [Segment]
    public var cut: Set<String>
    public var requests: [OpenRequest]
    /// The running turn, "" when none runs.
    public var turn: String
    /// More can be loaded above the first item.
    public var hasOlder: Bool
    /// The time now, for how long an agent of the agent runs already. Given
    /// only while one does, since each new time is a new layout.
    public var now: Date?

    public init(items: [Item], omitted: Int = 0, segments: [Segment] = [], cut: Set<String> = [], requests: [OpenRequest] = [], turn: String = "", hasOlder: Bool = false, now: Date? = nil) {
        self.items = items
        self.omitted = omitted
        self.segments = segments
        self.cut = cut
        self.requests = requests
        self.turn = turn
        self.hasOlder = hasOlder
        self.now = now
    }
}

/// What can be done in the transcript; the screen does it. Each is called on
/// the main actor.
public struct TranscriptActions {
    /// Loads what came before the first item. When it throws, the list asks
    /// again after a while, for as long as its start is near.
    public var loadOlder: @MainActor () async throws -> Void
    /// Reads an item that is cut and shows it whole.
    public var showWhole: @MainActor (_ item: String) -> Void
    public var openAgent: @MainActor (_ item: String) -> Void
    /// A path of a file card.
    public var openFile: @MainActor (_ item: String, _ path: String) -> Void
    /// Shows the address and asks before it opens anything.
    public var openLink: @MainActor (URL) -> Void
    public var image: @Sendable (_ item: String, _ index: Int) async throws -> Data
    /// Shows a photo that was read with `image` on its own.
    public var openImage: (@MainActor (Data) -> Void)?
    /// Offered on a user's message: go back to before it, or fork there.
    public var rewind: (@MainActor (_ item: String) -> Void)?
    public var fork: (@MainActor (_ item: String) -> Void)?

    public init(
        loadOlder: @escaping @MainActor () async throws -> Void,
        showWhole: @escaping @MainActor (String) -> Void,
        openAgent: @escaping @MainActor (String) -> Void,
        openFile: @escaping @MainActor (String, String) -> Void,
        openLink: @escaping @MainActor (URL) -> Void,
        image: @escaping @Sendable (String, Int) async throws -> Data,
        openImage: (@MainActor (Data) -> Void)? = nil,
        rewind: (@MainActor (String) -> Void)? = nil,
        fork: (@MainActor (String) -> Void)? = nil
    ) {
        self.loadOlder = loadOlder
        self.showWhole = showWhole
        self.openAgent = openAgent
        self.openFile = openFile
        self.openLink = openLink
        self.image = image
        self.openImage = openImage
        self.rewind = rewind
        self.fork = fork
    }
}
