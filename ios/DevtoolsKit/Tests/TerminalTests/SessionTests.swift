import CoreGraphics
import Foundation
import Testing
import Wire

@testable import Terminal

/// A machine with one pane at a desk of 110 by 34, as the server has it: a
/// passive view changes nothing, an ordinary one takes the size, and the end
/// of either gives it back.
@MainActor
private final class Desk {
    static let own = TerminalSize(cols: 110, rows: 34)
    var size = Desk.own
    /// What the pane has of the session's size.
    var part: (TerminalSize) -> TerminalSize = { $0 }
    var refusal: LinkError?
    var fitRefusal: LinkError?
    var bad = false
    var log: [String] = []
    /// Every size the desk had.
    var sizes: [TerminalSize] = [own]
    private(set) var watch: Pane?

    func open() async throws -> any PaneWatch {
        try await Task.sleep(for: .milliseconds(5))
        if let refusal {
            log.append("refused")
            throw refusal
        }
        // The next watch ends the last.
        watch?.end()
        let p = Pane(self)
        watch = p
        log.append("watch")
        show()
        return p
    }

    func resize(_ s: TerminalSize) {
        if s != size { sizes.append(s) }
        size = s
        show()
    }

    func show(_ text: String = "ready") {
        let s = part(size)
        watch?.feed.yield(.with {
            $0.full = true; $0.cols = s.cols; $0.rows = s.rows
            $0.lines = [.with { $0.s = bad ? "\u{1B}[2J" : text }]
        })
    }

    func cut() { watch?.end(); watch = nil }

    func did(_ what: String, _ p: Pane) throws {
        log.append(what)
        if p !== watch { throw LinkError.notSent }
    }
}

@MainActor
private final class Pane: PaneWatch {
    nonisolated let frames: AsyncStream<Frame>
    nonisolated let clipboard: AsyncStream<Data>
    let feed: AsyncStream<Frame>.Continuation
    let copies: AsyncStream<Data>.Continuation
    private let desk: Desk
    init(_ d: Desk) {
        desk = d
        (frames, feed) = AsyncStream.makeStream()
        (clipboard, copies) = AsyncStream.makeStream()
    }
    func end() { feed.finish(); copies.finish() }

    func send(_ input: TerminalInput) async throws {
        // The first of two takes longer: they still go in their order.
        if input == .key("a", modifiers: 0, text: "a") { try await Task.sleep(for: .milliseconds(30)) }
        try desk.did("\(input)", self)
    }
    func wantClipboard(_ on: Bool) async throws { try desk.did("clipboard \(on)", self) }
    func fit(cols: Int, rows: Int) async throws {
        try desk.did("fit \(cols)x\(rows)", self)
        if let e = desk.fitRefusal { end(); throw e }
        desk.resize(TerminalSize(cols: cols, rows: rows))
    }
    func giveBack() async throws { try desk.did("give back", self); desk.resize(Desk.own) }
    func close() async {
        end()
        guard desk.watch === self else { return }
        desk.log.append("close")
        desk.cut()
        desk.resize(Desk.own)
    }
}

@MainActor
private final class Bench {
    let desk = Desk(), session: TerminalSession
    private(set) var run: Task<Void, Never>?
    init(_ machine: String = UUID().uuidString) {
        session = TerminalSession(machine: machine) { [desk] in try await desk.open() }
        turn(48, 20)
        start()
    }
    func start() { run = Task { [session] in await session.run() } }
    func leave() async { run?.cancel(); await run?.value }
    func turn(_ cols: Int, _ rows: Int) { session.model.layout(CGSize(width: cols * 10, height: rows * 20), cell: CGSize(width: 10, height: 20)) }
    func until(_ what: String, _ line: Int = #line, _ on: () -> Bool) async throws {
        for _ in 0..<500 { if on() { return }; try await Task.sleep(for: .milliseconds(10)) }
        Issue.record("never \(what), line \(line): \(session.phase), \(desk.log)")
        throw CancellationError()
    }
    func isLive() async throws { try await until("live") { session.phase == .live } }
    func type() async { await session.type { true } }
}

@MainActor
@Suite struct SessionTests {
    @Test func watchingChangesNothingAtTheDesk() async throws {
        let b = Bench()
        try await b.isLive()
        #expect(b.session.model.size == Desk.own && !b.session.fits)
        // Turning, reading back and copying what the program copies.
        b.turn(90, 10)
        b.session.model.moved(to: .zero, zoom: 0.5, ended: true)
        b.session.takesClipboard = true
        var copied: [Data] = []
        b.session.copied = { copied.append($0) }
        try await b.until("the clipboard") { b.desk.log.contains("clipboard true") }
        b.desk.watch?.copies.yield(Data([1]))
        try await b.until("a copy") { copied == [Data([1])] }
        await b.leave()
        #expect(b.desk.log == ["watch", "clipboard true", "close"] && b.desk.sizes == [Desk.own])
    }

    @Test func keysGoOnlyAfterTheUserWasAskedFor() async throws {
        let b = Bench(), m = b.session.model
        await b.type()
        #expect(!m.isTyping, "nothing is shown yet")
        try await b.isLive()
        await b.session.type { false }
        b.session.actions.send(.key(.enter))
        #expect(!m.isTyping && !b.session.mayType)
        var asked = 0
        await b.session.type { asked += 1; return true }
        #expect(m.isTyping && m.follows)
        for i in 0..<20 { b.session.actions.send(.key(i == 0 ? "a" : "b", modifiers: 0, text: i == 0 ? "a" : "b")) }
        b.session.actions.send(.paste("the end"))
        try await b.until("it is sent") { b.desk.log.last?.contains("the end") == true }
        #expect(b.desk.log.count == 22 && b.desk.log[1].contains("a"), "in their order: \(b.desk.log)")
        m.isTyping = false
        await b.session.type { asked += 1; return true }
        #expect(asked == 1 && m.isTyping, "once while the screen is open")
        // Coming back asks again.
        await b.leave()
        #expect(!m.isTyping && !b.session.mayType)
        b.start()
        try await b.isLive()
        await b.session.type { asked += 1; return false }
        #expect(asked == 2 && !m.isTyping)
        await b.leave()
    }

    @Test func aScreenThatWentWhileTheUserWasAskedGetsNoKeys() async throws {
        let b = Bench()
        try await b.isLive()
        await b.session.type { await b.leave(); return true }
        #expect(!b.session.model.isTyping && !b.session.mayType)
    }

    @Test func fitTakesTheSizeUntilItIsGivenBack() async throws {
        let b = Bench(), s = b.session
        try await b.isLive()
        s.fit(true)
        try await b.until("it is fitted") { s.model.size == TerminalSize(cols: 48, rows: 20) }
        // A turn comes in steps, of which the desk sees the last.
        for w in stride(from: 50, through: 90, by: 10) { b.turn(w, 12); try await Task.sleep(for: .milliseconds(20)) }
        try await b.until("it is turned") { s.model.size == TerminalSize(cols: 90, rows: 12) }
        s.fit(false)
        try await b.until("the desk has its own again") { s.model.size == Desk.own }
        #expect(b.desk.log == ["watch", "fit 48x20", "fit 90x12", "give back"])
        // Going away gives it back too.
        s.fit(true)
        try await b.until("it is fitted again") { b.desk.size.cols == 90 }
        await b.leave()
        #expect(b.desk.size == Desk.own && b.desk.log.last == "close" && !s.fits)
        b.start()
        try await b.isLive()
        try await Task.sleep(for: .milliseconds(100))
        #expect(b.desk.size == Desk.own, "passive first")
        await b.leave()
    }

    @Test func aPaneBesideOthersGetsTheWholeScreen() async throws {
        let b = Bench()
        b.desk.part = { TerminalSize(cols: ($0.cols - 1) / 2, rows: $0.rows - 1) }
        try await b.isLive()
        b.session.fit(true)
        try await b.until("it is fitted") { b.session.model.size == TerminalSize(cols: 48, rows: 20) }
        try await Task.sleep(for: .milliseconds(600))
        #expect(!b.session.isRetaken && b.desk.log.filter { $0.hasPrefix("fit") }.count <= 4, "\(b.desk.log)")
        await b.leave()
    }

    @Test func theDeskCanTakeItsSizeBack() async throws {
        let b = Bench()
        try await b.isLive()
        b.session.fit(true)
        try await b.until("it is fitted") { b.session.model.size?.cols == 48 }
        try await Task.sleep(for: .milliseconds(500))
        b.desk.resize(Desk.own)
        try await b.until("the screen knows") { b.session.isRetaken }
        try await Task.sleep(for: .milliseconds(400))
        #expect(b.desk.size == Desk.own, "it is not fought for")
        b.session.fitAgain()
        try await b.until("it is fitted again") { b.session.model.size?.cols == 48 && !b.session.isRetaken }
        await b.leave()
    }

    @Test func aRefusedFitLeavesAPassiveView() async throws {
        let b = Bench()
        try await b.isLive()
        b.desk.fitRefusal = .refused(code: "invalid", text: "no")
        b.session.fit(true)
        try await b.until("it watches again") { b.desk.log.filter { $0 == "watch" }.count == 2 }
        try await b.isLive()
        #expect(!b.session.fits && b.session.notFitted == .refused(code: "invalid", text: "no") && b.desk.size == Desk.own)
        await b.leave()
    }

    @Test func aBreakIsMendedAndLosesNoKeyInSilence() async throws {
        let b = Bench(), s = b.session
        try await b.isLive()
        await b.type()
        s.fit(true)
        try await b.until("it is fitted") { s.model.size?.cols == 48 }
        b.desk.refusal = .notSent
        b.desk.cut()
        try await b.until("it is missed") { s.phase == .lost(.notSent) }
        #expect(s.model.isTyping && s.model.size?.cols == 48, "the last screen stands, and the keyboard")
        s.actions.send(.key(.enter))
        #expect(s.unsent)
        b.desk.refusal = nil
        b.desk.size = Desk.own
        s.again()
        try await b.isLive()
        try await b.until("it is fitted again") { s.model.size?.cols == 48 }
        #expect(!b.desk.log.contains { $0.contains("enter") }, "a key is never sent later")
        s.actions.send(.key(.escape))
        try await b.until("it takes keys again") { !s.unsent && b.desk.log.last?.contains("escape") == true }
        await b.leave()
    }

    @Test func aFrameThatCannotBeReadIsAskedForAgain() async throws {
        let b = Bench()
        try await b.isLive()
        b.desk.bad = true
        b.desk.show()
        try await b.until("it asks for a whole one") { b.desk.log.filter { $0 == "watch" }.count == 2 }
        b.desk.bad = false
        try await b.until("it is mended") { b.session.model.problem == nil && b.session.phase == .live }
        b.desk.bad = true
        b.desk.show()
        try await b.until("it gives up") { if case .over(.unreadable) = b.session.phase { true } else { false } }
        #expect(b.desk.log.filter { $0 == "watch" }.count <= 6)
        b.desk.bad = false
        b.session.again()
        try await b.isLive()
        await b.leave()
    }

    @Test func aClosedPaneIsOver() async throws {
        let b = Bench()
        try await b.isLive()
        await b.type()
        b.session.close()
        try await b.until("it is over") { b.session.phase == .over(.closed) }
        #expect(!b.session.model.isTyping && b.desk.watch == nil)
        await b.leave()
        // Found out by asking, too; and an old machine is not asked again.
        let c = Bench()
        try await c.isLive()
        c.desk.refusal = .refused(code: "no-pane", text: "gone")
        c.desk.cut()
        try await c.until("it is over") { c.session.phase == .over(.closed) }
        await c.leave()
        let d = Bench()
        d.desk.refusal = .refused(code: "unsupported", text: "")
        try await d.until("it is over") { d.session.phase == .over(.unsupported) }
        try await Task.sleep(for: .milliseconds(700))
        #expect(d.desk.log == ["refused"])
        await d.leave()
    }

    @Test func oneScreenWatchesAMachineAtATime() async throws {
        let machine = UUID().uuidString, a = Bench(machine)
        try await a.isLive()
        let b = Bench(machine)
        try await b.isLive()
        // The link of the machine ends the first watch.
        a.desk.cut()
        try await a.until("the first stops") { a.session.phase == .over(.elsewhere) }
        try await Task.sleep(for: .milliseconds(300))
        #expect(a.desk.log == ["watch"] && b.session.phase == .live, "they do not take it from each other for ever")
        await b.leave()
        try await a.isLive()
        await a.leave()
    }
}
