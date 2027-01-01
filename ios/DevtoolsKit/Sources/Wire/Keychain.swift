import CryptoKit
import Foundation
import Security

/// Where a few secrets of a few hundred bytes lie: the keychain, or a
/// dictionary in the tests, which never touch the keychain of the Mac they
/// run on.
public protocol SecretStore: Sendable {
    /// nil when there is none; throws when it cannot be read now, which is
    /// never to be taken as none.
    func read(_ name: String) throws -> Data?
    func write(_ name: String, _ value: Data) throws
    func delete(_ name: String) throws
}

/// The keychain said no. -34018 is an access group this build has no
/// entitlement for, -25308 a device that was not unlocked since its start.
public struct KeychainError: Error, Hashable, Sendable {
    public var status: OSStatus
}

/// The items of one access group. None is ever copied to another device or
/// into a backup.
public struct Keychain: SecretStore {
    /// The access group with its team prefix.
    let group: String
    let service: String
    /// Whether an item can be read on the Lock Screen, once the device was
    /// unlocked after its start.
    let whileLocked: Bool

    public init(group: String, service: String, whileLocked: Bool) {
        self.group = group
        self.service = service
        self.whileLocked = whileLocked
    }

    private func item(_ name: String) -> [CFString: Any] {
        [
            kSecClass: kSecClassGenericPassword, kSecAttrService: service, kSecAttrAccount: name,
            kSecAttrAccessGroup: group, kSecUseDataProtectionKeychain: true,
        ]
    }

    public func read(_ name: String) throws -> Data? {
        var query = item(name)
        query[kSecReturnData] = true
        var out: CFTypeRef?
        switch SecItemCopyMatching(query as CFDictionary, &out) {
        case errSecSuccess: return out as? Data
        case errSecItemNotFound: return nil
        case let status: throw KeychainError(status: status)
        }
    }

    public func write(_ name: String, _ value: Data) throws {
        let access = whileLocked ? kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly : kSecAttrAccessibleWhenUnlockedThisDeviceOnly
        let set: [CFString: Any] = [kSecValueData: value, kSecAttrAccessible: access]
        var status = SecItemUpdate(item(name) as CFDictionary, set as CFDictionary)
        if status == errSecItemNotFound {
            status = SecItemAdd(item(name).merging(set) { $1 } as CFDictionary, nil)
        }
        guard status == errSecSuccess else { throw KeychainError(status: status) }
    }

    public func delete(_ name: String) throws {
        let status = SecItemDelete(item(name) as CFDictionary)
        guard status == errSecSuccess || status == errSecItemNotFound else { throw KeychainError(status: status) }
    }
}

/// What the notification extension needs to open a push, in the keychain
/// group it shares with the app, readable after the first unlock since a
/// restart: the phone's X25519 key and the paired machines. The app keeps
/// its list of machines here too, so that the two never differ.
public struct PushVault: Sendable {
    let store: any SecretStore

    /// `group` is `Identifiers.keychainGroup`.
    public init(group: String) {
        self.init(store: Keychain(group: group, service: "devtools.push", whileLocked: true))
    }

    public init(store: any SecretStore) { self.store = store }

    /// The key pushes are encrypted for, nil before `makeKey`.
    public func key() throws -> Curve25519.KeyAgreement.PrivateKey? {
        guard let raw = try store.read("key") else { return nil }
        return try Curve25519.KeyAgreement.PrivateKey(rawRepresentation: raw)
    }

    /// The key, made the first time. It is one for all machines and stays
    /// when a machine is removed, but not when the ssh key is lost.
    public func makeKey() throws -> Curve25519.KeyAgreement.PrivateKey {
        if let key = try key() { return key }
        let key = Curve25519.KeyAgreement.PrivateKey()
        try store.write("key", key.rawRepresentation)
        return key
    }

    /// Leaves neither the key nor a machine: what still comes for this phone
    /// is never opened again.
    public func erase() throws {
        try store.delete("machines")
        try store.delete("key")
    }

    /// The paired machines, in the order they were added.
    public func machines() throws -> [PairedMachine] {
        guard let raw = try store.read("machines") else { return [] }
        return try JSONDecoder().decode([PairedMachine].self, from: raw)
    }

    public func setMachines(_ machines: [PairedMachine]) throws {
        try store.write("machines", JSONEncoder().encode(machines))
    }
}

/// The app's list of the machines in the vault. One that cannot be read is
/// no empty one: until a read has worked nothing is written over it, and the
/// app says so instead of asking to pair again.
public struct PairedList: Sendable {
    private let vault: PushVault
    /// In the order they were added; empty while `trouble` is set.
    public private(set) var machines: [PairedMachine] = []
    /// Why it could not be read.
    public private(set) var trouble: (any Error)?

    public init(vault: PushVault) {
        self.vault = vault
        read()
    }

    /// Reads it again.
    public mutating func read() {
        do {
            machines = try vault.machines()
            trouble = nil
        } catch {
            trouble = error
        }
    }

    public mutating func set(_ machines: [PairedMachine]) throws {
        if let trouble { throw trouble }
        try vault.setMachines(machines)
        self.machines = machines
    }

    /// Begins a new list in the place of one that will never be read. One
    /// that can be read after all is kept.
    public mutating func startOver() throws {
        read()
        if trouble == nil { return }
        try vault.setMachines([])
        machines = []
        trouble = nil
    }
}
