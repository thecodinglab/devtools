import Store
import SwiftUI
import Terminal
import Wire

/// Every command with its shortcut, dimmed when it does not apply. The keys
/// are free on iPadOS: the system has ⌘H, ⌘W, ⌘M, ⌘Space, ⌘Tab, ⇧⌘3 to 5 and
/// all with 🌐, and a text field the usual ones of editing. ⌥⌘F, which the
/// design gave to Follow, belongs to Find and Replace.
struct AppMenus: SwiftUI.Commands {
    var app: AppModel
    @FocusedValue(\.commands) private var conversation
    @FocusedValue(\.front) private var front
    @FocusedValue(\.terminal) private var terminal
    @FocusedValue(\.mainAction) private var field

    var body: some SwiftUI.Commands {
        let sheet = front?.nav.sheet == nil ? nil : front?.nav.sheetAction
        let front = front?.isFree == true ? front : nil
        let c = front == nil ? nil : conversation
        let main = app.lock.state != .open ? nil : front == nil ? sheet : field ?? c?.main
        CommandGroup(replacing: .appSettings) {
            Button("Settings…", systemImage: "gear") { front?.nav.show(.device) }.keyboardShortcut(",").disabled(front == nil)
        }
        CommandGroup(replacing: .newItem) {
            Button("New Conversation", systemImage: "plus") { front?.nav.sheet = .new(nil) }.keyboardShortcut("n").disabled(front == nil || app.offline)
            Button("New Window", systemImage: "macwindow.badge.plus") { Windows.shared.open(nil) }.keyboardShortcut("n", modifiers: [.command, .option]).disabled(!Windows.several || app.lock.state != .open)
        }
        // Find is UIKit's (MenuBar).
        SidebarCommands()
        CommandMenu("Conversation") {
            Section {
                Button(main?.title ?? "Answer") { main?.act() }.keyboardShortcut(.return).disabled(main?.isReady != true)
                ChooseAnswer(commands: c)
                Button("Decline with a Reason…") { c?.ask(.decline) }.keyboardShortcut("d", modifiers: [.command, .shift]).disabled(c?.canDecline != true)
            }
            Section {
                Button("Write a Message") { c?.write() }.keyboardShortcut("l").disabled(c == nil)
                Button("Send into This Turn") { c?.send(.steer) }.keyboardShortcut(.return, modifiers: [.command, .option]).disabled(c?.canSteer != true)
                Button("Edit Last Queued Message") { c?.editQueued() }.keyboardShortcut("e", modifiers: [.command, .option]).disabled(c?.canEditQueued != true)
                Button("Stop") { if let c { Task { await c.model.stop() } } }.keyboardShortcut(".").disabled(c?.works != true || c?.model.stopping == true)
            }
            Section {
                Button(c?.model.followed == true ? "Do Not Follow" : "Follow") { c?.model.followed.toggle() }.keyboardShortcut("f", modifiers: [.command, .shift]).disabled(c == nil)
                go("Next That Needs You", front?.next, front).keyboardShortcut("j")
                go("Previous Conversation", front?.neighbour(-1), front).keyboardShortcut(.upArrow, modifiers: [.command, .option])
                go("Next Conversation", front?.neighbour(1), front).keyboardShortcut(.downArrow, modifiers: [.command, .option])
            }
            Section {
                Button(c?.nav.wide == true && c?.nav.sideShown == .changes ? "Hide Changes" : "Show Changes") { c?.show(.changes) }.keyboardShortcut("1", modifiers: [.command, .option])
                    .disabled(c?.canShow(.changes) != true)
                Button(c?.nav.wide == true && c?.nav.sideShown == .terminal ? "Hide Terminal" : "Show Terminal") { c?.show(.terminal) }.keyboardShortcut("2", modifiers: [.command, .option])
                    .disabled(c?.canShow(.terminal) != true)
                Button("Switch Agent or Model…") { if let c { c.nav.sheet = .model(c.ref) } }.keyboardShortcut("m", modifiers: [.command, .shift]).disabled(c?.live != true)
            }
        }
        TerminalMenu(terminal: front == nil ? nil : terminal)
    }

    private func go(_ title: String, _ to: Route?, _ front: Front?) -> some View {
        Button(title) { if let to { front?.nav.show(to) } }.disabled(to == nil)
    }
}

/// The answers of the open question by their names.
private struct ChooseAnswer: View {
    var commands: Commands?

    var body: some View {
        let choices = commands?.choices ?? []
        Menu("Choose Answer") {
            if choices.isEmpty { Button("No Question") {}.disabled(true) }
            ForEach(Array(choices.prefix(9).enumerated()), id: \.offset) { i, name in
                Button(commands?.name(name) ?? name) { commands?.choose(i) }.keyboardShortcut(KeyEquivalent(Character(String(i + 1))))
            }
        }
        .disabled(choices.isEmpty)
    }
}

private struct TerminalMenu: SwiftUI.Commands {
    var terminal: TerminalCommands?

    var body: some SwiftUI.Commands {
        let s = terminal?.session, live = terminal?.live == true
        CommandMenu("Terminal") {
            Section {
                Button("Type in the Terminal") { terminal?.type() }.keyboardShortcut("t", modifiers: [.command, .shift]).disabled(terminal?.canType != true || s?.model.isTyping == true)
            }
            Section {
                Button(s?.fits == true ? "Give Back the Size" : "Fit to \(thisDevice)") { if let s { s.fit(!s.fits) } }.disabled(!live)
                Button("Show Text at Its Size") { s?.model.showText() }.keyboardShortcut("0").disabled(s?.model.size == nil)
                Button("Go to the End") { s?.model.showEnd() }.disabled(s?.model.size == nil || s?.model.follows == true)
                Button("Copy What You See") { UIPasteboard.general.string = s?.model.visibleText }.disabled(s?.model.size == nil)
            }
            Section {
                Menu("Choose Terminal") {
                    ForEach(terminal?.choice?.all ?? []) { t in Button(t.name) { terminal?.choice?.choose(t) } }
                    // An empty menu would not be there at all.
                    if terminal?.choice == nil { Button("None") {}.disabled(true) }
                    if let own = terminal?.choice?.own { Button("The Agent’s Own") { terminal?.choice?.choose(own) } }
                }
                .disabled(terminal?.choice == nil)
            }
        }
    }
}
