import Foundation
import Wire

/// How the transcript, and the screens around it, say amounts.
public enum Words {
    public static func harness(_ h: HarnessName) -> String {
        switch h {
        case .claude: "Claude Code"
        case .codex: "Codex"
        default: h.rawValue.isEmpty ? "The agent" : h.rawValue
        }
    }

    public static func count(_ n: Int, _ one: String, _ many: String? = nil) -> String {
        n == 1 ? "1 \(one)" : "\(n) \(many ?? one + "s")"
    }

    static func tokens(_ n: Int64) -> String { n < 1000 ? "\(n)" : "\(n / 1000)k" }

    /// "3.1s", "1m 48s", "2h 5m", out of nanoseconds.
    public static func duration(_ ns: Int64) -> String {
        let s = Double(ns) / 1e9
        if s < 10 { return String(format: "%.1fs", locale: nil, s) }
        let n = Int(s.rounded())
        if n < 60 { return "\(n)s" }
        if n < 3600 { return "\(n / 60)m \(n % 60 < 10 ? "0" : "")\(n % 60)s" }
        return "\(n / 3600)h \(n % 3600 / 60)m"
    }

    /// "2:31", for what still runs.
    public static func clock(_ ns: Int64) -> String {
        let n = Int(ns / 1_000_000_000)
        let two = { (v: Int) in (v < 10 ? "0" : "") + "\(v)" }
        return n < 3600 ? "\(n / 60):\(two(n % 60))" : "\(n / 3600):\(two(n % 3600 / 60)):\(two(n % 60))"
    }

    /// "4 edits, 2 commands".
    static func steps(_ items: some Collection<Item>) -> String {
        var edits = 0, commands = 0, searches = 0, thoughts = 0, others = 0, failed = 0
        for it in items {
            switch it.type {
            case .fileChange: edits += max(it.files.count, 1)
            case .command: commands += 1
            case .webSearch: searches += 1
            case .reasoning: thoughts += 1
            default: others += 1
            }
            if it.state == .failed { failed += 1 }
        }
        var parts: [String] = []
        if edits > 0 { parts.append(count(edits, "edit")) }
        if commands > 0 { parts.append(count(commands, "command")) }
        if searches > 0 { parts.append(count(searches, "search", "searches")) }
        if others > 0 { parts.append(count(others, "tool call")) }
        if parts.isEmpty { parts.append(count(thoughts, "thought")) }
        if failed > 0 { parts.append("\(failed) failed") }
        return parts.joined(separator: ", ")
    }

    /// From the start of the first to the end of the last, or the sum where
    /// the times are missing.
    static func span(_ items: some Collection<Item>) -> String {
        let sum = items.reduce(Int64(0)) { $0 + $1.duration }
        var ns = sum
        let a = Array(items.prefix(1)).first.flatMap { date($0.started) }
        if let a, let z = items.compactMap({ i in date(i.started).map { $0.addingTimeInterval(Double(i.duration) / 1e9) } }).max() {
            ns = max(sum, Int64(z.timeIntervalSince(a) * 1e9))
        }
        return ns > 0 ? duration(ns) : ""
    }

    /// RFC 3339 with up to nine decimals.
    public static func date(_ s: String) -> Date? {
        guard s.count >= 20 else { return nil }
        if let d = try? Date(s, strategy: .iso8601) { return d }
        guard let dot = s.firstIndex(of: ".") else { return nil }
        let rest = s[s.index(after: dot)...]
        let digits = rest.prefix { $0.isNumber }
        guard let whole = try? Date(String(s[..<dot]) + rest.dropFirst(digits.count), strategy: .iso8601) else { return nil }
        return whole.addingTimeInterval(Double("0." + digits) ?? 0)
    }

    /// The lines that came and went, out of the diffs.
    public static func changed(_ files: [ChangedFile]) -> (Int, Int) {
        var add = 0, del = 0
        for f in files {
            var start = true
            var three: [UInt8] = []
            for b in f.diff.utf8 {
                if start { three = [] }
                start = b == 10
                if three.count < 4 {
                    three.append(b)
                    if three.count == 1 {
                        if b == 43 { add += 1 } else if b == 45 { del += 1 }
                    } else if three.count == 4 {
                        if three == [43, 43, 43, 32] { add -= 1 } else if three == [45, 45, 45, 32] { del -= 1 }
                    }
                }
            }
        }
        return (add, del)
    }

    /// A path below the directory of the conversation without that directory.
    static func path(_ p: String, _ cwd: String) -> String {
        !cwd.isEmpty && p.hasPrefix(cwd + "/") ? String(p.dropFirst(cwd.count + 1)) : p
    }

    /// What a tool was called about: the first telling argument.
    static func subject(_ input: String, _ cwd: String) -> String {
        guard input.utf8.count < 256 << 10, let o = try? JSONDecoder().decode([String: JSONValue].self, from: Data(input.utf8)) else { return "" }
        for key in ["file_path", "path", "notebook_path", "pattern", "query", "url", "command", "description", "name", "prompt"] {
            if case .string(let s)? = o[key], !s.isEmpty { return path(s.split(separator: "\n").first.map(String.init) ?? "", cwd) }
        }
        return ""
    }
}
