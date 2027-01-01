#if DEBUG
    import Foundation
    import Observation
    import Store
    import Transcript
    import UIKit
    import Wire

    /// A conversation of the demo.
    @MainActor
    @Observable
    final class DemoTalk: ConversationModel {
        let ref: ConversationRef
        var state = ConversationState()
        var older: [Item] = []
        var hasOlder = false
        var cut: Set<String> = []
        var connection: ConversationConnection = .live
        var seen: Date?
        var features: Set<Feature> = [.stateLimit, .clientID, .requestToken]
        var outbox: [Outgoing] = []
        var stopping = false
        var followed: Bool {
            get { world?.notifications.followed.contains(ref) ?? false }
            set { if newValue { world?.notifications.followed.insert(ref) } else { world?.notifications.followed.remove(ref) } }
        }
        var answering: Answering { world?.agents.first { $0.conversation == ref }?.answering ?? .none }
        private weak var world: DemoWorld?

        init(_ ref: ConversationRef, _ row: AgentRow?, _ world: DemoWorld) {
            self.ref = ref
            self.world = world
            state = .with {
                $0.id = ref.conversation; $0.harness = .claude; $0.title = row?.title ?? ""; $0.status = .idle
                $0.session = .with { $0.harness = .claude; $0.model = "Opus 5.5"; $0.cwd = row?.cwd ?? "" }
                $0.usage = .with { $0.context_used = 124_000; $0.context_max = 200_000 }
            }
            guard let row else { return }
            state.items = Self.items(row.title)
            switch row.status {
            case .needsYou: state.status = .blocked; state.turn = "t1"; state.requests = row.request.map { [$0] } ?? []
            case .working: state.status = .working; state.turn = "t1"
            case .failed: state.status = .ended; connection = .ended
            default: break
            }
        }

        static func item(_ id: String, _ type: ItemType, _ turn: String = "t1", _ set: (inout Item) -> Void) -> Item {
            .with { $0.id = id; $0.turn = turn; $0.type = type; $0.state = .done; set(&$0) }
        }
        static func edit(_ id: String, _ path: String, _ add: Int, _ del: Int, _ seconds: Double = 0) -> Item {
            item(id, .fileChange) {
                let body = Array(repeating: "-\tx := 0", count: del) + Array(repeating: "+\tx := 1", count: add)
                $0.files = [.with { $0.path = path; $0.op = "update"; $0.diff = "@@ -1,\(del) +1,\(add) @@\n" + body.joined(separator: "\n") + "\n" }]
                $0.duration = Int64(seconds * 1e9)
            }
        }
        static func run(_ id: String, _ command: String, _ seconds: Double, _ output: String = "", exit: Int = 0) -> Item {
            item(id, .command) {
                $0.command = command; $0.output = output; $0.exit_code = exit; $0.duration = Int64(seconds * 1e9)
                if exit != 0 { $0.state = .failed }
            }
        }
        /// So many steps, which take so long together.
        static func steps(_ edits: Int, _ commands: Int, _ seconds: Double) -> [Item] {
            let each = seconds / Double(edits + commands)
            return (0..<edits).map { edit("e\($0)", "internal/part\($0).go", 12, 3, each) } + (0..<commands).map { run("c\($0)", "go test ./...", each) }
        }

        static func items(_ title: String) -> [Item] {
            func you(_ t: String) -> Item { item("u1", .user) { $0.text = t } }
            func say(_ id: String, _ t: String, _ state: ItemState = .done) -> Item { item(id, .agent) { $0.text = t; $0.state = state } }
            switch title {
            case "Session expiry":
                return [you("Shorten the session lifetime to 14 days. Ask before anything that logs people out.")] + steps(4, 2, 108)
                    + [say("a1", "The new lifetime is in and tested. Existing rows still carry the old 90 day expiry, so I need a decision before I migrate them.")]
            case "Bulk import": return [say("a1", "The importer reads all three sample files. Two things are yours to decide before I write the page.")]
            case "Offline maps":
                return [you("Cache the map tiles for the visible region, at most 200 MB.")] + steps(5, 3, 252)
                    + [say("a1", "Tiles are written to disk and evicted by age. Next I’ll measure how fast 200 MB fills up.")]
            case "Go 1.27": return steps(6, 4, 125) + [say("a1", "Everything builds with 1.27. I want to compare the benchmarks with main before I finish.")]
            case "Slow startup":
                func agent(_ id: String, _ name: String, _ last: String, _ state: ItemState, _ seconds: Double) -> Item {
                    item(id, .subagent) {
                        $0.agent = name; $0.state = state; $0.duration = Int64(seconds * 1e9)
                        if state == .done { $0.result = last }
                        $0.started = DemoWorld.now.addingTimeInterval(-151).formatted(.iso8601)
                        $0.run = .with { $0.kind = "task"; $0.id = id; $0.last = last }
                    }
                }
                return [
                    you("Find out why large catalogs start slowly. Look at loading, parsing and the cache at the same time."),
                    say("a1", "I’ll send three agents, one for each, and compare what they find."),
                    agent("s1", "Loading", "Reads the whole catalog twice", .done, 72), agent("s2", "Parsing", "Run go test -bench=Parse ./glaze", .running, 0),
                    agent("s3", "Cache", "Read kiln/cache/glazes.go", .running, 0),
                ]
            case "Glaze presets":
                return [
                    you("Add presets people can import from a file. Reuse the glaze parser."),
                    say("a1", "The parser already accepts the format, so import only needs a picker and a preview."),
                    item("p1", .plan) {
                        $0.steps = [("Read the parser", "completed"), ("Accept presets in it", "completed"), ("Import from a file", "in_progress"), ("Preview before saving", "pending")]
                            .map { s in .with { $0.text = s.0; $0.status = s.1 } }
                    },
                    edit("e1", "presets/import.go", 86, 4), run("c1", "go test ./presets", 3.1),
                    run("c2", "go test -race ./...", 8, "WARNING: DATA RACE\nWrite at 0x00c0001a4 by goroutine 21:\n  kiln/cache.(*Glazes).Put()\n", exit: 1),
                    say("a2", "The race test found one map that two imports share. I’m moving it behind the cache’s own lock instead of adding a", .running),
                ]
            default: return [you(title), say("a1", "Search now ignores accents. All 214 tests pass.")]
            }
        }

        /// A long one, to measure with: `-screen long`.
        func grow(to n: Int) {
            let code = "It keeps **one** index, `accents.fold`, and asks it twice:\n\n```go\nfunc fold(s string) string {\n\treturn norm.NFD.String(s)\n}\n```\n\n- first for the title\n- then for the text of each message, which takes longer than the title alone"
            state.items = (0..<n).map { i in
                switch i % 10 {
                case 0: Self.item("l\(i)", .user, "t\(i / 10)") { $0.text = "And what about number \(i)?" }
                case 1, 5, 9: Self.item("l\(i)", .agent, "t\(i / 10)") { $0.text = code }
                case 2, 3, 6: Self.edit("l\(i)", "internal/search/fold\(i).go", 6, 2)
                default: Self.run("l\(i)", "go test ./internal/search -run Fold\(i)", 1.2, "ok   fieldnotes/internal/search   0.4s\n")
                }
            }
            state.turn = "t\((n - 1) / 10)"
            state.status = .working
        }

        /// Adds a word to the last item, as a stream does.
        func say(_ word: String) {
            state.items[state.items.count - 1].text += word
            state.seq += 1
        }

        func answered(_ a: Answer) {
            for r in state.requests where r.kind == .question {
                state.items.append(Self.item("q" + r.id, .tool) {
                    $0.tool = "AskUserQuestion"
                    $0.input = (try? String(decoding: JSONEncoder().encode(["questions": r.questions.map { ["question": $0.text] }]), as: UTF8.self)) ?? ""
                    $0.result = r.questions.map { "\"\($0.text)\"=\"\(a.answers[$0.id]?.joined(separator: ", ") ?? "")\"" }.joined(separator: ", ")
                })
            }
            state.requests = []
            state.status = .working
        }

        func resumed() { connection = .live; state.status = .idle; state.turn = "" }
        func open() {}
        func close() {}
        /// How often it was asked for, and how many of the next times fail.
        @ObservationIgnored var asked = 0
        @ObservationIgnored var fails = 0
        func loadOlder() async throws {
            asked += 1
            if fails > 0 { fails -= 1; throw LinkError.notSent }
            older = (0..<20).map { i in Self.item("o\(i)", .agent, "t0") { $0.text = "Older \(i)" } }
            hasOlder = false
        }
        func whole(_ item: String) async throws -> Item { state.items.first { $0.id == item } ?? Item() }
        func image(_ item: String, _ index: Int) async throws -> Data { throw LinkError.refused(code: "no-item", text: "") }
        func agent(_ item: String, sub: String) async throws -> AgentDoc {
            .with {
                $0.title = "Parsing"; $0.state = .running
                $0.items = [
                    Self.item("x1", .user) { $0.text = "Find out why parsing is slow." },
                    Self.item("x2", .command) { $0.command = "go test -bench=Parse ./glaze"; $0.state = .running },
                ]
            }
        }
        func send(_ text: String, photos: [Photo], delivery: Delivering) {
            let id = UUID().uuidString
            outbox.append(Outgoing(id: id, text: text, photos: photos.count, steer: delivery == .steer, made: DemoWorld.now, step: .sending))
            Task {
                try? await Task.sleep(for: .milliseconds(700))
                outbox.removeAll { $0.id == id }
                if state.status == .working, delivery == .queue { state.queue.append(.with { $0.ref = id; $0.text = text }) } else {
                    state.items.append(Self.item(id, .user, state.turn.isEmpty ? "t2" : state.turn) { $0.text = text; $0.images = photos.count })
                    state.status = .working
                    if state.turn.isEmpty { state.turn = "t2" }
                }
            }
        }
        func resend(_ id: String) {}
        func discard(_ id: String) { outbox.removeAll { $0.id == id } }
        /// The photos of what waits in `outbox`.
        var kept: [String: [Photo]] = [:]
        func takeBack(_ id: String) -> (text: String, photos: [Photo])? {
            guard let i = outbox.firstIndex(where: { $0.id == id }) else { return nil }
            return (outbox.remove(at: i).text, kept.removeValue(forKey: id) ?? [])
        }
        func unqueue(_ ref: String) async throws -> (text: String, photos: Int) {
            guard let i = state.queue.firstIndex(where: { $0.ref == ref }) else { throw LinkError.refused(code: "not-queued", text: "") }
            return (state.queue.remove(at: i).text, 0)
        }
        func answer(_ answer: Answer) async { await world?.answer(ref, answer) }
        func stop() async {
            stopping = true
            try? await Task.sleep(for: .milliseconds(900))
            stopping = false
            state.status = .idle
            state.turn = ""
            for i in state.items.indices where state.items[i].state == .running { state.items[i].state = .interrupted }
        }
        func stopAgent(_ item: String) async throws { for i in state.items.indices where state.items[i].id == item { state.items[i].state = .interrupted } }
        func setModel(_ model: String, effort: String) async throws { state.session.model = model; state.session.effort = effort }
        func switchHarness(_ harness: HarnessName, model: String) async throws {
            state.segments.append(.with { $0.harness = harness; $0.model = model; $0.at_item = state.items.count })
            state.harness = harness
            world?.runs(ref, harness)
            state.session.harness = harness
            state.session.model = model
        }
        func compact() async throws { state.usage?.context_used = 20_000 }
        func rename(_ title: String) async throws { state.title = title }
        func rewind(to item: String) async throws { if let i = state.items.firstIndex(where: { $0.id == item }) { state.items.removeSubrange(i...) } }
        func fork(before item: String) async throws -> ConversationRef { ref }
    }
#endif
