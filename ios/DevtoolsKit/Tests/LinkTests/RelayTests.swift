#if os(macOS)
    import CryptoKit
    import Foundation
    import Testing

    @testable import Link
    @testable import Wire

    /// Reads the updates of a relay as Store does: folds them, and holds
    /// that no event is missing or comes twice.
    private actor Reader {
        private(set) var state = ConversationState()
        private(set) var states = 0
        private(set) var titles: [String] = []
        private(set) var end: LinkError??
        private(set) var gaps = 0

        init(_ stream: AsyncStream<ConversationUpdate>) {
            Task { for await u in stream { await self.take(u) } }
        }
        private func take(_ u: ConversationUpdate) {
            switch u {
            case .state(let s, _, _):
                state = s
                states += 1
            case .event(let e):
                if e.seq != state.seq + 1 { gaps += 1 }
                var cut = Set<String>()
                state.fold(e, cut: &cut)
                if e.kind == .title { titles.append(e.title) }
            case .ended(let e): end = .some(e)
            }
        }
    }

    @Suite(.serialized) struct Relays {
        private func say(_ relay: any ConversationRelay, _ words: String) async throws {
            _ = try await relay.ask(AISend.with { $0.text = words; $0.client = clientID(at: Date()) })
        }

        @Test func givesTheStateAndThenEveryEventOnce() async throws {
            try await withLink { machine, link in
                try await link.online()
                let relay = try await link.relay(to: conversation)
                #expect(relay.welcome.conversation == conversation && relay.welcome.features.contains(.clientID))
                let reader = Reader(await relay.updates(limit: 60, bytes: 524_288))
                #expect(await eventually { await reader.states == 1 })
                #expect(machine.done("ai.state") == ["ai.state 60 524288"])

                try await say(relay, "one two")
                #expect(await eventually { await reader.titles == ["one", "two"] })
                // A gap, a resync, an event of a later version and a rewind:
                // the state is taken again each time.
                for (i, words) in ["gap three", "resync", "strange", "rewind"].enumerated() {
                    try await say(relay, words)
                    #expect(await eventually { await reader.states == i + 2 }, "\(words)")
                }
                try await say(relay, "four")
                #expect(await eventually { await reader.titles.last == "four" })
                #expect(await reader.gaps == 0)
                #expect(await reader.end == nil)

                // The host ends the conversation, and says so.
                try await say(relay, "ended")
                #expect(await eventually { await reader.end == .some(nil) })
                await relay.close()
            }
        }

        @Test func aSlowReaderGetsTheStateAgain() async throws {
            try await withLink { _, link in
                try await link.online()
                let relay = try await link.relay(to: conversation)
                let updates = await relay.updates(limit: 60, bytes: 0)
                try await say(relay, "many")
                try await say(relay, "last")
                let reader = Reader(updates)
                #expect(await eventually { await reader.state.seq >= 3007 })
                #expect(await reader.gaps == 0)
                #expect(await reader.states > 1)
                await relay.close()
            }
        }

        @Test func readsAnItemFromItsChunks() async throws {
            try await withLink { _, link in
                try await link.online()
                let relay = try await link.relay(to: conversation)
                let item = try await relay.item("i9")
                #expect(item.id == "i9" && item.text.count == 100_000)
                #expect(await linkError { try await relay.ask(AIFork()) } == .refused(code: "unsupported", text: "not here"))
                await relay.close()
                #expect(await linkError { try await relay.ask(AIFork()) } != nil)
            }
        }

        @Test func aRequestThatIsGivenUpIsGivenUpInTheHost() async throws {
            try await withLink { machine, link in
                try await link.online()
                let relay = try await link.relay(to: conversation)
                let asked = Task { try await relay.ask(AICompact()) }
                try await Task.sleep(for: .milliseconds(200))
                asked.cancel()
                #expect(await linkError { try await asked.value } == .replyLost)
                #expect(await eventually { machine.done("ai.cancel").count == 1 })
                await relay.close()
            }
        }

        @Test func noHostAndTheWrongOne() async throws {
            try await withLink { _, link in
                try await link.online()
                #expect(
                    await linkError { try await link.relay(to: "00000000-0000-4000-8000-000000000000") }
                        == .phone(code: "no-host", text: "no host runs it"))
                #expect(
                    await linkError { try await link.relay(to: "11111111-1111-4111-8111-111111111111") }
                        == .refused(code: "wrong-conversation", text: ""))
                // Neither keeps its place.
                for _ in 0..<5 { _ = await linkError { try await link.relay(to: "11111111-1111-4111-8111-111111111111") } }
            }
        }

        /// The host dies, or the relay ends: the conversation may go on.
        @Test func aHostThatGoesWithoutAWord() async throws {
            try await withLink { _, link in
                try await link.online()
                let relay = try await link.relay(to: conversation)
                let reader = Reader(await relay.updates(limit: 5, bytes: 0))
                #expect(await linkError { try await say(relay, "die") } == .replyLost)
                #expect(await eventually { await reader.end == .some(.notReachable) })
                // The link itself is well, and the next relay finds its place.
                _ = try await link.relay(to: conversation)
            }
        }

        /// The connection is cut around every message of a send. The app
        /// repeats it with the same `client`, and it arrives once.
        @Test(arguments: ["relay:hello", "relay:welcome", "relay:watch", "relay:state", "relay:send", "relay:sent", "relay:ok"])
        func aSendThatIsCut(_ point: String) async throws {
            try await withLink { machine, link in
                try await link.online()
                try machine.write("cut", point)
                let client = clientID(at: Date())
                let message = AISend.with { $0.text = "hi"; $0.client = client }
                var ref = ""
                var reader: Reader?
                for _ in 0..<50 where ref.isEmpty {
                    do {
                        let relay = try await link.relay(to: conversation)
                        let r = Reader(await relay.updates(limit: 60, bytes: 0))
                        if reader == nil { reader = r }
                        if point == "relay:watch" || point == "relay:state" { try await Task.sleep(for: .milliseconds(200)) }
                        ref = try await relay.ask(message).ref
                        try await Task.sleep(for: .milliseconds(100))
                        await relay.close()
                    } catch let e as LinkError {
                        // Nothing else may come of a cut.
                        #expect([.notSent, .replyLost, .notReachable].contains(e), "\(e)")
                        try await Task.sleep(for: .milliseconds(100))
                    }
                }
                #expect(ref == "ref-" + client)
                #expect(machine.done("cut") == ["cut " + point])
                #expect(machine.done("sent") == ["sent " + client])
                try await link.online()
            }
        }
    }

    @Suite(.serialized) struct Panes {
        @Test func watchesOnePane() async throws {
            try await withLink { machine, link in
                try await link.online()
                let watch = try await link.watch(session: "s1", pane: "p1")
                #expect(machine.done("view.set") == ["view.set p1 True 0 0 False"])
                var frames = watch.frames.makeAsyncIterator()
                let f = try #require(await frames.next())
                // The pieces are one frame, and that of the view before is
                // not among them.
                #expect(f.full && !f.more && f.lines.map(\.s) == ["first", "second"] && f.cursor.x == 3 && f.pane == "p1")

                try await watch.send(.key("enter", modifiers: 2, text: ""))
                let long = String(repeating: "aé", count: 100_000)
                try await watch.send(.paste(long))
                try await watch.send(.scroll(top: 5))
                try await watch.send(.scroll(top: nil))
                #expect(await eventually { machine.done("pane.scroll").count == 2 })
                #expect(machine.done("input.key") == [#"input.key {"key": "enter", "mod": 2, "pane": "p1"}"#])
                let pastes = machine.done("input.paste")
                #expect(pastes.count == 2 && pastes[0].contains("\"more\": true") && pastes[0].contains("262144") && pastes[1].contains("37856"))
                #expect(machine.done("pane.scroll") == [#"pane.scroll {"pane": "p1", "top": 5}"#, #"pane.scroll {"pane": "p1"}"#])

                try await watch.wantClipboard(true)
                #expect(try await first(of: watch.clipboard) { $0 } == Data("copied".utf8))
                try await watch.fit(cols: 60, rows: 30)
                try await watch.giveBack()
                #expect(machine.done("view.set").dropFirst() == ["view.set p1 True 0 0 True", "view.set p1 False 60 30 False", "view.set p1 True 0 0 True"])

                // Another one ends it.
                let second = try await link.watch(session: "s1", pane: "p2")
                while await frames.next() != nil {}
                #expect(await linkError { try await watch.send(.paste("x")) } == .notSent)
                await watch.close()
                await second.close()
                #expect(await eventually { machine.done("view.clear").count == 1 })
                #expect(await linkError { try await link.watch(session: "s1", pane: "p9") } == .refused(code: "no-pane", text: "no pane p9"))
            }
        }

        /// Frames say what changed: when some had to be dropped, a whole one
        /// comes next.
        @Test func aScreenThatIsTooSlowIsShownAllOfItAgain() async throws {
            try await withLink { machine, link in
                try await link.online()
                let watch = try await link.watch(session: "s1", pane: "p1")
                try await watch.send(.key("flood", modifiers: 0, text: ""))
                #expect(await eventually { machine.done("view.set").count >= 2 })
                var last: UInt64 = 0, again = false
                for await f in watch.frames {
                    if f.full, last > 0 {
                        again = true
                        break
                    }
                    #expect(f.seq == last + 1)
                    last = f.seq
                }
                #expect(again)
                await watch.close()
            }
        }

        @Test func listsTheCatalog() async throws {
            try await withLink { _, link in
                try await link.online()
                var seen: [CatalogUpdate] = []
                for try await u in await link.catalog() { seen.append(u) }
                #expect(seen.count == 3)
                guard case .entries(let e) = seen[0], case .git(let path, let git) = seen[1], case .failed = seen[2] else {
                    Issue.record("\(seen)")
                    return
                }
                #expect(e[0].path == path && git.changes == 2)
            }
        }
    }
#endif
