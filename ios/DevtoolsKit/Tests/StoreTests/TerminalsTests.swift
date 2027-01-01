import Testing
import Wire

@testable import Store

@Suite struct TerminalsTests {
    @Test func listsThePanesOfAWorktreeWithoutAgents() {
        var s = ServerState()
        s.sessions["s1"] = .with { $0.id = "s1" }
        s.sessions["s2"] = .with { $0.id = "s2"; $0.label = "server" }
        s.tabs["t1"] = .with { $0.id = "t1"; $0.index = 2 }
        s.tabs["t2"] = .with { $0.id = "t2"; $0.index = 1 }
        func pane(_ id: String, _ tab: String, _ session: String, _ cwd: String, _ title: String) {
            s.panes[id] = .with { $0.id = id; $0.tab = tab; $0.session = session; $0.cwd = cwd; $0.program = "zsh"; $0.title = title }
        }
        pane("p1", "t1", "s1", "/dev/orchard/fix/internal", "zsh")
        pane("p2", "t2", "s2", "/dev/orchard/fix", "air -c .air.toml")
        pane("p3", "t1", "s1", "/dev/orchard/fix-other", "zsh")
        pane("p4", "t1", "s1", "/dev/orchard/fix", "claude")
        s.agents["p4"] = .with { $0.pane = "p4" }

        let rows = s.terminals(on: "m", in: "/dev/orchard/fix")
        #expect(rows.map(\.pane) == ["p2", "p1"])
        #expect(rows.map(\.name) == ["server", "zsh"])
        #expect(rows.map(\.title) == ["air -c .air.toml", ""])
    }
}
