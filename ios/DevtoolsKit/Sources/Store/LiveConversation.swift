import Foundation
import Observation
import Wire

/// One conversation of a machine. It shows at once what the disk has, and
/// is connected to the host while somebody has it open or a message of it is
/// on its way.
@MainActor
@Observable
final class LiveConversation: ConversationModel {
    /// The bounds of what is asked for (docs/mobile-protocol.md, section 6).
    private static let limit = 60, bytes = 524_288

    /// What is kept on the disk.
    struct Kept: Codable, Sendable {
        var state: ConversationState
        var cut: [String]
        var seen: Date
    }

    let ref: ConversationRef
    private(set) var state = ConversationState()
    private(set) var older: [Item] = []
    private(set) var connection = ConversationConnection.connecting
    private(set) var features: Set<Feature> = []
    private(set) var stopping = false
    private(set) var seen: Date?
    /// The items of `state` and of `older` that are cut.
    private var stateCut: Set<String> = []
    private var olderCut: Set<String> = []
    /// How many items come before the first of `older`, nil when no page has
    /// been read and `state.omitted` says it.
    private var before: Int?

    @ObservationIgnored let store: MachineStore
    @ObservationIgnored private weak var source: LiveSource?
    @ObservationIgnored private var opened = 0
    @ObservationIgnored private var relay: (any ConversationRelay)?
    /// The state has come over `relay`.
    @ObservationIgnored private(set) var isLive = false
    @ObservationIgnored private var runner: Task<Void, Never>?
    @ObservationIgnored private let gate = Gate()
    @ObservationIgnored private var pumping = false
    @ObservationIgnored private var paging = false
    @ObservationIgnored private var stoppedTurn = ""
    /// `state` is the end of the conversation as far as anybody can know:
    /// it was live, or the log was read, since the last connection.
    @ObservationIgnored private var fresh = false
    /// The refs of ended turns, of the queue and of dropped messages, and
    /// the ids of the user's messages before each send: what tells that a
    /// message has come.
    @ObservationIgnored private var refs: Set<String> = []
    @ObservationIgnored private var had: [String: Set<String>] = [:]
    /// The messages whose photos the host did not find, and which were
    /// uploaded again.
    @ObservationIgnored private var renewed: Set<String> = []
    /// The client id under way now.
    @ObservationIgnored private var sending = ""
    @ObservationIgnored private var saver: Task<Void, Never>?

    init(_ ref: ConversationRef, store: MachineStore, source: LiveSource) {
        self.ref = ref
        self.store = store
        self.source = source
        state.id = ref.conversation
        if Disk.isID(ref.conversation), let kept = store.disk.at("conversations").read(Kept.self, ref.conversation + ".json") {
            state = kept.state
            stateCut = Set(kept.cut)
            seen = kept.seen
            connection = .offline(store.trouble)
        }
    }

    private var id: String { ref.conversation }

    // What the protocol asks for beside the stored members.

    var cut: Set<String> { stateCut.union(olderCut) }
    var hasOlder: Bool { (before ?? state.omitted) > 0 && store.row.offers(Items.self) }
    var outbox: [Outgoing] { (store.messages[id] ?? []).map(\.outgoing) }
    var answering: Answering { store.answers[id]?.state ?? .none }
    var followed: Bool {
        get { source?.notifications.followed.contains(ref) ?? false }
        set {
            if newValue { source?.notifications.followed.insert(ref) } else { source?.notifications.followed.remove(ref) }
        }
    }

    var liveRelay: (any ConversationRelay)? { isLive ? relay : nil }

    // The connection.

    func open() {
        opened += 1
        kick()
    }

    func close() {
        opened = max(0, opened - 1)
        rest()
    }

    private var wanted: Bool { opened > 0 || (store.messages[id] ?? []).contains(where: \.isDue) }

    /// Connects when there is a reason to, and sends what waits.
    func kick() {
        guard wanted, source?.unlocked == true else { return }
        gate.open()
        if runner == nil {
            runner = Task { await run() }
        } else if isLive {
            Task { await pump() }
        }
    }

    /// The server names the conversation: a host may run by now.
    func hostMayBeThere() { if connection == .ended { gate.open() } }

    /// Closes the connection once nobody needs it.
    private func rest() {
        guard !wanted, sending.isEmpty else { return }
        halt()
    }

    /// Closes the connection. The run that is cancelled closes its relay and
    /// changes nothing more here: another may have begun by then.
    func halt() {
        runner?.cancel()
        runner = nil
        lost()
        relay = nil
        stopping = false
        if connection == .live || connection == .connecting { connection = .offline(source?.unlocked == true ? .notSent : .locked) }
        keep()
    }

    private func run() async {
        var failures = 0
        while wanted, !Task.isCancelled {
            guard store.isOnline else {
                fresh = false
                connection = .offline(store.trouble)
                await store.changed.wait(atMost: .seconds(3600))
                continue
            }
            if connection != .ended { connection = .connecting }
            do {
                let relay = try await store.link.relay(to: id)
                failures = 0
                await follow(relay)
                await relay.close()
            } catch LinkError.phone(code: "no-host", _) {
                let again = await withoutHost()
                if !again, !Task.isCancelled { await gate.wait(atMost: store.pace.ended) }
            } catch {
                guard !Task.isCancelled else { break }
                connection = .offline(LinkError.wrap(error))
                failures += 1
                await gate.wait(atMost: store.pace.retry * (1 << min(failures - 1, 4)))
            }
        }
        guard !Task.isCancelled else { return }
        halt()
    }

    /// What is shown is old from now on, and has its time in the same step
    /// as the connection that says so.
    private func lost() {
        if isLive { seen = store.now() }
        isLive = false
    }

    /// Takes what the host says until the connection or the conversation
    /// ends.
    private func follow(_ relay: any ConversationRelay) async {
        guard !Task.isCancelled else { return }
        features = Set(relay.welcome.features)
        self.relay = relay
        for await update in await relay.updates(limit: Self.limit, bytes: Self.bytes) {
            guard !Task.isCancelled else { break }
            switch update {
            case .state(let s, let cut, _): take(s, cut: cut)
            case .event(let e): take(e)
            case .ended(nil):
                lost()
                state.status = .ended
                connection = .ended
            case .ended(let e?):
                lost()
                fresh = false
                connection = .offline(e)
            }
        }
        guard !Task.isCancelled else { return }
        lost()
        self.relay = nil
        stopping = false
        saveSoon()
    }

    private func take(_ new: ConversationState, cut: Set<String>) {
        merge(new)
        state = new
        stateCut = cut
        if stopping, new.turn != stoppedTurn { stopping = false }
        refs.formUnion(new.queue.map(\.ref))
        isLive = true
        fresh = true
        seen = nil
        connection = .live
        store.runs(id, new.harness)
        store.requests(id, state.requests)
        store.told(id, state)
        settle()
        saveSoon()
        Task { await pump() }
    }

    private func take(_ e: ConversationEvent) {
        guard e.seq == 0 || e.seq > state.seq else { return }
        let requests = state.requests
        // Above conv.MaxItems folding drops the oldest: they stay here.
        let front = state.items.count >= 5000 ? Array(state.items.prefix(500)) : [], omitted = state.omitted
        state.fold(e, cut: &stateCut)
        if state.omitted > omitted {
            if before == nil { before = omitted }
            older += front.prefix(state.omitted - omitted)
        }
        // A turn that begins has no item of its message yet.
        if let t = e.harness?.turn, t.phase != "started" {
            if refs.count > 1000 { refs = [] }
            refs.insert(t.ref)
            refs.formUnion(t.covers)
            stopping = false
        }
        if let n = e.harness?.notice, !n.ref.isEmpty { refs.insert(n.ref) }
        refs.formUnion(e.queue.map(\.ref))
        if e.kind == .status { stopping = false }
        store.runs(id, state.harness)
        if state.requests != requests {
            store.requests(id, state.requests)
            store.told(id, state)
        }
        settle()
        saveSoon()
    }

    /// Keeps the older items when a new state goes on where they end, else
    /// lets them go, since something is missing between.
    private func merge(_ new: ConversationState) {
        let all = older + state.items
        guard let first = new.items.first, let i = all.firstIndex(where: { $0.id == first.id }) else {
            older = []
            olderCut = []
            before = nil
            return
        }
        let first0 = before ?? state.omitted
        older = Array(all[..<i])
        olderCut = cut.intersection(older.map(\.id))
        before = older.isEmpty ? nil : first0
    }

    // Without a host.

    /// Shows the conversation as its log has it, and resumes it when a
    /// message waits for it. True when a host answered.
    private func withoutHost() async -> Bool {
        // The host that got them is gone, and nobody can say now.
        for m in store.messages[id] ?? [] where m.attempted && m.isDue {
            store.change(id, m.id) { $0.outgoing.step = .uncertain }
        }
        if !fresh {
            do {
                try await readLog()
                if Task.isCancelled { return false }
            } catch {
                guard !Task.isCancelled else { return false }
                connection = .offline(LinkError.wrap(error))
                return false
            }
        }
        state.status = .ended
        state.turn = ""
        state.requests = []
        store.requests(id, [])
        connection = .ended
        holdWhatMovedOn()
        guard (store.messages[id] ?? []).contains(where: \.isDue) else { return false }
        connection = .connecting
        do {
            let r = try await store.repeating(AIStart.with { $0.conversation = id })
            if Task.isCancelled { return false }
            if r.started { return true }
            refuse(r.text.isEmpty ? "The conversation could not be resumed." : r.text)
        } catch LinkError.refused(code: "unsupported", _) {
            refuse("devtools on \(store.machine.name) is too old to resume a conversation from here.")
        } catch let e as LinkError {
            if case .refused = e { refuse(e.reason) }
        } catch {}
        if !Task.isCancelled { connection = .ended }
        return false
    }

    private func refuse(_ why: String) {
        for m in store.messages[id] ?? [] where m.isDue { store.change(id, m.id) { $0.outgoing.step = .refused(why) } }
    }

    private func readLog() async throws {
        let r = try await store.call(Items.with { $0.conversation = id; $0.limit = Self.limit; $0.bytes = Self.bytes })
        try Task.checkCancellation()
        let c = r.conversation
        let new = ConversationState.with {
            $0.id = id
            $0.status = .ended
            $0.title = c.title
            $0.harness = c.harness
            $0.session = .with { $0.harness = c.harness; $0.model = c.model; $0.cwd = c.cwd }
            $0.items = r.items
            $0.omitted = r.first
            $0.segments = r.segments.map { s in
                var s = s
                s.at_item += r.first
                return s
            }
        }
        merge(new)
        state = new
        stateCut = Set(r.cut)
        fresh = true
        seen = nil
        saveSoon()
    }

    // Reading more.

    func loadOlder() async throws {
        guard hasOlder, !paging else { return }
        paging = true
        defer { paging = false }
        let all = older + state.items
        // The log holds finished items alone. One the host shows and never
        // logs is not in it either: then the next one is asked for.
        let finished = all.lazy.filter { $0.state != .running }.prefix(4).map(\.id)
        var reply: ItemsReply?
        for item in finished {
            do {
                reply = try await store.call(Items.with { $0.conversation = id; $0.before = item; $0.limit = Self.limit; $0.bytes = Self.bytes })
                break
            } catch LinkError.refused(code: "no-item", _) {}
        }
        guard let reply else { throw LinkError.refused(code: "no-item", text: "") }
        // Whatever came meanwhile is after these.
        let known = Set((older + state.items).map(\.id))
        let new = reply.items.filter { !known.contains($0.id) }
        older = new + older
        olderCut.formUnion(reply.cut)
        before = reply.first
    }

    func whole(_ item: String) async throws -> Item {
        var it: Item?
        if let relay = liveRelay {
            do { it = try await relay.item(item) } catch LinkError.refused(code: "no-item", _) {}
        }
        if it == nil { it = try await store.call(Items.with { $0.conversation = id; $0.item = item }).items.first }
        guard let it else { throw LinkError.refused(code: "no-item", text: "") }
        // A running item goes on growing by what the events say, some of
        // which this one may hold already.
        if it.state != .running {
            if let i = state.items.lastIndex(where: { $0.id == item }) {
                state.items[i] = it
                stateCut.remove(item)
            } else if let i = older.lastIndex(where: { $0.id == item }) {
                older[i] = it
                olderCut.remove(item)
            }
        }
        return it
    }

    func image(_ item: String, _ index: Int) async throws -> Data {
        guard store.isOnline else { throw LinkError.notSent }
        guard store.row.offers(ImageGet.self) else { throw LinkError.unsupported }
        return try await store.link.download(.with { $0.conversation = id; $0.item = item; $0.index = index }).1
    }

    func agent(_ item: String, sub: String) async throws -> AgentDoc {
        try await ask(AIAgent.with { $0.item = item; $0.sub = sub }).doc
    }

    // Sending.

    func send(_ text: String, photos: [Photo], delivery: Delivering) {
        // Whoever writes without a connection writes to what is shown.
        let current = connection == .live || connection == .ended
        keep(text, photos: photos, delivery: delivery, step: .waiting, basis: current ? nil : Basis(state))
        kick()
    }

    /// Puts a message into the outbox, with its photos. The first message of
    /// a conversation has its id, `first`, and is put there once.
    func keep(_ text: String, photos: [Photo], delivery: Delivering = .queue, step: Outgoing.Step, basis: Basis? = nil, first: Bool = false) {
        if first, store.message(id, id) != nil { return }
        let stored = photos.map { p in
            let s = StoredPhoto(file: p.id.uuidString.lowercased(), name: p.name)
            store.disk.at("photos").write(p.data, to: s.file)
            return s
        }
        let out = Outgoing(id: first ? id : clientID(at: store.now()), text: text, photos: photos.count, steer: delivery == .steer, made: store.now(), step: step)
        store.add(StoredMessage(outgoing: out, delivery: delivery, photos: stored, basis: basis), to: id)
    }

    func resend(_ id: String) {
        guard let m = store.message(self.id, id), !m.isDue, id != sending else { return }
        if case .taken = m.outgoing.step { return }
        // A new message, with a new id: the old one is settled, or never
        // will be.
        store.change(self.id, id) {
            $0.outgoing.id = clientID(at: store.now())
            $0.outgoing.step = .waiting
            $0.attempted = false
            $0.basis = nil
        }
        kick()
    }

    func discard(_ id: String) {
        guard id != sending else { return }
        store.removeMessage(self.id, id)
        rest()
    }

    func takeBack(_ id: String) -> (text: String, photos: [Photo])? {
        guard id != sending, let m = store.message(self.id, id) else { return nil }
        if case .taken = m.outgoing.step { return nil }
        // Before the message goes, since its files go with it.
        let photos = m.photos.compactMap { p in store.disk.at("photos").data(p.file).map { Photo(id: UUID(uuidString: p.file) ?? UUID(), name: p.name, data: $0) } }
        discard(id)
        return (m.outgoing.text, photos)
    }

    /// The messages written to an older end of the conversation wait for the
    /// user.
    private func holdWhatMovedOn() {
        for m in store.messages[id] ?? [] where m.outgoing.step == .waiting && !m.attempted {
            guard let basis = m.basis else { continue }
            if basis != Basis(state) {
                store.change(id, m.id) { $0.outgoing.step = .movedOn }
            } else {
                store.change(id, m.id) { $0.basis = nil }
            }
        }
    }

    /// Sends what waits, one message after the other. One whose reply was
    /// lost goes again under its id, which the host tells from a new one; a
    /// host that cannot leaves it uncertain.
    private func pump() async {
        guard !pumping, isLive else { return }
        pumping = true
        defer {
            pumping = false
            sending = ""
            rest()
        }
        holdWhatMovedOn()
        while isLive, store.mayAsk, let relay, let m = store.messages[id]?.first(where: \.isDue) {
            if m.attempted, m.named != true || !features.contains(.clientID) {
                store.change(id, m.id) { $0.outgoing.step = .uncertain }
                continue
            }
            sending = m.id
            guard let request = await prepared(m, relay) else {
                sending = ""
                if store.message(id, m.id)?.isDue == true { await gate.wait(atMost: store.pace.retry) }
                continue
            }
            if had[m.id] == nil { had[m.id] = Set(state.items.lazy.filter { $0.type == .user }.map(\.id)) }
            store.change(id, m.id) {
                $0.outgoing.step = .sending
                $0.attempted = true
                $0.named = !request.client.isEmpty
            }
            // On the disk first: an app that ends now knows that it asked.
            // One asked for before is there already.
            let kept = await store.keepMessages(id)
            guard kept || m.attempted else {
                store.change(id, m.id) {
                    $0.outgoing.step = .refused("Not sent. This phone could not write it down first: its storage may be full.")
                    $0.attempted = false
                }
                sending = ""
                continue
            }
            // The app may have been left in between.
            guard isLive, store.mayAsk else {
                if !m.attempted {
                    store.change(id, m.id) {
                        $0.outgoing.step = .waiting
                        $0.attempted = false
                    }
                }
                return
            }
            do {
                let r = try await relay.ask(request)
                store.change(id, m.id) { $0.outgoing.step = .taken(ref: r.ref) }
                sending = ""
                settle()
                forgetTaken(m.id)
            } catch {
                sending = ""
                switch LinkError.wrap(error) {
                case .replyLost:
                    // Asked again under the same id, over this connection
                    // when only the wait ended, else over the next one.
                    await gate.wait(atMost: store.pace.retry)
                case .notSent, .notReachable, .locked:
                    if !m.attempted {
                        store.change(id, m.id) {
                            $0.outgoing.step = .waiting
                            $0.attempted = false
                            $0.basis = Basis(state)
                        }
                    }
                    await gate.wait(atMost: store.pace.retry)
                case .refused(code: "uncertain", _), .refused(code: "client-too-old", _):
                    store.change(id, m.id) { $0.outgoing.step = .uncertain }
                case .refused(code: "ended", _):
                    // Its host is stopping: it goes to the next one.
                    store.change(id, m.id) {
                        $0.outgoing.step = .waiting
                        $0.attempted = false
                    }
                    return
                case .refused(code: "no-image", _) where renewed.insert(m.id).inserted:
                    // A photo has left the machine before its time, and so
                    // nothing was sent: they are uploaded once more.
                    store.change(id, m.id) {
                        $0.outgoing.step = .waiting
                        $0.attempted = false
                        for i in $0.photos.indices { $0.photos[i].path = nil }
                    }
                case let e:
                    store.change(id, m.id) { $0.outgoing.step = .refused(e.reason) }
                }
            }
        }
    }

    /// The request for a message, its photos uploaded; nil when that did
    /// not work, which its step then says.
    private func prepared(_ m: StoredMessage, _ relay: any ConversationRelay) async -> AISend? {
        var request = AISend()
        request.text = m.outgoing.text
        request.delivery = m.delivery
        if features.contains(.clientID) { request.client = m.id }
        // A repeat may be the first the host sees of a message, so it is as
        // whole as the first try. One that cannot be may have been sent by
        // the try before.
        func cannot(_ why: String) { store.change(id, m.id) { $0.outgoing.step = m.attempted ? .uncertain : .refused(why) } }
        if !m.photos.isEmpty, !relay.welcome.images || !store.row.offers(ImagePut.self) {
            cannot("devtools on \(store.machine.name) is too old for photos.")
            return nil
        }
        for (i, p) in m.photos.enumerated() {
            if let path = p.path, let at = p.uploaded, store.now().timeIntervalSince(at) < 6 * 3600 {
                request.images.append(path)
                continue
            }
            guard let data = store.disk.at("photos").data(p.file) else {
                cannot("The photo is no longer on this phone.")
                return nil
            }
            store.change(id, m.id) { $0.outgoing.step = .uploading }
            do {
                let path = try await store.link.upload(name: p.name, data)
                store.change(id, m.id) {
                    $0.photos[i].path = path
                    $0.photos[i].uploaded = store.now()
                }
                request.images.append(path)
            } catch {
                let e = LinkError.wrap(error)
                // A photo that lies there twice harms nobody, so a lost
                // reply is only a reason to upload it again.
                let again =
                    switch e {
                    case .replyLost, .notSent, .notReachable, .locked, .phone(code: "busy", _): true
                    default: false
                    }
                if !again {
                    cannot(e.reason)
                } else {
                    store.change(id, m.id) {
                        $0.outgoing.step = m.attempted ? .sending : .waiting
                        if !m.attempted { $0.basis = Basis(state) }
                    }
                }
                return nil
            }
        }
        return request
    }

    /// Takes the messages out of the outbox that the state shows now.
    private func settle() {
        for m in store.messages[id] ?? [] {
            guard case .taken(let ref) = m.outgoing.step else { continue }
            let known = had[m.id] ?? []
            let there =
                refs.contains(ref) || state.queue.contains { $0.ref == ref }
                || state.items.suffix(200).contains { $0.type == .user && ($0.id == ref || $0.turn == ref || $0.text == m.outgoing.text && !known.contains($0.id)) }
            if there {
                had[m.id] = nil
                store.removeMessage(id, m.id)
            }
        }
    }

    /// A message that was taken and comes neither as an item nor in the
    /// queue was dropped by the harness, or its words were changed: it goes
    /// once the conversation is idle, and in any case after a while.
    private func forgetTaken(_ message: String) {
        Task {
            for i in 0..<15 {
                guard store.message(id, message) != nil else { return }
                try? await Task.sleep(for: store.pace.echo)
                if i > 0, state.status != .working { break }
            }
            had[message] = nil
            store.removeMessage(id, message)
        }
    }

    func unqueue(_ ref: String) async throws -> (text: String, photos: Int) {
        let r = try await ask(AIUnqueue.with { $0.ref = ref })
        return (r.text, r.images.count)
    }

    // Everything else.

    func answer(_ answer: Answer) async { await store.answer(id, answer) }

    func stop() async {
        guard let relay = liveRelay, !stopping else { return }
        stopping = true
        stoppedTurn = state.turn
        do {
            guard store.mayAsk else { throw LinkError.locked }
            _ = try await relay.ask(AIInterrupt())
            // Nothing ran any more: no status follows.
            if state.turn.isEmpty, state.status != .working, state.status != .blocked { stopping = false }
        } catch LinkError.replyLost {
            // The next state says.
        } catch {
            stopping = false
        }
    }

    /// A request that needs the host now and is never kept for later.
    private func ask<R: WireRequest>(_ request: R) async throws -> R.Reply {
        guard let relay = liveRelay else { throw LinkError.notSent }
        guard store.mayAsk else { throw LinkError.locked }
        return try await relay.ask(request)
    }

    func stopAgent(_ item: String) async throws { _ = try await ask(AIStopAgent.with { $0.item = item }) }
    func setModel(_ model: String, effort: String) async throws { _ = try await ask(AIModel.with { $0.model = model; $0.effort = effort }) }
    func switchHarness(_ harness: HarnessName, model: String) async throws { _ = try await ask(AISwitch.with { $0.harness = harness; $0.model = model }) }
    func compact() async throws { _ = try await ask(AICompact()) }
    func rename(_ title: String) async throws { _ = try await ask(AITitle.with { $0.title = title }) }
    func rewind(to item: String) async throws { _ = try await ask(AIRewind.with { $0.item = item }) }
    func fork(before item: String) async throws -> ConversationRef {
        ConversationRef(machine: ref.machine, conversation: try await ask(AIFork.with { $0.item = item }).conversation)
    }

    // The cache.

    private func saveSoon() {
        guard saver == nil else { return }
        saver = Task { [weak self, pace = store.pace] in
            try? await Task.sleep(for: pace.save)
            guard !Task.isCancelled else { return }
            self?.keep()
        }
    }

    /// Writes the state, when it is newer than what is written.
    private func keep() {
        guard saver != nil else { return }
        saver?.cancel()
        saver = nil
        guard Disk.isID(id), !state.items.isEmpty || !state.title.isEmpty, !store.isWiped else { return }
        var short = state
        let drop = max(0, short.items.count - Self.limit * 2)
        short.items.removeFirst(drop)
        short.omitted += drop
        short.history = max(0, short.history - drop)
        store.disk.at("conversations").write(Kept(state: short, cut: Array(stateCut), seen: seen ?? store.now()), to: id + ".json")
    }

    /// The machine removed this phone: nothing of it is shown any more.
    func wipe() {
        halt()
        state = ConversationState.with { $0.id = id }
        older = []
        stateCut = []
        olderCut = []
        before = nil
        connection = .offline(store.trouble)
    }
}
