import Store
import SwiftUI
import Transcript
import Wire

/// A conversation: what was said and done, what it asks, and the field to
/// write in.
struct ConversationScreen: View {
    var ref: ConversationRef
    @Environment(\.dynamicTypeSize) private var size
    @Environment(AppModel.self) private var app
    @Environment(Navigator.self) private var nav

    @State private var model: (any ConversationModel)?
    /// Items that were cut and have been read whole.
    @State private var whole: [String: Item] = [:]
    @State private var asked: Asked?
    @State private var words = ""
    @State private var photo: PhotoShown?
    @State private var link: URL?
    @State private var dictation = Dictation()
    /// Where one reads, also after the panel was in the way or the window
    /// has got another width.
    @State private var place: TranscriptPlace?

    enum Asked: Identifiable, Hashable {
        case decline, rename, switchTo(HarnessName), rewind(String), forkPlain
        var id: Self { self }
    }

    var body: some View {
        Group {
            if let model { content(model) } else { Color.ground.ignoresSafeArea() }
        }
        .onAppear {
            if let place { nav.reading[ref] = place } else { place = nav.startReading(ref) }
            if model == nil { model = app.source.conversation(ref) }
            model?.open()
        }
        .onDisappear {
            model?.close()
            dictation.stop()
            if let place { nav.left(ref, place) }
        }
    }

    @ViewBuilder private func content(_ m: any ConversationModel) -> some View {
        let state = m.state
        let row = app.row(ref)
        Group {
            // Where both do not fit, the panel takes the place of the
            // conversation, and the same button brings it back.
            if nav.wide, !nav.sideFits, let side = nav.sideShown { SidePanel(side: side, ref: ref) } else if let place {
                TranscriptView(content: transcript(m), actions: actions(m), place: place) {
                    ConversationFooter(ref: ref, model: m, asked: asking(m))
                        .environment(app).environment(nav).tint(.ink)
                }
                .accessibilityElement(children: .contain).accessibilitySortPriority(1)
                .safeAreaBar(edge: .bottom) { ComposerBar(ref: ref, model: m, dictation: dictation).frame(maxWidth: Gutter.text + Gutter.measure + Gutter.trailing).frame(maxWidth: .infinity, alignment: .leading) }
            }
        }
        .toolbarRole(nav.wide ? .editor : .automatic)
        .background(Color.ground)
        // The title stays small, and could not be read over text this large.
        .toolbarBackground(Color.ground, for: .navigationBar)
        .toolbarBackgroundVisibility(size.isAccessibilitySize ? .visible : .automatic, for: .navigationBar)
        .navigationTitle(title(state, row))
        .subtitle(subtitle(m, row))
        .toolbarTitleDisplayMode(.inline)
        .toolbar { toolbar(m) }
        .toolbarVisibility(.hidden, for: .tabBar)
        .alert(alertTitle, isPresented: Binding { asked != nil } set: { if !$0 { asked = nil } }, presenting: asked) { a in alertButtons(a, m) } message: { Text(alertText($0, m)) }
        #if DEBUG
            .task { if let a = DemoStage.asked { try? await Task.sleep(for: .milliseconds(600)); ask(a, m) } }
        #endif
        .modifier(AskedLink(link: $link))
        .saysWhy(of: dictation)
        .fullScreenCover(item: $photo) { PhotoView(photo: $0) }
        .focusedSceneValue(\.commands, asked == nil && photo == nil && link == nil ? Commands(app: app, nav: nav, ref: ref, model: m) { ask($0, m) } : nil)
    }

    /// Asks, with what the field of the question begins with: a title is
    /// mostly changed, not written anew.
    private func ask(_ a: Asked?, _ m: any ConversationModel) {
        words = a == .rename ? m.state.title.isEmpty ? app.row(ref)?.title ?? "" : m.state.title : ""
        asked = a
    }
    private func asking(_ m: any ConversationModel) -> Binding<Asked?> { Binding { asked } set: { ask($0, m) } }

    private func title(_ s: ConversationState, _ row: AgentRow?) -> String {
        s.title.isEmpty ? row?.title.isEmpty == false ? row!.title : "New conversation" : s.title
    }

    private func subtitle(_ m: any ConversationModel, _ row: AgentRow?) -> String {
        let machine = app.name(ref.machine)
        switch m.connection {
        case .connecting: return "Connecting to \(machine)"
        case .offline: return "Reconnecting to \(machine)"
        case .live, .ended:
            let project = row?.project ?? app.place(ref).flatMap(app.worktree)?.0.name ?? ""
            let place = project.isEmpty ? "on \(machine)" : "\(project) on \(machine)"
            return nav.wide ? place + ", " + Words.harness(m.state.harness) : place
        }
    }

    private func transcript(_ m: any ConversationModel) -> TranscriptContent {
        let s = m.state
        var items = m.older + s.items
        if !whole.isEmpty { items = items.map { whole[$0.id] ?? $0 } }
        return TranscriptContent(
            items: items, omitted: max(0, s.omitted - m.older.count), segments: s.segments, cut: m.cut.subtracting(whole.keys), requests: s.requests,
            turn: s.turn, hasOlder: m.hasOlder, now: items.contains { $0.type == .subagent && $0.state == .running } ? app.now : nil)
    }

    private func actions(_ m: any ConversationModel) -> TranscriptActions {
        TranscriptActions(
            loadOlder: { try await m.loadOlder() },
            showWhole: { id in Task { await app.trying("The rest could not be read") { whole[id] = try await m.whole(id) } } },
            openAgent: { nav.go(.agent(ref, item: $0, sub: "")) },
            openFile: { _, _ in openChanges() },
            openLink: { link = $0 },
            image: { [app, ref] item, i in try await app.image(ref, item, i) },
            openImage: { photo = PhotoShown(data: $0) },
            rewind: { ask(.rewind($0), m) },
            fork: { item in Task { await fork(m, item) } })
    }

    private func side(_ s: Navigator.Side) -> Binding<Bool> { Binding { nav.sideShown == s } set: { nav.show(side: $0 ? s : nil) } }

    private func openChanges() {
        guard let place = app.place(ref) else { return }
        if nav.wide { nav.show(side: .changes) } else { nav.go(.changes(place, from: ref)) }
    }

    private func fork(_ m: any ConversationModel, _ item: String) async {
        await app.trying("The conversation was not forked") { nav.go(.conversation(try await m.fork(before: item))) }
    }

    // The bar above.

    @ToolbarContentBuilder private func toolbar(_ m: any ConversationModel) -> some ToolbarContent {
        if m.state.status == .working {
            ToolbarItem(placement: .primaryAction) { StopButton(model: m) }
            ToolbarSpacer(.fixed, placement: .primaryAction)
        }
        ToolbarItemGroup(placement: .primaryAction) {
            if nav.wide {
                Toggle(isOn: side(.changes)) { Label { Text("Changes") } icon: { Image("changes") } }.disabled(!app.can(ref.machine, WorktreeDiff.type))
                Toggle(isOn: side(.terminal)) { Label("Terminal", systemImage: "terminal") }
            } else {
                Button { openChanges() } label: { Label { Text("Changes") } icon: { Image("changes") } }
                    .disabled(!app.can(ref.machine, WorktreeDiff.type) || app.place(ref) == nil)
            }
            ConversationMenu(ref: ref, model: m, asked: asking(m)) { Task { await fork(m, "") } }
        }
    }

    // The questions before what cannot be undone.

    private var alertTitle: String {
        switch asked {
        case .decline: "Decline to answer?"
        case .rename: "Rename"
        case .switchTo(let h): "Switch to \(Words.harness(h))?"
        case .rewind: "Go back to before this message?"
        default: ""
        }
    }

    private func alertText(_ a: Asked, _ m: any ConversationModel) -> String {
        let s = m.state
        return switch a {
        case .decline:
            app.form(ref, s.requests.first ?? OpenRequest()).wrappedValue.takesReason
                ? "\(Words.harness(s.harness)) goes on without an answer. You can say why." : "\(Words.harness(s.harness)) goes on without an answer."
        case .switchTo: "It gets the messages and what the steps did. A turn that runs is stopped."
        case .rewind: "This message and what came after it leave the conversation. Files stay as they are now."
        case .rename, .forkPlain: ""
        }
    }

    @ViewBuilder private func alertButtons(_ a: Asked, _ m: any ConversationModel) -> some View {
        switch a {
        case .decline:
            if let r = m.state.requests.first {
                let form = app.form(ref, r).wrappedValue
                if form.takesReason { TextField("Reason", text: $words) }
                Button("Decline", role: .destructive) { if let answer = form.decline(words) { app.send(answer, to: ref, r) }; words = "" }
            }
        case .rename:
            TextField("Title", text: $words)
            Button("Rename") { let t = words.trimmingCharacters(in: .whitespacesAndNewlines); words = ""; Task { await app.trying("The title was not changed") { try await m.rename(t) } } }
                .disabled(words.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
        case .switchTo(let h):
            Button("Switch") { Task { await app.switchHarness(ref, m, to: h) } }
        case .rewind(let item):
            Button("Go Back", role: .destructive) { Task { await app.trying("The conversation was not changed") { try await m.rewind(to: item) } } }
        case .forkPlain: EmptyView()
        }
        Button("Cancel", role: .cancel) { words = "" }
    }
}

extension AppModel {
    func image(_ ref: ConversationRef, _ item: String, _ i: Int) async throws -> Data { try await source.conversation(ref).image(item, i) }

    /// Does it, and says when it failed.
    func trying(_ failed: String, _ body: () async throws -> Void) async {
        do { try await body() } catch { report(failed, error) }
    }

    /// One whose agent has ended is started first, since the host of the
    /// conversation is what switches.
    func switchHarness(_ ref: ConversationRef, _ m: any ConversationModel, to h: HarnessName) async {
        await trying("The conversation did not switch") {
            if m.connection == .ended {
                _ = try await source.start(NewConversation(id: ref.conversation, machine: ref.machine, cwd: row(ref)?.cwd ?? m.state.session.cwd, harness: harness(ref)))
                for _ in 0..<40 where m.connection != .live { try await Task.sleep(for: .milliseconds(250)) }
            }
            try await m.switchHarness(h, model: "")
        }
    }
}

extension HarnessName {
    var other: HarnessName { self == .codex ? .claude : .codex }
}

/// A link of a transcript is foreign: its address is shown before it opens.
struct AskedLink: ViewModifier {
    @Binding var link: URL?
    func body(content: Content) -> some View {
        content.alert("Open this link?", isPresented: Binding { link != nil } set: { if !$0 { link = nil } }, presenting: link) { u in
            Button("Open") { UIApplication.shared.open(u) }
            Button("Copy") { UIPasteboard.general.url = u }
            Button("Cancel", role: .cancel) {}
        } message: { Text(verbatim: String($0.absoluteString.prefix(400))) }
    }
}

/// Stop, and until the machine confirms it a spinner in its place.
struct StopButton: View {
    var model: any ConversationModel

    var body: some View {
        Button { Task { await model.stop() } } label: {
            if model.stopping { ProgressView() } else { Label("Stop", systemImage: "stop.fill") }
        }
        .disabled(model.stopping || model.connection != .live)
        .accessibilityLabel(model.stopping ? "Stopping" : "Stop")
        .sensoryFeedback(.impact, trigger: model.stopping) { $1 }
    }
}

/// All that is done with a conversation and not every day.
struct ConversationMenu: View {
    var ref: ConversationRef
    var model: any ConversationModel
    @Binding var asked: ConversationScreen.Asked?
    var fork: () -> Void
    @Environment(AppModel.self) private var app
    @Environment(Navigator.self) private var nav

    var body: some View {
        let s = model.state, live = model.connection == .live
        Menu {
            if let r = s.requests.first, app.form(ref, r).wrappedValue.canDecline {
                Section { Button("Decline to Answer…", systemImage: "xmark") { asked = .decline } }.disabled(!live)
            }
            Section {
                Toggle(isOn: Binding { model.followed } set: { model.followed = $0 }) { Label("Follow", systemImage: "bell") }
                Button("Rename…", systemImage: "pencil") { asked = .rename }.disabled(!live)
                Button("Switch to \(Words.harness(s.harness.other))…", systemImage: "arrow.turn.up.right") { asked = .switchTo(s.harness.other) }.disabled(!live)
                Button { nav.sheet = .model(ref) } label: {
                    Label { Text("Model"); Text(verbatim: s.session.model) } icon: { Image(systemName: "bolt") }
                }
                .disabled(!live)
            }
            Section {
                Button { Task { await app.trying("The conversation was not compacted") { try await model.compact() } } } label: {
                    Label { Text("Compact"); if let full { Text(full) } } icon: { Image(systemName: "arrow.down.and.line.horizontal.and.arrow.up") }
                }
                .disabled(!live)
                Button("Go Back to a Message…", systemImage: "arrow.counterclockwise") { nav.sheet = .rewind(ref) }.disabled(!live)
                Button(action: fork) { Label { Text("Fork") } icon: { Image("branch") } }.disabled(!live)
            }
            if let row = app.row(ref), !row.pane.isEmpty, !row.stale {
                Section { Button("Show Its Terminal", systemImage: "terminal") { nav.go(.terminal(TerminalRef(machine: ref.machine, session: row.session, pane: row.pane))) } }
            }
        } label: { Label("More", systemImage: "ellipsis") }
    }

    private var full: String? {
        guard let u = model.state.usage, u.context_max > 0 else { return nil }
        return "\(min(100, Int(Double(u.context_used) / Double(u.context_max) * 100)))% full"
    }
}

/// A photo on its own.
struct PhotoShown: Identifiable {
    let id = UUID()
    var data: Data
}

struct PhotoView: View {
    var photo: PhotoShown
    @Environment(\.dismiss) private var dismiss
    @State private var zoom: CGFloat = 1
    @GestureState private var pinch: CGFloat = 1

    var body: some View {
        NavigationStack {
            Group {
                if let i = UIImage(data: photo.data) {
                    ScrollView([.horizontal, .vertical]) {
                        Image(uiImage: i).resizable().scaledToFit().containerRelativeFrame([.horizontal, .vertical]) { l, _ in l * zoom * pinch }
                    }
                    .gesture(MagnifyGesture().updating($pinch) { v, s, _ in s = v.magnification }.onEnded { zoom = min(max(zoom * $0.magnification, 1), 6) })
                    .onTapGesture(count: 2) { zoom = zoom > 1 ? 1 : 2.5 }
                    .accessibilityLabel("Photo")
                } else {
                    Text("This photo cannot be shown.").quiet()
                }
            }
            .frame(maxWidth: .infinity, maxHeight: .infinity)
            .background(Color.ground)
            .toolbar { ToolbarItem(placement: .cancellationAction) { Button("Close", systemImage: "xmark") { dismiss() } } }
        }
        .tint(.ink)
    }
}
