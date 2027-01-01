#if DEBUG
    import Store
    import SwiftUI
    import UIKit
    import Wire

    /// A day with the app over a machine that is really there: `-live
    /// <directory>` goes through the screens as DemoChecks does, by what
    /// VoiceOver sees of them. What has to happen on the machine meanwhile is
    /// asked of the test that started the app (Tests/LinkTests/AppOnALiveMachine.swift),
    /// by files in that directory, which a simulator shares with the Mac.
    /// `ios/e2e.sh --app` runs it.
    @MainActor
    enum LiveCheck {
        private typealias C = DemoChecks
        static let directory = UserDefaults.standard.string(forKey: "live").map { URL(filePath: $0) }
        static var isAsked: Bool { directory != nil }
        private static var began = false, asked = 0

        static func run(_ app: AppModel, _ nav: Navigator) async {
            guard isAsked, !began else { return }
            began = true
            var failed = false
            do {
                try await C.expect(ask("hello") == "hello", "nobody answers in the directory of the test")
                for (name, step) in steps {
                    let clock = ContinuousClock.now
                    do {
                        try await step(app, nav)
                    } catch {
                        throw C.Failed(text: "\(name) FAILED: \((error as? C.Failed)?.text ?? "\(error)")")
                    }
                    _ = try await ask("picture \(name)")
                    print("CHECK \(name) ok, \((ContinuousClock.now - clock).formatted(.units(allowed: [.seconds], fractionalPart: .show(length: 1))))")
                    fflush(stdout)
                }
            } catch {
                print("CHECK \((error as? C.Failed)?.text ?? "\(error)")")
                _ = try? await ask("picture failed")
                failed = true
            }
            print(failed ? "CHECK live FAILED" : "CHECK live ok")
            fflush(stdout)
            exit(failed ? 1 : 0)
        }

        private static let steps: [(String, @MainActor (AppModel, Navigator) async throws -> Void)] = [
            ("pairing", { app, nav in
                try await C.see("Connect a machine")
                // Set here: iOS asks before it gives what another app copied,
                // and that question cannot be answered from inside.
                UIPasteboard.general.string = try await ask("code")
                try await C.tap("Paste the Pairing Code")
                try await wait("the three words", 30) { !words().isEmpty }
                _ = try await ask("yes " + words())
                try await wait("the machine lets the phone in", 20) { C.find("lets you in") != nil }
                try C.expect(C.find("Continue") != nil, "no way on")
                // "Continue" asks iOS for notifications, which only a finger
                // can answer; what it does after that is this.
                nav.pairing = false
                try await wait("the machine is online", 20) { app.source.machines.first?.server != nil }
                try C.expect(app.lock.state == .open, "locked after the pairing")
            }),
            ("list", { app, _ in
                _ = try await ask("ask")
                try await wait("the question is in the list", 20) { C.find("1 needs you") != nil && C.find("Which colour do you prefer?") != nil }
                try C.gone("Answer")
            }),
            ("answer", { _, _ in
                try await C.tap("Blue")
                try await C.tap("Answer")
                try await wait("nobody waits", 20) { C.find("1 needs you") == nil }
                _ = try await ask("answered")
            }),
            ("message", { app, nav in
                try await tapRow("shop, branch main")
                try await wait("the answer went on", 10) { C.find("Write a message") != nil }
                try await C.write("Write a message", "Say one.")
                try await C.tap("Send")
                try await wait("the agent answers", 20) { C.element { $0.accessibilityLabel?.contains("The first word.") == true } != nil }
                _ = try await ask("said Say one.")
            }),
            // Sent while the machine is gone, and arrives once it is back.
            ("cut", { app, nav in
                _ = try await ask("cut")
                try await wait("the machine is missed", 30) { app.source.machines.first?.reach != .online }
                try await wait("the screen says so", 5) { C.find("ot reachable") != nil || C.find("onnecting") != nil }
                try await writeMessage("Say two.")
                try await C.tap("Send")
                try await C.see("Say two.")
                try C.expect(C.find("The second word.") == nil, "an answer over a cable that is cut")
                _ = try await ask("picture cut-off")
                _ = try await ask("mend")
                try await wait("the message arrives", 60) { C.find("The second word.") != nil }
                _ = try await ask("said Say two.")
            }),
            ("start", { app, nav in
                nav.tab = .projects
                try await Task.sleep(for: .seconds(1))
                try await tapRow("shop")
                try await tapRow("New conversation")
                try await C.see("What should be done?")
                try await C.tap("New worktree")
                try await C.write("What should be done?", "Write the lamp.")
                try await C.write("Branch", "lamp")
                try await wait("the sheet knows the project", 10) { C.find("Start")?.accessibilityTraits.contains(.notEnabled) == false }
                try await C.tap("Start")
                try await wait("the agent has done it", 40) { C.find("The lamp is written.") != nil }
                try C.expect(nav.conversation != nil, "not in the conversation")
            }),
            ("diff", { _, _ in
                try await C.tap("Changes")
                try await wait("the file is there", 15) { C.find("lamp.go") != nil }
                try await wait("its lines are there", 10) { C.find("Added 3: func Lamp() {}") != nil }
            }),
            ("merge", { app, nav in
                _ = try await ask("commit")
                try await C.tap("Merge into main")
                try await wait("the plan is there", 15) { C.find("no conflicts") != nil }
                try await C.tap("Remove the worktree afterwards")
                try await C.tap("Merge into main")
                try await wait("it is merged", 30) { C.find("has the commit") != nil }
                try await C.see("was removed")
                _ = try await ask("merged")
                _ = try await ask("picture merged")
                try await C.tap("Done")
                // What is left of the worktree is said, and not in an alert.
                nav.tab = .projects
                try await Task.sleep(for: .seconds(1))
                nav.tab = .agents
                try await C.see("This worktree is no longer there.")
                try C.expect(app.alert == nil, "an alert: \(app.alert?.text ?? "")")
            }),
            ("terminal", { app, nav in
                _ = try await ask("desk")
                nav.tab = .projects
                nav.paths[.projects] = []
                try await Task.sleep(for: .seconds(1))
                await app.source.refreshProjects()
                try await tapRow("bench")
                try await wait("the worktree lists it", 15) { C.find("Terminals") != nil }
                try await tapRow("work-bench")
                try await C.see("Watching at the desk’s size")
                try await wait("what the desk shows", 15) { screen().contains("ready>") }
                _ = try await ask("type")
                try await wait("what the desk types", 15) { screen().contains("from-the-2-desks") }
                // Typing needs a face once more.
                try await C.tap("Type")
                try await C.see("Escape")
                guard let keys = responder() else { throw C.Failed(text: "nothing takes the keyboard") }
                for c in "echo from-the-$((1+1))-phones" { keys.insertText(String(c)) }
                keys.insertText("\n")
                try await wait("what came of the typing", 15) { screen().contains("from-the-2-phones") }
                _ = try await ask("typed")
            }),
            // 5,000 items, from the tap to its last words on the screen.
            ("long", { _, nav in
                nav.tab = .agents
                nav.paths[.agents] = []
                _ = try await ask("long")
                try await wait("it is in the list", 30) { C.find("long, branch main") != nil }
                let clock = ContinuousClock.now
                try await tapRow("long, branch main", settle: false)
                try await wait("its end is shown", 15) { nav.conversation != nil && C.find("All of it passes.") != nil && C.find("Write a message") != nil }
                let took = ContinuousClock.now - clock
                print("CHECK 5,000 items opened in \(took.formatted(.units(allowed: [.seconds, .milliseconds], width: .narrow)))")
                try C.expect(took < .seconds(3), "5,000 items took \(took)")
            }),
            ("removed", { app, nav in
                _ = try await ask("remove")
                try await wait("the machine no longer lets it in", 40) { if case .needsYou = app.source.machines.first?.reach { true } else { false } }
                nav.paths[.agents] = []
                nav.tab = .machines
                try await Task.sleep(for: .seconds(1))
                try await C.see("Not connected")
                try await C.see("Pair")
                _ = try await ask("picture machine-removed")
                guard let id = app.source.machines.first?.id, let name = app.source.machines.first?.name else { throw C.Failed(text: "no machine") }
                try await tapRow(name)
                try C.expect(nav.paths[.machines] == [.machine(id)], "not at the machine: \(nav.paths[.machines] ?? [])")
                try await C.tap("Forget This Machine")
                try await choose("Forget")
                try await wait("the phone is as new", 10) { C.find("Connect a machine") != nil }
                try C.expect(app.source.machines.isEmpty && app.source.agents.isEmpty, "something of the machine is still there")
            }),
        ]

        // The test outside.

        /// Asks the test for something and gives its answer.
        private static func ask(_ what: String) async throws -> String {
            guard let directory else { return "" }
            asked += 1
            let answer = directory.appending(path: "\(asked).answer")
            try Data(what.utf8).write(to: directory.appending(path: "\(asked).ask"), options: .atomic)
            for _ in 0..<900 {
                if let d = try? Data(contentsOf: answer) {
                    let s = String(decoding: d, as: UTF8.self)
                    if s.hasPrefix("error: ") { throw C.Failed(text: "on the machine, \(what): \(s.dropFirst(7))") }
                    return s
                }
                try await Task.sleep(for: .milliseconds(100))
            }
            throw C.Failed(text: "the test did not answer: \(what)")
        }

        // Finding, beside what DemoChecks has.

        private static func wait(_ what: String, _ seconds: Int, _ holds: @MainActor () -> Bool) async throws {
            let end = ContinuousClock.now + .seconds(seconds)
            while !holds() {
                guard ContinuousClock.now < end else {
                    let there = C.all().compactMap { ($0.accessibilityLabel ?? "") + ($0.accessibilityValue.map { "=" + $0 } ?? "") }
                    throw C.Failed(text: "not within \(seconds) s: \(what). There is: " + there.joined(separator: " | "))
                }
                try await Task.sleep(for: .milliseconds(100))
            }
        }

        /// The words of the pairing are one element.
        private static func words() -> String {
            C.element { e in
                let w = (e.accessibilityLabel ?? "").components(separatedBy: ", ")
                return w.count == 3 && w.allSatisfy { !$0.isEmpty && $0.allSatisfy { $0.isLowercase && $0.isLetter } }
            }?.accessibilityLabel ?? ""
        }

        /// A row says more than its name: the first button that begins with
        /// it, or has it.
        private static func tapRow(_ name: String, settle: Bool = true) async throws {
            func row() -> NSObject? {
                let all = C.all().filter { $0.accessibilityTraits.contains(.button) && !$0.accessibilityTraits.contains(.notEnabled) }
                return all.first { $0.accessibilityLabel?.hasPrefix(name) == true } ?? all.first { $0.accessibilityLabel?.contains(name) == true }
            }
            try await wait("a row “\(name)”", 15) { row() != nil }
            try C.expect(row()?.accessibilityActivate() == true, "“\(name)” does nothing when activated")
            if settle { try await Task.sleep(for: .milliseconds(900)) }
        }

        private static func writeMessage(_ text: String) async throws {
            let field = ["Write a message", "Queue a message", "Resume with a message"].first { C.find($0) != nil }
            try await C.write(field ?? "Write a message", text)
        }

        /// The lines of the terminal as VoiceOver reads them.
        private static func screen() -> String { C.all().compactMap(\.accessibilityValue).joined(separator: "\n") }

        private static func responder() -> (any UIKeyInput)? {
            func find(_ v: UIView) -> UIView? { v.isFirstResponder ? v : v.subviews.lazy.compactMap(find).first }
            return UIApplication.shared.connectedScenes.compactMap { $0 as? UIWindowScene }.flatMap(\.windows).lazy.compactMap(find).first as? any UIKeyInput
        }

        /// A button of a dialog of UIKit, which does nothing for VoiceOver's
        /// tap when that comes from inside the app: its action is done.
        private static func choose(_ title: String) async throws {
            func dialog() -> UIAlertController? {
                for w in UIApplication.shared.connectedScenes.compactMap({ $0 as? UIWindowScene }).flatMap(\.windows) {
                    var top = w.rootViewController
                    while let t = top {
                        if let a = t as? UIAlertController { return a }
                        top = t.presentedViewController
                    }
                }
                return nil
            }
            try await wait("a dialog with “\(title)”", 5) { dialog()?.actions.contains { $0.title == title } == true }
            guard let d = dialog(), let action = d.actions.first(where: { $0.title == title }), let block = action.value(forKey: "handler") else { throw C.Failed(text: "“\(title)” does nothing") }
            typealias Handler = @convention(block) (UIAlertAction) -> Void
            let handler = unsafeBitCast(block as AnyObject, to: Handler.self)
            // Where UIKit does it: once the dialog is gone, and before
            // SwiftUI has heard of that.
            await withCheckedContinuation { c in
                d.dismiss(animated: true) {
                    handler(action)
                    c.resume()
                }
            }
            try await Task.sleep(for: .milliseconds(500))
        }
    }
#endif
