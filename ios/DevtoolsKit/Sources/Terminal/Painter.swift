import CoreGraphics
import CoreText
import Foundation

#if canImport(UIKit)
    import UIKit
#else
    import AppKit
#endif

/// Draws rows as glyph runs. Every character stands in its cell, whatever
/// font has it and however wide it is there.
@MainActor
final class Painter {
    let cell: CGSize
    private let ascent: CGFloat
    private let fonts: [CTFont]
    private var shapes: [Key: Shape] = [:]

    private struct Key: Hashable {
        var text: String
        var width: UInt8
        /// Bold 1, italic 2.
        var face: Int
    }

    /// The glyphs of a character, from the left of its cell.
    private struct Shape {
        var parts: [(font: CTFont, glyphs: [CGGlyph], at: [CGPoint])] = []
    }

    init(fontSize: CGFloat) {
        #if canImport(UIKit)
            func font(_ bold: Bool) -> CTFont { UIFont.monospacedSystemFont(ofSize: fontSize, weight: bold ? .bold : .regular) as CTFont }
        #else
            func font(_ bold: Bool) -> CTFont { NSFont.monospacedSystemFont(ofSize: fontSize, weight: bold ? .bold : .regular) as CTFont }
        #endif
        let plain = [font(false), font(true)]
        fonts = plain + plain.map { CTFontCreateCopyWithSymbolicTraits($0, 0, nil, .traitItalic, .traitItalic) ?? $0 }
        var glyph = CTFontGetGlyphWithName(plain[0], "zero" as CFString), advance = CGSize.zero
        CTFontGetAdvancesForGlyphs(plain[0], .horizontal, &glyph, &advance, 1)
        let up = CTFontGetAscent(plain[0]), down = CTFontGetDescent(plain[0]), height = (fontSize * 1.36).rounded()
        cell = CGSize(width: advance.width > 0 ? advance.width : fontSize * 0.6, height: max(height, up + down))
        ascent = (cell.height - up - down) / 2 + up
    }

    private func shape(_ text: String, _ width: UInt8, _ face: Int) -> Shape {
        let key = Key(text: text, width: width, face: face)
        if let s = shapes[key] { return s }
        let line = CTLineCreateWithAttributedString(
            NSAttributedString(string: text, attributes: [.init(kCTFontAttributeName as String): fonts[face], .init(kCTLigatureAttributeName as String): 0]))
        let room = CGFloat(width) * cell.width, wide = CTLineGetTypographicBounds(line, nil, nil, nil)
        // One too wide for its cell is made smaller, a narrow one stands in
        // the middle.
        let scale = wide > room * 1.02 ? max(0.4, room / wide) : 1
        let left = max(0, (room - wide * scale) / 2)
        var s = Shape()
        for run in CTLineGetGlyphRuns(line) as! [CTRun] {
            let n = CTRunGetGlyphCount(run)
            var glyphs = [CGGlyph](repeating: 0, count: n), at = [CGPoint](repeating: .zero, count: n)
            CTRunGetGlyphs(run, CFRange(), &glyphs)
            CTRunGetPositions(run, CFRange(), &at)
            var font = (CTRunGetAttributes(run) as NSDictionary)[kCTFontAttributeName] as! CTFont
            if scale != 1 { font = CTFontCreateCopyWithAttributes(font, CTFontGetSize(font) * scale, nil, nil) }
            s.parts.append((font, glyphs, at.map { CGPoint(x: left + $0.x * scale, y: $0.y * scale) }))
        }
        // What a program can print has no end.
        if shapes.count > 4000 { shapes = [:] }
        shapes[key] = s
        return s
    }

    struct Look {
        var palette = TerminalPalette.light
        var zoom: CGFloat = 1
        /// Pixels for a point.
        var scale: CGFloat = 1
        /// The columns to draw.
        var columns: Range<Int>
        var selected: Range<Int> = 0..<0
        /// The column of the cursor, when it is in this row.
        var cursor: Int?
        var cursorShape = "block"
        /// Whether the keyboard writes to this pane: else the cursor is an
        /// outline.
        var focused = false
    }

    /// Draws a row whose upper left corner is at `at`, in a context whose y
    /// goes down. The background was filled before.
    func draw(_ cells: [Cell], at: CGPoint, _ look: Look, _ c: CGContext) {
        let z = look.zoom, pixel = 1 / look.scale, palette = look.palette
        func snap(_ v: CGFloat) -> CGFloat { (v * look.scale).rounded() / look.scale }
        // Neighbours share their edge, so that no gap is seen between them.
        func x(_ col: Int) -> CGFloat { snap(at.x + CGFloat(col) * cell.width * z) }
        let y0 = snap(at.y), y1 = snap(at.y + cell.height * z), baseline = at.y + ascent * z
        let end = min(look.columns.upperBound, cells.count)
        // A wide character may begin before the first column.
        var first = min(look.columns.lowerBound, end)
        if first > 0, first < end, cells[first].width == 0 { first -= 1 }

        func fill(_ cols: Range<Int>, _ color: TerminalPalette.RGB) {
            c.setFillColor(color.cgColor)
            c.fill(CGRect(x: x(cols.lowerBound), y: y0, width: x(cols.upperBound) - x(cols.lowerBound), height: y1 - y0))
        }
        var i = first
        while i < end {
            let back = palette.colors(cells[i].style).back
            var j = i + 1
            while j < end, cells[j].style == cells[i].style || palette.colors(cells[j].style).back == back { j += 1 }
            if back != palette.background { fill(i..<j, back) }
            i = j
        }
        let selected = look.selected.clamped(to: look.columns)
        if !selected.isEmpty { fill(selected, palette.selection) }

        // The cursor covers the whole of a wide character.
        var cursor = 0..<0
        if let at = look.cursor {
            cursor = at..<at + 1
            if at < cells.count {
                if cells[at].width == 0, at > 0 { cursor = at - 1..<at + 1 } else if cells[at].width == 2 { cursor = at..<at + 2 }
            }
        }
        let solid = look.focused && look.cursorShape == "block"
        if solid, !cursor.isEmpty { fill(cursor, palette.cursor) }

        // The glyphs, together for each font and colour.
        struct Batch {
            var font: CTFont
            var color: TerminalPalette.RGB
            var glyphs: [CGGlyph] = []
            var at: [CGPoint] = []
        }
        var batches: [Batch] = []
        var latest: [Int: Int] = [:]
        i = first
        while i < end {
            let one = cells[i], style = one.style
            defer { i += 1 }
            guard one.width > 0, !style.attributes.contains(.conceal) else { continue }
            let (text, back) = palette.colors(style), scalar = one.text.unicodeScalars.first
            // Pictures are made of blocks in the colour of their background.
            var color = scalar.map(Boxes.isPicture) == true ? text : TerminalPalette.seen(text, on: back)
            if solid, cursor.contains(i) { color = palette.background }
            let rect = CGRect(x: x(i), y: y0, width: x(i + Int(one.width)) - x(i), height: y1 - y0)
            decorate(style, rect, color, pixel, z, baseline, palette, c)
            guard one.text != " ", let scalar else { continue }
            // A picture of kitty, which this app does not get: its place
            // stays empty.
            if scalar.value == 0x10EEEE { continue }
            if Boxes.draws(scalar) {
                c.setFillColor(color.cgColor)
                Boxes.draw(scalar, rect, pixel: pixel, c)
                continue
            }
            let face = (style.attributes.contains(.bold) ? 1 : 0) + (style.attributes.contains(.italic) ? 2 : 0)
            for part in shape(one.text, one.width, face).parts {
                var hash = Hasher()
                hash.combine(ObjectIdentifier(part.font))
                hash.combine(color)
                let key = hash.finalize()
                let k: Int
                if let known = latest[key], batches[known].font === part.font, batches[known].color == color {
                    k = known
                } else {
                    k = batches.count
                    latest[key] = k
                    batches.append(Batch(font: part.font, color: color))
                }
                batches[k].glyphs += part.glyphs
                let left = CGFloat(i) * cell.width
                batches[k].at += part.at.map { CGPoint(x: left + $0.x, y: $0.y) }
            }
        }
        if !batches.isEmpty {
            c.saveGState()
            c.translateBy(x: at.x, y: baseline)
            c.scaleBy(x: z, y: -z)
            c.textMatrix = .identity
            for b in batches {
                c.setFillColor(b.color.cgColor)
                CTFontDrawGlyphs(b.font, b.glyphs, b.at, b.glyphs.count, c)
            }
            c.restoreGState()
        }

        if !solid, !cursor.isEmpty {
            c.setFillColor(palette.cursor.cgColor)
            let r = CGRect(x: x(cursor.lowerBound), y: y0, width: x(cursor.upperBound) - x(cursor.lowerBound), height: y1 - y0), t = max(pixel, snap(1.5 * z))
            switch look.cursorShape {
            case "underline": c.fill(CGRect(x: r.minX, y: r.maxY - t, width: r.width, height: t))
            case "bar": c.fill(CGRect(x: r.minX, y: r.minY, width: t, height: r.height))
            default:
                let thin = max(pixel, snap(z))
                c.fill([
                    CGRect(x: r.minX, y: r.minY, width: r.width, height: thin), CGRect(x: r.minX, y: r.maxY - thin, width: r.width, height: thin),
                    CGRect(x: r.minX, y: r.minY, width: thin, height: r.height), CGRect(x: r.maxX - thin, y: r.minY, width: thin, height: r.height),
                ])
            }
        }
    }

    /// The lines under and through a cell.
    private func decorate(_ s: CellStyle, _ r: CGRect, _ color: TerminalPalette.RGB, _ pixel: CGFloat, _ z: CGFloat, _ baseline: CGFloat, _ palette: TerminalPalette, _ c: CGContext) {
        let t = max(pixel, (z / pixel).rounded() * pixel)
        func snap(_ v: CGFloat) -> CGFloat { (v / pixel).rounded() * pixel }
        if s.attributes.contains(.strike) {
            c.setFillColor(color.cgColor)
            c.fill(CGRect(x: r.minX, y: snap(baseline - ascent * z * 0.3), width: r.width, height: t))
        }
        // A link is seen as one, also when its program does not underline it.
        let kind = s.underline == .none && !s.link.isEmpty ? .dotted : s.underline
        guard kind != .none else { return }
        c.setFillColor(palette.rgb(s.underlineColor, standard: color).cgColor)
        let y = min(snap(baseline + 2 * z), r.maxY - t)
        switch kind {
        case .none, .single: c.fill(CGRect(x: r.minX, y: y, width: r.width, height: t))
        case .double:
            let y = min(y, r.maxY - 3 * t)
            c.fill([CGRect(x: r.minX, y: y, width: r.width, height: t), CGRect(x: r.minX, y: y + 2 * t, width: r.width, height: t)])
        case .dotted, .dashed:
            let step = r.width / (kind == .dotted ? 3 : 2)
            c.fill((0..<(kind == .dotted ? 3 : 2)).map { CGRect(x: r.minX + CGFloat($0) * step, y: y, width: step * (kind == .dotted ? 0.45 : 0.65), height: t) })
        case .curly:
            let h = min(1.5 * z, (r.maxY - t - y) / 2 + t / 2), m = min(y + h / 2, r.maxY - h - t / 2)
            c.beginPath()
            c.move(to: CGPoint(x: r.minX, y: m))
            c.addCurve(to: CGPoint(x: r.maxX, y: m), control1: CGPoint(x: r.minX + r.width / 2, y: m - 2.5 * h), control2: CGPoint(x: r.midX, y: m + 2.5 * h))
            c.setLineWidth(t)
            c.replacePathWithStrokedPath()
            c.fillPath()
        }
    }
}
