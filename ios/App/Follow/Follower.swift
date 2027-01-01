import Foundation
import Observation
import Store
import Wire
import os

/// Keeps the Live Activity of the one conversation that is followed: the one
/// the user last wrote to, or tapped Follow for while it worked or waited.
/// An activity is about a turn. It is started here, so that its project never
/// leaves the phone; its machine updates it from then on, and the app while
/// it is open. Once the user has seen in the app how the turn ended, it goes.
@MainActor
final class Follower {
    private let center: any FollowCenter
    private weak var app: AppModel?
    /// Messages that were sent and whose turn has not been seen to begin.
    private var expected: [ConversationRef: Expected] = [:]
    /// Since when the app knows that the turn of an activity is over.
    private var over: [String: Date] = [:]
    private var followed: Set<ConversationRef> = []
    private var looking: Task<Void, Never>?

    private struct Expected {
        var at: Date
        var project: String
    }

    /// An activity as old as this is started anew when the app is open, so
    /// that iOS does not end it in the middle of a long turn.
    static let renewAfter: TimeInterval = 4 * 60 * 60
    /// A message that began no turn within this time, which a machine that
    /// starts an agent for it may need, began none.
    static var patience: TimeInterval = 40
    /// Between two turns, when a queued message follows, the conversation is
    /// done for a moment.
    static var pause: TimeInterval = 4

    init(_ center: any FollowCenter) {
        self.center = center
        center.onChange = { [weak self] in self?.changed() }
    }

    private var log: Logger { Logger(subsystem: "devtools", category: "follow") }

    // What the app tells it.

    /// Before the machines are reached: they hear of the activities with the
    /// first word of this visit, and would forget them otherwise.
    func opening(_ app: AppModel) {
        self.app = app
        tellTokens()
    }

    /// The app was opened with Face ID, and its data is there.
    func opened(_ app: AppModel) {
        self.app = app
        followed = app.source.notifications.followed
        look()
    }

    /// The user sent a message. `project` is for a conversation so new that no
    /// list has it yet.
    func sent(_ ref: ConversationRef, project: String = "") {
        guard let app else { return }
        expected[ref] = Expected(at: Date(), project: project)
        // To a machine that is not there the message waits, and so does this.
        guard app.isOnline(ref.machine) else { return }
        if let run = run(ref), !run.isOver {
            guard run.state.state != "working" else { return look() }
            let id = run.attributes.id
            over[id] = nil
            Task { await center.update(id, .init(state: "working", since: Int(Date().timeIntervalSince1970), id: id)) }
        } else {
            start(ref, "working", since: Date())
        }
        look()
    }

    /// The app has left the screen. The token of an activity that was just
    /// started has to reach its machine, or nothing would update it: gives
    /// iOS a moment to hand it over.
    func leaving() async {
        guard center.allowed else { return }
        let end = Date() + 4
        while Date() < end, runs.contains(where: { !$0.isOver && $0.token == nil && Date().timeIntervalSince($0.attributes.started) < 60 }) {
            try? await Task.sleep(for: .milliseconds(100))
        }
        tellTokens()
    }

    /// Called when anything it shows may have changed: the rows, what is
    /// followed, a token.
    func changed() {
        tellTokens()
        guard let app, app.lock.state == .open else { return }
        let now = app.source.notifications.followed
        let new = now.subtracting(followed), gone = followed.subtracting(now)
        followed = now
        for ref in gone { if let id = run(ref)?.attributes.id { Task { await center.end(id) } } }
        for ref in new where run(ref) == nil {
            // One that rests has nothing to show; it is followed all the
            // same, and a notification says when it is done.
            if let row = app.row(ref), !row.stale, let s = Self.state(row), s == "working" || s == "needs-you" { start(ref, s, since: row.since) }
        }
        look()
    }

    /// Nothing of the user's stays on the Lock Screen.
    func erase() async {
        looking?.cancel()
        (expected, over, followed) = ([:], [:], [])
        for r in runs { await center.end(r.attributes.id) }
    }

    // What it does.

    private var runs: [FollowRun] { center.runs }
    private func run(_ ref: ConversationRef) -> FollowRun? { runs.first { $0.attributes.ref == ref } }

    private func tellTokens() {
        guard let app else { return }
        let environment = PushTarget.ofThisBuild, topic = Bundle.main.bundleIdentifier ?? ""
        var all: [ConversationRef: PushActivity] = [:]
        for r in runs where !r.isOver {
            guard let token = r.token else { continue }
            all[r.attributes.ref] = .with {
                $0.id = r.attributes.id
                $0.conversation = r.attributes.conversation
                $0.token = token
                $0.environment = environment
                $0.topic = topic
            }
        }
        if app.source.activities != all { app.source.activities = all }
    }

    private func start(_ ref: ConversationRef, _ state: String, since: Date) {
        guard let app, app.lock.state == .open, center.allowed else { return }
        let project = [app.row(ref)?.project, app.place(ref).flatMap(app.worktree)?.0.name, expected[ref]?.project].compactMap { $0 }.first { !$0.isEmpty } ?? ""
        let id = Self.newID()
        let a = FollowAttributes(id: id, started: Date(), machine: ref.machine, conversation: ref.conversation, project: Self.line(project))
        do { try center.start(a, .init(state: state, since: Int(since.timeIntervalSince1970), id: id)) } catch {
            // The user may have turned them off, or iOS has too many.
            log.notice("not started: \(String(describing: error), privacy: .public)")
            return
        }
        // One conversation is followed, this one now.
        for other in runs where other.attributes.id != id { Task { await center.end(other.attributes.id) } }
        tellTokens()
    }

    /// Holds the activities against what the machines say.
    private func look() {
        looking?.cancel()
        guard let app, app.lock.state == .open else { return }
        var again: TimeInterval?
        func later(_ s: TimeInterval) { again = min(again ?? s, max(s, 0.1)) }
        let now = Date()
        for r in runs {
            let ref = r.attributes.ref, id = r.attributes.id
            guard let machine = app.machine(ref.machine) else {
                Task { await center.end(id) }
                continue
            }
            // What is not heard now is left as it is, and goes stale.
            let row = app.row(ref)
            guard machine.reach == .online, row?.stale != true, !app.source.agents.contains(where: { $0.machine == ref.machine && $0.stale }) else { continue }
            let state = row.flatMap(Self.state)
            if state == "working" || state == "needs-you", let row {
                expected[ref] = nil
                over[id] = nil
                if r.isOver || now.timeIntervalSince(r.attributes.started) > Self.renewAfter {
                    start(ref, state!, since: row.since)
                } else if r.state.state != state || r.state.since != Int(row.since.timeIntervalSince1970) {
                    Task { await center.update(id, .init(state: state!, since: Int(row.since.timeIntervalSince1970), id: id)) }
                }
                continue
            }
            if let e = expected[ref] {
                let left = Self.patience - now.timeIntervalSince(e.at)
                if left > 0 { later(left); continue }
                expected[ref] = nil
            }
            // Its turn is over, or nobody runs it, and the app shows it.
            let since = over[id] ?? now
            over[id] = since
            let left = Self.pause - now.timeIntervalSince(since)
            if left > 0, !r.isOver { later(left) } else {
                over[id] = nil
                Task { await center.end(id) }
            }
        }
        // A message that waited for its machine has begun its turn.
        for ref in expected.keys where run(ref) == nil {
            guard let row = app.row(ref), !row.stale else { continue }
            if let s = Self.state(row), s == "working" {
                start(ref, s, since: row.since)
                expected[ref] = nil
            }
        }
        if let again {
            looking = Task { [weak self] in
                try? await Task.sleep(for: .seconds(again + 0.05))
                if !Task.isCancelled { self?.look() }
            }
        }
    }

    /// The word of a row for ActivityState.state.
    private static func state(_ row: AgentRow) -> String? {
        switch row.status {
        case .working: "working"
        case .needsYou: "needs-you"
        case .failed: "failed"
        case .done, .idle: "done"
        }
    }

    private static func newID() -> String { UUID().uuidString.replacingOccurrences(of: "-", with: "").lowercased() }

    /// Foreign text on one line. An activity takes 4 KB at most.
    private static func line(_ s: String) -> String { String(s.prefix(400).split(whereSeparator: \.isWhitespace).joined(separator: " ").prefix(120)) }
}

extension FollowAttributes {
    var ref: ConversationRef { ConversationRef(machine: machine, conversation: conversation) }
}

extension PushTarget {
    /// Which of Apple's services this build gets its tokens of.
    static var ofThisBuild: PushEnvironment {
        PushEnvironment(rawValue: Bundle.main.object(forInfoDictionaryKey: "DevtoolsPushEnvironment") as? String ?? "production")
    }
}
