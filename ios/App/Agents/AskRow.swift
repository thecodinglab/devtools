import Store
import SwiftUI
import Transcript
import Wire

/// An agent that waits, with what it asks. One question with a few answers
/// is answered here; anything longer leads to its conversation.
struct AskRow: View {
    var row: AgentRow
    /// Of the last known ones only the first shows its answers.
    var whole = true
    @Environment(AppModel.self) private var app
    @Environment(Navigator.self) private var nav

    var body: some View {
        if let ref = row.conversation, let given = app.given[ref], row.answering == .answered {
            answered(ref, given)
        } else if let r = row.request, let ref = row.conversation, row.stale {
            VStack(alignment: .leading, spacing: 0) {
                head(whole ? .dashed : .none, r.headline, loud: whole)
                if whole, r.kind == .question {
                    Branches(tone: .past) {
                        ForEach(r.questions.first?.options ?? [], id: \.label) { o in AnswerLabel(title: Say.label(o.label).0, quiet: true).branchEnd() }
                    }
                }
                if whole {
                    Text("You can answer when \(app.name(ref.machine)) is back. It may have been answered at the desk by then.")
                        .quiet().padding(.leading, Gutter.text).padding(.trailing, Gutter.trailing).padding(.top, 10).padding(.bottom, 12)
                }
            }
        } else {
            VStack(alignment: .leading, spacing: 0) {
                head(.signal, row.request?.headline ?? "Has a question", loud: true)
                if let r = row.request, let ref = row.conversation {
                    if r.isShort { ShortAsk(row: row, ref: ref, request: r, form: app.form(ref, r)) } else { leads(r) }
                } else {
                    leads(nil)
                }
            }
            .padding(.bottom, 14)
        }
    }

    private func head(_ down: Strand, _ question: String, loud: Bool) -> some View {
        Button { nav.go(row.route) } label: {
            LineRow(mark: row.mark, down: down, bottom: loud ? 9 : 11) {
                VStack(alignment: .leading, spacing: 2) {
                    AgentHead(row: row, offline: app.offline)
                    if loud {
                        Text(verbatim: question).font(.title3.weight(.semibold)).foregroundStyle(Color.ink)
                    } else {
                        Text(verbatim: question).quiet()
                    }
                }
                .multilineTextAlignment(.leading)
            }
        }
        .buttonStyle(.row)
        .accessibilityLabel(row.spoken(row.mark, app.now) + ". " + question)
        .accessibilityHint("Opens the conversation")
        .accessibilityAddTraits(.isButton)
    }

    /// Too much for the list.
    private func leads(_ r: OpenRequest?) -> some View {
        Branches {
            Button { nav.go(row.route) } label: { AnswerLabel(title: r?.leads ?? "Open the Conversation", detail: r?.leadsTo ?? "") }
                .buttonStyle(.row)
                .branchEnd()
        }
    }

    private func answered(_ ref: ConversationRef, _ g: AppModel.Given) -> some View {
        VStack(alignment: .leading, spacing: 0) {
            Button { nav.go(row.route) } label: {
                LineRow(mark: .done, down: .signal, bottom: 9) {
                    VStack(alignment: .leading, spacing: 1) {
                        AgentHead(row: row, offline: false, now: "now")
                        Text(verbatim: g.question).quiet().multilineTextAlignment(.leading)
                    }
                }
            }
            .buttonStyle(.row)
            Branches(onward: true) { AnswerLabel(title: g.answer, chosen: true).branchEnd(chosen: true) }
            LineRow(mark: .working, up: .rail, top: 14) {
                VStack(alignment: .leading, spacing: 1) {
                    Text("Working again").font(.body.weight(.semibold)).foregroundStyle(Color.ink)
                    Text("\(app.name(ref.machine)) has your answer").quiet()
                }
            }
        }
        .padding(.bottom, 14)
        .accessibilityElement(children: .combine)
    }
}

/// A question with its answers, in the list. The first tap chooses and shows
/// what each answer means; only Answer sends.
struct ShortAsk: View {
    var row: AgentRow
    var ref: ConversationRef
    var request: OpenRequest
    @Binding var form: RequestForm
    @Environment(AppModel.self) private var app
    @Environment(\.accessibilityReduceMotion) private var still

    var body: some View {
        let options = request.questions.first?.options ?? []
        let chosen = options.contains { form.isChosen($0.label) }
        VStack(alignment: .leading, spacing: 12) {
            Branches {
                ForEach(options, id: \.label) { o in
                    let on = form.isChosen(o.label)
                    Button { form.choose(o.label) } label: {
                        AnswerLabel(title: Say.label(o.label).0, detail: chosen ? Say.detail(o) : "", chosen: on)
                    }
                    .buttonStyle(.row)
                    .disabled(row.answering == .sending)
                    .accessibilityLabel(Say.label(o.label).0)
                    .accessibilityValue(Say.detail(o))
                    .accessibilityAddTraits(on ? .isSelected : [])
                    .branchEnd(chosen: on)
                }
            }
            if chosen || row.answering != .none {
                VStack(alignment: .leading, spacing: 8) {
                    AnsweringNote(answering: row.answering, machine: app.name(ref.machine), form: form)
                    if chosen { AnswerButton(form: form, answering: row.answering) { app.send($0, to: ref, request) } }
                }
                .padding(.leading, Gutter.text)
                .padding(.trailing, Gutter.trailing)
                .frame(maxWidth: Gutter.measure + Gutter.text + Gutter.trailing)
            }
        }
        .animation(still ? .none : .snappy(duration: 0.25), value: chosen)
        .sensoryFeedback(.selection, trigger: options.filter { form.isChosen($0.label) }.map(\.label))
        .sensoryFeedback(.success, trigger: row.answering) { $1 == .answered }
    }
}

/// Answer, Sending, or Send Again. Never pressed by itself.
struct AnswerButton: View {
    var form: RequestForm
    var answering: Answering
    var send: (Answer) -> Void

    var body: some View {
        let again = form.again(answering), answer = again ?? form.answer
        Button { if let answer { send(answer) } } label: {
            if answering == .sending { HStack(spacing: 8) { ProgressView(); Text("Sending") } } else { Text(again != nil ? "Send Again" : "Answer") }
        }
        .buttonStyle(.signal)
        .disabled(answering == .sending || answer == nil)
    }
}

/// What became of an answer, when that is worth a sentence.
struct AnsweringNote: View {
    var answering: Answering
    var machine: String
    var form: RequestForm

    var body: some View {
        if let t = text {
            Text(verbatim: t).font(.subheadline).foregroundStyle(isFault ? Color.fault : .muted)
        }
    }

    private var isFault: Bool { if case .refused = answering { true } else { false } }
    private var text: String? {
        switch answering {
        case .none, .sending, .answered: nil
        case .notConfirmed(let last):
            // Named when the form does not show it, but for hidden words.
            "The connection ended before \(machine) said that it has your answer"
                + (last == form.answer || form.request.questions.contains(where: \.secret) ? ". " : ", “\(last.told)”. ")
                + (form.again(answering) != nil ? "Sending the same one again cannot answer twice." : "Another one counts only if that did not arrive.")
        case .superseded: "This was answered elsewhere, or asked anew. Yours was not used."
        case .closed: "The question is closed. Your answer closed it, or one given at the desk."
        case .refused(let e): Say.link(e)
        }
    }
}

extension OpenRequest {
    /// Can be answered in the list: one question with one answer, and few of
    /// them.
    var isShort: Bool { kind == .question && questions.count == 1 && !questions[0].multi && (1...4).contains(questions[0].options.count) }

    var leads: String {
        switch kind {
        case .question: questions.count > 1 ? "See All \(questions.count) Questions" : "See the Question"
        case .approval: "Read and Decide"
        default: "Fill In"
        }
    }

    var leadsTo: String {
        switch kind {
        case .approval: String(text.split(separator: "\n").first?.prefix(80) ?? "")
        case .question: questions.count > 1 ? questions.dropFirst().first?.text ?? "" : ""
        default: ""
        }
    }
}
