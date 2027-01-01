import CoreGraphics
import Foundation
import ImageIO
import Testing

@testable import Terminal

/// A picture of rows, with y going down as in a view.
@MainActor
struct Canvas {
    let context: CGContext, painter = Painter(fontSize: 12.5), scale: CGFloat, zoom: CGFloat, cols: Int

    init(_ rows: [String], cols: Int, scale: CGFloat = 2, zoom: CGFloat = 1, palette: TerminalPalette = .light, _ look: (inout Painter.Look, Int) -> Void = { _, _ in }) throws {
        (self.scale, self.zoom, self.cols) = (scale, zoom, cols)
        let w = CGFloat(cols) * painter.cell.width * zoom, h = CGFloat(rows.count) * painter.cell.height * zoom
        context = CGContext(
            data: nil, width: Int((w * scale).rounded(.up)), height: Int((h * scale).rounded(.up)), bitsPerComponent: 8, bytesPerRow: 0,
            space: CGColorSpace(name: CGColorSpace.sRGB)!, bitmapInfo: CGImageAlphaInfo.premultipliedLast.rawValue)!
        context.translateBy(x: 0, y: CGFloat(context.height))
        context.scaleBy(x: scale, y: -scale)
        context.setFillColor(palette.background.cgColor)
        context.fill(CGRect(x: 0, y: 0, width: w + 1, height: h + 1))
        for (y, row) in rows.enumerated() {
            var l = Painter.Look(palette: palette, zoom: zoom, scale: scale, columns: 0..<cols)
            look(&l, y)
            painter.draw(try parseRow(row, cols: cols), at: CGPoint(x: 0, y: CGFloat(y) * painter.cell.height * zoom), l, context)
        }
    }

    /// The colour at a part of a cell.
    func color(_ col: Int, _ row: Int, _ fx: CGFloat = 0.5, _ fy: CGFloat = 0.5) -> TerminalPalette.RGB {
        let x = Int((CGFloat(col) + fx) * painter.cell.width * zoom * scale), y = Int((CGFloat(row) + fy) * painter.cell.height * zoom * scale)
        let p = context.data!.assumingMemoryBound(to: UInt8.self) + y * context.bytesPerRow + x * 4
        return .init(p[0], p[1], p[2])
    }

    /// How much of a cell is not of a colour, 0 to 1.
    func ink(_ col: Int, _ row: Int, but back: TerminalPalette.RGB) -> Double {
        var n = 0.0
        for i in 0..<16 { for j in 0..<32 where color(col, row, (CGFloat(i) + 0.5) / 16, (CGFloat(j) + 0.5) / 32) != back { n += 1 } }
        return n / 512
    }

    func save(_ path: String) {
        let d = CGImageDestinationCreateWithURL(URL(filePath: path) as CFURL, "public.png" as CFString, 1, nil)!
        CGImageDestinationAddImage(d, context.makeImage()!, nil)
        CGImageDestinationFinalize(d)
    }
}

private let e = "\u{1B}[", white = TerminalPalette.RGB(0xffffff)

@MainActor
@Test func aSample() throws {
    // Written to a file when asked, for somebody to look at.
    guard let path = ProcessInfo.processInfo.environment["TERMINAL_SAMPLE"] else { return }
    let rows = [
        "\(e)0;34mfix/session-expiry\(e)0m $ go test ./...  \(e)0;1mbold \(e)0;3mitalic \(e)0;1;3mboth \(e)0;2mfaint \(e)0;9mstrike\(e)0m",
        "\(e)0;32mok\(e)0m   orchard/internal/http  1.1s \(e)0;41;97m FAIL \(e)0;7m reverse \(e)0m \(e)0;8mhidden\(e)0m",
        "\(e)0;4msingle\(e)0m \(e)0;4:2mdouble\(e)0m \(e)0;4:3;58;5;196mcurly\(e)0m \(e)0;4:4mdotted\(e)0m \(e)0;4:5mdashed\(e)0m \u{1B}]8;;https://a.b\u{1B}\\link\u{1B}]8;;\u{1B}\\",
        "╭──────┬━━━┓ ╔═══╦══╗ ╒═╤═╕ ╓─╥─╖ ┌┄┄┐ ░▒▓█ ▁▂▃▄▅▆▇█ ⠋⠙⠹",
        "│ 日本 │ x ┃ ║ a ║  ║ ╞═╪═╡ ╟─╫─╢ ┆╱╲┊ ▖▗▘▝▚▞ ▏▎▍▌▋▊▉ ●○✓✗",
        "├──────┼───╂ ╠═══╬══╣ ╘═╧═╛ ╙─╨─╜ └╌╌┘ ▀▄▌▐ \u{E0B0}\u{E0B1}\u{E0B2}\u{E0B3} → … — ⏺ ⎿ ❯",
        "╰──────┴━━━┛ ╚═══╩══╝ ├┼┤ ┣╋┫ ╳ 👍🏽 👨‍👩‍👧 🇦🇹 é ñ ü ß € क्षि สวัสดี",
        "\(e)0;48;2;40;44;52;38;2;220;223;228m a dark block in a light pane         \(e)0m \(e)0;38;2;250;250;250mwritten for the dark\(e)0m",
        "cursor  bar  under 日 outline   selected text here",
    ]
    for (name, p) in [("light", TerminalPalette.light), ("dark", .dark)] {
        try Canvas(rows, cols: 64, scale: 3, palette: p) { l, y in
            guard y == 8 else { return }
            l.cursor = 19
            l.focused = true
            l.selected = 32..<45
        }.save("\(path)-\(name).png")
    }
}

@MainActor
@Test func textAndBackgroundsAreInTheirCells() throws {
    let c = try Canvas(["M\(e)0;41m \(e)0m M", "\(e)0;7m \(e)0;8;31mM\(e)0m\u{10EEEE}日", "👍 "], cols: 5, scale: 3)
    #expect(c.ink(0, 0, but: white) > 0.2 && c.ink(2, 0, but: white) == 0 && c.ink(3, 0, but: white) > 0.2)
    #expect(c.ink(1, 0, but: TerminalPalette.light.sixteen[1]) == 0, "the background fills its cell to the edges")
    #expect(c.color(0, 1) == TerminalPalette.light.foreground && c.ink(1, 1, but: white) == 0 && c.ink(2, 1, but: white) == 0)
    #expect(c.ink(3, 1, but: white) > 0.15 && c.ink(4, 1, but: white) > 0.15, "a wide character takes both cells")
    let thumb = c.color(1, 2, 0, 0.5)
    #expect(thumb.r > 180 && thumb.b < 120, "a picture has its colours")
}

@MainActor
@Test(arguments: [0.4, 1, 1.37, 3]) func linesMeetFromCellToCell(zoom: CGFloat) throws {
    let c = try Canvas(["┌─┐█", "│ │█", "└─┘█"], cols: 4, scale: 3, zoom: zoom)
    let ink = TerminalPalette.light.foreground
    // Along the middle of a line every pixel has the whole colour.
    func along(_ at: (CGFloat) -> TerminalPalette.RGB) -> Bool { stride(from: 0.62, to: 2.4, by: 0.01).allSatisfy { at($0) == ink } }
    #expect([0.47, 0.5, 0.53].contains { off in along { c.color(0, 0, $0, off) } }, "the upper edge")
    #expect([0.45, 0.5, 0.55].contains { off in along { c.color(0, 0, off, $0) } }, "the left edge")
    #expect(c.ink(1, 1, but: white) == 0)
    for y in 0..<3 { #expect(c.ink(3, y, but: ink) == 0, "no gap between blocks") }
}

@MainActor
@Test func cursorSelectionAndZoom() throws {
    func look(_ shape: String, focused: Bool) throws -> Canvas {
        try Canvas(["ab日"], cols: 5, scale: 3, zoom: 2) { l, _ in
            l.cursor = 2; l.cursorShape = shape; l.focused = focused; l.selected = 0..<1
        }
    }
    let p = TerminalPalette.light, block = try look("block", focused: true), hollow = try look("block", focused: false)
    #expect(block.color(2, 0, 0.05, 0.02) == p.cursor && block.color(3, 0, 0.9, 0.98) == p.cursor && block.ink(2, 0, but: p.cursor) > 0.05)
    #expect(hollow.color(2, 0, 0.01, 0.5) == p.cursor && hollow.color(3, 0, 0.8, 0.09) == white)
    #expect(block.color(0, 0, 0.05, 0.02) == p.selection && block.color(1, 0, 0.05, 0.02) == white)
    #expect(try look("bar", focused: true).color(2, 0, 0.03, 0.02) == p.cursor && look("underline", focused: true).color(3, 0, 0.5, 0.98) == p.cursor)
    // Nothing is drawn outside of the columns asked for.
    let part = try Canvas(["\(e)0;41mabcdef"], cols: 6) { l, _ in l.columns = 2..<4 }
    #expect(part.color(1, 0) == white && part.color(2, 0, 0.05, 0.02) == p.sixteen[1] && part.color(4, 0) == white)
}

@Test func coloursAreSeenOnBothPhones() {
    typealias RGB = TerminalPalette.RGB
    func style(_ fg: TerminalColor, _ bg: TerminalColor = .standard, _ a: CellStyle.Attributes = []) -> CellStyle {
        var s = CellStyle()
        (s.foreground, s.background, s.attributes) = (fg, bg, a)
        return s
    }
    let p = TerminalPalette.light
    #expect(p.rgb(.indexed(196), standard: white) == RGB(0xff0000) && p.rgb(.indexed(236), standard: white) == RGB(0x303030))
    #expect(p.rgb(.indexed(16), standard: white) == RGB(0) && p.rgb(.indexed(255), standard: white) == RGB(0xeeeeee) && p.rgb(.indexed(9), standard: white) == p.sixteen[9])
    #expect(p.colors(style(.rgb(20, 40, 200))).text == RGB(20, 40, 200), "a colour that is seen stays")
    #expect(p.colors(style(.rgb(255, 255, 255))).text.contrast(white) >= 2.5)
    #expect(TerminalPalette.dark.colors(style(.rgb(10, 10, 10))).text.contrast(RGB(0)) >= 2.5)
    #expect(p.colors(style(.rgb(255, 255, 255), .rgb(250, 250, 250))).text == white, "on its own background it is the program's choice")
    let r = p.colors(style(.palette(1), .standard, .reverse))
    #expect(r.back == p.sixteen[1] && r.text == p.background)
    for (name, one) in [("light", p), ("dark", TerminalPalette.dark)] {
        #expect(one.sixteen.count == 16 && one.foreground.contrast(one.background) > 12, "\(name)")
        for i in 1..<7 { #expect(one.sixteen[i].contrast(one.background) > 4.5, "\(name) \(i)") }
    }
}
