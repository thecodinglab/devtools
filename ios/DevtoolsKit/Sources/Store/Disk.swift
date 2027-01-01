import Foundation

/// The files of the cache and the outbox. They hold transcripts, so each is
/// written with complete protection, which has iOS encrypt it while the
/// phone is locked, and none goes into a backup (docs/mobile-plan.md,
/// section 3).
///
///     <directory>/settings.json
///     <directory>/starts/<conversation>
///     <directory>/machines/<machine>/known.json
///     <directory>/machines/<machine>/conversations/<conversation>.json
///     <directory>/machines/<machine>/outbox/<conversation>.json
///     <directory>/machines/<machine>/photos/<photo>
///
/// Writes happen on a queue of their own, in the order they were asked for.
/// A write that fails is not reported: the cache is then older, and an
/// unsent message lives as long as the app does. What has to be on the disk
/// before something else may happen is written with `keep`, which says.
final class Disk: Sendable {
    let root: URL
    private let queue: DispatchQueue

    init(_ root: URL) {
        self.root = root
        queue = DispatchQueue(label: "devtools.store.disk", qos: .utility)
        let root = root
        queue.async { Self.makeRoot(root) }
    }

    private static func makeRoot(_ root: URL) {
        makeDirectory(root)
        var url = root
        var values = URLResourceValues()
        values.isExcludedFromBackup = true
        try? url.setResourceValues(values)
    }

    private init(root: URL, queue: DispatchQueue) {
        self.root = root
        self.queue = queue
    }

    /// The files under a directory of this one, on the same queue.
    func at(_ path: String...) -> Disk {
        Disk(root: path.reduce(root) { $0.appending(path: $1, directoryHint: .isDirectory) }, queue: queue)
    }

    /// Whether a name from a machine may name a file here: the ids of
    /// conversations and machines are hexadecimal digits and "-".
    static func isID(_ name: String) -> Bool {
        (1...64).contains(name.utf8.count) && name.utf8.allSatisfy { (0x30...0x39).contains($0) || (0x61...0x66).contains($0) || $0 == 0x2D }
    }

    func write(_ value: some Encodable & Sendable, to name: String) {
        let url = root.appending(path: name)
        queue.async {
            guard let data = try? JSONEncoder().encode(value) else { return }
            Self.write(data, to: url)
        }
    }

    func write(_ data: Data, to name: String) {
        let url = root.appending(path: name)
        queue.async { Self.write(data, to: url) }
    }

    /// Writes after everything asked for before, and says whether it is on
    /// the disk now.
    func keep(_ data: Data, to name: String) async -> Bool {
        let url = root.appending(path: name)
        return await withCheckedContinuation { c in queue.async { c.resume(returning: Self.write(data, to: url)) } }
    }

    func remove(_ name: String) {
        let url = root.appending(path: name)
        queue.async { try? FileManager.default.removeItem(at: url) }
    }

    /// Removes the directory and all in it.
    func removeAll() {
        let root = root
        queue.async { try? FileManager.default.removeItem(at: root) }
    }

    /// Leaves an empty directory. Throws when something is still in it.
    func erase() async throws {
        let root = root
        try await withCheckedThrowingContinuation { (c: CheckedContinuation<Void, any Error>) in
            queue.async {
                c.resume(with: Result {
                    if FileManager.default.fileExists(atPath: root.path(percentEncoded: false)) { try FileManager.default.removeItem(at: root) }
                    Self.makeRoot(root)
                })
            }
        }
    }

    /// Moves the directory, unless the other one exists.
    func move(to other: Disk) {
        let root = root
        queue.async {
            Self.makeDirectory(other.root.deletingLastPathComponent())
            try? FileManager.default.moveItem(at: root, to: other.root)
        }
    }

    /// Reads what every write before has left. nil when there is none, or
    /// one of another version of the app that does not read.
    func read<T: Decodable>(_ type: T.Type, _ name: String) -> T? {
        data(name).flatMap { try? JSONDecoder().decode(type, from: $0) }
    }

    func data(_ name: String) -> Data? {
        let url = root.appending(path: name)
        return queue.sync { try? Data(contentsOf: url) }
    }

    /// The names of the files here, the newest first.
    func names() -> [String] {
        let root = root
        return queue.sync {
            let urls = (try? FileManager.default.contentsOfDirectory(at: root, includingPropertiesForKeys: [.contentModificationDateKey])) ?? []
            func date(_ u: URL) -> Date { (try? u.resourceValues(forKeys: [.contentModificationDateKey]))?.contentModificationDate ?? .distantPast }
            return urls.map { ($0.lastPathComponent, date($0)) }.sorted { $0.1 > $1.1 }.map(\.0)
        }
    }

    /// Returns once everything asked for before is on the disk.
    func settled() async {
        await withCheckedContinuation { c in queue.async { c.resume() } }
    }

    @discardableResult
    private static func write(_ data: Data, to url: URL) -> Bool {
        makeDirectory(url.deletingLastPathComponent())
        return (try? data.write(to: url, options: [.atomic, .completeFileProtection])) != nil
    }

    private static func makeDirectory(_ url: URL) {
        try? FileManager.default.createDirectory(at: url, withIntermediateDirectories: true, attributes: [.protectionKey: FileProtectionType.complete])
    }
}
