#if os(macOS)
    import CryptoKit
    import Foundation
    import Testing

    @testable import Link
    @testable import Wire

    /// The real devtools behind the private sshd of `Machine`: its own home,
    /// config, state and server, all in the directory of the test. DEVTOOLS_BIN
    /// names the program, and DEVTOOLS_FAKES the test binary that plays Claude
    /// Code (ios/README.md); without them there is nothing to test against.
    final class RealMachine: @unchecked Sendable {
        static let program = ProcessInfo.processInfo.environment["DEVTOOLS_BIN"] ?? ""
        static let fakes = ProcessInfo.processInfo.environment["DEVTOOLS_FAKES"] ?? ""
        /// devtools as it was before it knew of a phone.
        static let old = ProcessInfo.processInfo.environment["DEVTOOLS_OLD"] ?? ""

        let machine: Machine
        private var server = Process()
        /// The port the phone is told: sshd's, or that of a cable before it.
        var port: Int { cable?.port ?? machine.port }
        var cable: Cable?

        init() throws {
            machine = try Machine()
            try machine.allowNobody()
            for d in ["home/.ssh", "config/devtools", "state", "bin", "work/app"] {
                try FileManager.default.createDirectory(atPath: machine.path(d), withIntermediateDirectories: true)
            }
            try FileManager.default.createSymbolicLink(atPath: machine.path("home/.ssh/authorized_keys"), withDestinationPath: machine.path("authorized_keys"))
            try machine.write("config/devtools/config", "root \(machine.path("work"))\n")
            try machine.write("home/.profile", "PATH=\(machine.path("bin")):/usr/bin:/bin:/usr/sbin:/sbin; export PATH\nPS1='ready> '; export PS1\n")
            // Everything of this devtools stays in the directory, whoever
            // starts it: sshd gives a login the home of the user.
            for (name, program) in [("devtools", Self.program), ("devtools-old", Self.old)] {
                try script(
                    name,
                    """
                    # The pane, for a program in one of this server's; whoever
                    # runs the tests may sit in a pane of a server of their own.
                    [ "$DEVTOOLS_SOCKET" = \(machine.path("state/devtools/server.sock")) ] || unset DEVTOOLS_PANE
                    exec /usr/bin/env -i ${DEVTOOLS_PANE:+DEVTOOLS_PANE="$DEVTOOLS_PANE"} \\
                      HOME=\(machine.path("home")) XDG_STATE_HOME=\(machine.path("state")) XDG_CONFIG_HOME=\(machine.path("config")) \\
                      SHELL=/bin/sh TERM=xterm-256color LANG=en_US.UTF-8 USER="$USER" DEVELOPER_DIR=\(ProcessInfo.processInfo.environment["DEVELOPER_DIR"] ?? "") \\
                      PATH=\(machine.path("bin")):/usr/bin:/bin:/usr/sbin:/sbin DEVTOOLS_INHIBIT_SLEEP=0 GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1 \\
                      SSH_ORIGINAL_COMMAND="$SSH_ORIGINAL_COMMAND" \(program) "$@"
                    """)
            }
            // Each harness plays the transcript named like its directory
            // (`play`), and one short turn everywhere else. In the home it is
            // asked what it is.
            try FileManager.default.createDirectory(atPath: machine.path("plays"), withIntermediateDirectories: true)
            for name in ["claude", "codex"] {
                try script(
                    name,
                    """
                    play="\(machine.path("plays"))/$(basename "$PWD").\(name)"
                    case " $* " in *" --resume "*) [ ! -e "$play-resumed" ] || play="$play-resumed" ;; esac
                    [ -e "$play" ] || play="\(Self.recording("text-turn", of: name).path(percentEncoded: false))"
                    [ "$PWD" != "$(cd "$HOME" && pwd -P)" ] || play="\(Self.recording("probe", of: name).path(percentEncoded: false))"
                    export DEVTOOLS_AI_FAKE_\(name.uppercased())="$play" DEVTOOLS_AI_FAKE_LOG=\(machine.path("fake.log"))
                    if [ -e "$play-deaf" ]; then
                        # Takes the greeting and nothing more: a message longer than a
                        # pipe holds stays on its way until its host is gone.
                        mkfifo "$play-deaf.$$"
                        exec 3<&0
                        { read -r first; printf '%s\\n' "$first"; while kill -0 $PPID; do sleep 0.05; done; kill -9 $$; } <&3 >"$play-deaf.$$" 2>/dev/null &
                        exec \(machine.path("bin/play/" + name)) "$@" <"$play-deaf.$$" 3<&-
                    fi
                    exec \(machine.path("bin/play/" + name)) "$@"
                    """)
            }
            // Apple's service: keeps what it is asked, and takes everything.
            try FileManager.default.createDirectory(atPath: machine.path("pushes"), withIntermediateDirectories: true)
            try script(
                "curl",
                """
                f=$(mktemp "\(machine.path("pushes"))/.part.XXXXXX") && cat > "$f"
                mv "$f" "\(machine.path("pushes"))/$(date +%s).$$"
                printf '\\n200'
                """)
            try FileManager.default.createDirectory(atPath: machine.path("bin/play"), withIntermediateDirectories: true)
            for name in ["claude", "codex"] { try FileManager.default.createSymbolicLink(atPath: machine.path("bin/play/" + name), withDestinationPath: Self.fakes) }
            let git = try run("/usr/bin/git", ["-C", machine.path("work/app"), "init", "-q", "-b", "main"])
            #expect(git.status == 0, "\(git.text)")
        }

        static func recording(_ name: String, of harness: String = "claude") -> URL {
            URL(filePath: #filePath).resolvingSymlinksInPath().appending(path: "../../../../../internal/ai/harness/\(harness)/testdata/\(name).ndjson").standardizedFileURL
        }

        /// What a harness does in the directories called `directory`, from
        /// its next start on; `resumed` when it goes on with a session. One
        /// that is `deaf` hears no message.
        func play(_ transcript: String, in directory: String, by harness: HarnessName = .claude, resumed: Bool = false, deaf: Bool = false) throws {
            let name = "plays/\(directory).\(harness.rawValue)" + (resumed ? "-resumed" : "")
            try machine.write(name, transcript)
            if deaf { try machine.write(name + "-deaf", "") } else { machine.remove(name + "-deaf") }
        }

        private func script(_ name: String, _ body: String) throws {
            try machine.write("bin/" + name, "#!/bin/sh\n" + body + "\n")
            try FileManager.default.setAttributes([.posixPermissions: 0o755], ofItemAtPath: machine.path("bin/" + name))
        }

        /// `old` starts the one of the build before the phone.
        func startServer(old: Bool = false) throws {
            server = Process()
            server.executableURL = URL(filePath: machine.path(old ? "bin/devtools-old" : "bin/devtools"))
            server.arguments = ["server"]
            server.environment = Self.environment
            FileManager.default.createFile(atPath: machine.path("server.log"), contents: nil)
            server.standardError = FileHandle(forWritingAtPath: machine.path("server.log"))
            server.standardInput = FileHandle.nullDevice
            try server.run()
        }
        func stopServer() {
            guard server.processIdentifier > 0, server.isRunning else { return }
            server.terminate()
            for _ in 0..<800 where server.isRunning { usleep(10_000) }
            if server.isRunning { kill(server.processIdentifier, SIGKILL) }
        }

        @discardableResult
        func run(_ program: String, _ arguments: [String]) throws -> (status: Int32, text: String) {
            // Its output has ended when it is asked: it ends too.
            let p = Process(), out = Pipe()
            p.executableURL = URL(filePath: program)
            p.arguments = arguments
            // No GIT_DIR of whoever runs the tests: git works in the
            // directory it is given.
            p.environment = Self.environment
            p.standardOutput = out
            p.standardError = out
            p.standardInput = FileHandle.nullDevice
            try p.run()
            let text = String(decoding: out.fileHandleForReading.readDataToEndOfFile(), as: UTF8.self)
            while p.isRunning { usleep(10_000) }
            return (p.terminationStatus, text)
        }
        /// That of the caller, without what would lead git to its repository
        /// or devtools to its server.
        static let environment = ProcessInfo.processInfo.environment.filter { !$0.key.hasPrefix("GIT_") && !$0.key.hasPrefix("DEVTOOLS_") }
        func devtools(_ arguments: String...) throws -> (status: Int32, text: String) { try run(machine.path("bin/devtools"), arguments) }

        func stop() {
            stopServer()
            machine.stop()
        }

        var logs: String {
            ["server.log", "fake.log", "state/devtools/phone/log", "sshd.log"].map {
                $0 + ":\n" + ((try? String(contentsOfFile: machine.path($0), encoding: .utf8)) ?? "-")
            }.joined(separator: "\n")
        }
    }

    /// devtools in a terminal, as the user sees it.
    final class TerminalCommand: @unchecked Sendable {
        private let process = Process(), input = Pipe()
        private let lock = NSLock()
        private var seen = Data()

        /// `size` is "<cols> <rows>".
        init(_ real: RealMachine, _ arguments: [String], size: String = "80 24", program: String = "devtools", in directory: String? = nil) throws {
            let out = Pipe()
            process.executableURL = URL(filePath: "/usr/bin/python3")
            process.arguments = ["-B", URL(filePath: #filePath).deletingLastPathComponent().appending(path: "Fixtures/terminal.py").path(percentEncoded: false), real.machine.path("bin/" + program)] + arguments
            if let directory { process.currentDirectoryURL = URL(filePath: directory) }
            process.environment = RealMachine.environment.merging(["TERMINAL_SIZE": size]) { $1 }
            process.standardInput = input
            process.standardOutput = out
            process.standardError = out
            out.fileHandleForReading.readabilityHandler = { [self] h in
                let d = h.availableData
                if d.isEmpty { h.readabilityHandler = nil }
                lock.withLock { seen.append(d) }
            }
            try process.run()
        }
        static func pair(_ real: RealMachine, _ name: String) throws -> TerminalCommand {
            try TerminalCommand(
                real,
                [
                    "pair", name, "--address", "127.0.0.1", "--port", "\(real.port)", "--program", real.machine.path("bin/devtools"), "--sshd-key",
                    real.machine.path("host_key.pub"),
                ])
        }
        var text: String { lock.withLock { String(decoding: seen, as: UTF8.self) } }
        func type(_ s: String) { input.fileHandleForWriting.write(Data(s.utf8)) }
        var isRunning: Bool { process.isRunning }
        /// nil while it runs: Process raises then.
        var status: Int32? { process.isRunning ? nil : process.terminationStatus }
        func end() { if process.isRunning { process.terminate() } }

        /// The code devtools pair shows.
        func code() async throws -> String {
            _ = await eventually(within: 20) { self.text.contains("\r\ndevtools-pair-1.") || !self.isRunning }
            let line = text.split(whereSeparator: \.isNewline).first { $0.hasPrefix("devtools-pair-1.") }
            return String(try #require(line, "\(text)"))
        }
        /// Answers the question once the words are shown.
        func answer(_ word: String, to words: [String]) async throws {
            let line = words.joined(separator: "   ")
            #expect(await eventually(within: 10) { self.text.contains(line) }, "\(words) are not in \(text)")
            // After the switch that drops what was typed before.
            try await Task.sleep(for: .milliseconds(300))
            type(word + "\n")
        }
    }
#endif
