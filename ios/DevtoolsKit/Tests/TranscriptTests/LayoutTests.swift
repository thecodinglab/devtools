import Foundation
import Testing
import Wire

@testable import Transcript

/// A conversation like a day of work: `n` items, with long answers, code,
/// output and diffs among them.
func longConversation(_ n: Int) -> [Item] {
    let words = "The importer reads the file twice because the cache is asked before the catalog has loaded, so the second read wins and the first is thrown away.".split(separator: " ")
    return (0..<n).map { i in
        .with {
            $0.id = "i\(i)"; $0.turn = "t\(i / 25)"; $0.state = .done; $0.duration = Int64(i % 90) * 1_000_000_000
            switch i % 25 {
            case 0: $0.type = .user; $0.text = "Look at step \(i) again, and fix what is wrong with it."
            case 3, 9, 17, 24:
                $0.type = .agent
                $0.text = (0..<(2 + i % 4)).map { p in (0..<40).map { String(words[($0 * 7 + p + i) % words.count]) }.joined(separator: " ") + " in `cache/file\(p).go`." }.joined(separator: "\n\n")
                    + "\n\n- first **point**\n- second point\n\n```go\nfunc a() error {\n\treturn nil\n}\n```\n"
            case 5, 12: $0.type = .fileChange; $0.files = [.with { $0.path = "internal/cache/file\(i).go"; $0.op = "update"; $0.diff = "@@ -1 +1 @@\n" + String(repeating: "-old line\n+new line\n", count: 20) }]
            default: $0.type = .command; $0.command = "go test ./internal/part\(i)"; $0.output = String(repeating: "ok  internal/part  0.4s\n", count: 30); $0.exit_code = 0
            }
        }
    }
}

@Test func tallerTextIsTaller() {
    let row = Row(id: "a", item: "a", part: .text(.paragraph([.init(text: String(repeating: "word ", count: 60))])))
    var large = Style()
    large.body = 40
    large.stacked = true
    let a = Typesetter(style: Style(), width: 402).layout(row), b = Typesetter(style: large, width: 402).layout(row), wide = Typesetter(style: Style(), width: 900).layout(row)
    #expect(b.height > 2 * a.height && wide.height < a.height)
    #expect(a.lines.allSatisfy { $0.at.x >= Gutter.text && $0.at.x + $0.width <= 402 - Gutter.trailing + 0.5 })
}

/// Nothing leaves the column, whatever the width and the size of the text.
@Test(arguments: [CGFloat(320), 402, 700, 1200], [CGFloat(17), 40])
func rowsStayInTheirColumn(_ width: CGFloat, _ body: CGFloat) {
    var style = Style()
    style.body = body
    style.sub = body * 0.9
    style.mono = body * 0.77
    style.output = body * 0.7
    style.small = body * 0.77
    style.stacked = body > 30
    let long = String(repeating: "x", count: 300)
    let items: [Item] = longConversation(25) + [
        .with { $0.id = "a"; $0.type = .command; $0.state = .failed; $0.command = long; $0.output = long; $0.exit_code = 1 },
        .with { $0.id = "b"; $0.type = .agent; $0.state = .done; $0.text = "| a | b | c |\n|--|--|--|\n| \(long) | y | z |\n\n# \(long)\n\n[\(long)](https://example.com/\(long))\n\n```\n\(long)\n```" },
        .with { $0.id = "c"; $0.type = .subagent; $0.state = .running; $0.agent = long; $0.text = long },
        .with { $0.id = "d"; $0.type = .subagent; $0.state = .done; $0.agent = "b"; $0.result = long },
    ]
    var m = RowMaker()
    m.toggled = ["a", "group/i4"]
    let setter = Typesetter(style: style, width: width)
    for r in m.rows(TranscriptContent(items: items)) {
        for l in setter.layout(r).lines { #expect(l.at.x >= Gutter.text - 0.5 && l.at.x + l.width <= width - Gutter.trailing + 1, "\(r.id) at \(l.at.x) is \(l.width) wide") }
    }
}

@Test func linksCanBeHit() {
    let row = Row(id: "a", item: "a", part: .text(.paragraph(Markdown.inlines("See https://example.com/one for more."))))
    let l = Typesetter(style: Style(), width: 402).layout(row)
    #expect(l.links.count == 1)
    #expect(l.links[0].rect.width > 100 && l.links[0].url.absoluteString == "https://example.com/one")
}

@Test func rowsAreFoundByPlace() {
    var laid = Laid()
    laid.rows = (0..<3).map { Row(id: "\($0)", item: "", part: .note("")) }
    laid.tops = [0, 10, 30, 60]
    #expect(laid.row(at: 0) == 0 && laid.row(at: 9.9) == 0 && laid.row(at: 10) == 1 && laid.row(at: 59) == 2 && laid.row(at: 60) == 3)
}

/// 5,000 items, the most a machine sends: laid out once, and again after a
/// word was added at the end, which must cost next to nothing.
@Test func aLongConversationIsLaidOutOnce() async {
    let engine = TranscriptEngine(), clock = ContinuousClock()
    var c = TranscriptContent(items: longConversation(5000), turn: "t199")
    c.items.append(.with { $0.id = "last"; $0.turn = "t199"; $0.type = .agent; $0.state = .running; $0.text = "So" })
    var laid = Laid()
    let first = await clock.measure { laid = await engine.lay(c, toggled: [], style: Style(), width: 402) }
    let before = laid.height
    let again = await clock.measure {
        for _ in 0..<50 {
            c.items[5000].text += " and so on"
            laid = await engine.lay(c, toggled: [], style: Style(), width: 402)
        }
    }
    #expect(laid.height > before)
    print("5,000 items, \(laid.rows.count) rows, \(Int(laid.height)) points: first \(first), then \(again / 50) for each word")
}
