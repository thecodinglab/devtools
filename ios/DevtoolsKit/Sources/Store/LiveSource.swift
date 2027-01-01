import Foundation
import Observation
import Wire

/// The data of the machines this phone is paired with: over their links,
/// with the cache and the outbox in `directory`. The pairings themselves are
/// the app's to keep (in the keychain, which the extension reads too): it
/// gives them here at the start, and `paired` says what they are after
/// `add` and `forget`.
@MainActor
@Observable
public final class LiveSource: DataSource {
    struct Settings: Codable {
        var notifications = NotificationSettings()
        /// A file of an earlier version has none.
        var last: LastStart?
    }

    public private(set) var machines: [MachineRow] = []
    public private(set) var agents: [AgentRow] = []
    public private(set) var projects: [ProjectRow] = []
    public var notifications = NotificationSettings() {
        didSet {
            guard notifications != oldValue else { return }
            keepSettings()
            let changed = Set(notifications.followed.symmetricDifference(oldValue.followed).map(\.machine))
            for s in stores where changed.contains(s.machine.id) { s.pushChanged() }
        }
    }
    public var lastStart = LastStart() { didSet { if lastStart != oldValue { keepSettings() } } }
    public var pushTarget: PushTarget? {
        didSet { if pushTarget != oldValue { for s in stores { s.pushChanged() } } }
    }
    public var activities: [ConversationRef: PushActivity] = [:] {
        didSet {
            let changed = Set(activities.keys).union(oldValue.keys).filter { activities[$0] != oldValue[$0] }.map(\.machine)
            for s in stores where changed.contains(s.machine.id) { s.pushChanged() }
        }
    }

    /// The machines as paired now, in order.
    public var paired: [PairedMachine] { stores.map(\.machine) }

    /// Whether the app is open now. From the moment it says no, nothing goes
    /// out any more, also while the end of a visit takes its time.
    @ObservationIgnored public var isOpen: () -> Bool = { true }

    /// Between `unlock` and `lock`: only then is anything read or connected.
    public private(set) var unlocked = false
    private(set) var stores: [MachineStore] = []
    @ObservationIgnored private var models: [ConversationRef: Weak] = [:]
    @ObservationIgnored private let disk: Disk
    @ObservationIgnored private let makeLink: @Sendable (PairedMachine) -> any MachineLink
    @ObservationIgnored private let makePairing: @Sendable () -> any Pairing
    @ObservationIgnored private let pace: Pace
    @ObservationIgnored private let now: () -> Date
    @ObservationIgnored private var loaded = false
    /// The end of a visit, while it is under way.
    @ObservationIgnored private var locking: Task<Void, Never>?
    /// What was asked for last, `unlock` or `lock`.
    @ObservationIgnored private var wanted = false

    private struct Weak { weak var model: LiveConversation? }

    public convenience init(
        directory: URL, machines: [PairedMachine],
        link: @escaping @Sendable (PairedMachine) -> any MachineLink,
        pairing: @escaping @Sendable () -> any Pairing
    ) {
        self.init(directory: directory, machines: machines, link: link, pairing: pairing, pace: Pace(), now: { Date() })
    }

    init(
        directory: URL, machines: [PairedMachine],
        link: @escaping @Sendable (PairedMachine) -> any MachineLink,
        pairing: @escaping @Sendable () -> any Pairing,
        pace: Pace, now: @escaping () -> Date
    ) {
        disk = Disk(directory)
        makeLink = link
        makePairing = pairing
        self.pace = pace
        self.now = now
        stores = machines.map(store)
        rebuild()
    }

    private func store(_ machine: PairedMachine) -> MachineStore {
        let s = MachineStore(machine, link: makeLink(machine), disk: disk.at("machines", Disk.isID(machine.id) ? machine.id : "invalid"), pace: pace, now: now)
        s.source = self
        return s
    }

    public func unlock() async {
        wanted = true
        // Back before the last visit was over: it ends first. The user may
        // have left again by then.
        while let l = locking { await l.value }
        guard wanted, !unlocked else {
            // Back before the end of the visit began: what stopped goes on.
            if unlocked { for w in models.values { w.model?.kick() } }
            return
        }
        unlocked = true
        if !loaded {
            loaded = true
            // What the app set before the first Face ID stays.
            if let kept = disk.read(Settings.self, "settings.json") {
                if lastStart == LastStart(), let last = kept.last { lastStart = last }
                if notifications == NotificationSettings() { notifications = kept.notifications }
            }
            doubts = starts.names().reversed().compactMap { starts.data($0) }.compactMap { try? PropertyListDecoder().decode(NewConversation.self, from: $0) }
        }
        for s in stores { s.load() }
        rebuild()
        for w in models.values { w.model?.kick() }
        for s in stores where unlocked { await s.start() }
    }

    public func lock() async {
        wanted = false
        guard unlocked else {
            // Nothing to end, or somebody ends it: over is over for both.
            await locking?.value
            return
        }
        unlocked = false
        for w in models.values { w.model?.halt() }
        let ending = Task {
            await withTaskGroup { group in
                for s in stores { group.addTask { await s.stop() } }
            }
            rebuild()
            await disk.settled()
            locking = nil
        }
        locking = ending
        await ending.value
    }

    public func redial(_ machine: String) async {
        guard unlocked, let s = try? store(for: machine) else { return }
        await s.stop()
        rebuild()
        // The user may have left meanwhile.
        if unlocked { await s.start() }
    }

    private func keepSettings() { if unlocked { disk.write(Settings(notifications: notifications, last: lastStart), to: "settings.json") } }

    /// Makes the rows anew from what the machines know. The views compare
    /// nothing: a list that did not change is not set.
    func rebuild() {
        let m = stores.map(\.row)
        if m != machines { machines = m }
        // The newest first within each status, as the screens show them.
        let a = stores.flatMap(\.rows).sorted {
            $0.status != $1.status ? $0.status < $1.status : $0.since != $1.since ? $0.since > $1.since : $0.id < $1.id
        }
        if a != agents { agents = a }
        let p = stores.flatMap(\.projects)
        if p != projects { projects = p }
    }

    private func store(for machine: String) throws -> MachineStore {
        guard let s = stores.first(where: { $0.machine.id == machine }) else { throw LinkError.notReachable }
        return s
    }

    // Conversations.

    public func conversation(_ ref: ConversationRef) -> any ConversationModel { model(ref) }

    /// The conversation when somebody holds it.
    func held(_ ref: ConversationRef) -> LiveConversation? { models[ref]?.model }

    func model(_ ref: ConversationRef) -> LiveConversation {
        if let m = held(ref) { return m }
        models = models.filter { $0.value.model != nil }
        // One of a machine that was forgotten is empty and stays so.
        let store = (try? store(for: ref.machine)) ?? store(PairedMachine(id: ref.machine, name: "", user: "", port: 0, addresses: [], hostKey: Data(), signKey: Data()))
        let m = LiveConversation(ref, store: store, source: self)
        models[ref] = Weak(model: m)
        return m
    }

    public func answer(_ ref: ConversationRef, _ answer: Answer, by end: ContinuousClock.Instant?) async {
        try? await store(for: ref.machine).answer(ref.conversation, answer, by: end)
    }

    func wipe(_ machine: String) {
        for (ref, w) in models where ref.machine == machine { w.model?.wipe() }
        if lastStart.machine == machine { lastStart = LastStart() }
        notifications.followed = notifications.followed.filter { $0.machine != machine }
        activities = activities.filter { $0.key.machine != machine }
        for d in doubts where d.machine == machine { giveUp(d.id) }
    }

    // Asking the machines.

    public func refreshProjects() async {
        await withTaskGroup { group in
            for s in stores { group.addTask { await s.refreshProjects() } }
        }
    }

    public func search(_ text: String) -> AsyncStream<SearchResults> {
        var results = SearchResults()
        results.failed = stores.filter { !$0.isOnline }.map(\.machine.name)
        let asked = stores.filter(\.isOnline)
        results.waiting = asked.map(\.machine.name)
        let request = Search.with { $0.text = text; $0.limit = 30 }
        let first = results
        return AsyncStream { out in
            let task = Task {
                var results = first
                out.yield(results)
                await withTaskGroup(of: (PairedMachine, Search.Reply?).self) { group in
                    for s in asked {
                        let link = s.link, machine = s.machine
                        group.addTask { (machine, try? await link.ask(request)) }
                    }
                    for await (machine, reply) in group {
                        guard !Task.isCancelled else { return }
                        results.waiting.removeAll { $0 == machine.name }
                        if let reply {
                            results.found += reply.conversations.map { .init(machine: machine.id, conversation: $0) }
                            // The time is RFC 3339 in UTC or not; the exact
                            // one decides.
                            results.found.sort { (WireTime($0.conversation.updated)?.date ?? .distantPast) > (WireTime($1.conversation.updated)?.date ?? .distantPast) }
                        } else {
                            results.failed.append(machine.name)
                        }
                        out.yield(results)
                    }
                }
                out.finish()
            }
            out.onTermination = { _ in task.cancel() }
        }
    }

    public func harnesses(on machine: String) async throws -> [HarnessInfo] { try await store(for: machine).harnesses() }

    public func addWorktree(on machine: String, project: ProjectRow, branch: String, from: String) async throws -> String {
        let s = try store(for: machine)
        let r = try await s.call(WorktreeAdd.with { $0.root = project.root; $0.project = project.name; $0.branch = branch; $0.from = from })
        s.added(worktree: r, project: project)
        return r.path
    }

    public func start(_ new: NewConversation) async throws -> ConversationRef {
        let s = try store(for: new.machine)
        guard s.isOnline else { throw LinkError.notSent }
        guard s.row.offers(AIStart.self) else { throw LinkError.unsupported }
        var request = AIStart.with {
            $0.conversation = new.id
            $0.cwd = new.cwd
            $0.harness = new.harness
            $0.model = new.model
            $0.effort = new.effort
            $0.prompt = new.prompt
        }
        do {
            for p in new.photos {
                guard s.mayAsk else { throw LinkError.locked }
                request.images.append(try await s.link.upload(name: p.name, p.data))
            }
        } catch LinkError.replyLost {
            // A photo may be there, but nothing was started.
            throw LinkError.notSent
        }
        let ref = ConversationRef(machine: new.machine, conversation: new.id)
        // One that is only resumed has no words that could go twice.
        guard !new.prompt.isEmpty || !new.photos.isEmpty else {
            _ = try await begin(request, on: s)
            return ref
        }
        guard await underWay(new) else {
            throw StartError(why: .failed, text: "Not started. This phone could not write it down first: its storage may be full.", pane: "", unsent: true)
        }
        do {
            let r = try await begin(request, on: s)
            over(new, nil)
            // The user has to know, and has the words and photos to send
            // again.
            switch r.first {
            case .uncertain: model(ref).keep(new.prompt, photos: new.photos, step: .uncertain, first: true)
            case .other: model(ref).keep(new.prompt, photos: new.photos, step: .refused("Not sent. The conversation had begun with another message."), first: true)
            default: break
            }
            return ref
        } catch {
            over(new, error)
            throw error
        }
    }

    private func begin(_ request: AIStart, on s: MachineStore) async throws -> AIStart.Reply {
        let r = try await s.repeating(request)
        guard r.started else { throw StartError(why: r.why, text: r.text, pane: r.pane, mayBeSent: r.first == .uncertain, unsent: r.unsent) }
        return r
    }

    // The starts whose end nobody knows. Each is a file from before it goes
    // out until it is settled, so that an app that ends in between knows of
    // it. A property list, since the photos are in it.

    public private(set) var doubts: [NewConversation] = []
    /// Those that were unsure before the try that is under way.
    @ObservationIgnored private var retried: Set<String> = []
    private var starts: Disk { disk.at("starts") }

    /// Writes down that it goes out now. False when it could not be.
    private func underWay(_ new: NewConversation) async -> Bool {
        if let i = doubts.firstIndex(where: { $0.id == new.id }) {
            doubts.remove(at: i)
            retried.insert(new.id)
            return true
        }
        let list = PropertyListEncoder()
        list.outputFormat = .binary
        guard Disk.isID(new.id), let data = try? list.encode(new) else { return false }
        return await starts.keep(data, to: new.id)
    }

    /// Takes in how a try ended, nil for one that gave the conversation.
    private func over(_ new: NewConversation, _ error: (any Error)?) {
        var attempt = StartAttempt(new, isUnsure: retried.remove(new.id) != nil)
        if let error { attempt.failed(error) }
        if error != nil, attempt.isUnsure, stores.contains(where: { $0.machine.id == new.machine }) { doubts.append(new) } else { starts.remove(new.id) }
    }

    /// Its machine has another id now.
    private func moved(_ new: NewConversation, to machine: String) {
        guard let i = doubts.firstIndex(where: { $0.id == new.id }) else { return }
        doubts[i].machine = machine
        if let data = try? PropertyListEncoder().encode(doubts[i]) { starts.write(data, to: new.id) }
    }

    public func giveUp(_ conversation: String) {
        doubts.removeAll { $0.id == conversation }
        starts.remove(conversation)
    }

    public func diff(_ place: WorktreeRef, base: DiffBaseKind, file: String) async throws -> WorktreeDiff.Reply {
        try await store(for: place.machine).call(WorktreeDiff.with { $0.path = place.path; $0.base = base; $0.file = file })
    }

    public func plan(_ place: WorktreeRef) async throws -> WorktreePlan.Reply {
        try await store(for: place.machine).call(WorktreePlan.with { $0.path = place.path })
    }

    public func merge(_ place: WorktreeRef, _ merge: WorktreeMerge) async throws -> WorktreeMerge.Reply {
        var merge = merge
        merge.path = place.path
        let s = try store(for: place.machine)
        let r = try await s.repeating(merge)
        Task { await s.refreshProjects() }
        return r
    }

    public func terminals(in place: WorktreeRef) -> [TerminalRow] {
        // One of an older server cannot be shown, so it is not offered.
        guard let s = try? store(for: place.machine), s.isOnline, s.row.showsTerminals else { return [] }
        return s.shown?.terminals(on: place.machine, in: place.path) ?? []
    }

    public func pane(_ id: String, on machine: String) -> PaneKnown {
        guard let s = try? store(for: machine), s.isOnline else { return .unknown }
        return s.shown?.pane(id, on: machine) ?? .unknown
    }

    public func watch(machine: String, session: String, pane: String) async throws -> any PaneWatch {
        let s = try store(for: machine)
        guard s.isOnline else { throw LinkError.notSent }
        // An older server would take the size of the desk's window for it.
        guard s.row.showsTerminals else { throw LinkError.unsupported }
        return try await s.link.watch(session: session, pane: pane)
    }

    public func testNotification(on machine: String) async throws -> Delivery { try await store(for: machine).testPush() }

    public func deliveries(on machine: String) async throws -> PushStatus.Reply { try await store(for: machine).call(PushStatus()) }

    // Machines.

    public func pair() -> any Pairing { makePairing() }

    /// Adds a machine that was just paired. One that is known was paired
    /// again: it keeps its place, its cache and its outbox under its new id.
    /// It is known by its account and by the key that devtools signs with
    /// there, beside the host key, which all accounts of a machine share:
    /// what is one user's never goes to another.
    public func add(_ machine: PairedMachine) {
        guard !stores.contains(where: { $0.machine.id == machine.id }) else { return }
        let new: MachineStore
        if let i = stores.firstIndex(where: { $0.machine.isSame(as: machine) }) {
            let old = stores[i].machine.id
            let gone = stores[i]
            for (ref, w) in models where ref.machine == old {
                w.model?.halt()
                models[ref] = nil
            }
            gone.leave()
            gone.retire()
            if Disk.isID(old), Disk.isID(machine.id) { disk.at("machines", old).move(to: disk.at("machines", machine.id)) }
            new = store(machine)
            stores[i] = new
            notifications.followed = Set(notifications.followed.map { $0.machine == old ? ConversationRef(machine: machine.id, conversation: $0.conversation) : $0 })
            for d in doubts where d.machine == old { moved(d, to: machine.id) }
        } else {
            new = store(machine)
            stores.append(new)
        }
        if unlocked { Task { await new.start(); rebuild() } }
        rebuild()
    }

    /// Forgets every machine and erases all that is kept in the directory:
    /// for a phone whose user can no longer be told from somebody else.
    /// Throws when something may still be there.
    public func erase() async throws {
        await lock()
        for m in paired { forget(machine: m.id) }
        (lastStart, notifications, activities, doubts, loaded) = (LastStart(), NotificationSettings(), [:], [], false)
        try await disk.erase()
    }

    public func forget(machine: String) {
        guard let i = stores.firstIndex(where: { $0.machine.id == machine }) else { return }
        let gone = stores.remove(at: i)
        gone.wipe()
        gone.retire()
        wipe(machine)
        rebuild()
    }
}

extension PairedMachine {
    /// Whether `other` is this machine and this account of it, paired again.
    func isSame(as other: PairedMachine) -> Bool { hostKey == other.hostKey && user == other.user && signKey == other.signKey }
}
