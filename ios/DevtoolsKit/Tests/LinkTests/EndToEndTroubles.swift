#if os(macOS)
    import CryptoKit
    import Foundation
    import Testing

    @testable import Link
    @testable import Store
    @testable import Wire

    /// What a day has beside its usual way (`EndToEnd`), over the same real
    /// devtools: Codex, photos, conversations that ended, machines that go,
    /// builds that are older, a host that is killed, a bad network, a long
    /// transcript.
    @MainActor
    @Suite(.serialized, .enabled(if: !RealMachine.program.isEmpty && !RealMachine.fakes.isEmpty, "DEVTOOLS_BIN and DEVTOOLS_FAKES name no programs"))
    struct EndToEndTroubles {
        nonisolated static let hasOld = !RealMachine.old.isEmpty

        /// Runs `body` with a machine and a phone, and holds the harnesses to
        /// what they were told.
        private func with(old: Bool = false, _ body: (Desk, Phone) async throws -> Void) async throws {
            let desk = try Desk(old: old)
            defer { desk.stop() }
            let phone = try Phone()
            defer { phone.remove() }
            do { try await body(desk, phone) } catch { Issue.record("\(error)\n\(desk.real.logs)") }
            await phone.source.lock()
            #expect(desk.real.read("fake.log") == "")
        }

        /// The messages of the user in the log, in their order.
        private func messages(_ m: any ConversationModel, _ phone: Phone, _ machine: PairedMachine) async throws -> [String] {
            try await phone.link(machine).call(Items.with { $0.conversation = m.ref.conversation }).items.filter { $0.type == .user }.map(\.text)
        }

        @Test(.timeLimit(.minutes(2))) func codexAsksAndIsAnswered() async throws {
            try await with { desk, phone in
                try desk.real.play(Play.codex("request-user-input", in: desk.main), in: "main", by: .codex)
                let machine = try await phone.pair(desk)
                let model = try await phone.start(Play.codexQuestion, on: machine, in: desk.main, .codex)
                try await until("Codex asks") { model.state.requests.count == 1 }
                try await until("the question is in the list") { phone.source.agents.first?.request != nil }
                #expect(model.state.harness == .codex)
                let request = model.state.requests[0]
                #expect(request.questions.first?.text == "Tabs or spaces?" && request.questions.first?.options.map(\.label) == ["Tabs", "Spaces"])
                var form = RequestForm(request, harness: .codex)
                form.ownWords = "spaces"
                await model.answer(try #require(form.answer))
                #expect(model.answering == .answered)
                try await until("Codex goes on with the answer") { model.state.items.last?.text == "spaces" && model.state.turn.isEmpty }
                #expect(try await messages(model, phone, machine) == [Play.codexQuestion])
                model.close()
            }
        }

        /// One goes with the start, two with a message. The harness gets the
        /// very bytes, and so does the phone when it looks at them again.
        @Test(.timeLimit(.minutes(2))) func photosGoUpAndComeDown() async throws {
            try await with { desk, phone in
                func photo(_ head: [UInt8], _ count: Int, _ name: String) -> Photo {
                    var g = SystemRandomNumberGenerator()
                    return Photo(name: name, data: Data(head) + Data((0..<count).map { _ in UInt8.random(in: 0...255, using: &g) }))
                }
                let png: [UInt8] = [0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A], jpeg: [UInt8] = [0xFF, 0xD8, 0xFF, 0xE0]
                let first = photo(png, 90, "a.png"), second = photo(jpeg, 2_000_000, "b.jpg"), third = photo(png, 700, "c.png")
                try desk.real.play(
                    Play.saying([
                        .init("What is this?", "A lamp.", images: [("image/png", first.data.base64EncodedString())]),
                        .init("And these?", "Two lamps.", images: [("image/jpeg", second.data.base64EncodedString()), ("image/png", third.data.base64EncodedString())]),
                    ]), in: "main")
                let machine = try await phone.pair(desk)
                let model = try await phone.start("What is this?", on: machine, in: desk.main, photos: [first])
                try await until("the first turn ends") { model.state.items.last?.text == "A lamp." && model.state.turn.isEmpty }
                model.send("And these?", photos: [second, third], delivery: .queue)
                #expect(model.outbox.first?.photos == 2)
                try await until("the second turn ends", within: 30) { model.state.items.last?.text == "Two lamps." && model.state.turn.isEmpty && model.outbox.isEmpty }
                let said = model.state.items.filter { $0.type == .user }
                #expect(said.map(\.images) == [1, 2])
                #expect(try await model.image(said[0].id, 0) == first.data)
                #expect(try await model.image(said[1].id, 0) == second.data)
                #expect(try await model.image(said[1].id, 1) == third.data)
                await #expect(throws: LinkError.self) { try await model.image(said[1].id, 2) }
                await phone.source.lock()
                let kept = phone.directory.appending(path: "cache/machines/\(machine.id)/photos").path(percentEncoded: false)
                #expect(((try? FileManager.default.contentsOfDirectory(atPath: kept)) ?? []).isEmpty, "a photo that was sent stays on the phone")
                model.close()
            }
        }

        /// The agent has ended. The conversation is read from its log, and a
        /// message starts it again, also in the next run of the app, which
        /// shows it from its cache before it reaches the machine.
        @Test(.timeLimit(.minutes(2))) func anEndedConversationIsResumed() async throws {
            try await with { desk, phone in
                try desk.real.play(Play.saying([.init("Look at the shop.", "It sells lamps.")]), in: "main")
                try desk.real.play(Play.saying([.init("What else?", "Shades.")], from: 5), in: "main", resumed: true)
                let machine = try await phone.pair(desk)
                let model = try await phone.start("Look at the shop.", on: machine, in: desk.main)
                try await until("the turn ends") { model.state.items.last?.text == "It sells lamps." && model.state.turn.isEmpty }
                let host = try #require(desk.host(of: model.ref.conversation))
                kill(host, SIGTERM)
                try await until("it has ended") { model.connection == .ended }
                #expect(model.state.items.last?.text == "It sells lamps.")
                // Before that `ai.start` starts nothing (theHostIsKilledInASend).
                try await until("the server has seen it", within: 30) { !phone.source.agents.contains { $0.conversation == model.ref } }
                await phone.source.lock()

                let next = try Phone(phone.directory, machines: [machine], keys: phone.keys)
                desk.cable.cut()
                await next.source.unlock()
                let again = next.source.conversation(model.ref)
                again.open()
                #expect(again.state.items.map(\.text) == model.state.items.map(\.text) && again.seen != nil)
                again.send("What else?", photos: [], delivery: .queue)
                #expect(again.outbox.first?.step == .waiting)
                desk.cable.mend()
                try await until("it goes on", within: 30) { again.connection == .live && again.outbox.isEmpty && again.state.items.last?.text == "Shades." && again.state.turn.isEmpty }
                #expect(try await messages(again, next, machine) == ["Look at the shop.", "What else?"])
                #expect(desk.host(of: model.ref.conversation) != host)
                again.close()
                await next.source.lock()
            }
        }

        /// One of two machines goes away in the middle of its work and comes
        /// back; the other one is as it was all the time.
        @Test(.timeLimit(.minutes(3))) func oneOfTwoMachinesGoesAway() async throws {
            let a = try Desk(), b = try Desk(), phone = try Phone()
            defer {
                a.stop()
                b.stop()
                phone.remove()
            }
            do {
                try a.real.play(Play.asking([]), in: "main")
                try b.real.play(Play.saying([.init("Count the lamps.", "Seven."), .init("And the shades?", "Three."), .init("And now?", "Four.")]), in: "main")
                let first = try await phone.pair(a), second = try await phone.pair(b)
                #expect(phone.source.paired == [first, second])
                let asks = try await phone.start(Play.question, on: first, in: a.main)
                let counts = try await phone.start("Count the lamps.", on: second, in: b.main)
                try await until("both are in the list") { phone.source.agents.count == 2 && phone.source.agents[0].request != nil && phone.source.agents[1].status != .working }
                #expect(phone.source.agents.map(\.machine) == [first.id, second.id])
                try await until("both have their projects") { phone.source.projects.filter { $0.name == "shop" }.map(\.machine) == [first.id, second.id] }

                a.cable.cut()
                try await until("the first is missed") { if case .notReachable = phone.row(first)?.reach { true } else { false } }
                #expect(phone.row(second)?.reach == .online)
                #expect(phone.source.agents.first?.stale == true && phone.source.agents.last?.stale == false)
                #expect(asks.connection == .offline(.notReachable) && asks.seen != nil && asks.state.requests.count == 1)
                // An answer needs its machine now; it is not kept for later.
                var form = RequestForm(asks.state.requests[0], harness: .claude)
                form.choose("Red")
                await asks.answer(try #require(form.answer))
                #expect(asks.answering == .refused(.notSent))
                counts.send("And the shades?", photos: [], delivery: .queue)
                try await until("the second goes on") { counts.state.items.last?.text == "Three." && counts.state.turn.isEmpty && counts.outbox.isEmpty }
                var last = SearchResults()
                for await r in phone.source.search("lamps") { last = r }
                #expect(last.failed == [first.name] && last.waiting.isEmpty && last.found.allSatisfy { $0.machine == second.id } && !last.found.isEmpty, "\(last)")
                await #expect(throws: LinkError.notSent) { _ = try await phone.source.plan(WorktreeRef(machine: first.id, path: a.main)) }

                a.cable.mend()
                try await until("the first is back", within: 30) { phone.row(first)?.reach == .online && phone.source.agents.first?.stale == false && asks.connection == .live }
                form = RequestForm(asks.state.requests[0], harness: .claude)
                form.choose("Blue")
                await asks.answer(try #require(form.answer))
                try await until("the question is answered") { asks.state.items.last?.text == "Blue" && asks.state.turn.isEmpty }

                // The second is forgotten while it is connected.
                phone.source.forget(machine: second.id)
                #expect(phone.source.machines.map(\.id) == [first.id] && phone.source.agents.allSatisfy { $0.machine == first.id })
                await phone.source.lock()
                #expect(!FileManager.default.fileExists(atPath: phone.directory.appending(path: "cache/machines/" + second.id).path(percentEncoded: false)))
                #expect(FileManager.default.fileExists(atPath: phone.directory.appending(path: "cache/machines/" + first.id).path(percentEncoded: false)))
            } catch {
                Issue.record("\(error)\n\(a.real.logs)\n\(b.real.logs)")
            }
            await phone.source.lock()
            #expect(a.real.read("fake.log") + b.real.read("fake.log") == "")
        }

        /// devtools on the machine was updated and its server was not
        /// restarted yet.
        @Test(.timeLimit(.minutes(2)), .enabled(if: hasOld)) func aServerThatIsOlder() async throws {
            try await with(old: true) { desk, phone in
                // The old one takes no config with a line it does not know.
                try desk.real.machine.write("config/devtools/config", "root \(desk.real.machine.path("work"))\n")
                try desk.real.play(Play.asking([]), in: "main")
                let view = try TerminalCommand(desk.real, ["ai", Play.question], size: "100 40", program: "devtools-old", in: desk.main)
                defer { view.end() }
                let machine = try await phone.pair(desk)
                #expect(phone.row(machine)?.showsTerminals == false && phone.row(machine)?.info?.server.running == true)
                try await until("its agent is in the list") { phone.source.agents.first?.status == .needsYou }
                try await until("its projects are there") { phone.source.projects.contains { $0.name == "shop" } }

                // What needs the newer server says so, and nothing is begun.
                var new = NewConversation(machine: machine.id, cwd: desk.main, harness: .claude)
                new.prompt = "Never."
                await #expect { _ = try await phone.source.start(new) } throws: { ($0 as? LinkError).map { if case .refused = $0 { true } else { false } } ?? false }
                await #expect(throws: LinkError.self) { _ = try await phone.source.watch(machine: machine.id, session: "s1", pane: "p1") }
                #expect(phone.source.terminals(in: WorktreeRef(machine: machine.id, path: desk.main)).isEmpty)
                // The diff needs no server.
                #expect(try await phone.source.diff(WorktreeRef(machine: machine.id, path: desk.main), base: .main, file: "").files.isEmpty)
            }
        }

        /// A conversation that runs since before the update: its host knows
        /// neither ids of messages nor tokens of questions. It is answered
        /// from the open conversation alone, and a message whose reply was
        /// lost is never sent again by the app.
        @Test(.timeLimit(.minutes(2)), .enabled(if: hasOld)) func aHostThatIsOlder() async throws {
            try await with { desk, phone in
                try desk.real.play(Play.asking([.init("Once.", "One")]), in: "main")
                let view = try TerminalCommand(desk.real, ["ai", Play.question], size: "100 40", program: "devtools-old", in: desk.main)
                defer { view.end() }
                let machine = try await phone.pair(desk)
                try await until("its question is in the list") { phone.source.agents.first?.request != nil }
                let row = phone.source.agents[0], ref = try #require(row.conversation), request = try #require(row.request)
                #expect(request.token.isEmpty)
                var form = RequestForm(request, harness: .claude)
                form.choose("Blue")
                await phone.source.answer(ref, try #require(form.answer))
                #expect(phone.source.agents.first?.answering == .refused(.unsupported), "\(phone.source.agents)")

                let model = phone.source.conversation(ref)
                model.open()
                try await until("the conversation is live") { model.connection == .live && model.state.requests.count == 1 }
                #expect(model.features.isDisjoint(with: [.stateLimit, .clientID, .requestToken]))
                await model.answer(try #require(form.answer))
                #expect(model.answering == .answered)
                try await until("the turn goes on") { model.state.items.last?.text == "Blue" && model.state.turn.isEmpty }

                desk.cable.lose(.toPhone)
                model.send("Once.", photos: [], delivery: .queue)
                try await until("the machine has done it") { desk.real.keeps(#"One"#, under: "state/devtools/ai/conversations") }
                desk.cable.cut()
                try await until("the machine is missed") { phone.row(machine)?.reach != .online }
                desk.cable.mend()
                try await until("it is back", within: 30) { model.connection == .live && model.state.items.last?.text == "One" }
                try await until("the app says that it may have been sent") { model.outbox.first?.step == .uncertain }
                try await Task.sleep(for: .seconds(2))
                #expect(model.state.items.count { $0.type == .user && $0.text == "Once." } == 1)
                model.discard(model.outbox[0].id)
                #expect(model.outbox.isEmpty)
                model.close()
            }
        }

        /// The host is killed before it has read a message, and after it has
        /// given one to the agent and nobody heard. The app says that they
        /// may have been sent, sends neither by itself, and the user does.
        @Test(.timeLimit(.minutes(3))) func theHostIsKilledInASend() async throws {
            try await with { desk, phone in
                try desk.real.play(Play.saying([.init("Begin.", "Begun."), .init("Given and not told.", "Done.")]), in: "main")
                try desk.real.play(Play.saying([], from: 5), in: "main", resumed: true)
                let machine = try await phone.pair(desk)
                let model = try await phone.start("Begin.", on: machine, in: desk.main)
                try await until("the turn ends") { model.state.items.last?.text == "Begun." && model.state.turn.isEmpty }

                desk.cable.lose(.toPhone)
                model.send("Given and not told.", photos: [], delivery: .queue)
                try await until("the agent has done it") { desk.real.keeps("Done.", under: "state/devtools/ai/conversations") }
                kill(try #require(desk.host(of: model.ref.conversation)), SIGKILL)
                desk.cable.cut()
                try await until("the machine is missed") { phone.row(machine)?.reach != .online }
                desk.cable.mend()
                try await until("it says so", within: 30) { model.connection == .ended && model.outbox.first?.step == .uncertain }
                // The transcript shows what became of it.
                #expect(model.state.items.last?.text == "Done.")
                #expect(try await messages(model, phone, machine) == ["Begin.", "Given and not told."])
                #expect(desk.host(of: model.ref.conversation) == nil, "the app has started it again by itself")
                model.discard(model.outbox[0].id)

                // Resumed without a message, and killed before it reads one.
                _ = try await phone.source.start(NewConversation(id: model.ref.conversation, machine: machine.id, cwd: desk.main, harness: .claude))
                try await until("it runs again", within: 30) { model.connection == .live }
                let host = try #require(desk.host(of: model.ref.conversation))
                kill(host, SIGSTOP)
                model.send("Never read.", photos: [], delivery: .queue)
                try await until("it is on its way") { model.outbox.first?.step == .sending }
                try await Task.sleep(for: .milliseconds(300))
                kill(host, SIGKILL)
                try await until("it says so", within: 30) { model.connection == .ended && model.outbox.first?.step == .uncertain }
                #expect(try await messages(model, phone, machine) == ["Begin.", "Given and not told."])
                try desk.real.play(Play.saying([.init("Never read.", "Read now.")], from: 7), in: "main", resumed: true)
                // Until the server has seen that the host is gone it takes the
                // pane for one where the conversation runs, and `ai.start`
                // starts nothing (paneFor in internal/server/aiopen.go).
                try await until("the server has seen it", within: 30) { !phone.source.agents.contains { $0.conversation == model.ref } }
                model.resend(model.outbox[0].id)
                try await until("the user has sent it", within: 30) { model.outbox.isEmpty && model.state.items.last?.text == "Read now." && model.state.turn.isEmpty }
                #expect(try await messages(model, phone, machine) == ["Begin.", "Given and not told.", "Never read."])
                model.close()
            }
        }

        /// The host of a new conversation is killed while it gives the first
        /// message to the agent. Nobody knows whether it arrived: the app
        /// says so, looks for the conversation, and only the user sends the
        /// message again, once and with its photo.
        @Test(.timeLimit(.minutes(3))) func theHostIsKilledInTheFirstSend() async throws {
            try await with { desk, phone in
                let photo = Photo(name: "a.jpg", data: Data([0xFF, 0xD8, 0xFF, 0xE0]) + Data((0..<1_500_000).map { _ in UInt8.random(in: 0...255) }))
                let turn = Play.Turn("What is this?", "A lamp.", images: [("image/jpeg", photo.data.base64EncodedString())])
                try desk.real.play(Play.saying([turn]), in: "main", deaf: true)
                let machine = try await phone.pair(desk)
                var new = NewConversation(machine: machine.id, cwd: desk.main, harness: .claude)
                new.prompt = turn.prompt
                new.photos = [photo]
                let first = Task { try await phone.source.start(new) }
                try await until("the message is on its way", within: 30) { desk.real.keeps(#""clients""#, under: "state/devtools/ai/conversations") }
                try await Task.sleep(for: .milliseconds(300))
                kill(try #require(desk.host(of: new.id)), SIGKILL)
                await #expect { try await first.value } throws: { ($0 as? StartError)?.mayBeSent == true && ($0 as? StartError)?.unsent == false }
                #expect(phone.source.doubts == [new])

                // The same once more, as Try Again does, also in the next run
                // of the app.
                await phone.source.lock()
                let next = try Phone(phone.directory, machines: [machine], keys: phone.keys)
                await next.source.unlock()
                try await until("the machine is online", within: 30) { next.row(machine)?.reach == .online }
                try desk.real.play(Play.saying([turn], from: 5), in: "main", resumed: true)
                try desk.real.play(Play.saying([turn], from: 5), in: "main")
                var attempt = StartAttempt(doubt: try #require(next.source.doubts.first))
                let model = next.source.conversation(try await next.source.start(attempt.next(new)))
                #expect(next.source.doubts.isEmpty && model.ref.conversation == new.id)
                model.open()
                try await until("it runs again", within: 30) { model.connection == .live }
                #expect(model.outbox.map(\.step) == [.uncertain] && model.outbox[0].text == turn.prompt && model.outbox[0].photos == 1)
                try await Task.sleep(for: .seconds(2))
                #expect(model.outbox.map(\.step) == [.uncertain] && model.state.turn.isEmpty && !model.state.items.contains { $0.type == .agent }, "it was sent by itself")
                model.resend(model.outbox[0].id)
                try await until("the user has sent it", within: 30) { model.outbox.isEmpty && model.state.items.last?.text == "A lamp." && model.state.turn.isEmpty }
                // The host wrote the first down before it gave it on. The agent
                // heard one: another would have failed it.
                #expect(try await messages(model, next, machine) == [turn.prompt, turn.prompt])
                #expect(model.state.items.count { $0.type == .agent } == 1)
                #expect(try await model.image(model.state.items[1].id, 0) == photo.data)
                model.close()
                await next.source.lock()
            }
        }

        /// Its host has just died, and the server does not know yet: the pane
        /// passes for one where the conversation runs. It is started again
        /// at once all the same.
        @Test(.timeLimit(.minutes(3))) func aConversationIsStartedAgainAtOnce() async throws {
            try await with { desk, phone in
                try desk.real.play(Play.saying([.init("Begin.", "Begun.")]), in: "main")
                try desk.real.play(Play.saying([.init("Go on.", "Gone on.")], from: 5), in: "main", resumed: true)
                let machine = try await phone.pair(desk)
                let model = try await phone.start("Begin.", on: machine, in: desk.main)
                try await until("the turn ends") { model.state.items.last?.text == "Begun." && model.state.turn.isEmpty }
                try await until("the server knows of it") { phone.source.agents.contains { $0.conversation == model.ref } }
                for word in ["resumed", "sent to"] {
                    let host = try #require(desk.host(of: model.ref.conversation))
                    kill(host, SIGKILL)
                    if word == "resumed" {
                        let ref = try await phone.source.start(NewConversation(id: model.ref.conversation, machine: machine.id, cwd: desk.main, harness: .claude))
                        #expect(ref == model.ref)
                    } else {
                        // A message to one that has ended starts it too.
                        try await until("it has ended") { model.connection == .ended }
                        model.send("Go on.", photos: [], delivery: .queue)
                    }
                    try await until("it is \(word)", within: 30) { model.connection == .live && model.outbox.isEmpty }
                    #expect(desk.host(of: model.ref.conversation).map { $0 != host } == true)
                }
                try await until("the turn ends") { model.state.items.last?.text == "Gone on." && model.state.turn.isEmpty }
                #expect(try await messages(model, phone, machine) == ["Begin.", "Go on."])
                model.close()
            }
        }

        /// A mobile network at its worst: a third of a second each way, 24
        /// KiB each second, and pieces that are lost. A photo that takes half
        /// a minute, and the state of a conversation that takes as long,
        /// arrive over one connection.
        @Test(.timeLimit(.minutes(5))) func aSlowAndLossyNetwork() async throws {
            try await with { desk, phone in
                let photo = Photo(name: "a.png", data: Data([0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A]) + Data((0..<700_000).map { _ in UInt8.random(in: 0...255) }))
                let long = String(repeating: "All of the lamps are lit. ", count: 1200)
                try desk.real.play(
                    Play.saying((0..<14).map { .init("Say \($0).", long) } + [.init("What is this?", "A lamp.", images: [("image/png", photo.data.base64EncodedString())])]), in: "main")
                let machine = try await phone.pair(desk)
                let model = try await phone.start("Say 0.", on: machine, in: desk.main)
                for i in 1..<14 { model.send("Say \(i).", photos: [], delivery: .queue) }
                try await until("there is much to read", within: 60) { model.state.items.count { $0.type == .agent } == 14 && model.state.turn.isEmpty && model.outbox.isEmpty }
                model.close()

                desk.cable.slow(.init(bytesPerSecond: 24_000, delay: 0.3, loss: 0.03))
                var reaches: [Reach] = []
                let watch = Task { while !Task.isCancelled { if let r = phone.row(machine)?.reach, r != .online { reaches.append(r) }; try await Task.sleep(for: .milliseconds(50)) } }
                let clock = ContinuousClock()
                model.open()
                try await until("the conversation is live", within: 90) { model.connection == .live }
                model.send("What is this?", photos: [photo], delivery: .queue)
                try await until("the photo is told", within: 120) { model.state.items.last?.text == "A lamp." && model.state.turn.isEmpty && model.outbox.isEmpty }
                let took = await clock.measure { _ = try? await phone.source.plan(WorktreeRef(machine: machine.id, path: desk.main)) }
                #expect(took < .seconds(10))
                watch.cancel()
                #expect(reaches.isEmpty, "the connection was given up: \(reaches.count)")
                #expect(model.state.items.count { $0.text == "What is this?" } == 1)
                desk.cable.slow(nil)
                model.close()
            }
        }

        /// 5,000 items: the end of them is there at once, whether the
        /// conversation runs or not, and all of them can be read.
        @Test(.timeLimit(.minutes(5))) func aLongTranscript() async throws {
            try await with { desk, phone in
                try desk.real.play(Play.saying([.init("Test all of it.", "All of it passes.", before: Play.running(2500))]), in: "main")
                let machine = try await phone.pair(desk)
                let model = try await phone.start("Test all of it.", on: machine, in: desk.main)
                try await until("the turn ends", within: 60) { model.state.items.last?.text == "All of it passes." && model.state.turn.isEmpty }
                model.close()
                await phone.source.lock()

                let clock = ContinuousClock()
                for ended in [false, true] {
                    if ended {
                        kill(try #require(desk.host(of: model.ref.conversation)), SIGTERM)
                        try await until("it has ended") { desk.host(of: model.ref.conversation) == nil }
                    }
                    let next = try Phone(machines: [machine], keys: phone.keys)
                    defer { next.remove() }
                    await next.source.unlock()
                    try await until("the machine is online") { next.row(machine)?.server != nil }
                    let again = next.source.conversation(model.ref)
                    let took = try await clock.measure {
                        again.open()
                        try await until("it is shown") { again.connection == (ended ? .ended : .live) }
                    }
                    #expect(took < .seconds(2), "\(took)")
                    #expect(again.state.items.count == 60 && again.state.omitted == 4942 && again.hasOlder && again.state.items.last?.text == "All of it passes.")
                    // Up to its first item, as whoever scrolls there does.
                    let whole = try await clock.measure { while again.hasOlder { try await again.loadOlder() } }
                    let all = again.older + again.state.items
                    #expect(all.count == 5002 && Set(all.map(\.id)).count == 5002 && all.first?.text == "Test all of it.", "\(all.count)")
                    let commands = all.filter { $0.type == .command }.map(\.command)
                    #expect(commands.count == 2500 && commands.first?.contains("part0") == true && commands.last?.contains("part2499") == true, "\(commands.prefix(2))")
                    print("5,000 items, \(ended ? "ended" : "live"): opened in \(took), all of it read in \(whole)")
                    again.close()
                    await next.source.lock()
                }
            }
        }
    }
#endif
