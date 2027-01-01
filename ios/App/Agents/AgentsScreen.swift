import Store
import SwiftUI
import Transcript
import Wire

/// The first screen: how many agents need the user, and what they ask. Then
/// what failed, finished and works.
struct AgentsScreen: View {
    @Environment(AppModel.self) private var app
    @Environment(Navigator.self) private var nav
    @Environment(\.accessibilityReduceMotion) private var still
    /// The headline has left the screen, and the bar says it.
    @State private var passed = false

    var body: some View {
        let list = AgentList(app)
        ScrollView {
            LazyVStack(alignment: .leading, spacing: 0) {
                // In the content, not the large title of the bar: that one
                // stops growing with the text.
                Text(list.title).headline().contentTransition(.numericText()).accessibilityAddTraits(.isHeader)
                    .animation(still ? .none : .snappy, value: list.title)
                    .padding(.horizontal, 16).padding(.top, 2).padding(.bottom, 8)
                    .onScrollVisibilityChange(threshold: 0.2) { passed = !$0 }
                if app.offline { NoConnection() }
                if list.isEmpty {
                    NothingRuns()
                } else if list.asks.isEmpty, list.failed.isEmpty, !app.offline {
                    WhenThatChanges().padding(.leading, Gutter.text).padding(.trailing, Gutter.trailing).padding(.bottom, 8)
                }
                ForEach(list.sections) { s in
                    if !s.title.isEmpty { SectionTitle(s.title).padding(.leading, Gutter.text) }
                    ForEach(s.rows) { row in
                        if s.asks {
                            AskRow(row: row, whole: !row.stale || row.id == s.rows.first?.id)
                        } else {
                            AgentLine(row: row, tells: list.tells)
                        }
                    }
                }
            }
            .padding(.bottom, 24)
        }
        .background(Color.ground)
        .navigationTitle(list.title)
        .toolbarTitleDisplayMode(.inline)
        .toolbar {
            ToolbarItem(placement: .principal) { Text(list.title).font(.headline).opacity(passed ? 1 : 0).accessibilityHidden(true) }
            ToolbarItem(placement: .primaryAction) {
                Button("New Conversation", systemImage: "plus") { nav.sheet = .new(nil) }.disabled(app.offline)
            }
        }
    }
}

/// Whether the user hears of it, which is not claimed when nothing would
/// come.
private struct WhenThatChanges: View {
    @Environment(AppModel.self) private var app

    var body: some View {
        if app.isSilent {
            VStack(alignment: .leading, spacing: 8) {
                Text("Notifications are off.").quiet()
                Button("Allow Notifications") { app.allowNotifications() }.buttonStyle(.small)
            }
        } else if app.allowed != nil, app.source.machines.contains(where: { $0.info?.notifies == true }) {
            Text("You get a notification when that changes.").quiet()
        }
    }
}

/// The agents in the order of the screen, and its title.
@MainActor
struct AgentList {
    struct Part: Identifiable {
        var id: String
        var title = ""
        var rows: [AgentRow]
        var asks = false
    }
    let asks, failed: [AgentRow]
    let sections: [Part]
    let title: String
    /// Nothing waits, so there is room for what the finished ones said.
    let tells: Bool

    var isEmpty: Bool { sections.isEmpty }

    /// The two parts of the sidebar of a wide window: what waits or failed,
    /// and the others.
    var aside: (first: [AgentRow], others: [AgentRow]) {
        let first = asks.isEmpty ? failed : asks, there = Set(first.map(\.id))
        return (first, sections.flatMap(\.rows).filter { !there.contains($0.id) })
    }

    init(_ app: AppModel) {
        // A subagent's conversation belongs to the one that started it.
        let all = app.source.agents.filter { $0.parent.isEmpty }
        func with(_ s: RowStatus) -> [AgentRow] { all.filter { $0.status == s } }
        let asks = with(.needsYou), failed = with(.failed)
        // What was just answered stays where it was for a moment.
        let answered = all.filter { a in a.status != .needsYou && a.conversation.map { app.given[$0] != nil && a.answering == .answered } ?? false }
        let there = Set(answered.map(\.id))
        func rest(_ s: RowStatus) -> [AgentRow] { with(s).filter { !there.contains($0.id) } }
        self.asks = asks
        self.failed = failed
        tells = asks.isEmpty && answered.isEmpty && !app.offline
        var parts = [Part(id: "asks", rows: answered + asks, asks: true), Part(id: "failed", rows: rest(.failed))]
        if tells {
            parts += [
                Part(id: "working", rows: rest(.working)), Part(id: "done", title: "Finished while you were away", rows: rest(.done)),
            ]
        } else if app.offline {
            parts += [Part(id: "rest", rows: rest(.working) + rest(.done))]
        } else {
            parts += [Part(id: "rest", rows: rest(.done) + rest(.working))]
        }
        parts.append(Part(id: "idle", title: "Idle", rows: rest(.idle)))
        sections = parts.filter { !$0.rows.isEmpty }
        title =
            if !asks.isEmpty {
                app.offline ? "\(asks.count) needed you" : asks.count == 1 ? "1 needs you" : "\(asks.count) need you"
            } else if !failed.isEmpty {
                "\(failed.count) failed"
            } else {
                app.offline ? "No connection" : "Nothing needs you"
            }
    }
}

struct SectionTitle: View {
    var text: String
    init(_ text: String) { self.text = text }
    var body: some View {
        Text(verbatim: text).font(.subheadline.weight(.semibold)).foregroundStyle(Color.muted).accessibilityAddTraits(.isHeader)
            .padding(.top, 22).padding(.bottom, 4).padding(.trailing, Gutter.trailing)
    }
}

/// Project, branch and time of an agent. Beside each other while they fit.
struct AgentHead: View {
    var row: AgentRow
    var offline: Bool
    /// Another time than since when it is so.
    var now: String?
    @Environment(AppModel.self) private var app
    @Environment(\.dynamicTypeSize) private var size

    var body: some View {
        if size.stacks {
            VStack(alignment: .leading, spacing: 0) {
                project.lineLimit(nil)
                branch.lineLimit(nil)
                time
            }
        } else {
            HStack(alignment: .firstTextBaseline, spacing: 8) {
                project.lineLimit(1).layoutPriority(1)
                branch.lineLimit(1).truncationMode(.middle)
                Spacer(minLength: 0)
                time.layoutPriority(2)
            }
        }
    }

    private var project: some View { Text(verbatim: row.project.isEmpty ? row.title : row.project).font(.body.weight(.semibold)).foregroundStyle(Color.ink) }
    private var branch: some View { Text(verbatim: row.branch).mono().foregroundStyle(Color.muted) }
    private var time: some View { Text(verbatim: now ?? (offline || row.stale ? Times.clock(row.since, app.now) : Times.ago(row.since, app.now))).quiet(.footnote).monospacedDigit() }
}

extension AgentRow {
    /// What VoiceOver says of it, before its text.
    @MainActor func spoken(_ mark: Mark, _ now: Date) -> String {
        [project.isEmpty ? nil : project, branch.isEmpty ? nil : "branch " + branch, stale ? "last known" : mark.word, Times.spoken(since, now)]
            .compactMap(\.self).joined(separator: ", ")
    }

    var route: Route { conversation.map(Route.conversation) ?? .plain(id) }

    var mark: Mark {
        if stale { return status == .needsYou ? .needsYou : .unknown }
        return switch status {
        case .needsYou: .needsYou
        case .failed: .failed
        case .done: .done
        case .working: .working
        case .idle: .idle
        }
    }
}

/// An agent that does not ask anything.
struct AgentLine: View {
    var row: AgentRow
    var tells: Bool
    @Environment(AppModel.self) private var app
    @Environment(Navigator.self) private var nav

    var body: some View {
        Button { nav.go(row.route) } label: {
            LineRow(mark: row.mark, up: row.mark == .working ? .line : .none) {
                VStack(alignment: .leading, spacing: 1) {
                    AgentHead(row: row, offline: app.offline)
                    if tells, row.status == .done, !row.outcome.isEmpty {
                        Text(verbatim: row.outcome.plain()).font(.subheadline).foregroundStyle(Color.ink).lineLimit(3)
                        if changed > 0 { Text(Words.count(changed, "file") + " changed").quiet() }
                    } else {
                        Text(verbatim: words).quiet().lineLimit(2)
                    }
                }
            }
        }
        .buttonStyle(.row)
        .accessibilityLabel(row.spoken(row.mark, app.now) + ". " + words)
        .accessibilityAddTraits(.isButton)
    }

    private var changed: Int {
        guard let w = row.conversation.flatMap(app.place) else { return 0 }
        return app.worktree(w)?.1.git?.changes ?? 0
    }

    private var words: String {
        if row.stale {
            if !app.offline { return app.name(row.machine) + " is not reachable" }
            return switch row.status {
            case .needsYou: "Needed you: " + row.title
            case .failed: "Had failed: " + row.title
            case .done: "Was done: " + row.title
            case .working: "Was working: " + row.title
            case .idle: "Was idle: " + row.title
            }
        }
        if row.status == .failed, !row.outcome.isEmpty { return row.outcome }
        if row.conversation == nil { return Words.harness(HarnessName(rawValue: row.kind.rawValue)) + " in a terminal" }
        return tells && row.status == .done && !row.outcome.isEmpty ? row.outcome.plain() : row.title.isEmpty ? "New conversation" : row.title
    }
}

struct NoConnection: View {
    @Environment(AppModel.self) private var app

    var body: some View {
        HStack(spacing: 12) {
            Image(systemName: "wifi.slash").font(.body.weight(.medium))
            VStack(alignment: .leading, spacing: 1) {
                Text("No connection").font(.subheadline.weight(.semibold))
                if let seen = app.source.machines.compactMap(\.seen).max() { Text("Everything below is as of \(Times.clock(seen, app.now)).").quiet() }
            }
            Spacer(minLength: 0)
        }
        .foregroundStyle(Color.ink)
        .padding(.horizontal, 14)
        .padding(.vertical, 12)
        .background(Color.raised, in: .rect(cornerRadius: 14))
        .padding(.horizontal, 16)
        .padding(.bottom, 10)
        .accessibilityElement(children: .combine)
    }
}

/// No agent at all: how to start one.
struct NothingRuns: View {
    @Environment(AppModel.self) private var app
    @Environment(Navigator.self) private var nav

    var body: some View {
        VStack(alignment: .leading, spacing: 20) {
            Text(app.offline ? "None of your machines answers, and none had an agent when they last did." : "No agent runs on your machines.").quiet(.body)
            if !app.offline { Button("New Conversation") { nav.sheet = .new(nil) }.buttonStyle(.quiet) }
        }
        .padding(.leading, Gutter.text)
        .padding(.trailing, Gutter.trailing)
    }
}
