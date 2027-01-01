#if DEBUG
    import CryptoKit
    import Link
    import Store
    import SwiftUI
    import UIKit
    import Wire

    /// The checks of what the lock guards, beside those of
    /// App/Demo/DemoChecks.swift and run in the same way (ios/checks.sh
    /// agents:key-lost). Two of them use the app as its users have it, with
    /// the keychain and the files of this simulator, beside the demo.
    @MainActor
    enum LockChecks {
        private typealias C = DemoChecks

        static let all: [String: @MainActor (AppModel, Navigator) async throws -> Void] = [
            // Somebody has added a face: nothing of before opens for it.
            "key-lost": { app, nav in
                let vault = try unpaired(), scene = try scene()
                let inbox = PushInbox(directory: try C.some(FileManager.default.containerURL(forSecurityApplicationGroupIdentifier: Identifiers.appGroup), "no app group"))
                let keys = DeviceKeys(group: Identifiers.privateKeychainGroup, vault: vault)
                let before = try keys.publicKeys()
                try vault.setMachines([machine])
                let root = URL.applicationSupportDirectory.appending(path: "devtools")
                let files = ["machines/\(machine.id)/conversations/planted.json", "windows.json", "outbox-planted"].map { root.appending(path: $0) }
                for f in files {
                    try FileManager.default.createDirectory(at: f.deletingLastPathComponent(), withIntermediateDirectories: true)
                    try Data("secret".utf8).write(to: f)
                }
                try inbox.setShowsQuestions(true)
                try inbox.set(.init(count: 1, at: Date(), notes: [.init(project: "orchard", conversation: "c", text: "secret", since: Date())]), of: machine.id)
                func there() -> [URL] { files.filter { FileManager.default.fileExists(atPath: $0.path) } }
                nav.query = "secret"

                try keys.loseKey()
                let real = AppModel.live()
                real.lock.attach(scene)
                try await until("found the key lost") { real.lock.problem == .keyLost }
                try C.expect(covered(scene) && !real.lock.opened && real.source.agents.isEmpty, "something is open")
                try await C.see("the conversations, messages that were not sent, and the list of your machines")
                try await C.tap("Erase and Pair Again")
                try await C.see("Messages that were not sent yet are lost.")
                try C.expect(there() == files && vault.machines().count == 1 && real.lock.state == .locked, "erased before the user said so")
                try await C.tap("Erase")
                try await until("opened anew") { real.lock.state == .open }

                try C.expect(there().isEmpty, "still kept: \(there().map(\.lastPathComponent))")
                try C.expect(inbox.contents() == PushInbox.Contents(), "the widgets and the badge have \(try inbox.contents())")
                try C.expect(vault.machines().isEmpty && real.source.machines.isEmpty, "a machine is still there")
                let now = try keys.publicKeys()
                try C.expect(now.ssh != before.ssh && now.push != before.push, "a key of before is still used")
                try C.expect(nav.query.isEmpty, "a window has what was searched for")
                try C.expect(!covered(scene), "covered, with nothing to cover")

                // The key is not there at all, and something is kept: a new
                // one would open it for anybody.
                try vault.setMachines([machine])
                try Keychain(group: Identifiers.privateKeychainGroup, service: "devtools.ssh", whileLocked: false).delete("key")
                let again = AppModel.live()
                await again.lock.open()
                try C.expect(again.lock.problem == .keyLost && !again.lock.opened, "opened with a key that was just made")
                try C.expect(!keys.hasKey(), "made a key")
                try vault.erase()
            },
            // A code that was pasted: the face first, then the machine. Wants
            // a face about every second, as checks.sh has it.
            "pair-face": { _, _ in
                let vault = try unpaired(), scene = try scene()
                let real = AppModel.live()
                await real.lock.open()
                let host = UIHostingController(rootView: PairingScreen(first: true).environment(real).environment(Navigator()))
                host.modalPresentationStyle = .overFullScreen
                scene.windows.first { !$0.isHidden && $0.rootViewController != nil }?.rootViewController?.present(host, animated: false)
                UIPasteboard.general.string = code
                try await C.see("Paste the Pairing Code")
                try await Task.sleep(for: .milliseconds(500))
                _ = C.find("Paste the Pairing Code")?.accessibilityActivate()
                // The app is left while Face ID looks: that ends as a cancel.
                try await Task.sleep(for: .milliseconds(100))
                try C.expect(real.source.machines.isEmpty, "saved before Face ID")
                real.lock.close()
                await real.lock.open()
                try await C.see(UnlockError.cancelled.words)
                try C.expect(real.source.machines.isEmpty && vault.machines().isEmpty, "a machine was saved without a face")
                do {
                    try real.add(machine)
                    throw C.Failed(text: "a machine can be added while the key is locked")
                } catch LinkError.locked {}

                try await C.tap("Paste the Pairing Code")
                try await C.see("atlas lets you in")
                try C.expect(vault.machines() == [machine], "\(try vault.machines())")
                real.forget(machine.id)
                try C.expect(vault.machines().isEmpty, "not forgotten")
            },
            // While the system asks something for the app, and with a second
            // window where there can be one.
            "lock-asked": { _, _ in
                let scene = try scene(), n = NotificationCenter.default
                let lock = AppLock(keys: nil) { true }
                lock.attach(scene)
                await lock.open()
                try C.expect(!covered(scene), "covered though it is open")
                let ask = Task { await lock.asked { try? await Task.sleep(for: .seconds(1)) } }
                try await Task.sleep(for: .milliseconds(100))
                n.post(name: UIScene.willDeactivateNotification, object: scene)
                try C.expect(!covered(scene), "covered below the question")
                n.post(name: UIScene.didEnterBackgroundNotification, object: scene)
                try C.expect(covered(scene), "a window that left is open in the app switcher while something is asked")
                n.post(name: UIScene.didActivateNotification, object: scene)
                try C.expect(!covered(scene), "covered after it came back")
                await ask.value
                try await Task.sleep(for: .milliseconds(800))
                try C.expect(!covered(scene), "covered after the question")

                guard Windows.several else { return }
                @MainActor func scenes() -> [UIWindowScene] { UIApplication.shared.connectedScenes.compactMap { $0 as? UIWindowScene } }
                let mine = Set(scenes().map(\.session.persistentIdentifier))
                let long = Task { await lock.asked { try? await Task.sleep(for: .seconds(6)) } }
                Windows.shared.open(nil)
                try await until("a second window") { scenes().count > mine.count }
                let new = scenes().filter { !mine.contains($0.session.persistentIdentifier) }
                defer { for s in new { UIApplication.shared.requestSceneSessionDestruction(s.session, options: nil) } }
                new.forEach(lock.attach)
                try await Task.sleep(for: .seconds(2))
                // iOS decides whether the first one makes way for the second.
                let left = scenes().filter { $0.activationState == .background }
                for s in left { try C.expect(covered(s), "the window in the background is open") }
                for s in scenes() where s.activationState == .foregroundActive { try C.expect(!covered(s), "the window in front is covered") }
                // iOS writes the title of a window below its picture.
                for s in scenes() { try C.expect(s.title?.isEmpty != false, "the app switcher says “\(s.title ?? "")”") }
                await long.value
                try await Task.sleep(for: .milliseconds(800))
                for s in scenes() where s.activationState != .foregroundActive { try C.expect(covered(s), "a window that did not come back is open") }
            },
            // On `device`: what cannot be written is not shown as if it were.
            "questions-switch": { app, _ in
                let file = try C.some(FileManager.default.containerURL(forSecurityApplicationGroupIdentifier: Identifiers.appGroup), "no app group").appending(path: "pushes.json")
                let inbox = PushInbox(directory: file.deletingLastPathComponent()), label = "Show questions on the Lock Screen"
                func sabotage(_ on: Bool) throws {
                    try? FileManager.default.removeItem(at: file)
                    if on { try FileManager.default.createDirectory(at: file, withIntermediateDirectories: false) }
                }
                @MainActor func shown() -> String { C.element { $0.accessibilityLabel == label }?.accessibilityValue ?? "none" }
                try sabotage(false)
                defer { try? sabotage(false) }
                try await C.tap(label)
                try C.expect(inbox.contents().showsQuestions && app.source.notifications.showsQuestions && shown() == "1", "not on: \(shown())")
                try sabotage(true)
                try await C.tap(label)
                try await C.see("The Lock Screen may still show questions")
                try C.expect(app.source.notifications.showsQuestions, "Settings says off, and nothing was written")
                app.alert = nil
                try await Task.sleep(for: .seconds(1))
                try C.expect(shown() == "1", "the switch is drawn as off: \(shown())")
                try sabotage(false)
                try inbox.setShowsQuestions(true)
                try await C.tap(label)
                try C.expect(!inbox.contents().showsQuestions && !app.source.notifications.showsQuestions && shown() == "0", "not off: \(shown())")
            },
        ]

        /// Nobody listens there.
        private static let machine = PairedMachine(id: String(repeating: "a9", count: 16), name: "atlas", user: "me", port: 1, addresses: ["127.0.0.1"], hostKey: Data(repeating: 1, count: 32), signKey: Data(repeating: 2, count: 32))

        /// What `devtools pair --key` says of it (docs/mobile-protocol.md,
        /// section 3).
        private static var code: String {
            func text(_ s: String) -> Data { Data([UInt8(s.utf8.count)]) + Data(s.utf8) }
            var d = Data([1]) + Data(repeating: 0xA9, count: 16) + machine.hostKey + machine.signKey + Data([0, 1])
            d += text(machine.user) + text(machine.name) + Data([1]) + text(machine.addresses[0])
            d += Data(SHA256.hash(data: d).prefix(4))
            return "devtools-machine-1." + d.base64EncodedString().replacingOccurrences(of: "+", with: "-").replacingOccurrences(of: "/", with: "_").replacingOccurrences(of: "=", with: "")
        }

        /// The keychain of the app, unless somebody uses it here.
        private static func unpaired() throws -> PushVault {
            let vault = PushVault(group: Identifiers.keychainGroup)
            try C.expect(vault.machines().isEmpty, "this simulator is paired, and the check would erase that")
            return vault
        }
        private static func scene() throws -> UIWindowScene { try C.some(UIApplication.shared.connectedScenes.first as? UIWindowScene, "no scene") }
        private static func covered(_ s: UIWindowScene) -> Bool { s.windows.contains { !$0.isHidden && $0.windowLevel > .alert } }
        private static func until(_ what: String, _ on: () -> Bool) async throws {
            for _ in 0..<150 { if on() { return }; try await Task.sleep(for: .milliseconds(100)) }
            throw C.Failed(text: "never " + what)
        }
    }
#endif
