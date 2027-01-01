import Foundation

// Folding the events of a conversation into its state, exactly as
// conv.State.Apply and the fold of internal/ai/wire/remote.go do. The
// examples of internal/ai/wire/testdata/folding hold both to the same
// result; a change of one side without the other fails there.

/// The bounds of conv.
enum FoldBound {
    static let items = 5000
    static let segments = 1000
    static let mcpFailed = 4 << 10
}

extension ConversationEvent {
    /// Whether the state has to be taken again (ai.state) rather than, or
    /// after, folding this event: after a resync, after a rewind, whose cut
    /// the host knows better, and after an event this build does not know
    /// (docs/mobile-protocol.md, section 6).
    public var needsState: Bool {
        switch kind {
        case .harness: harness == nil || !Self.known.contains(harness!.kind)
        case .status, .title, .queue: false
        case .segment: segment == nil
        default: true
        }
    }

    private static let known: Set<HarnessEventKind> = [.session, .turn, .item, .delta, .request, .resolved, .usage, .status, .notice, .limit]
}

extension ConversationState {
    /// Folds one event in. `cut` holds the ids of the items that are held
    /// cut and follows what the event says of them. The caller drops events
    /// whose `seq` the state has passed. An event of an unknown kind only
    /// moves `seq`.
    public mutating func fold(_ event: ConversationEvent, cut: inout Set<String>) {
        if event.seq != 0 { seq = event.seq }
        switch event.kind {
        case .harness:
            guard let e = event.harness else { return }
            apply(e)
            note(e, truncated: event.truncated, &cut)
        case .status: status = event.status
        case .title: title = event.title
        case .queue: queue = event.queue
        case .rewind:
            if let r = event.rewind { rewind(before: r.item) }
        case .segment:
            guard let s = event.segment else { return }
            add(s)
            // Until the session event that follows says what the new session
            // is, it is the segment's.
            session = .with { [cwd = session.cwd] in
                $0.harness = s.harness
                $0.model = s.model
                $0.cwd = cwd
            }
        default: break
        }
    }

    /// An item snapshot marked truncated is held cut, one that is not is
    /// whole again, and a truncated delta leaves its item cut.
    private func note(_ e: HarnessEvent, truncated: Bool, _ cut: inout Set<String>) {
        if let item = e.item {
            if truncated { cut.insert(item.id) } else { cut.remove(item.id) }
        } else if let delta = e.delta, truncated {
            cut.insert(delta.item)
        }
    }

    private mutating func apply(_ e: HarnessEvent) {
        if let s = e.session {
            session = s
            if let last = segments.indices.last, !s.model.isEmpty, segments[last].harness == s.harness, !segments[last].reported {
                segments[last].model = s.model
                segments[last].reported = true
            }
        } else if let t = e.turn {
            apply(t, at: e.at)
        } else if let item = e.item {
            put(item)
        } else if let d = e.delta {
            // The item a delta belongs to is nearly always one of the last.
            guard let i = items.lastIndex(where: { $0.id == d.item }) else { return }
            switch d.field {
            case "text", "thinking": items[i].text += d.text
            case "output": items[i].output += d.text
            default: break
            }
        } else if let r = e.request {
            requests.removeAll { $0.id == r.id }
            requests.append(r)
        } else if let r = e.resolved {
            requests.removeAll { $0.id == r.id }
        } else if let u = e.usage {
            usage = u
        } else if let l = e.limit {
            limit = l
        } else if let n = e.notice {
            switch n.code {
            case "mcp_failed": mcp_failed = n.text.cut(bytes: FoldBound.mcpFailed)
            case "stalled", "retry_stalled": stall = n
            case "stall_cleared": stall = nil
            default: break
            }
        }
    }

    private mutating func apply(_ t: Turn, at: String) {
        if t.phase == "started" {
            turn = t.id
        } else if turn == t.id || t.id.isEmpty {
            turn = ""
        }
        if t.status == .failed && t.class == "limit" {
            // The reset an earlier report told still holds, unless it had
            // passed when the turn ended: that was the window before.
            var l = limit.flatMap { $0.expired(at: at) ? nil : $0 } ?? UsageLimit()
            l.reached = true
            limit = l
        }
        if t.status == .ok, limit?.reached == true {
            limit?.reached = false
            if limit == UsageLimit() { limit = nil }
        }
    }

    private mutating func put(_ item: Item) {
        if let i = items.lastIndex(where: { $0.id == item.id }) {
            items[i] = item
            return
        }
        items.append(item)
        if items.count > FoldBound.items {
            let drop = FoldBound.items / 10
            items.removeFirst(drop)
            omitted += drop
            history = max(0, history - drop)
        }
    }

    /// The start of a harness session: what belonged to the session before
    /// goes with it. The same harness started again keeps usage and limit.
    private mutating func add(_ s: Segment) {
        segments.append(s)
        if segments.count > FoldBound.segments { segments.removeFirst(segments.count - FoldBound.segments) }
        harness = s.harness
        turn = ""
        requests = []
        if !s.restarted {
            usage = nil
            limit = nil
        }
        mcp_failed = ""
        stall = nil
    }

    /// Goes back to before an item, as near as an event can. An item that is
    /// not held takes every one that is.
    private mutating func rewind(before item: String) {
        let i = items.firstIndex { $0.id == item } ?? 0
        items.removeSubrange(i...)
        history = min(history, i)
        let at = omitted + i
        segments.removeAll { $0.at_item >= at }
        turn = ""
        requests = []
        queue = []
        usage = nil
    }
}

extension UsageLimit {
    /// Whether the window had started again at the time `at`, RFC 3339. An
    /// unknown reset never has.
    func expired(at: String) -> Bool {
        guard let reset = WireTime(resets_at), let now = WireTime(at) else { return false }
        return now >= reset
    }

    /// Whether its reset has passed: no harness says so by itself.
    public func expired(now: Date) -> Bool {
        guard let reset = WireTime(resets_at) else { return false }
        return now >= reset.date
    }
}

/// A time of the conversation protocol: RFC 3339 with up to nine decimals.
public struct WireTime: Hashable, Comparable, Sendable {
    /// Unix seconds and the nanoseconds after them.
    public var seconds: Int64
    public var nanoseconds: Int64

    /// nil for a text that is no time, for "", and for Go's zero time,
    /// which means unknown.
    public init?(_ text: String) {
        // 2026-12-29T09:41:00.123456789+01:00
        let b = Array(text.utf8)
        func number(_ from: Int, _ count: Int) -> Int? {
            guard from + count <= b.count else { return nil }
            var n = 0
            for c in b[from..<from + count] {
                guard (0x30...0x39).contains(c) else { return nil }
                n = n * 10 + Int(c - 0x30)
            }
            return n
        }
        func has(_ c: Character, at i: Int) -> Bool { i < b.count && b[i] == c.asciiValue }
        guard let year = number(0, 4), has("-", at: 4), let month = number(5, 2), has("-", at: 7), let day = number(8, 2),
            has("T", at: 10), let hour = number(11, 2), has(":", at: 13), let minute = number(14, 2), has(":", at: 16), let second = number(17, 2),
            (1...12).contains(month), (1...31).contains(day), hour < 24, minute < 60, second <= 60, year > 1
        else { return nil }
        var i = 19, nanos: Int64 = 0
        if has(".", at: i) {
            var scale: Int64 = 100_000_000
            i += 1
            let first = i
            while i < b.count, (0x30...0x39).contains(b[i]) {
                nanos += Int64(b[i] - 0x30) * scale
                scale /= 10
                i += 1
            }
            guard i > first else { return nil }
        }
        var offset = 0
        if has("Z", at: i) {
            guard i + 1 == b.count else { return nil }
        } else {
            guard has("+", at: i) || has("-", at: i), let h = number(i + 1, 2), has(":", at: i + 3), let m = number(i + 4, 2), i + 6 == b.count else { return nil }
            offset = (h * 3600 + m * 60) * (has("-", at: i) ? -1 : 1)
        }
        // Days since 1970 of a date of the Gregorian calendar.
        let y = month > 2 ? year : year - 1, era = y / 400, yoe = y - era * 400
        let doy = (153 * (month + (month > 2 ? -3 : 9)) + 2) / 5 + day - 1
        let days = era * 146_097 + yoe * 365 + yoe / 4 - yoe / 100 + doy - 719_468
        seconds = Int64(days * 86_400 + hour * 3600 + minute * 60 + second - offset)
        nanoseconds = nanos
    }

    public var date: Date { Date(timeIntervalSince1970: TimeInterval(seconds) + TimeInterval(nanoseconds) / 1e9) }

    public static func < (a: Self, b: Self) -> Bool { (a.seconds, a.nanoseconds) < (b.seconds, b.nanoseconds) }
}

extension String {
    /// The text cut to at most `bytes` bytes of UTF-8 between two scalars
    /// (conv.CutText).
    func cut(bytes: Int) -> String {
        guard utf8.count > bytes else { return self }
        var end = utf8.index(utf8.startIndex, offsetBy: bytes)
        while end > startIndex, end.samePosition(in: unicodeScalars) == nil { end = utf8.index(before: end) }
        return String(unicodeScalars[..<end])
    }
}
