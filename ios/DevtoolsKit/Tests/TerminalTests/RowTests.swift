import Foundation
import Testing

@testable import Terminal

/// The bytes of a string as Go quotes it, taken from the front of `text`.
func unquote(_ text: inout Substring) -> [UInt8]? {
    guard text.first == "\"" else { return nil }
    text.removeFirst()
    var out: [UInt8] = []
    while let c = text.popFirst() {
        switch c {
        case "\"": return out
        case "\\":
            guard let e = text.popFirst() else { return nil }
            let digits = ["x": 2, "u": 4, "U": 8][e]
            if let digits {
                guard let v = UInt32(text.prefix(digits), radix: 16) else { return nil }
                text.removeFirst(digits)
                if e == "x" { out.append(UInt8(v)) } else { out += Array(String(UnicodeScalar(v)!).utf8) }
            } else if let v = ["n": 10, "r": 13, "t": 9, "b": 8, "a": 7, "\\": 0x5C, "\"": 0x22][e] as UInt8? {
                out.append(v)
            } else {
                return nil
            }
        default: out += Array(String(c).utf8)
        }
    }
    return nil
}

private func bytes(_ line: String) throws -> [UInt8] {
    var rest = line[...]
    return try #require(unquote(&rest), "\(line)")
}

/// The lines of a golden file of internal/client/rowfilter.
private func golden(_ name: String) throws -> [String] {
    var url = URL(filePath: #filePath)
    for _ in 0..<5 { url.deleteLastPathComponent() }
    return try String(contentsOf: url.appending(path: "internal/client/rowfilter/testdata/\(name).txt"), encoding: .utf8)
        .split(separator: "\n").map(String.init).filter { !$0.hasPrefix("#") }
}

@Test func theValidRowsAreReadAndNoOther() throws {
    for line in try rowExamples("valid") {
        var p = RowParser(try bytes(line), cols: 80)
        #expect(throws: Never.self, "\(line)") { try p.run() }
    }
    for line in try rowExamples("invalid") {
        var p = RowParser(try bytes(line), cols: 80)
        #expect(throws: RowError.self, "\(line)") { try p.run() }
    }
}

@Test func everyScalarIsAsWideAsAtTheDesk() throws {
    var width = [UInt8](repeating: 1, count: 0x110000)
    for line in try golden("widths") {
        let f = line.split(separator: " ")
        for v in Int(f[0], radix: 16)!...Int(f[1], radix: 16)! { width[v] = UInt8(f[2])! }
    }
    var wrong: [Int] = []
    for v in 0x20..<0x110000 where !(0x7f..<0xa0).contains(v) {
        guard let s = UnicodeScalar(v) else { continue }
        if cellWidth(String(s)) != Int(width[v]) { wrong.append(v) }
    }
    #expect(wrong.isEmpty, "run ios/widths.sh")
}

@Test func clustersAreDividedAsAtTheDesk() throws {
    for line in try golden("cells") {
        var rest = line[...]
        let row = try #require(unquote(&rest))
        var want: [Cell] = []
        while !rest.isEmpty {
            rest.removeFirst()
            let w = try #require(rest.popFirst()?.wholeNumberValue)
            want.append(Cell(String(decoding: try #require(unquote(&rest)), as: UTF8.self), width: UInt8(w)))
        }
        var p = RowParser(row, cols: 200)
        let got = try p.run().filter { $0.width > 0 }
        #expect(got.map { "\($0.width)" + $0.text.unicodeScalars.map { String($0.value, radix: 16) }.joined(separator: ".") }
            == want.map { "\($0.width)" + $0.text.unicodeScalars.map { String($0.value, radix: 16) }.joined(separator: ".") }, "\(line)")
    }
}

private func style(_ change: (inout CellStyle) -> Void) -> CellStyle {
    var s = CellStyle()
    change(&s)
    return s
}

@Test func attributesAndColours() throws {
    let e = "\u{1B}["
    #expect(try parseRow("a\(e)0;1;2;3;5;7;8;9mb\(e)0mc", cols: 9) == [
        Cell("a"), Cell("b", style: style { $0.attributes = [.bold, .faint, .italic, .blink, .reverse, .conceal, .strike] }), Cell("c"),
    ])
    let colours: [(String, CellStyle)] = [
        ("31", style { $0.foreground = .palette(1) }), ("97", style { $0.foreground = .palette(15) }), ("40", style { $0.background = .palette(0) }),
        ("107", style { $0.background = .palette(15) }), ("38;5;196", style { $0.foreground = .indexed(196) }), ("48;2;1;02;255", style { $0.background = .rgb(1, 2, 255) }),
        ("4:3;58;5;7", style { $0.underline = .curly; $0.underlineColor = .indexed(7) }), ("4;4:5", style { $0.underline = .dashed }),
    ]
    for (sgr, want) in colours { #expect(try parseRow("\(e)0;\(sgr)mx", cols: 1) == [Cell("x", style: want)], "\(sgr)") }
    for bad in ["031", "98", "108", "4:1", "38;5", "38;5;", "38;2;1;2;3;", "48;3;1", "38;5;2555", "+31"] {
        #expect(throws: RowError.self, "\(bad)") { try parseRow("\(e)0;\(bad)mx", cols: 1) }
    }
    // A link goes on through an SGR, and an SGR through a link.
    let linked = try parseRow("\u{1B}]8;;https://a.b/\u{1B}\\x\(e)0;1my\u{1B}]8;;\u{1B}\\z", cols: 9)
    #expect(linked.map(\.style.link) == ["https://a.b/", "https://a.b/", ""] && linked.map { $0.style.attributes.contains(.bold) } == [false, true, true])
    #expect(throws: Never.self) { try parseRow("\u{1B}]8;;" + String(repeating: "x", count: 2048) + "\u{1B}\\", cols: 9) }
    #expect(throws: RowError.self) { try parseRow("\u{1B}]8;;" + String(repeating: "x", count: 2049) + "\u{1B}\\", cols: 9) }
}

@Test func aRowEndsAtTheEdge() throws {
    #expect(try parseRow("日本", cols: 4).map(\.width) == [2, 0, 2, 0])
    #expect(try parseRow("日本", cols: 3).map(\.text) == ["日", ""], "the last cluster is cut off")
    #expect(try parseRow("abc", cols: 2).map(\.text) == ["a", "b"])
    #expect(throws: RowError.self) { try parseRow("abcd", cols: 2) }
    #expect(try parseRow("", cols: 0).isEmpty)
    #expect(throws: Never.self) { try parseRow(String(repeating: "x", count: 128 << 10), cols: 1 << 20) }
    #expect(throws: RowError.self) { try parseRow(String(repeating: "x", count: 128 << 10 + 1), cols: 1 << 20) }
}
