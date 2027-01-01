import Foundation
import Wire

/// A place in the text of a pane. Lines are numbered as the server numbers
/// them, so a place stays where it is while new output comes.
public struct Place: Hashable, Comparable, Sendable {
    public var line: Int64
    public var col: Int
    public init(_ line: Int64, _ col: Int) {
        self.line = line
        self.col = col
    }
    public static func < (a: Place, b: Place) -> Bool { (a.line, a.col) < (b.line, b.col) }
}

/// What the frames of a pane say: the rows shown now, and the lines of the
/// history that came while it was scrolled.
struct Screen: Sendable {
    static let maxCols = 1000, maxRows = 500, maxKept = 4000

    private(set) var cols = 0, rows = 0
    private(set) var lines: [[Cell]] = []
    private(set) var cursor = TerminalCursor()
    private(set) var modes = TerminalModes()
    /// The number of the first line kept, and that of the first row of the
    /// live screen.
    private(set) var first: Int64 = 0, base: Int64 = 0
    /// The number of the first row of `lines`.
    private(set) var top: Int64 = 0
    private(set) var isLive = true
    /// Lines of the history do not change, so one that was seen need not
    /// come again.
    private var kept: [Int64: [Cell]] = [:]

    enum Change: Equatable {
        /// Rows of `lines`.
        case rows(IndexSet)
        case all
    }

    /// Takes a frame, whole or not at all. One that cannot be read, or that
    /// changes a screen that is not here, throws; the next whole one mends
    /// it.
    mutating func apply(_ f: Frame) throws(RowError) -> Change {
        guard (1...Self.maxCols).contains(f.cols), (1...Self.maxRows).contains(f.rows) else { throw RowError(at: 0, why: "a size out of bounds") }
        guard f.full || f.cols == cols && f.rows == rows else { throw RowError(at: 0, why: "a change of another screen") }
        var new = f.full ? [[Cell]](repeating: [], count: f.rows) : lines, touched = IndexSet()
        for l in f.lines {
            guard new.indices.contains(l.y) else { throw RowError(at: 0, why: "a row out of bounds") }
            new[l.y] = Cell.seen(try parseRow(l.s, cols: f.cols))
            touched.insert(l.y)
        }
        let top = f.top ?? f.base
        // Lines are numbered anew when they are wrapped anew, and a pane that
        // was cleared may begin again.
        if f.cols != cols || f.base < base { kept = [:] }
        let moved = top != self.top || f.first != first || f.base != base || f.modes.alt != modes.alt
        cols = f.cols
        rows = f.rows
        lines = new
        // Of the live screen: the history keeps it.
        if f.top == nil { lastText = lines.lastIndex { !$0.allSatisfy(Self.isBlank) } ?? 0 }
        cursor = f.cursor
        modes = f.modes
        first = max(0, min(f.first, f.base))
        base = f.base
        self.top = top
        isLive = f.top == nil
        for (y, line) in lines.enumerated() where top + Int64(y) < base { kept[top + Int64(y)] = line }
        if kept.count > Self.maxKept {
            // The farthest go first.
            let near = Set(kept.keys.sorted { abs($0 - top) < abs($1 - top) }.prefix(Self.maxKept / 2))
            kept = kept.filter { near.contains($0.key) }
        }
        if let oldest = kept.keys.min(), oldest < first { kept = kept.filter { $0.key >= first } }
        return f.full || moved ? .all : .rows(touched)
    }

    /// The lines that can be shown: the history and the live screen, or the
    /// screen alone while a program has one of its own.
    var all: Range<Int64> { (modes.alt ? base : first)..<base + Int64(rows) }

    /// The cells of a line, nil while they have not come.
    func line(_ n: Int64) -> [Cell]? {
        let y = n - top
        if y >= 0, y < Int64(lines.count) { return lines[Int(y)] }
        return kept[n]
    }

    /// The last row with something in it, 0 when there is none.
    private(set) var lastText = 0
    private static func isBlank(_ c: Cell) -> Bool { c.text == " " && c.style.background == .standard && !c.style.attributes.contains(.reverse) }

    /// Where the cursor stands, nil while it is hidden.
    var cursorPlace: Place? {
        guard cursor.visible, (0..<cols).contains(cursor.x), (0..<rows).contains(cursor.y) else { return nil }
        return Place(base + Int64(cursor.y), cursor.x)
    }

    /// What to ask the server for, so that the lines a view shows come:
    /// `.some(nil)` for the live screen, nil when nothing has to change. The
    /// history comes first, since it is kept once it was here; a view that
    /// is higher than the pane has both only so.
    func wanted(_ shown: Range<Int64>) -> Int64?? {
        guard !modes.alt, let last = shown.last(where: { $0 >= first && $0 < base && line($0) == nil }) else {
            return isLive || shown.upperBound <= base ? .none : .some(nil)
        }
        // The view in the middle, so that a little scrolling asks for
        // nothing.
        let middle = (shown.lowerBound + shown.upperBound - Int64(rows)) / 2
        return .some(max(first, min(shown.count <= rows ? middle : last + 1 - Int64(rows), base - 1)))
    }

    // Selecting.

    /// The cells from the one of a place to the next: both of a wide one.
    private func cluster(_ p: Place) -> Range<Int> {
        guard let cells = line(p.line), cells.indices.contains(p.col) else { return p.col..<p.col + 1 }
        if cells[p.col].width == 0, p.col > 0 { return p.col - 1..<p.col + 1 }
        return p.col..<p.col + max(1, Int(cells[p.col].width))
    }

    /// The selection between two places, both included, in whole characters.
    func selection(_ a: Place, _ b: Place) -> Selection {
        let (from, to) = (min(a, b), max(a, b))
        return Selection(from: Place(from.line, cluster(from).lowerBound), to: Place(to.line, cluster(to).upperBound))
    }

    /// The word at a place, or the blank between two.
    func word(_ p: Place) -> Selection {
        guard let cells = line(p.line), p.col < cells.count else { return selection(p, p) }
        let kind = Self.kind(cells, p.col)
        var a = p.col, b = p.col
        while a > 0, Self.kind(cells, a - 1) == kind { a -= 1 }
        while b + 1 < cells.count, Self.kind(cells, b + 1) == kind { b += 1 }
        return selection(Place(p.line, a), Place(p.line, b))
    }

    /// Paths and addresses are words here: 0 blank, 1 word, 2 anything else.
    private static func kind(_ cells: [Cell], _ col: Int) -> Int {
        let c = cells[col].width == 0 && col > 0 ? cells[col - 1] : cells[col]
        guard let s = c.text.unicodeScalars.first, s != " " else { return 0 }
        return s.properties.isAlphabetic || s.properties.numericType != nil || "_-./~:@%+#?=&".unicodeScalars.contains(s) ? 1 : 2
    }

    /// The text of a selection, as far as its lines are here. Blanks at the
    /// end of a line are not text.
    func text(_ s: Selection) -> String {
        let (a, b) = (max(s.from.line, all.lowerBound), min(s.to.line, all.upperBound - 1))
        guard a <= b else { return "" }
        return (a...b).map { n in
            let cells = line(n) ?? [], cols = s.columns(n, cols)
            let part = cells[min(cols.lowerBound, cells.count)..<min(cols.upperBound, cells.count)].map(\.text).joined()
            // Inside a line they are.
            return cols.upperBound < cells.count ? part : String(part.reversed().drop { $0 == " " }.reversed())
        }.joined(separator: "\n")
    }

    /// The address under a place, "" for none: that of a link the program
    /// made, or one that is written there.
    func link(_ p: Place) -> String {
        guard let cells = line(p.line), cells.indices.contains(p.col) else { return "" }
        return cells[p.col].style.link.isEmpty ? written(p) : cells[p.col].style.link
    }

    /// The addresses in some lines, each once.
    func links(_ shown: Range<Int64>) -> [String] {
        var out: [String] = []
        for n in shown {
            for col in (line(n) ?? []).indices {
                let l = link(Place(n, col))
                if !l.isEmpty, out.last != l, !out.contains(l) { out.append(l) }
            }
        }
        return out
    }

    /// The web address a place is in, across the lines it fills.
    private func written(_ p: Place) -> String {
        func sign(_ n: Int64, _ col: Int) -> Character? {
            guard let cells = line(n), cells.indices.contains(col), let c = cells[col].text.unicodeScalars.first, cells[col].text.unicodeScalars.count == 1,
                c.value > 0x20, c.value < 0x7f, !"\"<>`|\\^{}".unicodeScalars.contains(c)
            else { return nil }
            return Character(c)
        }
        guard let here = sign(p.line, p.col) else { return "" }
        var text = [here], at = 0, (n, col) = (p.line, p.col)
        // No address is longer than this, and not every row is one.
        while at < 2000 {
            (n, col) = col > 0 ? (n, col - 1) : (n - 1, cols - 1)
            guard let c = sign(n, col) else { break }
            text.append(c)
            at += 1
        }
        text.reverse()
        (n, col) = (p.line, p.col)
        while text.count < 4000 {
            (n, col) = col + 1 < cols ? (n, col + 1) : (n + 1, 0)
            guard let c = sign(n, col) else { break }
            text.append(c)
        }
        let all = String(text)
        for r in [all.range(of: "https://", options: .backwards, range: all.startIndex..<all.index(all.startIndex, offsetBy: min(at + 8, all.count))),
                  all.range(of: "http://", options: .backwards, range: all.startIndex..<all.index(all.startIndex, offsetBy: min(at + 7, all.count)))] {
            guard let r else { continue }
            var address = all[r.lowerBound...]
            while let last = address.last, ".,;:!?'*".contains(last) || last == ")" && !address.contains("(") || last == "]" && !address.contains("[") { address.removeLast() }
            let from = all.distance(from: all.startIndex, to: r.lowerBound)
            if (from..<from + address.count).contains(at), address.count > 8 { return String(address) }
        }
        return ""
    }
}

/// Selected text: from a cell to before another, through whole lines between.
struct Selection: Hashable, Sendable {
    var from: Place
    /// `col` is the first cell that is not selected.
    var to: Place

    /// The columns of a line that are selected, empty for none.
    func columns(_ line: Int64, _ cols: Int) -> Range<Int> {
        guard (from.line...to.line).contains(line) else { return 0..<0 }
        let a = line == from.line ? from.col : 0, b = line == to.line ? to.col : max(cols, a)
        return min(a, b)..<b
    }
}
