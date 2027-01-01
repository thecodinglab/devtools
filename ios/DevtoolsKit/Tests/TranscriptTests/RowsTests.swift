import Foundation
import Testing
import Wire

@testable import Transcript

private func item(_ n: Int, _ type: ItemType, turn: String = "t1", _ set: (inout Item) -> Void = { _ in }) -> Item {
    .with {
        $0.id = "i\(n)"; $0.type = type; $0.state = .done; $0.turn = turn
        set(&$0)
    }
}

private func made(_ items: [Item], turn: String = "", requests: [OpenRequest] = [], open: Set<String> = [], cut: Set<String> = [], segments: [Segment] = [], omitted: Int = 0) -> [Row] {
    var m = RowMaker()
    m.toggled = open
    return m.rows(TranscriptContent(items: items, omitted: omitted, segments: segments, cut: cut, requests: requests, turn: turn))
}

private func edit(_ n: Int, _ path: String = "a.go") -> Item {
    item(n, .fileChange) { $0.files = [.with { $0.path = path; $0.op = "update"; $0.diff = "--- a\n+++ b\n@@ -1 +1,2 @@\n-old\n+new\n+more\n" }] }
}

@Test func aStepSaysWhatItDid() {
    let rows = made([
        item(1, .command) { $0.command = "go test ./..."; $0.state = .failed; $0.exit_code = 1; $0.output = "a\nb\n" },
        edit(2),
        item(3, .tool) { $0.tool = "Read"; $0.input = #"{"file_path":"/w/x/main.go"}"#; $0.cwd = "/w"; $0.duration = 3_100_000_000 },
    ])
    #expect(rows.map(\.part) == [
        .step(.init(verb: "Run", object: "go test ./...", note: "exit 1", mark: .failed)),
        .output("a\nb", wraps: false),
        .step(.init(verb: "Edit", object: "a.go", note: "+2 −1")),
        .step(.init(verb: "Read", object: "x/main.go", note: "3.1s")),
    ])
    #expect(rows[0].tap == .fold("i1") && rows[2].tap == .fold("i2"))
}

/// Many steps in a row are one line, which opens; what a running turn did
/// last stays in sight.
@Test func stepsFold() {
    let steps = (1...4).map { edit($0) } + [item(5, .command) { $0.command = "a" }, item(6, .command) { $0.command = "b"; $0.duration = 108_000_000_000 }]
    let after = item(7, .agent) { $0.text = "Done." }
    let folded = made(steps + [after])
    #expect(folded.map(\.part) == [.summary("4 edits, 2 commands", time: "1m 48s", open: false), .text(.paragraph([.init(text: "Done.")]))])
    #expect(made(steps + [after], open: ["group/i1"]).count == 8)
    #expect(made(Array(steps.prefix(3)) + [after]).count == 4)

    let running = made(steps, turn: "t1")
    #expect(running.count == 4)
    #expect(running[0].part == .summary("3 edits", time: "", open: false))
}

@Test func aRunningStepIsNeverFolded() {
    var steps = (1...6).map { edit($0) }
    steps[4].state = .running
    let rows = made(steps, turn: "t1")
    #expect(rows.contains { $0.id == "i5" && $0.mark == .working })
}

@Test func theLineBeginsWithTheUserAndEndsWithTheLast() {
    let rows = made([
        item(1, .user) { $0.text = "Do it" }, item(2, .agent) { $0.text = "One\n\ntwo" },
        item(3, .user, turn: "t2") { $0.text = "And this" }, item(4, .agent, turn: "t2") { $0.text = "Going"; $0.state = .running },
    ], turn: "t2")
    #expect(rows.map(\.mark) == [.you, .said, nil, .you, .working])
    #expect(rows.map(\.up) == [.none, .rail, .rail, .none, .line])
    #expect(rows.map(\.down) == [.rail, .rail, .none, .rail, .none])
    // A steered message belongs to the turn it went into.
    let steered = made([item(1, .user) { $0.text = "a" }, item(2, .agent) { $0.text = "b" }, item(3, .user) { $0.text = "c" }])
    #expect(steered[2].up == .rail && steered[1].down == .rail)
}

@Test func anOpenQuestionIsLeftToTheScreen() {
    let ask = item(2, .tool) { $0.tool = "AskUserQuestion"; $0.state = .running }
    let rows = made([item(1, .user) { $0.text = "a" }, ask], turn: "t1", requests: [.with { $0.id = "q"; $0.item = "i2" }])
    #expect(rows.count == 1 && rows[0].down == .rail)
}

@Test func anAnsweredQuestionShowsTheAnswers() throws {
    let input = #"{"questions":[{"question":"Which fruits?"},{"question":"Which drink?"}]}"#
    let result = #"The user answered: "Which fruits?"="Apple, Cherry", "Which drink?"="Mango juice". Read the answers carefully."#
    let rows = made([item(1, .tool) { $0.tool = "AskUserQuestion"; $0.input = input; $0.result = result }])
    #expect(rows.map(\.part) == [.answer(question: "Which fruits?", answer: "Apple, Cherry"), .answer(question: "Which drink?", answer: "Mango juice")])
}

@Test func onlyTheLatestPlanIsOpen() {
    let plan = { (n: Int, s: String) in item(n, .plan) { $0.steps = [.with { $0.text = "Read"; $0.status = "completed" }, .with { $0.text = "Write"; $0.status = s }] } }
    let rows = made([plan(1, "pending"), item(2, .agent) { $0.text = "x" }, plan(3, "in_progress")])
    #expect(rows.map(\.part) == [
        .summary("Plan, 1 of 2 done", time: "", open: false), .text(.paragraph([.init(text: "x")])),
        .title("Plan, 1 of 2 done"), .planStep("Read", .done), .planStep("Write", .working),
    ])
}

@Test func agentsForkTheLine() {
    let agent = { (n: Int, s: ItemState) in item(n, .subagent) { $0.agent = "A\(n)"; $0.state = s; $0.run = .with { $0.last = "Read x" }; $0.result = "Found it" } }
    let rows = made([agent(1, .done), agent(2, .running), agent(3, .running)], turn: "t1")
    #expect(rows.count == 4)
    #expect(rows[0].part == .agent(.init(verb: "3 agents", object: "", mono: false, detail: "2 working, 1 done", mark: .working), last: true))
    #expect(rows.dropFirst().allSatisfy { $0.tap == .agent && $0.mark == nil })
}

@Test func aRunningAgentSaysHowLongByTheClock() {
    func note(_ it: Item, now: Date?) -> String? {
        var m = RowMaker()
        guard case .agent(let s, _)? = m.rows(TranscriptContent(items: [it], turn: "t1", now: now)).first?.part else { return nil }
        return s.note
    }
    let started = "2026-12-29T09:41:00Z", now = WireTime("2026-12-29T09:43:31Z")!.date
    var it = item(1, .subagent) { $0.agent = "A"; $0.state = .running; $0.started = started }
    #expect(note(it, now: now) == "2:31" && note(it, now: nil) == "")
    it.duration = 60_000_000_000
    #expect(note(it, now: now) == "2:31", "its own word is older")
    // Without a start, or with a clock behind the machine's, its own word.
    #expect(note(it, now: WireTime("2026-12-29T09:40:00Z")!.date) == "1:00")
    it.started = ""
    #expect(note(it, now: now) == "1:00")
    it.state = .done
    it.started = started
    #expect(note(it, now: now) == "1m 0s" || note(it, now: now) == Words.duration(it.duration))
}

@Test func aSwitchIsSaid() {
    let s = Segment.with { $0.harness = .codex; $0.model = "gpt"; $0.at_item = 11; $0.carried = .with { $0.turns = 2 } }
    let rows = made([item(1, .user) { $0.text = "a" }, item(2, .user, turn: "t2") { $0.text = "b" }], segments: [.with { $0.harness = .claude }, s], omitted: 10)
    #expect(rows.map(\.id) == ["older", "i1", "segment/1", "i2"])
    #expect(rows[2].part == .note("Codex from here, gpt. It got 2 turns"))
}

@Test func whatIsCutCanBeRead() {
    let long = item(1, .agent) { $0.text = "start" }
    #expect(made([long], cut: ["i1"]).last?.tap == .whole)
}

@Test func unknownThingsAreShownPlainly() {
    let rows = made([item(1, "holo_call") { $0.text = "beam"; $0.state = "paused" }])
    #expect(rows.map(\.part) == [.step(.init(verb: "Holo Call", object: "beam", mono: false, mark: .idle))])
}

/// Every transcript the Go side recorded gives rows, and every row a layout.
@Test func theRecordedScenariosAreDrawn() throws {
    let dir = URL(filePath: #filePath).resolvingSymlinksInPath().appending(path: "../../../../../internal/ai/wire/testdata/folding").standardized
    let files = try FileManager.default.contentsOfDirectory(at: dir, includingPropertiesForKeys: nil).filter { $0.pathExtension == "json" }
    #expect(files.count > 40)
    var items = 0
    func walk(_ v: JSONValue) throws {
        switch v {
        case .object(let o):
            if case .array? = o["items"], o["id"] != nil, let s = try? JSONDecoder().decode(ConversationState.self, from: JSONEncoder().encode(v)) {
                items += s.items.count
                let setter = Typesetter(style: Style(), width: 402)
                for r in made(s.items, turn: s.turn, requests: s.requests, segments: s.segments, omitted: s.omitted) { #expect(setter.layout(r).height > 0, "\(r.id)") }
            }
            for x in o.values { try walk(x) }
        case .array(let a): for x in a { try walk(x) }
        default: break
        }
    }
    for f in files { try walk(JSONDecoder().decode(JSONValue.self, from: Data(contentsOf: f))) }
    #expect(items > 100)
}
