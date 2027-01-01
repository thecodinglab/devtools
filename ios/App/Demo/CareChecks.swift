#if DEBUG
    import Foundation
    import Store
    import SwiftUI
    import UIKit
    import Wire

    /// The checks of what must not get lost: words that were written, photos,
    /// an answer, a start nobody knows the end of. Beside those of
    /// App/Demo/DemoChecks.swift and run in the same way.
    @MainActor
    enum CareChecks {
        private typealias C = DemoChecks

        private static func world(_ app: AppModel) throws -> DemoWorld {
            guard let w = app.source as? DemoWorld else { throw C.Failed(text: "not the demo") }
            return w
        }
        private static func ref(_ nav: Navigator) throws -> ConversationRef {
            guard let r = nav.conversation else { throw C.Failed(text: "no conversation") }
            return r
        }

        static let all: [String: @MainActor (AppModel, Navigator) async throws -> Void] = [
            // On `approval`: a reason chooses Deny, and Deny keeps the reason.
            "reason": { app, nav in
                let w = try world(app), ref = try ref(nav)
                try await C.write("Deny with a reason", "Use the bench in the worktree")
                try C.expect(C.element { $0.accessibilityLabel == "Deny" }?.accessibilityTraits.contains(.selected) == true, "the reason did not choose Deny")
                try await C.tap("Deny")
                try C.expect(C.element { $0.accessibilityLabel == "Deny" }?.accessibilityTraits.contains(.selected) == true, "the tap took Deny back")
                // The next request comes before this one was answered: it is
                // another one, and gets nothing of this.
                let first = w.talk(ref).state.requests
                var next = first[0]
                next.id = "g2"
                next.token = "g2"
                w.talk(ref).state.requests = [next]
                try await Task.sleep(for: .milliseconds(500))
                try C.expect(C.element { $0.accessibilityValue?.contains("Use the bench") == true } == nil, "the reason stands at the next request")
                w.talk(ref).state.requests = first
                try await Task.sleep(for: .milliseconds(500))
                try await C.tap("Answer")
                try C.expect(w.answers.last?.decision == "deny" && w.answers.last?.message == "Use the bench in the worktree", "\(w.answers)")
            },
            // On `approval`: the machine never said whether it has the answer.
            // The same one goes again, another choice takes its place.
            "other-answer": { app, nav in
                let w = try world(app)
                var lost = Answer(request: "g", token: "g")
                lost.decision = "allow"
                w.verdict = .notConfirmed(lost)
                try await C.tap("Allow")
                try await C.tap("Answer")
                try await C.see("Sending the same one again cannot answer twice.")
                try C.expect(C.find("Send Again") != nil, "the same one cannot be sent again")
                try await C.tap("Deny")
                try await C.see("“Allow”. Another one counts only if that did not arrive.")
                try C.expect(C.find("Send Again") == nil, "it offers the old one for the new choice")
                try await C.tap("Answer")
                try C.expect(w.answers.map(\.decision) == ["allow", "deny"], "\(w.answers)")
            },
            // On `reconnecting`: Edit takes the message and its photo back,
            // before what is written.
            "edit-unsent": { app, nav in
                let w = try world(app), ref = try ref(nav), photo = DemoStage.photo()
                w.talk(ref).kept["o1"] = [photo]
                try await C.write("Write a message", "And the total")
                try await C.tap("Edit")
                let d = app.drafts[ref]
                try C.expect(d?.text == "Also list the sessions we could not convert.\n\nAnd the total" && d?.photos == [photo], "\(d?.text ?? "nothing"), \(d?.photos.count ?? 0) photos")
                try C.expect(w.talk(ref).outbox.isEmpty, "it is still there")
            },
            // On `composer`: a queued message goes before the draft too.
            "edit-queued": { app, nav in
                let ref = try ref(nav), q = app.source.conversation(ref).state.queue[0]
                await app.edit(q, of: ref)
                let d = app.drafts[ref]
                try C.expect(d?.text.hasPrefix("Then update the changelog.\n\nThe preview") == true && d?.photos.count == 1, "\(d?.text ?? "nothing")")
            },
            // On `new`: a start nobody knows the end of is repeated as it
            // was, and one that failed for certain is another one when it
            // was changed.
            "start-again": { app, nav in
                let w = try world(app)
                w.starts = [StartError(why: .failed, text: "No such model.", pane: ""), StartError(why: .timeout, text: "", pane: "t1")]
                try await C.tap("Start")
                try await C.see("It did not start")
                try await C.write("The weekly digest", " mend it")
                try await C.tap("Start")
                try await C.see("It may have started")
                try C.expect(w.started.count == 2 && w.started[0].id != w.started[1].id && w.started[1].prompt.contains("mend it"), "\(w.started.map(\.id))")
                // That it does not get through now settles nothing, nor does
                // closing the sheet.
                w.starts = [LinkError.notSent]
                try await C.tap("Try Again")
                try await C.see("It may have started")
                try await C.tap("Close")
                nav.sheet = .new(nil)
                try await C.see("It may have started")
                try await C.tap("Try Again")
                try await C.see("Queue a message")
                try C.expect(w.started.count == 4 && w.started[2] == w.started[1] && w.started[3] == w.started[1], "another request the next time")
                try C.expect(w.doubts.isEmpty, "still in doubt")
                try C.expect(w.lastStart.project.hasSuffix("/orchard") && nav.conversation?.conversation == w.started[1].id, "\(w.lastStart)")
            },
            // On `conversation`: what came before is asked for again, though
            // nobody scrolls.
            "older": { app, nav in
                let t = try world(app).talk(try ref(nav))
                t.fails = 1
                t.hasOlder = true
                for _ in 0..<80 where t.asked < 2 { try await Task.sleep(for: .milliseconds(100)) }
                try C.expect(t.asked == 2 && !t.hasOlder, "asked \(t.asked) times")
                try await Task.sleep(for: .seconds(3))
                try C.expect(t.asked == 2, "asked on: \(t.asked)")
            },
            // On `rename`.
            "rename": { app, nav in
                let t = try world(app).talk(try ref(nav))
                try await C.see("Rename")
                try C.expect(C.element { $0.accessibilityValue == "Glaze presets" } != nil, "the field is empty")
                try await C.write("Glaze presets", " and more")
                try await C.tap("Rename")
                try C.expect(t.state.title == "Glaze presets and more", t.state.title)
            },
            // On `agents-clear`: no word of a notification that will not come.
            "silent": { app, nav in
                if nav.wide { // The iPad says it where notifications are set.
                    nav.show(.device)
                    try await C.see("You are notified when an agent")
                    try C.gone("Allow Notifications")
                    app.allowed = .denied
                    try await C.see("Allow Notifications")
                    return
                }
                try await C.see("You get a notification when that changes.")
                app.allowed = .denied
                try await C.see("Notifications are off.")
                try await C.see("Allow Notifications")
                app.allowed = .authorized
                for i in app.source.machines.indices { try world(app).machines[i].info?.notifies = false }
                try await Task.sleep(for: .milliseconds(300))
                try C.gone("Notifications are off.")
                try C.gone("You get a notification when that changes.")
            },
            // The list of machines could not be read: no word of pairing.
            "unread": { app, _ in
                app.pretend(unread: "iOS did not give it out (-25308).")
                try await C.see("Your machines could not be read")
                try C.gone("Connect a machine")
                app.pretend(unread: "")
                try await C.see("2 need you")
            },
            // On `machines`: one is dialled, not all.
            "retry": { app, nav in
                if nav.wide { nav.show(.machine(DemoWorld.cellar)) }
                try await C.tap("Try cellar again")
                try C.expect(try world(app).dialled == [DemoWorld.cellar], "\(try world(app).dialled)")
            },
            // On `merge`: the reply was lost, so the sheet looks again.
            "merge-lost": { app, _ in
                let w = try world(app)
                w.lost = true
                try await C.tap("Merge into main")
                try await C.see("before studio said whether it merged")
                try await C.see("main is where it was")
                w.planned = .with { $0.branch = "fix/session-expiry"; $0.main = "31c0"; $0.blockers = [.with { $0.kind = .nothing }] }
                w.lost = true
                try await C.tap("Merge into main")
                try await C.see("There is nothing to merge")
                try await C.see("main has all of the branch")
            },
            // On `answer`, with the microphone turned off for the app.
            "deaf": { _, _ in
                for _ in 0..<2 {
                    try await C.tap("Dictate")
                    try await C.see("Dictation did not start")
                    try await C.see("Open Settings")
                    try await C.tap("Not Now")
                    try C.gone("Dictation did not start")
                }
            },
            // On `pair`: the phone slept while the user confirmed.
            "pair-asleep": { app, _ in
                let w = try world(app), p = SleepyPair()
                w.pairing = p
                UIPasteboard.general.string = "devtools-pair-1.ARAREhMUFRYXGBkaGxwdHh9rM4AsKay64UG8yvCyLhqU000LxzYeUm0L_hLIl5S8kyKWbddAQUJDREVGR0hJSktMTU5PUFFSU1RVVldYWVpbXF1eXwAWAm1lBWF0bGFzAw1hdGxhcy5leGFtcGxlCjEwMC42NC4wLjcHZmQ3YTo6NzFyxr0"
                try await C.tap("Paste the Pairing Code")
                try await C.see("Confirm on atlas")
                try C.expect(UIApplication.shared.isIdleTimerDisabled, "the display goes off while one walks to the machine")
                app.lock.demoLocked()
                await p.sleep()
                try await Task.sleep(for: .seconds(1))
                let before = await p.asked
                try C.expect(before == 1 && w.machines.isEmpty, "asked while it is locked")
                await app.lock.open()
                try await C.see("atlas lets you in")
                try C.expect(w.machines.count == 1 && !UIApplication.shared.isIdleTimerDisabled, "\(w.machines.count) machines")
            },
        ]

        /// Loses the connection and the key once, and finds the yes after.
        private actor SleepyPair: Pairing {
            private(set) var asked = 0
            private var slept = false
            func sleep() { slept = true }
            func begin(code: String, deviceName: String) async throws -> [String] { ["copper", "lantern", "river"] }
            func finish() async throws -> PairedMachine {
                asked += 1
                if asked > 1 { return PairedMachine(id: "a009", name: "atlas", user: "me", port: 22, addresses: ["atlas.example"], hostKey: Data([1]), signKey: Data([2])) }
                while !slept { try await Task.sleep(for: .milliseconds(50)) }
                throw LinkError.locked
            }
            func keysCode(deviceName: String) async throws -> String { "" }
            nonisolated func manual(machineCode: String) throws -> PairedMachine { throw LinkError.malformed("") }
            func cancel() async {}
        }
    }
#endif
