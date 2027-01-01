import CoreGraphics
import CoreText
import Foundation

#if canImport(UIKit)
import UIKit
private typealias PlatformFont = UIFont
#else
import AppKit
private typealias PlatformFont = NSFont
#endif

/// The sizes of the text, as Dynamic Type gives them. A layout is made for
/// one style and one width, and holds no colour, so that a change between
/// light and dark needs no new one.
struct Style: Hashable, Sendable {
    var body: CGFloat = 17
    /// Steps, plans and notes.
    var sub: CGFloat = 15
    var small: CGFloat = 13
    var mono: CGFloat = 13
    var output: CGFloat = 12
    /// At the accessibility sizes what stands at the right goes below.
    var stacked = false

    #if canImport(UIKit)
    init(_ traits: UITraitCollection) {
        func size(_ s: UIFont.TextStyle, _ n: CGFloat) -> CGFloat { UIFontMetrics(forTextStyle: s).scaledValue(for: n, compatibleWith: traits) }
        body = size(.body, 17)
        sub = size(.subheadline, 15)
        small = size(.footnote, 13)
        mono = size(.footnote, 13)
        output = size(.caption1, 12)
        stacked = traits.preferredContentSizeCategory.isAccessibilityCategory
    }
    #endif
    init() {}
}

/// What a stretch of text is, for its colour.
enum Role: Int, Sendable { case ink, muted, fault, line, link }

enum Face: Hashable, Sendable { case regular, medium, semibold, bold, italic, boldItalic, mono, monoBold }

/// The fonts of a style. Made once and only read.
final class Fonts: @unchecked Sendable {
    private var made: [Key: CTFont] = [:]
    private struct Key: Hashable { var face: Face; var size: CGFloat }

    /// Called by the engine alone, one call at a time.
    func font(_ face: Face, _ size: CGFloat) -> CTFont {
        let key = Key(face: face, size: size)
        if let f = made[key] { return f }
        let f: PlatformFont = switch face {
        case .regular: .systemFont(ofSize: size)
        case .medium: .systemFont(ofSize: size, weight: .medium)
        case .semibold: .systemFont(ofSize: size, weight: .semibold)
        case .bold: .systemFont(ofSize: size, weight: .bold)
        case .italic, .boldItalic: Self.italic(size, bold: face == .boldItalic)
        case .mono: .monospacedSystemFont(ofSize: size, weight: .regular)
        case .monoBold: .monospacedSystemFont(ofSize: size, weight: .semibold)
        }
        made[key] = f as CTFont
        return f as CTFont
    }

    private static func italic(_ size: CGFloat, bold: Bool) -> PlatformFont {
        let base = PlatformFont.systemFont(ofSize: size, weight: bold ? .bold : .regular)
        #if canImport(UIKit)
        return base.fontDescriptor.withSymbolicTraits(bold ? [.traitItalic, .traitBold] : .traitItalic).map { UIFont(descriptor: $0, size: size) } ?? base
        #else
        return NSFont(descriptor: base.fontDescriptor.withSymbolicTraits(bold ? [.italic, .bold] : .italic), size: size) ?? base
        #endif
    }
}

/// A row, laid out: everything drawing needs, in points from the row's top
/// left corner. The CoreText lines are never changed after they are made,
/// which is what lets them cross threads.
struct RowLayout: @unchecked Sendable {
    var height: CGFloat = 0
    var lines: [Line] = []
    var shapes: [Shape] = []
    var links: [Link] = []
    var images: [CGRect] = []
    var caret: CGRect?
    /// The centre of the mark, and its size against the box.
    var markAt: CGPoint?
    var markScale: CGFloat = 1
    /// Small marks of a plan.
    var small: [(Mark, CGPoint, CGFloat)] = []
    /// Beside a line that folds: its centre, and whether it is open.
    var chevron: (CGPoint, open: Bool)?
    /// The branch to an agent: where it reaches the mark.
    var branch: CGPoint?
    /// The text of the row, for VoiceOver and for copying.
    var spoken = ""

    struct Line {
        var line: CTLine
        /// Where the baseline begins.
        var at: CGPoint
        var width: CGFloat
    }

    struct Shape {
        var rect: CGRect
        var fill: Fill
        var radius: CGFloat = 0
        /// A line of this width along the inside of the edge, or filled.
        var stroke: CGFloat = 0
    }

    enum Fill { case raised, rail, hair, added, removed }

    struct Link: Hashable {
        var rect: CGRect
        var url: URL
    }
}

/// Lays rows out. Used by one thread at a time (`TranscriptEngine`).
struct Typesetter {
    let style: Style
    let width: CGFloat
    private let fonts = Fonts()

    init(style: Style, width: CGFloat) {
        self.style = style
        self.width = width
    }

    static let role = NSAttributedString.Key("devtools.role")
    static let mark = NSAttributedString.Key("devtools.code")
    static let struck = NSAttributedString.Key("devtools.struck")
    static let link = NSAttributedString.Key("devtools.link")

    struct Run {
        var text: String
        var face: Face = .regular
        var size: CGFloat
        var role: Role = .ink
        var code = false
        var struck = false
        var link: URL?
    }

    /// The text column.
    private var right: CGFloat { min(width - Gutter.trailing, Gutter.text + Gutter.measure) }
    private var left: CGFloat { Gutter.text }
    private var column: CGFloat { max(right - left, 40) }

    private func leading(_ size: CGFloat) -> CGFloat {
        // The leadings of the design at its sizes: 22 for 17, 20 for 15,
        // 18 for 13, 17 for 12.
        (size * (size >= 17 ? 1.294 : size >= 15 ? 1.333 : 1.385)).rounded()
    }

    // Flowing text.

    struct Flow {
        var lines: [RowLayout.Line] = []
        var links: [RowLayout.Link] = []
        var height: CGFloat = 0
        /// The end of the last line.
        var end = CGPoint.zero
        var widest: CGFloat = 0
        var cut = false
    }

    func flow(_ runs: [Run], x: CGFloat, y: CGFloat, width: CGFloat, leading: CGFloat, most: Int = 0, hang: CGFloat = 0) -> Flow {
        var out = Flow()
        let text = NSMutableAttributedString()
        for r in runs where !r.text.isEmpty {
            var a: [NSAttributedString.Key: Any] = [
                NSAttributedString.Key(kCTFontAttributeName as String): fonts.font(r.face, r.size),
                NSAttributedString.Key(kCTForegroundColorFromContextAttributeName as String): true,
                Self.role: r.role.rawValue,
            ]
            if r.code { a[Self.mark] = true }
            if r.struck { a[Self.struck] = true }
            if let l = r.link { a[Self.link] = l }
            text.append(NSAttributedString(string: r.text, attributes: a))
        }
        out.end = CGPoint(x: x, y: y + leading / 2)
        guard text.length > 0 else {
            out.height = leading
            return out
        }
        let hasLinks = runs.contains { $0.link != nil }
        let string = text.string as NSString
        var from = 0
        outer: while from <= string.length {
            // A paragraph at a time: a line feed ends one.
            let feed = string.range(of: "\n", range: NSRange(location: from, length: string.length - from)).location
            let end = feed == NSNotFound ? string.length : feed
            if end == from {
                out.height += leading
                out.end = CGPoint(x: x, y: y + out.height - leading / 2)
            } else {
                let part = text.attributedSubstring(from: NSRange(location: from, length: end - from))
                let setter = CTTypesetterCreateWithAttributedString(part)
                var at = 0
                while at < part.length {
                    let indent = at == 0 ? 0 : hang
                    var n = CTTypesetterSuggestLineBreak(setter, at, Double(width - indent))
                    if n <= 0 { n = 1 }
                    var line = CTTypesetterCreateLine(setter, CFRange(location: at, length: n))
                    let lastAllowed = most > 0 && out.lines.count == most - 1
                    if lastAllowed, at + n < part.length || end < string.length {
                        let rest = CTTypesetterCreateLine(setter, CFRange(location: at, length: part.length - at))
                        let token = CTLineCreateWithAttributedString(NSAttributedString(string: "…", attributes: part.attributes(at: at, effectiveRange: nil)))
                        if let t = CTLineCreateTruncatedLine(rest, Double(width - indent) - (at + n < part.length ? 0 : 14), .end, token) { line = t }
                        out.cut = true
                    }
                    var ascent: CGFloat = 0, descent: CGFloat = 0, gap: CGFloat = 0
                    let w = CTLineGetTypographicBounds(line, &ascent, &descent, &gap) - CTLineGetTrailingWhitespaceWidth(line)
                    let base = CGPoint(x: x + indent, y: y + out.height + ((leading - ascent - descent) / 2 + ascent).rounded())
                    out.lines.append(.init(line: line, at: base, width: w))
                    if hasLinks { links(line, base, leading, y + out.height, &out.links) }
                    out.widest = max(out.widest, w + indent)
                    out.height += leading
                    out.end = CGPoint(x: base.x + w, y: y + out.height - leading / 2)
                    if lastAllowed, out.cut { break outer }
                    at += n
                    if most > 0, out.lines.count == most { if at < part.length || end < string.length { out.cut = true }; break outer }
                }
            }
            if feed == NSNotFound { break }
            from = feed + 1
        }
        return out
    }

    private func links(_ line: CTLine, _ at: CGPoint, _ leading: CGFloat, _ top: CGFloat, _ out: inout [RowLayout.Link]) {
        for run in CTLineGetGlyphRuns(line) as! [CTRun] {
            guard let url = (CTRunGetAttributes(run) as NSDictionary)[Self.link] as? URL else { continue }
            var first = CGPoint.zero
            CTRunGetPositions(run, CFRange(location: 0, length: 1), &first)
            let w = CTRunGetTypographicBounds(run, CFRange(location: 0, length: 0), nil, nil, nil)
            out.append(.init(rect: CGRect(x: at.x + first.x, y: top, width: w, height: leading), url: url))
        }
    }

    private func runs(_ i: [Markdown.Inline], _ size: CGFloat, face: Face = .regular, role: Role = .ink) -> [Run] {
        i.map { s in
            var r = Run(text: s.text, face: face, size: size, role: role)
            if s.code {
                r.face = s.bold ? .monoBold : .mono
                r.size = (size * 0.88).rounded()
                r.code = true
            } else if s.bold || face == .semibold || face == .bold {
                r.face = s.italic ? .boldItalic : face == .regular ? .semibold : face
            } else if s.italic {
                r.face = .italic
            }
            r.struck = s.struck
            if let l = s.link {
                r.link = l
                r.role = .link
            }
            return r
        }
    }

    // Rows.

    func layout(_ row: Row) -> RowLayout {
        var l = RowLayout()
        let top: CGFloat = row.first ? 11 : 0
        let bottom: CGFloat = row.last ? 11 : 4
        var y = top
        let body = leading(style.body)
        var first = body

        func put(_ f: Flow) {
            l.lines += f.lines
            l.links += f.links
            y += f.height
        }

        switch row.part {
        case .you(let text):
            put(flow([Run(text: text, face: .semibold, size: style.body)], x: left, y: y, width: column, leading: body))
            l.spoken = text
        case .text(let b): block(b, &l, &y)
        case .growing(let b):
            let end = block(b, &l, &y)
            var at = CGPoint(x: end.x + 2, y: end.y)
            if at.x + 9 > right { at = CGPoint(x: left, y: end.y + body) ; y += body }
            l.caret = CGRect(x: at.x, y: at.y - style.body * 0.53, width: 9, height: style.body * 1.06)
        case .code(let text, let isTop, let isBottom):
            y += isTop ? 4 : 0
            let start = y
            if isTop { y += 9 }
            let lead = (style.mono * 1.46).rounded()
            put(flow([Run(text: text.isEmpty ? " " : text, face: .mono, size: style.mono)], x: left + 11, y: y, width: column - 22, leading: lead, hang: style.mono * 1.2))
            if isBottom { y += 9 }
            l.shapes.append(.init(rect: CGRect(x: left, y: isTop ? start : -20, width: column, height: (isBottom ? y : y + 20) - (isTop ? start : -20)), fill: .rail, radius: 10, stroke: 1))
            l.spoken = text
            height(&l, y, isBottom ? bottom : 0, nil)
            return l
        case .output(let text, let wraps):
            if !row.last { first = 0 }
            let lead = leading(style.output)
            if wraps {
                put(flow([Run(text: text, face: .mono, size: style.output, role: .muted)], x: left, y: y, width: column, leading: lead, hang: style.output * 1.2))
            } else {
                for part in text.split(separator: "\n", omittingEmptySubsequences: false) {
                    put(flow([Run(text: String(part), face: .mono, size: style.output, role: .muted)], x: left, y: y, width: column, leading: lead, most: 1))
                }
            }
            l.spoken = text
        case .step(let s): step(s, &l, &y)
        case .summary(let text, let time, let open):
            note(time, &l, y)
            let f = flow([Run(text: text, size: style.sub, role: .muted)], x: left, y: y, width: style.stacked ? column : column - 64, leading: body)
            l.lines += f.lines
            l.chevron = (CGPoint(x: f.end.x + 14, y: f.end.y), open)
            y += f.height
            if style.stacked, !time.isEmpty { put(flow([Run(text: time, size: style.small, role: .muted)], x: left, y: y, width: column, leading: leading(style.small))) }
            l.spoken = text + (time.isEmpty ? "" : ", " + time)
        case .title(let text):
            put(flow([Run(text: text, face: .semibold, size: style.sub)], x: left, y: y, width: column, leading: body))
            l.spoken = text
        case .planStep(let text, let mark):
            let lead = body
            let f = flow([Run(text: text, size: style.sub, role: mark == .working ? .ink : .muted)], x: left + 20, y: y, width: column - 20, leading: lead)
            l.small = [(mark, CGPoint(x: left + 7, y: y + lead / 2), mark == .done || mark == .failed ? 0.62 : 0.6)]
            put(f)
            l.spoken = mark.word + ", " + text
        case .agent(let s, _):
            let branch = row.mark == nil
            let x = branch ? left + 31 : left
            let w = right - x
            let f = flow([Run(text: s.verb, face: .semibold, size: style.body)], x: x, y: y, width: style.stacked ? w : w - 56, leading: body, most: 2)
            note(s.note, &l, y)
            if branch {
                l.branch = CGPoint(x: left + 9, y: y + body / 2)
                l.small = [(s.mark, CGPoint(x: left + 9, y: y + body / 2), 0.9)]
            }
            put(f)
            if !s.detail.isEmpty { put(flow([Run(text: s.detail, size: style.sub, role: .muted)], x: x, y: y, width: w, leading: leading(style.sub), most: 2)) }
            if style.stacked, !s.note.isEmpty { put(flow([Run(text: s.note, size: style.small, role: .muted)], x: x, y: y, width: w, leading: leading(style.small))) }
            l.spoken = [s.verb, s.mark == .done && !branch ? "" : s.mark.word, s.detail, s.note].filter { !$0.isEmpty }.joined(separator: ", ")
            if branch { y += 6 }
        case .answer(let question, let answer):
            put(flow([Run(text: question, size: style.sub, role: .muted)], x: left, y: y, width: column, leading: leading(style.sub)))
            put(flow([Run(text: answer, face: .semibold, size: style.body)], x: left, y: y, width: column, leading: body))
            first = leading(style.sub)
            l.spoken = question + " Answer: " + answer
        case .diff(let rows): diff(rows, &l, &y)
        case .images(let count):
            let side: CGFloat = 64
            for n in 0..<min(count, 16) {
                let per = max(Int((column + 8) / (side + 8)), 1)
                l.images.append(CGRect(x: left + CGFloat(n % per) * (side + 8), y: y + CGFloat(n / per) * (side + 8), width: side, height: side))
            }
            y = (l.images.last?.maxY ?? y) + 4
            first = side
            l.spoken = Words.count(count, "photo")
        case .note(let text):
            first = leading(style.sub)
            put(flow([Run(text: text, size: style.sub, role: .muted)], x: left, y: y, width: column, leading: first))
            l.spoken = text
        case .button(let text):
            // The touch target of the row is 44 points high.
            put(flow([Run(text: text, face: .semibold, size: style.sub)], x: left, y: y + 6, width: column, leading: leading(style.sub)))
            y = max(y + 12, 40)
            l.spoken = text
        }
        height(&l, y, bottom, row.mark == nil ? nil : top + first / 2)
        return l
    }

    private func height(_ l: inout RowLayout, _ y: CGFloat, _ bottom: CGFloat, _ mark: CGFloat?) {
        l.height = (y + bottom).rounded(.up)
        if let m = mark {
            l.markAt = CGPoint(x: Gutter.x, y: m)
            // The marks grow a little with the text; the line stays where it is.
            l.markScale = min(max(style.body / 17, 1), 1.3)
        }
    }

    /// At the right end of the first line, unless the text is large.
    private func note(_ text: String, _ l: inout RowLayout, _ y: CGFloat) {
        guard !text.isEmpty, !style.stacked else { return }
        var f = flow([Run(text: text, size: style.small, role: .muted)], x: 0, y: y, width: column / 2, leading: leading(style.body), most: 1)
        for i in f.lines.indices { f.lines[i].at.x = right - f.widest }
        l.lines += f.lines
    }

    private func step(_ s: Row.Step, _ l: inout RowLayout, _ y: inout CGFloat) {
        let lead = leading(style.body)
        l.spoken = [s.verb, s.object, s.note].filter { !$0.isEmpty }.joined(separator: ", ")
        if style.stacked {
            for r in [Run(text: s.verb, face: .semibold, size: style.sub), Run(text: s.object, face: s.mono ? .mono : .regular, size: style.mono, role: .muted), Run(text: s.note, size: style.small, role: .muted)] where !r.text.isEmpty {
                let f = flow([r], x: left, y: y, width: column, leading: r.face == .semibold ? lead : leading(r.size), most: 4)
                l.lines += f.lines
                y += f.height
            }
            return
        }
        let before = l.lines.count
        note(s.note, &l, y)
        let noted = l.lines.count > before ? right - l.lines[before].at.x + 8 : 0
        let verb = flow([Run(text: s.verb, face: .semibold, size: style.sub)], x: left, y: y, width: column * 0.7, leading: lead, most: 1)
        l.lines += verb.lines
        let x = left + verb.widest + 8
        if !s.object.isEmpty, right - noted - x > 24 {
            var f = flow([Run(text: s.object, face: s.mono ? .mono : .regular, size: s.mono ? style.mono : style.sub, role: .muted)], x: x, y: y, width: right - noted - x, leading: lead, most: 1)
            // One baseline for the three.
            if let b = verb.lines.first?.at.y { for i in f.lines.indices { f.lines[i].at.y = b } }
            l.lines += f.lines
        }
        if noted > 0, let b = verb.lines.first?.at.y { l.lines[before].at.y = b }
        y += lead
    }

    @discardableResult
    private func block(_ b: Markdown.Block, _ l: inout RowLayout, _ y: inout CGFloat) -> CGPoint {
        let body = leading(style.body)
        func put(_ f: Flow) -> CGPoint {
            l.lines += f.lines
            l.links += f.links
            y += f.height
            return f.end
        }
        func words(_ i: [Markdown.Inline]) -> String { i.map(\.text).joined() }
        switch b {
        case .paragraph(let i):
            l.spoken = words(i)
            let end = put(flow(runs(i, style.body), x: left, y: y, width: column, leading: body))
            y += 6
            return end
        case .heading(let n, let i):
            l.spoken = words(i)
            let size = n <= 1 ? style.body * 1.18 : style.body
            y += n <= 2 ? 4 : 0
            let end = put(flow(runs(i, size, face: .semibold), x: left, y: y, width: column, leading: leading(size)))
            y += 4
            return end
        case .item(let level, let marker, let done, let i):
            let x = left + CGFloat(level) * 16
            let text = done.map { $0 ? "Done: " : "Open: " } ?? ""
            l.spoken = text + words(i)
            let m = flow([Run(text: done == nil ? marker : "", size: style.body, role: .muted)], x: x, y: y, width: 60, leading: body, most: 1)
            l.lines += m.lines
            if let done { l.small.append((done ? .done : .idle, CGPoint(x: x + 7, y: y + body / 2), 0.62)) }
            let indent = max(m.widest + 8, 18)
            let end = put(flow(runs(i, style.body), x: x + indent, y: y, width: max(right - x - indent, 60), leading: body))
            return end
        case .quote(let i):
            l.spoken = words(i)
            let from = y
            let end = put(flow(runs(i, style.body, role: .muted), x: left + 14, y: y, width: column - 14, leading: body))
            l.shapes.append(.init(rect: CGRect(x: left, y: from + 2, width: 3, height: y - from - 4), fill: .rail, radius: 1.5))
            y += 6
            return end
        case .rule:
            y += 8
            l.shapes.append(.init(rect: CGRect(x: left, y: y, width: column, height: 1), fill: .hair))
            y += 9
        case .table(let rows): table(rows, &l, &y)
        case .code(let text, _):
            l.spoken = text
            let from = y
            let end = put(flow([Run(text: text, face: .mono, size: style.mono)], x: left + 11, y: y + 9, width: column - 22, leading: (style.mono * 1.46).rounded()))
            y += 18
            l.shapes.append(.init(rect: CGRect(x: left, y: from, width: column, height: y - from), fill: .rail, radius: 10, stroke: 1))
            y += 6
            return end
        }
        return CGPoint(x: left, y: y)
    }

    /// A table as columns when each gets a readable width, else each row as a
    /// short list of what its cells are.
    private func table(_ rows: [[[Markdown.Inline]]], _ l: inout RowLayout, _ y: inout CGFloat) {
        let n = rows.map(\.count).max() ?? 0
        guard n > 0 else { return }
        let head = rows[0].map { $0.map(\.text).joined() }
        let lead = leading(style.sub), gap: CGFloat = 14
        l.spoken = rows.dropFirst().map { r in r.enumerated().map { ($0.offset < head.count && !head[$0.offset].isEmpty ? head[$0.offset] + ": " : "") + $0.element.map(\.text).joined() }.joined(separator: ", ") }.joined(separator: ". ")
        let room = column - gap * CGFloat(n - 1)
        if style.stacked || n > 1 && room / CGFloat(n) < 64 {
            for r in rows.dropFirst() {
                for (c, cell) in r.enumerated() {
                    let title = c < head.count && c > 0 && !head[c].isEmpty ? [Run(text: head[c] + "  ", size: style.sub, role: .muted)] : []
                    let f = flow(title + runs(cell, style.sub, face: c == 0 ? .semibold : .regular), x: left, y: y, width: column, leading: lead)
                    l.lines += f.lines
                    l.links += f.links
                    y += f.height
                }
                y += 8
            }
            return
        }
        // Columns take what they need, and share what is left when that is
        // too much.
        var need = [CGFloat](repeating: 0, count: n)
        for (i, r) in rows.enumerated() { for (c, cell) in r.enumerated() {
            need[c] = max(need[c], flow(runs(cell, style.sub, face: i == 0 ? .semibold : .regular), x: 0, y: 0, width: 10_000, leading: lead).widest.rounded(.up) + 1)
        } }
        var wide = need
        var left = room, open = Array(0..<n)
        while !open.isEmpty {
            let share = left / CGFloat(open.count)
            let fits = open.filter { need[$0] <= share }
            if fits.isEmpty { for c in open { wide[c] = share.rounded(.down) }; break }
            for c in fits { wide[c] = need[c]; left -= need[c] }
            open.removeAll { fits.contains($0) }
        }
        for (i, r) in rows.enumerated() {
            y += 5
            var tall = lead, x = self.left
            for c in 0..<n {
                if c < r.count {
                    let f = flow(runs(r[c], style.sub, face: i == 0 ? .semibold : .regular), x: x, y: y, width: wide[c], leading: lead)
                    l.lines += f.lines
                    l.links += f.links
                    tall = max(tall, f.height)
                }
                x += wide[c] + gap
            }
            y += tall + 5
            if i + 1 < rows.count { l.shapes.append(.init(rect: CGRect(x: self.left, y: y, width: min(x - gap, right) - self.left, height: 1), fill: .hair)) }
        }
        y += 6
    }

    private func diff(_ rows: [Row.DiffRow], _ l: inout RowLayout, _ y: inout CGFloat) {
        let lead = (style.mono * 1.46).rounded(), ch = style.mono * 0.602
        for r in rows {
            let sign = switch r.op { case .add: "+"; case .remove: "−"; default: " " }
            let muted = r.op == .hunk
            let text = flow([Run(text: r.text.isEmpty ? " " : r.text, face: .mono, size: style.mono, role: muted ? .muted : .ink)], x: left + 4 + 2 * ch, y: y, width: column - 8 - 2 * ch, leading: lead, hang: 2 * ch)
            if r.op == .add || r.op == .remove {
                l.shapes.append(.init(rect: CGRect(x: left, y: y, width: column, height: text.height), fill: r.op == .add ? .added : .removed))
                l.lines += flow([Run(text: sign, face: .mono, size: style.mono)], x: left + 4, y: y, width: 20, leading: lead).lines
            }
            l.lines += text.lines
            y += text.height
        }
        l.spoken = rows.map { r in
            switch r.op { case .add: "added " + r.text; case .remove: "removed " + r.text; default: r.text }
        }.joined(separator: "\n")
    }
}
