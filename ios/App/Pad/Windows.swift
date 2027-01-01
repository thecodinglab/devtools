import Store
import SwiftUI
import UIKit

/// The windows of the app: which one something from outside goes to, how
/// another one is opened, and where each was when the app ended.
@MainActor
final class Windows {
    static let shared = Windows()
    /// Whether this device shows more than one.
    static var several: Bool { UIApplication.shared.supportsMultipleScenes }

    fileprivate struct Entry {
        weak var scene: UIWindowScene?
        weak var nav: Navigator?
        var id: String
        /// Counts up with each time a window is used.
        var used = 0
    }
    private var all: [Entry] = []
    private var uses = 0
    private var places = Places()
    /// Where the windows that are being opened start.
    private var asked: [Route] = []

    private init() {
        NotificationCenter.default.addObserver(forName: UIWindow.didBecomeKeyNotification, object: nil, queue: .main) { [weak self] n in
            let window = n.object as? UIWindow
            MainActor.assumeIsolated {
                guard let self, let scene = window?.windowScene, let i = self.all.firstIndex(where: { $0.scene === scene }) else { return }
                self.uses += 1
                self.all[i].used = self.uses
            }
        }
    }

    /// Whose window has the keys.
    var front: Navigator? { all.filter { $0.isSeen }.max { $0.used < $1.used }?.nav }

    /// Find of the menu bar, which UIKit asks for and not SwiftUI.
    weak var app: AppModel?
    private var finds: Front? {
        guard let app, let nav = front else { return nil }
        let f = Front(app: app, nav: nav)
        return f.isFree ? f : nil
    }
    var canFind: Bool { finds != nil }
    func find() { finds?.find() }

    /// A window is there, before it shows anything of the user's.
    func came(_ scene: UIWindowScene, _ nav: Navigator, _ app: AppModel) {
        all.removeAll { $0.scene == nil || $0.nav == nil }
        guard !all.contains(where: { $0.scene === scene }) else { return }
        self.app = app
        uses += 1
        let id = scene.session.persistentIdentifier
        all.append(Entry(scene: scene, nav: nav, id: id, used: uses))
        if let p = places[id] { nav.place = p } else if !asked.isEmpty { nav.show(asked.removeFirst()) }
        follow(app)
    }

    func moved(_ nav: Navigator) {
        guard let e = all.first(where: { $0.nav === nav }) else { return }
        places[e.id] = nav.place
    }

    /// Every window is as a new one, and where they were is forgotten.
    func erase() {
        places.erase()
        asked = []
        for nav in all.compactMap(\.nav) { nav.erase() }
    }

    /// Opens another window, at `route` or where a new one starts.
    func open(_ route: Route?) {
        guard Self.several else { return }
        if let route { asked.append(route) }
        UIApplication.shared.activateSceneSession(for: UISceneSessionActivationRequest(role: .windowApplication)) { [weak self] _ in
            Task { @MainActor in if route != nil { _ = self?.asked.popLast() } }
        }
    }

    /// Goes where a notification or a widget leads: to the window that shows
    /// it already, else to the one used last.
    func follow(_ app: AppModel) {
        guard let r = app.wanted else { return }
        let there = all.filter { $0.scene != nil && $0.nav != nil }
        guard let to = there.first(where: { $0.nav?.here == r }) ?? there.max(by: { ($0.isSeen ? 1 : 0, $0.used) < ($1.isSeen ? 1 : 0, $1.used) }), let nav = to.nav, let scene = to.scene else { return }
        app.wanted = nil
        if nav.here != r { nav.show(r) } else { nav.sheet = nil }
        if scene.activationState == .background { UIApplication.shared.activateSceneSession(for: UISceneSessionActivationRequest(session: scene.session)) }
    }
}

@MainActor
extension Windows.Entry {
    var isSeen: Bool { [.foregroundActive, .foregroundInactive].contains(scene?.activationState) }
}

/// Where each window was, by the id iOS keeps for it. They name worktrees
/// and conversations, so the file is protected like the cache, and iOS' own
/// state of the windows holds none of it.
@MainActor
struct Places {
    private var known: [String: Place]?
    private static let queue = DispatchQueue(label: "devtools.places", qos: .utility)

    private static var file: URL? {
        #if DEBUG
            // The demo keeps its places only for the check that wants them.
            if DemoStage.isAsked { return UserDefaults.standard.bool(forKey: "places") ? .applicationSupportDirectory.appending(path: "demo/windows.json") : nil }
        #endif
        return .applicationSupportDirectory.appending(path: "devtools/windows.json")
    }

    subscript(id: String) -> Place? {
        mutating get {
            load()
            return known?[id]
        }
        set {
            load()
            guard known != nil, known?[id] != newValue, let file = Self.file else { return }
            known?[id] = newValue
            let there = Set(UIApplication.shared.openSessions.map(\.persistentIdentifier))
            known = known?.filter { there.contains($0.key) || $0.key == id }
            guard let data = try? JSONEncoder().encode(known) else { return }
            Self.queue.async {
                try? FileManager.default.createDirectory(at: file.deletingLastPathComponent(), withIntermediateDirectories: true)
                try? data.write(to: file, options: [.atomic, .completeFileProtection])
            }
        }
    }

    mutating func erase() {
        known = [:]
        guard let file = Self.file else { return }
        // After what is still to be written.
        Self.queue.sync { try? FileManager.default.removeItem(at: file) }
    }

    /// Stays nil while the file is there and cannot be read, on a device that
    /// is locked, so that it is not written over.
    private mutating func load() {
        guard known == nil, let file = Self.file else { return }
        guard FileManager.default.fileExists(atPath: file.path) else { known = [:]; return }
        guard let data = try? Data(contentsOf: file) else { return }
        known = (try? JSONDecoder().decode([String: Place].self, from: data)) ?? [:]
    }
}
