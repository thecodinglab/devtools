import CryptoKit
import Foundation
import Testing

@testable import Wire

private struct EnrollVector: Decodable {
    let pairing_id, host_key, throwaway_seed, throwaway_public, ssh_public, push_public, sign_public, challenge, name, device, user, machine: String
    let expires, port: Int
    let addresses, words: [String]
    let pairing_code, keys_code, machine_code, transcript, hash, proof_input, signature: String
}

private func vector<T: Decodable>(_ type: T.Type, _ name: String) throws -> T {
    try JSONDecoder().decode(type, from: Data(contentsOf: repository.appending(path: "internal/phone/phonewire/testdata/vectors/\(name).json")))
}

@Test func theCodesOfAPairingReadAsTheMachineWroteThem() throws {
    let v = try vector(EnrollVector.self, "enroll")
    let code = try PairingCode("\n " + v.pairing_code.prefix(40) + "\n  " + v.pairing_code.dropFirst(40) + " ")
    #expect(code.pairing.hex == v.pairing_id && code.hostKey.hex == v.host_key && code.throwaway.hex == v.throwaway_seed)
    #expect(code.expires.timeIntervalSince1970 == Double(v.expires) && code.port == v.port)
    #expect(code.user == v.user && code.machine == v.machine && code.addresses == v.addresses)
    #expect(code.throwawayPublic.hex == v.throwaway_public)

    let keys = KeysCode(sshKey: try #require(Data(hex: v.ssh_public)), pushKey: try #require(Data(hex: v.push_public)), name: v.name)
    #expect(keys.text == v.keys_code)

    let machine = try MachineCode(v.machine_code).paired
    #expect(machine.id == v.device && machine.hostKey.hex == v.host_key && machine.signKey.hex == v.sign_public)
    #expect(machine.name == v.machine && machine.addresses == v.addresses && machine.user == v.user && machine.port == v.port)
}

@Test func aCodeThatWasCutOrChangedIsNone() throws {
    let v = try vector(EnrollVector.self, "enroll")
    var changed = Array(v.pairing_code)
    changed[60] = changed[60] == "A" ? "B" : "A"
    for bad in ["", "devtools-pair-1.", v.machine_code, String(v.pairing_code.dropLast()), String(v.pairing_code.dropLast(4)), v.pairing_code + "A", v.pairing_code + "=", String(changed), v.pairing_code.replacingOccurrences(of: "pair-1", with: "pair-2"), String(repeating: "A", count: 9000)] {
        #expect(throws: CodeError.notACode) { try PairingCode(bad) }
    }
    #expect(throws: CodeError.notACode) { try MachineCode(v.pairing_code) }
}

@Test func theTranscriptTheWordsAndTheProofAreTheMachines() throws {
    let v = try vector(EnrollVector.self, "enroll")
    func d(_ hex: String) throws -> Data { try #require(Data(hex: hex)) }
    let t = try EnrollTranscript(pairing: d(v.pairing_id), hostKey: d(v.host_key), throwaway: d(v.throwaway_public), sshKey: d(v.ssh_public), pushKey: d(v.push_public), signKey: d(v.sign_public), challenge: d(v.challenge), name: v.name)
    #expect(t.bytes.hex == v.transcript && t.hash.hex == v.hash && t.words == v.words && t.proofInput.hex == v.proof_input)
    let key = try P256.Signing.PublicKey(x963Representation: d(v.ssh_public))
    #expect(try key.isValidSignature(P256.Signing.ECDSASignature(rawRepresentation: d(v.signature)), for: t.proofInput))
}

@Test func aNameFitsACode() {
    #expect(deviceName("My iPhone\n") == "My iPhone" && deviceName("\u{7}") == "phone")
    #expect(deviceName(String(repeating: "é", count: 40)).utf8.count == 64)
}

private struct PushVector: Decodable {
    struct Case: Decodable {
        let name: String
        let payload: String
        let body: SealedPush
        let fails: String?
    }
    let machine_public, device_private, device: String
    let cases: [Case]
}

@Test func thePushesOfTheMachineOpen() throws {
    let v = try vector(PushVector.self, "push")
    let key = try Curve25519.KeyAgreement.PrivateKey(rawRepresentation: try #require(Data(hex: v.device_private)))
    func machine(_ id: String, _ sign: Data) -> PairedMachine { PairedMachine(id: id, name: "atlas", user: "me", port: 22, addresses: [], hostKey: Data(), signKey: sign) }
    let sign = try #require(Data(hex: v.machine_public))
    let known = [machine("ffffffffffffffffffffffffffffffff", Data(count: 32)), machine(v.device, sign)]
    let now = Date(timeIntervalSince1970: 1_798_537_300)
    #expect(v.cases.count >= 5)
    for c in v.cases {
        switch c.fails {
        case nil:
            let want = try JSONDecoder().decode(PushPayload.self, from: Data(c.payload.utf8))
            #expect(try PushOpener.open(c.body, key: key, machines: known, now: now, seen: ["other"]) == want, "\(c.name)")
        case "signature": #expect(throws: PushError.signature) { try PushOpener.open(c.body, key: key, machines: known, now: now, seen: []) }
        case "sealed": #expect(throws: PushError.sealed) { try PushOpener.open(c.body, key: key, machines: known, now: now, seen: []) }
        default: Issue.record("\(c.name) fails in a way this test does not know")
        }
    }
    let good = v.cases[0].body
    #expect(throws: PushError.seen) { try PushOpener.open(good, key: key, machines: known, now: now, seen: [good.e]) }
    for at in [1_798_540_861.0, 1_798_536_959.0] {
        #expect(throws: PushError.time) { try PushOpener.open(good, key: key, machines: known, now: Date(timeIntervalSince1970: at), seen: []) }
    }
    // Signed by a machine that knows this phone by another id.
    #expect(throws: PushError.signature) { try PushOpener.open(good, key: key, machines: [machine("00", sign)], now: now, seen: []) }
    #expect(throws: PushError.sealed) { try PushOpener.open(good, key: .init(), machines: known, now: now, seen: []) }
    #expect(throws: PushError.sealed) { try PushOpener.open(.with { $0.v = 1; $0.e = good.e }, key: key, machines: known, now: now, seen: []) }
}
