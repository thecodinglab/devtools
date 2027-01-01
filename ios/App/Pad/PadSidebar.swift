import Store
import SwiftUI
import Transcript
import Wire

/// What the iPhone spreads over three tabs, below each other: the agents, the
/// projects and the machines with this device.
struct PadSidebar: View {
    @Environment(AppModel.self) private var app
    @Environment(Navigator.self) private var nav
    @State private var results = SearchResults()
    @FocusState private var typing: Bool
    @Environment(\.dynamicTypeSize) private var size

    private var big: Bool { size.isAccessibilitySize }

    var body: some View {
        @Bindable var nav = nav
        let list = AgentList(app), text = nav.query
        ScrollView {
            LazyVStack(alignment: .leading, spacing: 0) {
                if nav.searching {
                    TextField("Conversations and worktrees", text: $nav.query).focused($typing).textInputAutocapitalization(.never).autocorrectionDisabled()
                        .padding(.horizontal, 14).frame(minHeight: 40).background(Color.raised, in: .capsule).padding(.horizontal, 12).padding(.bottom, 8)
                        .onAppear { typing = true }
                        .onReceive(NotificationCenter.default.publisher(for: .find)) { if nav.isMeant(by: $0) { typing = true } }
                        .onKeyPress(.escape) { endSearch(); return .handled }
                    SearchFound(text: text, scope: .all, results: results)
                } else {
                    Text(list.title).headline(19).padding(.horizontal, 16).padding(.bottom, 4).accessibilityAddTraits(.isHeader)
                    if list.isEmpty { Text("No agent runs.").quiet().padding(.horizontal, 16) }
                    let (first, others) = list.aside
                    ForEach(first) { row($0) }
                    if !others.isEmpty {
                        if !first.isEmpty { title("Others") }
                        ForEach(others) { row($0) }
                    }
                    if !app.source.projects.isEmpty {
                        title("Projects")
                        ForEach(app.source.projects) { ProjectView(project: $0, aside: true) }
                    }
                    title("Machines")
                    ForEach(app.source.machines) { m in
                        place(.machine(m.id), machineSymbol(m.info?.os ?? "", m.name), m.name, state(m))
                    }
                    place(.device, "ipad", "This \(thisDevice)", "Notifications and key")
                }
            }
            .padding(.bottom, 24)
        }
        .searching(text, $results)
        .refreshable { await app.source.refreshProjects() }
        .toolbar {
            ToolbarItemGroup(placement: .primaryAction) {
                Button(nav.searching ? "End the Search" : "Search", systemImage: nav.searching ? "xmark" : "magnifyingglass") { if nav.searching { endSearch() } else { nav.searching = true } }
                Button("New Conversation", systemImage: "plus") { nav.sheet = .new(nil) }.disabled(app.offline)
            }
        }
        .toolbarTitleDisplayMode(.inline)
    }

    private func endSearch() {
        nav.searching = false
        nav.query = ""
    }

    private func title(_ t: String) -> some View {
        Text(t).font(.subheadline.weight(.semibold)).foregroundStyle(Color.muted).padding(.horizontal, 16).padding(.top, 20).padding(.bottom, 4).accessibilityAddTraits(.isHeader)
    }

    private func state(_ m: MachineRow) -> String {
        switch m.reach {
        case .online: m.server == nil ? "devtools is not running there" : "Connected"
        case .connecting: "Connecting"
        case .notReachable(let since): "Not reachable " + Times.since(since, app.now)
        case .needsYou(let e): Say.link(e)
        }
    }

    private func row(_ a: AgentRow) -> some View {
        Button { nav.go(a.route) } label: {
            LineRow(mark: a.mark, top: 8, bottom: 8) {
                VStack(alignment: .leading, spacing: 1) {
                    let time = Text(app.offline || a.stale ? Times.clock(a.since, app.now) : Times.ago(a.since, app.now)).quiet(.footnote)
                    HStack(alignment: .firstTextBaseline) {
                        Text(verbatim: a.project.isEmpty ? a.title : a.project).font(.body.weight(.semibold)).foregroundStyle(Color.ink).lineLimit(big ? 2 : 1)
                        Spacer(minLength: 4)
                        if !big { time }
                    }
                    Text(verbatim: a.title.isEmpty ? "New conversation" : a.title).quiet().lineLimit(big ? 3 : 1)
                    if big { time }
                }
            }
            .modifier(Chosen(on: nav.root == a.route))
        }
        .buttonStyle(.row)
        .contextMenu { NewWindow(route: a.route) }
        .accessibilityLabel(a.spoken(a.mark, app.now) + ". " + a.title)
        .accessibilityAddTraits(nav.root == a.route ? [.isButton, .isSelected] : .isButton)
    }

    private func place(_ r: Route, _ symbol: String, _ name: String, _ detail: String) -> some View {
        Button { nav.go(r) } label: {
            LineRow(top: 6, bottom: 6) {
                VStack(alignment: .leading, spacing: 0) {
                    Text(verbatim: name).font(.body.weight(.semibold)).foregroundStyle(Color.ink)
                    Text(verbatim: detail).quiet().lineLimit(2).multilineTextAlignment(.leading)
                }
            }
            .overlay(alignment: .leading) { Image(systemName: symbol).font(.body).frame(width: 24).padding(.leading, Gutter.x - 12).accessibilityHidden(true) }
            .modifier(Chosen(on: nav.root == r))
        }
        .buttonStyle(.row)
        .accessibilityElement(children: .combine)
    }
}

/// The row of the sidebar whose screen is shown.
struct Chosen: ViewModifier {
    var on: Bool
    /// How far it reaches out of its row; without it, it stays within.
    var out: CGFloat = -8
    func body(content: Content) -> some View {
        content.background { if on { RoundedRectangle(cornerRadius: 16).fill(Color.primary.opacity(0.1)).padding(.horizontal, -out) } }
    }
}

/// Opens a screen in a window of its own, where the device has windows.
struct NewWindow: View {
    var route: Route
    var body: some View {
        if Windows.several { Button("Open in New Window", systemImage: "macwindow.badge.plus") { Windows.shared.open(route) } }
    }
}
