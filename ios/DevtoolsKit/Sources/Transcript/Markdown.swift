import Foundation

/// The part of Markdown that agents write, as blocks. It is foreign text:
/// nothing here loads, runs or opens anything, HTML stays text, and an image
/// becomes the words that stand for it. Every input gives some result, in
/// time linear in its length but for the bounded lookahead of inline marks.
enum Markdown {
    enum Block: Hashable, Sendable {
        case paragraph([Inline])
        case heading(Int, [Inline])
        /// `marker` is "•" or the number with its dot; `level` counts from 0.
        /// A task has `done`.
        case item(level: Int, marker: String, done: Bool?, [Inline])
        case quote([Inline])
        case code(String, language: String)
        case table([[[Inline]]])
        case rule
    }

    /// A stretch of text and how it is set.
    struct Inline: Hashable, Sendable {
        var text: String
        var bold = false
        var italic = false
        var code = false
        var struck = false
        /// As written. Only http, https and mailto are links; anything else
        /// is its text.
        var link: URL?
    }

    static func blocks(_ text: String) -> [Block] {
        var out: [Block] = []
        var para: [Substring] = []
        func flush() {
            guard !para.isEmpty else { return }
            out.append(.paragraph(inlines(para.map(trim).joined(separator: "\n"))))
            para = []
        }
        let lines = text.split(separator: "\n", omittingEmptySubsequences: false).map { $0.hasSuffix("\r") ? $0.dropLast() : $0 }
        var i = 0
        while i < lines.count {
            let line = lines[i]
            let bare = trim(line)
            i += 1
            if bare.isEmpty {
                flush()
                continue
            }
            if let fence = fence(bare) {
                flush()
                let indent = line.prefix { $0 == " " }.count
                var body: [Substring] = []
                while i < lines.count {
                    let l = lines[i]
                    i += 1
                    let b = trim(l)
                    if b.count >= fence.count, b.allSatisfy({ $0 == fence.mark }) { break }
                    body.append(l.dropFirst(min(indent, l.prefix { $0 == " " }.count)))
                }
                out.append(.code(body.joined(separator: "\n"), language: fence.language))
                continue
            }
            if let h = heading(bare) {
                flush()
                out.append(.heading(h.0, inlines(String(h.1))))
                continue
            }
            if isRule(bare) {
                flush()
                out.append(.rule)
                continue
            }
            if bare.first == "|" || (bare.contains("|") && i < lines.count && isDivider(trim(lines[i]))), i < lines.count, isDivider(trim(lines[i])) {
                flush()
                var rows = [cells(bare)]
                i += 1
                while i < lines.count, trim(lines[i]).contains("|") {
                    rows.append(cells(trim(lines[i])))
                    i += 1
                }
                out.append(.table(rows.map { $0.map { inlines($0) } }))
                continue
            }
            if bare.first == ">" {
                flush()
                var body = [trim(bare.dropFirst())]
                while i < lines.count, trim(lines[i]).first == ">" {
                    body.append(trim(trim(lines[i]).dropFirst()))
                    i += 1
                }
                out.append(.quote(inlines(body.joined(separator: "\n"))))
                continue
            }
            if let it = item(line) {
                flush()
                var body = [String(it.text)]
                // Lines that go on with the item: indented, or lazily not.
                while i < lines.count {
                    let l = lines[i]
                    let b = trim(l)
                    if b.isEmpty || item(l) != nil || fence(b) != nil || heading(b) != nil || b.first == "|" || b.first == ">" { break }
                    body.append(String(b))
                    i += 1
                }
                out.append(.item(level: min(it.indent / 2, 6), marker: it.marker, done: it.done, inlines(body.joined(separator: "\n"))))
                continue
            }
            para.append(line)
        }
        flush()
        return out
    }

    private static func trim(_ s: Substring) -> Substring {
        var s = s
        while let c = s.first, c == " " || c == "\t" { s.removeFirst() }
        while let c = s.last, c == " " || c == "\t" { s.removeLast() }
        return s
    }

    private static func fence(_ s: Substring) -> (mark: Character, count: Int, language: String)? {
        guard let mark = s.first, mark == "`" || mark == "~" else { return nil }
        let n = s.prefix { $0 == mark }.count
        guard n >= 3 else { return nil }
        let info = trim(s.dropFirst(n))
        if mark == "`", info.contains("`") { return nil }
        return (mark, n, String(info.prefix { $0 != " " }.prefix(32)))
    }

    private static func heading(_ s: Substring) -> (Int, Substring)? {
        let n = s.prefix { $0 == "#" }.count
        guard (1...6).contains(n), s.dropFirst(n).first == " " else { return nil }
        var t = trim(s.dropFirst(n))
        while t.last == "#" { t.removeLast() }
        return (n, trim(t))
    }

    private static func isRule(_ s: Substring) -> Bool {
        let c = s.filter { $0 != " " }
        guard c.count >= 3, let f = c.first, "-*_".contains(f) else { return false }
        return c.allSatisfy { $0 == f }
    }

    private static func isDivider(_ s: Substring) -> Bool {
        s.contains("-") && s.contains("|") && s.allSatisfy { "|-: \t".contains($0) }
    }

    private static func cells(_ s: Substring) -> [String] {
        var out: [String] = [], cell = "", escaped = false, code = false
        for c in s {
            if escaped {
                cell += c == "|" ? "|" : "\\" + String(c)
                escaped = false
            } else if c == "\\" {
                escaped = true
            } else if c == "|" && !code {
                out.append(cell)
                cell = ""
            } else {
                if c == "`" { code.toggle() }
                cell.append(c)
            }
        }
        if escaped { cell += "\\" }
        out.append(cell)
        if out.first?.allSatisfy({ $0 == " " }) == true { out.removeFirst() }
        if out.last?.allSatisfy({ $0 == " " }) == true { out.removeLast() }
        return out.prefix(24).map { $0.trimmingCharacters(in: .whitespaces) }
    }

    private static func item(_ line: Substring) -> (indent: Int, marker: String, done: Bool?, text: Substring)? {
        var indent = 0
        var s = line
        while let c = s.first, c == " " || c == "\t" {
            indent += c == "\t" ? 4 : 1
            s.removeFirst()
        }
        var marker = "•"
        if let c = s.first, "-*+".contains(c), s.dropFirst().first == " " {
            s = s.dropFirst(2)
        } else {
            let digits = s.prefix { $0.isASCII && $0.isNumber }
            let rest = s.dropFirst(digits.count)
            guard (1...9).contains(digits.count), let d = rest.first, d == "." || d == ")", rest.dropFirst().first == " " else { return nil }
            marker = digits + "."
            s = rest.dropFirst(2)
        }
        s = trim(s)
        var done: Bool?
        if s.hasPrefix("[ ] ") { done = false } else if s.hasPrefix("[x] ") || s.hasPrefix("[X] ") { done = true }
        if done != nil { s = s.dropFirst(4) }
        return (indent, marker, done, s)
    }

    // Inline marks.

    static func inlines(_ text: String) -> [Inline] {
        var out: [Inline] = []
        parse(Array(text), Inline(text: ""), depth: 0, &out)
        return out
    }

    /// How far a mark looks for its end, in characters: a paragraph full of
    /// stray marks stays linear.
    private static let reach = 4000

    private static func parse(_ s: [Character], _ style: Inline, depth: Int, _ out: inout [Inline]) {
        var plain = ""
        func add(_ i: Inline) {
            guard !i.text.isEmpty else { return }
            if var last = out.last, last.link == i.link, last.bold == i.bold, last.italic == i.italic, last.code == i.code, last.struck == i.struck {
                last.text += i.text
                out[out.count - 1] = last
            } else {
                out.append(i)
            }
        }
        func flush() {
            var i = style
            i.text = plain
            add(i)
            plain = ""
        }
        /// Up to where a mark was looked for in vain: what is after it is all
        /// that has to be read for the next one like it.
        var vain: [String: Int] = [:]
        /// The first `mark` from `from` that `ends` accepts, not after a
        /// backslash. `ends` may look only at the place, not at where the
        /// search began.
        func find(_ mark: [Character], _ from: Int, _ ends: (Int) -> Bool = { _ in true }) -> Int? {
            let key = String(mark)
            var j = max(from, vain[key] ?? 0)
            let end = min(s.count - mark.count, from + reach)
            while j <= end {
                if s[j] == "\\" { j += 2; continue }
                if s[j] == mark[0], mark.count == 1 || s[j + 1] == mark[1], ends(j) { return j }
                j += 1
            }
            vain[key] = max(vain[key] ?? 0, j)
            return nil
        }
        func word(_ c: Character?) -> Bool { c.map { $0.isLetter || $0.isNumber } ?? false }

        var i = 0
        while i < s.count {
            let c = s[i]
            switch c {
            case "\\" where i + 1 < s.count && s[i + 1].isPunctuationMark:
                plain.append(s[i + 1])
                i += 2
                continue
            case "`":
                var n = 1
                while i + n < s.count, s[i + n] == "`" { n += 1 }
                let key = String(repeating: "`", count: n)
                var j = max(i + n, vain[key] ?? 0), found: Int?
                let end = min(s.count, i + n + reach)
                while j < end {
                    guard s[j] == "`" else { j += 1; continue }
                    var m = 1
                    while j + m < s.count, s[j + m] == "`" { m += 1 }
                    if m == n { found = j; break }
                    j += m
                }
                if let e = found {
                    flush()
                    var code = style
                    code.code = true
                    code.text = String(s[(i + n)..<e]).replacingOccurrences(of: "\n", with: " ")
                    if code.text.count > 2, code.text.first == " ", code.text.last == " " { code.text = String(code.text.dropFirst().dropLast()) }
                    add(code)
                    i = e + n
                    continue
                }
                vain[key] = max(vain[key] ?? 0, j)
                plain += key
                i += n
                continue
            case "*", "_", "~":
                guard depth < 6 else { break }
                let before = i > 0 ? s[i - 1] : nil
                let double = i + 1 < s.count && s[i + 1] == c
                if c == "~" && !double { break }
                let n = double ? 2 : 1
                // An underscore inside a word is part of a name.
                if c == "_" && word(before) { break }
                guard i + n < s.count, !s[i + n].isWhitespace, s[i + n] != c || double else { break }
                let end = find(Array(repeating: c, count: n), i + n + 1) { e in
                    guard !s[e - 1].isWhitespace else { return false }
                    if c == "_", e + n < s.count, word(s[e + n]) { return false }
                    // One star does not end at two.
                    return n == 2 || !(e + 1 < s.count && s[e + 1] == c) && s[e - 1] != c
                }
                guard let e = end else {
                    plain += String(repeating: c, count: n)
                    i += n
                    continue
                }
                flush()
                var inner = style
                if c == "~" { inner.struck = true } else if n == 2 { inner.bold = true } else { inner.italic = true }
                parse(Array(s[(i + n)..<e]), inner, depth: depth + 1, &out)
                i = e + n
                continue
            case "[" where style.link == nil, "!" where i + 1 < s.count && s[i + 1] == "[" && style.link == nil:
                let open = c == "!" ? i + 1 : i
                guard depth < 6, let mid = find(["]", "("], open + 1), let end = find([")"], mid + 2) else { break }
                let label = s[(open + 1)..<mid]
                guard !label.contains("[") else { break }
                flush()
                var inner = style
                inner.link = url(String(s[(mid + 2)..<end].prefix { $0 != " " }))
                parse(label.isEmpty ? Array(s[(mid + 2)..<end]) : Array(label), inner, depth: depth + 1, &out)
                i = end + 1
                continue
            case "<":
                guard style.link == nil, let end = find([">"], i + 1), let u = url(String(s[(i + 1)..<end])) else { break }
                flush()
                var l = style
                l.link = u
                l.text = String(s[(i + 1)..<end])
                add(l)
                i = end + 1
                continue
            case "h" where style.link == nil && !word(i > 0 ? s[i - 1] : nil):
                let rest = String(s[i..<min(s.count, i + 8)])
                guard rest.hasPrefix("https://") || rest.hasPrefix("http://") else { break }
                var j = i
                while j < s.count, j - i < 2048, !s[j].isWhitespace, !"<>\"'`".contains(s[j]) { j += 1 }
                while j > i, ".,;:!?)]*_".contains(s[j - 1]) {
                    if s[j - 1] == ")", s[i..<j].contains("(") { break }
                    j -= 1
                }
                guard let u = url(String(s[i..<j])) else { break }
                flush()
                var l = style
                l.link = u
                l.text = String(s[i..<j])
                add(l)
                i = j
                continue
            default: break
            }
            plain.append(c)
            i += 1
        }
        flush()
    }

    private static func url(_ s: String) -> URL? {
        guard s.count <= 2048, let u = URL(string: s), let scheme = u.scheme?.lowercased() else { return nil }
        switch scheme {
        case "http", "https": return u.host()?.isEmpty == false ? u : nil
        case "mailto": return u
        default: return nil
        }
    }
}

extension Character {
    /// ASCII punctuation, which a backslash escapes.
    fileprivate var isPunctuationMark: Bool { isASCII && (isPunctuation || isSymbol) }
}

extension String {
    /// Foreign text without what could disturb the drawing: control
    /// characters but for the line feed, and marks that change the direction
    /// of what follows. A tab becomes four blanks. Escape sequences of a
    /// terminal go as a whole.
    public func plain() -> String {
        guard unicodeScalars.contains(where: { Self.disturbs($0) }) else { return self }
        var out = String.UnicodeScalarView()
        var it = unicodeScalars.makeIterator()
        var next = it.next()
        while let c = next {
            next = it.next()
            if c == "\u{1B}" {
                if next == "[" {
                    next = it.next()
                    while let d = next, !(0x40...0x7E).contains(d.value) { next = it.next() }
                    next = it.next()
                } else if next == "]" {
                    while let d = next, d != "\u{07}", d != "\u{1B}" { next = it.next() }
                    if next == "\u{1B}" { next = it.next() }
                    next = it.next()
                }
            } else if c == "\t" {
                out.append(contentsOf: "    ".unicodeScalars)
            } else if !Self.disturbs(c) {
                out.append(c)
            }
        }
        return String(out)
    }

    private static func disturbs(_ c: Unicode.Scalar) -> Bool {
        switch c.value {
        case 0x0A: false
        case 0..<0x20, 0x7F..<0xA0, 0x202A...0x202E, 0x2066...0x2069, 0x200E, 0x200F, 0x2028, 0x2029, 0xFEFF: true
        default: false
        }
    }
}
