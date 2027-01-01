#if DEBUG
    import Store
    import SwiftUI
    import Terminal
    import UIKit

    /// The checks of the terminal, beside those of App/Demo/DemoChecks.swift
    /// and run in the same way (ios/checks.sh terminal:terminal-type).
    @MainActor
    enum TerminalChecks {
        private typealias C = DemoChecks

        static let all: [String: @MainActor (AppModel, Navigator) async throws -> Void] = [
            // Looking, moving and zooming leave the desk alone.
            "terminal-watch": { _, _ in
                try await C.see("Watching at the desk’s size")
                try await C.see("212 columns, 58 rows")
                let t = try terminal()
                try C.expect(t.accessibilityValue?.contains("func (s *Store) Get(") == true, "VoiceOver does not read the lines: \(t.accessibilityValue ?? "")")
                let before = t.accessibilityValue
                try C.expect(t.accessibilityScroll(.up), "it does not scroll")
                try await C.see("Go to the End")
                try C.expect(t.accessibilityValue != before, "other lines are not read")
                try await C.tap("Go to the End")
                try C.gone("Go to the End")
                let scroll = try scroll(in: t)
                scroll.setZoomScale(scroll.minimumZoomScale, animated: false)
                try await Task.sleep(for: .milliseconds(500))
                scroll.setZoomScale(1, animated: false)
                try await turn(.landscapeRight)
                try await turn(.portrait)
                try C.expect(DemoTerminal.log == ["watch"], "\(DemoTerminal.log)")
            },
            "terminal-type": { _, nav in
                try await C.tap("Open Its Terminal")
                try await C.see("Watching at the desk’s size")
                try await C.tap("Type")
                try await C.see("Escape")
                try write("l")
                try write("S")
                try await C.tap("Control")
                try C.expect(C.find("Control")?.accessibilityValue == "For the next key", "ctrl is not held")
                try write("c")
                try await C.tap("Up")
                try write("two words")
                try await Task.sleep(for: .milliseconds(300))
                try C.expect(DemoTerminal.log == ["watch", "l", "s+1", "c+4", "up", "paste"], "\(DemoTerminal.log)")
                try C.expect(try terminal().accessibilityValue?.contains("lStwo words") == true, "what was typed is not seen")
                C.leave(nav)
                try await Task.sleep(for: .seconds(1))
                try C.expect(DemoTerminal.log.last == "close", "\(DemoTerminal.log)")
            },
            // Fit, a turn, Give Back; and leaving gives back as well.
            "terminal-size": { _, nav in
                try await C.see("Watching at the desk’s size")
                try await C.tap("Fit to \(thisDevice)")
                try await C.see("Sized to this \(thisDevice)")
                try await C.see("Give Back")
                let upright = try await settledSize()
                try await turn(.landscapeRight)
                let turned = try await settledSize()
                try await turn(.portrait)
                let again = try await settledSize()
                // An iPad may leave a window as it is.
                try C.expect(thisDevice == "iPad" || turned != upright, "not the size of the turned screen: \(DemoTerminal.sizes)")
                try C.expect(again == upright, "not the size of the upright screen: \(DemoTerminal.sizes)")
                // The bars and a slow turn may pause on their way, but no size is asked for
                // twice in a row.
                try C.expect(zip(DemoTerminal.sizes, DemoTerminal.sizes.dropFirst()).allSatisfy { $0 != $1 }, "the same size again: \(DemoTerminal.sizes)")
                try await C.tap("Give Back")
                try await C.see("212 columns, 58 rows")
                let log = DemoTerminal.log.reduce(into: [String]()) { if $1 != "fit" || $0.last != "fit" { $0.append($1) } }
                try C.expect(log == ["watch", "fit", "give back"], "\(DemoTerminal.log)")
                try await C.tap("Fit to \(thisDevice)")
                let here = nav.here!
                nav.go(.device)
                try await Task.sleep(for: .seconds(1))
                try C.expect(DemoTerminal.log.last == "close", "\(DemoTerminal.log)")
                nav.back(to: here)
                try await C.see("212 columns, 58 rows")
                try C.expect(DemoTerminal.log.last == "watch", "not passive when it comes back: \(DemoTerminal.log)")
            },
            "terminal-link": { _, _ in
                let t = try await live()
                try C.expect(t.accessibilityCustomActions?.contains { $0.name == "Link: https://pkg.go.dev/time#LoadLocation" } == true, "no link for VoiceOver")
                _ = t.accessibilityCustomActions?.first { $0.name.hasPrefix("Link") }?.actionHandler?(.init(name: "") { _ in true })
                try await C.see("Open this link?")
                try await C.see("https://pkg.go.dev/time#LoadLocation")
                // The buttons of an alert of the system cannot be used from
                // inside the app.
                try await C.see("Copy the Address")
            },
            // A tunnel, a closed pane, and the machine that goes.
            "terminal-breaks": { app, _ in
                _ = try await live()
                guard let world = app.source as? DemoWorld else { return }
                try await C.tap("Type")
                world.machines[0].reach = .notReachable(since: DemoWorld.at(9, 40))
                DemoTerminal.cut()
                try await C.see("Not reachable")
                try await C.see("This is what it showed last")
                try C.expect(try terminal().accessibilityValue?.contains("orchard/internal/session") == true, "the last screen is gone")
                try write("x")
                try await C.see("What you typed since was not sent")
                world.machines[0].reach = .online
                try await C.see("Not everything was sent")
                try C.expect(!DemoTerminal.log.contains("x"), "a key was sent late")
                try write("y")
                try await C.see("Watching at the desk’s size")
                world.closed = ["t1"]
                try await C.see("This terminal was closed")
                try C.expect(C.find("Type")?.accessibilityTraits.contains(.notEnabled) == true, "one can type into a closed terminal")
                world.closed = []
                try await C.see("Watching at the desk’s size")
            },
            "terminal-old": { app, nav in
                C.leave(nav)
                (app.source as? DemoWorld)?.machines[0].server?.caps = []
                (app.source as? DemoWorld)?.old = true
                try await Task.sleep(for: .seconds(1))
                nav.go(.terminal(TerminalRef(machine: DemoWorld.studio, session: "s1", pane: "t1")))
                try await C.see("devtools on studio is too old")
                try C.gone("Fit to \(thisDevice)")
            },
            // The lock closes: the size goes back at once, and the next look
            // is a passive one.
            "terminal-lock": { app, _ in
                _ = try await live()
                try await C.tap("Fit to \(thisDevice)")
                try await C.see("Sized to this \(thisDevice)")
                app.lock.close()
                try await Task.sleep(for: .milliseconds(500))
                try C.expect(DemoTerminal.log.last == "close", "\(DemoTerminal.log)")
                await app.lock.open()
                try await C.see("212 columns, 58 rows")
                try C.expect(DemoTerminal.log.suffix(2) == ["close", "watch"], "\(DemoTerminal.log)")
            },
            "terminal-aside": { _, nav in
                try await C.see("Sized to this iPad")
                try C.expect(terminalHasKeys(), "the keys do not go to the terminal")
                try await C.tap("Give Back")
                try await C.see("At the desk’s size")
                nav.side = nil
                try await Task.sleep(for: .seconds(1))
                try C.expect(DemoTerminal.log.last == "close", "\(DemoTerminal.log)")
            },
            // For pictures: lies on its side, or closed, until it is ended.
            "terminal-turned": { _, _ in try await turn(.landscapeRight); try await Task.sleep(for: .seconds(20)) },
            "terminal-closed": { app, _ in _ = try await live(); (app.source as? DemoWorld)?.closed = ["t1"]; try await Task.sleep(for: .seconds(20)) },
            // For a keyboard of keys, by hand: what it writes in 12 seconds.
            "terminal-keys": { _, _ in
                try await C.see("Give Back")
                try await Task.sleep(for: .seconds(2))
                UIPasteboard.general.string = "from the clipboard"
                try C.expect(terminalHasKeys(), "the keys do not go to the terminal")
                print("CHECK type now")
                fflush(stdout)
                try await Task.sleep(for: .seconds(12))
                try C.expect(terminalHasKeys(), "the keys went elsewhere")
                print("CHECK \(DemoTerminal.log.drop { $0 != "fit" }.joined(separator: " "))")
                print("CHECK the row of keys is \(C.find("Escape") == nil ? "away" : "shown")")
            },
            // Every row changes with every frame.
            "terminal-smooth": { _, nav in
                for fitted in [false, true] {
                    if fitted { try await C.tap("Fit to \(thisDevice)") }
                    try await Task.sleep(for: .seconds(2))
                    let frames = C.Frames()
                    try await Task.sleep(for: .seconds(6))
                    print("CHECK \(fitted ? "fitted" : "at the desk's size"): \(frames.take())")
                }
                try await C.tap("Give Back")
                let scroll = try scroll(in: terminal())
                scroll.setZoomScale(scroll.minimumZoomScale, animated: false)
                try await Task.sleep(for: .seconds(1))
                let frames = C.Frames()
                try await Task.sleep(for: .seconds(6))
                print("CHECK the whole pane, 212 by 58: \(frames.take())")
                // What of the 16 ms one whole drawing takes.
                let t = try terminal(), clock = ContinuousClock()
                let picture = UIGraphicsImageRenderer(bounds: t.bounds)
                var times: [Duration] = []
                _ = picture.image { c in for _ in 0..<60 { times.append(clock.measure { t.layer.sublayers?.first?.setNeedsDisplay(); t.layer.sublayers?.first?.displayIfNeeded() }) }; _ = c }
                times.sort()
                print("CHECK one whole drawing: median \(times[30].formatted(.units(allowed: [.microseconds]))), longest \(times[59].formatted(.units(allowed: [.microseconds])))")
            },
        ]

        private static func terminal() throws -> UIView {
            guard let t = C.all().first(where: { $0.accessibilityLabel == "Terminal" && $0 is UIView && $0.accessibilityTraits.isDisjoint(with: [.header, .button]) }) as? UIView else { throw C.Failed(text: "no terminal") }
            return t
        }
        private static func live() async throws -> UIView {
            try await C.see("Watching at the desk’s size")
            return try terminal()
        }
        private static func scroll(in t: UIView) throws -> UIScrollView {
            guard let s = t.subviews.lazy.compactMap({ $0 as? UIScrollView }).first(where: { !($0 is UITextView) }) else { throw C.Failed(text: "no scroll view") }
            return s
        }
        private static func keys() throws -> UITextView? { try terminal().subviews.lazy.compactMap { $0 as? UITextView }.first }
        private static func terminalHasKeys() -> Bool { (try? keys())??.isFirstResponder == true }
        /// As the keyboard writes.
        private static func write(_ s: String) throws {
            guard let k = try keys(), k.isFirstResponder else { throw C.Failed(text: "the keyboard does not write to the terminal") }
            k.insertText(s)
        }
        /// The size asked for, once none was asked for in the last 1.5 seconds.
        private static func settledSize() async throws -> TerminalSize {
            var count = -1
            for _ in 0..<8 where count != DemoTerminal.sizes.count {
                count = DemoTerminal.sizes.count
                try await Task.sleep(for: .milliseconds(1500))
            }
            guard let last = DemoTerminal.sizes.last, count == DemoTerminal.sizes.count else { throw C.Failed(text: "no size, or it never settles: \(DemoTerminal.sizes)") }
            return last
        }

        private static func turn(_ to: UIInterfaceOrientationMask) async throws {
            (UIApplication.shared.connectedScenes.first as? UIWindowScene)?.requestGeometryUpdate(.iOS(interfaceOrientations: to))
            try await Task.sleep(for: .seconds(1))
        }
    }
#endif
