import ActivityKit
import SwiftUI
import Transcript
import WidgetKit
import Wire

/// The Live Activity of the conversation the user follows: where it works and
/// what it does, on the Lock Screen and in the Dynamic Island.
struct FollowActivity: Widget {
    var body: some WidgetConfiguration {
        ActivityConfiguration(for: FollowAttributes.self) { context in
            FollowCard(follow: Follow(context)).widgetURL(Follow(context).url)
        } dynamicIsland: { context in
            let f = Follow(context)
            return DynamicIsland {
                DynamicIslandExpandedRegion(.leading, priority: 1) {
                    FollowName(follow: f).padding(.leading, 6).dynamicIsland(verticalPlacement: .belowIfTooWide).night()
                }
                DynamicIslandExpandedRegion(.trailing) {
                    // Beside the words, which say the time of an old one.
                    if !f.isOld { FollowTime(follow: f).font(.body.weight(.semibold)).padding(.trailing, 6).frame(maxHeight: .infinity).night() }
                }
            } compactLeading: {
                Glyph(mark: f.mark, side: 17).foregroundStyle(f.color).padding(.leading, 2).accessibilityLabel(f.spoken).night()
            } compactTrailing: {
                FollowTime(follow: f).font(.subheadline.weight(.semibold)).padding(.trailing, 2).night()
            } minimal: {
                Glyph(mark: f.mark, side: 17).foregroundStyle(f.color).accessibilityLabel(f.spoken).night()
            }
            .widgetURL(f.url)
            .keylineTint(f.color)
        }
    }
}

extension View {
    /// The island is black, whatever the phone's appearance.
    fileprivate func night() -> some View { environment(\.colorScheme, .dark) }
}

/// What is drawn of an activity, by its state and by whether that is still
/// true.
struct Follow {
    enum Phase { case working, needsYou, done, failed, ended, unknown }

    /// The project, and nothing that was written in it.
    var name: String
    var phase: Phase
    /// The machine has not said it again for so long that it may no longer
    /// be so. How a turn ended stays true.
    var isOld: Bool
    var since: Date
    /// iOS ends the activity then, and no time runs on after it.
    var until: Date
    var url: URL

    init(_ c: ActivityViewContext<FollowAttributes>) { self.init(c.attributes, c.state, isStale: c.isStale) }

    init(_ a: FollowAttributes, _ s: Wire.ActivityState, isStale: Bool) {
        name = a.project.isEmpty ? "An agent" : a.project
        phase =
            switch s.state {
            case "working": .working
            case "needs-you": .needsYou
            case "done": .done
            case "failed": .failed
            case "ended": .ended
            // A later machine says something this build has no word for.
            default: .unknown
            }
        isOld = phase == .unknown || isStale && (phase == .working || phase == .needsYou)
        // The clock of the machine may be ahead.
        since = min(Date(timeIntervalSince1970: TimeInterval(s.since)), Date())
        until = max(a.started.addingTimeInterval(FollowAttributes.limit), since.addingTimeInterval(1))
        url = GlanceTarget.conversation(machine: a.machine, id: a.conversation).url
    }

    var mark: Mark {
        if isOld { return .unknown }
        return switch phase {
        case .working: .working
        case .needsYou: .needsYou
        case .done: .done
        case .failed: .failed
        case .ended: .idle
        case .unknown: .unknown
        }
    }

    var color: Color {
        if isOld { return Color(uiColor: Palette.muted) }
        return switch phase {
        case .working: Color(uiColor: Palette.line)
        case .needsYou: Color(uiColor: Palette.signal)
        case .failed: Color(uiColor: Palette.fault)
        case .done: Color(uiColor: Palette.ink)
        case .ended, .unknown: Color(uiColor: Palette.muted)
        }
    }

    var clock: String { Times.clock(since, Date()) }

    /// What it does, below its name.
    var words: String {
        switch phase {
        case .working: isOld ? "Was working at \(clock)" : "Working"
        case .needsYou: isOld ? "Had a question at \(clock)" : "Has a question"
        case .done: "Done"
        case .failed: "Failed"
        case .ended: "No longer runs"
        case .unknown: "Last heard of at \(clock)"
        }
    }

    var spoken: String { "\(name), \(words)" }
}

/// Its time: how long it works, how long it waits, or when it was last known.
/// The system moves the first two on by itself.
struct FollowTime: View {
    var follow: Follow

    var body: some View {
        time.monospacedDigit().lineLimit(1).foregroundStyle(follow.color)
    }

    @ViewBuilder private var time: some View {
        if follow.isOld || follow.phase != .working && follow.phase != .needsYou {
            Text(verbatim: follow.clock)
        } else if follow.phase == .needsYou {
            // As below: what moves on by itself has no width of its own.
            Text(verbatim: "00 min").hidden().overlay(alignment: .trailing) { Minutes(since: follow.since).multilineTextAlignment(.trailing) }
        } else {
            // A running time takes all the width it can get. It is drawn
            // again every 20 minutes, so its hours have a place in time.
            let hours = Date().timeIntervalSince(follow.since) > 35 * 60
            Text(verbatim: hours ? "0:00:00" : "00:00").hidden().overlay(alignment: .trailing) {
                Text(timerInterval: follow.since...follow.until, countsDown: false).multilineTextAlignment(.trailing)
            }
        }
    }
}

/// "2 min", and later "3 h", without being drawn anew.
struct Minutes: View {
    var since: Date
    var body: some View {
        Text(.durationOffset(to: since), format: .units(allowed: [.days, .hours, .minutes], width: .abbreviated, maximumUnitCount: 1, fractionalPart: .hide(rounded: .down)))
    }
}

/// The mark, the project and what it does. There is nothing in it to hide on
/// a locked phone.
struct FollowName: View {
    var follow: Follow

    var body: some View {
        HStack(spacing: 11) {
            Glyph(mark: follow.mark).foregroundStyle(follow.color)
            VStack(alignment: .leading, spacing: 0) {
                Text(verbatim: follow.name).font(.body.weight(.semibold)).foregroundStyle(Color(uiColor: Palette.ink))
                Text(verbatim: follow.words).font(.subheadline.weight(.medium)).foregroundStyle(Color(uiColor: Palette.muted))
            }
            .lineLimit(1)
        }
        .accessibilityElement(children: .combine)
    }
}

/// On the Lock Screen, and as a banner.
struct FollowCard: View {
    var follow: Follow

    var body: some View {
        HStack(spacing: 11) {
            FollowName(follow: follow).frame(maxWidth: .infinity, alignment: .leading)
            if !follow.isOld { FollowTime(follow: follow).font(.title2.weight(.semibold)) }
        }
        .padding(16)
    }
}
