#if os(macOS)
    import CryptoKit
    import Foundation
    import Testing

    @testable import Link
    @testable import Store
    @testable import Wire

    /// A machine with everything on it that a day with the phone needs: the
    /// real devtools with its server (`RealMachine`), a project cloned by it,
    /// a key for Apple's service, and a cable that leads to it.
    final class Desk: @unchecked Sendable {
        let real: RealMachine
        let cable: Cable
        /// The project's main worktree.
        let main: String

        /// `old` runs the server of the build before the phone.
        init(old: Bool = false) throws {
            let real = try RealMachine()
            self.real = real
            do {
                cable = try Cable(to: real.machine.port)
                real.cable = cable
                main = real.machine.path("work/shop/main")
                try real.machine.write("apns.p8", P256.Signing.PrivateKey().pemRepresentation + "\n")
                try FileManager.default.setAttributes([.posixPermissions: 0o600], ofItemAtPath: real.machine.path("apns.p8"))
                try real.machine.write("config/devtools/config", "root \(real.machine.path("work"))\nphone-push \(real.machine.path("apns.p8")) ABCDE12345 TEAM123456\n")
                try FileManager.default.createDirectory(atPath: real.machine.path("origin/shop"), withIntermediateDirectories: true)

                // A project as devtools clone makes it.
                let origin = real.machine.path("origin/shop")
                try real.machine.write("origin/shop/shop.go", "package shop\n")
                try git(origin, "init", "-q", "-b", "main")
                try git(origin, "add", ".")
                try git(origin, "commit", "-q", "-m", "first")
                try real.startServer(old: old)
                var tries = 0
                while try real.devtools("session", "list", "--json").status != 0, tries < 200 {
                    usleep(20_000)
                    tries += 1
                }
                let cloned = try real.devtools("clone", origin, "shop")
                guard FileManager.default.fileExists(atPath: main + "/shop.go") else { throw Failed("devtools clone: \(cloned.text)") }

                // For the commit of the merge, which devtools makes.
                try git(main, "config", "user.name", "Test")
                try git(main, "config", "user.email", "test@example.org")
            } catch {
                real.cable?.end()
                real.stop()
                throw error
            }
        }

        func stop() {
            cable.end()
            real.stop()
        }

        /// git in a repository of the test. It refuses any other.
        @discardableResult
        func git(_ directory: String, _ arguments: String...) throws -> String { try git(directory, all: arguments) }
        @discardableResult
        func git(_ directory: String, all arguments: [String], hooks: Bool = false) throws -> String {
            guard directory.hasPrefix(real.machine.path("")), FileManager.default.fileExists(atPath: directory) else { throw Failed("git in \(directory)") }
            if arguments.first != "init" {
                let of = try real.run("/usr/bin/git", ["-C", directory, "rev-parse", "--path-format=absolute", "--git-common-dir"]).text.trimmingCharacters(in: .whitespacesAndNewlines)
                guard of.hasPrefix(real.machine.path("")) else { throw Failed("\(directory) belongs to the repository \(of)") }
            }
            let settings = (["user.name=Test", "user.email=test@example.org", "commit.gpgsign=false"] + (hooks ? [] : ["core.hooksPath=/dev/null"])).flatMap { ["-c", $0] }
            let r = try real.run("/usr/bin/git", ["-C", directory] + settings + arguments)
            guard r.status == 0 else { throw Failed("git \(arguments): \(r.text)") }
            return r.text.trimmingCharacters(in: .whitespacesAndNewlines)
        }

        /// The process that hosts a conversation, nil when none does.
        func host(of conversation: String) -> Int32? {
            struct Run: Decodable { var id: String }
            let runs = real.machine.path("state/devtools/ai/run")
            for name in (try? FileManager.default.contentsOfDirectory(atPath: runs)) ?? [] where name.hasSuffix(".json") {
                guard let raw = FileManager.default.contents(atPath: runs + "/" + name), let run = try? JSONDecoder().decode(Run.self, from: raw) else { continue }
                if run.id == conversation, let pid = Int32(name.dropLast(5)), kill(pid, 0) == 0 { return pid }
            }
            return nil
        }

        /// The conversation as devtools itself reads it from its log.
        func log(_ conversation: String) throws -> String { try real.devtools("ai", "read", conversation, "--mode", "transcript").text }
    }

    /// The phone of a test: the app's data over its links, with a cache of
    /// its own.
    @MainActor
    final class Phone {
        let directory: URL
        let source: LiveSource
        let keys = TestKeys(P256.Signing.PrivateKey())
        let pushKey = Curve25519.KeyAgreement.PrivateKey()
        let inbox: PushInbox
        private let links = Links()

        final class Links: @unchecked Sendable {
            private let lock = NSLock()
            private var last: [String: SSHLink] = [:]
            func make(_ m: PairedMachine, _ keys: any KeyProvider) -> SSHLink {
                lock.withLock {
                    let l = SSHLink(m, keys: keys)
                    last[m.id] = l
                    return l
                }
            }
            subscript(_ machine: String) -> SSHLink? { lock.withLock { last[machine] } }
        }

        /// Give the directory of an earlier phone to start its app again.
        init(_ directory: URL? = nil, machines: [PairedMachine] = [], keys old: TestKeys? = nil) throws {
            self.directory = directory ?? URL(filePath: "/private/tmp").appending(path: "dtlink-phone-" + UUID().uuidString.prefix(8))
            try FileManager.default.createDirectory(at: self.directory.appending(path: "inbox"), withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
            inbox = PushInbox(directory: self.directory.appending(path: "inbox"))
            let keys = old ?? keys, push = pushKey.publicKey.rawRepresentation, links = links
            source = LiveSource(
                directory: self.directory.appending(path: "cache"), machines: machines, link: { links.make($0, keys) },
                pairing: { SSHPairing(keys: keys, sshKey: keys.key.publicKey.x963Representation, pushKey: push, appVersion: "0.1 (1)") })
        }

        func remove() { try? FileManager.default.removeItem(at: directory) }

        func link(_ machine: PairedMachine) -> SSHLink { links[machine.id]! }
        func row(_ machine: PairedMachine) -> MachineRow? { source.machines.first { $0.id == machine.id } }

        /// Pairs with the machine as the user does, and waits until it is
        /// online.
        func pair(_ desk: Desk, server: Bool = true) async throws -> PairedMachine {
            await source.unlock()
            let command = try TerminalCommand.pair(desk.real, "iphone")
            defer { command.end() }
            let pairing = source.pair()
            let words = try await pairing.begin(code: command.code(), deviceName: "iPhone")
            try await command.answer("yes", to: words)
            let machine = try await pairing.finish()
            try await until("devtools pair ends") { !command.isRunning }
            #expect(command.status == 0, "\(command.text)")
            source.add(machine)
            try await until("the machine is online") { self.row(machine)?.reach == .online && (!server || self.row(machine)?.server != nil) }
            return machine
        }

        /// Starts a conversation and opens it.
        func start(_ prompt: String, on machine: PairedMachine, in cwd: String, _ harness: HarnessName = .claude, photos: [Photo] = []) async throws -> any ConversationModel {
            var new = NewConversation(machine: machine.id, cwd: cwd, harness: harness)
            new.prompt = prompt
            new.photos = photos
            if harness == .codex { (new.model, new.effort) = (Play.codexModel, Play.codexEffort) }
            let model = source.conversation(try await source.start(new))
            model.open()
            try await until("the conversation is live") { model.connection == .live }
            return model
        }
    }

    /// Waits until `what` holds, and says what did not.
    @MainActor
    func until(_ what: String, within seconds: Double = 15, _ holds: @MainActor () -> Bool) async throws {
        let end = ContinuousClock.now + .seconds(seconds)
        while !holds() {
            guard ContinuousClock.now < end else { throw Failed("not within \(Int(seconds)) s: \(what)") }
            try await Task.sleep(for: .milliseconds(20))
        }
    }

    struct Failed: Error, CustomStringConvertible {
        let description: String
        init(_ text: String) { description = text }
    }

    /// What a watched pane shows now.
    @MainActor
    final class Seen {
        private(set) var last: Frame?
        private var rows: [Int: String] = [:]
        init(_ frames: AsyncStream<Frame>) {
            Task { [weak self] in
                for await f in frames {
                    guard let self else { return }
                    if f.full { rows = [:] }
                    for l in f.lines { rows[l.y] = l.s }
                    last = f
                }
            }
        }
        var text: String { rows.sorted { $0.key < $1.key }.map(\.value).joined(separator: "\n") }
    }

    /// Transcripts for the stand-ins of Claude Code and Codex, put together
    /// from the recordings of the drivers' own tests.
    enum Play {
        /// The question of the recording ask-user-question.
        static let question =
            "Use the AskUserQuestion tool to ask me one question: which colour I prefer, with options Red and Blue. Then reply with only the colour I chose. Do not use any other tool."
        /// That of Codex's request-user-input, whose answer is "spaces".
        static let codexQuestion =
            "Use the request_user_input tool to ask me one question: tabs or spaces? If you have no such tool, reply exactly NO_TOOL. After my answer, reply with my answer only."

        /// One turn of Claude Code.
        struct Turn {
            var prompt: String
            var answer: String
            /// What the message brings, in base64.
            var images: [(type: String, data: String)] = []
            /// Lines of the transcript that come before the answer.
            var before: [String] = []
            init(_ prompt: String, _ answer: String, images: [(type: String, data: String)] = [], before: [String] = []) {
                self.prompt = prompt
                self.answer = answer
                self.images = images
                self.before = before
            }
        }

        /// The recorded question, then one turn for each message.
        static func asking(_ turns: [Turn]) throws -> String {
            let start = try lines("ask-user-question")
            return text(try start + turns.enumerated().flatMap { try turn($1, number: $0 + 1) })
        }

        /// Turns from the start of the program on. A program that goes on with
        /// a conversation numbers them from `first`, so that nothing it says
        /// has the id of something said before.
        static func saying(_ turns: [Turn], from first: Int = 0) throws -> String {
            let start = try lines("text-turn").prefix { !$0.hasPrefix(#"> {"type":"user""#) }
            return text(try start + turns.enumerated().flatMap { try turn($1, number: first + $0) })
        }

        /// Writes a file. It takes a while, as a real turn does: the server
        /// sees the agent work before it is done.
        static func writing(_ path: String, _ text: String) throws -> [String] {
            [#"# {"pause":"2s"}"#, "# " + (try json(["write": path, "text": text]))]
        }
        /// Goes on once the file is there, which the test makes.
        static func awaiting(_ path: String) throws -> [String] { ["# " + (try json(["await": path]))] }

        /// So many commands and their output, two items each in the end: the
        /// command, and every second time a sentence after it.
        static func running(_ commands: Int) -> [String] {
            let session = #""session_id":"00000000-0000-4000-8000-000000000004""#
            func said(_ n: Int, _ content: String) -> String {
                #"< {"type":"assistant","message":{"model":"claude-haiku-5-5","id":"msg_\#(5000 + n)","type":"message","role":"assistant","content":[\#(content)],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":2,"output_tokens":4}},"parent_tool_use_id":null,\#(session),"uuid":"00000000-0000-4000-8000-\#(padded(700_000 + n, 12))"}"#
            }
            // As a message that stops for a tool call: the driver then knows
            // that it is done, and not only at the end of the turn.
            func event(_ n: Int, _ e: String) -> String {
                #"< {"type":"stream_event","event":\#(e),\#(session),"parent_tool_use_id":null,"uuid":"00000000-0000-4000-8000-\#(padded(700_000 + n, 12))"}"#
            }
            return (0..<commands).flatMap { n -> [String] in
                [
                    said(3 * n, #"{"type":"tool_use","id":"call-\#(n)","name":"Bash","input":{"command":"go test ./part\#(n)","description":"Tests part \#(n)"}}"#),
                    #"< {"type":"user","message":{"role":"user","content":[{"tool_use_id":"call-\#(n)","type":"tool_result","content":"ok part\#(n) 0.\#(n)s","is_error":false}]},"parent_tool_use_id":null,\#(session),"uuid":"00000000-0000-4000-8000-\#(padded(700_001 + 3 * n, 12))","tool_use_result":{"stdout":"ok part\#(n) 0.\#(n)s","stderr":"","interrupted":false,"isImage":false}}"#,
                    event(1_000_000 + 3 * n, #"{"type":"message_start","message":{"model":"claude-haiku-5-5","id":"msg_\#(5002 + 3 * n)","type":"message","role":"assistant","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":2,"output_tokens":1}}}"#),
                    said(3 * n + 2, #"{"type":"text","text":"Part \#(n) passes, and nothing in it had to be changed."}"#),
                    event(1_000_001 + 3 * n, #"{"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"input_tokens":2,"output_tokens":4}}"#),
                    event(1_000_002 + 3 * n, #"{"type":"message_stop"}"#),
                ]
            }
        }

        /// A recording of Codex, as devtools speaks to it in `cwd`: with the
        /// model and the effort of the recordings, and with its own tools,
        /// which the recordings were made without.
        static func codex(_ name: String, in cwd: String) throws -> String {
            let tools = #""mcp_servers.devtools.args":["ai","mcp"],"mcp_servers.devtools.command":"\#(RealMachine.program)","mcp_servers.devtools.env_vars":["DEVTOOLS_AI_CONVERSATION","DEVTOOLS_AI_CRED","DEVTOOLS_AI_ENDPOINT","DEVTOOLS_AI_STATE"],"mcp_servers.devtools.tool_timeout_sec":900,"#
            return text(try lines(name, of: "codex").map { $0.hasPrefix("> ") ? $0.replacingOccurrences(of: #""config":{"#, with: #""config":{"# + tools) : $0 })
                .replacingOccurrences(of: "/tmp/p0cx.w1", with: cwd)
        }
        static let codexModel = "gpt-6-luna", codexEffort = "low"

        private static func json(_ o: [String: String]) throws -> String {
            let e = JSONEncoder()
            e.outputFormatting = [.withoutEscapingSlashes, .sortedKeys]
            return String(decoding: try e.encode(o), as: UTF8.self)
        }

        private static let end = [#"# {"eof":true}"#, #"# {"exit":0}"#]
        private static func text(_ all: [String]) -> String { (all + end).joined(separator: "\n") + "\n" }

        private static func lines(_ name: String, of harness: String = "claude") throws -> [String] {
            try String(contentsOf: RealMachine.recording(name, of: harness), encoding: .utf8).split(separator: "\n").map(String.init).filter { !end.contains($0) }
        }

        /// The turn of the recording text-turn with other words, and with
        /// ids of its own. Id 4 is that of the session.
        private static func turn(_ t: Turn, number: Int) throws -> [String] {
            var out: [String] = []
            for var l in try lines("text-turn").drop(while: { !$0.hasPrefix(#"> {"type":"user""#) }) {
                // The answer comes whole: its first piece is the second.
                if l.contains(#""text_delta","text":"p""#) { continue }
                l = l.replacingOccurrences(of: #""text":"ong""#, with: #""text":"\#(t.answer)""#).replacingOccurrences(of: #""pong""#, with: #""\#(t.answer)""#)
                if !t.images.isEmpty {
                    let parts = t.images.map { #"{"type":"image","source":{"type":"base64","media_type":"\#($0.type)","data":"\#($0.data)"}}"# } + [#"{"type":"text","text":"\#(t.prompt)"}"#]
                    l = l.replacingOccurrences(of: #""content":"Reply with exactly the word pong and nothing else.""#, with: #""content":[\#(parts.joined(separator: ","))]"#)
                }
                l = l.replacingOccurrences(of: "Reply with exactly the word pong and nothing else.", with: t.prompt)
                l.replace(/(4000-8000-|msg_)(\d+)/) { m in Int(m.output.2) == 4 ? String(m.output.0) : m.output.1 + padded(1000 * number + Int(m.output.2)!, m.output.2.count) }
                if l.contains(#""type":"message_start""#) { out += t.before }
                out.append(l)
            }
            return out
        }

        /// With so many digits at least.
        private static func padded(_ n: Int, _ digits: Int) -> String {
            let s = String(n)
            return String(repeating: "0", count: max(0, digits - s.count)) + s
        }
    }

    extension RealMachine {
        func read(_ name: String) -> String { (try? String(contentsOfFile: machine.path(name), encoding: .utf8)) ?? "" }

        /// Whether a file under `directory` holds the text.
        func keeps(_ text: String, under directory: String) -> Bool {
            guard let all = FileManager.default.enumerator(atPath: machine.path(directory)) else { return false }
            for case let name as String in all where read(directory + "/" + name).contains(text) { return true }
            return false
        }
    }
#endif
