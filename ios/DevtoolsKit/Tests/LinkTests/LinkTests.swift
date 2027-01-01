#if os(macOS)
    import CryptoKit
    import Foundation
    import Testing

    @testable import Link
    @testable import Wire

    /// The link against a private sshd and the stand-in.
    @Suite(.serialized) struct Links {
        @Test func logsInAndHearsTheServer() async throws {
            try await withLink { machine, link in
                let info = try await link.online()
                #expect(info.device.id == machine.device && info.machine == "atlas")
                let state = try await first(of: link.serverStates()) { $0 }
                #expect(state.rev == 7 && state.agents["p1"]?.status == .working)

                // A window's things are not said, and what is claimed is.
                let hello = try #require(machine.done("hello").first?.split(separator: " "))
                #expect(hello[1] == "interactive" && hello[3] == "False")
                #expect(hello[2].split(separator: ",").contains("view-passive"))

                _ = try await link.ask(Search.with { $0.text = "blocked" })
                let next = try await first(of: link.serverStates()) { $0?.agents["p1"]?.status == .blocked ? $0 : nil }
                #expect(next.rev == 8)
                #expect(machine.done("state.get").isEmpty)

                // A missed delta: the whole state is asked for once.
                _ = try await link.ask(Search.with { $0.text = "gap done idle" })
                let last = try await first(of: link.serverStates()) { $0?.agents["p1"]?.status == .idle ? $0 : nil }
                #expect(last.rev == 11)
                #expect(machine.done("state.get").count == 1)

                #expect(await linkError { try await link.ask(Search.with { $0.text = "err" }) } == .refused(code: "invalid", text: "no such search"))
            }
        }

        @Test func callsCarryRequestsAndBytes() async throws {
            try await withLink { machine, link in
                try await link.online(server: false)
                let added = try await link.call(WorktreeAdd.with { $0.branch = "fix" })
                #expect(added.path == "/w/fix" && added.created)
                #expect(await linkError { try await link.call(WorktreePlan()) } == .refused(code: "unsupported", text: ""))

                let photo = Data((0..<3_000_000).map { UInt8(truncatingIfNeeded: $0 &* 31) })
                #expect(try await link.upload(name: "a.png", photo) == "/s/a.png")
                #expect(machine.done("image") == ["image 3000000 " + Data(SHA256.hash(data: photo)).hex])
                // Refused before its bytes were read.
                #expect(await linkError { try await link.upload(name: "refuse", photo) } == .refused(code: "invalid", text: "not an image"))

                let (reply, bytes) = try await link.download(ImageGet.with { $0.conversation = conversation })
                #expect(reply.media_type == "image/png" && bytes.count == 280_000 && bytes.prefix(3) == Data([10, 0, 105]))
                // Bytes that stop short are no image.
                #expect(await linkError { try await link.download(ImageGet.with { $0.index = 1 }) } == .replyLost)
            }
        }

        @Test func neverMoreThanThreeCallsAndFourRelays() async throws {
            try await withLink { machine, link in
                try await link.online()
                try await withThrowingTaskGroup(of: Void.self) { group in
                    for _ in 0..<8 { group.addTask { _ = try await link.call(PushTest()) } }
                    try await group.waitForAll()
                }
                var now = 0, most = 0
                for l in machine.done where l == "start" || l == "stop" {
                    now += l == "start" ? 1 : -1
                    most = max(most, now)
                }
                #expect(most == 3 && now == 0)

                var open: [any ConversationRelay] = []
                for _ in 0..<4 { open.append(try await link.relay(to: conversation)) }
                let fifth = Task { try await link.relay(to: conversation) }
                try await Task.sleep(for: .milliseconds(500))
                #expect(machine.done("channel relay").count == 4)
                await open[0].close()
                _ = try await fifth.value
                #expect(machine.done("channel relay").count == 5)
                // One that is given up while it waits takes no place.
                let sixth = Task { try await link.relay(to: conversation) }
                try await Task.sleep(for: .milliseconds(100))
                sixth.cancel()
                #expect(await linkError { try await sixth.value } == .notSent)
                await open[1].close()
                _ = try await link.relay(to: conversation)
            }
        }

        @Test func aBusyMachineIsAskedAgain() async throws {
            try await withLink({ try $0.write("busy", "2") }) { machine, link in
                try await link.online()
                #expect(machine.done("busy").count == 2)
            }
        }

        // MARK: What ends a link

        @Test func anotherHostKeyIsNeverTrusted() async throws {
            let machine = try Machine()
            defer { machine.stop() }
            var other = machine.paired
            other.hostKey = Curve25519.Signing.PrivateKey().publicKey.rawRepresentation
            let link = SSHLink(other, keys: TestKeys(machine.key))
            await link.start()
            let why = try await link.stopped()
                #expect(why == .hostKeyChanged)
            // The machine never learned who wanted to log in.
            #expect(machine.done.isEmpty)
            #expect(!machine.log.contains("Accepted") && !machine.log.contains("publickey") && !machine.log.contains("user " + NSUserName()))

            // With an address that did not answer it may be a stranger's
            // machine: it is not trusted either, but tried again.
            other.addresses = ["nowhere.invalid", "127.0.0.1"]
            let mixed = SSHLink(other, keys: TestKeys(machine.key))
            await mixed.start()
            #expect(try await mixed.offline(within: 20) == .hostKeyChanged)
            await mixed.stop()
            await link.stop()
        }

        @Test func anAddressThatDoesNotAnswerHidesNoOther() async throws {
            let machine = try Machine()
            defer { machine.stop() }
            var other = machine.paired
            other.addresses = ["nowhere.invalid", "127.0.0.1"]
            let link = SSHLink(other, keys: TestKeys(machine.key))
            let start = ContinuousClock.now
            await link.start()
            try await link.online()
            #expect(ContinuousClock.now - start < .seconds(5))
            await link.stop()
        }

        /// A sshd that hangs: it takes the connection and never greets.
        @Test func aMachineThatSaysNothingIsGivenUp() async throws {
            let port = try Machine.freePort()
            let fd = socket(AF_INET, SOCK_STREAM, 0)
            defer { close(fd) }
            var a = sockaddr_in()
            a.sin_family = sa_family_t(AF_INET)
            a.sin_port = UInt16(port).bigEndian
            a.sin_addr.s_addr = inet_addr("127.0.0.1")
            let bound = withUnsafePointer(to: &a) {
                $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { bind(fd, $0, socklen_t(MemoryLayout<sockaddr_in>.size)) }
            }
            #expect(bound == 0 && listen(fd, 8) == 0)
            let link = SSHLink(
                PairedMachine(id: "0", name: "x", user: "x", port: port, addresses: ["127.0.0.1"], hostKey: Data(repeating: 1, count: 32), signKey: Data()),
                keys: TestKeys(P256.Signing.PrivateKey()))
            await link.start()
            #expect(try await link.offline(within: 20) == .notReachable)
            await link.stop()
        }

        /// A sshd whose connection lives and which never answers a channel.
        @Test func aMachineThatNeverOpensAChannelIsGivenUpAndDialledAgain() async throws {
            let mute = try await MuteServer()
            let link = SSHLink(mute.machine, keys: TestKeys(P256.Signing.PrivateKey()))
            await link.start()
            #expect(try await link.offline(within: 22) == .notReachable)
            #expect(await eventually { mute.logins >= 2 }, "it dials again")
            #expect(mute.asked >= 1)
            await link.stop()
            await mute.stop()
        }

        @Test func aChannelMayWaitWhileOtherBytesComeAndNotForEver() {
            let s = SSHConnection.self
            #expect(!s.givesUp(waited: .seconds(14), silent: .seconds(14)))
            #expect(s.givesUp(waited: .seconds(15), silent: .seconds(15)))
            #expect(!s.givesUp(waited: .seconds(60), silent: .seconds(3)), "an upload is before it")
            #expect(!s.givesUp(waited: .seconds(5), silent: .seconds(300)), "nothing was asked for before")
            #expect(s.givesUp(waited: .seconds(120), silent: .zero))
        }

        @Test func aMachineThatKnowsThisPhoneAsAnotherDeviceIsNotUsed() async throws {
            let machine = try Machine()
            defer { machine.stop() }
            var other = machine.paired
            other.id = String(repeating: "b", count: 32)
            let link = SSHLink(other, keys: TestKeys(machine.key))
            await link.start()
            #expect(try await link.stopped() == .phone(code: "unknown-device", text: ""))
            #expect(await linkError { try await link.call(PushTest()) } == .notSent)
            #expect(machine.done("hello").isEmpty)
            await link.stop()
        }

        @Test func aKeyThatIsNotAllowedIsRefused() async throws {
            try await withLink({ try $0.allowNobody() }) { machine, link in
                #expect(try await link.offline() == .loginRefused)
                #expect(await linkError { try await link.call(Items()) } == .notSent)
                // Asked to, it tries again at once, not after a minute.
                try machine.allow(machine.key)
                await link.start()
                try await link.online()
            }
        }

        @Test func aRemovedDeviceStopsTheLink() async throws {
            try await withLink({ try $0.write("revoked", "yes") }) { _, link in
                let why = try await link.stopped()
                #expect(why == .phone(code: "revoked", text: "this phone was removed"))
            }
            // Also while it is connected: the ssh connection lives on, and
            // every further channel is refused.
            try await withLink { machine, link in
                try await link.online()
                try machine.write("revoked", "yes")
                #expect(await linkError { try await link.call(Items()) } == .phone(code: "revoked", text: "this phone was removed"))
                let why = try await link.stopped()
                #expect(why == .phone(code: "revoked", text: "this phone was removed"))
                #expect(machine.done("items").isEmpty)
            }
            // And when all that is heard is that the bridge ended.
            try await withLink { machine, link in
                try await link.online()
                try machine.write("revoked", "yes")
                _ = await linkError { try await link.ask(Search.with { $0.text = "die" }) }
                let why = try await link.stopped()
                #expect(why == .phone(code: "revoked", text: "this phone was removed"))
            }
        }

        @Test func anotherVersionAndNoDevtools() async throws {
            try await withLink({ try $0.write("version", "2") }) { _, link in
                let why = try await link.stopped()
                #expect(why == .appTooOld)
            }
            // An older devtools does not know the command of the key line.
            try await withLink({ m in
                try m.write("authorized_keys", #"restrict,command="/nowhere/bin/devtools phone" "# + m.key.publicKey.openSSH + "\n")
            }) { _, link in
                let why = try await link.stopped()
                #expect(why == .noDevtools)
            }
            // A login that says nothing and stays has 15 s; not waited for here.
        }

        @Test func aLockedPhoneDialsNobody() async throws {
            let machine = try Machine()
            defer { machine.stop() }
            let keys = TestKeys(machine.key)
            let link = SSHLink(machine.paired, keys: keys)
            await link.start()
            try await link.online()
            let relay = try await link.relay(to: conversation)
            let call = Task { try await link.call(PushTest()) }
            #expect(await eventually { !machine.done("start").isEmpty })

            keys.locked.set()
            await link.stop()
            #expect(await linkError { try await call.value } == .replyLost)
            #expect(await linkError { try await relay.ask(AISend()) } != nil)
            #expect(try await first(of: link.statuses()) { $0 } == .idle)
            #expect(try await first(of: link.serverStates()) { $0 == nil })
            // Nothing of the connection is left on the machine either.
            #expect(await eventually { machine.log.contains("Disconnected") || machine.log.contains("Connection closed") || machine.log.contains("closed by") })

            let seen = machine.done("channel").count
            await link.start()
            #expect(try await first(of: link.statuses()) { $0 == .idle ? true : nil })
            try await Task.sleep(for: .seconds(1))
            #expect(machine.done("channel").count == seen)
        }

        // MARK: Being away

        @Test func aMachineThatComesBackIsDialledAgain() async throws {
            try await withLink { machine, link in
                try await link.online()
                let before = Date()
                machine.halt()
                #expect(try await link.offline() == .notReachable)
                let since = try await first(of: link.statuses()) { if case .offline(_, let s) = $0 { s } else { nil } }
                #expect(since >= before.addingTimeInterval(-1))
                #expect(await linkError { try await link.call(Items()) } == .notSent)
                #expect(await linkError { try await link.ask(Search()) } == .notSent)
                try await Task.sleep(for: .seconds(1))
                // It says since when, not when it last tried.
                #expect(try await first(of: link.statuses()) { if case .offline(_, let s) = $0 { s } else { nil } } == since)
                try machine.start()
                try await link.online(within: 20)
            }
        }

        @Test func aServerThatIsReplacedIsFoundAgain() async throws {
            try await withLink { machine, link in
                try await link.online()
                _ = await linkError { try await link.ask(Search.with { $0.text = "die" }) }
                _ = try await first(of: link.statuses()) { if case .online(_, nil) = $0 { true } else { nil } }
                try await link.online()
                #expect(machine.done("channel bridge").count == 2 && machine.done("channel call info").count == 1)
            }
            // Without a server the calls work all the same.
            try await withLink({ try $0.write("no-server", "yes") }) { machine, link in
                try await link.online(server: false)
                _ = try await link.call(Items())
                #expect(await linkError { try await link.ask(Search()) } == .notSent)
                machine.remove("no-server")
                try await link.online()
            }
        }

        @Test func aConnectionThatFellSilentIsLeft() async throws {
            try await withLink { machine, link in
                try await link.online()
                async let asked = linkError { try await link.ask(Search.with { $0.text = "silence" }) }
                _ = try await link.offline(within: 30)
                #expect(await asked == .replyLost)
                try await link.online(within: 20)
                #expect(machine.done("channel call info").count == 2)
            }
        }

        /// The connection is cut around every message of a call that changes
        /// something. What the link says of it is never better than what
        /// happened, and it recovers by itself.
        @Test(arguments: ["info:asked", "call:ready", "call:asked", "call:done", "call:half", "call:ok"])
        func aCallThatIsCut(_ point: String) async throws {
            try await withLink { machine, link in
                if point == "info:asked" {
                    try await link.online()
                    await link.stop()
                    try machine.write("cut", point)
                    await link.start()
                } else {
                    try await link.online()
                    try machine.write("cut", point)
                    let error = await linkError { try await link.call(WorktreeAdd.with { $0.branch = "one" }) }
                    let happened = !machine.done("worktree.add").isEmpty
                    switch point {
                    case "call:ok": #expect(error == nil || error == .replyLost)
                    case "call:ready": #expect(error == .replyLost || error == .notSent)
                    default: #expect(error == .replyLost)
                    }
                    if error == .notSent { #expect(!happened) }
                    #expect(happened == ["call:done", "call:half", "call:ok"].contains(point))
                    // The link itself never repeats a call.
                    #expect(machine.done("channel call worktree.add").count == 1)
                }
                #expect(await eventually { !machine.done("cut").isEmpty })
let logins = point == "info:asked" ? 3 : 2
                #expect(await eventually(within: 10) { machine.done("channel call info").count == logins })
                try await link.online()
                #expect(try await link.call(WorktreeAdd.with { $0.branch = "two" }).created)
            }
        }

        @Test(arguments: ["bridge:hello", "bridge:welcome", "bridge:snapshot", "bridge:asked"])
        func aBridgeThatIsCut(_ point: String) async throws {
            try await withLink({ if point != "bridge:asked" { try $0.write("cut", point) } }) { machine, link in
                if point == "bridge:asked" {
                    try await link.online()
                    try machine.write("cut", point)
                    #expect(await linkError { try await link.ask(Search.with { $0.text = "blocked" }) } == .replyLost)
                }
                #expect(await eventually { !machine.done("cut").isEmpty })
                #expect(await eventually { machine.done("channel call info").count == 2 })
                try await link.online()
                _ = try await first(of: link.serverStates()) { $0 }
                _ = try await link.ask(Search.with { $0.text = "done" })
                _ = try await first(of: link.serverStates()) { $0?.agents["p1"]?.status == .done ? true : nil }
            }
        }
    }
#endif
