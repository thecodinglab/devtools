import Foundation

/// Where a tap on a widget or on the Live Activity leads. iOS hands its
/// address to this app alone: the scheme is not registered, so no other app
/// and no web page can open it.
enum GlanceTarget: Hashable {
    case agents
    case conversation(machine: String, id: String)
    /// An agent without a conversation, by its pane.
    case pane(machine: String, id: String)

    private static let scheme = "devtools-glance"

    var url: URL {
        var c = URLComponents()
        c.scheme = Self.scheme
        func at(_ host: String, _ machine: String, _ id: String) {
            c.host = host
            c.queryItems = [.init(name: "machine", value: machine), .init(name: "id", value: id)]
        }
        switch self {
        case .agents: c.host = "agents"
        case .conversation(let machine, let id): at("conversation", machine, id)
        case .pane(let machine, let id): at("pane", machine, id)
        }
        return c.url!
    }

    init?(_ url: URL) {
        guard url.scheme == Self.scheme, let c = URLComponents(url: url, resolvingAgainstBaseURL: false) else { return nil }
        func item(_ name: String) -> String { c.queryItems?.first { $0.name == name }?.value ?? "" }
        let machine = item("machine"), id = item("id")
        switch c.host {
        case "conversation" where !machine.isEmpty && !id.isEmpty: self = .conversation(machine: machine, id: id)
        case "pane" where !machine.isEmpty && !id.isEmpty: self = .pane(machine: machine, id: id)
        case "agents": self = .agents
        default: return nil
        }
    }
}
