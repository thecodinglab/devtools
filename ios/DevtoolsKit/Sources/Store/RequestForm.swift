import Foundation
import Wire

/// What the user has filled in for one open request, in each form a harness
/// has: questions asked one after the other and answered together, with one
/// choice or several, own words and hidden fields; an approval; and the form
/// of a tool server. A screen keeps one per request while it is shown, and
/// sends `answer` when there is one. It is never written anywhere, so what
/// was typed into a hidden field goes with it.
public struct RequestForm: Hashable, Sendable {
    public let request: OpenRequest
    public let harness: HarnessName
    /// The question asked now.
    public private(set) var index = 0
    private var choices: [String: [String]] = [:]
    private var words: [String: String] = [:]
    /// The decision chosen for an approval or a form.
    public private(set) var decision = ""
    private var why = ""
    /// The fields a tool server asks for, in the order of its schema.
    public let fields: [FormField]
    /// The values of the fields by name; a field never touched has none.
    public var values: [String: FormValue]

    public init(_ request: OpenRequest, harness: HarnessName) {
        self.request = request
        self.harness = harness
        fields = request.kind == .elicitation ? FormField.read(request.schema) : []
        values = Dictionary(fields.compactMap { f in f.initial.map { (f.name, $0) } }) { $1 }
    }

    /// A request asked again, or its texts read whole, keeps what was filled
    /// in; another one begins empty.
    public func following(_ next: OpenRequest) -> RequestForm {
        if next == request { return self }
        return RequestForm(next, harness: harness)
    }

    // Questions.

    /// The question asked now, nil for an approval or a form.
    public var question: Question? { request.questions.indices.contains(index) ? request.questions[index] : nil }

    /// The one after it, whose text can be shown as what comes next.
    public var next: Question? { request.questions.indices.contains(index + 1) ? request.questions[index + 1] : nil }

    public func isChosen(_ label: String) -> Bool { question.map { choices[$0.id]?.contains(label) ?? false } ?? false }

    /// A tap on an answer: it chooses, and a second one takes the choice
    /// back. Where one answer counts it replaces the one before, and the own
    /// words with it.
    public mutating func choose(_ label: String) {
        guard let q = question, q.options.contains(where: { $0.label == label }) else { return }
        var now = choices[q.id] ?? []
        if let i = now.firstIndex(of: label) {
            now.remove(at: i)
        } else if q.multi {
            now.append(label)
        } else {
            now = [label]
            words[q.id] = nil
        }
        choices[q.id] = now
    }

    /// Whether the question takes own words: when it says so, and when it
    /// offers nothing to choose.
    public var takesWords: Bool { question.map { $0.other || $0.options.isEmpty } ?? false }

    /// The own words for the question asked now. Where one answer counts
    /// they replace the choice.
    public var ownWords: String {
        get { question.flatMap { words[$0.id] } ?? "" }
        set {
            guard let q = question, takesWords else { return }
            words[q.id] = newValue
            if !q.multi, !newValue.trimmed.isEmpty { choices[q.id] = nil }
        }
    }

    private func given(_ q: Question) -> [String] {
        let chosen = choices[q.id] ?? [], own = (words[q.id] ?? "").trimmed
        // In the order of the question, whatever the order of the taps.
        return q.options.map(\.label).filter(chosen.contains) + (own.isEmpty ? [] : [own])
    }

    /// Whether the question asked now has an answer.
    public var isAnswered: Bool { question.map { !given($0).isEmpty } ?? false }

    /// Goes to the next question, once this one has an answer.
    public mutating func goOn() { if isAnswered, index + 1 < request.questions.count { index += 1 } }
    public mutating func goBack() { index = max(0, index - 1) }

    // Approvals and forms.

    /// A tap on one of the decisions the harness offers, as it spells them.
    /// A second one takes it back, but not from under a reason that is
    /// written: who writes one and then taps Deny means both. Another
    /// decision takes the place of the reason.
    public mutating func decide(_ d: String) {
        guard request.decisions.contains(d) else { return }
        let explained = d == declining && !why.trimmed.isEmpty
        decision = decision == d && !explained ? "" : d
        if decision != declining { why = "" }
    }

    /// Why the user says no to an approval, for a harness that passes it on.
    /// Writing one says no.
    public var reason: String {
        get { why }
        set {
            guard request.kind == .approval, takesReason, let declining else { return }
            why = newValue
            if !newValue.trimmed.isEmpty { decision = declining }
        }
    }

    /// The fields that keep the form from being sent.
    public var wrong: [String: FormProblem] {
        Dictionary(uniqueKeysWithValues: fields.compactMap { f in f.problem(values[f.name]).map { (f.name, $0) } })
    }

    // The answer.

    /// What is sent, nil while something is missing.
    public var answer: Answer? {
        var a = Answer(request: request.id, token: request.token)
        switch request.kind {
        case .question:
            for q in request.questions {
                let g = given(q)
                if g.isEmpty { return nil }
                a.answers[q.id] = g
            }
            return request.questions.isEmpty ? nil : a
        case .elicitation:
            // The harnesses spell the yes to a tool server the same.
            a.decision = decision.isEmpty && request.decisions.contains("accept") ? "accept" : decision
            guard !a.decision.isEmpty else { return nil }
            guard a.decision == "accept" else { return a }
            guard wrong.isEmpty else { return nil }
            a.content = .object(Dictionary(uniqueKeysWithValues: fields.compactMap { f in f.json(values[f.name]).map { (f.name, $0) } }))
            return a
        default:
            guard !decision.isEmpty else { return nil }
            a.decision = decision
            if decision == declining, takesReason { a.message = Self.line(why) }
            return a
        }
    }

    /// The answer nobody confirmed, when the button sends that one again: as
    /// long as the form says the same, or nothing yet, after the app was
    /// ended. Another choice is an answer of its own, and the old one is
    /// never sent in its place.
    public func again(_ answering: Answering) -> Answer? {
        guard case .notConfirmed(let last) = answering else { return nil }
        if answer == last { return last }
        // To decline a form of a tool server has a button of its own.
        guard self == RequestForm(request, harness: harness), request.kind != .elicitation || last.decision == "accept" else { return nil }
        return last
    }

    // Declining.

    /// The first decision offered that declines without cancelling the turn.
    private var declining: String? { ["deny", "decline", "denied", "cancel"].first(where: request.decisions.contains) }

    /// A question can always be declined, the others when they offer it.
    public var canDecline: Bool { request.kind == .question || declining != nil }

    /// Whether the harness passes a reason on to the model: Claude Code does,
    /// for a question and for its deny. Codex takes none.
    public var takesReason: Bool { harness == .claude && (request.kind == .question || request.kind == .approval && declining == "deny") }

    /// The answer that declines, on one line of reason where one is taken.
    public func decline(_ reason: String = "") -> Answer? {
        guard canDecline else { return nil }
        var a = Answer(request: request.id, token: request.token)
        if request.kind != .question { a.decision = declining ?? "" }
        if takesReason { a.message = Self.line(reason) }
        return a
    }

    private static func line(_ text: String) -> String { text.split(whereSeparator: \.isWhitespace).joined(separator: " ") }
}

/// One field of a tool server's form: a member of the flat object its schema
/// describes (MCP's elicitation).
public struct FormField: Hashable, Sendable, Identifiable {
    public var name: String
    /// What to call it.
    public var title: String
    public var help: String
    public var kind: Kind
    public var required: Bool
    /// What is typed is not shown.
    public var hidden: Bool
    var initial: FormValue?
    public var id: String { name }

    public enum Kind: Hashable, Sendable {
        /// `format` is the schema's: email, uri, date, date-time or "".
        case text(format: String, min: Int?, max: Int?)
        case number(whole: Bool, min: Double?, max: Double?)
        case toggle
        /// One of these, or, with `many`, any number of them.
        case choice([Option], many: Bool)
        /// Something this app has no field for: JSON is typed.
        case json
    }

    public struct Option: Hashable, Sendable {
        public var value: String
        public var title: String
    }
}

/// What was filled in. A number is what was typed.
public enum FormValue: Hashable, Sendable {
    case text(String)
    case on(Bool)
    case chosen([String])
}

/// Why a field cannot be sent as it is.
public enum FormProblem: Hashable, Sendable {
    case missing
    case tooShort(Int), tooLong(Int)
    case notANumber
    case tooSmall(Double), tooLarge(Double)
    case notThis(format: String)
}

extension FormField {
    /// Reads a schema. One that is none gives no field; the server then gets
    /// an empty object.
    static func read(_ schema: String) -> [FormField] {
        guard let data = schema.data(using: .utf8), case .object(let root)? = try? JSONDecoder().decode(JSONValue.self, from: data),
            case .object(let properties)? = root["properties"]
        else { return [] }
        let required = Set(root["required"].strings)
        // JSON objects have no order once decoded; that of the text is what
        // the server meant.
        let order = memberOrder(schema, of: "properties")
        let names = properties.keys.sorted { (order[$0] ?? .max, $0) < (order[$1] ?? .max, $1) }
        return names.map { field($0, properties[$0]!, required: required.contains($0)) }
    }

    private static func field(_ name: String, _ schema: JSONValue, required: Bool) -> FormField {
        guard case .object(let s) = schema else {
            return FormField(name: name, title: name, help: "", kind: .json, required: required, hidden: false)
        }
        var f = FormField(name: name, title: s["title"].string ?? name, help: s["description"].string ?? "", kind: .json, required: required, hidden: false)
        let preset = s["default"]
        switch s["type"].string {
        case "string":
            if let options = options(s) {
                f.kind = .choice(options, many: false)
                f.initial = preset.string.map { .chosen([$0]) }
            } else {
                f.kind = .text(format: s["format"].string ?? "", min: s["minLength"].number.map { Int($0) }, max: s["maxLength"].number.map { Int($0) })
                f.initial = preset.string.map { .text($0) }
                f.hidden = isSecret(name + " " + f.title, s)
            }
        case "number", "integer":
            f.kind = .number(whole: s["type"].string == "integer", min: s["minimum"].number, max: s["maximum"].number)
            f.initial = preset.number.map { .text($0 == $0.rounded() && abs($0) < 1e15 ? String(Int64($0)) : String($0)) }
        case "boolean":
            f.kind = .toggle
            // A switch always shows one of its two sides.
            f.initial = .on(preset == .bool(true))
        case "array":
            if case .object(let items)? = s["items"], let options = options(items) {
                f.kind = .choice(options, many: true)
                f.initial = preset.strings.isEmpty ? nil : .chosen(preset.strings)
            }
        default: break
        }
        return f
    }

    /// The ways a schema lists its choices: enum, with enumNames beside it,
    /// or oneOf and anyOf of const and title.
    private static func options(_ s: [String: JSONValue]) -> [Option]? {
        let values = s["enum"].strings
        if !values.isEmpty {
            let names = s["enumNames"].strings
            return values.enumerated().map { Option(value: $1, title: names.indices.contains($0) ? names[$0] : $1) }
        }
        for key in ["oneOf", "anyOf"] {
            guard case .array(let all)? = s[key] else { continue }
            let options = all.compactMap { o -> Option? in
                guard case .object(let m) = o, let value = m["const"].string else { return nil }
                return Option(value: value, title: m["title"].string ?? value)
            }
            if !options.isEmpty, options.count == all.count { return options }
        }
        return nil
    }

    /// A schema can say it; most do not, and a name that says so is enough.
    private static func isSecret(_ name: String, _ s: [String: JSONValue]) -> Bool {
        if s["writeOnly"] == .bool(true) || s["format"].string == "password" { return true }
        let n = name.lowercased().replacing(/[_\-]/, with: " ")
        return ["password", "passphrase", "secret", "token", "api key", "apikey", "credential"].contains(where: n.contains)
    }

    /// Whether what was filled in can be sent.
    func problem(_ value: FormValue?) -> FormProblem? {
        switch (kind, value) {
        case (.toggle, _): return nil
        case (.choice, .chosen(let c)) where !c.isEmpty: return nil
        case (_, .text(let raw)?) where !raw.trimmed.isEmpty:
            let t = raw.trimmed
            switch kind {
            case .text(let format, let min, let max):
                // A schema counts characters as Unicode scalars.
                let n = raw.unicodeScalars.count
                if let min, n < min { return .tooShort(min) }
                if let max, n > max { return .tooLong(max) }
                return Self.fits(t, format) ? nil : .notThis(format: format)
            case .number(let whole, let min, let max):
                guard let v = Double(t), v.isFinite, !whole || v == v.rounded() && abs(v) < 9e15 else { return .notANumber }
                if let min, v < min { return .tooSmall(min) }
                if let max, v > max { return .tooLarge(max) }
                return nil
            case .json: return Self.parse(t) == nil ? .notThis(format: "json") : nil
            default: return nil
            }
        default: return required ? .missing : nil
        }
    }

    private static func fits(_ t: String, _ format: String) -> Bool {
        switch format {
        case "email": t.wholeMatch(of: /[^@\s]+@[^@\s]+/) != nil
        case "uri": URL(string: t)?.scheme != nil
        case "date": WireTime(t + "T00:00:00Z") != nil
        case "date-time": WireTime(t) != nil
        default: true
        }
    }

    private static func parse(_ t: String) -> JSONValue? { try? JSONDecoder().decode(JSONValue.self, from: Data(t.utf8)) }

    /// The member as it is sent, nil for one that is left out.
    func json(_ value: FormValue?) -> JSONValue? {
        switch (kind, value) {
        case (.toggle, .on(let on)?): .bool(on)
        case (.choice(_, let many), .chosen(let c)?) where !c.isEmpty: many ? .array(c.map { .string($0) }) : .string(c[0])
        case (.text, .text(let t)?) where !t.trimmed.isEmpty: .string(t)
        case (.number, .text(let t)?): Double(t.trimmed).map { .number($0) }
        case (.json, .text(let t)?): Self.parse(t)
        default: nil
        }
    }

    /// Where each member of the object `name` of a JSON text begins. The
    /// text is known to be JSON.
    private static func memberOrder(_ text: String, of name: String) -> [String: Int] {
        let b = Array(text.utf8)
        var order: [String: Int] = [:]
        // The keys of the objects around the place, and whether a string
        // here is a key.
        var path: [String?] = [], key = "", i = 0
        while i < b.count {
            switch b[i] {
            case UInt8(ascii: "{"), UInt8(ascii: "["): path.append(key)
            case UInt8(ascii: "}"), UInt8(ascii: "]"): _ = path.popLast()
            case UInt8(ascii: "\""):
                let start = i
                i += 1
                while i < b.count, b[i] != UInt8(ascii: "\"") { i += b[i] == UInt8(ascii: "\\") ? 2 : 1 }
                var j = i + 1
                while j < b.count, [0x20, 0x09, 0x0A, 0x0D].contains(b[j]) { j += 1 }
                if j < b.count, b[j] == UInt8(ascii: ":"), i < b.count {
                    key = (try? JSONDecoder().decode(String.self, from: Data(b[start...i]))) ?? ""
                    if path.count == 2, path[1] == name, order[key] == nil { order[key] = start }
                }
            default: break
            }
            i += 1
        }
        return order
    }
}

extension JSONValue? {
    fileprivate var string: String? { if case .string(let s)? = self { s } else { nil } }
    fileprivate var number: Double? { if case .number(let n)? = self { n } else { nil } }
    fileprivate var strings: [String] {
        guard case .array(let a)? = self else { return [] }
        return a.compactMap { if case .string(let s) = $0 { s } else { nil } }
    }
}

extension String {
    fileprivate var trimmed: String { trimmingCharacters(in: .whitespacesAndNewlines) }
}
