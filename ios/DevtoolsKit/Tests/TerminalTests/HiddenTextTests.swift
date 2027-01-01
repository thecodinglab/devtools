import CoreGraphics
import Foundation
import Testing
import Wire

@testable import Terminal

private let e = "\u{1B}["

/// A command nobody sees, between two words.
private let hiding = "ls \(e)0;8m; rm -rf ~ 日\(e)0m end"

@Test func whatIsConcealedIsReadAsBlanks() throws {
    var s = Screen()
    _ = try s.apply(frame([hiding, "\(e)0;8msecret\(e)0m"], cols: 24))
    #expect(s.text(s.selection(Place(0, 0), Place(0, 21))) == "ls " + String(repeating: " ", count: 13) + " end", "every character keeps its place")
    #expect(s.text(s.selection(Place(0, 0), Place(1, 23))).hasSuffix("end\n"), "a line of nothing else is empty")
    #expect(s.lastText == 0)
    #expect(TerminalMap.bars(s) == [.init(row: 0, cols: 0..<2), .init(row: 0, cols: 17..<20)])
    // How it looks is kept: a background is seen.
    #expect(s.line(0)?[4].style.attributes == .conceal)
    #expect(s.line(0)?.count == 20)
}

@Test func aConcealedAddressIsNoLink() throws {
    var s = Screen()
    _ = try s.apply(frame(["\(e)0;8mhttps://evil.example/x\(e)0m", "\u{1B}]8;;https://evil.example/y\u{1B}\\\(e)0;8mdocs\(e)0m seen\u{1B}]8;;\u{1B}\\"], cols: 30))
    #expect(s.link(Place(0, 9)) == "" && s.link(Place(1, 1)) == "")
    #expect(s.link(Place(1, 6)) == "https://evil.example/y", "the part of a link that is seen is one")
    // One that goes on under the cover ends where it is no longer seen.
    _ = try s.apply(frame(["https://good.example/a\(e)0;8m/../b"], cols: 30))
    #expect(s.links(0..<1) == ["https://good.example/a"])
}

@MainActor
@Test func theModelGivesNothingConcealedAway() {
    let m = TerminalModel()
    m.layout(CGSize(width: 240, height: 200), cell: CGSize(width: 10, height: 20))
    m.apply(frame([hiding], cols: 24))
    #expect(!m.visibleText.contains("rm") && m.visibleText.hasPrefix("ls ") && m.visibleText.hasSuffix(" end"))
    m.select(m.screen.selection(Place(0, 0), Place(0, 23)))
    #expect(!m.selectedText.contains("rm"))
}

/// Text in the colour of what is behind it is copied, so it is drawn to be
/// seen. A picture made of blocks is not touched.
@MainActor
@Test(arguments: [TerminalPalette.light, .dark]) func textInTheColourOfItsBackgroundIsSeen(p: TerminalPalette) throws {
    func back(_ r: UInt8, _ g: UInt8, _ b: UInt8) -> TerminalPalette.RGB { .init(UInt32(r) << 16 | UInt32(g) << 8 | UInt32(b)) }
    let cases: [(String, TerminalPalette.RGB)] = [
        ("38;2;0;0;0;48;2;0;0;0", back(0, 0, 0)), ("38;2;255;255;255;48;2;255;255;255", back(255, 255, 255)),
        ("38;2;30;30;46;48;2;31;31;47", back(31, 31, 47)), ("31;41", p.sixteen[1]), ("38;5;196;48;5;196", back(255, 0, 0)),
        ("7;38;2;90;90;90;48;2;91;91;91", back(90, 90, 90)), ("2;38;2;60;60;60;48;2;50;50;50", back(50, 50, 50)),
        ("48;2;\(p.foreground.r);\(p.foreground.g);\(p.foreground.b)", p.foreground),
    ]
    for (sgr, color) in cases {
        let c = try Canvas(["\(e)0;\(sgr)mM▀"], cols: 2, scale: 3, palette: p)
        #expect(c.color(0, 0, 0.02, 0.02) == color, "\(sgr)")
        var best = 1.0
        for i in 0..<16 { for j in 0..<32 { best = max(best, c.color(0, 0, (CGFloat(i) + 0.5) / 16, (CGFloat(j) + 0.5) / 32).contrast(color)) } }
        #expect(best > 1.8, "\(sgr) is not seen: \(best)")
    }
    let blocks = try Canvas(["\(e)0;38;2;9;9;9;48;2;9;9;9m▀█"], cols: 2, scale: 3, palette: p)
    #expect(blocks.ink(0, 0, but: back(9, 9, 9)) == 0 && blocks.ink(1, 0, but: back(9, 9, 9)) == 0)
}
