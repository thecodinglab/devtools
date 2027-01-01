import CryptoKit
import Foundation
import Testing

@testable import Link
@testable import Wire

private func scan(_ text: String, in pieces: Int = 7) throws -> String? {
    var s = ReadyScanner(prefix: "devtools-phone-")
    var rest = Data(text.utf8)
    while !rest.isEmpty {
        let piece = rest.prefix(pieces)
        rest = Data(rest.dropFirst(pieces))
        if let after = try s.add(Data(piece)) { return String(decoding: after + rest, as: UTF8.self) }
    }
    return nil
}

@Test func theReadyLineIsFoundBehindAGreeting() throws {
    for pieces in [1, 7, 1000] {
        #expect(try scan("devtools-phone-ready 1\n\0\0", in: pieces) == "\0\0")
        #expect(try scan("Hi\nnot devtools-phone-ready 1\n\n devtools-phone-ready 1\ndevtools-phone-ready 1\nrest", in: pieces) == "rest")
        #expect(try scan("devtools-phone-ready 1", in: pieces) == nil)
        #expect(throws: LinkError.phone(code: "no-host", text: "no host runs it")) { try scan("x\ndevtools-phone-error no-host no host runs it\n", in: pieces) }
        #expect(throws: LinkError.phone(code: "internal", text: "")) { try scan("devtools-phone-error internal\n", in: pieces) }
        #expect(throws: LinkError.appTooOld) { try scan("devtools-phone-ready 2\n", in: pieces) }
    }
    #expect(throws: LinkError.malformed("a ready line without a version")) { try scan("devtools-phone-ready x\n") }
    #expect(throws: LinkError.noDevtools) { try scan(String(repeating: "x", count: 70_000), in: 5000) }
    #expect(throws: LinkError.noDevtools) { try scan(String(repeating: "greeting\n", count: 9000), in: 5000) }
}

@Test func aPasteIsCutBetweenCharacters() {
    #expect(split("", 4) == [])
    #expect(split("abcd", 4) == ["abcd"])
    #expect(split("aäöü€", 4) == ["aä", "öü", "€"])
    let text = String(repeating: "x😀", count: 1000)
    let pieces = split(text, 64)
    #expect(pieces.joined() == text && pieces.allSatisfy { $0.utf8.count <= 64 })
}

@Test func slotsAreGivenInOrderAndNeverLost() async throws {
    let slots = Slots(1)
    try await slots.enter()
    let order = Order()
    var waiting: [Task<Void, any Error>] = []
    for i in 0..<4 {
        waiting.append(
            Task {
                try await slots.enter()
                await order.add(i)
                await slots.leave()
            })
        try await Task.sleep(for: .milliseconds(20))
    }
    waiting[1].cancel()
    try? await waiting[1].value
    await slots.leave()
    for (i, w) in waiting.enumerated() where i != 1 { try await w.value }
    #expect(await order.all == [0, 2, 3])
    // The one slot is there again.
    try await slots.enter()
}

private actor Order {
    var all: [Int] = []
    func add(_ i: Int) { all.append(i) }
}

// MARK: The keys

/// A keychain in memory.
final class MemoryStore: SecretStore, @unchecked Sendable {
    private let lock = NSLock()
    private var items: [String: Data] = [:]
    var broken = false
    private func with<T>(_ body: () throws -> T) throws -> T {
        try lock.withLock {
            if broken { throw KeychainError(status: -25308) }
            return try body()
        }
    }
    func read(_ name: String) throws -> Data? { try with { items[name] } }
    func write(_ name: String, _ value: Data) throws { try with { items[name] = value } }
    func delete(_ name: String) throws { try with { items[name] = nil } }
}

@Test func aListOfMachinesThatCannotBeReadIsNoEmptyOne() throws {
    let store = MemoryStore(), vault = PushVault(store: store)
    let attic = PairedMachine(id: "a", name: "attic", user: "me", port: 22, addresses: ["attic"], hostKey: Data([1]), signKey: Data([2]))
    var list = PairedList(vault: vault)
    #expect(list.trouble == nil && list.machines.isEmpty)
    try list.set([attic])
    store.broken = true
    list = PairedList(vault: vault)
    #expect(list.trouble != nil && list.machines.isEmpty)
    // The keychain works again a moment later: what was not read is not
    // written over, by a pairing say, and is there with the next read.
    store.broken = false
    #expect(throws: KeychainError.self) { try list.set([]) }
    list.read()
    #expect(list.trouble == nil && list.machines == [attic])
    // A list of another shape stays unread until the user lets it go.
    try store.write("machines", Data("{}".utf8))
    list = PairedList(vault: vault)
    #expect(list.trouble != nil)
    try list.startOver()
    #expect(try list.trouble == nil && vault.machines().isEmpty)
    // And one that can be read after all is not given up.
    try list.set([attic])
    store.broken = true
    list = PairedList(vault: vault)
    store.broken = false
    try list.startOver()
    #expect(list.machines == [attic])
}

@Test func thePushKeyIsMadeOnceAndNeverForAKeychainThatIsLocked() throws {
    let store = MemoryStore(), vault = PushVault(store: store)
    #expect(try vault.key() == nil && vault.machines().isEmpty)
    let key = try vault.makeKey()
    #expect(try vault.makeKey().rawRepresentation == key.rawRepresentation)
    #expect(try vault.key()?.rawRepresentation == key.rawRepresentation)
    store.broken = true
    #expect(throws: KeychainError.self) { try vault.makeKey() }
    #expect(throws: KeychainError.self) { try vault.machines() }
    store.broken = false
    #expect(try vault.makeKey().rawRepresentation == key.rawRepresentation)
}

@Test func withoutFaceIDThereIsNoLoginKey() async throws {
    let keys = DeviceKeys(store: MemoryStore(), vault: PushVault(store: MemoryStore()))
    #expect(!keys.isUnlocked)
    await #expect(throws: LinkError.locked) { try await keys.loginKey() }
    keys.lock()
    await #expect(throws: LinkError.locked) { try await keys.loginKey() }
}
