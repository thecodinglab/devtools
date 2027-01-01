import Foundation
import NIOCore
import NIOSSH
import NIOTransportServices
import Network
import Synchronization
import Wire

/// Where to log in, and the one host key that is accepted there.
struct SSHTarget: Sendable {
    var user: String
    var port: Int
    /// In the order to try them.
    var addresses: [String]
    /// Raw ed25519, 32 bytes.
    var hostKey: Data
}

/// Why no connection came up.
struct DialFailure: Error {
    var error: LinkError
    /// Every address gave this answer. A wrong host key at one address while
    /// another did not answer may be a stranger's machine that has the
    /// address of ours in the network the phone is in now.
    var everywhere: Bool
}

/// One ssh connection, logged in. It has no channel of its own; it ends
/// with `close`, or when the network or the machine ends it, and its
/// channels end with it.
final class SSHConnection: Sendable {
    private let channel: any Channel
    private let pulse: Pulse

    private init(_ channel: any Channel, _ pulse: Pulse) {
        self.channel = channel
        self.pulse = pulse
    }

    /// How long one address has to answer, until its host key is checked,
    /// and how long the login may take after that.
    static let greeting: Duration = .seconds(12), login: Duration = .seconds(15)
    /// How much later each further address is tried.
    static let stagger: Duration = .milliseconds(300)

    /// Tries the addresses, one shortly after the other, and logs in at the
    /// first that shows the pinned host key. The others are left before
    /// they are told who logs in. A cancelled task ends every attempt.
    static func dial(_ target: SSHTarget, key: LoginKey) async throws(DialFailure) -> SSHConnection {
        guard !target.addresses.isEmpty else { throw DialFailure(error: .notReachable, everywhere: true) }
        let (won, errors) = await withTaskGroup(of: Result<Login, LinkError>.self) { group in
            for (i, address) in target.addresses.enumerated() {
                group.addTask {
                    if i > 0 { try? await Task.sleep(for: stagger * i) }
                    return Task.isCancelled ? .failure(.notReachable) : await greet(address, target)
                }
            }
            var won: Login?
            var errors: [LinkError] = []
            for await result in group {
                switch result {
                case .success(let login) where won == nil:
                    won = login
                    group.cancelAll()
                case .success(let login): login.fail(.notReachable)
                case .failure(let e): errors.append(e)
                }
            }
            return (won, errors)
        }
        guard let won else {
            let told = errors.first { $0 == .hostKeyChanged } ?? errors.first { $0 != .notReachable } ?? .notReachable
            throw DialFailure(error: told, everywhere: errors.allSatisfy { $0 == told })
        }
        do {
            return SSHConnection(try await won.finish(as: target.user, with: key), won.pulse)
        } catch {
            throw DialFailure(error: error as? LinkError ?? .notReachable, everywhere: true)
        }
    }

    /// Connects to one address, up to the point where the machine has shown
    /// the pinned host key and waits for the login.
    private static func greet(_ address: String, _ target: SSHTarget) async -> Result<Login, LinkError> {
        guard let login = Login(hostKey: target.hostKey) else { return .failure(.malformed("the pinned host key is none")) }
        let tcp = NWProtocolTCP.Options()
        tcp.noDelay = true
        tcp.enableKeepalive = true
        tcp.keepaliveIdle = 15
        tcp.keepaliveInterval = 5
        tcp.keepaliveCount = 3
        let bootstrap = NIOTSConnectionBootstrap(group: NIOTSEventLoopGroup.singleton)
            .connectTimeout(.seconds(10))
            .tcpOptions(tcp)
            .channelInitializer { channel in
                login.attach(channel)
                return channel.eventLoop.makeCompletedFuture {
                    let config = SSHClientConfiguration(userAuthDelegate: login, serverAuthDelegate: login)
                    try channel.pipeline.syncOperations.addHandlers([
                        PulseHandler(login.pulse),
                        NIOSSHHandler(role: .client(config), allocator: channel.allocator, inboundChildChannelInitializer: nil),
                        LoginHandler(login),
                    ])
                }
            }
        let late = after(greeting) { login.fail(.notReachable) }
        defer { late.cancel() }
        bootstrap.connect(host: address, port: target.port).whenFailure { _ in login.fail(.notReachable) }
        do {
            try await login.greeted.value(cancelled: .notReachable)
            return .success(login)
        } catch {
            let e = error as? LinkError ?? .notReachable
            login.fail(e)
            return .failure(e)
        }
    }

    var isOpen: Bool { channel.isActive }

    /// Closes the connection and all its channels; returns once it is
    /// closed.
    func close() async {
        channel.close(promise: nil)
        await closed()
    }

    /// Closes it without waiting.
    func drop() { channel.close(promise: nil) }

    /// Waits until the connection has ended, whoever ended it.
    func closed() async { try? await channel.closeFuture.get() }

    /// Whether a channel that was asked for so long ago will not come any
    /// more. The answer waits behind what the connection carries already,
    /// such as an upload over a slow network; one that has carried nothing
    /// for as long is dead, though TCP keeps it alive.
    static func givesUp(waited: Duration, silent: Duration) -> Bool {
        waited >= PhoneChannel.patience && silent >= PhoneChannel.patience || waited >= .seconds(120)
    }

    /// Starts `command` in a new session channel, without a terminal.
    /// Throws `notSent` when there is no connection, `phone` with "busy"
    /// when the machine takes no further channel, and `notReachable` when it
    /// does not answer (`givesUp`): the connection is closed then, so that
    /// its owner dials again.
    func exec(_ command: String) async throws -> ExecChannel {
        let exec = ExecChannel(connection: pulse)
        let opened = OneShot<Void>()
        let parent = channel
        parent.eventLoop.execute {
            guard parent.isActive, let ssh = try? parent.pipeline.syncOperations.handler(type: NIOSSHHandler.self) else {
                opened.resolve(.failure(LinkError.notSent))
                return
            }
            let promise = parent.eventLoop.makePromise(of: (any Channel).self)
            promise.futureResult.whenFailure { error in
                let refused = (error as? NIOSSHError)?.type == .channelSetupRejected
                opened.resolve(.failure(refused ? LinkError.phone(code: "busy", text: "") : .notSent))
            }
            ssh.createChannel(promise) { child, _ in
                child.setOption(ChannelOptions.allowRemoteHalfClosure, value: true).flatMapThrowing {
                    try child.pipeline.syncOperations.addHandler(ExecHandler(exec, command: command, opened: opened))
                }
            }
        }
        let late = Task { [pulse] in
            let asked = ContinuousClock.now
            var wait = PhoneChannel.patience
            while (try? await Task.sleep(for: wait)) != nil {
                guard !Self.givesUp(waited: .now - asked, silent: pulse.silence) else {
                    if opened.resolve(.failure(LinkError.notReachable)) { parent.close(promise: nil) }
                    return
                }
                wait = .seconds(1)
            }
        }
        defer { late.cancel() }
        do {
            try await opened.value(cancelled: .notSent)
        } catch {
            exec.close()
            throw error
        }
        return exec
    }
}

/// The way of one connection through its login, and what NIOSSH asks on it:
/// whether the host key is right, and what to log in with.
private final class Login: NIOSSHClientServerAuthenticationDelegate, NIOSSHClientUserAuthenticationDelegate, Sendable {
    private struct State {
        var channel: (any Channel)?
        var failed = false
        /// What NIOSSH waits for once the host key was right.
        var asked: EventLoopPromise<NIOSSHUserAuthenticationOffer?>?
        var offered = false
    }

    private let state = Mutex(State())
    private let hostKey: NIOSSHPublicKey
    /// The host key was right and the machine waits for a login.
    let greeted = OneShot<Void>()
    /// The machine took it.
    let accepted = OneShot<Void>()
    let pulse = Pulse()

    init?(hostKey raw: Data) {
        // The wire form of an ed25519 key: two strings with their lengths.
        guard raw.count == 32 else { return nil }
        var blob = Data()
        for part in [Data("ssh-ed25519".utf8), raw] {
            withUnsafeBytes(of: UInt32(part.count).bigEndian) { blob.append(contentsOf: $0) }
            blob.append(part)
        }
        guard let key = try? NIOSSHPublicKey(openSSHPublicKey: "ssh-ed25519 " + blob.base64EncodedString()) else { return nil }
        hostKey = key
    }

    func attach(_ channel: any Channel) {
        let failed = state.withLock { s in
            s.channel = channel
            return s.failed
        }
        if failed { channel.close(promise: nil) }
    }

    /// Ends the attempt, or the connection it became.
    func fail(_ error: LinkError) {
        greeted.resolve(.failure(error))
        accepted.resolve(.failure(error))
        let (channel, asked) = state.withLock { s in
            defer { s.asked = nil }
            s.failed = true
            return (s.channel, s.asked)
        }
        asked?.fail(error)
        channel?.close(promise: nil)
    }

    /// Whether the key was offered and nothing was heard of it yet.
    var isOffered: Bool { state.withLock { $0.offered } && !accepted.isResolved }

    func validateHostKey(hostKey shown: NIOSSHPublicKey, validationCompletePromise: EventLoopPromise<Void>) {
        if shown == hostKey {
            validationCompletePromise.succeed(())
        } else {
            validationCompletePromise.fail(LinkError.hostKeyChanged)
        }
    }

    func nextAuthenticationType(
        availableMethods: NIOSSHAvailableUserAuthenticationMethods, nextChallengePromise: EventLoopPromise<NIOSSHUserAuthenticationOffer?>
    ) {
        // Asked a second time: the machine did not take the key.
        let refusal: LinkError? = state.withLock { s in
            if s.failed { return .notReachable }
            if s.offered { return .loginRefused }
            s.asked = nextChallengePromise
            return nil
        }
        if let refusal {
            nextChallengePromise.fail(refusal)
        } else {
            greeted.resolve(.success(()))
        }
    }

    /// Logs in with `key`, which is held no longer than this takes.
    func finish(as user: String, with key: LoginKey) async throws -> any Channel {
        let ssh: NIOSSHPrivateKey =
            switch key {
            case .enclave(let k): NIOSSHPrivateKey(secureEnclaveP256Key: k)
            case .ed25519(let k): NIOSSHPrivateKey(ed25519Key: k)
            #if targetEnvironment(simulator) || os(macOS)
                case .p256(let k): NIOSSHPrivateKey(p256Key: k)
            #endif
            }
        let asked = state.withLock { s in
            defer { s.asked = nil }
            s.offered = true
            return s.asked
        }
        let late = after(SSHConnection.login) { [self] in fail(.notReachable) }
        defer { late.cancel() }
        asked?.succeed(NIOSSHUserAuthenticationOffer(username: user, serviceName: "", offer: .privateKey(.init(privateKey: ssh))))
        do {
            try await accepted.value(cancelled: .notReachable)
        } catch {
            fail(error as? LinkError ?? .notReachable)
            throw error
        }
        guard let channel = state.withLock({ $0.failed ? nil : $0.channel }) else { throw LinkError.notReachable }
        return channel
    }
}

/// The start of the pipeline of a connection: hears that bytes came, those
/// with which the machine makes room for an upload as well.
private final class PulseHandler: ChannelInboundHandler {
    typealias InboundIn = NIOAny
    private let pulse: Pulse

    init(_ pulse: Pulse) { self.pulse = pulse }

    func channelRead(context: ChannelHandlerContext, data: NIOAny) {
        pulse.beat()
        context.fireChannelRead(data)
    }
}

/// The end of the pipeline of a connection: hears how the login went, and
/// closes the connection after any error, which NIOSSH leaves to us.
private final class LoginHandler: ChannelInboundHandler {
    typealias InboundIn = Never
    private let login: Login

    init(_ login: Login) { self.login = login }

    func userInboundEventTriggered(context: ChannelHandlerContext, event: Any) {
        switch event {
        case is UserAuthSuccessEvent:
            login.accepted.resolve(.success(()))
        case let e as NIOTSNetworkEvents.WaitingForConnectivity:
            // Network.framework would wait for a better network. Without one
            // that may come, as with a VPN that is just starting. A machine
            // that refused has nothing on that port.
            if case .posix(.ECONNREFUSED) = e.transientError { login.fail(.notReachable) }
        default: break
        }
        context.fireUserInboundEventTriggered(event)
    }

    func channelInactive(context: ChannelHandlerContext) {
        login.fail(.notReachable)
        context.fireChannelInactive()
    }

    func errorCaught(context: ChannelHandlerContext, error: any Error) {
        switch error {
        case let e as LinkError: login.fail(e)
        case let e as NIOSSHError: login.fail(.malformed("ssh: \(e.type)"))
        case is ChannelError, is NWError, is IOError: login.fail(.notReachable)
        default:
            // Nothing else fails while the key is offered but signing with
            // it: the approval was thrown away meanwhile.
            login.fail(login.isOffered ? .locked : .notReachable)
        }
        context.close(promise: nil)
    }
}
