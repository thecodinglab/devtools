#if os(macOS)
    import CryptoKit
    import Foundation
    import Synchronization
    import Testing

    @testable import Link
    @testable import Wire

    @Suite(.serialized) struct Pairings {
        private let push = Curve25519.KeyAgreement.PrivateKey().publicKey.rawRepresentation

        private func with(_ body: (Machine, SSHPairing) async throws -> Void) async throws {
            let machine = try Machine()
            defer { machine.stop() }
            let pairing = SSHPairing(
                keys: TestKeys(machine.key), sshKey: machine.key.publicKey.x963Representation, pushKey: push, appVersion: "0.1 (1)")
            do {
                try await body(machine, pairing)
            } catch {
                Issue.record("\(error)\n\(machine.done.joined(separator: "\n"))\n\(machine.log)")
            }
            await pairing.cancel()
        }

        @Test func bothSidesHaveTheSameWords() async throws {
            try await with { machine, pairing in
                let (text, code) = try machine.pairingCode()
                // As it comes out of a terminal.
                let words = try await pairing.begin(code: " " + text.prefix(40) + "\n " + text.dropFirst(40), deviceName: "My\u{7} iPhone")
                #expect(words.count == 3)
                // The machine hashed what it saw; the words are of that, and
                // the signature is of the key that was sent.
                #expect(await eventually { !machine.done("proof").isEmpty })
                let proof = machine.done("proof")[0].split(separator: " ").map(String.init)
                let hash = try #require(Data(hex: proof[1]))
                let bits = hash.prefix(8).reduce(UInt64(0)) { $0 << 8 | UInt64($1) } >> 31
                #expect(words == [bits >> 22, bits >> 11 & 2047, bits & 2047].map { wordList[Int($0)] })
                let signature = try P256.Signing.ECDSASignature(rawRepresentation: try #require(Data(base64Encoded: proof[2])))
                #expect(machine.key.publicKey.isValidSignature(signature, for: Data("devtools-enroll-proof-1\n".utf8) + hash))
                #expect(proof[3...].joined(separator: " ") == "My iPhone 0.1 (1)")

                let paired = try await pairing.finish()
                #expect(paired == machine.paired)
                #expect(paired.hostKey == code.hostKey)
                // And with that the phone logs in.
                let link = SSHLink(paired, keys: TestKeys(machine.key))
                await link.start()
                #expect(try await link.online().device.id == machine.device)
                await link.stop()
            }
        }

        @Test func aNoIsANo() async throws {
            try await with { machine, pairing in
                let (text, _) = try machine.pairingCode()
                try machine.write("answer", "no")
                _ = try await pairing.begin(code: text, deviceName: "iPhone")
                #expect(await linkError { try await pairing.finish() } == .refused(code: "refused", text: "you said no"))
                #expect(await linkError { try await pairing.finish() } == .notSent)
            }
        }

        @Test func codesThatCannotWork() async throws {
            try await with { machine, pairing in
                let (text, _) = try machine.pairingCode()
                #expect(await linkError { try await pairing.begin(code: String(text.dropLast()), deviceName: "x") } == .malformed("not a whole code of devtools pair"))
                #expect(await linkError { try await pairing.begin(code: machine.pairingCode(expires: Date().addingTimeInterval(-1)).text, deviceName: "x") } == .phone(code: "expired", text: ""))
                // Another machine answers at the address: it learns nothing.
                let other = Curve25519.Signing.PrivateKey().publicKey.rawRepresentation
                #expect(await linkError { try await pairing.begin(code: machine.pairingCode(hostKey: other).text, deviceName: "x") } == .hostKeyChanged)
                #expect(!machine.log.contains("Accepted") && machine.done.isEmpty)
                // The machine refuses the keys.
                #expect(await linkError { try await pairing.begin(code: machine.pairingCode().text, deviceName: "nobody") } == .refused(code: "invalid", text: "no"))
            }
        }

        @Test func aLockedPhoneUsesNoCodeUp() async throws {
            let machine = try Machine()
            defer { machine.stop() }
            let keys = TestKeys(machine.key)
            keys.locked.set()
            let pairing = SSHPairing(keys: keys, sshKey: machine.key.publicKey.x963Representation, pushKey: push, appVersion: "1")
            #expect(await linkError { try await pairing.begin(code: machine.pairingCode().text, deviceName: "x") } == .locked)
            #expect(machine.done.isEmpty)
        }

        /// The phone goes to sleep while the user walks to the machine: the
        /// connection is gone, the key is locked, and the machine says yes.
        @Test func aPhoneThatWasPutAwayFindsItsPairing() async throws {
            let machine = try Machine()
            defer { machine.stop() }
            let keys = SleepingKeys(machine.key)
            let pairing = SSHPairing(keys: keys, sshKey: machine.key.publicKey.x963Representation, pushKey: push, appVersion: "1")
            try machine.write("cut", "enroll:written")
            _ = try await pairing.begin(code: machine.pairingCode().text, deviceName: "iPhone")
            keys.sleep(true)
            #expect(await linkError { try await pairing.finish() } == .locked)
            #expect(await linkError { try await pairing.finish() } == .locked, "still nothing lost")
            keys.sleep(false)
            #expect(try await pairing.finish() == machine.paired)
            #expect(await linkError { try await pairing.finish() } == .notSent, "it is over")
        }

        @Test func cancellingEndsTheWaitAndAsksNoMore() async throws {
            try await with { machine, pairing in
                let (text, _) = try machine.pairingCode()
                try machine.write("cut", "never")
                _ = try await pairing.begin(code: text, deviceName: "iPhone")
                let finish = Task { try await pairing.finish() }
                await pairing.cancel()
                #expect(await linkError { try await finish.value } != nil)
                #expect(machine.done("channel").isEmpty)
            }
        }

        /// Cut before the words the pairing is over. After them the phone's
        /// own key tells how it ended.
        @Test(arguments: ["enroll:ready", "enroll:keys", "enroll:challenge", "enroll:proof", "enroll:words", "enroll:written"])
        func aPairingThatIsCut(_ point: String) async throws {
            try await with { machine, pairing in
                let (text, _) = try machine.pairingCode()
                try machine.write("cut", point)
                let error = await linkError { try await pairing.begin(code: text, deviceName: "iPhone") }
                let paired: PairedMachine? = error == nil ? try? await pairing.finish() : nil
                #expect(machine.done("cut") == ["cut " + point])
                switch point {
                case "enroll:written": #expect(paired == machine.paired)
                case "enroll:words": #expect(paired == nil)
                default: #expect(error == .replyLost || error == .notSent)
                }
            }
        }

        @Test func byHand() async throws {
            let vectors = try Vectors.enroll()
            let pairing = SSHPairing(
                keys: TestKeys(P256.Signing.PrivateKey()), sshKey: vectors.bytes("ssh_public"), pushKey: vectors.bytes("push_public"), appVersion: "1")
            #expect(try await pairing.keysCode(deviceName: "iPhone") == vectors.text("keys_code"))
            let m = try pairing.manual(machineCode: vectors.text("machine_code"))
            #expect(m.id == vectors.text("device") && m.name == "atlas" && m.user == "me" && m.port == 22 && m.addresses.count == 3)
            #expect(m.hostKey == vectors.bytes("host_key") && m.signKey == vectors.bytes("sign_public"))
            #expect(throws: LinkError.self) { try pairing.manual(machineCode: vectors.text("keys_code")) }
        }
    }

    /// Keys that can be locked and unlocked again.
    private final class SleepingKeys: KeyProvider {
        private let key: P256.Signing.PrivateKey
        private let asleep = Mutex(false)
        init(_ key: P256.Signing.PrivateKey) { self.key = key }
        func sleep(_ on: Bool) { asleep.withLock { $0 = on } }
        func loginKey() async throws -> LoginKey {
            if asleep.withLock({ $0 }) { throw LinkError.locked }
            return .p256(key)
        }
    }

    /// The vectors of internal/phone/phonewire/testdata.
    struct Vectors {
        let all: [String: JSONValue]

        static func load(_ name: String) throws -> Data {
            // The tests may be built through a link to this directory.
            let here = URL(filePath: #filePath).resolvingSymlinksInPath()
            var root = here
            for _ in 0..<5 { root.deleteLastPathComponent() }
            return try Data(contentsOf: root.appending(path: "internal/phone/phonewire/testdata/vectors/" + name))
        }
        static func enroll() throws -> Vectors { Vectors(all: try JSONDecoder().decode([String: JSONValue].self, from: load("enroll.json"))) }

        func text(_ name: String) -> String { if case .string(let s) = all[name] { s } else { "" } }
        func bytes(_ name: String) -> Data { Data(hex: text(name)) ?? Data() }
    }

    @Test func theSharedVectorsOfAPairing() throws {
        let v = try Vectors.enroll()
        let code = try PairingCode(v.text("pairing_code"))
        #expect(code.throwawayPublic == v.bytes("throwaway_public"))
        let t = EnrollTranscript(
            pairing: code.pairing, hostKey: code.hostKey, throwaway: code.throwawayPublic, sshKey: v.bytes("ssh_public"),
            pushKey: v.bytes("push_public"), signKey: v.bytes("sign_public"), challenge: v.bytes("challenge"), name: v.text("name"))
        #expect(t.bytes == v.bytes("transcript") && t.hash == v.bytes("hash") && t.proofInput == v.bytes("proof_input"))
        #expect(v.all["words"] == .array(t.words.map { .string($0) }))
        // Go's signature holds here, and one made here has Go's form.
        let key = try P256.Signing.PrivateKey(rawRepresentation: v.bytes("ssh_private"))
        #expect(key.publicKey.x963Representation == v.bytes("ssh_public"))
        #expect(key.publicKey.isValidSignature(try .init(rawRepresentation: v.bytes("signature")), for: t.proofInput))
        let own = try LoginKey.p256(key).sign(t.proofInput)
        #expect(own.count == 64)
        #expect(key.publicKey.isValidSignature(try .init(rawRepresentation: own), for: t.proofInput))
    }
#endif
