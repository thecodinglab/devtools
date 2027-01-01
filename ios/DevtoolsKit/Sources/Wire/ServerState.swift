import Foundation

extension ServerState {
    /// The state of a snapshot (proto.NewState).
    public init(_ snapshot: StateSnapshot) {
        self.init()
        rev = snapshot.rev
        for o in snapshot.sessions { sessions[o.id] = o }
        for o in snapshot.tabs { tabs[o.id] = o }
        for o in snapshot.panes { panes[o.id] = o }
        for o in snapshot.agents { agents[o.pane] = o }
        for o in snapshot.hosts { hosts[o.conversation] = o }
    }

    /// Applies a delta. False when it does not follow this state, or a
    /// change of a known kind cannot be read: nothing of it is applied then,
    /// and the snapshot has to be asked for again (`state.get`). A change of
    /// an unknown kind or operation is skipped. Deleting what is not there
    /// is no error.
    public mutating func apply(_ delta: StateDelta) -> Bool {
        guard delta.rev == rev &+ 1 else { return false }
        var next = self
        next.rev = delta.rev
        for c in delta.changes {
            guard next.apply(c) else { return false }
        }
        self = next
        return true
    }

    private mutating func apply(_ c: StateChange) -> Bool {
        switch c.op {
        case "del":
            switch c.kind {
            case "session": sessions[c.id] = nil
            case "tab": tabs[c.id] = nil
            case "pane": panes[c.id] = nil
            case "agent": agents[c.id] = nil
            case "aihost": hosts[c.id] = nil
            default: break
            }
            return true
        case "put":
            switch c.kind {
            case "session": return put(c, \.sessions, \.id)
            case "tab": return put(c, \.tabs, \.id)
            case "pane": return put(c, \.panes, \.id)
            case "agent": return put(c, \.agents, \.pane)
            case "aihost": return put(c, \.hosts, \.conversation)
            default: return true
            }
        default:
            return true
        }
    }

    private mutating func put<T: Message>(_ c: StateChange, _ map: WritableKeyPath<Self, [String: T]>, _ key: KeyPath<T, String>) -> Bool {
        guard let v = c.value, let b = try? JSONEncoder().encode(v), let o = try? JSONDecoder().decode(T.self, from: b), o[keyPath: key] == c.id else { return false }
        self[keyPath: map][c.id] = o
        return true
    }
}

extension ServerTab {
    /// How the panes share the tab, as a receiver may use it: `layout` when
    /// it is well formed and its leaves are exactly `panes` in order, else
    /// all of them side by side with the same share (proto.Tab.Tree).
    public var tree: LayoutNode {
        if panes.isEmpty { return LayoutNode() }
        if let layout, layout.wellFormed(depth: 0), layout.leaves == panes { return layout }
        if panes.count == 1 { return .with { $0.pane = panes[0] } }
        return .with {
            $0.split = split == "down" ? "down" : "right"
            $0.nodes = panes.map { p in .with { $0.pane = p } }
        }
    }

    /// The pane the tab shows alone, "" when it shows all.
    public var zoomedPane: String { panes.count > 1 && panes.contains(zoomed) ? zoomed : "" }
}

extension LayoutNode {
    /// The panes of the tree, in order.
    public var leaves: [String] { nodes.isEmpty ? [pane] : nodes.flatMap(\.leaves) }

    /// The share of a node within its split; 0 on the wire counts as 1.
    public var share: Int { max(weight, 1) }

    fileprivate func wellFormed(depth: Int) -> Bool {
        guard depth < 64, (0...1 << 20).contains(weight) else { return false }
        if nodes.isEmpty { return !pane.isEmpty && split.isEmpty }
        guard pane.isEmpty, split == "right" || split == "down", nodes.count > 1 else { return false }
        return nodes.allSatisfy { $0.wellFormed(depth: depth + 1) }
    }
}
