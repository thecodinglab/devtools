#if DEBUG
    import Store
    import SwiftUI
    import UIKit
    import Wire

    /// Brings the app into the state of one screen of docs/mobile/screens.html:
    /// `-demo -screen <its id there>`. `long` is a conversation of 5,000 items
    /// that grows, for measurements.
    @MainActor
    enum DemoStage {
        static let isAsked = ProcessInfo.processInfo.arguments.contains("-demo")
        static let id = UserDefaults.standard.string(forKey: "screen") ?? "agents"
        private static var entered = false

        static func model() -> AppModel {
            let world = DemoWorld()
            let app = AppModel(source: world, lock: AppLock(keys: nil) { false }, at: DemoWorld.now)
            set(world)
            return app
        }

        private static func set(_ w: DemoWorld) {
            switch id {
            case "agents-clear", "agents-failed":
                var ferry = DemoWorld.row(10, DemoWorld.attic, .done, "Bulk import", "ferry", "feature/bulk-import", "bulk-import", 18)
                ferry.outcome = "Rows that cannot be read are skipped and listed at the end."
                w.agents = [DemoWorld.glaze(6), DemoWorld.expiry(.working, 1), DemoWorld.accents(32), ferry, DemoWorld.terminal(), DemoWorld.passkeys()]
                if id == "agents-failed" { w.agents.insert(DemoWorld.maps(), at: 0) }
            case "answer-multi": w.agents[1].request = DemoWorld.ask("m", [DemoWorld.formats, DemoWorld.unreadable])
            case "answer-form": w.agents[2] = DemoWorld.row(3, DemoWorld.attic, .needsYou, "Offline maps", "fieldnotes", "feature/offline-maps", "offline-maps", 1); w.agents[2].request = DemoWorld.form
            case "approval": w.agents.insert(DemoWorld.go(), at: 0)
            case "subagents": w.agents.append(DemoWorld.slow())
            case "terminal-agent": w.agents.append(DemoWorld.terminal())
            case "offline":
                for i in w.machines.indices { w.machines[i].reach = .notReachable(since: DemoWorld.at(9, 38)); w.machines[i].seen = DemoWorld.at(9, 38) }
                for (i, t) in [(0, 36), (1, 32), (3, 29), (4, 38)] { w.agents[i].since = DemoWorld.at(9, t) }
                w.agents.remove(at: 2)
                for i in w.agents.indices { w.agents[i].stale = true }
            case "worktree-old": w.machines[1].info?.methods = [Info.type, Items.type, AIStart.type]
            case "merge-blocked":
                w.planned.blockers = [
                    .with { $0.kind = .mainDirty; $0.count = 1 },
                    .with { $0.kind = .agent; $0.title = "Session expiry"; $0.status = .working; $0.since = Int64(DemoWorld.ago(1).timeIntervalSince1970 * 1000) },
                ]
            case "merge-conflict": w.planned.conflicts = [.with { $0.file = "internal/session/store.go"; $0.lines = [.with { $0.start = 40; $0.end = 52 }] }]
            case "pair", "pair-side", "pair-check": w.machines = []; w.agents = []; w.projects = []
            case "empty": w.agents = []
            default: break
            }
        }

        static func enter(_ app: AppModel, _ nav: Navigator) async {
            guard isAsked, !entered, let w = app.source as? DemoWorld else { return }
            entered = true
            while !app.lock.opened { try? await Task.sleep(for: .milliseconds(50)) }
            let expiry = ConversationRef(machine: DemoWorld.studio, conversation: DemoWorld.expiry().id)
            let tree = WorktreeRef(machine: DemoWorld.studio, path: DemoWorld.expiry().cwd)
            func talk(_ title: String) -> ConversationRef { w.agents.first { $0.title == title }?.conversation ?? expiry }
            func fork(_ a: String, _ b: DemoWorld) { app.fill(expiry, DemoWorld.sessions) { $0.choose(a) } }
            let first = DemoWorld.sessions.questions[0].options[0].label

            // simctl cannot turn a device.
            if id.hasPrefix("ipad") && id != "ipad-portrait" || id == "pair-side", let scene = UIApplication.shared.connectedScenes.first as? UIWindowScene {
                scene.requestGeometryUpdate(.iOS(interfaceOrientations: .landscapeRight))
                try? await Task.sleep(for: .milliseconds(700))
            }
            switch id {
            case "agents-chosen": fork(first, w)
            case "agents-answered":
                w.agents[0].answering = .answered; w.agents[0].request = nil; w.agents[0].status = .working; w.agents[0].since = DemoWorld.now
                app.pretend(expiry, .init(question: DemoWorld.sessions.headline, answer: "Convert on the next request", at: DemoWorld.now))
            case "answer": nav.show(.conversation(expiry))
            case "answer-large", "ipad", "ipad-dark", "ipad-portrait", "ipad-keyboard":
                fork(first, w)
                nav.show(.conversation(expiry))
                if id != "answer-large", id != "ipad-portrait" { nav.side = .changes }
            case "answer-multi":
                let ref = talk("Bulk import"), r = w.agents[1].request!
                app.fill(ref, r) { $0.choose("CSV"); $0.choose("JSON") }
                nav.show(.conversation(ref))
            case "answer-form":
                let ref = talk("Offline maps")
                app.fill(ref, DemoWorld.form) { $0.values = ["region": .text("Tyrol"), "detail": .chosen(["14"]), "token": .text("abcdefghijkl")] }
                w.talk(ref).state.items = [DemoTalk.edit("e", "maps/tiles.go", 88, 12)]
                nav.show(.conversation(ref))
            case "approval": nav.show(.conversation(talk("Go 1.27")))
            case "conversation", "ipad-terminal", "rename", "go-back": nav.show(.conversation(talk("Glaze presets"))); if nav.wide, id == "ipad-terminal" { nav.show(side: .terminal) }
            case "composer":
                let ref = talk("Glaze presets"), t = w.talk(ref)
                t.state.items = [t.state.items[5], DemoTalk.item("a2", .agent) { $0.text = "The race test found one map that two imports share. I’m moving it behind the cache’s own lock."; $0.state = .running }]
                t.outbox = [Outgoing(id: "o1", text: "Keep the old cache API.", steer: true, made: DemoWorld.now, step: .taken(ref: "r"))]
                t.state.queue = [.with { $0.ref = "q1"; $0.text = "Then update the changelog." }]
                app.drafts[ref] = .init(text: "The preview should look like this, with the swatch above the name", photos: [photo()])
                nav.show(.conversation(ref))
                try? await Task.sleep(for: .milliseconds(900))
                NotificationCenter.default.post(name: .writeMessage, object: nil)
            case "subagents": nav.show(.conversation(talk("Slow startup")))
            case "agent": nav.show(.conversation(talk("Glaze presets"))); nav.go(.agent(talk("Glaze presets"), item: "s2", sub: ""))
            case "failed":
                let ref = talk("Offline maps")
                w.talk(ref).state.stall = .with { $0.exit = .with { $0.code = 2 } }
                nav.show(.conversation(ref))
            case "reconnecting":
                let t = w.talk(expiry)
                t.answered({ var a = Answer(request: "", token: ""); a.answers = [DemoWorld.sessions.questions[0].id: ["Convert on the next request"]]; return a }())
                t.state.items = Array(t.state.items.suffix(1)) + [DemoTalk.edit("e9", "session/store.go", 42, 11), DemoTalk.run("c9", "go test ./internal/session", 2.4)]
                t.state.status = .idle; t.state.turn = ""
                t.connection = .offline(.notReachable)
                t.seen = DemoWorld.at(9, 38)
                t.outbox = [Outgoing(id: "o1", text: "Also list the sessions we could not convert.", made: DemoWorld.now, step: .waiting)]
                nav.show(.conversation(expiry))
            case "diff", "diff-large": nav.show(.conversation(expiry)); nav.go(.changes(tree, from: expiry))
            case "merge", "merge-squash", "merge-blocked", "merge-conflict":
                nav.show(.conversation(expiry)); nav.go(.changes(tree, from: expiry))
                try? await Task.sleep(for: .milliseconds(600))
                nav.sheet = .merge(tree, from: expiry)
            case "projects": nav.tab = .projects
            case "worktree":
                w.agents.append({ var a = DemoWorld.row(12, DemoWorld.studio, .idle, "Where do we set cookies?", "orchard", "fix/session-expiry", "session-expiry", 0); a.since = DemoWorld.at(15, 0, day: 25); return a }())
                w.talk(talk("Where do we set cookies?")).state.harness = .codex; w.runs(talk("Where do we set cookies?"), .codex)
                nav.tab = .projects; nav.go(.worktree(tree))
            case "worktree-old":
                w.talk(talk("Bulk import")).state.harness = .codex; w.runs(talk("Bulk import"), .codex)
                nav.tab = .projects; nav.go(.worktree(WorktreeRef(machine: DemoWorld.attic, path: DemoWorld.bulk().cwd)))
            case "new", "new-photos": nav.sheet = .new(nil)
            case "search": if nav.wide { nav.searching = true; nav.query = "expiry" } else { nav.tab = .search }
            case "machines": nav.tab = .machines
            case "device": nav.tab = .machines; nav.go(.device)
            case "machine": nav.tab = .machines; nav.go(.machine(DemoWorld.studio))
            case "paired": nav.sheet = .pair
            case "unlock": app.lock.demoLocked()
            case "terminal-agent": nav.go(.plain(DemoWorld.terminal().id))
            case "terminal": nav.show(.terminal(TerminalRef(machine: DemoWorld.studio, session: "s1", pane: "nvim")))
            case "terminal-fit", "terminal-shell": nav.show(.terminal(TerminalRef(machine: DemoWorld.studio, session: "s1", pane: "t1")))
            // A program that prints as fast as the display shows it.
            case "terminal-fast": nav.show(.terminal(TerminalRef(machine: DemoWorld.studio, session: "s1", pane: "fast")))
            case "long":
                let ref = talk("Accents in search"), t = w.talk(ref)
                t.grow(to: 5000)
                nav.show(.conversation(ref))
                try? await Task.sleep(for: .seconds(3))
                t.state.items.append(DemoTalk.item("last", .agent, "t499") { $0.text = "And"; $0.state = .running })
                Task { for i in 0..<400 { t.say(i % 60 == 59 ? "\n\n" : " word\(i)"); try? await Task.sleep(for: .milliseconds(50)) } }
            default: break
            }
        }

        /// What the conversation asks first.
        static var asked: ConversationScreen.Asked? { !isAsked ? nil : id == "rename" ? .rename : id == "go-back" ? .rewind("u1") : nil }

        static var pairing: PairingScreen.Step? {
            switch isAsked ? id : "" {
            case "pair-check": .words("studio", ["copper", "lantern", "river"], DemoWorld.now.addingTimeInterval(240))
            case "paired": .paired("studio")
            default: nil
            }
        }

        static func choose(_ c: inout LineChoice?, _ question: inout String, in r: WorktreeDiff.Reply) {
            guard isAsked, id == "diff" || id == "diff-large", let f = r.files.first else { return }
            var l = LineChoice(path: f.path, hunk: 0, lines: id == "diff" ? 8...13 : 4...5)
            if id == "diff" { l.moveStart(1); l.moveEnd(-3, count: 15) }
            c = l
            question = "What if two requests convert it at once?"
        }
        static func squash(_ on: inout Bool) { if isAsked, id == "merge-squash" { on = true } }
        static func fill(prompt: Binding<String>, branch: Binding<String>, photos: Binding<[Photo]>, model: Binding<String>) {
            guard isAsked else { return }
            model.wrappedValue = "Opus 5.5"
            guard id == "new" || id == "new-photos" else { return }
            prompt.wrappedValue = "The weekly digest goes out twice when the job is restarted. Find out why, write a test that shows it, and then"
            branch.wrappedValue = "fix/digest-twice"
            photos.wrappedValue = [photo()]
            if id == "new-photos" { photos.wrappedValue = (0..<6).map { _ in photo() } }
        }

        /// A drawing in the place of a photo.
        static func photo() -> Photo {
            let r = UIGraphicsImageRenderer(size: CGSize(width: 200, height: 200)).jpegData(withCompressionQuality: 0.9) { c in
                UIColor(white: 0.88, alpha: 1).setFill(); c.fill(CGRect(x: 0, y: 0, width: 200, height: 200))
                for (i, color) in [UIColor.white, UIColor(red: 0.72, green: 0.42, blue: 0.29, alpha: 1), UIColor(red: 0.36, green: 0.5, blue: 0.6, alpha: 1)].enumerated() {
                    color.setFill(); UIBezierPath(roundedRect: CGRect(x: 40, y: 34 + i * 46, width: 120, height: 34), cornerRadius: 8).fill()
                }
            }
            return Photo(name: "demo.jpg", data: r)
        }
    }
#endif
