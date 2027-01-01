import Store
import SwiftUI
import Transcript
import Wire

/// Everything that happens in one worktree: its changes, its merge, the
/// conversations and the terminals.
struct WorktreeScreen: View {
    var place: WorktreeRef
    @Environment(AppModel.self) private var app
    @Environment(Navigator.self) private var nav

    @State private var found: [SearchResults.Found] = []

    var body: some View {
        let known = app.worktree(place), project = known?.0.name ?? "", tree = known?.1
        let name = tree?.name ?? place.path.split(separator: "/").last.map(String.init) ?? place.path
        let machine = app.name(place.machine), online = app.isOnline(place.machine)
        let reviews = app.can(place.machine, WorktreeDiff.type), merges = app.can(place.machine, WorktreeMerge.type)
        let agents = app.agents(in: place)
        let terminals = app.source.terminals(in: place)
        List {
            if !reviews || !merges {
                Section {
                    CellRow(symbol: "arrow.clockwise", title: "\(machine) needs a newer devtools", detail: "Reading and answering work. Update devtools on \(machine) to see changes and to merge.", strong: true)
                }
            }
            Section {
                Go(enabled: reviews && online) { nav.go(.changes(place, from: nil)) } label: {
                    CellRow(icon: .changes, title: "Changes", detail: reviews ? summary : "After the update of \(machine)", trailing: counts)
                }
                Go(enabled: merges && online) { nav.sheet = .merge(place, from: agents.compactMap(\.conversation).first) } label: {
                    CellRow(icon: .branch, title: "Merge into main", detail: merges ? tree?.git.map(ahead) ?? "" : "After the update of \(machine)")
                }
            }
            Section {
                ForEach(agents) { a in
                    Go { nav.go(a.route) } label: {
                        CellRow(mark: a.mark, title: a.title.isEmpty ? "New conversation" : a.title, detail: said(a), trailing: Times.ago(a.since, app.now))
                    }
                }
                Go(enabled: online, leads: false) { nav.sheet = .new(place) } label: { CellRow(symbol: "plus", title: "New conversation") }
            } header: { Head("Conversations") }
            if !terminals.isEmpty {
                Section {
                    ForEach(terminals) { t in
                        Go { nav.go(.terminal(TerminalRef(machine: t.machine, session: t.session, pane: t.pane))) } label: {
                            CellRow(symbol: "terminal", title: t.name.isEmpty ? "Terminal" : t.name, detail: t.title, mono: true)
                        }
                    }
                } header: { Head("Terminals") }
            }
        }
        .grouped()
        .navigationTitle(name)
        .subtitle(project.isEmpty ? machine : "\(project) on \(machine)")
        .toolbarTitleDisplayMode(.inline)
        .toolbar {
            ToolbarItem(placement: .primaryAction) {
                Menu("More", systemImage: "ellipsis") {
                    if let b = tree?.git?.branch, !b.isEmpty { Button("Copy the Branch", systemImage: "arrow.triangle.branch") { UIPasteboard.general.string = b } }
                    Button("Copy the Path", systemImage: "doc.on.doc") { UIPasteboard.general.string = place.path }
                }
            }
        }
        .task(id: online) {
            guard online, reviews else { return }
            total = try? await app.source.diff(place, base: .main, file: "")
        }
    }

    @State private var total: WorktreeDiff.Reply?

    private var summary: String {
        guard let t = total else { return "" }
        let n = t.files.count + t.omitted
        return n == 0 ? "None against main" : "\(Words.count(n, "file")) against \(t.base.ref.isEmpty ? "main" : t.base.ref)"
    }
    private var counts: String { total.map { $0.files.isEmpty ? "" : "+\($0.additions) −\($0.deletions)" } ?? "" }

    private func ahead(_ g: GitStatus) -> String {
        if g.ahead == 0, g.behind == 0 { return g.changes > 0 ? "\(Words.count(g.changes, "changed file")), not committed" : "" }
        return g.ahead == 0 ? "\(Words.count(g.behind, "commit")) behind" : "\(Words.count(g.ahead, "commit")) ahead" + (g.behind > 0 ? ", \(g.behind) behind" : "")
    }

    private func said(_ a: AgentRow) -> String {
        guard a.conversation != nil else { return a.mark.word + ", in a terminal" }
        return a.harness.map { a.mark.word + ", " + Words.harness($0) } ?? a.mark.word
    }
}

/// A row of a grouped list that leads somewhere.
struct Go<Label: View>: View {
    var enabled = true
    var leads = true
    var action: () -> Void
    @ViewBuilder var label: Label

    var body: some View {
        Button(action: action) {
            HStack(spacing: 10) {
                label
                if leads, enabled { Image(systemName: "chevron.right").font(.footnote.weight(.semibold)).foregroundStyle(Color.chevron).accessibilityHidden(true) }
            }
            .contentShape(.rect)
        }
        .disabled(!enabled)
    }
}

/// What stands in a row: an icon or a mark, a title with a line below it, and
/// a short word at the end.
struct CellRow: View {
    var icon: Icon.Name?
    var symbol: String?
    var mark: Mark?
    var title: String
    var detail = ""
    var trailing = ""
    var mono = false
    var strong = false
    @Environment(\.isEnabled) private var enabled
    @Environment(\.dynamicTypeSize) private var size
    @ScaledMetric(relativeTo: .body) private var side: CGFloat = 26

    var body: some View {
        HStack(spacing: 14) {
            Group {
                if let icon { Icon(icon) } else if let symbol { Image(systemName: symbol).symbolRenderingMode(.monochrome).font(.body.weight(.medium)) } else if let mark { MarkView(mark: mark) }
            }
            .foregroundStyle(enabled ? Color.ink : .muted)
            .frame(width: side)
            .frame(maxHeight: strong ? .infinity : nil, alignment: .top)
            .accessibilityHidden(true)
            VStack(alignment: .leading, spacing: 1) {
                Text(verbatim: title).font(strong ? .subheadline.weight(.semibold) : .body).foregroundStyle(enabled ? Color.ink : .muted)
                if !detail.isEmpty { if mono { Text(verbatim: detail).mono().foregroundStyle(Color.muted).lineLimit(2) } else { Text(verbatim: detail).quiet() } }
                if size.stacks, !trailing.isEmpty { Text(verbatim: trailing).quiet() }
            }
            .multilineTextAlignment(.leading)
            .frame(maxWidth: .infinity, alignment: .leading)
            if !size.stacks, !trailing.isEmpty { Text(verbatim: trailing).quiet().monospacedDigit().fixedSize() }
        }
        .padding(.vertical, 2)
        .accessibilityElement(children: .combine)
    }
}

/// The head of a section of a grouped list, in the greys of the design, which
/// can be read.
struct Head: View {
    var text: String
    init(_ t: String) { text = t }
    var body: some View { Text(verbatim: text).font(.subheadline.weight(.semibold)).foregroundStyle(Color.muted) }
}

/// What is said below a section, in the same greys.
struct Foot: View {
    var text: String
    init(_ t: String) { text = t }
    var body: some View { Text(verbatim: text).foregroundStyle(Color.muted) }
}

extension View {
    /// The grouped lists of the app, in its colours.
    func grouped() -> some View {
        listStyle(.insetGrouped).scrollContentBackground(.hidden).background(Color.grouped).contentMargins(.top, 8, for: .scrollContent)
    }
}
