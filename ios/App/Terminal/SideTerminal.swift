import Store
import SwiftUI
import Terminal
import Wire

/// The terminals one can go to from the one that is shown.
struct TerminalChoice {
    var name: String
    var all: [TerminalRow]
    /// The pane of the conversation itself, which has its own transcript.
    var own: TerminalRow?
    var choose: (TerminalRow) -> Void
}

/// A terminal beside a conversation: the first of its worktree, until the
/// user chooses another.
struct SideTerminal: View {
    var ref: ConversationRef
    var place: WorktreeRef
    @Environment(AppModel.self) private var app
    /// It knows the one that was shown last, which stays without a
    /// connection, when there are no terminals to list, and in every layout.
    @Environment(Navigator.self) private var nav

    var body: some View {
        let all = app.source.terminals(in: place)
        let own = app.row(ref).flatMap { r in
            r.pane.isEmpty || r.stale ? nil : TerminalRow(machine: ref.machine, session: r.session, pane: r.pane, name: "devtools ai", cwd: place.path)
        }
        let shown = nav.terminals[place] ?? all.first ?? own
        Group {
            if let shown {
                TerminalScreen(
                    terminal: TerminalRef(machine: shown.machine, session: shown.session, pane: shown.pane),
                    aside: TerminalChoice(name: shown.name, all: all, own: own) { nav.terminals[place] = $0 })
                    .id(shown.id)
            } else {
                VStack(alignment: .leading, spacing: 8) {
                    Text("No terminal is open in this worktree.").quiet(.body)
                }
                .padding(24).frame(maxWidth: .infinity, maxHeight: .infinity).background(Color.ground)
            }
        }
        // One that was closed while another place was shown is not come back to.
        .onAppear { if let t = nav.terminals[place], !all.isEmpty, !all.contains(where: { $0.id == t.id }), t.id != own?.id { nav.terminals[place] = nil } }
        .onChange(of: shown?.id, initial: true) { nav.terminals[place] = shown }
    }
}

/// The bar above a terminal beside a conversation.
struct TerminalBar<More: View>: View {
    var choice: TerminalChoice
    var note: TerminalNote
    var session: TerminalSession
    var glassKeys: Bool
    var act: (TerminalNote.Act) -> Void
    @ViewBuilder var more: More

    @Environment(\.dynamicTypeSize) private var size

    var body: some View {
        VStack(alignment: .leading, spacing: 6) {
            bar
            if size.isAccessibilitySize, !note.short.isEmpty { said }
        }
        .padding(.horizontal, 16)
        .padding(.vertical, 6)
    }

    private var said: some View { Text(verbatim: note.short).quiet(.footnote).lineLimit(2) }

    private var bar: some View {
        HStack(spacing: 10) {
            Menu {
                Section {
                    ForEach(choice.all) { t in Button(t.name + (t.title.isEmpty ? "" : ": " + t.title)) { choice.choose(t) } }
                    if let own = choice.own { Button("The Agent’s Own") { choice.choose(own) } }
                }
                more
            } label: { Capsuled(text: choice.name) }
            .accessibilityLabel("Terminal \(choice.name)")
            if !size.isAccessibilitySize { said }
            Spacer(minLength: 0)
            if session.model.isTyping, !glassKeys {
                Button("Stop Typing", systemImage: "keyboard.chevron.compact.down") { session.model.isTyping = false }
                    .labelStyle(.iconOnly).foregroundStyle(Color.ink).frame(width: 44, height: 44).glyph().glassEffect(.regular.interactive(), in: .circle)
            }
            if !note.short.isEmpty, let a = note.act {
                Button(note.button) { act(a) }.lineLimit(1).fixedSize().font(.body.weight(.medium)).foregroundStyle(Color.ink)
                    .padding(.horizontal, 16).frame(minHeight: 44).glassEffect(.regular.interactive(), in: .capsule)
            }
        }
    }
}
