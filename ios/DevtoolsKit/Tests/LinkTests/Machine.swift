#if os(macOS)
    import CryptoKit
    import Darwin
    import Foundation
    import Testing

    @testable import Link
    @testable import Wire

    let conversation = "3f0c2a7e-5b1d-4c8a-9e6f-0a1b2c3d4e5f"

    /// A machine for the tests: a private sshd on 127.0.0.1, run by this
    /// user with keys and files of its own, and behind the key of the phone
    /// a stand-in for `devtools phone` (Fixtures/fakephone.py). It reads and
    /// writes nothing outside its directory. `stop` ends it.
    final class Machine: @unchecked Sendable {
        let directory: URL
        let port: Int
        let device = "00112233445566778899aabbccddeeff"
        let hostKey: Curve25519.Signing.PrivateKey
        let key = P256.Signing.PrivateKey()
        private var sshd = Process()

        init() throws {
            directory = URL(filePath: "/private/tmp").appending(path: "dtlink-" + UUID().uuidString.prefix(8))
            try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
            port = try Self.freePort()
            hostKey = try Self.makeHostKey(directory.appending(path: "host_key"))
            try write("host", hostKey.publicKey.rawRepresentation.hex)
            try write("line", line)
            try write("device", device)
            try allow(key)
            try write(
                "sshd_config",
                """
                Port \(port)
                ListenAddress 127.0.0.1
                HostKey \(path("host_key"))
                AuthorizedKeysFile \(path("authorized_keys"))
                PidFile none
                StrictModes no
                UsePAM no
                PasswordAuthentication no
                KbdInteractiveAuthentication no
                PerSourcePenalties no
                LogLevel VERBOSE
                """)
            try start()
        }

        func path(_ name: String) -> String { directory.appending(path: name).path(percentEncoded: false) }
        func write(_ name: String, _ text: String) throws { try text.write(toFile: path(name), atomically: true, encoding: .utf8) }
        func remove(_ name: String) { try? FileManager.default.removeItem(atPath: path(name)) }

        /// What the stand-in did, line by line.
        var done: [String] {
            ((try? String(contentsOfFile: path("done"), encoding: .utf8)) ?? "").split(separator: "\n").map(String.init)
        }
        func done(_ first: String) -> [String] { done.filter { $0 == first || $0.hasPrefix(first + " ") } }

        var log: String { (try? String(contentsOfFile: path("sshd.log"), encoding: .utf8)) ?? "" }

        private static let script = URL(filePath: #filePath).deletingLastPathComponent().appending(path: "Fixtures/fakephone.py")
            .path(percentEncoded: false)

        private func forced(_ words: String) -> String {
            #"restrict,command="/usr/bin/env -i PATH=/usr/bin:/bin SSH_ORIGINAL_COMMAND=\"$SSH_ORIGINAL_COMMAND\" /usr/bin/python3 -B \#(Self.script) \#(directory.path(percentEncoded: false)) \#(words)""#
        }
        private var line: String { forced(device) }

        func allow(_ key: P256.Signing.PrivateKey) throws {
            try write("authorized_keys", line + " " + key.publicKey.openSSH + " devtools:iphone\n")
        }
        func allowNobody() throws { try write("authorized_keys", "") }

        /// Writes the throwaway line of a pairing and gives its code.
        func pairingCode(expires: Date = Date().addingTimeInterval(300), hostKey other: Data? = nil) throws -> (text: String, code: PairingCode) {
            let id = Data((0..<16).map { _ in UInt8.random(in: 0...255) }), throwaway = Curve25519.Signing.PrivateKey()
            var blob = Data()
            for part in [Data("ssh-ed25519".utf8), throwaway.publicKey.rawRepresentation] {
                withUnsafeBytes(of: UInt32(part.count).bigEndian) { blob.append(contentsOf: $0) }
                blob.append(part)
            }
            try write("authorized_keys", forced("--pairing " + id.hex) + " ssh-ed25519 " + blob.base64EncodedString() + " devtools-pair\n")
            try write("throwaway", throwaway.publicKey.rawRepresentation.hex)

            var b = Data([1]) + id
            withUnsafeBytes(of: UInt32(expires.timeIntervalSince1970).bigEndian) { b.append(contentsOf: $0) }
            b += (other ?? hostKey.publicKey.rawRepresentation) + throwaway.rawRepresentation
            withUnsafeBytes(of: UInt16(port).bigEndian) { b.append(contentsOf: $0) }
            for s in [NSUserName(), "atlas"] { b += Data([UInt8(s.utf8.count)]) + Data(s.utf8) }
            b += Data([1, 9]) + Data("127.0.0.1".utf8)
            b += Data(SHA256.hash(data: b)).prefix(4)
            let text = "devtools-pair-1." + b.base64URL
            return (text, try PairingCode(text))
        }

        var paired: PairedMachine {
            PairedMachine(
                id: device, name: "atlas", user: NSUserName(), port: port, addresses: ["127.0.0.1"], hostKey: hostKey.publicKey.rawRepresentation,
                signKey: Data(0..<32))
        }

        func start() throws {
            sshd = Process()
            sshd.executableURL = URL(filePath: "/usr/sbin/sshd")
            sshd.arguments = ["-D", "-f", path("sshd_config"), "-E", path("sshd.log")]
            sshd.environment = ["PATH": "/usr/bin:/bin"]
            try sshd.run()
            for _ in 0..<200 {
                if Self.connects(port) { return }
                usleep(20_000)
            }
            Issue.record("sshd does not listen: \(log)")
        }

        /// Ends sshd and every connection, as a machine that is switched off.
        func halt() {
            // The processes of the connections are children of the daemon.
            let ps = Process(), out = Pipe()
            ps.executableURL = URL(filePath: "/bin/ps")
            ps.arguments = ["-axo", "pid=,ppid="]
            ps.standardOutput = out
            try? ps.run()
            let table = String(decoding: out.fileHandleForReading.readDataToEndOfFile(), as: UTF8.self).split(separator: "\n").map {
                $0.split(separator: " ").compactMap { Int32($0) }
            }
            var family: [Int32] = [sshd.processIdentifier]
            for _ in 0..<4 { family += table.filter { $0.count == 2 && family.contains($0[1]) && !family.contains($0[0]) }.map { $0[0] } }
            for pid in family where pid > 1 { kill(pid, SIGKILL) }
            for _ in 0..<200 where sshd.isRunning { usleep(10_000) }
        }

        func stop() {
            halt()
            // What was started behind it, and waits or was cut off from it:
            // every such process names the directory.
            for _ in 0..<50 {
                let pkill = Process()
                pkill.executableURL = URL(filePath: "/usr/bin/pkill")
                pkill.arguments = ["-9", "-f", directory.lastPathComponent + "[ /]"]
                guard (try? pkill.run()) != nil else { break }
                while pkill.isRunning { usleep(2_000) }
                if pkill.terminationStatus != 0 { break }
                usleep(50_000)
            }
            try? FileManager.default.removeItem(at: directory)
        }

        private static func makeHostKey(_ file: URL) throws -> Curve25519.Signing.PrivateKey {
            let keygen = Process()
            keygen.executableURL = URL(filePath: "/usr/bin/ssh-keygen")
            keygen.arguments = ["-q", "-t", "ed25519", "-N", "", "-C", "", "-f", file.path(percentEncoded: false)]
            try keygen.run()
            for _ in 0..<500 where keygen.isRunning { usleep(10_000) }
            // The private key of OpenSSH's format ends in seed, public key,
            // comment and padding; the seed is found by its public half.
            let text = try String(contentsOf: file, encoding: .utf8).split(separator: "\n").dropFirst().dropLast().joined()
            let blob = try #require(Data(base64Encoded: text))
            let line = try String(contentsOf: URL(filePath: file.path(percentEncoded: false) + ".pub"), encoding: .utf8)
            let publicKey = try #require(Data(base64Encoded: String(line.split(separator: " ")[1]))).suffix(32)
            let at = try #require(blob.range(of: publicKey, options: .backwards))
            return try Curve25519.Signing.PrivateKey(rawRepresentation: blob[(at.lowerBound - 32)..<at.lowerBound])
        }

        static func freePort() throws -> Int {
            let fd = socket(AF_INET, SOCK_STREAM, 0)
            defer { close(fd) }
            var a = address(0)
            var n = socklen_t(MemoryLayout<sockaddr_in>.size)
            let ok = withUnsafeMutablePointer(to: &a) {
                $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { bind(fd, $0, n) == 0 && getsockname(fd, $0, &n) == 0 }
            }
            guard ok else { throw POSIXError(.EADDRINUSE) }
            return Int(UInt16(bigEndian: a.sin_port))
        }

        private static func address(_ port: Int) -> sockaddr_in {
            var a = sockaddr_in()
            a.sin_family = sa_family_t(AF_INET)
            a.sin_port = UInt16(port).bigEndian
            a.sin_addr.s_addr = inet_addr("127.0.0.1")
            return a
        }

        /// Calls `body` with the address of a port on 127.0.0.1.
        static func at(_ port: Int, _ body: (UnsafePointer<sockaddr>, socklen_t) -> Int32) -> Int32 {
            var a = address(port)
            return withUnsafePointer(to: &a) {
                $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { body($0, socklen_t(MemoryLayout<sockaddr_in>.size)) }
            }
        }

        private static func connects(_ port: Int) -> Bool {
            let fd = socket(AF_INET, SOCK_STREAM, 0)
            defer { close(fd) }
            var a = address(port)
            return withUnsafePointer(to: &a) {
                $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { connect(fd, $0, socklen_t(MemoryLayout<sockaddr_in>.size)) == 0 }
            }
        }
    }

    extension P256.Signing.PublicKey {
        var openSSH: String {
            var blob = Data()
            for part in [Data("ecdsa-sha2-nistp256".utf8), Data("nistp256".utf8), x963Representation] {
                withUnsafeBytes(of: UInt32(part.count).bigEndian) { blob.append(contentsOf: $0) }
                blob.append(part)
            }
            return "ecdsa-sha2-nistp256 " + blob.base64EncodedString()
        }
    }

    /// The key of a phone in the tests, which can be locked.
    final class TestKeys: KeyProvider {
        let key: P256.Signing.PrivateKey
        let locked: OneShotFlag = OneShotFlag()
        init(_ key: P256.Signing.PrivateKey) { self.key = key }
        func loginKey() async throws -> LoginKey {
            if locked.isSet { throw LinkError.locked }
            return .p256(key)
        }
    }

    final class OneShotFlag: Sendable {
        private let shot = OneShot<Void>()
        func set() { shot.resolve(.success(())) }
        var isSet: Bool { shot.isResolved }
    }

    /// Runs `body` with a machine and a link to it that is started, and ends
    /// both.
    func withLink(
        _ prepare: (Machine) throws -> Void = { _ in }, _ body: (Machine, SSHLink) async throws -> Void
    ) async throws {
        let machine = try Machine()
        defer { machine.stop() }
        try prepare(machine)
        let link = SSHLink(machine.paired, keys: TestKeys(machine.key))
        await link.start()
        do {
            try await body(machine, link)
        } catch {
            await link.stop()
            Issue.record("\(error)\n\(machine.done.joined(separator: "\n"))\n\(machine.log)")
            return
        }
        await link.stop()
    }

    /// The first value for which `find` gives something, within `seconds`.
    func first<T: Sendable, U: Sendable>(
        of stream: AsyncStream<T>, within seconds: Double = 10, _ find: @escaping @Sendable (T) -> U?
    ) async throws -> U {
        try await withThrowingTaskGroup(of: U?.self) { group in
            group.addTask {
                for await v in stream { if let u = find(v) { return u } }
                return nil
            }
            group.addTask {
                try await Task.sleep(for: .seconds(seconds))
                return nil
            }
            defer { group.cancelAll() }
            guard let u = try await group.next() ?? nil else { throw NotSeen() }
            return u
        }
    }
    struct NotSeen: Error {}

    extension SSHLink {
        /// Waits until the link is online, with the server unless told
        /// otherwise.
        @discardableResult
        func online(server: Bool = true, within: Double = 10) async throws -> InfoReply {
            try await first(of: statuses(), within: within) {
                if case .online(let info, let s) = $0, !server || s != nil { info } else { nil }
            }
        }
        func stopped(within: Double = 10) async throws -> LinkError {
            try await first(of: statuses(), within: within) { if case .stopped(let e) = $0 { e } else { nil } }
        }
        func offline(within: Double = 10) async throws -> LinkError {
            try await first(of: statuses(), within: within) { if case .offline(let e, _) = $0 { e } else { nil } }
        }
    }

    /// The error `body` throws, as LinkError.
    func linkError<T>(_ body: () async throws -> T) async -> LinkError? {
        do {
            _ = try await body()
            return nil
        } catch {
            return error as? LinkError
        }
    }

    /// Waits until `what` holds.
    func eventually(within seconds: Double = 5, _ what: () async -> Bool) async -> Bool {
        let end = ContinuousClock.now + .seconds(seconds)
        while ContinuousClock.now < end {
            if await what() { return true }
            try? await Task.sleep(for: .milliseconds(20))
        }
        return await what()
    }
#endif
