import Foundation
import Testing
import Wire

@testable import Store

private let talk = "3f0c2a7e-5b1d-4c8a-9e6f-0a1b2c3d4e5f"

/// After another face was added, what was kept is gone from the disk and
/// from memory, whether it was read since the start or not; and the same
/// machine, paired again, brings none of it back.
@MainActor
@Test(arguments: [false, true]) func nothingIsLeftForAFaceThatWasNotProven(open: Bool) async throws {
    let m = FakeMachine("studio")
    m.host(talk).item("i1", "secret words")
    m.agent(talk, .working, since: 5000)
    let b = Bench(m)
    await b.source.unlock()
    await until("online") { b.source.machines[0].reach == .online }
    let ref = ConversationRef(machine: m.machine.id, conversation: talk)
    let c = b.source.conversation(ref)
    c.open()
    await until("read") { !c.state.items.isEmpty }
    c.followed = true
    m.reach(false)
    await until("away") { b.source.machines[0].reach != .online }
    c.send("unsent secret", photos: [], delivery: .queue)
    await until("kept") { !c.outbox.isEmpty }
    await b.source.lock()
    func files() -> [String] {
        (FileManager.default.enumerator(at: b.directory, includingPropertiesForKeys: [.isRegularFileKey])?.allObjects as? [URL] ?? [])
            .filter { (try? $0.resourceValues(forKeys: [.isRegularFileKey]))?.isRegularFile == true }.map(\.path)
    }
    #expect(files().contains { $0.contains("/outbox/") } && files().contains { $0.contains("/conversations/") } && files().contains { $0.hasSuffix("settings.json") })
    // A file of somebody else in the directory, such as the places of the
    // windows.
    try Data("{}".utf8).write(to: b.directory.appending(path: "windows.json"))
    if !open { b.reopen() }

    try await b.source.erase()
    #expect(files().isEmpty, "\(files())")
    #expect(b.source.machines.isEmpty && b.source.agents.isEmpty && b.source.paired.isEmpty && b.source.notifications == NotificationSettings())
    if open { #expect(c.state.items.isEmpty) }
    try await Task.sleep(for: .milliseconds(200))
    #expect(files().isEmpty, "written afterwards: \(files())")

    await b.source.unlock()
    b.source.add(m.machine)
    let again = b.source.conversation(ref)
    #expect(again.state.items.isEmpty && again.outbox.isEmpty && !again.followed)
    await b.source.lock()
}

@MainActor
@Test func whatCouldNotBeErasedIsSaid() async throws {
    let m = FakeMachine("studio"), b = Bench(m)
    await b.source.unlock()
    await b.source.lock()
    let parent = b.directory.deletingLastPathComponent().appending(path: "locked-" + UUID().uuidString), inside = parent.appending(path: "devtools")
    try FileManager.default.createDirectory(at: inside, withIntermediateDirectories: true)
    try Data("x".utf8).write(to: inside.appending(path: "windows.json"))
    try FileManager.default.setAttributes([.posixPermissions: 0o500], ofItemAtPath: inside.path)
    defer {
        try? FileManager.default.setAttributes([.posixPermissions: 0o700], ofItemAtPath: inside.path)
        try? FileManager.default.removeItem(at: parent)
    }
    let disk = Disk(inside)
    await #expect(throws: (any Error).self) { try await disk.erase() }
}
