import CryptoKit
import Foundation

/// The file the app and its extensions share in the app group: what of the
/// pushes has to be remembered, and what the Lock Screen may show. Every
/// change is made under a lock between the processes, since iOS may run two
/// extensions at once.
public struct PushInbox: Sendable {
    let file: URL
    let lock: URL

    /// `directory` is that of the app group.
    public init(directory: URL) {
        file = directory.appending(path: "pushes.json")
        lock = directory.appending(path: "pushes.lock")
    }

    public struct Contents: Codable, Hashable, Sendable {
        /// The events that were shown, the oldest first.
        public var seen: [String] = []
        /// What each machine last said, by its device id.
        public var machines: [String: Waits] = [:]
        /// Shows the question itself, not only the project, on the Lock
        /// Screen (Store's NotificationSettings.showsQuestions).
        public var showsQuestions = false
        public init() {}

        /// The number on the app's icon.
        public var badge: Int { machines.values.reduce(0) { $0 + $1.count } }
    }

    /// The agents of a machine that wait for the user.
    public struct Waits: Codable, Hashable, Sendable {
        public var count: Int
        /// When the machine said so: the widget shows it.
        public var at: Date
        /// The latest of them, for the widget, the newest first; there may
        /// be fewer than `count`.
        public var notes: [Note]
        public init(count: Int, at: Date, notes: [Note] = []) {
            self.count = count
            self.at = at
            self.notes = notes
        }
    }

    public struct Note: Codable, Hashable, Sendable {
        public var project: String
        /// "" for a Claude or Codex without devtools ai.
        public var conversation: String
        /// The question; "" while `showsQuestions` is off.
        public var text: String
        public var since: Date
        /// The pane, for an agent without a conversation.
        public var pane: String?
        public init(project: String, conversation: String, text: String, since: Date, pane: String? = nil) {
            self.project = project
            self.conversation = conversation
            self.text = text
            self.since = since
            self.pane = pane
        }
    }

    static let maxNotes = 8
    /// The kind of the widget that draws it: who changes it has the widget
    /// drawn again.
    public static let widget = "waits"

    /// What is there; empty when nothing was written yet. A file that cannot
    /// be read throws: it is never taken as empty, or an old push could be
    /// shown again.
    public func contents() throws -> Contents { try locked { try read() } }

    /// Opens a push and remembers it, in one step: no two extensions can
    /// show the same one. Throws `PushError`, or what kept the file from
    /// being written, and then remembers nothing.
    public func admit(
        _ push: SealedPush, key: Curve25519.KeyAgreement.PrivateKey, machines: [PairedMachine], now: Date = Date()
    ) throws -> (payload: PushPayload, contents: Contents) {
        try change { c in
            let p = try PushOpener.open(push, key: key, machines: machines, now: now, seen: Set(c.seen))
            c.seen.append(p.event)
            c.seen.removeFirst(max(0, c.seen.count - PushOpener.maxSeen))
            let paired = Set(machines.map(\.id))
            c.machines = c.machines.filter { paired.contains($0.key) }
            c.hear(p)
            return p
        }
    }

    /// What the app saw of a machine itself.
    public func set(_ waits: Waits, of machine: String) throws {
        _ = try change { c in
            var w = waits
            w.notes = Array(w.notes.prefix(Self.maxNotes))
            if !c.showsQuestions { w.notes = w.notes.map(\.untold) }
            c.machines[machine] = w
        }
    }

    public func forget(machine: String) throws {
        _ = try change { $0.machines[machine] = nil }
    }

    /// Takes out everything, also what cannot be read, and the choice to show
    /// questions. The keys have to go with it (`PushVault.erase`), or a push
    /// that was shown already could be shown again.
    public func erase() throws {
        try locked {
            do { try FileManager.default.removeItem(at: file) } catch CocoaError.fileNoSuchFile {}
        }
    }

    /// Off also takes out the questions that are kept already.
    public func setShowsQuestions(_ on: Bool) throws {
        _ = try change { c in
            c.showsQuestions = on
            guard !on else { return }
            c.machines = c.machines.mapValues {
                var w = $0
                w.notes = w.notes.map(\.untold)
                return w
            }
        }
    }

    private func change<T>(_ body: (inout Contents) throws -> T) throws -> (T, Contents) {
        try locked {
            var c = try read()
            let out = try body(&c)
            // Pushes come while the phone is locked, so the file has to be
            // open to the extension then.
            #if os(iOS)
                try JSONEncoder().encode(c).write(to: file, options: [.atomic, .completeFileProtectionUntilFirstUserAuthentication])
            #else
                try JSONEncoder().encode(c).write(to: file, options: .atomic)
            #endif
            return (out, c)
        }
    }

    private func read() throws -> Contents {
        let data: Data
        do {
            data = try Data(contentsOf: file)
        } catch CocoaError.fileReadNoSuchFile {
            return Contents()
        }
        return try JSONDecoder().decode(Contents.self, from: data)
    }

    private func locked<T>(_ body: () throws -> T) throws -> T {
        let fd = open(lock.path(percentEncoded: false), O_CREAT | O_RDWR | O_CLOEXEC, 0o600)
        guard fd >= 0 else { throw POSIXError(.init(rawValue: errno) ?? .EIO) }
        defer { close(fd) }
        while flock(fd, LOCK_EX) != 0 {
            guard errno == EINTR else { throw POSIXError(.init(rawValue: errno) ?? .EIO) }
        }
        return try body()
    }
}

extension PushInbox.Note {
    fileprivate var untold: Self { Self(project: project, conversation: conversation, text: "", since: since, pane: pane) }
}

extension PushInbox.Contents {
    /// Takes over what a push says of its machine. Pushes may arrive out of
    /// order: an older one changes nothing.
    fileprivate mutating func hear(_ p: PushPayload) {
        let at = Date(timeIntervalSince1970: TimeInterval(p.at) / 1000)
        var w = machines[p.device] ?? .init(count: 0, at: .distantPast)
        guard at >= w.at else { return }
        w.at = at
        w.count = max(0, p.waits)
        if p.kind == .question {
            let pane = p.conversation.isEmpty ? p.pane : nil
            w.notes.removeAll { $0.conversation == p.conversation && $0.pane == pane }
            w.notes.insert(
                .init(project: p.project, conversation: p.conversation, text: showsQuestions ? p.question?.text ?? "" : "", since: at, pane: pane), at: 0)
        } else if p.kind != .test {
            // It finished or failed, so it no longer waits.
            let pane = p.conversation.isEmpty ? p.pane : nil
            w.notes.removeAll { $0.conversation == p.conversation && $0.pane == pane }
        }
        w.notes = Array(w.notes.prefix(min(w.count, PushInbox.maxNotes)))
        machines[p.device] = w
    }
}
