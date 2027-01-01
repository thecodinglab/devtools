import Foundation
import Wire

/// A mark in the gutter. Each has its word for VoiceOver.
public enum Mark: Hashable, Sendable {
    case you, said, working, needsYou, done, failed, idle, unknown
    /// A project, from which its worktrees leave.
    case place
}

/// The line in the gutter above or below a mark.
public enum Strand: Hashable, Sendable {
    case none, rail, line, signal, fault, dashed
}

/// One row of the transcript: at most a paragraph, a stretch of code or one
/// step, so that a long message is many rows and only the last one is laid
/// out again while it grows.
struct Row: Hashable, Sendable, Identifiable {
    /// The item's id and the place in it: the same as long as what stands
    /// before it in the item is the same.
    var id: String
    /// "" for a row of several items or of none.
    var item: String
    var part: Part
    var mark: Mark?
    var up: Strand = .rail
    var down: Strand = .rail
    /// The first row of its item keeps its distance from the one above, the
    /// last one from the one below.
    var first = true
    var last = true
    /// What a tap does.
    var tap: Tap?
    /// The turn of its item.
    var turn = ""

    enum Part: Hashable, Sendable {
        case you(String)
        case text(Markdown.Block)
        /// The caret stands at the end of the text.
        case growing(Markdown.Block)
        case code(String, top: Bool, bottom: Bool)
        case output(String, wraps: Bool)
        case step(Step)
        case summary(String, time: String, open: Bool)
        case title(String)
        case planStep(String, Mark)
        /// `last` is where the line ends.
        case agent(Step, last: Bool)
        case answer(question: String, answer: String)
        case diff([DiffRow])
        case images(count: Int)
        case note(String)
        case button(String)
    }

    enum Tap: Hashable, Sendable {
        case fold(String)
        case whole
        case agent
    }

    struct Step: Hashable, Sendable {
        var verb: String
        /// What it is about; mono when it could be typed into a shell.
        var object: String
        var mono = true
        /// At the right: how long, how much, how it ended.
        var note = ""
        /// A second line, for an agent.
        var detail = ""
        var mark: Mark = .done
    }

    struct DiffRow: Hashable, Sendable {
        var op: Op
        var text: String
        enum Op: Hashable, Sendable { case context, add, remove, hunk }
    }
}

/// Turns items into rows. A pure function of what it is given, but for a
/// memory of the rows of finished items.
struct RowMaker {
    /// Steps beyond this many in a row fold into one line.
    static let shown = 3
    /// Lines of code, output or a diff in one row.
    static let chunk = 48
    /// Lines of one output or diff that are shown at all: the rest is on the
    /// machine.
    static let most = 2000
    /// Lines of the user's own message before it folds.
    static let folded = 12

    /// What the user opened or closed, by the id of an item or a group.
    var toggled: Set<String> = []
    private var known: [String: Known] = [:]

    private struct Known {
        var item: Item
        var variant: Int
        var rows: [Row]
    }

    mutating func rows(_ c: TranscriptContent) -> [Row] {
        var out: [Row] = []
        out.reserveCapacity(c.items.count * 2)
        let asked = Set(c.requests.map(\.item).filter { !$0.isEmpty })
        var segments: [Int: Segment] = [:]
        for s in c.segments where s.at_item > 0 || s.restarted { segments[s.at_item - c.omitted] = s }
        let lastPlan = c.items.lastIndex { $0.type == .plan && !$0.steps.isEmpty }
        // Where the last item before the end of a running turn stands: what
        // comes last there stays open.
        var end = c.items.count
        while end > 0, asked.contains(c.items[end - 1].id) || c.items[end - 1].type == .plan { end -= 1 }

        if c.omitted > 0 || c.hasOlder {
            out.append(Row(id: "older", item: "", part: .note(c.hasOlder ? "Loading what came before" : "What came before is not on this device"), mark: .unknown, up: .none, down: .dashed))
        }

        var i = 0
        while i < c.items.count {
            if let s = segments[i] { out.append(divider(s, i)) }
            let it = c.items[i]
            if asked.contains(it.id) {
                i += 1
                continue
            }
            if it.type == .subagent {
                var j = i + 1
                while j < c.items.count, c.items[j].type == .subagent, segments[j] == nil { j += 1 }
                out += agents(Array(c.items[i..<j]), c.now)
                i = j
                continue
            }
            if it.isStep {
                var j = i + 1
                while j < c.items.count, c.items[j].isStep, segments[j] == nil, !asked.contains(c.items[j].id) { j += 1 }
                let tail = j >= end && !c.turn.isEmpty && c.requests.isEmpty
                out += steps(c.items[i..<j], tail: tail, cut: c.cut)
                i = j
                continue
            }
            out += item(it, cut: c.cut.contains(it.id), plan: it.type == .plan && i != lastPlan)
            i += 1
        }
        if let s = segments[c.items.count] { out.append(divider(s, c.items.count)) }
        connect(&out, c)
        if known.count > 2 * max(c.items.count, 64) {
            let ids = Set(c.items.map(\.id))
            known = known.filter { ids.contains($0.key) }
        }
        return out
    }

    /// The line between the rows: it begins at what the user wrote, is blue
    /// where it reaches what runs, and ends with the last row unless
    /// something follows.
    private func connect(_ rows: inout [Row], _ c: TranscriptContent) {
        for i in rows.indices {
            let begins = rows[i].mark == .you && (i == 0 || rows[i].turn != rows[i - 1].turn)
            if i == 0 || begins {
                rows[i].up = .none
                if i > 0, rows[i - 1].down != .dashed { rows[i - 1].down = .none }
            }
            if rows[i].mark == .working { rows[i].up = i == 0 ? .none : .line }
            if rows[i].mark == nil, i > 0, rows[i].up == .rail { rows[i].up = rows[i - 1].down == .none ? .none : .rail }
        }
        if let last = rows.indices.last, c.requests.isEmpty { rows[last].down = .none }
    }

    /// The rows made last time, when nothing about the item changed.
    /// `variant` is all that beside the item decides over them.
    private func recall(_ it: Item, _ variant: Int) -> [Row]? {
        guard let k = known[it.id], k.variant == variant, k.item == it else { return nil }
        return k.rows
    }

    private mutating func keep(_ it: Item, _ variant: Int, _ rows: [Row]) -> [Row] {
        let rows = rows.tied(it.turn)
        known[it.id] = Known(item: it, variant: variant, rows: rows)
        return rows
    }

    private mutating func item(_ it: Item, cut: Bool, plan old: Bool) -> [Row] {
        let open = toggled.contains(it.id)
        let variant = (open ? 1 : 0) + (cut ? 2 : 0) + (old ? 4 : 0)
        if let rows = recall(it, variant) { return rows }
        var rows: [Row]
        switch it.type {
        case .user: rows = you(it, open: open)
        case .plan where !it.steps.isEmpty: rows = plan(it, folded: old != open)
        case .agent, .plan: rows = prose(it)
        case .compaction: rows = [Row(id: it.id, item: it.id, part: .note(compaction(it)), mark: it.state == .running ? .working : .said)]
        default: rows = [Row(id: it.id, item: it.id, part: .step(step(it)), mark: mark(it))]
        }
        if cut { rows.append(Row(id: it.id + "/cut", item: it.id, part: .button("Show All of It"), tap: .whole)) }
        return keep(it, variant, rows)
    }

    /// What opens a note that devtools itself put into the conversation, such
    /// as the result of a conversation this one started (conv.NoteMark).
    static let noteMark = "[devtools note] "

    private func you(_ it: Item, open: Bool) -> [Row] {
        if it.text.hasPrefix(Self.noteMark) {
            let lines = it.text.dropFirst(Self.noteMark.count).split(separator: "\n", omittingEmptySubsequences: false)
            let text = (open ? lines[...] : lines.prefix(3)).joined(separator: "\n").plain()
            return [Row(id: it.id, item: it.id, part: .note(open || lines.count <= 3 ? text : text + "…"), mark: .said, tap: lines.count > 3 ? .fold(it.id) : nil)]
        }
        let text = it.text.plain().trimmingCharacters(in: .whitespacesAndNewlines)
        let lines = text.split(separator: "\n", omittingEmptySubsequences: false)
        let long = lines.count > Self.folded || text.count > 1200
        var rows: [Row] = []
        if long, !open {
            var short = lines.prefix(Self.folded).joined(separator: "\n")
            if short.count > 1200 { short = String(short.prefix(1200)) }
            rows.append(Row(id: it.id, item: it.id, part: .you(short + "…"), tap: .fold(it.id)))
            rows.append(Row(id: it.id + "/more", item: it.id, part: .button("Show All of It"), tap: .fold(it.id)))
        } else {
            for (n, part) in lines.chunked(40).enumerated() where !text.isEmpty {
                rows.append(Row(id: it.id + (n == 0 ? "" : "/\(n)"), item: it.id, part: .you(part.joined(separator: "\n"))))
            }
        }
        let images = max(it.images, it.image_paths.count)
        if images > 0 { rows.append(Row(id: it.id + (rows.isEmpty ? "" : "/images"), item: it.id, part: .images(count: images))) }
        if rows.isEmpty { rows.append(Row(id: it.id, item: it.id, part: .you("An empty message"))) }
        rows[0].mark = .you
        return rows
    }

    private func prose(_ it: Item) -> [Row] {
        let running = it.state == .running
        let blocks = Markdown.blocks(it.text.plain())
        var rows: [Row] = []
        for (n, b) in blocks.enumerated() {
            let id = it.id + (n == 0 ? "" : "/\(n)")
            if case .code(let text, _) = b {
                let parts = text.split(separator: "\n", omittingEmptySubsequences: false).chunked(Self.chunk)
                for (m, p) in parts.enumerated() {
                    rows.append(Row(id: id + (m == 0 ? "" : ".\(m)"), item: it.id, part: .code(p.joined(separator: "\n"), top: m == 0, bottom: m == parts.count - 1)))
                }
            } else {
                rows.append(Row(id: id, item: it.id, part: running && n == blocks.count - 1 ? .growing(b) : .text(b)))
            }
        }
        if rows.isEmpty {
            guard running else { return [] }
            rows = [Row(id: it.id, item: it.id, part: .growing(.paragraph([])))]
        }
        rows[0].mark = running ? .working : .said
        return rows
    }

    private func plan(_ it: Item, folded: Bool) -> [Row] {
        let done = it.steps.count { $0.status == "completed" }
        let title = "Plan, \(done) of \(it.steps.count) done"
        if folded { return [Row(id: it.id, item: it.id, part: .summary(title, time: "", open: false), tap: .fold(it.id))] }
        var rows = [Row(id: it.id, item: it.id, part: .title(title))]
        if !it.text.isEmpty { rows.append(Row(id: it.id + "/why", item: it.id, part: .note(it.text.plain()))) }
        for (n, s) in it.steps.enumerated() {
            let mark: Mark = switch s.status {
            case "completed": .done
            case "in_progress": .working
            default: .idle
            }
            rows.append(Row(id: it.id + "/\(n)", item: it.id, part: .planStep((mark == .working && !s.active.isEmpty ? s.active : s.text).plain(), mark)))
        }
        return rows
    }

    private func compaction(_ it: Item) -> String {
        switch it.state {
        case .running: return "Compacting"
        case .done where !it.text.isEmpty: return it.text.plain()
        case .done: return it.before > 0 ? "Compacted from \(Words.tokens(it.before)) tokens" : "Compacted"
        default: return "Not compacted"
        }
    }

    private func divider(_ s: Segment, _ at: Int) -> Row {
        var text = s.restarted ? "\(Words.harness(s.harness)) started again" : "\(Words.harness(s.harness)) from here"
        if !s.model.isEmpty { text += ", " + s.model.plain() }
        if let c = s.carried, c.turns > 0 || c.summarized > 0 {
            text += ". It got " + Words.count(c.turns, "turn")
            if c.summarized > 0 { text += " and a summary of \(c.summarized) before" }
            if c.dropped > 0 { text += ". \(Words.count(c.dropped, "turn")) did not fit" }
        }
        return Row(id: "segment/\(at)", item: "", part: .note(text), mark: .said)
    }

    // Steps.

    private mutating func steps(_ items: ArraySlice<Item>, tail: Bool, cut: Set<String>) -> [Row] {
        let id = "group/" + items.first!.id
        var folds = items
        var open: ArraySlice<Item> = []
        if tail {
            open = items.suffix(Self.shown)
            folds = items.dropLast(open.count)
        }
        let running = folds.firstIndex { $0.state == .running }
        if let r = running {
            open = items[r...]
            folds = items[..<r]
        }
        var out: [Row] = []
        if folds.count > (open.isEmpty ? Self.shown : 1) {
            let shown = toggled.contains(id)
            out.append(Row(id: id, item: "", part: .summary(Words.steps(folds), time: Words.span(folds), open: shown), tap: .fold(id), turn: items.first!.turn))
            if shown { for it in folds { out += step(it, last: false, cut: cut) } }
        } else {
            open = items
        }
        for it in open { out += step(it, last: tail && it.id == items.last!.id, cut: cut) }
        return out
    }

    private mutating func step(_ it: Item, last: Bool, cut: Set<String>) -> [Row] {
        let open = toggled.contains(it.id), cut = cut.contains(it.id)
        // What failed and what runs last show their end by themselves.
        let tail = !open && (it.state == .failed || last && it.type == .command)
        let variant = (open ? 1 : 0) + (cut ? 2 : 0) + (tail ? 4 : 0)
        if let rows = recall(it, variant) { return rows }
        if it.type == .tool, it.tool == "AskUserQuestion", it.state == .done, let rows = answered(it) { return keep(it, variant, rows) }
        var rows = [Row(id: it.id, item: it.id, part: .step(step(it)), mark: mark(it), tap: body(it) ? .fold(it.id) : nil)]
        if open {
            rows += whole(it)
            if cut { rows.append(Row(id: it.id + "/cut", item: it.id, part: .button("Show All of It"), tap: .whole)) }
        } else if tail {
            let text = (it.err.isEmpty ? it.output.isEmpty ? it.result : it.output : it.err).plain().trimmingCharacters(in: .newlines)
            let lines = text.split(separator: "\n", omittingEmptySubsequences: false).suffix(6)
            if !text.isEmpty { rows.append(Row(id: it.id + "/end", item: it.id, part: .output(lines.joined(separator: "\n"), wraps: it.type != .command), tap: .fold(it.id))) }
        }
        return keep(it, variant, rows)
    }

    private func body(_ it: Item) -> Bool {
        !it.output.isEmpty || !it.result.isEmpty || !it.err.isEmpty || !it.text.isEmpty || it.files.contains { !$0.diff.isEmpty } || it.command.contains("\n") || it.command.count > 40
    }

    /// An opened step.
    private func whole(_ it: Item) -> [Row] {
        var rows: [Row] = []
        func add(_ text: String, _ name: String) {
            let text = text.plain().trimmingCharacters(in: .newlines)
            guard !text.isEmpty else { return }
            var lines = text.split(separator: "\n", omittingEmptySubsequences: false)
            let left = lines.count - Self.most
            if left > 0 { lines = Array(lines.suffix(Self.most)) }
            if left > 0 { rows.append(Row(id: it.id + "/\(name)/left", item: it.id, part: .note("\(left) lines before these are on the machine"))) }
            for (n, p) in lines.chunked(Self.chunk).enumerated() {
                rows.append(Row(id: it.id + "/\(name)/\(n)", item: it.id, part: .output(p.joined(separator: "\n"), wraps: true)))
            }
        }
        switch it.type {
        case .command:
            for (n, p) in it.command.plain().split(separator: "\n", omittingEmptySubsequences: false).chunked(Self.chunk).enumerated() {
                rows.append(Row(id: it.id + "/command/\(n)", item: it.id, part: .code(p.joined(separator: "\n"), top: true, bottom: true)))
            }
            add(it.output, "output")
        case .fileChange:
            for (n, f) in it.files.enumerated() {
                if it.files.count > 1 { rows.append(Row(id: it.id + "/file/\(n)", item: it.id, part: .note(f.path.plain()))) }
                for (m, p) in Self.diff(f.diff).chunked(Self.chunk).enumerated() {
                    rows.append(Row(id: it.id + "/file/\(n)/\(m)", item: it.id, part: .diff(Array(p))))
                }
            }
        case .reasoning:
            for (n, b) in Markdown.blocks(it.text.plain()).enumerated() { rows.append(Row(id: it.id + "/text/\(n)", item: it.id, part: .text(b))) }
        default:
            if it.input != "{}" { add(it.input, "input") }
            add(it.result, "result")
        }
        add(it.err, "err")
        return rows
    }

    static func diff(_ text: String) -> [Row.DiffRow] {
        var out: [Row.DiffRow] = []
        for line in text.plain().split(separator: "\n", omittingEmptySubsequences: false) {
            if out.count == most { break }
            switch line.first {
            case "+" where !line.hasPrefix("+++ "): out.append(.init(op: .add, text: String(line.dropFirst())))
            case "-" where !line.hasPrefix("--- "): out.append(.init(op: .remove, text: String(line.dropFirst())))
            case "@": out.append(.init(op: .hunk, text: String(line)))
            case " ": out.append(.init(op: .context, text: String(line.dropFirst())))
            default: break
            }
        }
        return out
    }

    /// A question that was answered: the words of the question and the answer,
    /// out of what the tool was asked and what it gave back. nil when they
    /// are not found, and it is shown as any other tool.
    private func answered(_ it: Item) -> [Row]? {
        struct Asked: Decodable {
            struct Q: Decodable { var question: String }
            var questions: [Q]
        }
        guard let asked = try? JSONDecoder().decode(Asked.self, from: Data(it.input.utf8)), !asked.questions.isEmpty else { return nil }
        var rows: [Row] = []
        for (n, q) in asked.questions.enumerated() {
            guard let at = it.result.range(of: "\"\(q.question)\"=\"") else { return nil }
            var rest = it.result[at.upperBound...]
            if n + 1 < asked.questions.count, let next = rest.range(of: "\", \"\(asked.questions[n + 1].question)\"=\"") { rest = rest[..<next.lowerBound] } else if let e = rest.range(of: "\".") ?? rest.range(of: "\"", options: .backwards) { rest = rest[..<e.lowerBound] }
            rows.append(Row(id: it.id + (n == 0 ? "" : "/\(n)"), item: it.id, part: .answer(question: q.question.plain(), answer: String(rest).plain()), mark: .done))
        }
        return rows
    }

    private func mark(_ it: Item) -> Mark {
        switch it.state {
        case .running: .working
        case .done: it.type == .reasoning ? .said : .done
        case .failed: .failed
        default: .idle
        }
    }

    private func step(_ it: Item) -> Row.Step {
        var s = Row.Step(verb: "", object: "", mark: mark(it))
        switch it.type {
        case .command:
            s.verb = "Run"
            s.object = it.command.plain().split(separator: "\n").first.map(String.init) ?? ""
            if it.state == .failed { s.note = it.exit_code.map { "exit \($0)" } ?? "failed" }
        case .fileChange:
            let f = it.files.first
            s.verb = switch f?.op {
            case "add": "Add"
            case "delete": "Delete"
            default: f?.move_path.isEmpty == false ? "Move" : "Edit"
            }
            s.object = Words.path((f?.move_path.isEmpty == false ? f!.move_path : f?.path ?? "").plain(), it.cwd)
            if it.files.count > 1 { s.object += " and \(it.files.count - 1) more" }
            let (add, del) = Words.changed(it.files)
            if it.state == .done, add + del > 0 { s.note = "+\(add) −\(del)" }
        case .webSearch:
            s.verb = "Search"
            s.object = it.query.plain()
            s.mono = false
        case .reasoning:
            s.verb = "Thought"
            s.object = it.text.plain().split(separator: "\n").first.map { $0.trimmingCharacters(in: CharacterSet(charactersIn: "*# ")) } ?? ""
            s.mono = false
        case .mcp, .tool:
            s.verb = it.tool.isEmpty ? "Tool" : it.tool.plain()
            s.object = Words.subject(it.input, it.cwd).plain()
            if it.type == .mcp { s.object = s.object.isEmpty ? it.server.plain() : it.server.plain() + ", " + s.object }
        default:
            s.verb = it.type.rawValue.isEmpty ? "Step" : it.type.rawValue.plain().replacingOccurrences(of: "_", with: " ").capitalized
            s.object = it.text.plain().split(separator: "\n").first.map(String.init) ?? ""
            s.mono = false
        }
        if s.note.isEmpty {
            switch it.state {
            case .failed: s.note = "failed"
            case .declined: s.note = "declined"
            case .interrupted: s.note = "stopped"
            case .running: s.note = it.duration > 0 ? Words.clock(it.duration) : ""
            default: s.note = it.duration >= 100_000_000 ? Words.duration(it.duration) : ""
            }
        }
        return s
    }

    // Agents of the agent.

    private func agents(_ items: [Item], _ now: Date?) -> [Row] {
        /// How long it runs already. What it says of that itself is as old
        /// as its last sign of life.
        func ran(_ it: Item) -> Int64 {
            guard let now, let start = WireTime(it.started)?.date else { return it.duration }
            return max(it.duration, Int64(now.timeIntervalSince(start)) * 1_000_000_000)
        }
        func row(_ it: Item) -> Row.Step {
            let running = it.state == .running
            var s = Row.Step(verb: (it.agent.isEmpty ? it.text : it.agent).plain(), object: "", mono: false, mark: mark(it))
            s.detail = (running ? it.run?.last.isEmpty == false ? it.run!.last : it.text : it.err.isEmpty ? it.result.isEmpty ? it.text : it.result : it.err)
                .plain().split(separator: "\n").first.map(String.init) ?? ""
            s.note = running ? ran(it) > 0 ? Words.clock(ran(it)) : "" : it.state == .done ? it.duration > 0 ? Words.duration(it.duration) : "" : it.state == .failed ? "failed" : "stopped"
            return s
        }
        if items.count == 1 {
            let it = items[0]
            return [Row(id: it.id, item: it.id, part: .agent(row(it), last: true), mark: mark(it), tap: .agent, turn: it.turn)]
        }
        let running = items.count { $0.state == .running }, failed = items.count { $0.state == .failed }
        let done = items.count - running - failed
        let words = [(running, "working"), (failed, "failed"), (done, "done")].filter { $0.0 > 0 }.map { "\($0.0) \($0.1)" }.joined(separator: ", ")
        var head = Row.Step(verb: "\(items.count) agents", object: "", mono: false)
        head.detail = words
        head.mark = running > 0 ? .working : failed > 0 ? .failed : .done
        var rows = [Row(id: "agents/" + items[0].id, item: "", part: .agent(head, last: true), mark: head.mark, down: running > 0 ? .line : .rail, turn: items[0].turn)]
        for (n, it) in items.enumerated() {
            rows.append(Row(id: it.id, item: it.id, part: .agent(row(it), last: n == items.count - 1), up: running > 0 ? .line : .rail, down: running > 0 && n < items.count - 1 ? .line : .rail, first: false, last: n == items.count - 1, tap: .agent, turn: it.turn))
        }
        return rows
    }
}

extension Item {
    /// A step the agent took, as against something said.
    var isStep: Bool {
        switch type {
        case .user, .agent, .plan, .compaction, .subagent: false
        default: true
        }
    }
}

extension Array where Element == Row {
    /// The rows of one item: of its turn, and near each other.
    fileprivate func tied(_ turn: String) -> [Row] {
        var out = self
        for i in out.indices {
            out[i].turn = turn
            out[i].first = i == 0
            out[i].last = i == out.count - 1
        }
        return out
    }
}

extension Collection {
    func chunked(_ n: Int) -> [[Element]] {
        guard !isEmpty else { return [[]] }
        var out: [[Element]] = [], from = startIndex
        while from < endIndex {
            let to = index(from, offsetBy: n, limitedBy: endIndex) ?? endIndex
            out.append(Array(self[from..<to]))
            from = to
        }
        return out
    }
}
