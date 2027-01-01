import Store
import SwiftUI

/// One window: the content once the app was opened, tabs or a sidebar by its
/// width, and the sheets. Each window has a place of its own; the lock and
/// what is known of the machines are the same for all.
struct WindowRoot: View {
    @Environment(AppModel.self) private var app
    @State private var nav = Navigator()
    @Environment(\.horizontalSizeClass) private var width

    var body: some View {
        @Bindable var app = app
        Group {
            // Before the first Face ID there is nothing below the cover.
            if !app.lock.opened {
                Color.ground.ignoresSafeArea()
            } else if !app.unread.isEmpty {
                UnreadMachines()
            } else if app.source.machines.isEmpty || nav.pairing {
                PairingScreen(first: true)
            } else if nav.wide {
                PadRoot()
            } else {
                PhoneRoot()
            }
        }
        .environment(nav)
        .tint(.ink)
        .background(SceneReader { app.lock.attach($0); Windows.shared.came($0, nav, app) })
        .onChange(of: width, initial: true) {
            nav.turn(wide: width == .regular, at: app.place) { place, t in app.source.terminals(in: place).first { $0.session == t.session && $0.pane == t.pane } }
        }
        .onChange(of: app.wanted) { Windows.shared.follow(app) }
        .onChange(of: nav.place) { Windows.shared.moved(nav) }
        .onChange(of: app.lock.opened ? app.source.machines.map(\.id) : [], initial: true) { _, there in if !there.isEmpty { nav.keep(machines: Set(there)) } }
        .modifier(GlanceTaps(nav: nav))
        .sheet(item: $nav.sheet) { s in SheetView(route: s).environment(nav).environment(app).tint(.ink) }
        .alert(app.alert?.title ?? "", isPresented: Binding { app.alert != nil } set: { if !$0 { app.alert = nil } }, presenting: app.alert) { p in
            if let again = p.again { Button("Try Again", action: again) }
            Button("OK", role: .cancel) {}
        } message: { Text(verbatim: $0.text) }
        .focusedSceneValue(\.front, Front(app: app, nav: nav))
        #if DEBUG
            .task {
                await DemoStage.enter(app, nav)
                await DemoChecks.run(app, nav)
            }
        #endif
    }
}

/// The machines are kept and cannot be read. To pair again would be the
/// wrong way out, so it is not offered first.
struct UnreadMachines: View {
    @Environment(AppModel.self) private var app
    @State private var asked = false

    var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 14) {
                Text("Your machines could not be read").headline(26).accessibilityAddTraits(.isHeader)
                Text("The list of them is on this \(thisDevice). \(app.unread) Try again, or restart the \(thisDevice).")
                Button("Try Again") { app.readMachines() }.buttonStyle(.ink).padding(.top, 8)
                Button("Start Over") { asked = true }.buttonStyle(.bare)
            }
            .padding(24).padding(.top, 40).frame(maxWidth: 560).frame(maxWidth: .infinity)
        }
        .background(Color.ground)
        .confirmationDialog("Start with an empty list?", isPresented: $asked, titleVisibility: .visible) {
            Button("Start Over", role: .destructive) { app.startOver() }
        } message: { Text("Every machine has to be paired again.") }
    }
}

/// Finds the window scene a view is in.
struct SceneReader: UIViewRepresentable {
    var found: @MainActor (UIWindowScene) -> Void

    final class Probe: UIView {
        var found: (@MainActor (UIWindowScene) -> Void)?
        override func didMoveToWindow() {
            super.didMoveToWindow()
            if let s = window?.windowScene { found?(s) }
        }
    }
    func makeUIView(context: Context) -> Probe {
        let v = Probe()
        v.found = found
        v.isUserInteractionEnabled = false
        return v
    }
    func updateUIView(_: Probe, context: Context) {}
}

/// Three tabs, and search beside them.
struct PhoneRoot: View {
    @Environment(AppModel.self) private var app
    @Environment(Navigator.self) private var nav

    var body: some View {
        @Bindable var nav = nav
        let waits = app.source.agents.filter { $0.status == .needsYou && $0.parent.isEmpty && !$0.stale }.count
        TabView(selection: $nav.tab) {
            Tab(value: AppTab.agents) { stack(.agents) { AgentsScreen() } } label: { Label { Text("Agents") } icon: { Image("agents") } }
                .badge(waits)
            Tab(value: AppTab.projects) { stack(.projects) { ProjectsScreen() } } label: { Label { Text("Projects") } icon: { Image("projects") } }
            Tab(value: AppTab.machines) { stack(.machines) { MachinesScreen() } } label: { Label { Text("Machines") } icon: { Image("machines") } }
            Tab(value: AppTab.search, role: .search) { stack(.search) { SearchScreen() } }
        }
        .tabViewSearchActivation(.searchTabSelection)
    }

    private func stack(_ t: AppTab, @ViewBuilder _ root: () -> some View) -> some View {
        NavigationStack(path: nav.path(t)) {
            root().navigationDestination(for: Route.self) { RouteView(route: $0) }
        }
    }
}

struct RouteView: View {
    var route: Route
    var body: some View {
        switch route {
        case .conversation(let ref): ConversationScreen(ref: ref).id(ref)
        case .plain(let id): PlainAgentScreen(id: id)
        case .changes(let place, let from): ChangesScreen(place: place, from: from)
        case .worktree(let place): WorktreeScreen(place: place)
        case .terminal(let t): TerminalScreen(terminal: t)
        case .agent(let ref, let item, let sub): AgentTranscriptScreen(ref: ref, item: item, sub: sub)
        case .machine(let id): MachineScreen(id: id)
        case .device: DeviceScreen()
        }
    }
}

struct SheetView: View {
    var route: SheetRoute
    var body: some View {
        switch route {
        case .new(let place): NewConversationSheet(place: place)
        case .merge(let place, let from): MergeSheet(place: place, from: from)
        case .pair: PairingScreen(first: false)
        case .model(let ref): ModelSheet(ref: ref)
        case .rewind(let ref): RewindSheet(ref: ref)
        }
    }
}
