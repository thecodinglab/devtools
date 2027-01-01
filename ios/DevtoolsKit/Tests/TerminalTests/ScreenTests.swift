import CoreGraphics
import Foundation
import Testing
import Wire

@testable import Terminal

func frame(_ rows: [String], cols: Int = 10, first: Int64 = 0, base: Int64 = 0, top: Int64? = nil, _ more: (inout Frame) -> Void = { _ in }) -> Frame {
    .with {
        $0.full = true; $0.cols = cols; $0.rows = rows.count; $0.first = first; $0.base = base; $0.top = top
        $0.lines = rows.enumerated().map { y, s in .with { $0.y = y; $0.s = s } }
        more(&$0)
    }
}

private func change(_ y: Int, _ s: String, of f: Frame) -> Frame {
    var f = f
    f.full = false
    f.lines = [.with { $0.y = y; $0.s = s }]
    return f
}

private func text(_ s: Screen, _ line: Int64) -> String? { s.line(line)?.map(\.text).joined() }

@Test func framesMakeAScreen() throws {
    var s = Screen()
    let f = frame(["one", "two", ""], base: 7) { $0.cursor = .with { $0.x = 2; $0.y = 1; $0.visible = true } }
    #expect(throws: RowError.self) { try s.apply(change(0, "x", of: f)) }
    #expect(try s.apply(f) == .all)
    #expect(try s.apply(change(2, "three", of: f)) == .rows([2]))
    #expect(s.lines.map { $0.map(\.text).joined() } == ["one", "two", "three"] && s.cursorPlace == Place(8, 2) && s.isLive)
    // A frame that cannot be read changes nothing of the screen.
    var broken = change(0, "\u{1B}[2J", of: f)
    broken.lines.insert(.with { $0.y = 1; $0.s = "new" }, at: 0)
    #expect(throws: RowError.self) { try s.apply(broken) }
    #expect(throws: RowError.self) { try s.apply(change(3, "x", of: f)) }
    #expect(throws: RowError.self) { try s.apply(change(0, "x", of: frame(["a"]))) }
    #expect(throws: RowError.self) { try s.apply(frame(["a"], cols: 1001)) }
    #expect(text(s, 8) == "two")
    // Rows a whole frame leaves out are blank.
    #expect(try s.apply(frame(["a", "b"]) { $0.lines.removeLast() }) == .all)
    #expect(s.lines.map(\.count) == [1, 0])
}

@Test func theHistoryIsAskedForOnce() throws {
    var s = Screen()
    let live = (0..<10).map { "l\($0)" }
    _ = try s.apply(frame(live, first: 0, base: 100))
    #expect(s.all == 0..<110 && s.wanted(100..<110) == .none && s.wanted(98..<108) == .some(.some(98)))
    // A view higher than the pane gets the nearest of the history first.
    #expect(s.wanted(70..<110) == .some(.some(90)) && s.wanted(0..<110) == .some(.some(90)))
    #expect(s.wanted(50..<60) == .some(.some(50)) && s.wanted(52..<56) == .some(.some(49)) && s.wanted(0..<4) == .some(.some(0)))
    _ = try s.apply(frame((50..<60).map { "h\($0)" }, first: 0, base: 100, top: 50))
    #expect(!s.isLive && s.wanted(51..<59) == .none && text(s, 55) == "h55" && text(s, 100) == nil)
    #expect(s.wanted(58..<62) == .some(.some(55)))
    _ = try s.apply(frame((55..<65).map { "h\($0)" }, first: 0, base: 100, top: 55))
    #expect(text(s, 50) == "h50" && s.wanted(50..<65) == .none, "what was seen is kept")
    #expect(s.wanted(100..<110) == .some(.none), "back to the live screen")
    #expect(s.wanted(90..<100) == .some(.some(90)), "it has not come yet")
    // Lines that the pane dropped go, and all of them when it is wrapped anew.
    _ = try s.apply(frame(live, first: 52, base: 101))
    #expect(text(s, 51) == nil && text(s, 52) == "h52")
    _ = try s.apply(frame(live, cols: 20, first: 52, base: 101))
    #expect(text(s, 52) == nil)
    // A program with a screen of its own has no history.
    _ = try s.apply(frame(live, first: 52, base: 101) { $0.modes.alt = true })
    #expect(s.all == 101..<111 && s.wanted(101..<105) == .none)
}

@Test func whatIsSelectedIsWholeCharacters() throws {
    var s = Screen()
    _ = try s.apply(frame(["say 日本 to", "  ~/dev/a.go:7  ", "end"], cols: 20, base: 3))
    #expect(s.text(s.selection(Place(3, 5), Place(3, 6))) == "日本")
    #expect(s.text(s.selection(Place(3, 7), Place(3, 4))) == "日本", "backwards too")
    #expect(s.text(s.selection(Place(3, 9), Place(5, 1))) == "to\n  ~/dev/a.go:7\nen")
    #expect(s.text(s.word(Place(4, 6))) == "~/dev/a.go:7" && s.text(s.word(Place(3, 7))) == "日本" && s.text(s.word(Place(3, 3))) == " ")
    #expect(s.text(s.selection(Place(0, 0), Place(99, 0))).hasSuffix("end") && s.text(s.selection(Place(5, 15), Place(5, 18))) == "")
    #expect(s.text(s.selection(Place(50, 0), Place(60, 0))) == "")
    let w = s.selection(Place(3, 9), Place(5, 1))
    #expect(w.columns(3, 20) == 9..<20 && w.columns(4, 20) == 0..<20 && w.columns(5, 20) == 0..<2 && w.columns(6, 20).isEmpty)
}

@Test func theViewportFindsCells() {
    var v = Viewport(cell: CGSize(width: 10, height: 20), zoom: 1, offset: CGPoint(x: 105, y: 395), size: CGSize(width: 390, height: 600))
    #expect(v.columns(of: 200) == 10..<50 && v.lines(of: 100) == 19..<50 && v.lines(of: 30) == 19..<30 && v.lines(of: 5).isEmpty)
    #expect(v.place(CGPoint(x: 0, y: 5), cols: 200, lines: 100) == (20, 10) && v.place(CGPoint(x: 9999, y: -9999), cols: 200, lines: 100) == (0, 199))
    #expect(v.minZoom(cols: 78) == 0.5 && v.minZoom(cols: 20) == 1 && v.room == TerminalSize(cols: 39, rows: 30))
    #expect(v.clamped(CGPoint(x: -5, y: 99999), cols: 200, lines: 100) == CGPoint(x: 0, y: 1400))
    #expect(v.clamped(CGPoint(x: 50, y: 50), cols: 20, lines: 10) == .zero)
    #expect(v.showing(line: 25, col: 20, cols: 200, lines: 100) == v.offset, "it is seen already")
    #expect(v.showing(line: 99, col: 0, cols: 200, lines: 100) == CGPoint(x: 0, y: 1400))
    // The map shows the live screen: the last 50 of 100 lines.
    v.offset = CGPoint(x: 0, y: 1100)
    #expect(v.part(cols: 78, start: 50, rows: 50) == CGRect(x: 0, y: 0.1, width: 0.5, height: 0.6))
    v.offset.y = 0
    #expect(v.part(cols: 78, start: 50, rows: 50).height == 0)
    v.zoom = 2
    #expect(v.columns(of: 200) == 0..<20 && v.room.cols == 39)
}

@Test func keysHaveTheNamesOfTheServer() {
    #expect(NamedKey.allCases.map(\.rawValue) == [
        "enter", "tab", "backspace", "escape", "space", "up", "down", "left", "right", "home", "end", "pageup", "pagedown", "insert", "delete",
        "f1", "f2", "f3", "f4", "f5", "f6", "f7", "f8", "f9", "f10", "f11", "f12",
    ])
    #expect(TerminalInput.typed("a") == .key("a", modifiers: 0, text: "a") && TerminalInput.typed("A") == .key("a", modifiers: 1, text: "A"))
    #expect(TerminalInput.typed("%") == .key("%", modifiers: 0, text: "%") && TerminalInput.typed("É") == .key("é", modifiers: 1, text: "É"))
    #expect(TerminalInput.typed("c", .ctrl) == .key("c", modifiers: 4, text: "") && TerminalInput.typed("B", .alt) == .key("b", modifiers: 3, text: ""))
    #expect(TerminalInput.typed("\n") == .key("enter", modifiers: 0, text: "") && TerminalInput.typed(" ") == .key("space", modifiers: 0, text: " "))
    #expect(TerminalInput.typed(" ", .ctrl) == .key("space", modifiers: 4, text: "") && TerminalInput.typed("") == nil)
    #expect(TerminalInput.typed("run the tests") == .paste("run the tests") && TerminalInput.typed("e\u{301}") == .paste("e\u{301}"))
    #expect(TerminalInput.typed("ß") == .key("ß", modifiers: 0, text: "ß") && TerminalInput.typed("İ") == .key("İ", modifiers: 0, text: "İ"))
}

@Test func aHardwareKeyboard() {
    func press(_ usage: Int, _ chars: String = "", _ plain: String = "", _ m: KeyModifiers = []) -> TerminalInput? { .pressed(usage: usage, characters: chars, plain: plain, m) }
    #expect(press(0x52) == .key(.up) && press(0x28, "\r", "\r", .shift) == .key("enter", modifiers: 1, text: ""))
    #expect(press(0x3A) == .key(.f1) && press(0x45) == .key(.f12) && press(0x2B, "\t", "\t", .shift) == .key(.tab, .shift))
    #expect(press(0x04, "a", "a") == nil, "the text system types it")
    #expect(press(0x2C, " ", " ") == nil && press(0x2C, " ", " ", .ctrl) == .key(.space, .ctrl))
    #expect(press(0x06, "\u{3}", "c", .ctrl) == .key("c", modifiers: 4, text: ""))
    #expect(press(0x06, "\u{3}", "c", [.ctrl, .shift]) == .key("c", modifiers: 5, text: ""))
    #expect(press(0x05, "∫", "b", .alt) == .key("b", modifiers: 2, text: "") && press(0x0F, "@", "l", .alt) == nil)
    #expect(press(0x05, "B", "b", [.alt, .shift]) == .key("b", modifiers: 3, text: ""))
    #expect(press(0x06, "c", "c", .super) == nil && press(0x52, "", "", .super) == nil && press(0xE0) == nil)
}

@Test func aModifierIsHeldForTheNextKeyOrLocked() {
    var k = HeldKey.off
    k.tap()
    k.use()
    #expect(k == .off)
    k.tap()
    k.tap()
    k.use()
    #expect(k == .locked)
    k.tap()
    #expect(k == .off)
}

@Test func anAddressIsFoundWhereItIsWritten() throws {
    var s = Screen()
    let long = "https://a.example/one/two/three?x=(1)"
    _ = try s.apply(frame(["see (http://b.example/x).", "no://c http:// ", " " + String(long.prefix(29)), String(long.dropFirst(29)) + " and", "plain"], cols: 30))
    func at(_ line: Int64, _ col: Int) -> String { s.link(Place(line, col)) }
    #expect(at(0, 5) == "http://b.example/x" && at(0, 22) == "http://b.example/x")
    #expect(at(0, 1) == "" && at(0, 4) == "" && at(0, 23) == "" && at(0, 27) == "")
    #expect(at(1, 1) == "" && at(1, 9) == "")
    // One that fills its line goes on in the next.
    #expect(at(2, 3) == long && at(3, 2) == long && at(2, 0) == "" && at(3, 10) == "" && at(4, 1) == "")
    #expect(s.links(0..<5) == ["http://b.example/x", long])
}
