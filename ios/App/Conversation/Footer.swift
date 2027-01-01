import Store
import SwiftUI
import Transcript
import Wire

/// What follows the last item: why nothing runs and how to go on, how old
/// what is shown is, what is asked, and what was written and not sent.
struct ConversationFooter: View {
    var ref: ConversationRef
    var model: any ConversationModel
    @Binding var asked: ConversationScreen.Asked?
    @Environment(AppModel.self) private var app

    var body: some View {
        let state = model.state, stale = isStale
        VStack(alignment: .leading, spacing: 0) {
            if stale, let seen = model.seen {
                LineRow(mark: .unknown, up: .dashed, down: model.outbox.isEmpty ? .none : .dashed) {
                    Text("As of \(Times.clock(seen, app.now)). Newer steps load when \(app.name(ref.machine)) answers.").quiet()
                }
            }
            if model.connection == .ended {
                if let row = app.row(ref), row.status == .failed { Failed(ref: ref, row: row, model: model, asked: $asked) } else { ended }
            } else if let r = state.requests.first {
                RequestView(ref: ref, request: r, form: app.form(ref, r), answering: model.answering, others: state.requests.count - 1, live: model.connection == .live)
            } else if let row = app.row(ref), row.status == .failed {
                LineRow(mark: .failed, up: .rail) {
                    VStack(alignment: .leading, spacing: 2) {
                        Text(verbatim: row.outcome.isEmpty ? "The turn failed" : row.outcome).font(.title3.weight(.semibold)).foregroundStyle(Color.ink)
                        Text("A message goes on from here.").quiet()
                    }
                }
            }
            ForEach(model.outbox.filter { !$0.steer || $0.step.asks }) { Unsent(ref: ref, message: $0, model: model) }
        }
        .padding(.bottom, 16)
    }

    private var isStale: Bool {
        switch model.connection {
        case .offline: true
        case .connecting: model.seen != nil && !model.state.items.isEmpty
        case .live, .ended: false
        }
    }

    private var ended: some View {
        LineRow(mark: .idle, up: model.state.items.isEmpty ? .none : .rail) {
            Text("\(Words.harness(model.state.harness)) does not run here now. A message starts it again.").quiet()
        }
    }
}

/// The agent ended by itself: what happened, what is safe, and the ways to go
/// on, which leave the broken line as answers leave a question.
struct Failed: View {
    var ref: ConversationRef
    var row: AgentRow
    var model: any ConversationModel
    @Binding var asked: ConversationScreen.Asked?
    @Environment(AppModel.self) private var app
    @State private var busy = false

    var body: some View {
        let h = model.state.harness
        VStack(alignment: .leading, spacing: 0) {
            LineRow(mark: .failed, up: .rail, down: .fault, bottom: 9) {
                VStack(alignment: .leading, spacing: 2) {
                    Text(verbatim: row.outcome.isEmpty ? "\(Words.harness(h)) ended" : row.outcome).font(.title3.weight(.semibold)).foregroundStyle(Color.ink)
                    Text(detail).quiet()
                }
            }
            .accessibilityElement(children: .combine)
            Branches(tone: .fault) {
                Button {
                    busy = true
                    Task { await app.resume(ref); busy = false }
                } label: { AnswerLabel(title: busy ? "Resuming" : "Resume the conversation", detail: "Starts \(Words.harness(h)) again where it stopped") }
                    .buttonStyle(.row).branchEnd()
                Button { asked = .switchTo(h.other) } label: { AnswerLabel(title: "Switch to \(Words.harness(h.other))", detail: "It gets the messages and what the steps did") }
                    .buttonStyle(.row).branchEnd()
            }
            .disabled(busy || !app.isOnline(ref.machine))
        }
    }

    private var detail: String {
        var first = Times.spoken(row.since, app.now)
        if let e = model.state.stall?.exit {
            first = (e.signal.isEmpty ? "Exit status \(e.code)" : "Ended by \(e.signal)") + ", " + first
        } else {
            first = first.prefix(1).uppercased() + first.dropFirst()
        }
        first += "."
        guard let g = app.place(ref).flatMap(app.worktree)?.1.git else { return first }
        return g.changes == 0 ? first + " Its worktree has no uncommitted changes."
            : first + " Its \(Words.count(g.changes, "changed file")) \(g.changes == 1 ? "is" : "are") in the worktree, not committed."
    }
}

extension Outgoing.Step {
    /// The user has to say what becomes of it.
    var asks: Bool {
        switch self {
        case .movedOn, .uncertain, .refused: true
        default: false
        }
    }
}

/// A message that is not in the conversation yet.
struct Unsent: View {
    var ref: ConversationRef
    var message: Outgoing
    var model: any ConversationModel
    @Environment(AppModel.self) private var app

    var body: some View {
        LineRow(mark: .you, up: stays ? .dashed : .rail) {
            VStack(alignment: .leading, spacing: 4) {
                Text(verbatim: message.text).font(.body.weight(.semibold)).foregroundStyle(Color.ink)
                if message.photos > 0 { Text(Words.count(message.photos, "photo")).quiet(.footnote) }
                Text(verbatim: note).font(.footnote).foregroundStyle(isRefused ? Color.fault : .muted)
                if stays {
                    ViewThatFits(in: .horizontal) {
                        HStack(spacing: 8) { buttons }
                        VStack(alignment: .leading, spacing: 8) { buttons }
                    }
                    .buttonStyle(.small)
                    .padding(.top, 4)
                }
            }
        }
    }

    @ViewBuilder private var buttons: some View {
        if message.step.asks { Button(message.step == .uncertain ? "Send Again" : "Send") { model.resend(message.id); app.sent(ref) } }
        Button("Edit") {
            if let back = model.takeBack(message.id) { app.drafts[ref, default: .init()].putBefore(back.text, back.photos) }
        }
        Button("Delete") { model.discard(message.id) }
    }

    private var isRefused: Bool { if case .refused = message.step { true } else { false } }
    /// It waits for something, so it can be changed.
    private var stays: Bool { message.step.asks || message.step == .waiting }

    private var note: String {
        switch message.step {
        case .waiting: "Not sent yet. It goes out on reconnect. If the conversation has moved on, you are asked first."
        case .movedOn: "Not sent. The conversation went on since you wrote it."
        case .uploading: "Uploading"
        case .sending, .taken: "Sending"
        case .uncertain: "May have been sent. No answer came."
        case .refused(let why): why.isEmpty ? "Not taken." : why
        }
    }
}
