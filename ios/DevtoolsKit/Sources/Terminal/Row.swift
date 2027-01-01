import Foundation

/// A colour as a program chose it: the terminal's own, one of the sixteen
/// of its palette, one of the 256, or an exact one.
public enum TerminalColor: Hashable, Sendable {
    case standard
    case palette(UInt8)
    case indexed(UInt8)
    case rgb(UInt8, UInt8, UInt8)
}

/// How a cell looks.
public struct CellStyle: Hashable, Sendable {
    public struct Attributes: OptionSet, Hashable, Sendable {
        public let rawValue: UInt8
        public init(rawValue: UInt8) { self.rawValue = rawValue }
        public static let bold = Attributes(rawValue: 1), faint = Attributes(rawValue: 2), italic = Attributes(rawValue: 4)
        public static let blink = Attributes(rawValue: 8), reverse = Attributes(rawValue: 16), conceal = Attributes(rawValue: 32)
        public static let strike = Attributes(rawValue: 64)
    }
    /// The numbers of the wire: 4 alone is single.
    public enum Underline: UInt8, Sendable { case none, single, double, curly, dotted, dashed }

    public var attributes: Attributes = []
    public var underline = Underline.none
    public var foreground = TerminalColor.standard
    public var background = TerminalColor.standard
    public var underlineColor = TerminalColor.standard
    /// The address of a link, "" for none.
    public var link = ""
    public init() {}
}

/// One cell of a row. A wide character is a cell of width 2 and after it one
/// with no text and width 0, in the same style.
public struct Cell: Hashable, Sendable {
    public var text: String
    public var width: UInt8
    public var style: CellStyle
    public init(_ text: String, width: UInt8 = 1, style: CellStyle = CellStyle()) {
        self.text = text
        self.width = width
        self.style = style
    }
    static let blank = Cell(" ")

    /// What the program conceals (SGR 8) as blanks in the same places. It is
    /// not seen, so nothing reads it either: neither a copy, which a program
    /// could put a command into, nor VoiceOver, a link or the map.
    static func seen(_ row: [Cell]) -> [Cell] {
        guard row.contains(where: { $0.style.attributes.contains(.conceal) }) else { return row }
        return row.map { c in
            guard c.style.attributes.contains(.conceal) else { return c }
            var blank = Cell(" ", style: c.style)
            blank.style.link = ""
            return blank
        }
    }
}

/// A row that is not of the grammar. It says where and which rule, never
/// what the row held.
public struct RowError: Error, Hashable, Sendable {
    public var at: Int
    public var why: String
}

/// Reads a row of a frame as `Parse` of internal/client/rowfilter does: the
/// grammar there and nothing else, so no other sequence a program sent can
/// do anything here. What is after the last cell is blank.
public func parseRow(_ row: String, cols: Int) throws(RowError) -> [Cell] {
    var parser = RowParser(Array(row.utf8), cols: cols)
    return try parser.run()
}

struct RowParser {
    static let maxRow = 128 << 10, maxLink = 2048

    private let s: [UInt8]
    private let cols: Int
    private var i = 0
    private var style = CellStyle()
    private var cells: [Cell] = []
    private var width = 0
    /// Where the last cluster begins: the row may be cut there once.
    private var last = 0

    init(_ bytes: [UInt8], cols: Int) {
        s = bytes
        self.cols = max(cols, 0)
    }

    mutating func run() throws(RowError) -> [Cell] {
        guard s.count <= Self.maxRow else { throw RowError(at: Self.maxRow, why: "longer than the limit") }
        while i < s.count {
            if s[i] == 0x1b { try escape() } else { try text() }
        }
        // The two sides can measure one cluster differently; that one is cut
        // off. Anything wider was refused before.
        if width > cols { cells.removeSubrange(last...) }
        return cells
    }

    private mutating func escape() throws(RowError) {
        let start = i
        guard i + 1 < s.count else { throw RowError(at: start, why: "ESC at the end of the row") }
        i += 2
        switch s[i - 1] {
        case UInt8(ascii: "["): try sgr(start)
        case UInt8(ascii: "]"): try link(start)
        default: throw RowError(at: start, why: "an escape sequence other than SGR and OSC 8")
        }
    }

    /// Every SGR starts from the plain style; the link stays.
    private mutating func sgr(_ start: Int) throws(RowError) {
        guard take("0") else { throw RowError(at: start, why: "an SGR that does not start with 0") }
        var new = CellStyle()
        new.link = style.link
        while true {
            guard i < s.count else { throw RowError(at: start, why: "an SGR without its end") }
            i += 1
            if s[i - 1] == UInt8(ascii: "m") { break }
            guard s[i - 1] == UInt8(ascii: ";") else { throw RowError(at: i - 1, why: "a byte in an SGR outside the grammar") }
            let at = i
            guard let f = field(), attribute(f, &new) else { throw RowError(at: at, why: "an SGR attribute outside the list") }
        }
        style = new
    }

    private func ends(_ j: Int) -> Bool { j < s.count && (s[j] == UInt8(ascii: ";") || s[j] == UInt8(ascii: "m")) }
    private static func isDigit(_ b: UInt8) -> Bool { (0x30...0x39).contains(b) }

    private mutating func field() -> ArraySlice<UInt8>? {
        var j = i
        while j < s.count, j - i < 4, Self.isDigit(s[j]) || s[j] == UInt8(ascii: ":") { j += 1 }
        guard j > i, ends(j) else { return nil }
        defer { i = j }
        return s[i..<j]
    }

    private mutating func attribute(_ f: ArraySlice<UInt8>, _ st: inout CellStyle) -> Bool {
        switch String(decoding: f, as: UTF8.self) {
        case "1": st.attributes.insert(.bold)
        case "2": st.attributes.insert(.faint)
        case "3": st.attributes.insert(.italic)
        case "5": st.attributes.insert(.blink)
        case "7": st.attributes.insert(.reverse)
        case "8": st.attributes.insert(.conceal)
        case "9": st.attributes.insert(.strike)
        case "4": st.underline = .single
        case "4:2": st.underline = .double
        case "4:3": st.underline = .curly
        case "4:4": st.underline = .dotted
        case "4:5": st.underline = .dashed
        case "38": return extended(&st.foreground)
        case "48": return extended(&st.background)
        case "58": return extended(&st.underlineColor)
        case let word:
            // The sixteen, written without a sign or a leading zero.
            guard let n = UInt8(word), String(n) == word else { return false }
            switch n {
            case 30...37: st.foreground = .palette(n - 30)
            case 90...97: st.foreground = .palette(n - 82)
            case 40...47: st.background = .palette(n - 40)
            case 100...107: st.background = .palette(n - 92)
            default: return false
            }
        }
        return true
    }

    private mutating func extended(_ c: inout TerminalColor) -> Bool {
        if take(";5;") {
            guard let n = number() else { return false }
            c = .indexed(n)
            return true
        }
        guard take(";2;"), let r = number(), take(";"), let g = number(), take(";"), let b = number() else { return false }
        c = .rgb(r, g, b)
        return true
    }

    /// One to three digits, at most 255.
    private mutating func number() -> UInt8? {
        var v = 0, j = i
        while j < s.count, j - i < 3, Self.isDigit(s[j]) {
            v = v * 10 + Int(s[j] - 0x30)
            j += 1
        }
        guard j > i, v <= 255, ends(j) else { return nil }
        i = j
        return UInt8(v)
    }

    private mutating func link(_ start: Int) throws(RowError) {
        guard take("8;;") else { throw RowError(at: start, why: "an OSC other than 8, or OSC 8 with parameters") }
        var j = i
        while j < s.count, (0x21...0x7e).contains(s[j]) { j += 1 }
        guard j - i <= Self.maxLink else { throw RowError(at: i, why: "a link longer than 2048 bytes") }
        guard j + 1 < s.count, s[j] == 0x1b, s[j + 1] == UInt8(ascii: "\\") else {
            throw RowError(at: j, why: "a link with a byte outside its set, or without its end")
        }
        style.link = String(decoding: s[i..<j], as: UTF8.self)
        i = j + 2
    }

    private mutating func text() throws(RowError) {
        var j = i, plain = true
        while j < s.count, s[j] != 0x1b {
            if s[j] < 0x20 || s[j] == 0x7f { throw RowError(at: j, why: "a control character") }
            // U+0080 to U+009F are C2 80 to C2 9F.
            if s[j] == 0xc2, j + 1 < s.count, s[j + 1] < 0xa0 { throw RowError(at: j, why: "a C1 control character") }
            if s[j] >= 0x80 { plain = false }
            j += 1
        }
        let run = s[i..<j]
        if plain {
            for b in run { try cell(Self.ascii[Int(b)], 1) }
        } else {
            guard let text = String(validating: run, as: UTF8.self) else { throw RowError(at: i, why: "invalid UTF-8") }
            for c in clusters(text) {
                let w = cellWidth(c)
                // A cluster without a width would be a cell the server never
                // sends: the two tables disagree on it.
                try w == 0 ? cell("\u{FFFD}", 1) : cell(c, w)
            }
        }
        i = j
    }

    private static let ascii: [String] = (0..<128).map { String(UnicodeScalar(UInt8($0))) }

    private mutating func cell(_ text: String, _ w: Int) throws(RowError) {
        // Only the last cluster may go beyond the edge.
        guard width <= cols else { throw RowError(at: i, why: "cells wider than the pane") }
        last = cells.count
        cells.append(Cell(text, width: UInt8(w), style: style))
        if w == 2 { cells.append(Cell("", width: 0, style: style)) }
        width += w
    }

    private mutating func take(_ word: StaticString) -> Bool {
        let n = word.utf8CodeUnitCount
        guard s.count - i >= n, word.withUTF8Buffer({ w in (0..<n).allSatisfy { s[i + $0] == w[$0] } }) else { return false }
        i += n
        return true
    }
}

/// The clusters of a text as the desktop divides it. Swift's characters are
/// those, but for the conjuncts of scripts that Unicode added to the rule
/// after the tables of this system were made (Burmese, Khmer).
func clusters(_ text: String) -> [String] {
    var out: [String] = []
    out.reserveCapacity(text.utf8.count)
    for c in text {
        if let first = c.unicodeScalars.first, first.value >= 0x900, let before = out.last, holds(consonants, first.value), awaitsConsonant(before) {
            out[out.count - 1] += String(c)
        } else {
            out.append(String(c))
        }
    }
    return out
}

/// Whether a cluster ends with a consonant and a linker, and marks among
/// them.
private func awaitsConsonant(_ cluster: String) -> Bool {
    var linked = false
    for s in cluster.unicodeScalars.reversed() {
        if holds(consonants, s.value) { return linked }
        if holds(linkers, s.value) { linked = true } else if !s.properties.isGraphemeExtend, s.value != 0x200D { return false }
    }
    return false
}

/// How many cells a cluster takes, 0 for one that is not seen on its own:
/// its first scalar decides, and the selector after it that asks for the
/// picture of a sign.
func cellWidth(_ cluster: String) -> Int {
    var scalars = cluster.unicodeScalars.makeIterator()
    guard let first = scalars.next() else { return 0 }
    let second = scalars.next()
    if second == nil, first.isASCII { return 1 }
    if holds(twoCells, first.value) || second?.value == 0xFE0F { return 2 }
    return holds(noCells, first.value) ? 0 : 1
}

/// The cells of any text, as for the place of what is being composed.
func textWidth(_ text: String) -> Int { clusters(text).reduce(0) { $0 + cellWidth($1) } }

private func holds(_ ranges: [(UInt32, UInt32)], _ v: UInt32) -> Bool {
    var low = 0, high = ranges.count
    while low < high {
        let mid = (low + high) / 2
        if ranges[mid].1 < v { low = mid + 1 } else { high = mid }
    }
    return low < ranges.count && ranges[low].0 <= v
}
