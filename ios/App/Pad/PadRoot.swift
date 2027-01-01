import Store
import SwiftUI
import Transcript
import Wire

/// A wide window: one sidebar with all that the iPhone spreads over its tabs,
/// the screen chosen there, and beside a conversation its changes or a
/// terminal, as wide as the user makes it.
struct PadRoot: View {
    @Environment(AppModel.self) private var app
    @Environment(Navigator.self) private var nav
    @State private var columns = NavigationSplitViewVisibility.all
    @State private var width: CGFloat = 0
    /// The window had no room for the sidebar, and it comes back with it.
    @State private var squeezed = false
    @State private var resized = Date.distantPast

    /// What the sidebar takes, and what the other two need at the least. With
    /// less for the conversation beside the sidebar, SwiftUI lays the sidebar
    /// over it.
    private enum Room { static let sidebar: CGFloat = 322, talk: CGFloat = 450, talkAlone: CGFloat = 380, side: CGFloat = 340 }

    var body: some View {
        @Bindable var nav = nav
        NavigationSplitView(columnVisibility: $columns) {
            PadSidebar().navigationSplitViewColumnWidth(min: 280, ideal: Room.sidebar, max: 400)
        } detail: {
            NavigationStack(path: $nav.pad) {
                Group { if let r = nav.root { RouteView(route: r) } else { Nothing() } }
                    .navigationDestination(for: Route.self) { RouteView(route: $0) }
            }
        }
        .navigationSplitViewStyle(.balanced)
        // Around the whole, so that each column has the buttons of its own
        // above it.
        .inspector(isPresented: beside) {
            // It is alive also while it is not presented, and a machine shows
            // one terminal at a time.
            if nav.sideFits, let side = nav.side, let ref = nav.conversation {
                SidePanel(side: side, ref: ref).inspectorColumnWidth(min: Room.side, ideal: max(Room.side, min((width - used) / 2, width - used - talk)), max: max(Room.side, width - used - talk))
            }
        }
        .background(Color.ground)
        .onGeometryChange(for: CGFloat.self) { $0.size.width } action: {
            (width, resized) = ($0, .now)
            fit()
        }
        // Once the window is let go of: SwiftUI decides anew at every step.
        .task(id: width) {
            try? await Task.sleep(for: .milliseconds(600))
            if !Task.isCancelled, squeezed, width >= Room.sidebar + Room.talk + Room.side { withAnimation(UIAccessibility.isReduceMotionEnabled ? nil : .default) { columns = .all } }
        }
        .onChange(of: columns) {
            // The user does not press the button while dragging the window.
            squeezed = columns == .detailOnly && resized.timeIntervalSinceNow > -0.7
            fit()
        }
        // The first agent, until the user chooses.
        .onChange(of: AgentList(app).sections.first?.rows.first?.route, initial: true) { _, first in if nav.root == nil { nav.root = first } }
    }

    private var used: CGFloat { columns == .detailOnly ? 0 : Room.sidebar }
    private var talk: CGFloat { columns == .detailOnly ? Room.talkAlone : Room.talk }
    private func fit() { nav.sideFits = width - used >= talk + Room.side }

    private var beside: Binding<Bool> {
        Binding { nav.sideFits && nav.side != nil && nav.conversation != nil } set: {
            // Only what the user does closes it: it also goes when the
            // window has no room for it, and comes back with the room. SwiftUI
            // says so before the window tells its new width.
            guard !$0, nav.sideFits, let ref = nav.conversation else { return }
            let was = (nav.side, width)
            Task {
                try? await Task.sleep(for: .milliseconds(400))
                if nav.wide, nav.sideFits, nav.conversation == ref, (nav.side, width) == was { nav.side = nil }
            }
        }
    }

    private struct Nothing: View {
        var body: some View {
            Text("Choose an agent or a worktree.").quiet(.body).frame(maxWidth: .infinity, maxHeight: .infinity).background(Color.ground)
        }
    }
}

/// What is beside a conversation, or in its place when the window is not
/// wide enough for both.
struct SidePanel: View {
    var side: Navigator.Side
    var ref: ConversationRef
    @Environment(AppModel.self) private var app

    var body: some View {
        if let place = app.place(ref) {
            switch side {
            case .changes: ChangesScreen(place: place, from: ref, aside: true).id(place)
            case .terminal: SideTerminal(ref: ref, place: place)
            }
        } else {
            Text("Where this conversation works is not known yet.").quiet(.body).padding(24).frame(maxWidth: .infinity, maxHeight: .infinity)
        }
    }
}

/// The label of a menu that floats above the content.
struct Capsuled: View {
    var text: String
    var body: some View {
        HStack(spacing: 6) {
            Text(verbatim: text).lineLimit(1).fixedSize(horizontal: text.count < 16, vertical: false)
            Image(systemName: "chevron.down").imageScale(.small).foregroundStyle(Color.muted)
        }
        .foregroundStyle(Color.ink).padding(.horizontal, 16).frame(minHeight: 44).glassEffect(.regular.interactive(), in: .capsule)
    }
}
