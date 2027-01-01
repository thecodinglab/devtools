import Foundation
import Wire

/// Finds the first line that counts in the output of a channel: what comes
/// before it, the greeting of a shell profile, is skipped
/// (docs/mobile-protocol.md, section 2).
struct ReadyScanner {
    /// "devtools-phone-" or "devtools-bridge-".
    let prefix: String
    private var buffer = Data()
    /// The bytes of the lines that were skipped.
    private var skipped = 0

    static let maxBanner = 64 << 10

    init(prefix: String) { self.prefix = prefix }

    /// Adds output. Gives nil while the line is not there, and what follows
    /// it once it is. Throws `phone` for an error line, `appTooOld` for a
    /// version above this app's, `noDevtools` when nothing came within the
    /// bound.
    mutating func add(_ data: Data) throws -> Data? {
        buffer.append(data)
        var start = buffer.startIndex
        while let end = buffer[start...].firstIndex(of: 0x0A) {
            let line = String(decoding: buffer[start..<end], as: UTF8.self)
            start = buffer.index(after: end)
            if line.hasPrefix(prefix + "ready ") {
                guard let version = Int(line.dropFirst(prefix.count + 6)) else { throw LinkError.malformed("a ready line without a version") }
                guard version <= phoneVersion else { throw LinkError.appTooOld }
                return Data(buffer[start...])
            }
            if line.hasPrefix(prefix + "error ") {
                let words = line.dropFirst(prefix.count + 6).split(separator: " ", maxSplits: 1, omittingEmptySubsequences: false)
                throw LinkError.phone(code: String(words[0]), text: words.count > 1 ? String(words[1]) : "")
            }
        }
        skipped += start - buffer.startIndex
        buffer = Data(buffer[start...])
        guard skipped + buffer.count <= Self.maxBanner else { throw LinkError.noDevtools }
        return nil
    }
}

/// A channel of `devtools phone` that said it is ready. After that both
/// sides speak in framed messages.
actor PhoneChannel {
    nonisolated let exec: ExecChannel
    private var frames = FrameDecoder()

    /// How long the ready line may take.
    static let patience: Duration = .seconds(15)

    /// Starts `words` on the machine and waits for the ready line, and for
    /// that of the bridge after it with `bridge`. Throws `phone` with the
    /// error line, `noDevtools` when the command ended without either line,
    /// `notSent` when the connection ended, and `notReachable` when nothing
    /// came in time.
    static func open(_ words: String, on connection: SSHConnection, bridge: Bool = false) async throws -> PhoneChannel {
        let exec = try await connection.exec(words)
        let late = OneShot<Void>()
        let timer = after(patience) {
            late.resolve(.success(()))
            exec.close()
        }
        defer { timer.cancel() }
        do {
            var rest = Data()
            for prefix in ["devtools-phone-"] + (bridge ? ["devtools-bridge-"] : []) {
                var scanner = ReadyScanner(prefix: prefix)
                var found = try scanner.add(rest)
                while found == nil {
                    guard let data = await exec.read() else {
                        if late.isResolved { throw LinkError.notReachable }
                        // Told apart from a connection that ended: only a
                        // command that ended has a status.
                        throw await exec.exitStatus() == nil ? LinkError.notSent : .noDevtools
                    }
                    found = try scanner.add(data)
                }
                rest = found!
            }
            return PhoneChannel(exec, rest)
        } catch {
            exec.close()
            throw error
        }
    }

    private init(_ exec: ExecChannel, _ rest: Data) {
        self.exec = exec
        frames.append(rest)
    }

    /// The next message, nil at the end. Throws `malformed`. For one task.
    func next() async throws -> Envelope? {
        while true {
            if let e = try frames.next() { return e }
            guard let data = await exec.read() else { return nil }
            frames.append(data)
        }
    }

    /// The `count` bytes after the last message, nil when they do not all
    /// come.
    func bytes(_ count: Int) async -> Data? {
        var out = frames.rest()
        while out.count < count {
            guard let data = await exec.read() else { return nil }
            out.append(data)
        }
        return out.count == count ? out : nil
    }

    nonisolated func close() { exec.close() }
}
