#if os(macOS)
    import CryptoKit
    import Foundation
    import Testing

    @testable import Link
    @testable import Store
    @testable import Wire

    /// Everything together, as the app has it: `LiveSource` over `SSHLink`,
    /// a private sshd, the real devtools with its server and the hosts of
    /// its conversations, a stand-in for Claude Code that holds each of them
    /// to what it may say, and one for Apple's service (`RealMachine`). A
    /// cable between the phone and sshd loses what the test wants lost.
    /// `ios/e2e.sh` builds what it needs and runs it.
    @MainActor
    @Suite(.serialized, .enabled(if: !RealMachine.program.isEmpty && !RealMachine.fakes.isEmpty, "DEVTOOLS_BIN and DEVTOOLS_FAKES name no programs"))
    struct EndToEnd {
        @Test(.timeLimit(.minutes(5))) func aDayWithThePhone() async throws {
            let day = try Day()
            defer { day.stop() }
            do {
                try await pairsAndShowsTheMachine(day)
                let asked = try await isAskedAndAnswers(day)
                try await sendsOnceOverAConnectionThatIsCut(day, asked)
                let tree = try await startsInANewWorktree(day)
                try await readsTheDiffAndMerges(day, tree)
                try await watchesATerminalWithoutTouchingIt(day)
                try await isRemovedWhileItIsConnected(day)
            } catch {
                Issue.record("\(error)\n\(day.real.logs)")
            }
            // Whatever Claude Code was told twice, or not in its turn, is
            // here.
            #expect(day.real.read("fake.log") == "")
            await day.source.lock()
        }

        private func pairsAndShowsTheMachine(_ day: Day) async throws {
            let source = day.source
            let machine = try await day.phone.pair(day.desk)
            day.machine = machine
            #expect(source.paired == [machine] && day.row?.showsTerminals == true)

            // A phone that takes no notifications is sent none, and a test
            // says so.
            await #expect(throws: LinkError.self) { try await source.testNotification(on: machine.id) }
            source.pushTarget = .with { $0.token = "0a1b2c3d"; $0.environment = .development; $0.topic = "org.example.devtools" }
            try await day.until("the machine notifies") { day.row?.info?.notifies == true }
            let delivery = try await source.testNotification(on: machine.id)
            #expect(delivery.state == .sent && delivery.status == 200, "\(delivery)")
            #expect(try await day.push().kind == .test)

            await source.refreshProjects()
            let shop = try #require(source.projects.first { $0.name == "shop" }, "\(source.projects)")
            #expect(shop.worktrees.map(\.path) == [day.main])
            #expect(source.agents.isEmpty)
        }

        /// A conversation asks: its question is in the list and in a
        /// notification, and is answered once.
        private func isAskedAndAnswers(_ day: Day) async throws -> any ConversationModel {
            let source = day.source
            var new = NewConversation(machine: day.machine.id, cwd: day.main, harness: .claude)
            new.prompt = Play.question
            let ref = try await source.start(new)
            #expect(ref.conversation == new.id)

            try await day.until("the question is in the list") { source.agents.first?.request != nil }
            let row = try #require(source.agents.first)
            #expect(source.agents.count == 1 && row.conversation == ref && row.status == .needsYou && row.project == "shop" && row.branch == "main")
            let request = try #require(row.request)
            #expect(request.questions.first?.text == "Which colour do you prefer?" && request.token.count == 32)

            let push = try await day.push()
            #expect(push.kind == .question && push.conversation == ref.conversation && push.project == "shop" && push.waits == 1)
            #expect(push.question?.token == request.token && push.question?.options == ["Red", "Blue"])
            let notice = PushNotice(push, showsQuestions: true)
            #expect(notice.buttons == ["Red", "Blue"] && notice.body.split(separator: "\n").first == "Which colour do you prefer?")
            // What the answers mean came with it, a line for each.
            let details = try #require(request.questions.first?.options.map(\.description))
            #expect(push.question?.details == (details.contains { !$0.isEmpty } ? details : []))
            for (label, detail) in zip(notice.buttons, details) where !detail.isEmpty { #expect(notice.body.contains("\n\(label): \(detail)")) }

            let model = source.conversation(ref)
            model.open()
            try await day.until("the conversation is live") { model.connection == .live && model.state.requests.count == 1 }
            #expect(model.state.items.contains { $0.type == .user && $0.text == Play.question })
            #expect(model.features.isSuperset(of: [.stateLimit, .clientID, .requestToken]))
            var form = RequestForm(try #require(model.state.requests.first), harness: model.state.harness)
            form.choose("Blue")
            await model.answer(try #require(form.answer))
            #expect(model.answering == .answered)
            try await day.until("the turn goes on with the answer") { model.state.requests.isEmpty && model.state.items.last?.text == "Blue" && model.state.turn.isEmpty }
            try await day.until("nobody waits in the list") { source.agents.first.map { $0.status != .needsYou && $0.request == nil } ?? false }

            // The button of the notification is tapped after that: it
            // answers nothing.
            let tap = try #require(PushTap(userInfo: notice.userInfo(day.phone.pushKey), action: PushNotice.optionAction(0), text: nil, key: day.phone.pushKey)?.request)
            var late = Answer(request: tap.request, token: tap.token)
            late.answers = tap.answers
            await source.answer(ref, late)
            #expect([.superseded, .answered].contains(model.answering))
            let relay = try await day.link.relay(to: ref.conversation)
            do {
                _ = try await relay.ask(tap)
                Issue.record("a question was answered twice")
            } catch LinkError.refused(code: "superseded", _) {}
            await relay.close()
            return model
        }

        /// The reply to one message is lost, and the whole of another: each
        /// arrives once. Claude Code would refuse a second one.
        private func sendsOnceOverAConnectionThatIsCut(_ day: Day, _ model: any ConversationModel) async throws {
            for (text, answer, way) in [("The first reply is lost.", "One", Cable.Way.toPhone), ("The second never leaves.", "Two", .toMachine)] {
                try await day.until("the conversation is live") { model.connection == .live && model.state.turn.isEmpty }
                day.cable.lose(way)
                model.send(text, photos: [], delivery: .queue)
                let id = try #require(model.outbox.first?.id)
                try await day.until("it is on its way") { model.outbox.first?.step == .sending }
                if way == .toPhone {
                    try await day.until("the machine has done it") { day.real.keeps(answer, under: "state/devtools/ai") }
                } else {
                    try await Task.sleep(for: .milliseconds(500))
                    #expect(!day.real.keeps(id, under: "state/devtools/ai"))
                }
                #expect(!model.state.items.contains { $0.text == answer })
                day.cable.cut()
                try await day.until("the machine is missed") { day.row?.reach != .online }
                #expect(model.outbox.map(\.id) == [id])
                day.cable.mend()
                try await day.until("it has arrived", within: 30) { model.outbox.isEmpty && model.state.items.last?.text == answer && model.state.turn.isEmpty }
                #expect(model.state.items.count { $0.type == .user && $0.text == text } == 1)
            }
            // The log has each once too.
            let log = try await day.link.call(Items.with { $0.conversation = model.ref.conversation })
            #expect(log.items.filter { $0.type == .user }.map(\.text) == [Play.question, "The first reply is lost.", "The second never leaves."])
            #expect(day.pushes.isEmpty, "nobody follows it")
            model.close()
        }

        /// The reply to the start is lost, and it is one conversation all
        /// the same. Its end is told, since the phone follows it.
        private func startsInANewWorktree(_ day: Day) async throws -> String {
            let source = day.source, shop = try #require(source.projects.first { $0.name == "shop" })
            let path = try await source.addWorktree(on: day.machine.id, project: shop, branch: "lamp", from: "")
            #expect(source.projects.first { $0.name == "shop" }?.worktrees.map(\.path) == [day.main, path])
            #expect(try await source.addWorktree(on: day.machine.id, project: shop, branch: "lamp", from: "") == path)

            var new = NewConversation(machine: day.machine.id, cwd: path, harness: .claude)
            new.prompt = "Write the lamp."
            let ref = ConversationRef(machine: day.machine.id, conversation: new.id)
            source.notifications.followed.insert(ref)
            try await day.until("the machine knows whom the phone follows") { day.real.read("state/devtools/phone/wanted.json").contains(new.id) }
            let start = Task { try await source.start(new) }
            try await day.until("the machine has got it") { day.real.keeps("Write the lamp.", under: "state/devtools/ai") }
            day.cable.lose(.toPhone)
            try await day.until("the machine has done it") { day.real.read("work/shop/lamp/lamp.go") != "" }
            day.cable.cut()
            try await day.until("the machine is missed") { day.row?.reach != .online }
            day.cable.mend()
            #expect(try await start.value == ref)

            let push = try await day.push()
            #expect(push.kind == .done && push.conversation == new.id && push.final == "The lamp is written." && push.worktree == "lamp")
            try await day.until("it is done in the list") { source.agents.contains { $0.conversation == ref && $0.outcome == "The lamp is written." } }
            #expect(source.agents.count == 2 && source.agents.first?.conversation == ref && source.agents.first?.status == .done, "\(source.agents)")
            return path
        }

        private func readsTheDiffAndMerges(_ day: Day, _ path: String) async throws {
            let source = day.source, place = WorktreeRef(machine: day.machine.id, path: path)
            // What the agent wrote is there before anything is committed,
            // and is in the way of a merge.
            let diff = try await source.diff(place, base: .main, file: "")
            #expect(diff.files.map(\.path) == ["lamp.go"] && diff.files.first?.op == .add && diff.additions == 3, "\(diff)")
            #expect(diff.files.first?.hunks.first?.lines.first?.text == "package shop")
            #expect(try await source.plan(place).blockers.contains { $0.kind == .worktreeDirty })
            try day.git(path, "add", ".")
            try day.git(path, "commit", "-q", "-m", "write the lamp")

            let plan = try await source.plan(place)
            #expect(plan.blockers.isEmpty && plan.conflicts.isEmpty && plan.commits.map(\.subject) == ["write the lamp"], "\(plan)")
            let old = try day.git(day.main, "rev-parse", "HEAD")
            #expect(plan.main == old)
            let request = WorktreeMerge.with { $0.head = plan.head; $0.main = plan.main; $0.style = .squash; $0.message = "Add the lamp"; $0.remove = true }
            // The reply is lost here as well: a hook of the project holds
            // the merge until nothing reaches the phone any more.
            let hooks = try day.git(day.main, "rev-parse", "--path-format=absolute", "--git-path", "hooks", hooks: true), began = day.real.machine.path("hook-began"), go = day.real.machine.path("hook-go")
            try FileManager.default.createDirectory(atPath: hooks, withIntermediateDirectories: true)
            try "#!/bin/sh\ntouch \(began)\nwhile [ ! -e \(go) ]; do sleep 0.05; done\n".write(toFile: hooks + "/pre-commit", atomically: true, encoding: .utf8)
            try FileManager.default.setAttributes([.posixPermissions: 0o755], ofItemAtPath: hooks + "/pre-commit")
            let merge = Task { try await source.merge(place, request) }
            try await day.until("the hook runs", within: 30) { FileManager.default.fileExists(atPath: began) }
            #expect(try day.git(day.main, "rev-parse", "HEAD") == old, "main moves last")
            day.cable.lose(.toPhone)
            try day.real.machine.write("hook-go", "")
            try await day.until("the machine has done it", within: 30) { day.real.read("state/devtools/phone/merges.json").contains(plan.head) }
            day.cable.cut()
            try await day.until("the machine is missed") { day.row?.reach != .online }
            day.cable.mend()
            let merged = try await merge.value
            #expect(merged.repeated && merged.removed && merged.unfinished.isEmpty && merged.commits == 1, "\(merged)")
            #expect(try day.git(day.main, "rev-parse", "HEAD") == merged.main && merged.main != old)
            #expect(try day.git(day.main, "log", "--format=%s", old + "..HEAD") == "Add the lamp")
            #expect(FileManager.default.fileExists(atPath: day.main + "/lamp.go") && !FileManager.default.fileExists(atPath: path))
            try await day.until("the worktree is out of the list") { source.projects.first { $0.name == "shop" }?.worktrees.map(\.path) == [day.main] }
        }

        /// A window at the desk shows a shell. The phone watches it, types
        /// into it, fits it to its screen and lets it go.
        private func watchesATerminalWithoutTouchingIt(_ day: Day) async throws {
            let source = day.source, place = WorktreeRef(machine: day.machine.id, path: day.real.machine.path("work/app"))
            let desk = try TerminalCommand(day.real, ["switch", place.path], size: "110 34")
            defer { desk.end() }
            try await day.until("the desk shows a shell", within: 20) { desk.text.contains("ready>") && source.terminals(in: place).count == 1 }
            let terminal = try #require(source.terminals(in: place).first)
            /// The size as a program in the pane has it.
            func size(_ name: String, _ type: (String) async throws -> Void) async throws -> [Int] {
                let file = day.real.machine.path(name)
                try await type("stty size > \(file).part && mv \(file).part \(file)")
                try await day.until("the shell says its size") { FileManager.default.fileExists(atPath: file) }
                return try String(contentsOfFile: file, encoding: .utf8).split(whereSeparator: \.isWhitespace).compactMap { Int($0) }
            }
            let before = try await size("before") { desk.type($0 + "\r") }
            #expect(before.count == 2 && before[1] > 50 && before[1] <= 110 && before[0] <= 34)
            let shown = try #require(day.store.shown)

            let watch = try await source.watch(machine: terminal.machine, session: terminal.session, pane: terminal.pane)
            let seen = Seen(watch.frames)
            try await day.until("the phone sees it") { seen.last.map { [$0.rows, $0.cols] == before } ?? false }
            #expect(seen.text.contains("stty size"))
            func type(_ s: String) async throws {
                try await watch.send(.paste(s))
                try await watch.send(.key("enter", modifiers: 0, text: ""))
            }
            #expect(try await size("during", type) == before)
            try await watch.send(.paste("echo from-the-$((1+1))-phones"))
            try await watch.send(.key("enter", modifiers: 0, text: ""))
            try await day.until("both see what came of it") { seen.text.contains("from-the-2-phones") && desk.text.contains("from-the-2-phones") }
            let now = try #require(day.store.shown)
            #expect(now.sessions == shown.sessions && now.tabs == shown.tabs && now.panes.keys == shown.panes.keys)

            try await watch.fit(cols: 48, rows: 20)
            try await day.until("it has the size of the phone") { seen.last?.cols == 48 }
            #expect(try await size("fitted", type)[1] == 48)
            try await watch.giveBack()
            try await day.until("the desk has its size again") { seen.last.map { [$0.rows, $0.cols] == before } ?? false }
            await watch.close()
            #expect(try await size("after") { desk.type($0 + "\r") } == before)
            #expect(desk.isRunning)
        }

        private func isRemovedWhileItIsConnected(_ day: Day) async throws {
            #expect(day.row?.reach == .online)
            let removed = try day.real.devtools("pair", "remove", "iphone")
            #expect(removed.status == 0, "\(removed.text)")
            try await day.until("the phone knows", within: 30) { if case .needsYou = day.row?.reach { true } else { false } }
            guard case .needsYou(.phone("revoked", _)) = day.row?.reach else {
                Issue.record("the machine says \(String(describing: day.row?.reach))")
                return
            }
            // Nothing of the machine stays on the phone.
            #expect(day.source.agents.isEmpty && day.source.projects.isEmpty && day.source.notifications.followed.isEmpty)
            let known = day.cache.appending(path: "machines/" + day.machine.id + "/known.json").path(percentEncoded: false)
            // The disk has its own queue; what is gone there stays gone.
            try await day.until("the cache is gone") { !FileManager.default.fileExists(atPath: known) }
            try await Task.sleep(for: .seconds(2))
            #expect(!FileManager.default.fileExists(atPath: known))
            #expect(day.real.read("authorized_keys") == "" && !day.real.read("state/devtools/phone/wanted.json").contains("true"))
            await #expect(throws: LinkError.self) { try await day.link.call(Info()) }
        }
    }

    /// The machine, the cable and the phone of the test.
    @MainActor
    private final class Day {
        let desk: Desk
        let phone: Phone
        var machine = PairedMachine(id: "", name: "", user: "", port: 0, addresses: [], hostKey: Data(), signKey: Data())
        private var opened: Set<String> = []

        var real: RealMachine { desk.real }
        var cable: Cable { desk.cable }
        var main: String { desk.main }
        var source: LiveSource { phone.source }
        var cache: URL { phone.directory.appending(path: "cache") }

        init() throws {
            desk = try Desk()
            phone = try Phone()
            // What Claude Code is to be told, and says.
            try real.play(Play.asking([.init("The first reply is lost.", "One"), .init("The second never leaves.", "Two")]), in: "main")
            try real.play(Play.saying([.init("Write the lamp.", "The lamp is written.", before: Play.writing("lamp.go", "package shop\n\nfunc Lamp() {}\n"))]), in: "lamp")
        }

        func stop() {
            desk.stop()
            phone.remove()
        }

        var row: MachineRow? { source.machines.first }
        var store: MachineStore { source.stores[0] }
        var link: SSHLink { phone.link(machine) }

        @discardableResult
        func git(_ directory: String, _ arguments: String..., hooks: Bool = false) throws -> String {
            // Swift has no way to pass them on.
            try desk.git(directory, all: arguments, hooks: hooks)
        }

        /// The requests to Apple that nobody has read yet.
        var pushes: [String] {
            let all = (try? FileManager.default.contentsOfDirectory(atPath: real.machine.path("pushes"))) ?? []
            return all.filter { !$0.hasPrefix(".") && !opened.contains($0) }.sorted()
        }

        /// The next push, opened as the notification extension opens it.
        func push() async throws -> PushPayload {
            try await until("a push arrives") { !self.pushes.isEmpty }
            let name = pushes[0]
            opened.insert(name)
            let config = real.read("pushes/" + name)
            // The body is one line of curl's config, quoted: its escapes are
            // those of JSON.
            let line = try #require(config.split(separator: "\n").first { $0.hasPrefix("data-binary = ") })
            let body = Data(try JSONDecoder().decode(String.self, from: Data(line.dropFirst("data-binary = ".count).utf8)).utf8)
            #expect(config.contains("https://api.sandbox.push.apple.com/3/device/0a1b2c3d") && config.contains("apns-topic: org.example.devtools"))
            for told in ["shop", "colour", "lamp", machine.name] { #expect(!String(decoding: body, as: UTF8.self).contains(told), "Apple can read \(told)") }
            #expect(body.count <= 4096)
            return try phone.inbox.admit(JSONDecoder().decode(SealedPush.self, from: body), key: phone.pushKey, machines: source.paired).payload
        }

        func until(_ what: String, within seconds: Double = 15, _ holds: @MainActor () -> Bool) async throws {
            try await LinkTests.until(what, within: seconds, holds)
        }
    }
#endif
