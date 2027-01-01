import Store
import SwiftUI
import Terminal
import Wire

/// What is to be said above a terminal: how it is watched, or why it is not.
@MainActor
struct TerminalNote: Equatable {
    enum Act: Hashable { case giveBack, fitAgain, again, here }
    var title = ""
    var text = ""
    /// For the bar beside a conversation; empty when it takes a card there.
    var short = ""
    var act: Act?
    /// Nothing is out of the ordinary, and there is nothing to do.
    var isPlain: Bool { short == Self.desk && act == nil }
    private static let desk = "At the desk’s size"
    /// Nothing more comes unless the user does something, or the desk.
    var isEnd = false

    var button: String {
        switch act {
        case .giveBack: "Give Back"
        case .fitAgain: "Fit Again"
        case .again: "Try Again"
        case .here: "Show It Here"
        case nil: ""
        }
    }

    init(_ s: TerminalSession, row: PaneRow?, machine: MachineRow?, name: String, _ now: Date) {
        let last = s.model.size == nil ? "" : " This is what it showed last."
        switch s.phase {
        case .opening:
            title = "Opening the terminal"
            short = title
        case .lost(let e):
            switch machine?.reach {
            case .needsYou(let e)?: (title, text) = ("\(name) cannot be reached", Say.link(e))
            case .notReachable(let since)?: title = "Not reachable " + Times.since(since, now)
            default: title = e == .notSent || e == .notReachable ? "Connecting to \(name)" : Say.link(e)
            }
            text += (text.isEmpty ? "" : " ") + (s.unsent ? "What you typed since was not sent." : last.trimmingCharacters(in: .whitespaces))
        case .over(let why):
            isEnd = true
            switch why {
            case .closed:
                if row?.isStarted == false { (title, text) = ("This terminal sleeps", "It starts once somebody opens it on \(name).") } else { (title, text) = ("This terminal was closed", "On \(name)." + last) }
            case .elsewhere: (title, text, act) = ("Another terminal is shown", "\(name) shows this \(thisDevice) one terminal at a time." + last, .here)
            case .unsupported where machine?.server == nil: (title, text) = ("devtools is not running on \(name)", "Its terminals are there again once it runs.")
            case .unsupported: (title, text) = ("devtools on \(name) is too old", "Watching a terminal would change the window at the desk there. Update devtools on \(name).")
            case .unreadable(let why): (title, text, act) = ("This terminal cannot be shown", "It sends something this app does not know (\(why)). One of the two may need an update.", .again)
            case .refused(let why): (title, text, act) = ("\(name) does not show this terminal", why, .again)
            }
        case .live:
            if let exit = row?.exit {
                title = "The program has ended"
                text = (exit.signal.isEmpty ? exit.code == 0 ? "" : "Exit \(exit.code). " : "Signal \(exit.signal). ") + "Enter starts it again, on \(name)."
            } else if s.unsent {
                (title, text) = ("Not everything was sent", "The connection ended while you typed. Look at what is there before you go on.")
            } else if s.fits, s.isRetaken {
                (text, short, act) = ("The window on \(name) has its own size again.", "At the desk’s size again", .fitAgain)
            } else if s.fits {
                (text, short, act) = ("Sized to this \(thisDevice). The window on \(name) follows.", "Sized to this \(thisDevice)", .giveBack)
            } else if let e = s.notFitted {
                (title, text) = ("The size was not taken", Say.link(e))
            } else {
                title = "Watching at the desk’s size"
                if let size = s.model.size { text = "\(size.cols) columns, \(size.rows) rows." + (s.model.showsAll ? "" : " Drag or pinch to move about.") }
                short = Self.desk
            }
        }
    }
}

/// The note above a terminal.
struct TerminalCard: View {
    var note: TerminalNote
    var low = false
    var act: (TerminalNote.Act) -> Void
    @Environment(\.dynamicTypeSize) private var size

    var body: some View {
        let row = size.stacks ? AnyLayout(VStackLayout(alignment: .leading, spacing: 8)) : AnyLayout(HStackLayout(spacing: 12))
        row {
            VStack(alignment: .leading, spacing: 2) {
                if !note.title.isEmpty { Text(verbatim: note.title).font(.subheadline.weight(.semibold)).foregroundStyle(Color.ink) }
                if !note.text.isEmpty, !low || note.title.isEmpty { Text(verbatim: note.text).font(.subheadline).foregroundStyle(note.title.isEmpty ? Color.ink : .muted) }
            }
            .accessibilityElement(children: .combine)
            .frame(maxWidth: .infinity, alignment: .leading)
            if let a = note.act { Button(note.button) { act(a) }.buttonStyle(OnCard()) }
        }
        .padding(.horizontal, 14)
        .padding(.vertical, low ? 4 : 10)
        .background(Color.raised, in: .rect(cornerRadius: 16))
        .padding(.horizontal, 16)
        .padding(.bottom, low ? 4 : 10)
        .dynamicTypeSize(...DynamicTypeSize.accessibility2)
    }

    private struct OnCard: ButtonStyle {
        func makeBody(configuration: Configuration) -> some View {
            configuration.label.font(.subheadline.weight(.semibold)).foregroundStyle(Color.ink)
                .padding(.horizontal, 14).frame(minHeight: 36).background(Color.ground, in: .capsule)
                .padding(.vertical, 4).contentShape(.rect)
                .opacity(configuration.isPressed ? 0.6 : 1)
        }
    }
}

/// In the place of a terminal of which nothing was ever seen.
struct TerminalMessage: View {
    var note: TerminalNote
    var act: (TerminalNote.Act) -> Void

    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            Text(verbatim: note.title).font(.title3.weight(.semibold)).foregroundStyle(Color.ink).accessibilityAddTraits(.isHeader)
            Text(verbatim: note.text).quiet(.body)
            if let a = note.act { Button(note.button) { act(a) }.buttonStyle(.quiet).padding(.top, 8) }
        }
        .padding(24)
        .frame(maxWidth: 480)
        .frame(maxWidth: .infinity, maxHeight: .infinity)
    }
}

/// Below a terminal: which part of it is seen, and what can be done.
struct TerminalFoot: View {
    var session: TerminalSession
    var low: Bool
    var canType: Bool
    var type: () -> Void
    @Environment(\.dynamicTypeSize) private var size

    var body: some View {
        let s = session, m = s.model
        VStack(spacing: 12) {
            if !low, !size.stacks, !s.fits, s.phase == .live, m.size != nil, !m.showsAll, !m.isTyping {
                HStack(alignment: .top, spacing: 14) {
                    TerminalMap(model: m).frame(width: 150).frame(maxHeight: 110)
                    Text("The part you see. The window at the desk stays as it is.").quiet().frame(maxWidth: .infinity, alignment: .leading)
                }
                .padding(.top, 12)
            }
            let row = size.stacks ? AnyLayout(VStackLayout(spacing: 8)) : AnyLayout(HStackLayout(spacing: 8))
            row {
                if m.isTyping {
                    Button { m.isTyping = false } label: { label("Stop Typing") }
                } else {
                    Button(action: type) { label("Type", canType) }.disabled(!canType)
                }
                if !s.fits { Button { s.fit(true) } label: { label("Fit to \(thisDevice)", s.phase == .live) }.disabled(s.phase != .live) }
            }
            .buttonStyle(.glass)
            .controlSize(.large)
            .frame(maxWidth: 480)
        }
        .padding(.horizontal, 16)
        .padding(.vertical, 8)
        .frame(maxWidth: .infinity)
    }

    private func label(_ t: String, _ on: Bool = true) -> some View { Text(t).fontWeight(.medium).foregroundStyle(on ? Color.ink : .muted).frame(maxWidth: .infinity, minHeight: low ? 20 : 28) }
}
