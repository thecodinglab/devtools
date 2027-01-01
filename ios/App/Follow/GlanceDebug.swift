#if DEBUG
    import ActivityKit
    import CryptoKit
    import Foundation
    import Store
    import UIKit
    import UserNotifications
    import Wire

    /// Brings what is seen outside the app into one state, for screenshots of
    /// the Lock Screen, the Home Screen and the Dynamic Island:
    /// `-demo -glance <name>`. `checks` tries the rules of the activity, the
    /// numbers and the answers of notifications, over the demo and a
    /// stand-in for ActivityKit, prints what it found and ends the app.
    @MainActor
    enum GlanceDebug {
        static let name = UserDefaults.standard.string(forKey: "glance")

        static func begin() {
            guard DemoStage.isAsked, let name else { return }
            Task {
                try? await Task.sleep(for: .seconds(1))
                switch name {
                case "checks": await GlanceChecks.run()
                case "ask": _ = await Pushes.shared.ask()
                case "answers": await answers()
                case _ where name.hasPrefix("waits"):
                    // After the demo wrote its own; end the app, since it
                    // writes them again when it is left.
                    try? await Task.sleep(for: .seconds(2))
                    waits(name)
                default: await activity(name)
                }
            }
        }

        /// What an activity shows: `working`, `needs-you`, `done`, `failed`,
        /// `ended` or an unknown word; `stale-<state>` a moment after its
        /// stale date; `alert` works and then begins to wait, with an alert,
        /// while another app is in front.
        private static func activity(_ name: String) async {
            for a in Activity<FollowAttributes>.activities { await a.end(nil, dismissalPolicy: .immediate) }
            let stale = name.hasPrefix("stale-"), alerts = name == "alert", state = stale ? String(name.dropFirst(6)) : alerts ? "working" : name
            let long = UserDefaults.standard.integer(forKey: "minutes")
            func content(_ s: String, _ ago: Double) -> ActivityContent<Wire.ActivityState> {
                .init(state: .init(state: s, since: Int(Date().timeIntervalSince1970 - ago), id: "d"), staleDate: Date(timeIntervalSinceNow: stale ? 3 : FollowAttributes.staleAfter))
            }
            let ref = DemoWorld.glaze(4).conversation!
            let a = FollowAttributes(id: "d", started: Date(), machine: ref.machine, conversation: ref.conversation, project: "kiln")
            do {
                let run = try Activity.request(attributes: a, content: content(state, long > 0 ? Double(long) * 60 : state == "needs-you" ? 65 : 246))
                print("GLANCE started")
                guard alerts else { return }
                let time = UIApplication.shared.beginBackgroundTask()
                try? await Task.sleep(for: .seconds(8))
                await update(run.id, content("needs-you", 0))
                UIApplication.shared.endBackgroundTask(time)
            } catch { print("GLANCE \(error)") }
        }

        nonisolated private static func update(_ id: String, _ c: ActivityContent<Wire.ActivityState>) async {
            for a in Activity<FollowAttributes>.activities where a.id == id {
                await a.update(c, alertConfiguration: .init(title: "devtools", body: "An agent needs you", sound: .default))
            }
        }

        /// What the widgets draw from: `waits`, and with -off, -one, -none,
        /// -many and -never.
        private static func waits(_ name: String) {
            guard let inbox = Glance().inbox else { return }
            try? inbox.setShowsQuestions(name != "waits-off")
            for m in (try? inbox.contents().machines.keys).map(Array.init) ?? [] { try? inbox.forget(machine: m) }
            func note(_ p: String, _ t: String, _ min: Double) -> PushInbox.Note { .init(project: p, conversation: p, text: t, since: Date(timeIntervalSinceNow: -min * 60)) }
            var all = [note("orchard", "How should existing sessions be handled?", 2), note("ferry", "What should happen to rows that cannot be read?", 6)]
            if name == "waits-one" { all.removeLast() }
            if name == "waits-none" { all = [] }
            if name == "waits-many" { all += [note("fieldnotes", "Which map?", 70), note("kiln", "Run this command?", 200)] }
            if name != "waits-never" { try? inbox.set(.init(count: all.count, at: Date(timeIntervalSinceNow: -120), notes: all), of: DemoWorld.studio) }
            try? Glance().showsQuestions(name != "waits-off")
            print("GLANCE \((try? inbox.contents().badge) ?? -1)")
        }

        /// The buttons the extension would set for the question of the demo,
        /// and the payload for `simctl push`, which does not start it.
        private static func answers() async {
            let p = PushPayload.with {
                $0.device = DemoWorld.studio; $0.kind = .question; $0.machine = "studio"; $0.project = "orchard"; $0.worktree = "fix/session-expiry"
                $0.conversation = DemoWorld.expiry().id
                $0.question = .with {
                    let q = DemoWorld.sessions
                    $0.request = q.id; $0.token = String(repeating: "1", count: 32); $0.id = q.questions[0].id; $0.text = q.questions[0].text; $0.options = q.questions[0].options.map(\.label)
                    $0.details = q.questions[0].options.map(\.description)
                }
            }
            let n = PushNotice(p, showsQuestions: true)
            // Vouched for as the extension does, with the key of this
            // simulator: a tap is believed for no other reason here.
            guard let key = try? Pushes.vault.makeKey() else { return print("GLANCE no key") }
            var actions: [UNNotificationAction] = n.buttons.enumerated().map { UNNotificationAction(identifier: PushNotice.optionAction($0), title: $1, options: [.foreground]) }
            actions.append(UNTextInputNotificationAction(identifier: PushNotice.replyAction, title: "Reply…", options: [.foreground], icon: .init(systemImageName: "arrow.up"), textInputButtonTitle: "Answer", textInputPlaceholder: "Your own words"))
            UNUserNotificationCenter.current().setNotificationCategories([UNNotificationCategory(identifier: n.category, actions: actions, intentIdentifiers: [])])
            var body: [String: Any] = n.userInfo(key)
            body["aps"] = ["alert": ["title": n.title, "subtitle": n.subtitle, "body": n.body], "category": n.category, "sound": "default", "badge": 2, "thread-id": n.thread]
            if let d = try? JSONSerialization.data(withJSONObject: body), let s = String(data: d, encoding: .utf8) { print("GLANCE push \(s)") }
            fflush(stdout)
        }
    }

    /// ActivityKit for the checks: it hands out the tokens it is told to.
    @MainActor
    final class FakeFollowCenter: FollowCenter {
        var allowed = true
        var runs: [FollowRun] = []
        var onChange: () -> Void = {}
        func start(_ attributes: FollowAttributes, _ state: Wire.ActivityState) { runs.append(.init(attributes: attributes, state: state, token: nil, isOver: false)) }
        func update(_ id: String, _ state: Wire.ActivityState) async { if let i = runs.firstIndex(where: { $0.attributes.id == id }) { runs[i].state = state } }
        func end(_ id: String) async { runs.removeAll { $0.attributes.id == id }; onChange() }
        func give(_ token: String) { runs[0].token = token; onChange() }
    }

    @MainActor
    enum GlanceChecks {
        struct Failed: Error { var text: String }

        /// The app over a fresh demo, open, with the stand-in.
        @MainActor
        final class Stage {
            let world = DemoWorld()
            let app: AppModel
            let center = FakeFollowCenter()
            var follower: Follower { Pushes.shared.follower }

            init() async {
                app = AppModel(source: world, lock: AppLock(keys: nil) { false }, at: DemoWorld.now)
                Pushes.shared.use(Follower(center))
                await app.lock.open()
                await settle()
            }
            var ref: ConversationRef { DemoWorld.glaze(4).conversation! }
            var other: ConversationRef { DemoWorld.accents(12).conversation! }
            func row(_ r: ConversationRef, _ set: (inout AgentRow) -> Void) async {
                let i = world.agents.firstIndex { $0.conversation == r }!
                set(&world.agents[i])
                await settle()
            }
            func settle(_ ms: Int = 60) async { try? await Task.sleep(for: .milliseconds(ms)) }
            var state: String { center.runs.first?.state.state ?? "none" }
        }

        static func expect(_ ok: Bool, _ text: String) throws { if !ok { throw Failed(text: text) } }

        static func run() async {
            Follower.pause = 0.3
            Follower.patience = 0.6
            PushReply.patience = .milliseconds(400)
            var failed = false
            for (name, check) in checks {
                do { try await check(Stage()); print("CHECK \(name) ok") } catch {
                    failed = true
                    print("CHECK \(name) FAILED: \((error as? Failed)?.text ?? "\(error)")")
                }
            }
            print("CHECK glance \(failed ? "FAILED" : "ok")")
            fflush(stdout)
            exit(failed ? 1 : 0)
        }

        static let checks: [(String, @MainActor (Stage) async throws -> Void)] = [
            ("a message starts it, and its token reaches the machine", { s in
                s.app.sent(s.ref)
                await s.settle()
                let run = try s.center.runs.first ?? { throw Failed(text: "none started") }()
                try expect(s.center.runs.count == 1 && run.state.state == "working", "\(s.center.runs)")
                try expect(run.attributes.project == "kiln", "\(run.attributes)")
                // Anybody can read the Lock Screen.
                try expect(!"\(run.attributes)".contains("Glaze"), "the title is on the Lock Screen: \(run.attributes)")
                try expect(run.attributes.id.count == 32 && run.attributes.id.allSatisfy(\.isHexDigit) && run.state.id == run.attributes.id, "id \(run.attributes.id)")
                try expect(s.world.activities.isEmpty, "told without a token")
                s.center.give("aa11")
                try expect(s.world.activities[s.ref]?.token == "aa11" && s.world.activities[s.ref]?.id == run.attributes.id, "\(s.world.activities)")
                s.center.give("bb22")
                try expect(s.world.activities.count == 1 && s.world.activities[s.ref]?.token == "bb22", "not the new token")
                // The title is in nothing a machine or Apple is told.
                try expect(!"\(s.world.activities)".contains("Glaze"), "the title is told")
            }),
            ("a new conversation shows nothing of what was asked", { s in
                // Before any list has it, and once the machine has made its
                // title of the first words.
                var new = NewConversation(machine: DemoWorld.studio, cwd: "/Users/me/dev/orchard/main", harness: .claude)
                new.prompt = "The secret of the orchard"
                let ref = try await s.world.start(new)
                s.app.sent(ref, project: "orchard")
                await s.settle()
                await s.row(ref) { $0.status = .needsYou; $0.since = Date() }
                try expect(s.center.runs.count == 1 && s.app.row(ref)?.title.contains("secret") == true, "\(s.center.runs)")
                try expect(!"\(s.center.runs)".contains("secret"), "the Lock Screen has it: \(s.center.runs)")
            }),
            ("it follows the row, and goes once the end was seen", { s in
                s.app.sent(s.ref)
                s.center.give("aa")
                await s.row(s.ref) { $0.status = .needsYou; $0.since = Date() }
                try expect(s.state == "needs-you", s.state)
                await s.row(s.ref) { $0.status = .working }
                try expect(s.state == "working", s.state)
                // Done for a moment, between two messages.
                await s.row(s.ref) { $0.status = .done }
                await s.row(s.ref) { $0.status = .working }
                await s.settle(500)
                try expect(s.center.runs.count == 1, "ended between two turns")
                await s.row(s.ref) { $0.status = .done }
                await s.settle(500)
                try expect(s.center.runs.isEmpty && s.world.activities.isEmpty, "still there: \(s.center.runs)")
            }),
            ("a message that began no turn", { s in
                await s.row(s.ref) { $0.status = .idle }
                s.app.sent(s.ref)
                await s.settle(300)
                try expect(s.state == "working", "ended too early")
                await s.settle(900)
                try expect(s.center.runs.isEmpty, "still there")
            }),
            ("follow starts it for one that works, and ends it", { s in
                let talk = s.world.conversation(s.ref)
                talk.followed = true
                await s.settle()
                try expect(s.state == "working", s.state)
                talk.followed = false
                await s.settle()
                try expect(s.center.runs.isEmpty, "still there")
                await s.row(s.ref) { $0.status = .idle }
                talk.followed = true
                await s.settle()
                try expect(s.center.runs.isEmpty, "started for one that rests")
            }),
            ("one at a time", { s in
                s.app.sent(s.ref)
                await s.row(s.other) { $0.status = .working }
                s.app.sent(s.other)
                await s.settle()
                try expect(s.center.runs.map(\.attributes.ref) == [s.other], "\(s.center.runs.map(\.attributes.project))")
            }),
            ("a machine that is not heard ends nothing", { s in
                s.app.sent(s.ref)
                s.world.machines[0].reach = .notReachable(since: Date())
                await s.row(s.ref) { $0.stale = true; $0.status = .done }
                await s.settle(600)
                try expect(s.state == "working", s.state)
                // One that was sent while it is away waits with it.
                await s.center.end(s.center.runs[0].attributes.id)
                s.app.sent(s.ref)
                try expect(s.center.runs.isEmpty, "claims to work on a machine that is away")
                s.world.machines[0].reach = .online
                for i in s.world.agents.indices { s.world.agents[i].stale = false }
                await s.row(s.ref) { $0.status = .working }
                try expect(s.state == "working", "not started on reconnect")
            }),
            ("a machine that was removed", { s in
                s.app.sent(s.ref)
                s.center.give("aa")
                s.world.machines.removeAll { $0.id == s.ref.machine }
                await s.settle(200)
                try expect(s.center.runs.isEmpty && s.world.activities.isEmpty, "\(s.center.runs)")
            }),
            ("the eight hours", { s in
                s.app.sent(s.ref)
                s.center.give("old")
                let first = s.center.runs[0].attributes.id
                s.center.runs[0].isOver = true
                s.center.onChange()
                await s.settle()
                try expect(s.center.runs.count == 1 && s.center.runs[0].attributes.id != first && !s.center.runs[0].isOver, "not started anew")
                try expect(s.world.activities.isEmpty, "the token of the one that is over is still told")
                let second = s.center.runs[0].attributes.id
                s.center.runs[0].attributes.started = Date(timeIntervalSinceNow: -5 * 3600)
                s.center.onChange()
                await s.settle()
                try expect(s.center.runs.count == 1 && s.center.runs[0].attributes.id != second, "not renewed")
                // One that is over and whose turn is too goes.
                await s.row(s.ref) { $0.status = .done }
                s.center.runs[0].isOver = true
                s.center.onChange()
                await s.settle(200)
                try expect(s.center.runs.isEmpty, "the ended one stays")
            }),
            ("not while it is locked, nor without leave", { s in
                s.center.allowed = false
                s.app.sent(s.ref)
                try expect(s.center.runs.isEmpty, "started though it is not allowed")
                s.center.allowed = true
                s.app.lock.demoLocked()
                s.world.conversation(s.ref).followed = true
                await s.settle()
                try expect(s.center.runs.isEmpty, "started while locked")
            }),
            ("the numbers outside", { s in
                await s.settle(1300)
                guard let inbox = Glance().inbox else { throw Failed(text: "no app group") }
                try inbox.setShowsQuestions(false)
                try expect(inbox.contents().badge == 2, "badge \(try inbox.contents().badge)")
                await s.row(DemoWorld.expiry().conversation!) { $0.status = .working; $0.request = nil }
                await s.settle(1300)
                let c = try inbox.contents()
                try expect(c.badge == 1 && c.machines[DemoWorld.studio]?.count == 0 && c.machines[DemoWorld.attic]?.notes.first?.project == "ferry", "\(c.machines)")
                try expect(c.machines.values.flatMap(\.notes).allSatisfy { $0.text.isEmpty }, "a question is kept though it is not allowed")
                // A machine that is not heard keeps what it said last.
                let i = s.world.machines.firstIndex { $0.id == DemoWorld.attic }!
                s.world.machines[i].reach = .notReachable(since: Date())
                for j in s.world.agents.indices where s.world.agents[j].machine == DemoWorld.attic { s.world.agents[j].stale = true }
                await Pushes.shared.left(s.app)
                try expect(inbox.contents().badge == 1, "forgot what waits there")
            }),
            ("an answer from a notification", { s in
                let ref = DemoWorld.expiry().conversation!
                Pushes.shared.follow(tap("option-1"))
                try expect(s.app.wanted == .conversation(ref), "\(String(describing: s.app.wanted))")
                await s.settle(1200)
                let row = s.app.row(ref)
                try expect(row?.answering == .answered && s.app.alert == nil, "\(String(describing: row?.answering))")
            }),
            ("nothing is sent before Face ID", { s in
                let ref = DemoWorld.expiry().conversation!
                s.app.lock.demoLocked()
                s.app.wanted = nil
                Pushes.shared.follow(tap("option-0"))
                await s.settle(900)
                try expect(s.app.row(ref)?.answering == Answering.none && s.app.wanted == nil, "sent while locked")
                await s.app.lock.open()
                await s.settle(1200)
                try expect(s.app.row(ref)?.answering == .answered, "not sent after Face ID")
            }),
            ("left before Face ID came", { s in
                let ref = DemoWorld.expiry().conversation!
                s.app.lock.demoLocked()
                s.app.wanted = nil
                Pushes.shared.follow(tap("option-0"))
                Pushes.shared.wentAway()
                await s.app.lock.open()
                await s.settle(1200)
                try expect(s.app.row(ref)?.answering == Answering.none, "a later Face ID gave the answer")
                try expect(s.app.wanted == .conversation(ref) && s.app.alert?.title == "Not confirmed", "\(String(describing: s.app.alert))")
                let again = s.app.alert?.again
                s.app.alert = nil
                again?()
                await s.settle(1200)
                try expect(s.app.row(ref)?.answering == .answered && s.app.alert == nil, "not given when he asked for it")
            }),
            ("two answers at once", { s in
                s.world.machines[0].reach = .connecting
                s.world.machines[1].reach = .connecting
                Pushes.shared.follow(tap("option-0"))
                Pushes.shared.follow(tap("option-1", of: DemoWorld.bulk(), token: "2"))
                await s.settle(100)
                await Pushes.shared.left(s.app)
                let text = s.app.alert?.text ?? ""
                try expect(text.contains("Convert on the next request") && text.contains("Stop the import"), text)
                let again = s.app.alert?.again
                s.app.alert = nil
                s.world.machines[0].reach = .online
                s.world.machines[1].reach = .online
                again?()
                await s.settle(1200)
                for r in [DemoWorld.expiry(), DemoWorld.bulk()] { try expect(s.app.row(r.conversation!)?.answering == .answered, "not both: \(r.title)") }
            }),
            ("the machine cannot be reached", { s in
                let ref = DemoWorld.expiry().conversation!
                s.world.machines[0].reach = .notReachable(since: Date())
                Pushes.shared.follow(tap("option-0"))
                await s.settle(900)
                try expect(s.app.alert?.title == "Not sent" && s.app.alert?.text.contains("studio is not reachable") == true, "\(String(describing: s.app.alert))")
                try expect(s.app.row(ref)?.answering == Answering.none, "sent")
                // Again, once it is there.
                let again = s.app.alert?.again
                s.app.alert = nil
                s.world.machines[0].reach = .online
                again?()
                await s.settle(1200)
                try expect(s.app.row(ref)?.answering == .answered && s.app.alert == nil, "not sent the second time")
            }),
            ("the question was replaced", { s in
                s.world.verdict = .superseded
                Pushes.shared.follow(tap("option-0"))
                await s.settle(1200)
                try expect(s.app.alert?.title == "Not used" && s.app.alert?.again == nil, "\(String(describing: s.app.alert))")
            }),
            ("left before the machine had it", { s in
                s.world.machines[0].reach = .connecting
                Pushes.shared.follow(tap("reply", "In my own words"))
                await s.settle(100)
                await Pushes.shared.left(s.app)
                try expect(s.app.alert?.title == "Not confirmed" && s.app.alert?.text.contains("In my own words") == true, "\(String(describing: s.app.alert))")
                s.world.machines[0].reach = .online
                await s.settle(1000)
                try expect(s.app.row(DemoWorld.expiry().conversation!)?.answering == Answering.none, "sent behind the user's back")
            }),
            ("a machine that is no longer paired", { s in
                s.world.machines.removeFirst()
                s.app.wanted = nil
                Pushes.shared.follow(tap("option-0"))
                try expect(s.app.wanted == nil && s.app.alert?.title == "Not paired any more", "\(String(describing: s.app.alert))")
                s.app.alert = nil
                Pushes.shared.open(GlanceTarget.conversation(machine: DemoWorld.attic, id: "x").url)
                try expect(s.app.wanted == .conversation(ConversationRef(machine: DemoWorld.attic, conversation: "x")), "\(String(describing: s.app.wanted))")
            }),
            ("what shows while the app is open", { s in
                try expect(!Pushes.shared.shows(tap("").target), "shows what the list says")
                var test = tap("").target
                test.kind = "test"
                try expect(Pushes.shared.shows(test) && Pushes.shared.shows(nil), "hides a test")
                s.world.machines[0].reach = .notReachable(since: Date())
                try expect(Pushes.shared.shows(tap("").target), "hides the word of a machine that is not reached")
            }),
        ]

        /// A tap on the notification of the demo's first question.
        private static func tap(_ action: String, _ text: String? = nil, of row: AgentRow = DemoWorld.expiry(), token: String = "1") -> PushTap {
            let q = row.request!
            let p = PushPayload.with {
                $0.device = row.machine; $0.kind = .question; $0.project = row.project; $0.conversation = row.id
                $0.question = .with { $0.request = q.id; $0.token = String(repeating: token, count: 32); $0.id = q.questions[0].id; $0.text = "?"; $0.options = q.questions[0].options.map(\.label) }
            }
            let key = Curve25519.KeyAgreement.PrivateKey()
            return PushTap(userInfo: PushNotice(p, showsQuestions: true).userInfo(key), action: action, text: text, key: key)!
        }
    }
#endif
