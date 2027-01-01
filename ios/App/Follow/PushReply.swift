import Foundation
import Store
import Wire

/// An answer that was chosen in a notification. The app is open and Face ID
/// has come: it waits for the machine, sends the answer once, with the token
/// of its question, and says so when that did not work. Nothing is sent
/// behind the user's back later: he is asked to try again.
@MainActor
final class PushReply {
    /// On their way, by the token of their question: one answer does not
    /// end another.
    private var pending: [String: (tap: PushTap, ref: ConversationRef, task: Task<Void, Never>)] = [:]
    /// How long the machine may take to be reached, over a VPN that has to
    /// wake up first.
    static var patience: Duration = .seconds(20)

    func give(_ tap: PushTap, to ref: ConversationRef, _ app: AppModel) {
        guard let r = tap.request else { return }
        let key = r.token.isEmpty ? ref.conversation + r.request : r.token
        pending[key]?.task.cancel()
        var answer = Answer(request: r.request, token: r.token)
        answer.answers = r.answers
        answer.decision = r.decision
        let task = Task { [weak self] in
            let problem = await Self.send(answer, tap, ref, app)
            guard let self, !Task.isCancelled else { return }
            pending[key] = nil
            if let problem { app.alert = said(problem, tap, ref, app) }
        }
        pending[key] = (tap, ref, task)
    }

    /// The app is left. An answer that is still on its way is not sent
    /// later; the user finds that out when he comes back.
    func leaving(_ app: AppModel) {
        let all = pending.values.sorted { $0.tap.target.conversation < $1.tap.target.conversation }
        pending = [:]
        for p in all { p.task.cancel() }
        guard all.count > 1 else {
            if let p = all.first { wasLeft(p.tap, p.ref, app) }
            return
        }
        app.alert = .init(title: "Not confirmed", text: "You left before your answers had arrived. You chose \(all.map { "“\(Self.words($0.tap))”" }.formatted(.list(type: .and).locale(Locale(identifier: "en")))).") { [weak self, weak app] in
            if let app { for p in all { self?.give(p.tap, to: p.ref, app) } }
        }
    }

    /// Says that an answer was not given, and offers to give it.
    func wasLeft(_ tap: PushTap, _ ref: ConversationRef, _ app: AppModel) {
        app.alert = said(.init(title: "Not confirmed", text: "You left before \(app.name(ref.machine)) had your answer."), tap, ref, app)
    }

    private struct Trouble {
        var title: String
        var text: String
        var again = true
    }

    private func said(_ t: Trouble, _ tap: PushTap, _ ref: ConversationRef, _ app: AppModel) -> AppModel.Problem {
        var p = AppModel.Problem(title: t.title, text: t.text + " You chose “\(Self.words(tap))”.")
        // The token keeps the same answer from being given twice.
        if t.again { p.again = { [weak self, weak app] in if let app { self?.give(tap, to: ref, app) } } }
        return p
    }

    private static func words(_ tap: PushTap) -> String {
        let a = tap.answer ?? ""
        return String((tap.target.question.isEmpty ? AnswerWords.decision(a) : AnswerWords.option(a).label).prefix(200))
    }

    private static func send(_ answer: Answer, _ tap: PushTap, _ ref: ConversationRef, _ app: AppModel) async -> Trouble? {
        let machine = app.name(ref.machine), end = ContinuousClock.now + patience
        // Its state after the answer is read from it.
        let model = app.source.conversation(ref)
        while !app.isOnline(ref.machine) {
            if case .needsYou(let e)? = app.machine(ref.machine)?.reach { return .init(title: "Not sent", text: "\(machine): \(Say.link(e))") }
            guard ContinuousClock.now < end, !Task.isCancelled else { return .init(title: "Not sent", text: "\(machine) is not reachable. If it is asleep, wake it there.") }
            try? await Task.sleep(for: .milliseconds(150))
        }
        guard !Task.isCancelled else { return nil }
        // Also a free channel may take its time.
        await app.source.answer(ref, answer, by: end)
        return switch model.answering {
        case .superseded: .init(title: "Not used", text: "The question was answered elsewhere, or asked anew. Nothing was answered now.", again: false)
        case .closed: .init(title: "The question is closed", text: "Your answer closed it, or one given at the desk.", again: false)
        case .notConfirmed: .init(title: "Not confirmed", text: "The connection ended before \(machine) said that it has your answer. The same one cannot answer twice.")
        case .refused(let e): .init(title: "Not sent", text: Say.link(e))
        case .none, .sending, .answered: nil
        }
    }
}
