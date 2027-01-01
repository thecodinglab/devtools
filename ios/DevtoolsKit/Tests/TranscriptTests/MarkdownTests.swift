import Foundation
import Testing

@testable import Transcript

private func words(_ i: [Markdown.Inline]) -> String { i.map(\.text).joined() }

@Test func blocksOfAnAnswer() {
    let b = Markdown.blocks("""
        # What changed

        The *new* lifetime is **in**,
        see `store.go`.

        - one
          and more
        - [x] two
          1. deep
        > said
        ---
        ```go
        a := 1

        	b()
        ```
        | File | Lines |
        | --- | ---: |
        | a\\|b | 2 |
        end
        """)
    #expect(b.count == 10)
    #expect(b[0] == .heading(1, [.init(text: "What changed")]))
    #expect(b[1] == .paragraph([.init(text: "The "), .init(text: "new", italic: true), .init(text: " lifetime is "), .init(text: "in", bold: true), .init(text: ",\nsee "), .init(text: "store.go", code: true), .init(text: ".")]))
    #expect(b[2] == .item(level: 0, marker: "•", done: nil, [.init(text: "one\nand more")]))
    #expect(b[3] == .item(level: 0, marker: "•", done: true, [.init(text: "two")]))
    #expect(b[4] == .item(level: 1, marker: "1.", done: nil, [.init(text: "deep")]))
    #expect(b[5] == .quote([.init(text: "said")]))
    #expect(b[6] == .rule)
    #expect(b[7] == .code("a := 1\n\n\tb()", language: "go"))
    #expect(b[8] == .table([[[.init(text: "File")], [.init(text: "Lines")]], [[.init(text: "a|b")], [.init(text: "2")]]]))
    #expect(b[9] == .paragraph([.init(text: "end")]))
}

/// While an answer streams, its end is often half a mark.
@Test(arguments: ["**bold", "a `code", "[label](http", "```go\nfoo", "| a | b |", "*", "_", "~~x", "![", "<http", "\\", "1.", "- ", "#", ">", "**a*", "__init__.py", "a*b*c * d"])
func unfinishedMarksKeepTheirText(_ s: String) {
    let all = Markdown.blocks(s).map { b -> String in
        switch b {
        case .paragraph(let i), .heading(_, let i), .quote(let i), .item(_, _, _, let i): words(i)
        case .code(let c, _): c
        default: ""
        }
    }.joined()
    for w in s.split(whereSeparator: { !$0.isLetter }) where w != "go" { #expect(all.contains(w), "\(s) lost \(w): \(all)") }
}

@Test func namesWithUnderscoresStayWhole() {
    #expect(Markdown.inlines("call foo_bar_baz and snake_case") == [.init(text: "call foo_bar_baz and snake_case")])
    #expect(Markdown.inlines("2 * 3 * 4") == [.init(text: "2 * 3 * 4")])
    #expect(Markdown.inlines("**a *b* c**") == [.init(text: "a ", bold: true), .init(text: "b", bold: true, italic: true), .init(text: " c", bold: true)])
}

/// Only what a browser or the mail program opens is a link; everything else
/// is its text.
@Test func onlyPlainLinksAreLinks() {
    #expect(Markdown.inlines("[x](https://example.com/a_b)")[0].link == URL(string: "https://example.com/a_b"))
    #expect(Markdown.inlines("see https://example.com/a(b), and")[1].link == URL(string: "https://example.com/a(b)"))
    for bad in ["javascript:alert(1)", "file:///etc/passwd", "devtools://x", "tel:123", "data:text/html,x", "https:", "../a"] {
        #expect(Markdown.inlines("[x](\(bad))").allSatisfy { $0.link == nil }, "\(bad)")
    }
    #expect(Markdown.inlines("![pic](https://example.com/p.png)") == [.init(text: "pic", link: URL(string: "https://example.com/p.png"))])
    #expect(Markdown.blocks("<script>x</script>") == [.paragraph([.init(text: "<script>x</script>")])])
}

@Test func foreignTextLosesWhatDisturbs() {
    #expect("a\u{1B}[31mred\u{1B}[0m\u{07}\r\nb\tc".plain() == "ared\nb    c")
    #expect("\u{202E}evil\u{2066}".plain() == "evil")
    #expect("\u{1B}]8;;http://x\u{07}y\u{1B}]8;;\u{1B}\\z".plain() == "yz")
    #expect("\u{1B}[".plain() == "")
    #expect("Grüße 👩‍💻 日本".plain() == "Grüße 👩‍💻 日本")
}

/// A paragraph of nothing but marks must not take the square of its length.
@Test func strayMarksAreRead() {
    let t = ContinuousClock().measure {
        for s in ["*", "`", "[", "_a ", "<", "![", "| "] { _ = Markdown.blocks(String(repeating: s, count: 20_000)) }
    }
    #expect(t < .seconds(20))
}
