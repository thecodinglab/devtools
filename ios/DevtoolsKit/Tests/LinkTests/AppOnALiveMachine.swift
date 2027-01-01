#if os(macOS)
    import CryptoKit
    import Foundation
    import Testing

    @testable import Link
    @testable import Store
    @testable import Wire

    private enum Asked {
        static let simulator = ProcessInfo.processInfo.environment["DEVTOOLS_APP_SIM"] ?? ""
        static let app = ProcessInfo.processInfo.environment["DEVTOOLS_APP_ID"] ?? ""
        static let pictures = ProcessInfo.processInfo.environment["DEVTOOLS_APP_PICTURES"] ?? ""
    }

    /// The app itself, in a simulator, over a machine with everything on it
    /// (`Desk`). It goes through its own screens (App/LiveCheck) and asks here
    /// for what happens on the machine meanwhile. DEVTOOLS_APP_SIM is the
    /// simulator, DEVTOOLS_APP_ID the app installed there; `ios/e2e.sh --app`
    /// makes both. DEVTOOLS_APP_PICTURES may name a directory for a picture
    /// of the screen after each step.
    @MainActor
    @Suite(.enabled(if: !Asked.simulator.isEmpty && !RealMachine.program.isEmpty && !RealMachine.fakes.isEmpty, "DEVTOOLS_APP_SIM names no simulator"))
    struct AppOnALiveMachine {
        @Test(.timeLimit(.minutes(10))) func aDayWithTheApp() async throws {
            let day = try AppDay()
            defer { day.stop() }
            try await day.runTheApp()
            #expect(day.ended == 0 && day.said.contains("CHECK live ok"), "\(day.said)\n\(day.desk.real.logs)")
            #expect(day.desk.real.read("fake.log") == "")
            await day.other.source.lock()
        }
    }

    @MainActor
    private final class AppDay {
        let desk: Desk
        /// Another phone of the same user: what the agents at the desk are
        /// told comes from it.
        let other: Phone
        private var otherMachine: PairedMachine?
        private let directory: URL
        private var pairing: TerminalCommand?
        private var window: TerminalCommand?
        private var asked: (any ConversationModel)?
        private var before = ""
        private(set) var said = ""
        private(set) var ended: Int32?

        init() throws {
            desk = try Desk()
            other = try Phone()
            directory = URL(filePath: desk.real.machine.path("ask"))
            try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
            try desk.real.play(Play.asking([.init("Say one.", "The first word."), .init("Say two.", "The second word.")]), in: "main")
            try desk.real.play(Play.saying([.init("Write the lamp.", "The lamp is written.", before: Play.writing("lamp.go", "package shop\n\nfunc Lamp() {}\n"))]), in: "lamp")
            try desk.real.play(Play.saying([.init("Test all of it.", "All of it passes.", before: Play.running(2500))]), in: "long")
            for name in ["bench", "long"] {
                let path = desk.real.machine.path("work/" + name)
                try FileManager.default.createDirectory(atPath: path, withIntermediateDirectories: true)
                try desk.git(path, "init", "-q", "-b", "main")
            }
        }

        func stop() {
            pairing?.end()
            window?.end()
            desk.stop()
            other.remove()
        }

        /// Starts it, serves it, and gives it a face about every second.
        func runTheApp() async throws {
            let app = Process(), out = Pipe()
            app.executableURL = URL(filePath: "/usr/bin/xcrun")
            app.arguments = ["simctl", "launch", "--console-pty", "--terminate-running-process", Asked.simulator, Asked.app, "-live", directory.path(percentEncoded: false)]
            app.environment = RealMachine.environment
            app.standardOutput = out
            app.standardError = out
            app.standardInput = FileHandle.nullDevice
            let heard = Heard()
            out.fileHandleForReading.readabilityHandler = { h in
                let d = h.availableData
                if d.isEmpty { h.readabilityHandler = nil } else { heard.add(d) }
            }
            let faces = Task.detached {
                while !Task.isCancelled {
                    Self.simctl("spawn", Asked.simulator, "notifyutil", "-p", "com.apple.BiometricKit_Sim.pearl.match")
                    try? await Task.sleep(for: .seconds(1))
                }
            }
            defer { faces.cancel() }
            try app.run()
            var number = 1
            while app.isRunning {
                let ask = directory.appending(path: "\(number).ask")
                if let raw = try? Data(contentsOf: ask) {
                    var answer = "ok"
                    do { answer = try await serve(String(decoding: raw, as: UTF8.self)) } catch { answer = "error: \(error)" }
                    try Data(answer.utf8).write(to: directory.appending(path: "\(number).answer"), options: .atomic)
                    number += 1
                }
                try await Task.sleep(for: .milliseconds(50))
            }
            said = heard.text.split(whereSeparator: \.isNewline).filter { $0.hasPrefix("CHECK") }.joined(separator: "\n")
            if said.isEmpty { said = heard.text }
            // simctl does not pass on how the app ended; it said it.
            ended = said.contains("CHECK live ok") ? 0 : 1
            print(said)
        }

        private func serve(_ what: String) async throws -> String {
            let words = what.split(separator: " ", maxSplits: 1).map(String.init), rest = words.count > 1 ? words[1] : ""
            switch words.first {
            case "hello": return what
            case "code":
                let command = try TerminalCommand.pair(desk.real, "simulator")
                pairing = command
                return try await command.code()
            case "yes":
                guard let pairing else { throw Failed("nothing pairs") }
                // The words the app shows are those the machine shows.
                let words = rest.components(separatedBy: ", ")
                try await until("the machine shows “\(rest)”: \(pairing.text)", within: 10) { pairing.text.contains(words.joined(separator: "   ")) }
                try await pairing.answer("yes", to: words)
                try await until("devtools pair ends") { !pairing.isRunning }
                guard pairing.status == 0 else { throw Failed(pairing.text) }
            case "ask":
                let machine = try await other.pair(desk)
                otherMachine = machine
                asked = try await other.start(Play.question, on: machine, in: desk.main)
            case "answered":
                try await until("the agent has the answer") { self.asked?.state.items.last?.text == "Blue" && self.asked?.state.requests.isEmpty == true }
            case "said":
                // Once, and not a second time a little later.
                try await until("the agent was told") { self.asked?.state.items.contains { $0.type == .user && $0.text == rest } == true }
                try await Task.sleep(for: .seconds(1))
                let n = asked?.state.items.count { $0.type == .user && $0.text == rest }
                guard n == 1 else { throw Failed("the agent was told \(n ?? 0) times") }
            case "cut":
                desk.cable.cut()
            case "mend":
                desk.cable.mend()
                if let otherMachine { try await until("the other phone is back", within: 40) { self.other.row(otherMachine)?.reach == .online } }
            case "commit":
                let tree = desk.real.machine.path("work/shop/lamp")
                before = try desk.git(desk.main, "rev-parse", "HEAD")
                try desk.git(tree, "add", ".")
                try desk.git(tree, "commit", "-q", "-m", "write the lamp")
            case "merged":
                guard try desk.git(desk.main, "log", "--format=%s", before + "..HEAD") == "write the lamp" else { throw Failed("main has something else") }
                guard FileManager.default.fileExists(atPath: desk.main + "/lamp.go"), !FileManager.default.fileExists(atPath: desk.real.machine.path("work/shop/lamp")) else { throw Failed("the worktree is still there") }
            case "desk":
                let w = try TerminalCommand(desk.real, ["switch", desk.real.machine.path("work/bench")], size: "110 34")
                window = w
                try await until("the desk shows a shell", within: 20) { w.text.contains("ready>") }
            case "type":
                window?.type("echo from-the-$((1+1))-desks\r")
            case "typed":
                try await until("the desk sees it") { self.window?.text.contains("from-the-2-phones") == true }
            case "long":
                guard let otherMachine else { throw Failed("no machine") }
                let model = try await other.start("Test all of it.", on: otherMachine, in: desk.real.machine.path("work/long"))
                try await until("the turn ends", within: 60) { model.state.items.last?.text == "All of it passes." && model.state.turn.isEmpty }
                model.close()
            case "remove":
                let r = try desk.real.devtools("pair", "remove", "simulator")
                guard r.status == 0 else { throw Failed(r.text) }
            case "picture":
                guard !Asked.pictures.isEmpty else { break }
                Self.simctl("io", Asked.simulator, "screenshot", Asked.pictures + "/\(rest).png")
            default: throw Failed("nobody knows “\(what)”")
            }
            return "ok"
        }

        nonisolated private static func simctl(_ arguments: String...) {
            let p = Process()
            p.executableURL = URL(filePath: "/usr/bin/xcrun")
            p.arguments = ["simctl"] + arguments
            p.environment = RealMachine.environment
            p.standardOutput = FileHandle.nullDevice
            p.standardError = FileHandle.nullDevice
            guard (try? p.run()) != nil else { return }
            p.waitUntilExit()
        }

        private final class Heard: @unchecked Sendable {
            private let lock = NSLock()
            private var all = Data()
            func add(_ d: Data) { lock.withLock { all.append(d) } }
            var text: String { lock.withLock { String(decoding: all, as: UTF8.self) } }
        }
    }
#endif
