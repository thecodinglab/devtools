#if os(macOS)
    import CryptoKit
    import Foundation
    import NIOCore
    import NIOSSH
    import NIOTransportServices
    import Synchronization
    import Wire

    /// A sshd that takes every login, and leaves every channel it is asked
    /// for without an answer, while the connection lives on.
    final class MuteServer: Sendable {
        private struct State {
            var logins = 0
            /// The answers, which are never given while the connection lives.
            var asked: [EventLoopPromise<Void>] = []
            var open: [any Channel] = []
        }
        private final class Seen: NIOSSHServerUserAuthenticationDelegate, Sendable {
            let state = Mutex(State())
            var supportedAuthenticationMethods: NIOSSHAvailableUserAuthenticationMethods { .publicKey }

            func requestReceived(request: NIOSSHUserAuthenticationRequest, responsePromise: EventLoopPromise<NIOSSHUserAuthenticationOutcome>) {
                state.withLock { $0.logins += 1 }
                responsePromise.succeed(.success)
            }
        }

        private let seen: Seen
        private let listener: any Channel
        let machine: PairedMachine

        var logins: Int { seen.state.withLock { $0.logins } }
        var asked: Int { seen.state.withLock { $0.asked.count } }

        init() async throws {
            let key = Curve25519.Signing.PrivateKey()
            let seen = Seen()
            listener = try await NIOTSListenerBootstrap(group: NIOTSEventLoopGroup.singleton)
                .childChannelInitializer { channel in
                    channel.eventLoop.makeCompletedFuture {
                        seen.state.withLock { $0.open.append(channel) }
                        let config = SSHServerConfiguration(hostKeys: [NIOSSHPrivateKey(ed25519Key: key)], userAuthDelegate: seen)
                        try channel.pipeline.syncOperations.addHandler(
                            NIOSSHHandler(role: .server(config), allocator: channel.allocator) { _, _ in
                                let never = channel.eventLoop.makePromise(of: Void.self)
                                seen.state.withLock { $0.asked.append(never) }
                                return never.futureResult
                            })
                    }
                }
                .bind(host: "127.0.0.1", port: 0).get()
            self.seen = seen
            machine = PairedMachine(
                id: "0", name: "x", user: "x", port: listener.localAddress?.port ?? 0, addresses: ["127.0.0.1"],
                hostKey: key.publicKey.rawRepresentation, signKey: Data())
        }

        func stop() async {
            let (open, asked) = seen.state.withLock { ($0.open, $0.asked) }
            for c in open { try? await c.close() }
            for p in asked { p.fail(ChannelError.eof) }
            try? await listener.close()
        }
    }
#endif
