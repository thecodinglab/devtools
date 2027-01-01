import CoreGraphics
import Foundation
import Testing
import Wire

@testable import Terminal

/// A machine whose watches and frames come when the test says so.
@MainActor
private final class Hand {
    var watches: [Watch] = []
    var opens = true
    func open() async throws -> any PaneWatch {
        while !opens { try await Task.sleep(for: .milliseconds(2)) }
        let w = Watch()
        watches.append(w)
        return w
    }

    @MainActor final class Watch: PaneWatch {
        nonisolated let frames: AsyncStream<Frame>
        nonisolated let clipboard = AsyncStream<Data> { $0.finish() }
        let feed: AsyncStream<Frame>.Continuation
        var sent: [TerminalInput] = []
        init() { (frames, feed) = AsyncStream.makeStream() }
        func send(_ input: TerminalInput) async throws { sent.append(input) }
        func wantClipboard(_ on: Bool) async throws {}
        func fit(cols: Int, rows: Int) async throws {}
        func giveBack() async throws {}
        func close() async { feed.finish() }
        func show(_ text: String, full: Bool = true) {
            feed.yield(.with { $0.full = full; $0.cols = 20; $0.rows = 2; $0.lines = [.with { $0.s = text }] })
        }
    }
}

@MainActor
private func until(_ what: String, _ on: () -> Bool) async throws {
    for _ in 0..<1000 { if on() { return }; try await Task.sleep(for: .milliseconds(5)) }
    Issue.record("never \(what)")
    throw CancellationError()
}

/// Keys that were meant for the screen of before never reach what comes
/// after a break, before the user has seen it.
@MainActor
@Test func noKeyGoesToAScreenThatWasNotSeen() async throws {
    let hand = Hand(), s = TerminalSession(machine: UUID().uuidString) { try await hand.open() }
    s.model.layout(CGSize(width: 200, height: 40), cell: CGSize(width: 10, height: 20))
    let run = Task { await s.run() }
    try await until("a watch") { hand.watches.count == 1 }
    #expect(!s.takesKeys)
    hand.watches[0].show("$ ")
    try await until("live") { s.phase == .live }
    await s.type { true }
    #expect(s.takesKeys && s.model.visibleText.hasPrefix("$"))
    s.actions.send(.paste("one"))
    try await until("it is sent") { hand.watches[0].sent == [.paste("one")] }

    hand.opens = false
    hand.watches[0].feed.finish()
    try await until("the end of the stream is known") { !s.takesKeys }
    s.actions.send(.paste("into the break"))
    #expect(s.unsent)
    hand.opens = true
    try await until("the next watch") { hand.watches.count == 2 }
    try await Task.sleep(for: .milliseconds(50))
    // It is open and has shown nothing.
    #expect(!s.takesKeys)
    s.actions.send(.paste("y"))
    s.actions.send(.key(.enter))
    try await Task.sleep(for: .milliseconds(50))
    #expect(hand.watches[1].sent.isEmpty && s.unsent)
    // A change of a screen that is not here is no screen, though it has the
    // size of the last one.
    hand.watches[1].show("Delete all? ", full: false)
    try await Task.sleep(for: .milliseconds(50))
    #expect(!s.takesKeys && !s.model.visibleText.contains("Delete"))
    s.actions.send(.key(.enter))
    let last = { hand.watches.last! }
    try await until("a watch with a whole frame is asked for") { hand.watches.count == 3 }
    last().show("password: ")
    try await until("it takes keys again") { s.takesKeys }
    #expect(s.model.visibleText.contains("password") && s.model.isTyping)
    s.actions.send(.paste("two"))
    try await until("it is sent") { last().sent == [.paste("two")] && !s.unsent }
    #expect(hand.watches[1].sent.isEmpty)
    run.cancel()
    await run.value
    #expect(!s.takesKeys)
}

/// A key that is held writes on by itself. It ends with the screen it was
/// held for.
@MainActor
@Test func aHeldKeyEndsWithTheScreen() async throws {
    let hand = Hand(), s = TerminalSession(machine: UUID().uuidString) { try await hand.open() }
    let run = Task { await s.run() }
    var ended = 0
    s.model.keysEnd = { ended += 1 }
    try await until("a watch") { hand.watches.count == 1 }
    hand.watches[0].show("$ ")
    try await until("live") { s.takesKeys }
    let before = ended
    hand.watches[0].feed.finish()
    try await until("it ends") { ended == before + 1 }
    run.cancel()
    await run.value
}
