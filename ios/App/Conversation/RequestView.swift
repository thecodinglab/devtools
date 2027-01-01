import Store
import SwiftUI
import Transcript
import Wire

/// What the agent asks, at the end of its conversation: the line stops and
/// forks into the answers. Sent from the bar below (ComposerBar).
struct RequestView: View {
    var ref: ConversationRef
    var request: OpenRequest
    @Binding var form: RequestForm
    var answering: Answering
    /// How many more requests wait behind this one.
    var others: Int
    var live: Bool
    @Environment(AppModel.self) private var app

    var body: some View {
        VStack(alignment: .leading, spacing: 0) {
            switch request.kind {
            case .question: question
            case .approval: approval
            default: fields
            }
            if others > 0 { Text("\(Words.count(others, "more request")) after this one.").quiet().padding(.leading, Gutter.text).padding(.top, 12) }
            AnsweringNote(answering: answering, machine: app.name(ref.machine), form: form)
                .padding(.leading, Gutter.text).padding(.trailing, Gutter.trailing).padding(.top, 12)
        }
        .disabled(answering == .sending || !live)
        // At a choice, not at each letter that is typed.
        .sensoryFeedback(.selection, trigger: [form.decision] + (form.question?.options.map(\.label).filter(form.isChosen) ?? []))
    }

    private func head(_ title: String, _ below: String = "") -> some View {
        VStack(alignment: .leading, spacing: 2) {
            if request.subagent { Text(verbatim: "Asked by \(request.agent.isEmpty ? "a subagent" : request.agent)").quiet() }
            Text(verbatim: title).font(.title3.weight(.semibold)).foregroundStyle(Color.ink).accessibilityAddTraits(.isHeader)
            if !below.isEmpty { Text(verbatim: below).quiet() }
        }
    }

    // Questions, one after the other.

    @ViewBuilder private var question: some View {
        if let q = form.question {
            let many = request.questions.count > 1
            LineRow(mark: .needsYou, up: .rail, down: q.options.isEmpty ? .none : .signal, bottom: 9) {
                VStack(alignment: .leading, spacing: 4) {
                    if many {
                        HStack {
                            Text("Question \(form.index + 1) of \(request.questions.count)").font(.subheadline.weight(.semibold)).foregroundStyle(Color.signal)
                            Spacer()
                            if form.index > 0 { Button("Back") { form.goBack() }.font(.subheadline.weight(.semibold)).accessibilityLabel("Back to the question before").padding(.vertical, 12).contentShape(.rect).padding(.vertical, -12) }
                        }
                    }
                    head(q.text, q.multi ? "Choose any number." : "")
                }
            }
            Branches {
                ForEach(q.options, id: \.label) { o in
                    let on = form.isChosen(o.label)
                    Button { form.choose(o.label) } label: {
                        AnswerLabel(title: Say.label(o.label).0, detail: Say.detail(o), chosen: on, box: q.multi ? on ? .on : .off : .none)
                    }
                    .buttonStyle(.row)
                    .accessibilityLabel(Say.label(o.label).0)
                    .accessibilityValue(Say.detail(o))
                    .accessibilityAddTraits(on ? .isSelected : [])
                    .branchEnd(chosen: on)
                }
            }
            if let next = form.next {
                LineRow(mark: .unknown, top: 18) { Text(verbatim: "Next: " + next.text).quiet() }
            }
        }
    }

    // An approval: all of the command, its reason, and just the decisions
    // that are offered.

    @ViewBuilder private var approval: some View {
        LineRow(mark: .needsYou, up: .rail, down: .signal, bottom: 9) {
            VStack(alignment: .leading, spacing: 8) {
                head(request.headline)
                if !request.text.isEmpty { CommandBox(text: request.text) }
                if !request.reason.isEmpty { Text(verbatim: "\(Words.harness(app.harness(ref))) gives this reason: “\(request.reason)”").quiet() }
            }
        }
        Branches {
            ForEach(request.decisions, id: \.self) { d in
                let on = form.decision == d
                Button { form.decide(d) } label: { AnswerLabel(title: Say.decision(d), chosen: on) }
                    .buttonStyle(.row)
                    .accessibilityAddTraits(on ? .isSelected : [])
                    .branchEnd(chosen: on)
            }
        }
    }

    // The fields a tool server wants.

    private var fields: some View {
        LineRow(mark: .needsYou, up: .rail) {
            VStack(alignment: .leading, spacing: 12) {
                head(request.headline, (request.text.isEmpty ? "" : request.text + " ") + "The answers go to that server on \(app.name(ref.machine)).")
                if !form.fields.isEmpty {
                    VStack(alignment: .leading, spacing: 0) {
                        ForEach(form.fields) { f in
                            if f.id != form.fields.first?.id { Divider().overlay(Color.hair) }
                            FieldRow(field: f, value: $form.values[f.name], problem: form.wrong[f.name])
                        }
                    }
                    .padding(.horizontal, 14)
                    .padding(.vertical, 2)
                    .background(Color.raised, in: .rect(cornerRadius: 14))
                }
                if form.fields.contains(where: \.hidden) { Text("What you type in a hidden field is not kept on this \(thisDevice).").quiet(.footnote) }
            }
        }
    }
}

/// One field of a form, with its name above it.
struct FieldRow: View {
    var field: FormField
    @Binding var value: FormValue?
    var problem: FormProblem?
    @State private var touched = false
    @FocusState private var focused: Bool

    var body: some View {
        VStack(alignment: .leading, spacing: 2) {
            if field.kind == .toggle {
                Toggle(isOn: Binding { if case .on(let b)? = value { b } else { false } } set: { value = .on($0) }) { Text(verbatim: field.title) }.tint(.switchOn)
            } else {
                Text(verbatim: name).quiet(.footnote).accessibilityHidden(true)
                input
            }
            if !field.help.isEmpty { Text(verbatim: field.help).quiet(.footnote) }
            if touched, !focused, let problem { Text(verbatim: problem.words).font(.footnote).foregroundStyle(Color.fault) }
        }
        .padding(.vertical, 9)
        .frame(minHeight: 44)
        .onChange(of: focused) { if !focused { touched = true } }
    }

    private var name: String { field.title + (field.hidden ? ", hidden" : "") + (field.required ? "" : ", optional") }
    private var text: Binding<String> { Binding { if case .text(let t)? = value { t } else { "" } } set: { value = .text($0) } }

    @ViewBuilder private var input: some View {
        switch field.kind {
        case .text(let format, _, _):
            Group {
                if field.hidden { SecureField("", text: text) } else { TextField("", text: text, axis: .vertical).lineLimit(1...5) }
            }
            .textInputAutocapitalization(format.isEmpty && !field.hidden ? .sentences : .never)
            .autocorrectionDisabled(!format.isEmpty || field.hidden)
            .keyboardType(format == "email" ? .emailAddress : format == "uri" ? .URL : .default)
            .focused($focused).accessibilityLabel(name)
        case .number(let isWhole, let low, _):
            TextField("", text: text).keyboardType(low.map { $0 >= 0 } ?? false ? isWhole ? .numberPad : .decimalPad : .numbersAndPunctuation).focused($focused).accessibilityLabel(name)
        case .json:
            TextField("", text: text, axis: .vertical).lineLimit(1...8).mono().autocorrectionDisabled().textInputAutocapitalization(.never).focused($focused).accessibilityLabel(name)
        case .choice(let options, let many):
            let chosen: [String] = if case .chosen(let c)? = value { c } else { [] }
            let titles = options.filter { chosen.contains($0.value) }.map(\.title).joined(separator: ", ")
            Menu {
                ForEach(options, id: \.value) { o in
                    Toggle(o.title, isOn: Binding { chosen.contains(o.value) } set: { on in
                        touched = true
                        let rest = many ? chosen.filter { $0 != o.value } : []
                        value = .chosen(on ? rest + [o.value] : rest)
                    })
                }
            } label: {
                HStack {
                    Text(verbatim: titles.isEmpty ? "Choose" : titles)
                        .foregroundStyle(titles.isEmpty ? Color.muted : .ink).multilineTextAlignment(.leading)
                    Spacer()
                    Image(systemName: "chevron.up.chevron.down").font(.footnote).foregroundStyle(Color.muted)
                }
                .contentShape(.rect)
            }
            .menuActionDismissBehavior(many ? .disabled : .automatic)
            .accessibilityLabel(name)
            .accessibilityValue(titles.isEmpty ? "Nothing chosen" : titles)
        case .toggle: EmptyView()
        }
    }
}

extension FormProblem {
    var words: String {
        switch self {
        case .missing: "This is needed."
        case .tooShort(let n): "At least \(Words.count(n, "character"))."
        case .tooLong(let n): "At most \(Words.count(n, "character"))."
        case .notANumber: "This has to be a number."
        case .tooSmall(let n): "At least \(n.formatted())."
        case .tooLarge(let n): "At most \(n.formatted())."
        case .notThis(let f):
            switch f {
            case "email": "This has to be an email address."
            case "uri": "This has to be an address, such as https://example.com."
            case "date": "A date looks like 2026-12-29."
            case "date-time": "A time looks like 2026-12-29T09:41:00Z."
            default: "This has to be valid \(f.uppercased())."
            }
        }
    }
}
