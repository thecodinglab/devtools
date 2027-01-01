import Foundation
import Testing

@testable import Wire

private func example<T: Message>(_ type: T.Type, _ name: String) throws -> T {
    try JSONDecoder().decode(type, from: body(Data(contentsOf: repository.appending(path: "internal/proto/testdata/wire/\(name).json"))))
}

@Test func theExampleDeltasApply() throws {
    for name in ["state.delta", "state.delta-agent", "state.delta-aihost", "state.delta-conversation"] {
        var delta = try example(StateDelta.self, name)
        var state = ServerState(try example(StateSnapshot.self, "state.snapshot"))
        #expect(!state.sessions.isEmpty)
        let rev = state.rev
        delta.rev = rev + 1
        #expect(state.apply(delta) && state.rev == rev + 1, "\(name)")
        for c in delta.changes {
            let there = switch c.kind {
            case "session": state.sessions[c.id] != nil
            case "tab": state.tabs[c.id] != nil
            case "pane": state.panes[c.id] != nil
            case "agent": state.agents[c.id] != nil
            case "aihost": state.hosts[c.id] != nil
            default: false
            }
            #expect(there == (c.op == "put"), "\(name) \(c.kind) \(c.id)")
        }
    }
}

@Test func aGapOrABadChangeAppliesNothing() throws {
    var state = ServerState(.with { $0.rev = 4; $0.agents = [.with { $0.pane = "p1"; $0.status = .working }] })
    let before = state
    func change(_ json: String) throws -> StateChange { try JSONDecoder().decode(StateChange.self, from: Data(json.utf8)) }
    let del = try change(#"{"op":"del","kind":"agent","id":"p1"}"#)
    func delta(_ rev: UInt64, _ changes: String...) throws -> StateDelta {
        let all = try changes.map(change)
        return .with { $0.rev = rev; $0.changes = [del] + all }
    }
    let wrong = [
        try delta(6), try delta(4),
        try delta(5, #"{"op":"put","kind":"agent","id":"p2","value":{"pane":"p3"}}"#),
        try delta(5, #"{"op":"put","kind":"tab","id":"t"}"#),
        try delta(5, #"{"op":"put","kind":"tab","id":"t","value":{"id":"t","index":"one"}}"#),
    ]
    for d in wrong { #expect(!state.apply(d) && state == before) }
    let later = try delta(5, #"{"op":"put","kind":"robot","id":"r","value":{}}"#, #"{"op":"later","kind":"tab","id":"t"}"#)
    #expect(state.apply(later) && state.rev == 5 && state.agents.isEmpty)
}

@Test func aLayoutThatDoesNotFitItsPanesIsARow() {
    func leaf(_ p: String) -> LayoutNode { .with { $0.pane = p } }
    var tab = ServerTab.with { $0.panes = ["a", "b"]; $0.split = "down"; $0.zoomed = "b" }
    let row = LayoutNode.with { $0.split = "down"; $0.nodes = [leaf("a"), leaf("b")] }
    #expect(tab.tree == row && tab.zoomedPane == "b" && row.leaves == ["a", "b"])
    tab.layout = .with { $0.split = "right"; $0.nodes = [leaf("b"), leaf("a")] }
    #expect(tab.tree == row)
    tab.layout = .with { $0.split = "right"; $0.nodes = [.with { $0.pane = "a"; $0.weight = 3 }, leaf("b")] }
    #expect(tab.tree == tab.layout && tab.tree.nodes[0].share == 3 && tab.tree.nodes[1].share == 1)
    #expect(ServerTab().tree == LayoutNode() && ServerTab.with { $0.panes = ["a"]; $0.zoomed = "a" }.zoomedPane == "")
}
