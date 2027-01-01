import Foundation
import Wire

/// A terminal of a worktree, for `DataSource.watch`: a pane in which no
/// agent runs.
public struct TerminalRow: Hashable, Sendable, Identifiable {
    public var id: String { machine + "/" + pane }
    public var machine: String
    public var session: String
    public var pane: String
    /// The label the user gave its session, else the program in it.
    public var name: String
    /// What the program calls its window: mostly the command that runs.
    public var title: String
    public var cwd: String
    public init(machine: String, session: String, pane: String, name: String, title: String = "", cwd: String) {
        self.machine = machine
        self.session = session
        self.pane = pane
        self.name = name
        self.title = title
        self.cwd = cwd
    }
}

extension ServerState {
    /// The terminals whose directory is in `path`, in the order of their
    /// tabs.
    func terminals(on machine: String, in path: String) -> [TerminalRow] {
        panes.values.filter { p in agents[p.id] == nil && (p.cwd == path || p.cwd.hasPrefix(path + "/")) }
            .sorted { (tabs[$0.tab]?.index ?? 0, $0.id) < (tabs[$1.tab]?.index ?? 0, $1.id) }
            .map { p in
                let label = sessions[p.session]?.label ?? ""
                return TerminalRow(
                    machine: machine, session: p.session, pane: p.id, name: label.isEmpty ? p.program : label,
                    title: p.title == p.program ? "" : p.title, cwd: p.cwd)
            }
    }
}

/// What the server of a machine says of one pane, with an agent or without.
public struct PaneRow: Hashable, Sendable {
    public var terminal: TerminalRow
    /// It has run: one that has not sleeps until somebody opens it there.
    public var isStarted: Bool
    /// How its program ended, nil while it runs.
    public var exit: PaneExit?
    public init(terminal: TerminalRow, isStarted: Bool = true, exit: PaneExit? = nil) {
        self.terminal = terminal
        self.isStarted = isStarted
        self.exit = exit
    }
}

/// A pane that was closed is told apart from one nothing is known of, since
/// its machine is not connected.
public enum PaneKnown: Hashable, Sendable {
    case unknown, gone
    case here(PaneRow)
}

extension ServerState {
    func pane(_ id: String, on machine: String) -> PaneKnown {
        guard let p = panes[id] else { return .gone }
        let label = sessions[p.session]?.label ?? ""
        let row = TerminalRow(
            machine: machine, session: p.session, pane: p.id, name: p.program.isEmpty ? label : p.program,
            title: p.title == p.program ? "" : p.title, cwd: p.cwd)
        return .here(PaneRow(terminal: row, isStarted: p.state != "dormant", exit: p.state == "exited" ? p.exit ?? PaneExit() : nil))
    }
}

extension DataSource {
    public func terminals(in place: WorktreeRef) -> [TerminalRow] { [] }
    public func pane(_ id: String, on machine: String) -> PaneKnown { .unknown }
}
