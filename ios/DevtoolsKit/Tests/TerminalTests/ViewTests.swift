#if canImport(UIKit)
    import SwiftUI
    import Testing
    import UIKit
    import Wire

    @testable import Terminal

    /// A view of 300 by 200 points in a window, and what it sent.
    @MainActor
    private final class Bench {
        let model = TerminalModel(), window = UIWindow(frame: CGRect(x: 0, y: 0, width: 300, height: 200)), view: TerminalCanvas
        var sent: [TerminalInput] = []
        init() {
            view = TerminalCanvas(model)
            model.palette = .light
            view.frame = window.bounds
            window.addSubview(view)
            window.isHidden = false
            view.layoutIfNeeded()
            model.actions = TerminalActions { [unowned self] in sent.append($0) }
        }
        var picture: UIImage { UIGraphicsImageRenderer(bounds: view.bounds, format: { let f = UIGraphicsImageRendererFormat(); f.scale = 1; return f }()).image { view.layer.render(in: $0.cgContext) } }
        /// The colour at a point, in the picture of the view.
        func color(_ x: CGFloat, _ y: CGFloat) -> TerminalPalette.RGB {
            var p = [UInt8](repeating: 0, count: 4)
            let c = CGContext(data: &p, width: 1, height: 1, bitsPerComponent: 8, bytesPerRow: 4, space: CGColorSpace(name: CGColorSpace.sRGB)!, bitmapInfo: CGImageAlphaInfo.premultipliedLast.rawValue)!
            let image = picture.cgImage!
            c.draw(image, in: CGRect(x: -x, y: y - CGFloat(image.height) + 1, width: CGFloat(image.width), height: CGFloat(image.height)))
            return .init(p[0], p[1], p[2])
        }
    }

    private let blank = "\u{1B}[0;41m" + String(repeating: " ", count: 100), green = "\u{1B}[0;42m" + String(repeating: " ", count: 100)

    @MainActor
    @Test func theViewDrawsWhatTheScrollViewShows() {
        let b = Bench(), h = b.view.painter.cell.height, p = TerminalPalette.light
        b.model.apply(frame((0..<50).map { $0 == 45 ? blank : $0 == 10 ? green : $0 == 49 ? "end" : "" }, cols: 100))
        b.view.layoutIfNeeded()
        let y = b.view.scroll.contentOffset.y
        #expect(abs(y - (50 * h - 200)) < 0.5 && b.view.scroll.contentSize.height == 50 * h, "it begins at the end")
        #expect(b.color(100, 45.5 * h - y) == p.sixteen[1] && b.color(100, 44.5 * h - y) == p.background)
        b.view.scroll.contentOffset = CGPoint(x: 40, y: 10 * h)
        #expect(b.model.viewport.offset == CGPoint(x: 40, y: 10 * h) && !b.model.follows)
        #expect(b.color(100, h / 2) == p.sixteen[2] && b.color(100, 1.5 * h) == p.background)
        // Zoomed out the whole width is seen, zoomed in the same row is higher.
        b.view.scroll.setZoomScale(0.1, animated: false)
        #expect(abs(b.model.viewport.zoom - 300 / (100 * b.view.painter.cell.width)) < 0.01)
        b.view.scroll.setZoomScale(2, animated: false)
        b.view.scroll.contentOffset = CGPoint(x: 0, y: 20 * h)
        #expect(b.model.viewport.zoom == 2 && b.color(100, 1.9 * h) == p.sixteen[2] && b.color(100, 2.1 * h) == p.background)
        b.model.showEnd()
        #expect(b.model.follows && abs(b.view.scroll.contentOffset.y - (100 * h - 200)) < 0.5)
        // Turned, it still shows the end.
        for size in [CGSize(width: 600, height: 100), CGSize(width: 300, height: 400), CGSize(width: 300, height: 200)] {
            b.view.frame.size = size
            b.view.layoutIfNeeded()
            #expect(b.model.follows && abs(b.view.scroll.contentOffset.y - (100 * h - size.height)) < 0.5, "\(size)")
        }
    }

    @MainActor
    @Test func theKeyboardWritesToThePane() async throws {
        let b = Bench(), k = b.view.catcher
        b.model.apply(frame(["$ "], cols: 20) { $0.cursor = .with { $0.x = 2; $0.visible = true } })
        k.insertText("a")
        #expect(b.sent.isEmpty, "not before Face ID")
        b.model.isTyping = true
        k.insertText("l")
        k.insertText("S")
        k.insertText(" ")
        k.insertText("\n")
        k.deleteBackward()
        #expect(b.sent == [.key("l", modifiers: 0, text: "l"), .key("s", modifiers: 1, text: "S"), .key("space", modifiers: 0, text: " "), .key(.enter), .key(.backspace)])
        #expect(k.text.isEmpty && k.hasText)
        // What is composed goes when it is done.
        b.sent = []
        k.setMarkedText("にほ", selectedRange: NSRange(location: 2, length: 0))
        k.setMarkedText("日本", selectedRange: NSRange(location: 2, length: 0))
        #expect(b.sent.isEmpty)
        k.unmarkText()
        #expect(b.sent == [.paste("日本")] && k.text.isEmpty)
        // Dictation writes into the text and corrects it: once it rests, it
        // goes as a paste.
        b.sent = []
        k.patience = .milliseconds(60)
        k.text = "run the"
        k.textViewDidChange(k)
        try await Task.sleep(for: .milliseconds(20))
        k.text = "run the tests"
        k.textViewDidChange(k)
        #expect(b.sent.isEmpty)
        try await Task.sleep(for: .milliseconds(200))
        #expect(b.sent == [.paste("run the tests")] && k.text.isEmpty)
        // A key that is held repeats until it is let go.
        b.sent = []
        k.hold(0x52, .key(.up))
        try await Task.sleep(for: .milliseconds(650))
        k.stopRepeating()
        let n = b.sent.count
        #expect(n >= 3 && b.sent.allSatisfy { $0 == .key(.up) })
        try await Task.sleep(for: .milliseconds(120))
        #expect(b.sent.count == n)
        // One that types a letter does too, but not where iOS does it.
        b.sent = []
        k.insertText("j")
        k.holdText(0x0D, "j")
        try await Task.sleep(for: .milliseconds(650))
        k.stopRepeating()
        #expect(b.sent.count >= 3 && b.sent.allSatisfy { $0 == .key("j", modifiers: 0, text: "j") })
        b.sent = []
        k.holdText(0x0D, "j")
        for _ in 0..<2 { k.insertText("j") }
        try await Task.sleep(for: .milliseconds(650))
        k.stopRepeating()
        #expect(b.sent.count == 2)
    }

    @MainActor
    @Test func theSelectionIsCopied() {
        let b = Bench(), p = TerminalPalette.light, cell = b.view.painter.cell
        b.model.apply(frame(["go test ./internal/mail", ""], cols: 40))
        b.model.select(b.model.screen.word(Place(0, 9)))
        // Away from its ends, which have their knobs.
        #expect(b.color(14 * cell.width, 1) == p.selection && b.color(5 * cell.width, 1) == p.background)
        #expect(b.view.catcher.canPerformAction(#selector(UIResponderStandardEditActions.copy(_:)), withSender: nil))
        #expect(b.model.selectedText == "./internal/mail")
        #expect(b.view.accessibilityValue == "go test ./internal/mail")
        b.model.clearSelection()
        #expect(b.color(14 * cell.width, 1) == p.background)
    }

    @MainActor
    @Test func swiftUIReadsTheFramesAndTheModel() async throws {
        let model = TerminalModel()
        let (frames, feed) = AsyncStream.makeStream(of: Frame.self)
        let window = UIWindow(frame: CGRect(x: 0, y: 0, width: 390, height: 600))
        var sent: [TerminalInput] = []
        window.rootViewController = UIHostingController(rootView: VStack {
            TerminalView(frames: frames, actions: TerminalActions { sent.append($0) }, model: model)
            TerminalMap(model: model).frame(width: 150)
            TerminalKeyRow(model: model)
        })
        window.isHidden = false
        window.layoutIfNeeded()
        feed.yield(frame((0..<40).map { "line \($0)" }, cols: 100))
        for _ in 0..<100 where model.size == nil { try await Task.sleep(for: .milliseconds(10)) }
        #expect(model.size == TerminalSize(cols: 100, rows: 40) && model.room.cols > 40 && model.part.width > 0.4 && model.part.width < 0.6)
        // The view is told of the palette without a new body around it.
        func canvas(_ v: UIView) -> TerminalCanvas? { v as? TerminalCanvas ?? v.subviews.lazy.compactMap(canvas).first }
        let view = try #require(canvas(window))
        model.palette = .dark
        for _ in 0..<100 where view.backgroundColor != UIColor(cgColor: TerminalPalette.dark.background.cgColor) {
            window.layoutIfNeeded()
            try await Task.sleep(for: .milliseconds(10))
        }
        #expect(view.backgroundColor == UIColor(cgColor: TerminalPalette.dark.background.cgColor))
        model.isTyping = true
        model.press(.tab)
        #expect(sent == [.key(.tab)])
    }
#endif
