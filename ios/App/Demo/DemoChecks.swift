#if DEBUG
    import Link
    import Store
    import SwiftUI
    import UIKit
    import Wire

    /// Uses the app from inside, by what VoiceOver sees of it: finds elements
    /// by their label, activates them, and writes into the field that has the
    /// cursor. `-demo -screen <id> -check <name>` runs one check, `-check
    /// audit` looks at the elements of the screen; each prints what it found
    /// and ends the app. The simulator has to serve accessibility
    /// (ios/README.md). It needs no test runner.
    @MainActor
    enum DemoChecks {
        static let name = UserDefaults.standard.string(forKey: "check")
        struct Failed: Error { var text: String }

        private static var began = false
        static func run(_ app: AppModel, _ nav: Navigator) async {
            // Not again in a second window.
            guard !began else { return }
            began = true
            if LiveCheck.isAsked { return await LiveCheck.run(app, nav) }
            guard DemoStage.isAsked, let name else { return }
            try? await Task.sleep(for: .seconds(1.5))
            if name == "audit" { audit() } else {
                do {
                    guard let check = checks[name] ?? TerminalChecks.all[name] ?? PadChecks.all[name] ?? CareChecks.all[name] ?? LockChecks.all[name] else { throw Failed(text: "no such check") }
                    try await check(app, nav)
                    print("CHECK \(name) ok")
                } catch { print("CHECK \(name) FAILED: \((error as? Failed)?.text ?? "\(error)")") }
            }
            fflush(stdout)
            exit(0)
        }

        // What the user does most, from the first tap to what it changes.

        static let checks: [String: @MainActor (AppModel, Navigator) async throws -> Void] = [
            "answer-in-list": { _, nav in
                try await see("2 need you")
                // Beside the sidebar the first question is open already.
                guard !nav.wide else {
                    try await tap("Keep until they expire")
                    try await tap("Answer")
                    try await see("1 needs you")
                    try await see("Queue a message")
                    return
                }
                try gone("Answer")
                try await tap("Convert on the next request")
                try await see("Answer")
                try expect(find("Convert on the next request")?.accessibilityTraits.contains(.selected) == true, "not selected")
                // Another tap takes it back, and nothing was sent.
                try await tap("Convert on the next request")
                try gone("Answer")
                try await tap("Keep until they expire")
                try await tap("Answer")
                try await see("1 needs you")
                try await see("studio has your answer")
            },
            "own-words": { _, nav in
                try expect(find("Answer")?.accessibilityTraits.contains(.notEnabled) == true, "Answer is enabled without an answer")
                try await write(nav.wide ? "Or answer in your own words" : "Or write your own", "Convert them tonight")
                try await tap("Answer")
                try await see("Convert them tonight")
                try await see("Queue a message")
            },
            "several": { _, _ in
                try await tap("Next")
                try await see("Question 2 of 2")
                try await tap("Stop the import")
                try await tap("Answer")
                try await see("Queue a message")
            },
            "queue-and-stop": { app, _ in
                try await write("Queue a message", "Then update the changelog")
                try await tap("Send")
                try await see("queued")
                try await tap("Stop")
                try await see("Write a message")
                try gone("Stop")
            },
            "ask-lines": { _, _ in
                try await tap("Changes")
                try await tap("Added 46")
                // At these sizes the card has a sheet of its own.
                if UIApplication.shared.preferredContentSizeCategory.isAccessibilityCategory { try await tap("Ask About It") }
                // The whole block.
                try expect(find("First line")?.accessibilityValue == "45", "first line \(find("First line")?.accessibilityValue ?? "none")")
                try expect(find("Last line")?.accessibilityValue == "50", "last line \(find("Last line")?.accessibilityValue ?? "none")")
                find("Last line")?.accessibilityDecrement()
                try await Task.sleep(for: .milliseconds(200))
                try await write("What about it?", "Why twice?")
                try await tap("Send")
                try await see("lines 45 to 49")
            },
            "merge": { _, _ in
                try expect(find("deleted with it") == nil, "says that files are deleted")
                try await tap("Remove the worktree afterwards")
                try await see("deleted with it")
                try await tap("Merge into main")
                try await see("main on studio has the 3 commits")
                try await see("was removed")
                try await tap("Done")
                try gone("Done")
            },
            "start": { app, nav in
                try await tap("New Conversation")
                try await write("What should be done?", "Find out why the digest goes out twice")
                try expect(find("Start")?.accessibilityTraits.contains(.notEnabled) == true, "Start without a branch")
                try await write("Branch", "fix/digest")
                try await tap("Start")
                try await see("Queue a message")
                try expect(nav.conversation != nil, "not in the conversation")
            },
            "draft": { app, nav in
                try await write("Queue a message", "Half a thought")
                let ref = nav.conversation
                leave(nav)
                // The way back has the words of the headline.
                try await Task.sleep(for: .seconds(1))
                try await see("2 need you")
                try await tap("kiln, branch feature/glaze-presets, Working")
                try expect(nav.conversation == ref, "another conversation: \(ref.map(\.conversation) ?? "none"), \(nav.conversation.map(\.conversation) ?? "none")")
                try expect(element { $0.accessibilityValue == "Half a thought" } != nil, "the draft is lost")
            },
            "fold": { _, _ in
                try await tap("4 edits, 2 commands")
                try await see("internal/part2.go")
            },
            // On `long`: 5,000 items that go on growing while they are read.
            "smooth": { _, _ in
                try await Task.sleep(for: .seconds(4))
                guard let list = views().first(where: { $0 is UICollectionView && $0.bounds.height > 300 }) as? UICollectionView else { throw Failed(text: "no list") }
                let frames = Frames()
                try await Task.sleep(for: .seconds(6))
                print("CHECK following the end: \(frames.take())")
                // Up through the conversation, a screen every tenth of a second.
                for _ in 0..<60 {
                    list.setContentOffset(CGPoint(x: 0, y: max(0, list.contentOffset.y - 700)), animated: false)
                    try await Task.sleep(for: .milliseconds(100))
                }
                print("CHECK scrolling, \(list.numberOfItems(inSection: 0)) rows: \(frames.take())")
            },
            // The lock with a real key and the Face ID of the simulator, which
            // somebody has to answer from outside (ios/README.md).
            "lock": { _, _ in
                guard let scene = UIApplication.shared.connectedScenes.first as? UIWindowScene else { throw Failed(text: "no scene") }
                let vault = PushVault(group: Identifiers.keychainGroup)
                let keys = DeviceKeys(group: Identifiers.privateKeychainGroup, vault: vault)
                _ = try keys.publicKeys()
                let lock = AppLock(keys: keys, guarded: { true })
                @MainActor func until(_ what: String, _ on: @MainActor () -> Bool) async throws {
                    for _ in 0..<150 { if on() { return }; try await Task.sleep(for: .milliseconds(100)) }
                    throw Failed(text: "never " + what)
                }
                @MainActor func covered() -> Bool { scene.windows.contains { !$0.isHidden && $0.windowLevel > .alert } }
                let n = NotificationCenter.default
                lock.attach(scene)
                try expect(covered() && lock.state != .open, "open without a face")
                try await until("opened by the face", { lock.state == .open })
                try await until("uncovered", { !covered() && scene.activationState == .foregroundActive })
                try expect(keys.isUnlocked, "open without the key")
                n.post(name: UIScene.willDeactivateNotification, object: scene)
                try expect(covered(), "not covered in the app switcher")
                try expect(scene.windows.filter { $0.windowLevel < .alert }.allSatisfy(\.accessibilityElementsHidden), "VoiceOver reads below the cover")
                n.post(name: UIScene.didActivateNotification, object: scene)
                try expect(!covered(), "covered after a look at the app switcher")
                n.post(name: UIApplication.didEnterBackgroundNotification, object: nil)
                try expect(covered() && lock.state == .locked && !keys.isUnlocked, "the key is usable in the background")
                n.post(name: UIScene.didActivateNotification, object: scene)
                try await until("asked again", { lock.state == .asking })
                try await until("opened again", { lock.state == .open && !covered() })
                try expect(await lock.confirm("Merge a branch"), "not confirmed")
            },
        ]

        /// How long the main thread left the screen waiting.
        final class Frames: NSObject {
            private var link: CADisplayLink?, last: CFTimeInterval = 0, gaps: [Double] = []
            override init() {
                super.init()
                link = CADisplayLink(target: self, selector: #selector(tick))
                link?.add(to: .main, forMode: .common)
            }
            @objc private func tick(_: CADisplayLink) {
                let now = CACurrentMediaTime()
                if last > 0 { gaps.append((now - last) * 1000) }
                last = now
            }
            func take() -> String {
                let g = gaps.sorted()
                gaps = []
                guard !g.isEmpty else { return "nothing" }
                return "\(g.count) frames, median \(Int(g[g.count / 2])) ms, 99% \(Int(g[g.count * 99 / 100])) ms, longest \(Int(g.last!)) ms, \(g.filter { $0 > 34 }.count) over 34 ms"
            }
        }

        // Finding.

        /// Off the screen it was brought to, in either layout.
        static func leave(_ nav: Navigator) {
            if nav.wide { nav.show(.device) } else { nav.paths = [:] }
        }

        static func see(_ label: String) async throws {
            for _ in 0..<60 {
                if find(label) != nil { return }
                try await Task.sleep(for: .milliseconds(100))
            }
            throw Failed(text: "“\(label)” is not there. There is: " + all().compactMap { ($0.accessibilityLabel ?? "") + ($0.accessibilityValue.map { "=" + $0 } ?? "") }.joined(separator: " | "))
        }
        static func gone(_ label: String) throws { if all().contains(where: { $0.accessibilityLabel == label }) { throw Failed(text: "“\(label)” is there") } }
        static func expect(_ on: Bool, _ text: String) throws { if !on { throw Failed(text: text) } }
        static func some<T>(_ v: T?, _ text: String) throws -> T { if let v { v } else { throw Failed(text: text) } }

        static func tap(_ label: String) async throws {
            try await see(label)
            // A title may have the words of the button below it.
            let e = all().first { $0.accessibilityLabel == label && $0.accessibilityTraits.contains(.button) } ?? find(label)
            guard let e, !e.accessibilityTraits.contains(.notEnabled) else { throw Failed(text: "“\(label)” cannot be tapped") }
            if let done = answerAlert(label) { done(); try await Task.sleep(for: .milliseconds(900)); return }
            // UIKit's own controls answer false and expect a touch.
            if !e.accessibilityActivate() {
                if let c = e as? UIControl { c.sendActions(for: .touchUpInside) } else if let cell = e as? UICollectionViewCell, let list = cell.superview as? UICollectionView, let ip = list.indexPath(for: cell) {
                    list.delegate?.collectionView?(list, didSelectItemAt: ip)
                } else { throw Failed(text: "“\(label)” does nothing when activated (\(type(of: e)))") }
            }
            try await Task.sleep(for: .milliseconds(900))
        }

        /// The buttons of an alert take only a finger. What each does is known
        /// to it alone.
        private static func answerAlert(_ label: String) -> (() -> Void)? {
            for w in windows {
                var top = w.rootViewController
                while let p = top?.presentedViewController { top = p }
                guard let alert = top as? UIAlertController, let a = alert.actions.first(where: { $0.title == label && $0.isEnabled }), let h = a.value(forKey: "handler") else { continue }
                typealias Handler = @convention(block) (UIAlertAction) -> Void
                let act = unsafeBitCast(h as AnyObject, to: Handler.self)
                return { alert.dismiss(animated: true) { act(a) } }
            }
            return nil
        }

        static func write(_ field: String, _ text: String) async throws {
            try await see(field)
            guard let input = views().first(where: { v in v is any UITextInput && (v.accessibilityLabel?.contains(field) == true || v.accessibilityValue?.contains(field) == true || (v as? UITextField)?.placeholder?.contains(field) == true) })
                ?? views().first(where: { $0 is any UITextInput && $0.isFirstResponder }) ?? views().last(where: { $0 is any UITextInput })
            else { throw Failed(text: "no field “\(field)”") }
            input.becomeFirstResponder()
            try await Task.sleep(for: .milliseconds(700))
            (input as? any UIKeyInput)?.insertText(text)
            try await Task.sleep(for: .milliseconds(300))
        }

        static func find(_ label: String) -> NSObject? {
            let all = all()
            return all.first { $0.accessibilityLabel == label } ?? all.first { $0.accessibilityLabel?.contains(label) == true } ?? all.first { $0.accessibilityValue?.contains(label) == true }
        }
        static func element(_ is: (NSObject) -> Bool) -> NSObject? { all().first(where: `is`) }

        private static var windows: [UIWindow] {
            UIApplication.shared.connectedScenes.compactMap { $0 as? UIWindowScene }.flatMap(\.windows).filter { !$0.isHidden && !$0.accessibilityElementsHidden }
        }
        private static func views() -> [UIView] {
            var out: [UIView] = []
            func walk(_ v: UIView) { if !v.isHidden { out.append(v); v.subviews.forEach(walk) } }
            windows.forEach(walk)
            return out
        }

        /// What VoiceOver goes through, in its order.
        static func all() -> [NSObject] {
            // The elements are made for the question: held, so that no two
            // have the same identity.
            var out: [NSObject] = [], had: Set<ObjectIdentifier> = [], held: [NSObject] = []
            func walk(_ o: NSObject) {
                guard had.insert(ObjectIdentifier(o)).inserted, had.count < 5000 else { return }
                held.append(o)
                if let v = o as? UIView, v.isHidden || v.alpha == 0 || v.accessibilityElementsHidden { return }
                if o.isAccessibilityElement { out.append(o); return }
                if let e = o.accessibilityElements, !e.isEmpty { e.forEach { ($0 as? NSObject).map(walk) }; return }
                let n = o.accessibilityElementCount()
                if n != NSNotFound, n > 0 { for i in 0..<n { (o.accessibilityElement(at: i) as? NSObject).map(walk) }; return }
                (o as? UIView)?.subviews.forEach(walk)
            }
            windows.reversed().forEach { w in
                // A sheet hides what is below it.
                var top = w.rootViewController
                while let p = top?.presentedViewController { top = p }
                walk(top === w.rootViewController ? w : top?.view.superview ?? w)
            }
            return out
        }

        /// Names, sizes to hit and the order of the elements on the screen.
        static func audit() {
            let screen = windows.first?.bounds ?? .zero
            for e in all() {
                let f = e.accessibilityFrame, t = e.accessibilityTraits, name = e.accessibilityLabel ?? ""
                guard f.intersects(screen), f.width > 0 else { continue }
                var bad: [String] = []
                if name.isEmpty, (e.accessibilityValue ?? "").isEmpty { bad.append("NO NAME") }
                let acts = t.contains(.button) || t.contains(.link)
                // The bars of the system have targets larger than their pictures.
                if acts, !"\(type(of: e))".contains("ButtonBarButton"), f.width < 43.5 || f.height < 43.5 { bad.append("SMALL \(Int(f.width))x\(Int(f.height))") }
                print("AUDIT \(DemoStage.id) | \(bad.joined(separator: ", ")) | \(acts ? "button" : t.contains(.header) ? "header" : "text") | \(name.prefix(90)) | \(e.accessibilityValue?.prefix(40) ?? "") | \(type(of: e))")
            }
        }
    }
#endif
