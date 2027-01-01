import Observation
import Store
import SwiftUI
import Transcript

enum AppTab: String, Codable { case agents, projects, machines, search }

/// A screen that can be gone to.
enum Route: Codable, Hashable {
    case conversation(ConversationRef)
    /// An agent without a transcript, by the id of its row.
    case plain(String)
    /// `from` is asked about the lines, and told about a conflict.
    case changes(WorktreeRef, from: ConversationRef?)
    case worktree(WorktreeRef)
    case terminal(TerminalRef)
    case agent(ConversationRef, item: String, sub: String)
    case machine(String)
    case device
}

struct TerminalRef: Codable, Hashable {
    var machine: String
    var session: String
    var pane: String
}

enum SheetRoute: Identifiable, Hashable {
    /// `place` fills in the project and the worktree.
    case new(WorktreeRef?)
    case merge(WorktreeRef, from: ConversationRef?)
    case pair
    case model(ConversationRef)
    case rewind(ConversationRef)

    var id: Self { self }
}

/// Where one window of the app is. The width decides the layout, not the
/// device: narrow windows have tabs with a path each, wide ones a sidebar
/// with one path beside it. A window that changes its width keeps its place.
@MainActor
@Observable
final class Navigator {
    var tab: AppTab = .agents
    var paths: [AppTab: [Route]] = [:]
    var sheet: SheetRoute?
    var sheetAction: MainAction?
    private(set) var wide = false
    /// What the sidebar has chosen, and where one went from there.
    var root: Route?
    var pad: [Route] = []
    /// What stands beside the conversation of a wide window, while there is
    /// room for both.
    var side: Side?
    /// Without that room: it was asked for here, and has taken the place of
    /// the conversation. A window that loses the room goes on with the
    /// conversation, and has both again when the room comes back.
    var instead = false
    /// The terminal last shown for each worktree.
    var terminals: [WorktreeRef: TerminalRow] = [:]
    /// The search of a wide window, in the place of the sidebar's lists.
    var searching = false
    /// What is searched for, in either layout.
    var query = ""

    /// Whether the window is wide enough for both.
    var sideFits = false {
        didSet {
            guard sideFits, instead else { return }
            // Not for a width that a window is only drawn across.
            Task { try? await Task.sleep(for: .seconds(1)); if sideFits { instead = false } }
        }
    }
    /// The first pairing is still on the screen, though there is a machine.
    var pairing = false

    /// The place in the transcripts on the screen, and those a change of the
    /// width took off it a moment ago, which come back in the other layout.
    @ObservationIgnored var reading: [ConversationRef: TranscriptPlace] = [:]
    @ObservationIgnored private var turned: [ConversationRef: TranscriptPlace] = [:]
    /// What is open and chosen in the changes of a worktree. It lasts as long
    /// as the window, whatever the panel makes way for.
    @ObservationIgnored private var changes: [WorktreeRef: ChangesModel] = [:]

    enum Side: String, Codable { case changes, terminal }

    func path(_ t: AppTab) -> Binding<[Route]> {
        Binding { self.paths[t] ?? [] } set: { self.paths[t] = $0 }
    }

    /// What of the two is on the screen of a wide window.
    var sideShown: Side? { sideFits || instead ? side : nil }
    func show(side s: Side?) {
        side = s
        instead = s != nil && !sideFits
    }

    /// What is on the screen, below any sheet.
    var here: Route? { wide ? pad.last ?? root : paths[tab]?.last }

    /// The conversation this window shows.
    var conversation: ConversationRef? {
        if case .conversation(let c)? = here { return c }
        return nil
    }

    func go(_ r: Route) {
        if wide {
            switch r {
            case .conversation, .plain, .worktree, .machine, .device:
                if root != r { pad = [] }
                root = r
            default: pad.append(r)
            }
        } else if paths[tab]?.last != r {
            paths[tab, default: []].append(r)
        }
    }

    /// Back to a screen this one was reached from, or on to it.
    func back(to r: Route) {
        if wide {
            if root == r { pad = [] } else if let i = pad.lastIndex(of: r) { pad = Array(pad[...i]) } else { go(r) }
        } else if let i = paths[tab]?.lastIndex(of: r) {
            paths[tab] = Array(paths[tab]![...i])
        } else {
            go(r)
        }
    }

    /// From outside, such as a notification: the conversation, alone.
    func show(_ r: Route) {
        sheet = nil
        if wide {
            root = r
            pad = []
        } else {
            tab = Self.tab(of: r)
            paths[tab] = [r]
        }
    }

    /// The tab a screen belongs to, for one that was reached from the sidebar.
    private static func tab(of r: Route) -> AppTab {
        switch r {
        case .worktree: .projects
        case .machine, .device: .machines
        default: .agents
        }
    }

    /// Takes the place from one layout to the other. `at` is where a
    /// conversation works, and one of its terminals by its pane.
    func turn(wide now: Bool, at: (ConversationRef) -> WorktreeRef? = { _ in nil }, terminal: (WorktreeRef, TerminalRef) -> TerminalRow? = { _, _ in nil }) {
        guard now != wide else { return }
        let talk = conversation
        wide = now
        turned = reading
        // Whoever comes back does so at once.
        Task { try? await Task.sleep(for: .seconds(1)); turned = [:] }
        if wide {
            let path = paths[tab] ?? []
            if !path.isEmpty {
                root = path[0]
                pad = Array(path.dropFirst())
            }
            // Beside the conversation, not above it.
            if let last = pad.last, case .conversation(let c)? = pad.dropLast().last ?? root {
                var s: Side?
                switch last {
                case .changes(_, from: c): s = .changes
                case .terminal(let t):
                    if let place = at(c), let row = terminal(place, t) {
                        terminals[place] = row
                        s = .terminal
                    }
                default: break
                }
                if let s {
                    pad.removeLast()
                    (side, instead) = (s, true)
                }
            }
            searching = tab == .search && path.isEmpty
        } else {
            if searching {
                tab = .search
                searching = false
                return
            }
            guard let root else { return }
            tab = Self.tab(of: root)
            paths[tab] = [root] + pad
            // What took the place of the conversation is a screen of its own.
            guard instead, let talk, let place = at(talk) else { return }
            instead = false
            switch side {
            case .changes: go(.changes(place, from: talk))
            case .terminal: if let t = terminals[place] { go(.terminal(TerminalRef(machine: t.machine, session: t.session, pane: t.pane))) }
            case nil: break
            }
        }
    }

    /// The place in a transcript that is about to be shown.
    func startReading(_ ref: ConversationRef) -> TranscriptPlace {
        let p = turned.removeValue(forKey: ref) ?? TranscriptPlace()
        reading[ref] = p
        return p
    }
    func left(_ ref: ConversationRef, _ p: TranscriptPlace) { if reading[ref] === p { reading[ref] = nil } }

    func forgetReading() { (reading, turned, changes) = ([:], [:], [:]) }

    func changes(_ place: WorktreeRef) -> ChangesModel {
        if let m = changes[place] { return m }
        let m = ChangesModel()
        changes[place] = m
        return m
    }
}

/// What a window comes back to after the app was ended.
struct Place: Codable, Equatable {
    var wide = false
    var tab = AppTab.agents
    var paths: [AppTab: [Route]] = [:]
    var root: Route?
    var pad: [Route] = []
    var side: Navigator.Side?
    var instead = false
}

extension Route {
    /// The machine a screen is of; nil when it is of none.
    var machine: String? {
        switch self {
        case .conversation(let c), .agent(let c, _, _): c.machine
        case .plain(let id): id.split(separator: "/").first.map(String.init)
        case .changes(let w, _), .worktree(let w): w.machine
        case .terminal(let t): t.machine
        case .machine(let id): id
        case .device: nil
        }
    }
}

extension Navigator {
    /// All of it that outlives the app.
    var place: Place {
        get { Place(wide: wide, tab: tab, paths: paths.filter { !$0.value.isEmpty }, root: root, pad: pad, side: side, instead: instead) }
        set {
            tab = newValue.tab
            paths = newValue.paths
            root = newValue.root
            pad = newValue.pad
            (side, instead) = (newValue.side, newValue.instead)
            // The window may come back with another width.
            let now = wide
            wide = newValue.wide
            turn(wide: now)
        }
    }

    /// As it was before anything was gone to.
    func erase() {
        (sheet, sheetAction, searching, query) = (nil, nil, false, "")
        (tab, paths, root, pad, side, instead) = (.agents, [:], nil, [], nil, false)
        terminals = [:]
        forgetReading()
    }

    /// Leaves what belongs to a machine that is no longer paired.
    func keep(machines: Set<String>) {
        func known(_ r: Route) -> Bool { r.machine.map(machines.contains) ?? true }
        for (t, p) in paths where !p.allSatisfy(known) { paths[t] = Array(p.prefix(while: known)) }
        if let r = root, !known(r) { (root, pad) = (nil, []) } else if !pad.allSatisfy(known) { pad = Array(pad.prefix(while: known)) }
    }
}
