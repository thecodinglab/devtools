import Link
import LocalAuthentication
import Observation
import SwiftUI
import UIKit

/// How this device knows its user: some iPads have Touch ID.
@MainActor
enum Biometry {
    static let kind: LABiometryType = {
        let c = LAContext()
        // Only after this does the context know.
        _ = c.canEvaluatePolicy(.deviceOwnerAuthenticationWithBiometrics, error: nil)
        return c.biometryType
    }()
    static var name: String { kind == .touchID ? "Touch ID" : kind == .opticID ? "Optic ID" : "Face ID" }
    /// What is held against it.
    static var part: String { kind == .touchID ? "finger" : kind == .opticID ? "eyes" : "face" }
}

/// The lock of the app (docs/mobile-plan.md, section 3). It closes as soon as
/// the app leaves the screen and opens with Face ID, never with the passcode.
/// What it guards is the ssh key: while it is closed no login can succeed,
/// whatever the screens do.
///
/// The lock screen is a window of its own above everything, so that no sheet,
/// menu or alert is ever over it. The same window covers the picture iOS
/// takes for the app switcher.
@MainActor
@Observable
final class AppLock {
    enum State: Hashable {
        case locked, asking, open
    }

    private(set) var state: State = .locked
    /// Why the last Face ID did not open the app; nil after a cancel.
    private(set) var problem: UnlockError?
    /// Set once the content was allowed to be drawn at all.
    private(set) var opened = false

    /// nil in the demo, which has no key and nothing to guard.
    @ObservationIgnored private let keys: DeviceKeys?
    /// Whether there is anything to lock: a phone that was never paired has
    /// no machines and shows how to pair one.
    @ObservationIgnored private let guarded: () -> Bool
    @ObservationIgnored var onOpen: () async -> Void = {}
    @ObservationIgnored var onClose: () async -> Void = {}
    /// Erases all that is kept on this device, and the keys. Throws when some
    /// of it may still be there; the lost key is then still in its place.
    @ObservationIgnored var onErase: () async throws -> Void = {}
    /// It is at work.
    private(set) var erasing = false
    /// Why it did not come to its end, "" when nothing went wrong.
    private(set) var notErased = ""

    @ObservationIgnored private var covers: [ObjectIdentifier: Cover] = [:]
    /// A question of the system, asked by the app itself, is up: it takes the
    /// windows on the screen off the active state without leaving them.
    @ObservationIgnored private var asking = 0

    init(keys: DeviceKeys?, guarded: @escaping () -> Bool) {
        self.keys = keys
        self.guarded = guarded
        let n = NotificationCenter.default
        n.addObserver(forName: UIScene.willDeactivateNotification, object: nil, queue: .main) { [weak self] note in
            let scene = note.object as? UIWindowScene
            MainActor.assumeIsolated { self?.left(scene) }
        }
        // Before iOS takes the picture for the app switcher.
        n.addObserver(forName: UIScene.didEnterBackgroundNotification, object: nil, queue: .main) { [weak self] note in
            let scene = note.object as? UIWindowScene
            MainActor.assumeIsolated { self?.went(scene) }
        }
        n.addObserver(forName: UIScene.didActivateNotification, object: nil, queue: .main) { [weak self] note in
            let scene = note.object as? UIWindowScene
            MainActor.assumeIsolated { self?.came(scene) }
        }
        n.addObserver(forName: UIApplication.didEnterBackgroundNotification, object: nil, queue: .main) { [weak self] _ in
            MainActor.assumeIsolated { self?.close() }
        }
    }

    /// Each window of the app comes here once, before it shows anything.
    func attach(_ scene: UIWindowScene) {
        let id = ObjectIdentifier(scene)
        covers = covers.filter { $0.value.scene != nil }
        guard covers[id] == nil else { return }
        covers[id] = Cover(scene, self)
        // iOS also makes a window only to take its picture.
        covers[id]?.away = [.background, .unattached].contains(scene.activationState)
        drawCovers()
        if scene.activationState == .foregroundActive { came(scene) }
    }

    /// Something is over the window: the app switcher, another app, a
    /// question of the system. One of the app's own ends in a moment, and
    /// `asked` looks then who has not come back.
    private func left(_ scene: UIWindowScene?) { if asking == 0 { went(scene) } }

    /// The window is off the screen, or on its way: it covers itself,
    /// whatever another one is doing.
    private func went(_ scene: UIWindowScene?) {
        guard let scene else { return }
        covers[ObjectIdentifier(scene)]?.away = true
        drawCovers()
    }

    private func came(_ scene: UIWindowScene?) {
        if let scene { covers[ObjectIdentifier(scene)]?.away = false }
        drawCovers()
        if state == .locked, problem == nil { Task { await open() } }
    }

    /// Also after the first machine was paired: from then on there is
    /// something to cover.
    func drawCovers() {
        for c in covers.values { c.show(state != .open || c.away && guarded()) }
    }

    /// Asks for Face ID, unless there is nothing to guard.
    func open() async {
        guard state == .locked, !erasing else { return }
        guard keys != nil, guarded() else {
            await opened(ask: false)
            return
        }
        await opened(ask: true)
    }

    private func opened(ask: Bool) async {
        state = .asking
        problem = nil
        if ask, let keys {
            do {
                // A new key would open for any face what another one guarded.
                guard try keys.hasKey() else { throw UnlockError.keyLost }
                try await keys.unlock(reason: "Open your machines")
            } catch {
                state = .locked
                let e = error as? UnlockError ?? .system(error.localizedDescription)
                problem = e == .cancelled ? .cancelled : e
                return
            }
            // The app may have left the screen meanwhile; `close` then has
            // thrown the approval away.
            guard state == .asking, keys.isUnlocked else {
                state = .locked
                return
            }
        }
        opened = true
        state = .open
        drawCovers()
        await onOpen()
    }

    func close() {
        // Whoever comes back is asked again: he may have been in Settings.
        if !erasing { problem = nil }
        guard state != .locked || opened else { return }
        state = .locked
        for c in covers.values { c.scene?.windows.forEach { $0.endEditing(true) } }
        drawCovers()
        keys?.lock()
        // iOS gives a few seconds to write the cache and close the
        // connections.
        let app = UIApplication.shared
        let time = Background()
        time.task = app.beginBackgroundTask { time.end() }
        Task {
            await onClose()
            time.end()
        }
    }

    /// Face ID once more, before a merge, before a worktree is removed and
    /// before typing into a shell. False when it did not come, or when the
    /// app was left meanwhile.
    func confirm(_ reason: String) async -> Bool {
        guard let keys else { return true }
        return await asked { (try? await keys.confirm(reason: reason)) != nil } && state == .open
    }

    /// The approval a pairing signs with, when there is none yet. With
    /// `renewing` a lost key is replaced where nothing was paired with it:
    /// only for a pairing that has yet to tell the machine the key.
    func prepare(renewing: Bool = false) async throws {
        guard let keys, !keys.isUnlocked else { return }
        let reason = "Make the key of this \(thisDevice)"
        do {
            try await asked { try await keys.unlock(reason: reason) }
        } catch UnlockError.keyLost where renewing && !guarded() {
            try await onErase()
            try await asked { try await keys.unlock(reason: reason) }
        }
    }

    /// Whether a face has shown who is here since the app was opened. One
    /// that never paired is open without.
    var isProven: Bool { keys?.isUnlocked ?? true }

    /// For a question of the system that the app brings up, and for nothing
    /// else: the windows on the screen are not covered for it. One that is
    /// left all the same is.
    func asked<T>(_ body: () async throws -> T) async rethrows -> T {
        asking += 1
        defer {
            asking -= 1
            // The windows are active again a moment later.
            Task { try? await Task.sleep(for: .milliseconds(500)); look() }
        }
        return try await body()
    }

    private func look() {
        guard asking == 0 else { return }
        for c in covers.values where c.scene?.activationState != .foregroundActive { c.away = true }
        drawCovers()
    }

    /// The key is gone, and with it the proof that the next face is the one
    /// everything here was kept for: nothing of it stays. The user has said
    /// so. Then every machine has to be paired again.
    func startOver() async {
        guard state == .locked, problem == .keyLost, !erasing else { return }
        erasing = true
        notErased = ""
        do {
            try await onErase()
            problem = nil
        } catch { notErased = (error as? UnlockError)?.words ?? error.localizedDescription }
        erasing = false
        if notErased.isEmpty { await open() }
    }

    #if DEBUG
        /// Shows the lock screen of the demo.
        func demoLocked() { state = .locked; problem = .cancelled; opened = true; drawCovers() }
    #endif

    /// The time iOS gives after the app left the screen. It is given back
    /// once, by whichever comes first: the work's end, or iOS's.
    @MainActor private final class Background {
        var task = UIBackgroundTaskIdentifier.invalid
        func end() {
            guard task != .invalid else { return }
            UIApplication.shared.endBackgroundTask(task)
            task = .invalid
        }
    }

    @MainActor private final class Cover {
        weak var scene: UIWindowScene?
        var away = false
        private let window: UIWindow

        init(_ scene: UIWindowScene, _ lock: AppLock) {
            self.scene = scene
            window = UIWindow(windowScene: scene)
            window.windowLevel = UIWindow.Level(rawValue: UIWindow.Level.alert.rawValue + 1)
            let host = UIHostingController(rootView: LockScreen(lock: lock))
            host.view.accessibilityViewIsModal = true
            window.rootViewController = host
            window.tintColor = nil
        }

        func show(_ on: Bool) {
            guard on == window.isHidden else { return }
            window.isHidden = !on
            guard let scene else { return }
            // What lies below is neither read out nor reached by a keyboard.
            for w in scene.windows where w !== window { w.accessibilityElementsHidden = on }
            if on { window.makeKey() } else { scene.windows.first { $0 !== window && !$0.isHidden }?.makeKey() }
        }
    }
}

/// All that is seen of the app while it is locked.
struct LockScreen: View {
    var lock: AppLock
    @State private var sure = false

    var body: some View {
        VStack(alignment: .leading, spacing: 0) {
            Spacer(minLength: 0)
            VStack(alignment: .leading, spacing: 10) {
                Text(title).headline(30).accessibilityAddTraits(.isHeader)
                Text(words).font(.body).foregroundStyle(Color.muted)
                if !lock.notErased.isEmpty { Text(verbatim: "Not everything could be erased, so nothing was opened. \(lock.notErased)").font(.body).foregroundStyle(Color.fault) }
            }
            Spacer(minLength: 0)
            Spacer(minLength: 0)
            if lock.problem == .keyLost {
                Button(lock.erasing ? "Erasing" : "Erase and Pair Again") { sure = true }.buttonStyle(.ink).disabled(lock.erasing)
                    .confirmationDialog("Erase what this \(thisDevice) keeps?", isPresented: $sure, titleVisibility: .visible) {
                        Button("Erase", role: .destructive) { Task { await lock.startOver() } }
                    } message: { Text("Messages that were not sent yet are lost. Nothing changes on your machines.") }
            } else if lock.problem == .notAvailable {
                Button("Open Settings") { if let u = URL(string: UIApplication.openSettingsURLString) { UIApplication.shared.open(u) } }.buttonStyle(.ink)
            } else {
                Button(lock.state == .asking ? "Waiting for \(Biometry.name)" : "Unlock with \(Biometry.name)") { Task { await lock.open() } }
                    .buttonStyle(.ink)
                    .disabled(lock.state != .locked)
                    .accessibilityHidden(lock.state == .open)
                    .opacity(lock.state == .open ? 0 : 1)
            }
        }
        .frame(maxWidth: 480, alignment: .leading)
        .padding(.horizontal, 24)
        .padding(.bottom, 16)
        .frame(maxWidth: .infinity, maxHeight: .infinity)
        .background(Color.ground)
    }

    private var title: String { lock.problem == .keyLost ? "Pair again" : "Locked" }

    private var words: String {
        guard lock.problem == .keyLost else { return (lock.problem ?? .cancelled).words }
        return "\(Biometry.name) was set up anew, so this app can no longer tell you from somebody else. Before you pair again, all it keeps on this \(thisDevice) is erased: the conversations, messages that were not sent, and the list of your machines. The machines keep theirs."
    }
}

extension UnlockError {
    /// What is wrong, and what can be done about it.
    @MainActor var words: String {
        switch self {
        case .failed: "That was not your \(Biometry.part). Your machines open with it alone, not with the passcode."
        case .lockedOut: "Too many tries. Lock this \(thisDevice), unlock it with its passcode, and come back."
        case .notAvailable: "\(Biometry.name) is off for this app or not set up. Turn it on in Settings; the passcode does not open your machines."
        case .keyLost: "\(Biometry.name) was set up anew, which ends the key of this \(thisDevice) for good. A new key has to be let in by each machine."
        case .system(let text): text
        case .cancelled: "Your machines open with your \(Biometry.part), not with the passcode."
        }
    }
}
