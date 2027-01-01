import Foundation
import Observation
import Wire

/// All the app knows of one machine: what its server and its conversations
/// last said, on the disk too, and the messages that wait for it. It
/// connects between `start` and `stop`.
@MainActor
@Observable
final class MachineStore {
    /// What is kept for the time without a connection.
    struct Known: Codable {
        var agents: [ServerAgent] = []
        var hosts: [OutsideHost] = []
        var details: [String: Detail] = [:]
        var entries: [CatalogEntry] = []
        var git: [String: GitStatus] = [:]
        var info: InfoReply?
        var server: ServerWelcome?
        var seen: Date?
        /// The last `revision` of push.set.
        var revision: Int64 = 0
        /// What runs each conversation, as far as it was heard. A file of
        /// an earlier version has none.
        var harnesses: [String: HarnessName]?
    }

    /// What a conversation said of itself for its row in the list.
    struct Detail: Codable, Hashable {
        /// The status and its time it was asked for: with another one it is
        /// asked again.
        var key: String
        var request: OpenRequest?
        var before = ""
        var outcome = ""
        var failed = false
        var parent = ""
    }

    let machine: PairedMachine
    let link: any MachineLink
    let changed = Gate()
    private(set) var known = Known()
    private(set) var status = LinkStatus.idle
    /// The messages of each conversation that are on their way.
    private(set) var messages: [String: [StoredMessage]] = [:]
    /// The answers given, by conversation, each with the key of its request.
    private(set) var answers: [String: (request: String, state: Answering)] = [:]

    @ObservationIgnored weak var source: LiveSource?
    @ObservationIgnored let disk: Disk
    @ObservationIgnored let pace: Pace
    @ObservationIgnored let now: () -> Date
    /// Whether the server's state is live.
    private(set) var hasServer = false
    @ObservationIgnored private var tasks: [Task<Void, Never>] = []
    /// What was asked for last, `start` or `stop`.
    @ObservationIgnored private var on = false
    /// The end of the last visit, while it is under way.
    @ObservationIgnored private var stopping: Task<Void, Never>?
    @ObservationIgnored private var fetching: Set<String> = []
    /// The questions to look at again.
    @ObservationIgnored private var due: Set<String> = []
    /// The details that failed since the last look.
    @ObservationIgnored private var tried: Set<String> = []
    @ObservationIgnored private var offline = false
    @ObservationIgnored private var loaded = false
    /// The projects are to be asked for once the server is there: nobody
    /// has yet, or the last scan did not come to its end.
    @ObservationIgnored private var scanDue = true
    @ObservationIgnored private var scans = 0
    /// How often the machine said that its server is there.
    @ObservationIgnored private var arrivals = 0
    @ObservationIgnored private var pushing = false
    @ObservationIgnored private var pushDue = false
    /// Opens whenever a push.set is over.
    @ObservationIgnored private let pushed = Gate()
    @ObservationIgnored private var saver: Task<Void, Never>?
    @ObservationIgnored private var probed: [HarnessInfo]?

    init(_ machine: PairedMachine, link: any MachineLink, disk: Disk, pace: Pace, now: @escaping () -> Date) {
        self.machine = machine
        self.link = link
        self.disk = disk
        self.pace = pace
        self.now = now
    }

    var isOnline: Bool { if case .online = status { true } else { false } }

    /// Why it cannot be reached now.
    var trouble: LinkError {
        switch status {
        case .offline(let e, _), .stopped(let e): e
        default: .notReachable
        }
    }

    // Coming and going.

    /// Reads the cache, once.
    func load() {
        guard !loaded else { return }
        loaded = true
        if let k = disk.read(Known.self, "known.json") { known = k }
        for name in disk.at("outbox").names() where name.hasSuffix(".json") {
            let id = String(name.dropLast(5))
            guard Disk.isID(id), var all = disk.at("outbox").read([StoredMessage].self, name), !all.isEmpty else { continue }
            for i in all.indices {
                switch all[i].outgoing.step {
                case .uploading: all[i].outgoing.step = .waiting
                // The transcript shows it by now, or never will.
                case .taken: all[i].outgoing.step = .taken(ref: "")
                default: break
                }
            }
            all.removeAll { $0.outgoing.step == .taken(ref: "") }
            messages[id] = all
        }
        prune()
    }

    /// Keeps the newest conversations, and the photos of the messages alone.
    private func prune() {
        let conversations = disk.at("conversations")
        for name in conversations.names().dropFirst(50) { conversations.remove(name) }
        let used = Set(messages.values.joined().flatMap(\.photos).map(\.file)), photos = disk.at("photos")
        for name in photos.names() where !used.contains(name) { photos.remove(name) }
    }

    func start() async {
        guard !isRetired else { return }
        on = true
        load()
        // Two visits never overlap, and the one that was asked for last is
        // what counts, however long the end of the one before took.
        while let s = stopping { await s.value }
        guard on, !isRetired, tasks.isEmpty else { return }
        offline = false
        scanDue = true
        tried = []
        let link = link
        tasks = [
            Task { [weak self] in
                for await s in await link.statuses() { self?.heard(s) }
            },
            Task { [weak self] in
                for await s in await link.serverStates() { self?.heard(s) }
            },
            Task { [weak self] in
                while !Task.isCancelled, let pause = self?.pace.recheck {
                    try? await Task.sleep(for: pause)
                    if !Task.isCancelled { self?.look(again: true) }
                }
            },
        ]
        await link.start()
        for id in messages.keys where messages[id]!.contains(where: \.isDue) { source?.model(ref(id)).kick() }
    }

    func stop() async {
        on = false
        if stopping == nil {
            for t in tasks { t.cancel() }
            tasks = []
            stopping = Task {
                await end()
                stopping = nil
            }
        }
        await stopping?.value
    }

    private func end() async {
        // What the app set as it was left, the token of a Live Activity say,
        // is told still: without it nothing would update that.
        let end = ContinuousClock.now + pace.lastWord
        while pushing, isOnline, ContinuousClock.now < end { await pushed.wait(atMost: end - .now) }
        if isOnline { known.seen = now() }
        status = .idle
        hasServer = false
        fetching = []
        probed = nil
        changed.open()
        save()
        await link.stop()
    }

    /// Its machine was forgotten, or has another store now: nothing starts it
    /// any more, whoever still holds it, and it hangs up.
    func retire() {
        isRetired = true
        Task { await stop() }
    }
    @ObservationIgnored private var isRetired = false

    /// Whether the user is there. From the moment the app is left, or locked,
    /// nothing is asked of a machine any more, but for the last word of what
    /// this phone wants from it (push.set).
    var mayAsk: Bool { source?.isOpen() ?? true }

    /// Writes what it knows for the last time: its files get another name.
    func leave() {
        save()
        isWiped = true
    }

    /// Nothing more is written.
    @ObservationIgnored private(set) var isWiped = false

    /// Forgets everything of the machine, on the disk too.
    func wipe() {
        isWiped = true
        saver?.cancel()
        saver = nil
        known = Known()
        messages = [:]
        answers = [:]
        disk.removeAll()
    }

    private func heard(_ s: LinkStatus) {
        let was = isOnline
        status = s
        switch s {
        case .online(let info, let server):
            offline = false
            known.info = info
            known.server = server ?? known.server
            known.seen = now()
            if !was {
                tried = []
                // What failed for want of a connection may be tried now.
                answers = answers.filter { if case .refused = $0.value.state { false } else { true } }
                pushDue = true
            }
            push()
            if server != nil { arrivals += 1 }
            if scanDue, scans == 0, server != nil { Task { await refreshProjects() } }
            look(again: false)
        case .offline:
            if was { known.seen = now() }
            offline = true
            hasServer = false
        case .stopped(let e):
            if was { known.seen = now() }
            offline = true
            hasServer = false
            if case .phone(code: "revoked", _) = e {
                wipe()
                source?.wipe(machine.id)
            }
        case .idle, .connecting:
            hasServer = false
        }
        changed.open()
        saveSoon()
        source?.rebuild()
    }

    /// What the server shows, nil while nothing is heard of it.
    private(set) var shown: ServerState?

    private func heard(_ s: ServerState?) {
        hasServer = s != nil
        shown = s
        if let s {
            known.seen = now()
            known.agents = s.agents.values.sorted { $0.pane < $1.pane }
            known.hosts = s.hosts.values.sorted { $0.conversation < $1.conversation }
            let there = Set(known.agents.map(\.conversation) + known.hosts.map(\.conversation))
            known.details = known.details.filter { there.contains($0.key) }
            known.harnesses = known.harnesses?.filter { there.contains($0.key) }
            for h in known.hosts { runs(h.conversation, h.harness) }
            for a in seen where a.status == .done || a.status == .idle { answers[a.conversation] = nil }
            for id in there { source?.held(ref(id))?.hostMayBeThere() }
            look(again: false)
        }
        changed.open()
        saveSoon()
        source?.rebuild()
    }

    func ref(_ conversation: String) -> ConversationRef { ConversationRef(machine: machine.id, conversation: conversation) }

    // The rows.

    var row: MachineRow {
        let reach: Reach =
            switch status {
            case .online: .online
            case .stopped(let e): .needsYou(e)
            case .offline(_, let since): .notReachable(since: known.seen ?? since)
            // While it is dialled again it stays what it was.
            case .idle, .connecting: offline ? .notReachable(since: known.seen ?? now()) : .connecting
            }
        return MachineRow(id: machine.id, name: machine.name, reach: reach, info: known.info, server: known.server, seen: known.seen)
    }

    /// An agent of a pane and a host outside every pane, alike.
    private struct Seen {
        var conversation, pane, session, title, cwd: String
        var kind: AgentKind
        var status: AgentStatus
        var since: Int64
        var outside: Bool
        var key: String { "\(status.rawValue) \(since)" }
        /// Whether the conversation has more to say than the server: a
        /// question, or how the last turn ended. The server never calls a
        /// host outside its panes done, so that one is asked when idle.
        var says: Bool { !conversation.isEmpty && (status == .blocked || status == .done || outside && status == .idle) }
    }

    /// Each conversation once, though a second pane may show it too.
    private var seen: [Seen] {
        var out = known.agents.map {
            Seen(conversation: $0.kind == .ai ? $0.conversation : "", pane: $0.pane, session: $0.session, title: $0.title, cwd: $0.cwd, kind: $0.kind, status: $0.status, since: $0.since, outside: false)
        }
        out += known.hosts.map {
            Seen(conversation: $0.conversation, pane: "", session: "", title: $0.title, cwd: $0.cwd, kind: .ai, status: $0.status, since: $0.since, outside: true)
        }
        var had: Set<String> = []
        return out.filter { $0.conversation.isEmpty || had.insert($0.conversation).inserted }
    }

    var rows: [AgentRow] {
        seen.map { a in
            // What was said of another question or turn is not of this one.
            let detail = known.details[a.conversation].flatMap { $0.key == a.key ? $0 : nil }, answer = answers[a.conversation]
            let status: RowStatus =
                switch a.status {
                // The answer is there; the server says so a moment later.
                case .blocked: answer?.state == .answered && detail?.request == nil ? .working : .needsYou
                case .working: .working
                default: detail?.failed == true ? .failed : a.status == .done ? .done : .idle
                }
            let place = place(a.cwd)
            var row = AgentRow(
                id: a.conversation.isEmpty ? machine.id + "/" + a.pane : a.conversation, machine: machine.id, pane: a.pane, session: a.session,
                conversation: a.conversation.isEmpty ? nil : ref(a.conversation), kind: a.kind, status: status, title: a.title,
                project: place.project, branch: place.branch, cwd: a.cwd, since: Date(timeIntervalSince1970: Double(a.since) / 1000))
            row.stale = !hasServer
            row.answering = answer?.state ?? .none
            row.parent = detail?.parent ?? ""
            row.harness =
                switch a.kind {
                case .claude: .claude
                case .codex: .codex
                default: known.harnesses?[a.conversation]
                }
            if a.status == .blocked {
                row.request = detail?.request
                row.before = detail?.before ?? ""
            } else if status != .working {
                row.outcome = detail?.outcome ?? ""
            }
            return row
        }
    }

    /// The project and the branch of a directory: as the catalog has them,
    /// else its last two names, as worktrees lie in their projects.
    private func place(_ cwd: String) -> (project: String, branch: String) {
        let inside = known.entries.filter { cwd == $0.path || cwd.hasPrefix($0.path + "/") }
        if let e = inside.max(by: { $0.path.utf8.count < $1.path.utf8.count }) {
            let branch = known.git[e.path]?.branch ?? ""
            return (e.project, branch.isEmpty ? e.worktree : branch)
        }
        let parts = cwd.split(separator: "/")
        return (parts.dropLast().last.map(String.init) ?? "", parts.last.map(String.init) ?? "")
    }

    /// Bookmarks are left out: work cannot be started in one.
    var projects: [ProjectRow] {
        var out: [ProjectRow] = []
        for e in known.entries where e.kind != "bookmark" {
            let tree = WorktreeRow(name: e.worktree.isEmpty ? e.label : e.worktree, path: e.path, git: known.git[e.path])
            if let i = out.firstIndex(where: { $0.root == e.root && $0.name == e.project }) {
                out[i].worktrees.append(tree)
            } else {
                out.append(ProjectRow(machine: machine.id, root: e.root, name: e.project, worktrees: [tree]))
            }
        }
        return out
    }

    /// Without the server, or when it goes meanwhile, the scan is made once
    /// it is back.
    func refreshProjects() async {
        scanDue = true
        scans += 1
        defer { scans -= 1 }
        while isOnline {
            let before = arrivals
            if await scan() { return }
            // The server that was missed may have come by now, and is not
            // announced again.
            if arrivals == before { return }
        }
    }

    /// One scan. False when it did not come to its end.
    private func scan() async -> Bool {
        var entries: [CatalogEntry] = [], git: [String: GitStatus] = [:]
        // The first scan shows its rows as they come; a later one replaces
        // them at its end.
        let first = known.entries.isEmpty
        do {
            for try await u in await link.catalog() {
                switch u {
                case .entries(let e): entries += e
                case .git(let path, let g): git[path] = g
                // One root that cannot be read does not end the scan.
                case .failed: break
                }
                if first {
                    known.entries = entries
                    known.git = git
                    source?.rebuild()
                }
            }
        } catch {
            return false
        }
        guard isOnline else { return false }
        scanDue = false
        known.entries = entries
        known.git = git
        saveSoon()
        source?.rebuild()
        return true
    }

    /// Adds a worktree that was made just now, before the next scan.
    func added(worktree: WorktreeAdd.Reply, project: ProjectRow) {
        guard !known.entries.contains(where: { $0.path == worktree.path }) else { return }
        known.entries.append(
            .with {
                $0.kind = "worktree"; $0.project = project.name; $0.root = project.root; $0.path = worktree.path
                $0.worktree = worktree.path.split(separator: "/").last.map(String.init) ?? worktree.branch
                $0.label = project.name + "/" + $0.worktree
            })
        known.git[worktree.path] = .with { $0.branch = worktree.branch }
        source?.rebuild()
    }

    // What the conversations say of themselves.

    /// Asks the conversations whose rows need more than the server says. A
    /// conversation that is open tells it by itself.
    private func look(again: Bool) {
        guard isOnline, hasServer else { return }
        if again {
            tried = []
            due.formUnion(seen.filter { $0.status == .blocked }.map(\.conversation))
        }
        for a in seen where a.says && !fetching.contains(a.conversation) {
            let id = a.conversation
            if let model = source?.held(ref(id)), model.isLive {
                if known.details[id]?.key != a.key, a.status == .blocked { told(id, model.state) }
                if a.status == .blocked { continue }
            }
            if known.details[id]?.key == a.key && !due.contains(id) || tried.contains(id + a.key) { continue }
            guard fetching.count < 2 else { return }
            due.remove(id)
            fetching.insert(id)
            Task {
                let detail = await ask(a)
                guard fetching.remove(id) != nil else { return }
                if let detail {
                    put(detail, id)
                } else {
                    tried.insert(id + a.key)
                }
                look(again: false)
            }
        }
    }

    private func put(_ detail: Detail, _ id: String) {
        var detail = detail
        if let r = detail.request {
            if let a = answers[id] {
                if a.request != r.key {
                    answers[id] = nil
                } else if a.state == .answered {
                    // The state was taken before the answer arrived.
                    detail.request = nil
                }
            }
        } else if let a = answers[id], case .notConfirmed = a.state {
            answers[id] = (a.request, .closed)
        }
        guard known.details[id] != detail else { return }
        known.details[id] = detail
        saveSoon()
        source?.rebuild()
    }

    /// Takes over what an open conversation shows.
    func told(_ id: String, _ state: ConversationState) {
        // How a finished turn ended is asked for; see `look`.
        guard let a = seen.first(where: { $0.conversation == id }), a.status == .blocked else { return }
        var d = Detail(key: a.key)
        d.request = state.requests.first
        d.before = state.lastWords
        put(d, id)
    }

    /// Somebody said what runs the conversation.
    func runs(_ id: String, _ harness: HarnessName) {
        guard !harness.rawValue.isEmpty, known.harnesses?[id] != harness else { return }
        known.harnesses = (known.harnesses ?? [:]).merging([id: harness]) { $1 }
        saveSoon()
        source?.rebuild()
    }

    /// nil when it could not be asked.
    private func ask(_ a: Seen) async -> Detail? {
        var d = Detail(key: a.key)
        do {
            let relay = try await link.relay(to: a.conversation)
            defer { Task { await relay.close() } }
            runs(a.conversation, relay.welcome.harness)
            if a.status == .blocked {
                for await u in await relay.updates(limit: 5, bytes: 131_072) {
                    guard case .state(let s, _, _) = u else {
                        if case .ended = u { return nil }
                        continue
                    }
                    d.request = s.requests.first
                    d.before = s.lastWords
                    return d
                }
                return nil
            }
            let t = try await relay.ask(AITurn())
            d.failed = t.turn_status == .failed
            d.outcome = (d.failed ? t.err : t.final_message).start
            return d
        } catch LinkError.phone(code: "no-host", _) {
            guard let r = try? await call(.with { $0.conversation = a.conversation; $0.limit = 1 } as Items) else { return nil }
            d.parent = r.conversation.parent
            runs(a.conversation, r.conversation.harness)
            if let t = r.conversation.last_turn {
                d.failed = t.status == .failed
                d.outcome = (d.failed ? t.err : t.final).start
            }
            return d
        } catch LinkError.refused(code: "no-turn", _) {
            return d
        } catch {
            return nil
        }
    }

    // Answers.

    /// Answers a request once. It needs a connection now and is never kept
    /// for later.
    func answer(_ id: String, _ answer: Answer, by end: ContinuousClock.Instant? = nil) async {
        let last = end ?? .now + pace.answer
        let key = answer.token.isEmpty ? answer.request : answer.token
        var again = false
        if let a = answers[id], a.request == key {
            if a.state == .sending || a.state == .answered { return }
            if case .notConfirmed = a.state { again = true }
        }
        set(id, key, .sending)
        let end: Answering
        do {
            try await deliver(id, answer, by: last)
            end = .answered
            if known.details[id]?.request?.key == key { known.details[id]?.request = nil }
        } catch LinkError.refused(code: "superseded", _) {
            end = again ? .closed : .superseded
        } catch {
            let e = LinkError.wrap(error)
            // An answer without a token may reach another request the second
            // time; it can be given again all the same, and is then held
            // against what is open.
            end = e.isUncertain ? .notConfirmed(answer) : .refused(e)
        }
        guard let a = answers[id], a.request == key else { return }
        set(id, key, end)
        // What waits now: nothing, or the next question.
        if source?.held(ref(id))?.isLive != true, end != .refused(.notSent) {
            look(again: true)
        }
    }

    private func set(_ id: String, _ key: String, _ state: Answering) {
        answers[id] = (key, state)
        source?.rebuild()
    }

    /// Opens a relay for an answer. All of them may be in use: once `end` has
    /// come nobody waits for the answer any more, and it does not go.
    private func relay(to id: String, by end: ContinuousClock.Instant) async throws -> any ConversationRelay {
        let link = link
        let opening = Task { try await link.relay(to: id) }
        let late = Task {
            try await Task.sleep(until: end)
            opening.cancel()
        }
        defer { late.cancel() }
        let relay = try await withTaskCancellationHandler { try await opening.value } onCancel: { opening.cancel() }
        guard ContinuousClock.now < end, !Task.isCancelled, mayAsk else {
            await relay.close()
            throw LinkError.notSent
        }
        return relay
    }

    private func deliver(_ id: String, _ answer: Answer, by end: ContinuousClock.Instant) async throws {
        guard isOnline, !Task.isCancelled else { throw LinkError.notSent }
        guard mayAsk else { throw LinkError.locked }
        var ask = AIAnswer.with {
            $0.request = answer.request
            $0.answers = answer.answers
            $0.decision = answer.decision
            $0.content = answer.content
            $0.message = answer.message
        }
        if let model = source?.held(ref(id)), let relay = model.liveRelay {
            if model.features.contains(.requestToken), !answer.token.isEmpty {
                ask.token = answer.token
            } else if !model.state.requests.contains(where: { $0.id == answer.request && $0.token == answer.token }) {
                throw LinkError.refused(code: "superseded", text: "")
            }
            _ = try await relay.ask(ask)
            return
        }
        // Without a token only the open conversation knows what it answers.
        guard !answer.token.isEmpty else { throw LinkError.unsupported }
        let relay = try await relay(to: id, by: end)
        defer { Task { await relay.close() } }
        guard relay.welcome.features.contains(.requestToken) else { throw LinkError.unsupported }
        ask.token = answer.token
        _ = try await relay.ask(ask)
    }

    /// The request that is open now in an open conversation.
    func requests(_ id: String, _ open: [OpenRequest]) {
        guard let a = answers[id] else { return }
        if open.contains(where: { $0.key == a.request }) { return }
        if let next = open.first, next.key != a.request {
            answers[id] = nil
        } else if case .notConfirmed = a.state {
            answers[id] = (a.request, .closed)
        }
        source?.rebuild()
    }

    // Calls.

    /// One call. Throws at once when the machine lacks the method.
    func call<C: CallRequest>(_ request: C) async throws -> C.Reply {
        guard isOnline else { throw LinkError.notSent }
        guard mayAsk || C.self == PushSet.self else { throw LinkError.locked }
        guard row.offers(C.self) else { throw LinkError.unsupported }
        return try await link.call(request)
    }

    /// One call that may be repeated: when its reply is lost, it is asked
    /// again once the machine is back, twice at most. Only for the requests
    /// a machine tells from their repeats (ios/README.md, "Errors").
    func repeating<C: CallRequest>(_ request: C) async throws -> C.Reply {
        let clock = ContinuousClock()
        var lost = 0, end = clock.now
        while true {
            do {
                return try await call(request)
            } catch LinkError.replyLost {
                lost += 1
                end = clock.now + pace.reconnect
            } catch let e as LinkError where lost > 0 {
                // This one was not done, and that says nothing of an earlier
                // one: what is refused may have been done already, or be under
                // way.
                if case .refused(let code, _) = e, code != "busy" { throw LinkError.replyLost }
            }
            guard lost < 3, clock.now < end else { throw LinkError.replyLost }
            await changed.wait(atMost: pace.retry)
            guard await isBack(until: end) else { throw LinkError.replyLost }
        }
    }

    /// Waits for the machine to be reached again. False when it is not, or
    /// the app is locked.
    private func isBack(until end: ContinuousClock.Instant) async -> Bool {
        while !isOnline {
            let left = end - ContinuousClock.now
            guard left > .zero, !Task.isCancelled, !tasks.isEmpty else { return false }
            await changed.wait(atMost: left)
        }
        return true
    }

    /// The harnesses with their models, asked once for each visit.
    func harnesses() async throws -> [HarnessInfo] {
        if let probed { return probed }
        let r = try await call(Info.with { $0.probe = true })
        probed = r.harnesses
        return r.harnesses
    }

    // Pushes.

    func pushChanged() {
        pushDue = true
        push()
    }

    /// Asks for a test push once the machine knows this phone's token: a
    /// push.set that is under way, or due, goes first.
    func testPush() async throws -> Delivery {
        push()
        while pushing { await pushed.wait(atMost: .seconds(Double(PushSet.seconds))) }
        return try await call(PushTest()).delivery
    }

    /// Says all this phone wants from the machine (push.set), again after
    /// each connection and each change.
    private func push() {
        guard pushDue, !pushing, isOnline, let source, row.offers(PushSet.self) else { return }
        pushing = true
        pushDue = false
        known.revision = max(known.revision + 1, Int64(now().timeIntervalSince1970 * 1000))
        var want = PushSet()
        want.revision = known.revision
        want.notifications = source.pushTarget
        want.follow = source.notifications.followed.filter { $0.machine == machine.id }.map(\.conversation).sorted()
        want.activities = source.activities.filter { $0.key.machine == machine.id }.map(\.value).sorted { $0.id < $1.id }
        saveSoon()
        Task {
            let reply = try? await call(want)
            pushing = false
            pushed.open()
            if let reply {
                known.info?.notifies = reply.notifies
                known.info?.notifies_not = reply.notifies_not
                source.rebuild()
            }
            // One that failed is due again with the next connection.
            push()
        }
    }

    // The outbox.

    func message(_ conversation: String, _ id: String) -> StoredMessage? { messages[conversation]?.first { $0.id == id } }

    func add(_ message: StoredMessage, to conversation: String) {
        messages[conversation, default: []].append(message)
        saveMessages(conversation)
    }

    /// Changes a message and writes the outbox.
    func change(_ conversation: String, _ id: String, _ set: (inout StoredMessage) -> Void) {
        guard let i = messages[conversation]?.firstIndex(where: { $0.id == id }) else { return }
        set(&messages[conversation]![i])
        saveMessages(conversation)
    }

    func removeMessage(_ conversation: String, _ id: String) {
        guard let i = messages[conversation]?.firstIndex(where: { $0.id == id }) else { return }
        let gone = messages[conversation]!.remove(at: i)
        for p in gone.photos { disk.at("photos").remove(p.file) }
        saveMessages(conversation)
    }

    /// Writes the outbox of a conversation and says whether it is on the
    /// disk. A machine that is forgotten keeps nothing.
    func keepMessages(_ conversation: String) async -> Bool {
        guard Disk.isID(conversation), !isWiped, let data = try? JSONEncoder().encode(messages[conversation] ?? []) else { return false }
        return await disk.at("outbox").keep(data, to: conversation + ".json")
    }

    private func saveMessages(_ conversation: String) {
        guard Disk.isID(conversation), !isWiped else { return }
        let all = messages[conversation] ?? []
        if all.isEmpty {
            messages[conversation] = nil
            disk.at("outbox").remove(conversation + ".json")
        } else {
            disk.at("outbox").write(all, to: conversation + ".json")
        }
    }

    // The cache.

    func saveSoon() {
        guard saver == nil else { return }
        saver = Task { [weak self, pace] in
            try? await Task.sleep(for: pace.save)
            guard !Task.isCancelled else { return }
            self?.save()
        }
    }

    private func save() {
        saver?.cancel()
        saver = nil
        guard loaded, !isWiped else { return }
        disk.write(known, to: "known.json")
    }
}

extension OpenRequest {
    /// Names this very request, for a host that gives no token by its id.
    var key: String { token.isEmpty ? id : token }
}

extension ConversationState {
    /// The start of the last thing the agent said.
    var lastWords: String { items.last { $0.type == .agent && !$0.text.isEmpty }?.text.start ?? "" }
}

extension String {
    /// As much of a text as a row can show.
    var start: String { String(prefix(600)) }
}
