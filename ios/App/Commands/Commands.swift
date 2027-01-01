import Store
import SwiftUI
import Terminal
import Transcript
import Wire

/// What the menu bar and the keyboard of an iPad do with the conversation in
/// front. The conversation screen gives it to its window as long as nothing
/// is asked above it.
@MainActor
struct Commands {
    var app: AppModel
    var nav: Navigator
    var ref: ConversationRef
    var model: any ConversationModel
    var ask: (ConversationScreen.Asked) -> Void

    var live: Bool { model.connection == .live }
    private var request: OpenRequest? { live && model.answering != .sending ? model.state.requests.first : nil }

    var canAnswer: Bool {
        guard let request else { return false }
        let f = app.form(ref, request).wrappedValue
        return f.next != nil ? f.isAnswered : f.answer != nil
    }
    func answer() {
        guard let request else { return }
        let form = app.form(ref, request)
        if form.wrappedValue.next != nil { form.wrappedValue.goOn() } else if let a = form.wrappedValue.answer { app.send(a, to: ref, request) }
    }

    /// The answers that ⌘1 to ⌘9 choose.
    var choices: [String] {
        guard let request else { return [] }
        return request.kind == .approval ? request.decisions : app.form(ref, request).wrappedValue.question?.options.map(\.label) ?? []
    }
    func name(_ choice: String) -> String { request?.kind == .approval ? Say.decision(choice) : Say.label(choice).0 }
    func choose(_ i: Int) {
        guard let request, choices.indices.contains(i) else { return }
        let form = app.form(ref, request), c = choices[i]
        if request.kind == .approval { form.wrappedValue.decide(c) } else { form.wrappedValue.choose(c) }
    }
    var canDecline: Bool { request.map { app.form(ref, $0).wrappedValue.canDecline } ?? false }

    /// What ⌘↩ does here: it answers while something is asked, and sends
    /// otherwise.
    var main: MainAction {
        if model.state.requests.first != nil { return MainAction(title: "Answer", isReady: canAnswer, act: answer) }
        return MainAction(title: "Send Message", isReady: app.drafts[ref].map { !$0.isEmpty } ?? false) { send(.queue) }
    }

    var works: Bool { model.state.status == .working && live }
    var canSteer: Bool { works && request == nil && app.drafts[ref].map { !$0.isEmpty } ?? false }
    /// The field sends it, which knows what else belongs to that.
    func send(_ how: Delivering) { NotificationCenter.default.post(name: .sendMessage, object: nav, userInfo: ["how": how]) }
    /// Taking it back puts it into the field, before what is written there.
    var canEditQueued: Bool { live && !model.state.queue.isEmpty }
    func editQueued() {
        guard let last = model.state.queue.last else { return }
        Task {
            await app.edit(last, of: ref)
            write()
        }
    }

    /// Puts the cursor into the field below the conversation.
    func write() {
        Task {
            if nav.wide, nav.instead {
                nav.instead = false
                try? await Task.sleep(for: .milliseconds(200))
            }
            NotificationCenter.default.post(name: .writeMessage, object: nav)
        }
    }

    func canShow(_ side: Navigator.Side) -> Bool {
        if nav.wide, nav.sideShown == side { return true }
        guard let place = app.place(ref) else { return false }
        return side == .changes ? app.can(ref.machine, WorktreeDiff.type) : nav.wide || !app.source.terminals(in: place).isEmpty
    }
    func show(_ side: Navigator.Side) {
        if nav.wide { return nav.show(side: nav.sideShown == side ? nil : side) }
        guard let place = app.place(ref) else { return }
        switch side {
        case .changes: nav.go(.changes(place, from: ref))
        case .terminal: if let t = app.source.terminals(in: place).first { nav.go(.terminal(TerminalRef(machine: t.machine, session: t.session, pane: t.pane))) }
        }
    }
}

/// The window in front, for what works from anywhere in it.
@MainActor
struct Front {
    var app: AppModel
    var nav: Navigator

    /// Nothing lies above the window's own screens: no lock, no sheet and no
    /// question.
    var isFree: Bool { app.lock.state == .open && nav.sheet == nil && app.alert == nil && !app.source.machines.isEmpty && !nav.pairing }

    /// The agents in the order in which this window lists them.
    private var all: [Route] {
        let list = AgentList(app)
        return (nav.wide ? list.aside.first + list.aside.others : list.sections.flatMap(\.rows)).map(\.route)
    }
    private var waiting: [Route] { AgentList(app).asks.map(\.route) }

    /// The next agent that needs the user, after the one shown.
    var next: Route? {
        let waits = waiting, i = nav.here.flatMap { waits.firstIndex(of: $0) }
        guard let i else { return waits.first }
        return waits.count > 1 ? waits[(i + 1) % waits.count] : nil
    }
    /// The one above or below in the list; the first of it from elsewhere.
    func neighbour(_ by: Int) -> Route? {
        let all = all
        guard let i = nav.here.flatMap({ all.firstIndex(of: $0) }) else { return all.first }
        return all.indices.contains(i + by) ? all[i + by] : nil
    }
    func find() {
        if nav.wide { nav.searching = true } else { nav.tab = .search }
        NotificationCenter.default.post(name: .find, object: nav)
    }
}

/// The terminal of the window in front.
@MainActor
struct TerminalCommands {
    var session: TerminalSession
    var canType: Bool
    /// Where one can go to, beside a conversation.
    var choice: TerminalChoice?
    /// Asks for Face ID when it has to, and gives the pane the keys.
    var type: () -> Void

    var live: Bool { session.phase == .live }
}

/// What ⌘↩ does where the user writes, before it answers or sends below the
/// conversation: ask about lines, or start a conversation from its sheet.
@MainActor
struct MainAction {
    var title: String
    var isReady: Bool
    var act: () -> Void
}

extension FocusedValues {
    /// Of the field with the cursor.
    @Entry var mainAction: MainAction?
    @Entry var commands: Commands?
    @Entry var front: Front?
    @Entry var terminal: TerminalCommands?
}

extension View {
    /// What ⌘↩ does in a sheet. Its focused values do not reach the menu bar,
    /// so the window holds it.
    func mainAction(of nav: Navigator, _ a: MainAction) -> some View {
        onChange(of: a.isReady, initial: true) { nav.sheetAction = a }.onDisappear { nav.sheetAction = nil }
    }
}

extension Notification.Name {
    /// Puts the cursor into the search of the window that is its object.
    static let find = Notification.Name("find")
}

extension Navigator {
    /// Whether a notification of the menu bar is for this window.
    func isMeant(by n: Notification) -> Bool { n.object == nil || n.object as? Navigator === self }
}
