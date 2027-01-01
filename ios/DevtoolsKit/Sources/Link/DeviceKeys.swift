import CryptoKit
import Foundation
import LocalAuthentication
import Security
import Synchronization
import Wire

/// Why the app stays locked.
public enum UnlockError: Error, Hashable, Sendable {
    /// The user or the system ended the question; ask again when they want.
    case cancelled
    /// The face was not the right one.
    case failed
    /// Too many wrong faces: iOS wants its passcode on its own lock screen
    /// first. The app does not take it.
    case lockedOut
    /// Face ID is not set up, not allowed for this app, or not there.
    case notAvailable
    /// The key is gone for good, since a face was added or Face ID was set
    /// up again: `renew`, and pair with every machine again.
    case keyLost
    /// The keychain or the Secure Enclave failed; the text is the system's.
    case system(String)
}

/// The keys of this phone (docs/mobile-plan.md, section 3).
///
/// The ssh key is made in the Secure Enclave with `biometryCurrentSet`: the
/// Enclave signs only after Face ID, never after the passcode, and never
/// again once the set of faces changed. `unlock` asks for Face ID once and
/// keeps the approval, an LAContext, which serves every login until `lock`
/// throws it away. The approval never leaves this object but inside the key
/// that `loginKey` gives a login.
///
/// In the simulator, which has no such Enclave, and only in a build for it,
/// the key is an ordinary one in the simulator's keychain, and `unlock` asks
/// for Face ID when the simulator has a face enrolled.
///
/// The app has one of these. Every method may be called from anywhere.
public final class DeviceKeys: KeyProvider {
    /// LAContext may be used from any thread, which its header does not say
    /// to the compiler.
    struct Approval: @unchecked Sendable {
        let context: LAContext
        func end() { context.invalidate() }
    }

    private struct State {
        var approval: Approval?
        /// Counts the calls of `lock`, so that a Face ID that ends after one
        /// approves nothing.
        var locks = 0
    }

    /// What is kept of the ssh key.
    private struct Kept: Codable {
        /// What the Enclave needs to find the key again; of no use on any
        /// other device. In the simulator the key itself.
        var key: Data
        /// X9.63, so that it can be shown without Face ID.
        var sshPublic: Data
        /// iOS's word for the set of faces when the key was made, or at the
        /// last unlock that worked.
        var faces: Data?
    }

    private let store: any SecretStore
    private let vault: PushVault
    private let gate: any KeyGate
    private let state = Mutex(State())

    /// `group` is the app's own keychain group
    /// (`Identifiers.privateKeychainGroup`), which no extension has;
    /// `vault` is the shared one.
    public convenience init(group: String, vault: PushVault) {
        self.init(store: Keychain(group: group, service: "devtools.ssh", whileLocked: false), vault: vault)
    }

    init(store: any SecretStore, vault: PushVault, gate: any KeyGate = SystemGate()) {
        self.store = store
        self.vault = vault
        self.gate = gate
    }

    /// The public halves, for a pairing: the ssh key as X9.63 and the push
    /// key. Makes both keys the first time, which asks for no Face ID.
    /// Throws `UnlockError`.
    public func publicKeys() throws -> (ssh: Data, push: Data) {
        try told { (try kept() ?? make()).sshPublic } and: { try vault.makeKey().publicKey.rawRepresentation }
    }

    /// Whether the phone has an ssh key: one that was never paired has not.
    public func hasKey() throws -> Bool { try told { try kept() != nil } }

    /// Makes a new ssh key in the place of a lost one, and lets go of the push
    /// key and the machines: the next face need not be the one that all of it
    /// was kept for. Whatever else the app keeps is erased before
    /// (`AppLock.startOver`). Every machine has to be paired again.
    public func renew() throws {
        lock()
        try told(vault.erase)
        _ = try told(make)
    }

    private func make() throws -> Kept {
        let made = try gate.make()
        let kept = Kept(key: made.key, sshPublic: made.sshPublic, faces: made.faces)
        try store.write("key", JSONEncoder().encode(kept))
        return kept
    }

    /// Asks for Face ID; `reason` is the sentence iOS shows where it shows
    /// one. Afterwards logins need no further one, until `lock`. Throws
    /// `UnlockError`.
    public func unlock(reason: String) async throws {
        let locks = state.withLock { $0.locks }
        // A phone that was never paired is locked and unlocked as well.
        var kept = try told { try self.kept() ?? make() }
        let approval = Approval(context: LAContext())
        let context = approval.context
        context.localizedFallbackTitle = ""
        try await approve(approval, reason: reason)
        // From here on a login never brings up a question of its own: it
        // works with this approval or fails.
        context.interactionNotAllowed = true

        // The approval is worth something only if the Enclave still takes
        // the key. It does not once a face was added, and then says so only
        // when it is asked to sign.
        let faces = gate.faces(approval)
        do {
            _ = try gate.key(kept.key, approval).sign(Data("devtools-unlock".utf8))
        } catch let e as LAError where [.appCancel, .systemCancel, .userCancel, .invalidContext].contains(e.code) {
            approval.end()
            throw UnlockError.cancelled
        } catch {
            approval.end()
            // With the faces of the last time it is something that passes,
            // such as a phone that was locked just now: a key is not given
            // up for that.
            throw kept.faces == nil || kept.faces == faces ? UnlockError.system(error.localizedDescription) : UnlockError.keyLost
        }
        if let faces, kept.faces != faces {
            kept.faces = faces
            try told { try store.write("key", JSONEncoder().encode(kept)) }
        }
        let taken = state.withLock { s in
            guard s.locks == locks else { return false }
            s.approval?.end()
            s.approval = approval
            return true
        }
        guard taken else {
            approval.end()
            throw UnlockError.cancelled
        }
    }

    /// Throws the approval away. A login that asks for the key from now on
    /// gets `LinkError.locked`, and one that has it cannot sign any more.
    /// The caller also stops the links, which closes their connections.
    public func lock() {
        state.withLock { s in
            s.locks += 1
            s.approval?.end()
            s.approval = nil
        }
    }

    public var isUnlocked: Bool { state.withLock { $0.approval != nil } }

    /// Asks for Face ID once more, before a merge, before a worktree is
    /// removed and before typing into a shell. It is a check of the app
    /// alone and opens nothing. Throws `UnlockError`.
    public func confirm(reason: String) async throws {
        let once = Approval(context: LAContext())
        once.context.localizedFallbackTitle = ""
        defer { once.end() }
        try await approve(once, reason: reason)
    }

    public func loginKey() async throws -> LoginKey {
        guard let approval = state.withLock({ $0.approval }) else { throw LinkError.locked }
        guard let kept = try? kept() else { throw LinkError.keyLost }
        do {
            return try gate.key(kept.key, approval)
        } catch {
            throw LinkError.keyLost
        }
    }

    private func kept() throws -> Kept? {
        guard let raw = try store.read("key") else { return nil }
        return try JSONDecoder().decode(Kept.self, from: raw)
    }

    private func told<T>(_ body: () throws -> T) throws -> T {
        do {
            return try body()
        } catch let e as UnlockError {
            throw e
        } catch {
            throw UnlockError.system(String(describing: error))
        }
    }

    private func told<A, B>(_ a: () throws -> A, and b: () throws -> B) throws -> (ssh: A, push: B) {
        (try told(a), try told(b))
    }

    private func approve(_ approval: Approval, reason: String) async throws {
        try await asked { try await self.gate.ask(approval, reason: reason) }
    }

    #if targetEnvironment(simulator)
        /// What the Enclave does to the key once a face was added, for the
        /// checks: the simulator has neither.
        public func loseKey() throws {
            lock()
            guard var kept = try kept() else { return }
            (kept.key, kept.faces) = (Data(), Data("others".utf8))
            try store.write("key", JSONEncoder().encode(kept))
        }
    #endif

    /// iOS's window for the question did not come up within 5 seconds, as
    /// happens just after a device started. No face was looked at, so it is
    /// asked once more. LocalAuthentication has no name for it.
    static let noWindow = -1000

    private func asked(_ body: () async throws -> Bool) async throws {
        do {
            let passed: Bool
            do { passed = try await body() } catch let e as LAError where e.code.rawValue == Self.noWindow { passed = try await body() }
            guard passed else { throw UnlockError.failed }
        } catch let e as LAError {
            switch e.code {
            case .userCancel, .systemCancel, .appCancel, .userFallback, .invalidContext, .notInteractive: throw UnlockError.cancelled
            case .authenticationFailed: throw UnlockError.failed
            case .biometryLockout: throw UnlockError.lockedOut
            case .biometryNotAvailable, .biometryNotEnrolled, .passcodeNotSet: throw UnlockError.notAvailable
            default: throw UnlockError.system(e.localizedDescription)
            }
        } catch let e as UnlockError {
            throw e
        } catch {
            throw UnlockError.system(error.localizedDescription)
        }
    }
}

/// What DeviceKeys asks of the Secure Enclave and of Face ID. Only the tests
/// have another one than `SystemGate`, to give the answers of iOS.
protocol KeyGate: Sendable {
    /// Makes a key: what it takes to use it, its public half as X9.63, and
    /// the faces it is made for.
    func make() throws -> (key: Data, sshPublic: Data, faces: Data?)
    /// The key as it can be used after `ask` with the same approval.
    func key(_ key: Data, _ approval: DeviceKeys.Approval) throws -> LoginKey
    /// Asks for a face, and only true says that it was the right one.
    func ask(_ approval: DeviceKeys.Approval, reason: String) async throws -> Bool
    /// iOS's word for the present set of faces.
    func faces(_ approval: DeviceKeys.Approval) -> Data?
}

struct SystemGate: KeyGate {
    func faces(_ approval: DeviceKeys.Approval) -> Data? { approval.context.domainState.biometry.stateHash }

    #if targetEnvironment(simulator)
        func make() throws -> (key: Data, sshPublic: Data, faces: Data?) {
            let key = P256.Signing.PrivateKey()
            return (key.rawRepresentation, key.publicKey.x963Representation, nil)
        }

        func key(_ key: Data, _: DeviceKeys.Approval) throws -> LoginKey { .p256(try P256.Signing.PrivateKey(rawRepresentation: key)) }

        /// Lenient where no face is enrolled, which is how a new simulator
        /// is. `ios/e2e.sh --app` holds that no build for a device has this.
        func ask(_ approval: DeviceKeys.Approval, reason: String) async throws -> Bool {
            guard approval.context.canEvaluatePolicy(.deviceOwnerAuthenticationWithBiometrics, error: nil) else { return true }
            return try await approval.context.evaluatePolicy(.deviceOwnerAuthenticationWithBiometrics, localizedReason: reason)
        }
    #else
        /// Usable only on this device, while it is unlocked, and after a
        /// face of the present set.
        private static func access() throws -> SecAccessControl {
            var error: Unmanaged<CFError>?
            guard
                let a = SecAccessControlCreateWithFlags(
                    nil, kSecAttrAccessibleWhenUnlockedThisDeviceOnly, [.privateKeyUsage, .biometryCurrentSet], &error)
            else { throw error!.takeRetainedValue() }
            return a
        }

        func make() throws -> (key: Data, sshPublic: Data, faces: Data?) {
            let context = LAContext()
            guard SecureEnclave.isAvailable, context.canEvaluatePolicy(.deviceOwnerAuthenticationWithBiometrics, error: nil) else {
                throw UnlockError.notAvailable
            }
            let key = try SecureEnclave.P256.Signing.PrivateKey(accessControl: Self.access())
            return (key.dataRepresentation, key.publicKey.x963Representation, context.domainState.biometry.stateHash)
        }

        func key(_ key: Data, _ approval: DeviceKeys.Approval) throws -> LoginKey {
            .enclave(try SecureEnclave.P256.Signing.PrivateKey(dataRepresentation: key, authenticationContext: approval.context))
        }

        /// Asks for the very thing the key wants, so that the approval holds
        /// for it.
        func ask(_ approval: DeviceKeys.Approval, reason: String) async throws -> Bool {
            try await approval.context.evaluateAccessControl(try Self.access(), operation: .useKeySign, localizedReason: reason)
        }
    #endif
}
