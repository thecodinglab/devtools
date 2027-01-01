import Store
import SwiftUI
import Terminal
import Transcript
import Wire

/// A terminal of a machine. It is watched as it is at the desk, where
/// nothing moves; the user can take its size for a while, and type into it
/// after Face ID. `TerminalSession` holds the rules; this shows them.
struct TerminalScreen: View {
    var terminal: TerminalRef
    /// Beside a conversation of a wide window, with a menu of the others.
    var aside: TerminalChoice?
    @Environment(AppModel.self) private var app
    @Environment(Navigator.self) private var nav
    @Environment(\.scenePhase) private var scene
    @Environment(\.verticalSizeClass) private var height
    @State private var session: TerminalSession?
    /// The keyboard on the glass is up. One of keys has its own escape and
    /// arrows and needs no row of them.
    @State private var glassKeys = false
    @State private var last: PaneRow?
    @State private var copies = 0
    @State private var showsCopied = false

    private var known: PaneKnown { app.source.pane(terminal.pane, on: terminal.machine) }
    private var isSeen: Bool { scene != .background && app.lock.state == .open }

    var body: some View {
        ZStack {
            Color.ground.ignoresSafeArea()
            if let session { content(session) }
        }
        .modifier(Titled(on: aside == nil, title: name, subtitle: place))
        .toolbar { if aside == nil, let session { ToolbarItem(placement: .primaryAction) { Menu("More", systemImage: "ellipsis") { more(session) } } } }
        .onAppear { if session == nil { session = make() } }
        // It ends when the screen goes, the window leaves or the app locks,
        // and with it the size it took and the leave to type.
        .task(id: Watching(session: session != nil, seen: isSeen)) { if isSeen { await session?.run() } }
        .onChange(of: known, initial: true) { _, new in
            if case .here(let p) = new { last = p }
            guard let session else { return }
            switch new {
            case .gone: session.close()
            // It was started or opened, at the desk or by an agent.
            case .here(let p): if session.phase == .over(.closed), p.isStarted { session.again() }
            case .unknown: break
            }
        }
        .onChange(of: app.machine(terminal.machine)?.showsTerminals) { _, on in
            guard on == true, let session else { return }
            switch session.phase {
            case .lost, .over(.unsupported): session.again()
            default: break
            }
        }
        .onReceive(NotificationCenter.default.publisher(for: UIResponder.keyboardWillChangeFrameNotification)) { n in
            guard let frame = n.userInfo?[UIResponder.keyboardFrameEndUserInfoKey] as? CGRect else { return }
            glassKeys = frame.height > 120 && frame.minY < (n.object as? UIScreen)?.bounds.height ?? .infinity
        }
        #if DEBUG
            .task(id: session != nil) { if let session { await DemoTerminal.enter(session, aside: aside != nil) } }
        #endif
        .sensoryFeedback(.success, trigger: copies)
        .task(id: copies) {
            guard copies > 0 else { return }
            showsCopied = true
            AccessibilityNotification.Announcement("Copied from \(name)").post()
            try? await Task.sleep(for: .seconds(2))
            if !Task.isCancelled { showsCopied = false }
        }
    }

    private struct Watching: Hashable { var session, seen: Bool }

    private func make() -> TerminalSession {
        let source = app.source, t = terminal
        let s = TerminalSession(machine: t.machine) {
            var session = t.session
            // Who offers the terminal of a new conversation knows its pane.
            if session.isEmpty, case .here(let p) = source.pane(t.pane, on: t.machine) { session = p.terminal.session }
            guard !session.isEmpty else { throw LinkError.notSent }
            return try await source.watch(machine: t.machine, session: session, pane: t.pane)
        }
        s.tapped = { [weak s] in if let s, s.mayType { type(s) } }
        s.copied = { data in
            guard let text = String(data: data, encoding: .utf8), !text.isEmpty else { return }
            UIPasteboard.general.string = text
            copies += 1
        }
        return s
    }

    // What it is.

    /// As it was last known: a closed one keeps its name.
    private var row: PaneRow? { if case .here(let p) = known { p } else { last } }
    private var name: String { aside?.name ?? row.map { $0.terminal.name.isEmpty ? "Terminal" : $0.terminal.name } ?? "Terminal" }
    private var place: String {
        let machine = app.name(terminal.machine)
        guard let cwd = row?.terminal.cwd, !cwd.isEmpty else { return "on \(machine)" }
        return "\(app.tree(terminal.machine, cwd)?.name ?? String(cwd.split(separator: "/").last ?? "/")) on \(machine)"
    }

    // How it is laid out.

    private func content(_ s: TerminalSession) -> some View {
        let note = TerminalNote(s, row: row, machine: app.machine(terminal.machine), name: app.name(terminal.machine), app.now)
        let low = height == .compact
        return Group {
            if s.model.size == nil, note.isEnd {
                TerminalMessage(note: note) { act($0, s) }
            } else {
                VStack(spacing: 0) {
                    if let aside { TerminalBar(choice: aside, note: note, session: s, glassKeys: glassKeys, act: { act($0, s) }) { more(s) } }
                    if aside == nil ? !(low && note.isPlain) : note.short.isEmpty { TerminalCard(note: note, low: low) { act($0, s) } }
                    if aside == nil, !s.fits { Divider() }
                    screen(s, note)
                    if s.model.isTyping, glassKeys {
                        TerminalKeyRow(model: s.model).padding(.horizontal, 8).padding(.vertical, 6)
                    } else if !s.model.isTyping || aside == nil {
                        if aside == nil, !s.fits { Divider() }
                        TerminalFoot(session: s, low: low, canType: s.phase == .live && row?.exit == nil, type: { type(s) })
                    }
                }
            }
        }
        .modifier(LinkQuestion(model: s.model))
        // The menu Terminal of an iPad (App/Commands).
        .focusedSceneValue(\.terminal, s.model.link == nil ? TerminalCommands(session: s, canType: s.phase == .live && row?.exit == nil, choice: aside) { type(s) } : nil)
    }

    private func screen(_ s: TerminalSession, _ note: TerminalNote) -> some View {
        HStack(spacing: 0) {
            // Where the keys go, when there is more than one place.
            if aside != nil { Rectangle().fill(s.model.isTyping ? Color.ink : .clear).frame(width: 3).accessibilityHidden(true) }
            TerminalView(session: s)
                .padding(.horizontal, 10)
                .opacity(note.isEnd || s.phase != .live ? 0.5 : 1)
        }
        .overlay(alignment: .bottomTrailing) {
            if !s.model.follows {
                Button("Go to the End", systemImage: "arrow.down") { s.model.showEnd() }
                    .labelStyle(.iconOnly).font(.body.weight(.semibold)).foregroundStyle(Color.ink).frame(width: 44, height: 44).glyph()
                    .glassEffect(.regular.interactive(), in: .circle)
                    .padding(12)
            }
        }
        .overlay(alignment: .top) {
            if showsCopied { Text("Copied").font(.subheadline.weight(.semibold)).padding(.horizontal, 16).padding(.vertical, 8).glassEffect(.regular, in: .capsule).padding(8).accessibilityHidden(true) }
        }
        .frame(maxHeight: .infinity)
    }

    // What can be done.

    private func act(_ a: TerminalNote.Act, _ s: TerminalSession) {
        switch a {
        case .giveBack: s.fit(false)
        case .fitAgain: s.fitAgain()
        case .again, .here: s.again()
        }
    }

    private func type(_ s: TerminalSession) {
        Task { await s.type { await app.lock.confirm("Type into \(name) on \(app.name(terminal.machine))") } }
    }

    @ViewBuilder private func more(_ s: TerminalSession) -> some View {
        let live = s.phase == .live
        Section {
            if s.fits {
                Button("Give Back the Size", systemImage: "arrow.up.left.and.arrow.down.right") { s.fit(false) }
            } else {
                Button("Fit to \(thisDevice)", systemImage: "arrow.down.right.and.arrow.up.left") { s.fit(true) }.disabled(!live)
            }
            Button("Show Text at Its Size", systemImage: "textformat.size") { s.model.showText() }.disabled(s.model.size == nil)
        }
        Section {
            Button("Copy What You See", systemImage: "doc.on.doc") { UIPasteboard.general.string = s.model.visibleText }.disabled(s.model.size == nil)
            // What a program copies goes to the desk's clipboard, and to
            // this one only when the user says so.
            Toggle("Take What Programs Copy", systemImage: "clipboard", isOn: Binding { s.takesClipboard } set: { s.takesClipboard = $0 })
        }
        if aside == nil, let cwd = row?.terminal.cwd, let tree = app.tree(terminal.machine, cwd) {
            Section { Button { nav.go(.worktree(WorktreeRef(machine: terminal.machine, path: tree.path))) } label: { Label { Text("Show Its Worktree") } icon: { Image("branch") } } }
        }
    }

    private struct Titled: ViewModifier {
        var on: Bool
        var title, subtitle: String
        func body(content: Content) -> some View {
            if on { content.navigationTitle(title).subtitle(subtitle).toolbarTitleDisplayMode(.inline).toolbarVisibility(.hidden, for: .tabBar) } else { content }
        }
    }
}


/// A link of a terminal is foreign: its address is shown before it opens,
/// and only a web page or a mail opens from here.
struct LinkQuestion: ViewModifier {
    @Bindable var model: TerminalModel
    @Environment(\.openURL) private var open

    /// What would open, as it would.
    private var url: URL? {
        guard let u = model.link.flatMap({ URL(string: $0) }), ["http", "https", "mailto"].contains(u.scheme?.lowercased()) else { return nil }
        return u
    }

    func body(content: Content) -> some View {
        content.alert(url == nil ? "A link this \(thisDevice) does not open" : "Open this link?", isPresented: Binding { model.link != nil } set: { if !$0 { model.link = nil } }, presenting: model.link) { link in
            if let url { Button("Open") { open(url) } }
            Button("Copy the Address") { UIPasteboard.general.string = link }
            Button("Cancel", role: .cancel) {}
        } message: { Text(verbatim: url?.absoluteString ?? $0) }
    }
}
