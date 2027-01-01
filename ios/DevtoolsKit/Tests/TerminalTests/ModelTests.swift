import CoreGraphics
import Foundation
import Testing
import Wire

@testable import Terminal

/// A model with a view of 20 by 10 cells, and what it sent.
@MainActor
private final class Bench {
    let model = TerminalModel()
    var sent: [TerminalInput] = []
    var drawn: [IndexSet?] = []
    init(cols: Int = 20, rows: Int = 10) {
        model.actions = TerminalActions { [unowned self] in sent.append($0) }
        model.redraw = { [unowned self] in drawn.append($0) }
        model.layout(CGSize(width: cols * 10, height: rows * 20), cell: CGSize(width: 10, height: 20))
    }
    func scroll(_ y: CGFloat, x: CGFloat = 0, ended: Bool = true) { model.moved(to: CGPoint(x: x, y: y), zoom: 1, ended: ended) }
    var seen: Range<Int> { model.viewport.lines(of: model.lineCount) }
}

private func rows(_ n: Int, _ name: String = "l") -> [String] { (0..<n).map { "\(name)\($0)" } }

@MainActor
@Test func aViewFollowsTheEndUntilItIsMoved() {
    let b = Bench(), m = b.model
    #expect(m.room == TerminalSize(cols: 20, rows: 10))
    m.apply(frame(rows(30), cols: 80, base: 100))
    #expect(m.size == TerminalSize(cols: 80, rows: 30) && m.follows && b.seen == 120..<130)
    #expect(m.part.width == 0.25 && abs(m.part.minY - 20.0 / 30) < 1e-9 && abs(m.part.maxY - 1) < 1e-9)
    m.apply(frame(rows(30), cols: 80, base: 105))
    #expect(b.seen == 125..<135)
    b.scroll(107 * 20, x: 50)
    #expect(!m.follows && b.sent.isEmpty, "all of it is on the live screen")
    // New output, and old lines that go, leave the lines where they are.
    m.apply(frame(rows(30), cols: 80, first: 40, base: 107))
    #expect(b.seen == 67..<77 && m.viewport.offset.x == 50 && m.screen.all.lowerBound == 40)
    m.showEnd()
    #expect(m.follows && b.seen == 87..<97 && m.viewport.offset.x == 50)
    b.scroll(60 * 20, ended: false)
    b.scroll(87 * 20 - 5)
    #expect(m.follows, "back at the end it follows again")
}

@MainActor
@Test func aShortScreenShowsItsCursor() {
    let b = Bench(), m = b.model
    m.apply(frame(["$ "] + Array(repeating: "", count: 29), cols: 80) { $0.cursor = .with { $0.x = 60; $0.visible = true } })
    #expect(b.seen == 0..<10 && m.follows && m.viewport.offset.x == 0)
    // Who types sees the cursor sideways too.
    m.isTyping = true
    m.apply(frame(["$ "] + Array(repeating: "", count: 29), cols: 80) { $0.cursor = .with { $0.x = 60; $0.visible = true } })
    #expect(m.viewport.columns(of: 80).contains(60))
}

@MainActor
@Test func whatWasPrintedLastIsAtTheBottom() {
    let b = Bench(), m = b.model
    func shell(_ n: Int, cursor: Int? = nil, base: Int64 = 50) -> Frame {
        frame(rows(n) + Array(repeating: "", count: 30 - n), cols: 80, base: base) { $0.cursor = .with { $0.y = cursor ?? n - 1; $0.visible = true } }
    }
    m.apply(shell(15))
    #expect(b.seen == 55..<65 && m.follows, "the prompt and what is above it")
    m.apply(shell(18))
    #expect(b.seen == 58..<68)
    m.apply(shell(3))
    #expect(b.seen == 50..<60 && b.sent.isEmpty, "no history is asked for")
    // A cursor above the text comes first, one below it too.
    m.apply(shell(30, cursor: 4))
    #expect(b.seen == 54..<64)
    m.apply(shell(3, cursor: 20))
    #expect(b.seen == 61..<71)
}

@MainActor
@Test func theHistoryIsAskedForOnePieceAtATime() async throws {
    let b = Bench(), m = b.model
    m.apply(frame(rows(30), cols: 80, base: 1000))
    b.scroll(500 * 20, ended: false)
    b.scroll(300 * 20, ended: false)
    #expect(b.sent == [.scroll(top: 490)])
    m.apply(frame(rows(30, "h"), cols: 80, base: 1000, top: 490))
    #expect(b.sent == [.scroll(top: 490), .scroll(top: 290)], "where the view is by now")
    m.apply(frame(rows(30, "h"), cols: 80, base: 1000, top: 290))
    #expect(b.sent.count == 2 && b.seen == 300..<310 && !m.follows)
    #expect(m.part.height > 0.3, "the map shows the lines that are here")
    m.showEnd()
    #expect(b.sent.last == .scroll(top: nil))
    m.apply(frame(rows(30), cols: 80, base: 1000))
    #expect(b.sent.count == 3 && b.seen == 1020..<1030 && m.follows)
    // One that is never answered is asked again.
    b.scroll(0)
    try await Task.sleep(for: .milliseconds(600))
    #expect(b.sent.suffix(2) == [.scroll(top: 0), .scroll(top: 0)])
    m.stop()
}

@MainActor
@Test func onlyTheRowsThatChangedAreDrawn() {
    let b = Bench(), m = b.model
    func f(_ y: Int, _ cursor: Int, full: Bool = false) -> Frame {
        frame(full ? rows(10) : ["x"], cols: 20) {
            $0.full = full; $0.rows = 10; $0.cursor = .with { $0.y = cursor; $0.visible = true }
            if !full { $0.lines = [.with { $0.y = y; $0.s = "new" }] }
        }
    }
    m.apply(f(0, 2, full: true))
    b.drawn = []
    m.apply(f(7, 4))
    #expect(b.drawn == [[2, 4, 7]])
    m.apply(.with { $0.cols = 20; $0.rows = 10; $0.lines = [.with { $0.s = "\u{1B}c" }] })
    #expect(m.problem != nil && b.drawn.count == 1)
    m.apply(f(0, 2, full: true))
    #expect(m.problem == nil && b.drawn.count == 3 - 1 && b.drawn[1] == nil)
}

@MainActor
@Test func nothingIsSentBeforeTheUserTypes() {
    let b = Bench(), m = b.model
    m.apply(frame(rows(10), cols: 20))
    m.type("a")
    m.press(.escape)
    m.paste("x")
    m.tapCtrl()
    #expect(b.sent.isEmpty && m.ctrl == .off)
    m.isTyping = true
    m.tapCtrl()
    m.type("c")
    m.type("c")
    #expect(b.sent == [.key("c", modifiers: 4, text: ""), .key("c", modifiers: 0, text: "c")] && m.ctrl == .off)
    b.sent = []
    m.tapCtrl()
    m.tapCtrl()
    m.tapAlt()
    m.type("run the tests")
    m.press(.left)
    m.press(.left)
    #expect(b.sent == [.paste("run the tests"), .key(.left, [.ctrl, .alt]), .key(.left, .ctrl)] && m.ctrl == .locked)
    m.isTyping = false
    #expect(m.ctrl == .off)
}

@MainActor
@Test func aSelectionStaysWithItsText() {
    let b = Bench(), m = b.model
    m.apply(frame(["see \u{1B}]8;;https://a.b/c\u{1B}\\docs\u{1B}]8;;\u{1B}\\ now"] + rows(9), cols: 20, base: 5))
    let docs = CGPoint(x: 55, y: 5)
    #expect(m.place(docs) == Place(5, 5))
    m.select(m.screen.word(m.place(docs)))
    #expect(m.hasSelection && m.selectedText == "docs")
    m.tap(docs)
    #expect(!m.hasSelection && m.link == nil, "the first tap ends the selection")
    m.tap(docs)
    #expect(m.link == "https://a.b/c")
    // It moves up with its line, and goes when the text under it changes.
    m.select(m.screen.word(Place(8, 1)))
    #expect(m.selectedText == "l2")
    m.apply(frame(Array(rows(9).suffix(8)) + ["n", "n"], cols: 20, base: 7))
    #expect(m.selectedText == "l2")
    m.apply(frame(Array(repeating: "other", count: 10), cols: 20, base: 7))
    #expect(!m.hasSelection)
}

@Test func theMapHasABarWhereThereIsText() throws {
    var s = Screen()
    _ = try s.apply(frame(["a word  more", "", "  日本"], cols: 20))
    #expect(TerminalMap.bars(s) == [.init(row: 0, cols: 0..<6), .init(row: 0, cols: 8..<12), .init(row: 2, cols: 2..<6)])
}
