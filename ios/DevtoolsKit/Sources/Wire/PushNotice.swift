import CryptoKit
import Foundation

/// How a notification reads once its payload is open, and what it hands to
/// the app when it is tapped. The extension writes it, the app reads it.
public struct PushNotice: Hashable, Sendable {
    public var title: String
    public var subtitle: String
    public var body: String
    /// The labels of its buttons, at most three. A button opens the app.
    public var buttons: [String]
    /// Whether an answer in the user's own words is offered beside them.
    public var reply: Bool
    /// Groups the notifications of a conversation.
    public var thread: String
    public var target: Target

    /// What the notification is about, as it lies in `userInfo`.
    public struct Target: Codable, Hashable, Sendable {
        /// The machine's device id (PairedMachine.id).
        public var machine: String
        public var conversation: String
        /// The pane, for an agent without a conversation.
        public var pane: String
        public var kind: String
        /// The open request, when the push told it.
        public var request = ""
        public var token = ""
        public var question = ""
        public var options: [String] = []
    }

    static let maxLine = 120

    /// `showsQuestions` is the user's choice (PushInbox.Contents). While it
    /// is off, nothing but the project is told: no branch, no title, and no
    /// button either, whose labels are the agent's words.
    public init(_ p: PushPayload, showsQuestions: Bool) {
        target = .init(machine: p.device, conversation: p.conversation, pane: p.pane, kind: p.kind.rawValue)
        thread = p.conversation.isEmpty ? p.device + "/" + p.pane : p.conversation
        let project = line(p.project.isEmpty ? p.machine : p.project)
        subtitle = ""
        buttons = []
        reply = false
        let told: String
        switch p.kind {
        case .question:
            title = "\(project) needs you"
            body = "Has a question"
            told = p.question?.text ?? ""
        case .failed:
            title = "\(project) failed"
            body = "The turn ended with an error"
            told = p.error
        case .done:
            title = "\(project) is done"
            body = "Finished its turn"
            told = p.final
        case .test:
            title = "Test from \(line(p.machine))"
            body = "Notifications from this machine arrive."
            told = ""
        default:
            // A later machine tells something this build has no word for.
            title = project
            body = "Something happened"
            told = ""
        }
        if let q = p.question, p.kind == .question {
            target.request = q.request
            target.token = q.token
            target.question = q.id
            // Without a token an answer could reach a later question.
            // Without buttons the labels are kept from the notification too,
            // which iOS stores.
            if showsQuestions, !q.token.isEmpty, !q.multi, !q.more, (1...3).contains(q.options.count) {
                target.options = q.options
                buttons = q.options.map { line(q.id.isEmpty ? AnswerWords.decision($0) : AnswerWords.option($0).label) }
                // An approval takes one of its decisions and no words.
                reply = !q.id.isEmpty
            }
        }
        guard showsQuestions, p.kind != .test else { return }
        if !p.worktree.isEmpty { subtitle = line(p.worktree) + (p.machine.isEmpty ? "" : " on " + line(p.machine)) }
        let words = text(told)
        if !words.isEmpty { body = words }
        // What each answer means stands above the buttons.
        if let q = p.question, q.details.count == buttons.count {
            for (label, detail) in zip(buttons, q.details.map { line($0, 200) }) where !detail.isEmpty { body += "\n\(label): \(detail)" }
        }
    }

    /// The identifiers of the actions, as the category names them.
    public static let replyAction = "reply"
    public static func optionAction(_ index: Int) -> String { "option-\(index)" }
    static let key = "devtools"

    /// The category whose buttons these are: the same buttons give the same
    /// name, so that one notification never changes the buttons of another.
    /// "" when there are none.
    public var category: String {
        buttons.isEmpty ? "" : Self.categoryPrefix + Data(SHA256.hash(data: Data((buttons + [reply ? "r" : ""]).joined(separator: "\0").utf8)).prefix(16)).hex
    }
    public static let categoryPrefix = "answer-"

    /// What the notification keeps for a tap. `key` is the one pushes are
    /// encrypted for (PushVault), which the app and its extension have and
    /// nobody else: with it the extension vouches for the target.
    public func userInfo(_ key: Curve25519.KeyAgreement.PrivateKey) -> [String: String] {
        guard let d = try? JSONEncoder().encode(target) else { return [:] }
        return [Self.key: (Data(HMAC<SHA256>.authenticationCode(for: d, using: Self.vouching(key))) + d).base64EncodedString()]
    }

    fileprivate static func vouching(_ key: Curve25519.KeyAgreement.PrivateKey) -> SymmetricKey {
        HKDF<SHA256>.deriveKey(inputKeyMaterial: SymmetricKey(data: key.rawRepresentation), info: Data("devtools-tap-1".utf8), outputByteCount: 32)
    }
}

/// What the notification extension shows for a push, whatever came with it:
/// nothing is taken from the notification itself, since whoever has a push
/// key and the token can write anything into one.
public struct PushShown: Hashable, Sendable {
    public var title = "devtools"
    public var subtitle = ""
    public var body = "An agent needs you"
    public var thread = ""
    /// nil leaves the number on the app's icon.
    public var badge: Int?
    /// For a tap; empty when it only opens the app.
    public var userInfo: [String: String] = [:]
    /// What was opened, for its buttons.
    public var notice: PushNotice?

    /// For one that cannot be opened, or not in time.
    public static let generic = PushShown()

    private init() {}

    /// Opens the push whose members are `userInfo`, once; `directory` is
    /// that of the app group. Throws why it stays `generic`.
    public init(opening userInfo: [AnyHashable: Any], vault: PushVault, directory: URL?, now: Date = Date()) throws {
        var members = userInfo
        members["aps"] = nil
        guard JSONSerialization.isValidJSONObject(members) else { throw PushError.sealed }
        let push = try JSONDecoder().decode(SealedPush.self, from: JSONSerialization.data(withJSONObject: members))
        guard let key = try vault.key(), let directory else { throw NoSharedPlace() }
        let (payload, contents) = try PushInbox(directory: directory).admit(push, key: key, machines: vault.machines(), now: now)
        let notice = PushNotice(payload, showsQuestions: contents.showsQuestions)
        title = notice.title
        subtitle = notice.subtitle
        body = notice.body
        thread = notice.thread
        badge = contents.badge
        self.userInfo = notice.userInfo(key)
        self.notice = notice
    }

    struct NoSharedPlace: Error {}
}

/// What the user did with a notification.
public struct PushTap: Hashable, Sendable {
    public var target: PushNotice.Target
    /// The label of the option chosen, or the own words; nil when the
    /// notification itself was tapped.
    public var answer: String?

    /// From what iOS hands the app: `userInfo` of the notification, the
    /// identifier of the action and the text of a reply. nil for a
    /// notification the extension did not vouch for with `key`: one it could
    /// not open, or never saw, has nothing to go to.
    public init?(userInfo: [AnyHashable: Any], action: String, text: String?, key: Curve25519.KeyAgreement.PrivateKey?) {
        guard let key, let s = userInfo[PushNotice.key] as? String, let all = Data(base64Encoded: s), all.count > SHA256.byteCount else { return nil }
        let code = Data(all.prefix(SHA256.byteCount)), d = Data(all.dropFirst(SHA256.byteCount))
        guard HMAC<SHA256>.isValidAuthenticationCode(code, authenticating: d, using: PushNotice.vouching(key)),
            let target = try? JSONDecoder().decode(PushNotice.Target.self, from: d)
        else { return nil }
        self.target = target
        if action == PushNotice.replyAction {
            answer = text.flatMap { $0.isEmpty ? nil : $0 }
        } else if let i = target.options.indices.first(where: { PushNotice.optionAction($0) == action }) {
            answer = target.options[i]
        }
    }

    /// The request that answers, nil when there is nothing to answer with.
    /// It goes out after Face ID and carries the token, so that it can only
    /// reach the question it was made for.
    public var request: AIAnswer? {
        guard let answer, !target.token.isEmpty else { return nil }
        return .with {
            $0.request = target.request
            $0.token = target.token
            if target.question.isEmpty { $0.decision = answer } else { $0.answers = [target.question: [answer]] }
        }
    }
}

/// Foreign text on one line, without control characters and without those
/// that turn the direction of what follows them.
private func line(_ s: String, _ most: Int = PushNotice.maxLine) -> String {
    let t = plain(s, keeping: []).split(whereSeparator: \.isWhitespace).joined(separator: " ")
    return t.count <= most ? t : t.prefix(most - 1) + "…"
}

private func text(_ s: String) -> String {
    plain(s, keeping: ["\n"]).trimmingCharacters(in: .whitespacesAndNewlines)
}

private func plain(_ s: String, keeping: Set<Unicode.Scalar>) -> String {
    var out = String.UnicodeScalarView()
    for c in s.unicodeScalars {
        if keeping.contains(c) {
            out.append(c)
        } else if c.value < 0x20 || (0x7F...0x9F).contains(c.value) {
            out.append(" ")
        } else if !(0x202A...0x202E).contains(c.value), !(0x2066...0x2069).contains(c.value) {
            out.append(c)
        }
    }
    return String(out)
}
