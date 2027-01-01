import Foundation
import Store
import UserNotifications
import WidgetKit
import Wire

/// The numbers outside the app: the badge, and what the widgets draw from.
/// While the app is open they are what it shows itself; a machine it does
/// not hear keeps what its last notification said.
@MainActor
final class Glance {
    let inbox = FileManager.default.containerURL(forSecurityApplicationGroupIdentifier: Identifiers.appGroup).map(PushInbox.init)
    private var soon: Task<Void, Never>?
    /// What was written last, so that a list that is drawn anew without a
    /// change writes nothing.
    private var kept: [String: [PushInbox.Note]] = [:]

    /// The rows may have changed: takes them over in a moment.
    func changed(_ app: AppModel) {
        guard soon == nil else { return }
        soon = Task { [weak self, weak app] in
            try? await Task.sleep(for: .seconds(1))
            guard let self else { return }
            soon = nil
            if let app, app.lock.state == .open { keep(app, leaving: false) }
        }
    }

    /// `leaving` writes in any case: the widgets say when that was.
    func keep(_ app: AppModel, leaving: Bool) {
        guard let inbox else { return }
        var wrote = leaving
        for m in app.source.machines where m.reach == .online {
            let all = app.source.agents.filter { $0.machine == m.id }
            // Its connection is there and its agents are not yet.
            guard !all.contains(where: \.stale) else { continue }
            let notes = all.filter { $0.status == .needsYou && $0.parent.isEmpty }.map { r in
                PushInbox.Note(
                    project: r.project.isEmpty ? m.name : r.project, conversation: r.conversation?.conversation ?? "", text: r.request?.headline ?? "", since: r.since,
                    pane: r.conversation == nil ? r.pane : nil)
            }
            guard leaving || kept[m.id] != notes else { continue }
            guard (try? inbox.set(.init(count: notes.count, at: Date(), notes: notes), of: m.id)) != nil else { continue }
            kept[m.id] = notes
            wrote = true
        }
        // One that was paired again has another id. A list that cannot be read
        // says nothing of who is gone.
        guard app.unread.isEmpty else { return }
        let there = Set(app.source.machines.map(\.id))
        for id in ((try? inbox.contents())?.machines.keys).map(Array.init) ?? [] where !there.contains(id) {
            try? inbox.forget(machine: id)
            wrote = true
        }
        if wrote { draw() }
    }

    func forget(_ machine: String) {
        kept[machine] = nil
        try? inbox?.forget(machine: machine)
        draw()
    }

    /// The extension decides with it what a notification shows. Throws when
    /// it was not kept.
    func showsQuestions(_ on: Bool) throws {
        guard let inbox else { throw CocoaError(.fileNoSuchFile) }
        try inbox.setShowsQuestions(on)
        guard try inbox.contents().showsQuestions == on else { throw CocoaError(.fileWriteUnknown) }
        // The questions that are open come back with the next change.
        kept = [:]
        draw()
    }

    /// What the extension goes by, nil when it cannot be read: then it shows
    /// nothing at all.
    var showsQuestions: Bool? { try? inbox?.contents().showsQuestions }

    /// The badge and the widgets are as on a new phone.
    func erase() async throws {
        soon?.cancel()
        soon = nil
        kept = [:]
        try inbox?.erase()
        try? await UNUserNotificationCenter.current().setBadgeCount(0)
        WidgetCenter.shared.reloadTimelines(ofKind: PushInbox.widget)
    }

    private func draw() {
        if let n = try? inbox?.contents().badge { UNUserNotificationCenter.current().setBadgeCount(n) }
        WidgetCenter.shared.reloadTimelines(ofKind: PushInbox.widget)
    }
}
