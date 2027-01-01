#if DEBUG
    import Store
    import SwiftUI
    import UIKit

    /// The checks of the windows, beside those of App/Demo/DemoChecks.swift
    /// and run in the same way (ios/checks.sh agents:window-turn; those of
    /// several windows with DEVICE="iPad Pro 11-inch (M5)").
    @MainActor
    enum PadChecks {
        private typealias C = DemoChecks

        static let all: [String: @MainActor (AppModel, Navigator) async throws -> Void] = [
            // A place goes from one layout to the other and back.
            "window-turn": { app, _ in
                let talk = ConversationRef(machine: "m", conversation: "c"), tree = WorktreeRef(machine: "m", path: "/w")
                let zsh = TerminalRow(machine: "m", session: "s", pane: "p", name: "zsh", cwd: "/w")
                let nav = Navigator()
                @MainActor func turn(_ wide: Bool) { nav.turn(wide: wide, at: { _ in tree }, terminal: { _, t in t.pane == zsh.pane ? zsh : nil }) }
                @MainActor func path() -> [Route] { nav.paths[nav.tab] ?? [] }

                nav.go(.conversation(talk))
                nav.go(.changes(tree, from: talk))
                turn(true)
                try C.expect(nav.root == .conversation(talk) && nav.pad.isEmpty && nav.sideShown == .changes, "the changes are not beside: \(nav.place)")
                turn(false)
                try C.expect(path() == [.conversation(talk), .changes(tree, from: talk)], "the changes are gone: \(path())")

                // Back to the conversation, and that is where the user is.
                nav.paths[nav.tab]?.removeLast()
                nav.go(.terminal(TerminalRef(machine: "m", session: "s", pane: "p")))
                turn(true)
                try C.expect(nav.sideShown == .terminal && nav.terminals[tree] == zsh, "the terminal is not beside: \(nav.place)")
                nav.show(side: nil)
                turn(false)
                try C.expect(path() == [.conversation(talk)], "a closed panel came along: \(path())")

                // Beside is not in front: with the room for both it stays
                // wanted, and a narrow window shows the conversation.
                turn(true)
                nav.sideFits = true
                nav.show(side: .changes)
                nav.sideFits = false
                try C.expect(nav.side == .changes && nav.sideShown == nil, "the panel took the place of the conversation")
                turn(false)
                try C.expect(path() == [.conversation(talk)], "\(path())")

                // Machines and projects keep their tabs, and so does search.
                turn(true)
                nav.go(.machine("m"))
                turn(false)
                try C.expect(nav.tab == .machines && path() == [.machine("m")], "\(nav.tab) \(path())")
                nav.paths = [:]
                nav.tab = .search
                nav.query = "zurich"
                turn(true)
                try C.expect(nav.searching && nav.query == "zurich", "the search is gone")
                turn(false)
                try C.expect(nav.tab == .search && nav.query == "zurich", "the search is gone")
            },
            // It outlives the app, but not the machine it is on.
            "window-place": { _, _ in
                let talk = ConversationRef(machine: "m", conversation: "c")
                let nav = Navigator()
                nav.turn(wide: true)
                nav.go(.conversation(talk))
                nav.go(.agent(talk, item: "i", sub: ""))
                nav.side = .terminal
                let kept = try JSONDecoder().decode(Place.self, from: JSONEncoder().encode(nav.place))
                let wide = Navigator(), narrow = Navigator()
                wide.turn(wide: true)
                wide.place = kept
                narrow.place = kept
                try C.expect(wide.place == nav.place, "\(wide.place)")
                try C.expect(narrow.here == .agent(talk, item: "i", sub: "") && narrow.paths[.agents]?.count == 2, "\(narrow.place)")
                narrow.keep(machines: ["other"])
                wide.keep(machines: ["other"])
                try C.expect(narrow.here == nil && wide.here == nil, "what is on a machine that is gone is still open")
            },
            // Two windows: each its own place, one lock, and a notification
            // leads to the one that shows its conversation already.
            "windows": { app, nav in
                try C.expect(Windows.several, "this device has one window; run it on an iPad")
                @MainActor func scenes() -> [UIWindowScene] { UIApplication.shared.connectedScenes.compactMap { $0 as? UIWindowScene } }
                let mine = Set(scenes().map(\.session.persistentIdentifier))
                let first = app.source.agents[0].route, other = app.source.agents[1].route
                nav.show(first)
                Windows.shared.open(other)
                for _ in 0..<50 where scenes().count == mine.count { try await Task.sleep(for: .milliseconds(100)) }
                let new = scenes().filter { !mine.contains($0.session.persistentIdentifier) }
                defer { for s in new { UIApplication.shared.requestSceneSessionDestruction(s.session, options: nil) } }
                try C.expect(new.count == 1, "\(new.count) new windows")
                try await Task.sleep(for: .seconds(1.5))
                guard let second = Windows.shared.front, second !== nav else { throw C.Failed(text: "the new window has not the keys") }
                try C.expect(second.here == other && nav.here == first, "\(String(describing: second.here)), \(String(describing: nav.here))")

                app.wanted = first
                try await Task.sleep(for: .milliseconds(500))
                try C.expect(app.wanted == nil && nav.here == first && second.here == other, "it did not go to the window that shows it")
                app.wanted = app.source.agents[2].route
                try await Task.sleep(for: .milliseconds(500))
                try C.expect(second.here == app.source.agents[2].route && nav.here == first, "it did not go to the front window")

                app.lock.close()
                try await Task.sleep(for: .milliseconds(300))
                for s in scenes() { try C.expect(s.windows.contains { $0.windowLevel > .alert && !$0.isHidden }, "a window is not covered") }
                await app.lock.open()
                try await Task.sleep(for: .milliseconds(300))
                for s in scenes() where s.activationState == .foregroundActive {
                    try C.expect(!s.windows.contains { $0.windowLevel > .alert && !$0.isHidden }, "a window is still covered")
                }
            },
        ]
    }
#endif
