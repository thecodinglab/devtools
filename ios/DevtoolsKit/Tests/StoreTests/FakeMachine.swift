import Foundation
import Testing
import Wire

@testable import Store

/// A machine made of memory: a server, conversations with hosts that keep
/// the promises of docs/mobile-protocol.md, and a connection that can be cut
/// anywhere. What the harness of a conversation got is in `Host.received`.
@MainActor
final class FakeMachine: MachineLink {
    /// What happens to one request, asked before it is done.
    enum Fate {
        case fine, lostBefore, lostAfter, refused(String)
        /// Done, and never answered, while the connection stays.
        case silent
    }

    nonisolated let machine: PairedMachine
    var info = InfoReply.with {
        $0.protocol = 1
        $0.methods = [Info.type, Items.type, PushSet.type, PushTest.type, PushStatus.type, AIStart.type, WorktreeAdd.type, ImagePut.type, ImageGet.type, WorktreeDiff.type, WorktreePlan.type, WorktreeMerge.type]
    }
    var welcome = ServerWelcome.with { $0.caps = [.viewPassive] }
    var hosts: [String: Host] = [:]
    /// The logs of the conversations, with or without a host.
    var logs: [String: [Item]] = [:]
    var state: ServerState? = ServerState()
    var catalogRows: [CatalogUpdate] = []
    /// The scan ends with the server.
    var catalogFails = false
    /// Every call and upload, in order.
    private(set) var calls: [any CallRequest] = []
    private(set) var uploads: [(name: String, data: Data)] = []
    private(set) var relays = 0
    private(set) var searches: [String] = []
    /// Gives the reply of a call; a default for each.
    var onCall: ((any CallRequest) throws -> any Message)?
    private(set) var started = false
    private(set) var dials = 0
    /// How long it takes to hang up.
    var hangsFor: Duration = .zero
    /// The next uploads arrive and their replies do not.
    var losesUploads = false
    /// Every relay is in use: a further one waits, until it is given up.
    var holdsRelays = false
    private var up = true
    private var status = LinkStatus.idle
    private var statusReaders: [Int: AsyncStream<LinkStatus>.Continuation] = [:]
    private var stateReaders: [Int: AsyncStream<ServerState?>.Continuation] = [:]
    private var next = 0

    init(_ name: String, id: String = "0000000000000000000000000000a001") {
        machine = PairedMachine(id: id, name: name, user: "me", port: 22, addresses: [name], hostKey: Data(id.utf8), signKey: Data())
    }

    // Its connection.

    func start() async {
        started = true
        dials += 1
        settle()
    }
    func stop() async {
        try? await Task.sleep(for: hangsFor)
        started = false
        settle()
    }
    /// Cuts or restores the connection.
    func reach(_ on: Bool) {
        up = on
        settle()
    }
    func end(_ e: LinkError) { say(.stopped(e)) }
    private func settle() {
        if !started {
            cutAll()
            say(.idle)
        } else if up {
            say(.online(info: info, server: welcome))
            say(state)
        } else {
            cutAll()
            say(nil)
            say(.offline(.notReachable, since: Date(timeIntervalSince1970: 1000)))
        }
    }
    func cutAll() { for h in hosts.values { h.cut() } }
    private func say(_ s: LinkStatus) {
        status = s
        for r in statusReaders.values { r.yield(s) }
    }
    private func say(_ s: ServerState?) { for r in stateReaders.values { r.yield(s) } }
    var online: Bool { started && up }

    /// Changes the state of the server and tells it.
    func server(_ set: (inout ServerState) -> Void) {
        set(&state!)
        state!.rev += 1
        if online { say(state) }
    }
    func agent(_ conversation: String, _ status: AgentStatus, since: Int64, cwd: String = "/dev/orchard/fix", title: String = "Title", pane: String = "p1") {
        server { s in
            s.agents[pane] = .with { $0.pane = pane; $0.kind = conversation.isEmpty ? .claude : .ai; $0.conversation = conversation; $0.status = status; $0.since = since; $0.cwd = cwd; $0.title = title }
        }
    }

    func statuses() async -> AsyncStream<LinkStatus> {
        AsyncStream { c in
            next += 1
            statusReaders[next] = c
            c.yield(status)
        }
    }
    func serverStates() async -> AsyncStream<ServerState?> {
        AsyncStream { c in
            next += 1
            stateReaders[next] = c
            c.yield(online ? state : nil)
        }
    }

    func ask<R: WireRequest>(_ request: R) async throws -> R.Reply {
        guard online else { throw LinkError.notSent }
        guard let s = request as? Search else { throw LinkError.unsupported }
        searches.append(s.text)
        return Search.Reply.with { $0.conversations = [.with { $0.ref = "devtools:x"; $0.title = s.text; $0.updated = "2026-12-29T09:41:00Z" }] } as! R.Reply
    }
    func catalog() async -> AsyncThrowingStream<CatalogUpdate, any Error> {
        AsyncThrowingStream { c in
            for r in catalogRows { c.yield(r) }
            c.finish(throwing: catalogFails ? LinkError.notReachable : nil)
        }
    }
    func watch(session: String, pane: String) async throws -> any PaneWatch { StillPane(pane: pane) }

    func call<C: CallRequest>(_ request: C) async throws -> C.Reply {
        guard online else { throw LinkError.notSent }
        calls.append(request)
        if let onCall { return try onCall(request) as! C.Reply }
        return try answer(request) as! C.Reply
    }
    /// What the calls do by themselves.
    func answer(_ request: any CallRequest) throws -> any Message {
        switch request {
        case let r as Items:
            guard let log = logs[r.conversation] else { throw LinkError.refused(code: "no-conversation", text: "") }
            var end = log.count
            if !r.before.isEmpty {
                guard let i = log.firstIndex(where: { $0.id == r.before }) else { throw LinkError.refused(code: "no-item", text: "") }
                end = i
            }
            if !r.item.isEmpty {
                guard let it = log.first(where: { $0.id == r.item }) else { throw LinkError.refused(code: "no-item", text: "") }
                return ItemsReply.with { $0.items = [it] }
            }
            let first = max(0, end - (r.limit == 0 ? 60 : r.limit))
            return ItemsReply.with {
                $0.items = Array(log[first..<end])
                $0.first = first
                $0.conversation = .with { $0.id = r.conversation; $0.title = "From the log"; $0.last_turn = .with { $0.status = .ok; $0.final = "The end." } }
            }
        case let r as AIStart:
            if hosts[r.conversation] == nil { _ = host(r.conversation) }
            return AIStart.Reply.with { $0.started = true; $0.pane = "p9" }
        case is PushSet: return PushSetReply.with { $0.applied = true; $0.notifies = true }
        case is WorktreeMerge: return WorktreeMerge.Reply.with { $0.main = "new" }
        case let r as WorktreeAdd: return WorktreeAdd.Reply.with { $0.path = r.root + "/" + r.project + "/" + r.branch; $0.branch = r.branch; $0.created = true }
        case is Info: return info
        default: throw LinkError.unsupported
        }
    }
    func called<C: CallRequest>(_: C.Type) -> [C] { calls.compactMap { $0 as? C } }

    func upload(name: String, _ data: Data) async throws -> String {
        guard online else { throw LinkError.notSent }
        uploads.append((name, data))
        if losesUploads { throw LinkError.replyLost }
        return "/images/\(uploads.count)-\(name)"
    }
    func download(_ request: ImageGet) async throws -> (ImageGet.Reply, Data) { (ImageGet.Reply(), Data([1])) }

    func relay(to conversation: String) async throws -> any ConversationRelay {
        guard online else { throw LinkError.notReachable }
        while holdsRelays {
            guard !Task.isCancelled else { throw LinkError.notSent }
            try? await Task.sleep(for: .milliseconds(5))
        }
        relays += 1
        guard let h = hosts[conversation] else { throw LinkError.phone(code: "no-host", text: "") }
        return FakeRelay(h)
    }

    /// Runs a host for the conversation.
    func host(_ id: String) -> Host {
        let h = Host(id)
        h.state.items = (logs[id] ?? []).suffix(60)
        h.state.omitted = max(0, (logs[id]?.count ?? 0) - 60)
        hosts[id] = h
        return h
    }
    /// Ends the host, as a kill does.
    func kill(_ id: String) { hosts.removeValue(forKey: id)?.cut() }
}

/// The host of a conversation.
@MainActor
final class Host {
    var state = ConversationState()
    var features: Set<Feature> = [.stateLimit, .clientID, .requestToken]
    var images = true
    /// What the harness got, in order: the truth about "at most once".
    private(set) var received: [AISend] = []
    private(set) var asked: [any WireRequest] = []
    /// Every message that was given to a connection, whatever became of it.
    private(set) var sends: [AISend] = []
    /// The ids of messages and their refs; "" while pending.
    var clients: [String: String] = [:]
    /// What happens to the next requests, in order; then fine.
    var fates: [FakeMachine.Fate] = []
    var turn = AITurn.Reply.with { $0.status = "idle"; $0.turn_status = .ok; $0.final_message = "All tests pass." }
    /// Whether the messages it takes start a turn at once.
    var works = true
    private var relays: [FakeRelay] = []

    init(_ id: String) {
        state = .with { $0.id = id; $0.status = .idle; $0.harness = .claude; $0.seq = 10 }
    }

    var connected: Int { relays.count }
    func attach(_ r: FakeRelay) { relays.append(r) }
    func detach(_ r: FakeRelay) { relays.removeAll { $0 === r } }
    func cut(_ e: LinkError? = .replyLost) {
        let all = relays
        relays = []
        for r in all { r.end(e) }
    }

    func tell(_ set: (inout ConversationEvent) -> Void) {
        var e = ConversationEvent()
        set(&e)
        e.seq = state.seq + 1
        var cut: Set<String> = []
        state.fold(e, cut: &cut)
        for r in relays { r.tell(.event(e)) }
    }
    func harness(_ kind: HarnessEventKind, _ set: (inout HarnessEvent) -> Void) {
        var h = HarnessEvent()
        h.kind = kind
        set(&h)
        tell { $0.kind = .harness; $0.harness = h }
    }
    func item(_ id: String, _ text: String, type: ItemType = .agent, state: ItemState = .done) {
        harness(.item) { $0.item = .with { $0.id = id; $0.type = type; $0.text = text; $0.state = state } }
    }
    func ask(_ r: OpenRequest) {
        harness(.request) { $0.request = r }
        tell { $0.kind = .status; $0.status = .blocked }
    }

    func handle(_ request: any WireRequest) throws -> any Message {
        if let s = request as? AISend { sends.append(s) }
        let fate = fates.isEmpty ? FakeMachine.Fate.fine : fates.removeFirst()
        if case .lostBefore = fate {
            cut()
            throw LinkError.replyLost
        }
        if case .refused(let code) = fate { throw LinkError.refused(code: code, text: "No: \(code)") }
        let reply = try perform(request)
        if case .silent = fate { throw LinkError.replyLost }
        if case .lostAfter = fate {
            cut()
            throw LinkError.replyLost
        }
        return reply
    }

    private func perform(_ request: any WireRequest) throws -> any Message {
        asked.append(request)
        switch request {
        case let r as AISend:
            if !r.client.isEmpty, let ref = clients[r.client] {
                if ref.isEmpty { throw LinkError.refused(code: "uncertain", text: "") }
                return AISend.Reply.with { $0.ref = ref }
            }
            received.append(r)
            let ref = "ref\(received.count)"
            if !r.client.isEmpty { clients[r.client] = ref }
            if state.status == .working {
                tell { $0.kind = .queue; $0.queue = state.queue + [.with { $0.ref = ref; $0.text = r.text }] }
            } else if works {
                harness(.turn) { $0.turn = .with { $0.id = ref; $0.ref = ref; $0.phase = "started" } }
                harness(.item) { $0.item = .with { $0.id = ref; $0.turn = ref; $0.type = .user; $0.text = r.text; $0.state = .done } }
                tell { $0.kind = .status; $0.status = .working }
            }
            return AISend.Reply.with { $0.ref = ref }
        case let r as AIAnswer:
            guard let open = state.requests.first(where: { r.token.isEmpty ? $0.id == r.request : $0.token == r.token }) else { throw LinkError.refused(code: "superseded", text: "") }
            harness(.resolved) { $0.resolved = .with { $0.id = open.id } }
            tell { $0.kind = .status; $0.status = .working }
            return Done()
        case is AITurn:
            return turn
        case is AIInterrupt: return Done()
        case let r as AIUnqueue:
            guard let q = state.queue.first(where: { $0.ref == r.ref }) else { throw LinkError.refused(code: "not-queued", text: "") }
            tell { $0.kind = .queue; $0.queue = state.queue.filter { $0.ref != r.ref } }
            return AIUnqueue.Reply.with { $0.text = q.text; $0.images = received.last { $0.text == q.text }?.images ?? [] }
        case let r as AITitle:
            tell { $0.kind = .title; $0.title = r.title }
            return Done()
        case is AIFork: return AIFork.Reply.with { $0.conversation = "forked" }
        default: return Done()
        }
    }
    func got<R: WireRequest>(_: R.Type) -> [R] { asked.compactMap { $0 as? R } }
}

@MainActor
final class FakeRelay: ConversationRelay {
    nonisolated let welcome: AIWelcome
    private let host: Host
    private var out: AsyncStream<ConversationUpdate>.Continuation?
    private var ended = false

    init(_ host: Host) {
        self.host = host
        welcome = .with { [host] in $0.conversation = host.state.id; $0.features = Array(host.features); $0.images = host.images; $0.harness = host.state.harness }
        host.attach(self)
    }
    func updates(limit: Int, bytes: Int) async -> AsyncStream<ConversationUpdate> {
        AsyncStream { c in
            out = c
            var s = host.state
            let drop = max(0, s.items.count - limit)
            s.items.removeFirst(drop)
            s.omitted += drop
            if ended { c.yield(.ended(.replyLost)); c.finish() } else { c.yield(.state(s, cut: [], queueCut: false)) }
        }
    }
    func tell(_ u: ConversationUpdate) { out?.yield(u) }
    func end(_ e: LinkError?) {
        ended = true
        out?.yield(.ended(e))
        out?.finish()
    }
    func ask<R: WireRequest>(_ request: R) async throws -> R.Reply {
        // Lets what was written before go first, as a connection does.
        await Task.yield()
        guard !ended else { throw LinkError.notSent }
        return try host.handle(request) as! R.Reply
    }
    func item(_ id: String) async throws -> Item {
        guard let it = host.state.items.first(where: { $0.id == id }) else { throw LinkError.refused(code: "no-item", text: "") }
        var whole = it
        whole.text += " whole"
        return whole
    }
    func close() async {
        ended = true
        out?.finish()
        host.detach(self)
    }
}

/// A source over machines of memory, in a directory of its own.
@MainActor
final class Bench {
    let directory = FileManager.default.temporaryDirectory.appending(path: "devtools-store-" + UUID().uuidString)
    var machines: [FakeMachine]
    private(set) var source: LiveSource
    var clock = Date(timeIntervalSince1970: 1_798_537_260)
    static let pace = Pace(recheck: .milliseconds(80), retry: .milliseconds(5), ended: .milliseconds(300), echo: .milliseconds(40), reconnect: .milliseconds(600), save: .milliseconds(20))

    init(_ machines: FakeMachine...) {
        self.machines = machines
        source = Self.make(directory, machines, now: { Date() })
        reopen()
    }
    private static func make(_ directory: URL, _ machines: [FakeMachine], paired: [PairedMachine]? = nil, now: @escaping () -> Date) -> LiveSource {
        let links = Dictionary(uniqueKeysWithValues: machines.map { ($0.machine.id, $0) })
        return LiveSource(directory: directory, machines: paired ?? machines.map(\.machine), link: { m in links[m.id] ?? MainActor.assumeIsolated { FakeMachine(m.name, id: m.id) } }, pairing: { NoPairing() }, pace: pace, now: now)
    }
    /// The app as it is after it was ended: only the disk is left.
    /// `paired` are the machines it knows then, all without it.
    func reopen(paired: [PairedMachine]? = nil) { source = Self.make(directory, machines, paired: paired, now: { [weak self] in self?.clock ?? Date() }) }

    deinit { try? FileManager.default.removeItem(at: directory) }
}

/// Waits until something holds; fails after three seconds.
@MainActor
func until(_ what: String = "", _ holds: () -> Bool, at: SourceLocation = #_sourceLocation) async {
    for _ in 0..<600 {
        if holds() { return }
        try? await Task.sleep(for: .milliseconds(5))
    }
    Issue.record("it never came to that: \(what)", sourceLocation: at)
}

func question(_ id: String, token: String, _ text: String = "Which?") -> OpenRequest {
    .with {
        $0.id = id; $0.kind = .question; $0.token = token
        $0.questions = [.with { $0.id = text; $0.text = text; $0.options = [.with { $0.label = "A" }, .with { $0.label = "B" }] }]
    }
}

let one = "3f0c2a7e-5b1d-4c8a-9e6f-0a1b2c3d4e5f", two = "4f0c2a7e-5b1d-4c8a-9e6f-0a1b2c3d4e5f"

/// A pane of the demo: one frame, 58 columns, and nothing after it.
struct StillPane: PaneWatch {
    let frames: AsyncStream<Frame>
    let clipboard = AsyncStream<Data> { $0.finish() }

    init(pane: String) {
        let rows = [
            "$ go test ./...", "ok   orchard/internal/session   0.412s", "ok   orchard/internal/http      1.108s",
            "\u{1B}[0;31mFAIL\u{1B}[0m orchard/internal/mail      0.051s", "$ ",
        ]
        let frame = Frame.with {
            $0.pane = pane; $0.seq = 1; $0.cols = 58; $0.rows = 12; $0.full = true
            $0.lines = rows.enumerated().map { row in .with { $0.y = row.offset; $0.s = row.element } }
            $0.cursor = .with { $0.x = 2; $0.y = 4; $0.visible = true; $0.shape = "block" }
        }
        frames = AsyncStream { $0.yield(frame) }
    }

    func send(_ input: TerminalInput) async throws {}
    func wantClipboard(_ on: Bool) async throws {}
    func fit(cols: Int, rows: Int) async throws {}
    func giveBack() async throws {}
    func close() async {}
}

struct NoPairing: Pairing {
    private var machine: PairedMachine {
        PairedMachine(id: "0000000000000000000000000000a004", name: "workshop", user: "me", port: 22, addresses: ["workshop.example"], hostKey: Data(count: 32), signKey: Data(count: 32))
    }
    func begin(code: String, deviceName: String) async throws -> [String] { ["blur", "hood", "recycle"] }
    func finish() async throws -> PairedMachine { machine }
    func keysCode(deviceName: String) async throws -> String { "devtools-keys-1.demo" }
    func manual(machineCode: String) throws -> PairedMachine { machine }
    func cancel() async {}
}
