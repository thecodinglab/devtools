import SwiftUI
import Transcript
import WidgetKit
import Wire

/// The agents that need the user, as this phone last heard: by the last
/// notification or the last visit (PushInbox). It asks no machine, and says
/// how old it is.
struct WaitsWidget: Widget {
    var body: some WidgetConfiguration {
        StaticConfiguration(kind: PushInbox.widget, provider: WaitsProvider()) { WaitsView(waits: $0) }
            .configurationDisplayName("Needs you")
            .description("The agents that wait for you, as this device last heard.")
            .supportedFamilies([.systemSmall, .systemMedium, .accessoryCircular, .accessoryRectangular])
    }
}

struct Waits: TimelineEntry {
    struct Row: Hashable {
        var project: String
        var text: String
        var since: Date
        var url: URL
    }
    var date: Date
    var count = 0
    var rows: [Row] = []
    /// When a machine was last heard, nil before the first time.
    var heard: Date?
    /// What was kept cannot be read, as before the first unlock after a
    /// restart.
    var unreadable = false

    init(date: Date) { self.date = date }

    init(_ c: PushInbox.Contents, date: Date) {
        self.date = date
        count = c.badge
        heard = c.machines.values.map(\.at).max()
        rows = c.machines.flatMap { machine, w in
            w.notes.map { n in
                Row(project: n.project, text: n.text, since: n.since, url: Self.target(machine, n).url)
            }
        }
        .sorted { $0.since > $1.since }
    }

    private static func target(_ machine: String, _ n: PushInbox.Note) -> GlanceTarget {
        if !n.conversation.isEmpty { return .conversation(machine: machine, id: n.conversation) }
        if let pane = n.pane, !pane.isEmpty { return .pane(machine: machine, id: pane) }
        return .agents
    }

    /// Before there is anything, and in the gallery.
    static let sample: Self = {
        var w = Self(date: Date())
        w.count = 2
        w.heard = w.date
        w.rows = [
            Row(project: "orchard", text: "How should existing sessions be handled?", since: w.date - 120, url: GlanceTarget.agents.url),
            Row(project: "ferry", text: "What should happen to rows that cannot be read?", since: w.date - 360, url: GlanceTarget.agents.url),
        ]
        return w
    }()

    var needs: String { count == 1 ? "needs you" : "need you" }
    var title: String {
        if unreadable { return "Unlock to see" }
        if heard == nil { return "Nothing heard yet" }
        return count == 0 ? "Nothing needs you" : "\(count) \(needs)"
    }
    var asOf: String { heard.map { "As of " + Times.clock($0, date) } ?? (unreadable ? "Not read since the restart" : "Open devtools once") }
    /// One leads to its conversation, several to the list.
    var url: URL { count == 1 && rows.count == 1 ? rows[0].url : GlanceTarget.agents.url }
}

struct WaitsProvider: TimelineProvider {
    func placeholder(in _: Context) -> Waits { .sample }

    func getSnapshot(in context: Context, completion: @escaping (Waits) -> Void) {
        let now = read(Date())
        completion(context.isPreview && now.count == 0 ? .sample : now)
    }

    /// The app and the notification extension have it drawn again when the
    /// numbers change; midnight changes only how the time is said.
    func getTimeline(in _: Context, completion: @escaping (Timeline<Waits>) -> Void) {
        let now = read(Date())
        var entries = [now]
        if var later = Optional(now), let next = Calendar.current.nextDate(after: now.date, matching: DateComponents(hour: 0, minute: 0), matchingPolicy: .nextTime) {
            later.date = next
            entries.append(later)
        }
        // What could not be read is tried again by itself.
        completion(Timeline(entries: entries, policy: now.unreadable ? .after(now.date + 15 * 60) : .atEnd))
    }

    private func read(_ now: Date) -> Waits {
        guard let shared = FileManager.default.containerURL(forSecurityApplicationGroupIdentifier: Identifiers.appGroup), let c = try? PushInbox(directory: shared).contents() else {
            var w = Waits(date: now)
            w.unreadable = true
            return w
        }
        return Waits(c, date: now)
    }
}

struct WaitsView: View {
    var waits: Waits
    @Environment(\.widgetFamily) private var family
    @Environment(\.widgetRenderingMode) private var mode
    @Environment(\.redactionReasons) private var redacted

    var body: some View {
        Group {
            switch family {
            case .accessoryCircular: circular
            case .accessoryRectangular: rectangular
            case .systemMedium where !waits.rows.isEmpty: medium
            default: small
            }
        }
        .containerBackground(for: .widget) { Color(uiColor: Palette.cell) }
        .widgetURL(waits.url)
    }

    // Tinted, clear and on the Lock Screen, the system takes the colours
    // away and leaves how opaque something is.
    private var ink: AnyShapeStyle { mode == .fullColor ? AnyShapeStyle(Color(uiColor: Palette.ink)) : AnyShapeStyle(.primary) }
    private var muted: AnyShapeStyle { mode == .fullColor ? AnyShapeStyle(Color(uiColor: Palette.muted)) : AnyShapeStyle(.secondary) }
    private var signal: AnyShapeStyle { mode == .fullColor ? AnyShapeStyle(Color(uiColor: Palette.signal)) : AnyShapeStyle(.primary) }
    private var quiet: Bool { waits.count == 0 }
    private var mark: Mark { waits.heard == nil ? .unknown : quiet ? .idle : .needsYou }

    private var asOf: some View { Text(verbatim: waits.asOf).font(.footnote).foregroundStyle(muted).lineLimit(1).minimumScaleFactor(0.8) }

    // The Home Screen.

    private var small: some View {
        VStack(alignment: .leading, spacing: 0) {
            Glyph(mark: mark).foregroundStyle(quiet ? muted : signal).widgetAccentable()
            Spacer(minLength: 6)
            if quiet {
                Text(verbatim: waits.title).font(.headline).foregroundStyle(ink)
            } else {
                Text(waits.count, format: .number).font(.system(size: 44, weight: .bold).width(.expanded)).foregroundStyle(ink).widgetAccentable()
                    .lineLimit(1).minimumScaleFactor(0.5).padding(.vertical, -4)
                Text(verbatim: waits.needs).font(.headline).foregroundStyle(ink)
            }
            asOf
            Spacer(minLength: 0)
        }
        .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .leading)
        .accessibilityElement(children: .ignore)
        .accessibilityLabel("\(waits.title). \(waits.asOf)")
    }

    /// As many of them as there is room for at the size of the text.
    private var medium: some View {
        ViewThatFits(in: .vertical) {
            list(2)
            list(1)
            small
        }
        .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .topLeading)
    }

    private func list(_ most: Int) -> some View {
        let rows = Array(waits.rows.prefix(most)), more = waits.count - rows.count
        return VStack(alignment: .leading, spacing: 0) {
            Text(verbatim: waits.title).font(.headline.width(.expanded).weight(.bold)).foregroundStyle(ink).widgetAccentable().padding(.bottom, 5)
            ForEach(Array(rows.enumerated()), id: \.offset) { i, r in
                Link(destination: r.url) { row(r, last: i == rows.count - 1) }
            }
            HStack(spacing: 6) {
                if more > 0 { Text(verbatim: "\(more) more.").font(.footnote.weight(.semibold)).foregroundStyle(ink) }
                asOf
            }
            .padding(.leading, 30)
        }
    }

    private func row(_ r: Waits.Row, last: Bool) -> some View {
        // Without the user's leave no question is kept outside the app, so
        // there is none to show. On a locked phone that hides what is in its
        // widgets the words are others, not only drawn over: VoiceOver reads
        // what is there.
        let hides = r.text.isEmpty || redacted.contains(.privacy)
        return HStack(alignment: .top, spacing: 10) {
            Glyph(mark: .needsYou, side: 20).foregroundStyle(signal).widgetAccentable()
            VStack(alignment: .leading, spacing: 0) {
                HStack(alignment: .firstTextBaseline) {
                    Text(verbatim: r.project).font(.subheadline.weight(.semibold)).foregroundStyle(ink)
                    Spacer(minLength: 8)
                    Minutes(since: min(r.since, waits.date)).font(.footnote).foregroundStyle(muted).multilineTextAlignment(.trailing)
                }
                Text(verbatim: hides ? "Has a question" : r.text).font(.footnote).foregroundStyle(muted).privacySensitive(!hides)
            }
            .lineLimit(1)
        }
        .padding(.bottom, 6)
        .background(alignment: .topLeading) {
            // The line of the app, from one to the next.
            if !last { Capsule().frame(width: 2).foregroundStyle(signal).opacity(0.5).padding(.leading, 9).padding(.top, 23).padding(.bottom, 2) }
        }
        .contentShape(.rect)
        .accessibilityElement(children: .combine)
    }

    // The Lock Screen.

    private var circular: some View {
        ZStack {
            AccessoryWidgetBackground()
            VStack(spacing: 1) {
                Glyph(mark: mark, side: 17).widgetAccentable()
                Text(verbatim: waits.heard == nil ? "–" : "\(waits.count)").font(.system(size: 21, weight: .bold).width(.expanded)).minimumScaleFactor(0.5).lineLimit(1)
            }
            .padding(4)
        }
        .accessibilityElement(children: .ignore)
        .accessibilityLabel("\(waits.title). \(waits.asOf)")
    }

    private var rectangular: some View {
        let names = waits.rows.map(\.project).reduce(into: [String]()) { if !$0.contains($1) { $0.append($1) } }
        return VStack(alignment: .leading, spacing: 0) {
            if quiet || names.isEmpty {
                Text(verbatim: waits.title).font(.headline).widgetAccentable()
                asOf
            } else {
                ForEach(names.prefix(2), id: \.self) { Text(verbatim: $0).font(.headline).widgetAccentable() }
                Text(verbatim: names.count > 2 || waits.count > names.count ? "\(waits.count) need you" : waits.needs).font(.footnote.weight(.medium))
                if names.count == 1 { asOf }
            }
        }
        .lineLimit(1)
        .frame(maxWidth: .infinity, alignment: .leading)
        .accessibilityElement(children: .ignore)
        .accessibilityLabel("\(waits.title): \(names.joined(separator: ", ")). \(waits.asOf)")
    }
}
