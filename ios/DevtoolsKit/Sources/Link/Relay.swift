import CryptoKit
import Foundation
import Wire

/// The connection to the host of a conversation.
actor Relay: ConversationRelay {
    nonisolated let welcome: AIWelcome
    private nonisolated let port: MessagePort
    private let ended: @Sendable () -> Void
    private var reading: Task<Void, Never>?
    private var updates: Updates?
    private var closed = false

    /// The conversation as the reader of `updates` knows it.
    private struct Updates {
        let out: AsyncStream<ConversationUpdate>.Continuation
        let limit: Int, bytes: Int
        /// The seq of the last event passed on, or of the state.
        var seq: UInt64 = 0
        /// The `ai.state` whose reply is still to come; the events until
        /// then wait in `held`.
        var asking: UInt64?
        var asked = ContinuousClock.now
        var held: [ConversationEvent] = []
        /// The reader is behind: nothing more until it has room for a state.
        var behind = false
        /// The host said that the conversation ended.
        var over = false
    }

    static let patience: Duration = .seconds(60)
    /// The conversation protocol has no ping. The machine ends a relay
    /// after 60 s without a byte (phonewire.RelaySilenceSeconds).
    static let keepalive: Duration = .seconds(20), silence: Duration = .seconds(50)
    /// Events that wait for the reader, or for a state.
    static let depth = 1024
    /// wire.MaxItem.
    static let maxItem: Int64 = 64 << 20

    /// Opens the relay and says hello. `ended` is called once it is over.
    static func open(_ conversation: String, on connection: SSHConnection, ended: @escaping @Sendable () -> Void) async throws -> Relay {
        let channel = try await PhoneChannel.open("relay " + conversation, on: connection)
        let timer = after(PhoneChannel.patience) { channel.close() }
        defer { timer.cancel() }
        do {
            // Nothing comes before the welcome, so it is read here, and the
            // port starts after it.
            try await channel.exec.write(encode(AIHello(), id: 0xFFFF_FFFF))
            guard let first = try await channel.next() else { throw LinkError.notReachable }
            let welcome: AIWelcome = try first.reply()
            guard welcome.conversation == conversation else {
                throw LinkError.refused(code: "wrong-conversation", text: "")
            }
            let relay = Relay(channel, welcome, ended)
            await relay.start()
            return relay
        } catch {
            channel.close()
            throw error
        }
    }

    private init(_ channel: PhoneChannel, _ welcome: AIWelcome, _ ended: @escaping @Sendable () -> Void) {
        port = MessagePort(channel)
        self.welcome = welcome
        self.ended = ended
    }

    private func start() {
        reading = Task { [port, ended] in
            let beat = Task {
                while !Task.isCancelled {
                    try? await Task.sleep(for: Self.keepalive)
                    if Task.isCancelled { return }
                    if port.channel.exec.pulse.silence > Self.silence {
                        port.channel.close()
                        return
                    }
                    _ = try? port.post(AITurn(), type: AITurn.type)
                    self.look()
                }
            }
            var error = LinkError.notReachable
            do {
                try await port.run { try await self.take($0) }
            } catch let e as LinkError {
                error = e
            } catch {}
            beat.cancel()
            self.finish(error)
            ended()
        }
    }

    func updates(limit: Int, bytes: Int) -> AsyncStream<ConversationUpdate> {
        let (stream, out) = AsyncStream.makeStream(of: ConversationUpdate.self, bufferingPolicy: .bufferingOldest(Self.depth))
        guard updates == nil, !closed else {
            out.finish()
            return stream
        }
        let bounded = welcome.features.contains(.stateLimit)
        updates = Updates(out: out, limit: bounded ? limit : 0, bytes: bounded ? bytes : 0)
        // First the events, then the state, so that none falls between.
        do {
            try port.post(AIWatch(), type: AIWatch.type)
            try askState()
        } catch {
            finish(error as? LinkError ?? .notReachable)
        }
        return stream
    }

    private func askState() throws {
        guard let u = updates else { return }
        updates?.asking = try port.post(AIState.with { $0.limit = u.limit; $0.bytes = u.bytes }, type: AIState.type)
        updates?.asked = .now
        updates?.held = []
        updates?.behind = false
    }

    /// A host that does not answer an `ai.state` is stuck. One whose bytes
    /// still come is answering, over a slow network.
    private func look() {
        guard let u = updates, u.asking != nil else { return }
        if min(ContinuousClock.now - u.asked, port.channel.exec.pulse.silence) > .seconds(30) { port.channel.close() }
    }

    private func take(_ message: Envelope) throws {
        if let id = message.id {
            if updates?.asking == id { try take(state: message.reply()) }
            // The others are of ai.watch and of the keepalive: their words
            // do not matter, only that they came.
            return
        }
        guard message.type == AIEvent.type, let u = updates, !u.over else { return }
        guard let event = try? message.decode(AIEvent.self).event else { return try askState() }
        if u.asking != nil {
            // More than fit are given up: the state is then asked for again,
            // since the events between would be missing.
            updates?.held.append(event)
            if u.held.count >= Self.depth { try askState() }
        } else {
            try take(event)
        }
    }

    private func take(state r: AIState.Reply) throws {
        guard let u = updates else { return }
        updates?.asking = nil
        updates?.held = []
        updates?.seq = r.state.seq
        guard give(.state(r.state, cut: Set(r.cut), queueCut: r.queue_cut)) else { return }
        if r.state.status == .ended { return over() }
        for event in u.held {
            // One of them may ask for the state again; it holds the rest.
            guard updates?.asking == nil, updates?.behind == false, updates?.over == false else { return }
            try take(event)
        }
    }

    private func take(_ event: ConversationEvent) throws {
        guard let u = updates, !u.behind else { return }
        if event.seq != 0 {
            if event.seq <= u.seq { return }
            guard event.seq == u.seq + 1 else { return try askState() }
            updates?.seq = event.seq
        }
        guard event.kind == .rewind || !event.needsState else { return try askState() }
        let taken = give(.event(event))
        if event.kind == .status, event.status == .ended { return over() }
        if taken, event.needsState { try askState() }
    }

    /// Passes one on. When the reader is behind, it is given a state as soon
    /// as it has room again, and no event before.
    private func give(_ update: ConversationUpdate) -> Bool {
        guard let u = updates else { return false }
        switch u.out.yield(update) {
        case .enqueued(let room) where room > 1: return true
        case .terminated: return false
        default: break
        }
        // One place is left, for the end.
        updates?.behind = true
        Task {
            try? await Task.sleep(for: .milliseconds(200))
            if self.updates?.behind == true, !self.closed { try? self.askState() }
        }
        return false
    }

    private func over() {
        updates?.over = true
        updates?.out.yield(.ended(nil))
        updates?.out.finish()
    }

    private func finish(_ error: LinkError) {
        if let u = updates, !u.over, !closed { u.out.yield(.ended(error)) }
        updates?.out.finish()
        closed = true
    }

    nonisolated func ask<R: WireRequest>(_ request: R) async throws -> R.Reply {
        var time = Self.patience
        if let s = request as? AISwitch { time += .milliseconds(s.wait_ms) }
        // A request that is given up is given up in the host as well, or it
        // might still be done much later. A send or an answer is not: it may
        // have been taken already, and is repeated with its client or token.
        let keep = R.self == AISend.self || R.self == AIAnswer.self
        return try await port.ask(request, within: time) { [port] id in
            if !keep { _ = try? port.post(AICancel.with { $0.request = id }, type: AICancel.type) }
        }
    }

    nonisolated func item(_ id: String) async throws -> Item {
        // The item may change while it is read; the host then answers the
        // next chunk with another sum, or an err.
        for _ in 0..<3 {
            var data = Data(), sum = ""
            while true {
                let r = try await ask(AIItem.with { $0.item = id; $0.offset = Int64(data.count); $0.sum = sum })
                guard r.offset == Int64(data.count), r.total <= Self.maxItem, Int64(data.count + r.data.count) <= r.total else {
                    throw LinkError.malformed("a chunk of another item")
                }
                if !sum.isEmpty, r.sum != sum { break }
                sum = r.sum
                data.append(r.data)
                if Int64(data.count) == r.total {
                    guard Data(SHA256.hash(data: data)).hex == sum, let item = try? JSONDecoder().decode(Item.self, from: data) else {
                        throw LinkError.malformed("an item that is not whole")
                    }
                    return item
                }
                guard !r.data.isEmpty else { throw LinkError.malformed("an empty chunk") }
            }
        }
        throw LinkError.refused(code: "changed", text: "")
    }

    func close() {
        closed = true
        updates?.out.finish()
        port.channel.close()
    }
}
