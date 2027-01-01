#if os(macOS)
    import CryptoKit
    import Foundation
    import Testing

    @testable import Link
    @testable import Wire

    @Suite(.serialized, .enabled(if: !RealMachine.program.isEmpty && !RealMachine.fakes.isEmpty, "DEVTOOLS_BIN and DEVTOOLS_FAKES name no programs"))
    struct RealDevtools {
        private let key = P256.Signing.PrivateKey()
        private let push = Curve25519.KeyAgreement.PrivateKey()

        private func with(_ body: (RealMachine) async throws -> Void) async throws {
            let real = try RealMachine()
            defer { real.stop() }
            do { try await body(real) } catch { Issue.record("\(error)\n\(real.logs)") }
        }

        private func pairing() -> SSHPairing {
            SSHPairing(keys: TestKeys(key), sshKey: key.publicKey.x963Representation, pushKey: push.publicKey.rawRepresentation, appVersion: "0.1 (1)")
        }

        private func pair(_ real: RealMachine) async throws -> PairedMachine {
            let command = try TerminalCommand.pair(real, "iphone")
            defer { command.end() }
            let pairing = pairing()
            let words = try await pairing.begin(code: command.code(), deviceName: "iPhone")
            try await command.answer("yes", to: words)
            let machine = try await pairing.finish()
            #expect(await eventually { !command.isRunning })
            #expect(command.status == 0, "\(command.text)")
            #expect(machine.hostKey == real.machine.hostKey.publicKey.rawRepresentation && machine.port == real.machine.port)
            return machine
        }

        @Test func aNoLeavesNothing() async throws {
            try await with { real in
                let command = try TerminalCommand.pair(real, "iphone")
                defer { command.end() }
                let pairing = pairing()
                let words = try await pairing.begin(code: command.code(), deviceName: "iPhone")
                try await command.answer("no", to: words)
                guard case .refused("refused", _)? = await linkError({ try await pairing.finish() }) else {
                    Issue.record("not refused")
                    return
                }
                #expect(await eventually { !command.isRunning })
                #expect(try String(contentsOfFile: real.machine.path("authorized_keys"), encoding: .utf8) == "")
            }
        }

        /// Where authorized_keys is declared: the user copies two codes and a
        /// line.
        @Test func pairsByHand() async throws {
            try await with { real in
                let pairing = pairing()
                let said = try real.devtools(
                    "pair", "iphone", "--key", await pairing.keysCode(deviceName: "iPhone"), "--address", "127.0.0.1", "--port", "\(real.machine.port)",
                    "--program", real.machine.path("bin/devtools"), "--sshd-key", real.machine.path("host_key.pub"))
                let lines = said.text.split(separator: "\n").map(String.init)
                let line = try #require(lines.first { $0.hasPrefix("restrict,") }, "\(said.text)")
                let code = try #require(lines.first { $0.hasPrefix("devtools-machine-1.") }, "\(said.text)")
                #expect(try String(contentsOfFile: real.machine.path("authorized_keys"), encoding: .utf8) == "")
                try real.machine.write("authorized_keys", line + "\n")
                let machine = try pairing.manual(machineCode: code)
                let link = SSHLink(machine, keys: TestKeys(key))
                await link.start()
                let info = try await link.online(server: false)
                #expect(info.device.id == machine.id)
                await link.stop()
            }
        }

        @Test func pairsAndWorksAndIsRemoved() async throws {
            try await with { real in
                let machine = try await pair(real)
                let link = SSHLink(machine, keys: TestKeys(key))
                await link.start()
                do { try await use(link, machine, real) } catch { Issue.record("\(error)\n\(real.logs)") }
                await link.stop()
            }
        }

        private func use(_ link: SSHLink, _ machine: PairedMachine, _ real: RealMachine) async throws {
            // Without a server the machine is online all the same.
            let info = try await link.online(server: false)
            #expect(info.device.id == machine.id && info.device.name == "iphone" && !info.server.running)
            #expect(!info.notifies)

            try real.startServer()
            try await link.online(within: 15)
            _ = try await first(of: link.serverStates()) { $0 }

            var entries: [CatalogEntry] = []
            for try await update in await link.catalog() { if case .entries(let e) = update { entries += e } }
            let app = real.machine.path("work/app")
            #expect(entries.contains { $0.path == app }, "\(entries.map(\.path))")

            // A conversation, started from the phone.
            let id = UUID().uuidString.lowercased()
            let start = AIStart.with {
                $0.conversation = id
                $0.cwd = app
                $0.harness = .claude
                $0.prompt = "Reply with exactly the word pong and nothing else."
            }
            let started = try await link.call(start)
            #expect(started.started, "\(started.why.rawValue) \(started.text)")
            // Asked again after a lost reply, it is the same one, and its
            // pane too, though the server has just seen the host in it.
            let again = try await link.call(start)
            #expect(again.started && again.pane == started.pane)

            let relay = try await link.relay(to: id)
            #expect(relay.welcome.conversation == id)
            let found: ConversationState = try await first(of: folded(await relay.updates(limit: 60, bytes: 524_288)), within: 15) { s in
                s.items.contains { $0.text.contains("pong") && $0.type != .user } ? s : nil
            }
            #expect(found.items.contains { $0.type == .user && $0.text.contains("exactly the word pong") })
            await relay.close()
            let items = try await link.call(Items.with { $0.conversation = id })
            #expect(items.items.contains { $0.text.contains("pong") })
            guard case .phone("no-host", _)? = await linkError({ try await link.relay(to: conversation) }) else {
                Issue.record("a conversation nobody runs has a host")
                return
            }

            // Its pane, and a key and a paste into a shell.
            let state = try await first(of: link.serverStates()) { s in s?.agents.values.contains { $0.conversation == id } == true ? s : nil }
            let agent = try #require(state.agents.values.first { $0.conversation == id })
            #expect(agent.pane == started.pane)
            let third = try await link.call(start)
            #expect(third.started && third.pane == started.pane)
            let watch = try await link.watch(session: agent.session, pane: agent.pane)
            let frame = try await first(of: watch.frames, within: 10) { $0 }
            #expect(frame.pane == agent.pane)
            try await watch.send(.key("ctrl+l", modifiers: 0, text: ""))
            try await watch.send(.paste("hello"))
            await watch.close()

            // The server is replaced while the phone looks.
            real.stopServer()
            #expect(await eventually(within: 15) { ((try? await first(of: link.statuses(), within: 1) { $0 }).map { if case .online(_, nil) = $0 { true } else { false } }) == true })
            try real.startServer()
            try await link.online(within: 20)

            // A file of the phone, and one method that is refused.
            let png = Data(base64Encoded: "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==")!
            let path = try await link.upload(name: "dot.png", png)
            #expect(FileManager.default.contents(atPath: path) == png)
            guard case .refused? = await linkError({ try await link.call(WorktreeDiff.with { $0.path = "/" }) }) else {
                Issue.record("a diff of / is given")
                return
            }

            // Removed while it is connected: it ends, and is not dialled again.
            let removed = try real.devtools("pair", "remove", "iphone")
            #expect(removed.status == 0, "\(removed.text)")
            let end = try await link.stopped(within: 20)
            #expect(end == .loginRefused || { if case .phone("revoked", _) = end { true } else { false } }(), "\(end)")
            #expect(try String(contentsOfFile: real.machine.path("authorized_keys"), encoding: .utf8) == "")
        }

        /// What the updates add up to, after each.
        private func folded(_ updates: AsyncStream<ConversationUpdate>) -> AsyncStream<ConversationState> {
            AsyncStream { out in
                let task = Task {
                    var state = ConversationState(), cut = Set<String>()
                    for await u in updates {
                        switch u {
                        case .state(let s, let c, _): (state, cut) = (s, c)
                        case .event(let e): state.fold(e, cut: &cut)
                        case .ended: break
                        }
                        out.yield(state)
                    }
                    out.finish()
                }
                out.onTermination = { _ in task.cancel() }
            }
        }
    }
#endif
