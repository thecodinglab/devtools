import Foundation

/// How the screens say when. Relative while it is news, by the clock for what
/// may no longer be true.
enum Times {
    /// "now", "2 min", "3 h", "Fri", "14 Dec".
    static func ago(_ d: Date, _ now: Date) -> String {
        let s = now.timeIntervalSince(d)
        if s < 60 { return "now" }
        if s < 3600 { return "\(Int(s / 60)) min" }
        if s < 24 * 3600 { return "\(Int(s / 3600)) h" }
        if s < 6 * 24 * 3600 { return d.formatted(Date.FormatStyle(locale: Locale(identifier: "en_GB")).weekday(.abbreviated)) }
        return d.formatted(Date.FormatStyle(locale: Locale(identifier: "en_GB")).day().month(.abbreviated))
    }

    /// The same as a sentence says it: "2 minutes".
    static func spoken(_ d: Date, _ now: Date) -> String {
        let s = now.timeIntervalSince(d)
        if s < 60 { return "just now" }
        if s < 3600 { let n = Int(s / 60); return n == 1 ? "1 minute ago" : "\(n) minutes ago" }
        if s < 24 * 3600 { let n = Int(s / 3600); return n == 1 ? "1 hour ago" : "\(n) hours ago" }
        return "on " + d.formatted(date: .abbreviated, time: .omitted)
    }

    /// "09:38" today, else with the day.
    static func clock(_ d: Date, _ now: Date) -> String {
        let time = d.formatted(Date.VerbatimFormatStyle(format: "\(hour: .twoDigits(clock: .twentyFourHour, hourCycle: .zeroBased)):\(minute: .twoDigits)", timeZone: .current, calendar: .current))
        if Calendar.current.isDate(d, inSameDayAs: now) { return time }
        return ago(d, now)
    }

    /// "since 09:12", "since Sunday".
    static func since(_ d: Date, _ now: Date) -> String {
        if Calendar.current.isDate(d, inSameDayAs: now) { return "since " + clock(d, now) }
        if now.timeIntervalSince(d) < 6 * 24 * 3600 { return "since " + d.formatted(Date.FormatStyle(locale: Locale(identifier: "en_GB")).weekday(.wide)) }
        return "since " + ago(d, now)
    }

    static func date(_ ms: Int64) -> Date { Date(timeIntervalSince1970: TimeInterval(ms) / 1000) }
}
