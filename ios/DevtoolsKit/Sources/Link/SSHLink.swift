import Foundation
import Network
import Wire

/// The link to one machine (`MachineLink`): one ssh connection, dialled
/// again whenever it ends, with at most eight channels: the bridge, four
/// relays and three calls. sshd allows ten.
public actor SSHLink: MachineLink {
    public nonisolated let machine: PairedMachine
    private let keys: any KeyProvider

    private var running: Task<Void, Never>?
    /// Counts `start` and `stop`: what an earlier run still does when it is
    /// over changes nothing here.
    private var run = 0
    private var connection: SSHConnection?
    /// `info` has answered on `connection`: others may use it.
    private var ready = false
    private var bridge: Bridge?
    private var status = Followed(LinkStatus.idle, depth: 16)
    private var state = Followed<ServerState?>(nil, depth: 1)
    /// When the machine was last connected, or first missed.
    private var missing: Date?
    /// Why the machine ended it for good, as a channel heard it.
    private var refused: LinkError?
    /// Ends the wait for the next dial.
    private var waiting: OneShot<Void>?

    private let calls = Slots(3), relays = Slots(4)

    public init(_ machine: PairedMachine, keys: any KeyProvider) {
        self.machine = machine
        self.keys = keys
    }

    /// The waits between dials, in seconds: the last one goes on.
    static let backoff: [Double] = [0.5, 1, 2, 4, 8, 15]
    /// After a refused login. sshd slows down, and in the end shuts out, an
    /// address whose logins keep failing (PerSourcePenalties).
    static let refusedWait: Double = 60
    /// Between tries to reach the server of a machine that has none.
    static let bridgeBackoff: [Double] = [0.3, 0.5, 1, 2, 5, 10]

    public func start() async {
        if running != nil {
            waiting?.resolve(.success(()))
            return
        }
        run += 1
        refused = nil
        missing = nil
        status.set(.connecting)
        running = Task { [run] in await self.keepUp(run) }
    }

    public func stop() async {
        run += 1
        running?.cancel()
        running = nil
        waiting?.resolve(.success(()))
        let old = connection
        lost()
        missing = nil
        status.set(.idle)
        await old?.close()
    }

    public func statuses() -> AsyncStream<LinkStatus> {
        status.follow { [weak self] id in Task { await self?.dropStatus(id) } }
    }
    private func dropStatus(_ id: Int) { status.drop(id) }

    public func serverStates() -> AsyncStream<ServerState?> {
        state.follow { [weak self] id in Task { await self?.dropState(id) } }
    }
    private func dropState(_ id: Int) { state.drop(id) }

    /// Nothing of a connection is left.
    private func lost() {
        connection = nil
        ready = false
        bridge = nil
        if state.value != nil { state.set(nil) }
    }

    // Dialling.

    private func keepUp(_ run: Int) async {
        let network = NWPathMonitor()
        let watching = Task {
            // The first is the network as it is.
            var usable: Bool?
            for await path in network {
                let now = path.status == .satisfied
                if now, usable == false { self.waiting?.resolve(.success(())) }
                usable = now
            }
        }
        defer {
            watching.cancel()
            network.cancel()
        }
        var tries = 0
        while run == self.run {
            var error = LinkError.notReachable
            var everywhere = true
            do {
                try await connect(run)
                tries = 0
            } catch let e as DialFailure {
                error = e.error
                everywhere = e.everywhere
            } catch let e as LinkError {
                error = e
            } catch {}
            guard run == self.run else { return }
            if let refused { error = refused }
            connection?.drop()
            lost()

            switch error {
            case .locked:
                // The app was locked and stops the link itself.
                running = nil
                status.set(.idle)
                return
            case .keyLost, .appTooOld, .noDevtools, .phone(code: "revoked", _), .phone(code: "unknown-device", _):
                running = nil
                status.set(.stopped(error))
                return
            case .hostKeyChanged where everywhere:
                running = nil
                status.set(.stopped(error))
                return
            default: break
            }
            let since = missing ?? Date()
            missing = since
            status.set(.offline(error, since: since))
            let wait = error == .loginRefused ? Self.refusedWait : Self.backoff[min(tries, Self.backoff.count - 1)]
            tries += 1
            // Several phones, or several machines, do not dial in step.
            await pause(wait * Double.random(in: 0.8...1.2))
        }
    }

    private func pause(_ seconds: Double) async {
        let turn = OneShot<Void>()
        waiting = turn
        let timer = after(.seconds(seconds)) { turn.resolve(.success(())) }
        try? await turn.value(cancelled: .notSent)
        timer.cancel()
        waiting = nil
    }

    /// Dials, and stays until the connection has ended. Throws when it did
    /// not come up.
    private func connect(_ run: Int) async throws {
        let target = SSHTarget(user: machine.user, port: machine.port, addresses: machine.addresses, hostKey: machine.hostKey)
        let connection = try await SSHConnection.dial(target, key: keys.loginKey())
        guard run == self.run else {
            connection.drop()
            return
        }
        self.connection = connection
        let info: InfoReply
        do {
            info = try await exchange(Info(), on: connection).reply
        } catch LinkError.notSent {
            // Of a connection that ended, or answered no channel.
            throw LinkError.notReachable
        }
        guard run == self.run, connection.isOpen else { throw LinkError.notReachable }
        // The key of this phone may let it in as another device, or at
        // another account: what is kept for this one is not for that.
        guard info.device.id == machine.id else { throw LinkError.phone(code: "unknown-device", text: "") }
        ready = true
        missing = nil
        status.set(.online(info: info, server: nil))

        let bridges = Task { await self.keepBridge(info, on: connection, run) }
        await connection.closed()
        bridges.cancel()
        await bridges.value
    }

    private func keepBridge(_ info: InfoReply, on connection: SSHConnection, _ run: Int) async {
        var tries = 0
        while run == self.run, connection.isOpen, !Task.isCancelled {
            do {
                let bridge = try await retryingBusy { try await Bridge.open(on: connection) }
                guard run == self.run else { return bridge.close() }
                self.bridge = bridge
                tries = 0
                status.set(.online(info: info, server: bridge.welcome))
                let dead = await bridge.run { await self.changed($0, run) }
                guard run == self.run else { return }
                self.bridge = nil
                // A server that is replaced is away for half a second, and
                // the connection may be on its way out: neither is worth a
                // word if it is over at once.
                if dead { return connection.drop() }
                state.set(nil)
                if connection.isOpen { status.set(.online(info: info, server: nil)) }
            } catch LinkError.notReachable {
                // No answer at all, not even that of `devtools phone`.
                return connection.drop()
            } catch {
                heard(error, on: connection)
            }
            try? await Task.sleep(for: .seconds(Self.bridgeBackoff[min(tries, Self.bridgeBackoff.count - 1)]))
            tries += 1
        }
    }

    private func changed(_ s: ServerState, _ run: Int) {
        if run == self.run { state.set(s) }
    }

    /// A channel that is refused because the device was removed ends the
    /// link, whatever the channel was for.
    private func heard(_ error: any Error, on connection: SSHConnection) {
        switch error as? LinkError {
        case .phone(code: "revoked", _)?, .phone(code: "unknown-device", _)?:
            guard connection === self.connection else { return }
            refused = error as? LinkError
            connection.drop()
        default: break
        }
    }

    // What others ask.

    private func online() throws -> SSHConnection {
        guard ready, let connection, connection.isOpen else { throw LinkError.notSent }
        return connection
    }

    private func server() throws -> Bridge {
        guard let bridge else { throw LinkError.notSent }
        return bridge
    }

    public func ask<R: WireRequest>(_ request: R) async throws -> R.Reply { try await server().ask(request) }

    public func catalog() async -> AsyncThrowingStream<CatalogUpdate, any Error> {
        guard let bridge else { return AsyncThrowingStream { $0.finish(throwing: LinkError.notSent) } }
        return await bridge.catalog()
    }

    public func watch(session: String, pane: String) async throws -> any PaneWatch {
        try await server().watch(session: session, pane: pane)
    }

    public func call<C: CallRequest>(_ request: C) async throws -> C.Reply {
        try await inSlot { try await self.exchange(request, on: $0).reply }
    }

    public func upload(name: String, _ data: Data) async throws -> String {
        let request = ImagePut.with { $0.name = name; $0.size = Int64(data.count) }
        return try await inSlot { try await self.exchange(request, sending: data, on: $0).reply.path }
    }

    public func download(_ request: ImageGet) async throws -> (ImageGet.Reply, Data) {
        try await inSlot { try await self.exchange(request, taking: { Int($0.size) }, on: $0) }
    }

    /// The longest image that is taken: more than the machine stores.
    static let maxImage = 64 << 20

    private func inSlot<T: Sendable>(_ body: (SSHConnection) async throws -> T) async throws -> T {
        _ = try online()
        try await calls.enter()
        do {
            let out = try await body(online())
            await calls.leave()
            return out
        } catch {
            await calls.leave()
            throw error
        }
    }

    /// One call: its channel, its request with the bytes that follow it, its
    /// reply with those that follow that. An error before the request went
    /// out says that nothing was done; `replyLost` that it may have been.
    private func exchange<C: CallRequest>(
        _ request: C, sending body: Data = Data(), taking size: @Sendable (C.Reply) -> Int = { _ in 0 }, on connection: SSHConnection
    ) async throws -> (reply: C.Reply, body: Data) {
        let framed = try encode(request, id: 1)
        let channel: PhoneChannel
        do {
            channel = try await retryingBusy { try await PhoneChannel.open("call " + C.type, on: connection) }
        } catch {
            heard(error, on: connection)
            throw (error as? LinkError) == .notReachable ? LinkError.notSent : error
        }
        let late = after(.seconds(C.seconds + callGrace)) { channel.close() }
        defer {
            late.cancel()
            channel.close()
        }
        return try await withTaskCancellationHandler {
            // Beside the reading: a machine that refuses an image says so
            // before it has read all of it.
            let sent = OneShot<LinkError?>()
            channel.exec.post(framed) { sent.resolve(.success($0)) }
            let sending = Task {
                for start in stride(from: 0, to: body.count, by: 256 << 10) {
                    let from = body.startIndex + start
                    try await channel.exec.write(Data(body[from..<min(from + 256 << 10, body.endIndex)]))
                }
            }
            defer { sending.cancel() }
            guard let message = try await channel.next() else {
                if sent.isResolved, let e = try await sent.value(cancelled: .replyLost) { throw e }
                throw LinkError.replyLost
            }
            guard message.id == 1 else { throw LinkError.malformed("a reply to another request") }
            let reply: C.Reply = try message.reply()
            let count = size(reply)
            guard (0...Self.maxImage).contains(count) else { throw LinkError.malformed("an image of \(count) bytes") }
            guard count > 0 else { return (reply, Data()) }
            guard let bytes = await channel.bytes(count) else { throw LinkError.replyLost }
            return (reply, bytes)
        } onCancel: {
            channel.close()
        }
    }

    public func relay(to conversation: String) async throws -> any ConversationRelay {
        _ = try online()
        try await relays.enter()
        do {
            let connection = try online()
            do {
                return try await retryingBusy {
                    try await Relay.open(conversation, on: connection) { [relays] in Task { await relays.leave() } }
                }
            } catch {
                heard(error, on: connection)
                throw error
            }
        } catch {
            await relays.leave()
            throw error
        }
    }

    /// The machine has as many channels as it takes, those of a connection
    /// that died unseen among them: it is asked again after a second.
    private func retryingBusy<T: Sendable>(_ body: () async throws -> T) async throws -> T {
        for _ in 0..<4 {
            do {
                return try await body()
            } catch LinkError.phone(code: "busy", _) {
                try? await Task.sleep(for: .seconds(1))
                if Task.isCancelled { throw LinkError.notSent }
            }
        }
        return try await body()
    }
}
