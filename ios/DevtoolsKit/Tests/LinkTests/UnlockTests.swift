import CryptoKit
import Foundation
import LocalAuthentication
import Synchronization
import Testing

@testable import Link
@testable import Wire

/// iOS and the Enclave, with the answers a test gives: `answers` are those to
/// the questions for a face, in their order.
private final class Gate: KeyGate {
    enum Answer: Sendable {
        case face, no
        case error(Int)
        /// Whatever else a call can throw.
        case other
    }
    private struct State {
        var answers: [Answer] = []
        var asked = 0, made = 0, signed = 0
        var faces = Data("mine".utf8)
        /// The faces each key was made for.
        var keys: [Data: Data] = [:]
        var during: (@Sendable () -> Void)?
        var broken = false
    }
    private let state = Mutex(State())
    func answer(_ a: Answer...) { state.withLock { $0.answers = a; $0.asked = 0 } }
    func enrol(_ faces: String) { state.withLock { $0.faces = Data(faces.utf8) } }
    func during(_ body: @escaping @Sendable () -> Void) { state.withLock { $0.during = body } }
    func breakEnclave(_ on: Bool) { state.withLock { $0.broken = on } }
    var asked: Int { state.withLock { $0.asked } }
    var made: Int { state.withLock { $0.made } }

    func make() throws -> (key: Data, sshPublic: Data, faces: Data?) {
        let key = P256.Signing.PrivateKey()
        return state.withLock { s in
            s.made += 1
            s.keys[key.rawRepresentation] = s.faces
            return (key.rawRepresentation, key.publicKey.x963Representation, s.faces)
        }
    }
    func key(_ key: Data, _: DeviceKeys.Approval) throws -> LoginKey {
        let good = state.withLock { !$0.broken && $0.keys[key] == $0.faces }
        guard good else { throw CryptoKitError.authenticationFailure }
        return .p256(try P256.Signing.PrivateKey(rawRepresentation: key))
    }
    func ask(_: DeviceKeys.Approval, reason: String) async throws -> Bool {
        let (next, during) = state.withLock { s in
            s.asked += 1
            return (s.answers.isEmpty ? nil : s.answers.removeFirst(), s.during)
        }
        during?()
        switch next {
        case .face: return true
        case .no: return false
        case .error(let code): throw LAError(_nsError: NSError(domain: LAError.errorDomain, code: code))
        case .other: throw CocoaError(.featureUnsupported)
        case nil:
            Issue.record("asked more often than expected")
            return false
        }
    }
    func faces(_: DeviceKeys.Approval) -> Data? { state.withLock { $0.faces } }
}

private func fresh() -> (DeviceKeys, Gate, MemoryStore, PushVault) {
    let gate = Gate(), store = MemoryStore(), vault = PushVault(store: MemoryStore())
    return (DeviceKeys(store: store, vault: vault, gate: gate), gate, store, vault)
}

private func unlockError(_ body: () async throws -> Void) async -> UnlockError? {
    do {
        try await body()
        return nil
    } catch { return error as? UnlockError ?? .system("not told: \(error)") }
}

private let window = Gate.Answer.error(DeviceKeys.noWindow)

@Suite struct Unlocking {
    @Test func aFaceOpensTheKeyUntilItIsLocked() async throws {
        let (keys, gate, _, _) = fresh()
        gate.answer(.face)
        try await keys.unlock(reason: "")
        #expect(keys.isUnlocked && gate.asked == 1 && gate.made == 1)
        #expect(try await keys.loginKey().p256Public == keys.publicKeys().ssh)
        keys.lock()
        #expect(!keys.isUnlocked)
        await #expect(throws: LinkError.locked) { try await keys.loginKey() }
    }

    /// Everything but a face, asked once or, when the question of iOS did not
    /// come up, twice: nothing of it opens the key, and only that one error
    /// is a reason to ask again.
    @Test func nothingButAFaceOpensIt() async throws {
        let ends: [(Gate.Answer, UnlockError?)] = [
            (.no, .failed), (.error(LAError.authenticationFailed.rawValue), .failed),
            (.error(LAError.userCancel.rawValue), .cancelled), (.error(LAError.systemCancel.rawValue), .cancelled), (.error(LAError.appCancel.rawValue), .cancelled),
            (.error(LAError.userFallback.rawValue), .cancelled), (.error(LAError.notInteractive.rawValue), .cancelled), (.error(LAError.invalidContext.rawValue), .cancelled),
            (.error(LAError.biometryLockout.rawValue), .lockedOut),
            (.error(LAError.biometryNotAvailable.rawValue), .notAvailable), (.error(LAError.biometryNotEnrolled.rawValue), .notAvailable), (.error(LAError.passcodeNotSet.rawValue), .notAvailable),
            // The words are the system's.
            (window, nil), (.error(-1234), nil), (.other, nil),
        ]
        for (end, want) in ends {
            for again in [false, true] {
                let (keys, gate, _, _) = fresh()
                if again { gate.answer(window, end) } else if case .error(DeviceKeys.noWindow) = end { continue } else { gate.answer(end) }
                let got = await unlockError { try await keys.unlock(reason: "") }
                #expect(!keys.isUnlocked, "\(end), again: \(again)")
                #expect(gate.asked == (again ? 2 : 1), "\(end), again: \(again)")
                if let want { #expect(got == want, "\(end), again: \(again)") } else if case .system = got {} else { Issue.record("\(end) says \(String(describing: got))") }
                await #expect(throws: LinkError.locked) { try await keys.loginKey() }
                // Nor does it pass where the app asks once more.
                if again { gate.answer(window, end) } else { gate.answer(end) }
                #expect(await unlockError { try await keys.confirm(reason: "") } == got)
            }
        }
        // The second time a face came.
        let (keys, gate, _, _) = fresh()
        gate.answer(window, .face)
        try await keys.unlock(reason: "")
        #expect(keys.isUnlocked && gate.asked == 2)
        // A failure takes nothing away from who is in, and a confirmation
        // gives nothing to who is not.
        gate.answer(.no)
        #expect(await unlockError { try await keys.confirm(reason: "") } == .failed && keys.isUnlocked)
        keys.lock()
        gate.answer(.face)
        try await keys.confirm(reason: "")
        #expect(!keys.isUnlocked)
    }

    @Test func aFaceThatComesAfterTheAppWasLeftOpensNothing() async throws {
        let (keys, gate, _, _) = fresh()
        gate.during { keys.lock() }
        gate.answer(.face)
        #expect(await unlockError { try await keys.unlock(reason: "") } == .cancelled && !keys.isUnlocked)
        gate.answer(window, .face)
        #expect(await unlockError { try await keys.unlock(reason: "") } == .cancelled && !keys.isUnlocked)
    }

    /// Somebody who knows the passcode adds a face: it passes, and opens
    /// nothing that was there.
    @Test func anotherSetOfFacesEndsAllThatWasKept() async throws {
        let (keys, gate, _, vault) = fresh()
        gate.answer(.face)
        try await keys.unlock(reason: "")
        let before = try keys.publicKeys()
        try vault.setMachines([PairedMachine(id: "a", name: "attic", user: "me", port: 22, addresses: ["attic"], hostKey: Data([1]), signKey: Data([2]))])
        keys.lock()
        gate.enrol("mine and another")
        for _ in 0..<2 {
            gate.answer(.face)
            #expect(await unlockError { try await keys.unlock(reason: "") } == .keyLost && !keys.isUnlocked)
        }
        #expect(try keys.publicKeys() == before && vault.machines().count == 1, "nothing goes before the user said so")
        try keys.renew()
        let after = try keys.publicKeys()
        #expect(after.ssh != before.ssh && after.push != before.push)
        #expect(try vault.machines().isEmpty && !keys.isUnlocked)
        gate.answer(.face)
        try await keys.unlock(reason: "")
        #expect(keys.isUnlocked)
    }

    /// The set changed before the key was ever used.
    @Test func aKeyThatWasOnlyMadeIsLostAsWell() async throws {
        let (keys, gate, _, _) = fresh()
        _ = try keys.publicKeys()
        gate.enrol("others")
        gate.answer(.face)
        #expect(await unlockError { try await keys.unlock(reason: "") } == .keyLost)
    }

    /// A failure that passes is no reason to give a key up.
    @Test func anEnclaveThatFailsLosesNoKey() async throws {
        let (keys, gate, _, _) = fresh()
        gate.answer(.face)
        try await keys.unlock(reason: "")
        keys.lock()
        gate.breakEnclave(true)
        gate.answer(.face)
        if case .system? = await unlockError({ try await keys.unlock(reason: "") }) {} else { Issue.record("the key is given up") }
        #expect(!keys.isUnlocked)
        gate.breakEnclave(false)
        gate.answer(.face)
        try await keys.unlock(reason: "")
        #expect(gate.made == 1)
    }

    /// What a push left, and what it is opened with.
    @Test func nothingIsLeftForAPush() throws {
        let vault = PushVault(store: MemoryStore())
        let key = try vault.makeKey().rawRepresentation
        try vault.setMachines([PairedMachine(id: "a", name: "attic", user: "me", port: 22, addresses: [], hostKey: Data(), signKey: Data())])
        try vault.erase()
        #expect(try vault.key() == nil && vault.machines().isEmpty && vault.makeKey().rawRepresentation != key)
        try vault.erase()

        let d = FileManager.default.temporaryDirectory.appending(path: "dterase-" + UUID().uuidString)
        try FileManager.default.createDirectory(at: d, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: d) }
        let inbox = PushInbox(directory: d)
        try inbox.erase()
        try inbox.setShowsQuestions(true)
        try inbox.set(.init(count: 1, at: Date(), notes: [.init(project: "shop", conversation: "c", text: "secret words", since: Date())]), of: "a")
        try inbox.erase()
        #expect(try inbox.contents() == PushInbox.Contents() && !FileManager.default.fileExists(atPath: inbox.file.path))
        // Also one that nobody can read.
        try Data("{".utf8).write(to: inbox.file)
        #expect(throws: DecodingError.self) { try inbox.setShowsQuestions(false) }
        try inbox.erase()
        #expect(try inbox.contents() == PushInbox.Contents())
    }
}
