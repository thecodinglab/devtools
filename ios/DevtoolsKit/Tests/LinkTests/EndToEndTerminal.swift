#if os(macOS)
    import CoreGraphics
    import Foundation
    import Testing

    @testable import Link
    @testable import Store
    @testable import Terminal
    @testable import Wire

    /// A terminal of the app over ssh, beside a window at the desk that
    /// shows the same pane: `TerminalSession`, which holds all the app does
    /// with one, against the real server.
    @MainActor
    @Suite(.serialized, .enabled(if: !RealMachine.program.isEmpty && !RealMachine.fakes.isEmpty, "DEVTOOLS_BIN and DEVTOOLS_FAKES name no programs"))
    struct EndToEndTerminal {
        private struct Split: WireRequest {
            struct Reply: Message { @Field var pane: String }
            static let type = "pane.split"
            @Field var pane: String
            @Field var direction: String
        }

        /// A desk, a phone, and the pane both show.
        @MainActor private final class Scene {
            let desk: Desk, phone: Phone, machine: PairedMachine, window: TerminalCommand, row: TerminalRow
            let session: TerminalSession
            private var run: Task<Void, Never>?, files = 0
            var model: TerminalModel { session.model }

            init(_ desk: Desk, _ phone: Phone) async throws {
                (self.desk, self.phone) = (desk, phone)
                let machine = try await phone.pair(desk)
                self.machine = machine
                let window = try TerminalCommand(desk.real, ["switch", desk.main], size: "110 34")
                self.window = window
                let place = WorktreeRef(machine: machine.id, path: desk.main), source = phone.source
                try await until("the desk shows a shell", within: 20) { window.text.contains("ready>") && source.terminals(in: place).count == 1 }
                let row = try #require(source.terminals(in: place).first)
                self.row = row
                session = TerminalSession(machine: machine.id) { try await source.watch(machine: row.machine, session: row.session, pane: row.pane) }
                turn(48, 20)
                open()
            }
            func open() { run = Task { [session] in await session.run() } }
            func leave() async { run?.cancel(); await run?.value }
            func turn(_ cols: Int, _ rows: Int) { model.layout(CGSize(width: cols * 10, height: rows * 20), cell: CGSize(width: 10, height: 20)) }

            /// The size of the pane as a program in it has it, asked for by
            /// the desk or by the phone.
            func size(_ byPhone: Bool = false) async throws -> TerminalSize {
                files += 1
                let file = desk.real.machine.path("size\(files)"), command = "stty size > \(file).part && mv \(file).part \(file)"
                if byPhone {
                    model.paste(command)
                    model.press(.enter)
                } else {
                    window.type(command + "\r")
                }
                try await until("the shell says its size") { FileManager.default.fileExists(atPath: file) }
                let n = try String(contentsOfFile: file, encoding: .utf8).split(whereSeparator: \.isWhitespace).compactMap { Int($0) }
                return TerminalSize(cols: n[1], rows: n[0])
            }
            /// The size the server gives the pane, without a key that would
            /// change whose it is.
            func has(_ cols: Int, _ rows: Int? = nil) -> Bool { model.size?.cols == cols && (rows == nil || model.size?.rows == rows) }
            var state: ServerState? { phone.source.stores[0].shown }
        }

        private func with(_ body: (Scene) async throws -> Void) async throws {
            let desk = try Desk(), phone = try Phone()
            defer { desk.stop(); phone.remove() }
            do {
                let s = try await Scene(desk, phone)
                defer { s.window.end() }
                try await body(s)
                await s.leave()
            } catch { Issue.record("\(error)\n\(desk.real.logs)") }
            await phone.source.lock()
        }

        @Test(.timeLimit(.minutes(2))) func theDeskStaysAsItIs() async throws {
            try await with { s in
                try await until("it is shown") { s.session.phase == .live }
                let before = try await s.size(), was = try #require(s.state)
                #expect(s.model.size == before && before.cols > 50 && before.cols <= 110)

                // Reading back, far beyond what is on the screen.
                s.window.type("for i in $(seq 1 300); do echo line-$i; done\r")
                try await until("the end is seen") { s.model.visibleText.contains("line-300") }
                s.model.moved(to: CGPoint(x: 0, y: 100 * 20), zoom: 1, ended: true)
                try await until("the history comes") { s.model.visibleText.contains("line-9") && !s.model.visibleText.contains("line-300") }
                #expect(!s.model.follows)
                s.model.showEnd()
                try await until("the end is seen again") { s.model.visibleText.contains("line-300") }

                // Typing.
                s.model.paste("never")
                await s.session.type { true }
                for c in "echo from-the-" { s.model.type(String(c)) }
                s.model.type("$((1+1))-phones")
                s.model.press(.enter)
                try await until("both see it") { s.model.visibleText.contains("from-the-2-phones") && s.window.text.contains("from-the-2-phones") }
                #expect(!s.model.visibleText.contains("never"))
                // ctrl of the key row ends a program.
                s.model.paste("sleep 100")
                s.model.press(.enter)
                try await Task.sleep(for: .milliseconds(300))
                s.model.tapCtrl()
                s.model.type("c")
                #expect(try await s.size(true) == before)

                // What a program copies, once it was asked for.
                var copied: [String] = []
                s.session.copied = { copied.append(String(decoding: $0, as: UTF8.self)) }
                s.window.type("printf '\\033]52;c;Zmlyc3Q=\\007'\r")
                try await Task.sleep(for: .milliseconds(500))
                s.session.takesClipboard = true
                try await until("the desk goes on", within: 20) {
                    s.window.type("printf '\\033]52;c;c2Vjb25k\\007'\r")
                    return !copied.isEmpty
                }
                #expect(copied.allSatisfy { $0 == "second" }, "\(copied)")

                let now = try #require(s.state)
                #expect(now.sessions == was.sessions && now.tabs == was.tabs && now.panes.keys == was.panes.keys)
                await s.leave()
                #expect(try await s.size() == before)
            }
        }

        @Test(.timeLimit(.minutes(2))) func fitTakesTheSizeAndEveryWayOutGivesItBack() async throws {
            try await with { s in
                try await until("it is shown") { s.session.phase == .live }
                let before = try await s.size()
                await s.session.type { true }
                s.session.fit(true)
                try await until("it is fitted") { s.has(48, 20) }
                #expect(try await s.size(true) == TerminalSize(cols: 48, rows: 20))
                s.turn(90, 12)
                try await until("it is turned") { s.has(90, 12) }
                s.session.fit(false)
                try await until("the desk has its own") { s.model.size == before }

                // The app locks: the connection goes, and the size with it.
                s.session.fit(true)
                try await until("it is fitted") { s.has(90, 12) }
                await s.leave()
                await s.phone.source.lock()
                #expect(try await s.size() == before)
                await s.phone.source.unlock()
                s.open()
                try await until("it is watched again", within: 30) { s.session.phase == .live && s.model.size == before }
                #expect(!s.session.fits && !s.session.mayType)

                // A tunnel: the desk gets its size while the phone is away.
                s.session.fit(true)
                await s.session.type { true }
                try await until("it is fitted") { s.has(90, 12) }
                s.desk.cable.cut()
                try await until("it is missed", within: 30) { if case .lost = s.session.phase { true } else { false } }
                s.model.type("x")
                #expect(s.session.unsent)
                #expect(try await s.size() == before)
                s.desk.cable.mend()
                try await until("the machine is there", within: 60) { s.phone.row(s.machine)?.showsTerminals == true }
                s.session.again()
                try await until("it is fitted again") { s.session.phase == .live && s.has(90, 12) }

                // Who works at the desk has the size, and keeps it.
                try await Task.sleep(for: .milliseconds(800))
                s.window.type(" ")
                try await until("the desk took it") { s.session.isRetaken && s.model.size == before }
                try await Task.sleep(for: .milliseconds(600))
                #expect(s.model.size == before)
                s.session.fitAgain()
                try await until("it is fitted once more") { s.has(90, 12) && !s.session.isRetaken }
                await s.leave()
                #expect(try await s.size() == before)
            }
        }

        /// The phone goes on to another pane, which has closed meanwhile. The
        /// server then keeps the view it had: the app has to end it.
        @Test(.timeLimit(.minutes(2))) func aPaneThatHasGoneGivesTheSizeBack() async throws {
            try await with { s in
                try await until("it is shown") { s.session.phase == .live }
                let before = try await s.size()
                await s.session.type { true }
                s.session.fit(true)
                try await until("it is fitted") { s.has(48, 20) }
                // The pane says its size by itself: a key at the desk would
                // take it back.
                let file = s.desk.real.machine.path("says")
                s.model.paste("for i in $(seq 1 600); do stty size > \(file).part && mv \(file).part \(file); sleep 0.1; done")
                s.model.press(.enter)
                func says(_ t: TerminalSize) -> Bool { (try? String(contentsOfFile: file, encoding: .utf8))?.split(whereSeparator: \.isWhitespace).compactMap { Int($0) } == [t.rows, t.cols] }
                try await until("the pane says it") { says(TerminalSize(cols: 48, rows: 20)) }
                let source = s.phone.source, row = s.row
                let other = TerminalSession(machine: row.machine) { try await source.watch(machine: row.machine, session: row.session, pane: "p999") }
                other.model.layout(CGSize(width: 480, height: 400), cell: CGSize(width: 10, height: 20))
                let run = Task { await other.run() }
                try await until("the other one has gone") { other.phase == .over(.closed) && s.session.phase == .over(.elsewhere) }
                try await until("the desk has its own") { says(before) }
                run.cancel()
                await run.value
            }
        }

        /// Beside another pane this one gets only a part of the size.
        @Test(.timeLimit(.minutes(2))) func aPaneOfASplitTab() async throws {
            try await with { s in
                try await until("it is shown") { s.session.phase == .live }
                let whole = try #require(s.model.size)
                let other = try await s.phone.link(s.machine).ask(Split.with { $0.pane = s.row.pane; $0.direction = "right" })
                try await until("it has less room") { (s.model.size?.cols ?? 0) < whole.cols }
                let before = try #require(s.model.size)
                s.session.fit(true)
                try await until("it fills the phone") { s.has(48, 20) }
                s.session.fit(false)
                try await until("the desk has its own") { s.model.size == before }

                // The pane closes, and its session lives on.
                #expect(s.phone.source.pane(s.row.pane, on: s.machine.id) != .gone && !other.pane.isEmpty)
                await s.session.type { true }
                s.model.type("exit")
                s.model.press(.enter)
                try await until("the pane is gone or ended") {
                    switch s.phone.source.pane(s.row.pane, on: s.machine.id) {
                    case .gone: true
                    case .here(let p): p.exit != nil
                    case .unknown: false
                    }
                }
                print("the pane after exit: \(s.phone.source.pane(s.row.pane, on: s.machine.id))")
                if s.phone.source.pane(s.row.pane, on: s.machine.id) == .gone {
                    #expect(s.session.phase == .live, "the server says nothing of it")
                    s.session.close()
                    try await until("it is over") { s.session.phase == .over(.closed) }
                }
            }
        }
    }
#endif
