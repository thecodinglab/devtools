#if canImport(UIKit)
    import SwiftUI
    import UIKit
    import Wire

    /// Shows a pane: its rows as they come, moved and zoomed with the
    /// fingers, and the keyboard once `model.isTyping`. It reads `frames` to
    /// their end, and a stream can be read once: another pane, or the same
    /// one watched again, is another view (`.id`).
    public struct TerminalView: UIViewRepresentable {
        private let frames: AsyncStream<Frame>?
        private let actions: TerminalActions
        private let model: TerminalModel?

        /// Without a model the view keeps one of its own, and only shows.
        public init(frames: AsyncStream<Frame>, actions: TerminalActions, model: TerminalModel? = nil) {
            self.frames = frames
            self.actions = actions
            self.model = model
        }

        /// Shows what `session` watches. It stays the same view through
        /// every break, and with it the keyboard and the place.
        public init(session: TerminalSession) {
            frames = nil
            actions = session.actions
            model = session.model
        }

        public func makeUIView(context: Context) -> UIView {
            let view = TerminalCanvas(model ?? TerminalModel())
            view.model.actions = actions
            if let frames { view.read(frames) }
            return view
        }

        public func updateUIView(_ view: UIView, context: Context) {
            guard let view = view as? TerminalCanvas else { return }
            view.model.actions = actions
            view.update(typing: view.model.isTyping, palette: view.model.palette)
        }

        public static func dismantleUIView(_ view: UIView, coordinator: ()) { (view as? TerminalCanvas)?.end() }
    }

    /// The rows lie below a scroll view that holds nothing: it has the
    /// gestures, the momentum and the zoom, and the rows draw what it would
    /// show. So only what is seen is drawn, at the pixels of the display.
    final class TerminalCanvas: UIView, UIScrollViewDelegate, @MainActor UIEditMenuInteractionDelegate {
        let model: TerminalModel
        let painter = Painter(fontSize: 12.5)
        let scroll = UIScrollView()
        private let spacer = UIView()
        private let rows = RowsView()
        let catcher: KeyCatcher
        private var reader: Task<Void, Never>?
        /// The offset is being set to what the model says.
        private var following = false
        private var selecting: Place?
        private lazy var menu = UIEditMenuInteraction(delegate: self)
        private let knobs = [Knob(), Knob()]

        init(_ model: TerminalModel) {
            self.model = model
            catcher = KeyCatcher(model)
            super.init(frame: CGRect(x: 0, y: 0, width: 320, height: 480))
            clipsToBounds = true
            rows.owner = self
            rows.isUserInteractionEnabled = false
            rows.contentMode = .redraw
            addSubview(rows)
            addSubview(catcher)
            scroll.delegate = self
            scroll.contentInsetAdjustmentBehavior = .never
            scroll.bouncesZoom = true
            scroll.maximumZoomScale = Viewport.maxZoom
            scroll.scrollsToTop = false
            scroll.keyboardDismissMode = .none
            scroll.addSubview(spacer)
            addSubview(scroll)
            for k in knobs {
                k.isHidden = true
                k.addGestureRecognizer(UIPanGestureRecognizer(target: self, action: #selector(moveKnob)))
                addSubview(k)
            }
            addGestures()
            isAccessibilityElement = true
            accessibilityLabel = "Terminal"
            accessibilityTraits = [.staticText, .updatesFrequently]
            model.redraw = { [weak self] in self?.redraw($0) }
            model.keysEnd = { [weak self] in self?.catcher.stopRepeating() }
            registerForTraitChanges([UITraitUserInterfaceStyle.self, UITraitDisplayScale.self]) { (v: TerminalCanvas, _) in v.recolor() }
            recolor()
        }

        required init?(coder: NSCoder) { fatalError("made in code") }

        func read(_ frames: AsyncStream<Frame>) {
            reader = Task { [weak self] in for await f in frames { self?.model.apply(f) } }
        }

        func end() {
            reader?.cancel()
            model.stop()
            catcher.stopRepeating()
        }

        // The model's side.

        /// Follows what the screen around sets. The arguments are there so
        /// that SwiftUI sees them read and calls again.
        func update(typing: Bool, palette: TerminalPalette?) {
            if palette != shownPalette { recolor() }
            guard window != nil, typing != catcher.isFirstResponder else { return }
            // Not within an update of SwiftUI, which it would change.
            Task { @MainActor [weak self] in
                guard let self, model.isTyping == typing else { return }
                if typing { _ = catcher.becomeFirstResponder() } else { _ = catcher.resignFirstResponder() }
                rows.setNeedsDisplay()
            }
        }

        override func didMoveToWindow() {
            super.didMoveToWindow()
            update(typing: model.isTyping, palette: model.palette)
        }

        private var shownPalette: TerminalPalette?
        var palette: TerminalPalette { model.palette ?? (traitCollection.userInterfaceStyle == .dark ? .dark : .light) }

        private func recolor() {
            shownPalette = model.palette
            backgroundColor = UIColor(cgColor: palette.background.cgColor)
            rows.backgroundColor = backgroundColor
            scroll.indicatorStyle = palette.background.contrast(.init(0xffffff)) > 4.5 ? .white : .black
            catcher.textColor = UIColor(cgColor: palette.foreground.cgColor)
            catcher.markedTextStyle = [.foregroundColor: catcher.textColor!, .underlineStyle: 1, .backgroundColor: backgroundColor!]
            for k in knobs { k.tintColor = UIColor(cgColor: palette.cursor.cgColor) }
            rows.setNeedsDisplay()
        }

        private func redraw(_ changed: IndexSet?) {
            sync()
            guard let changed else {
                rows.setNeedsDisplay()
                return
            }
            let h = model.viewport.cell.height * model.viewport.zoom
            for y in changed {
                rows.setNeedsDisplay(CGRect(x: 0, y: CGFloat(model.firstRow + y) * h - model.viewport.offset.y, width: bounds.width, height: h).insetBy(dx: 0, dy: -1))
            }
        }

        /// Brings the scroll view to where the model is.
        private func sync() {
            following = true
            defer { following = false }
            let v = model.viewport
            let least = v.minZoom(cols: model.screen.cols)
            if scroll.minimumZoomScale != least { scroll.minimumZoomScale = least }
            if !scroll.isZooming, !scroll.isZoomBouncing, scroll.zoomScale != v.zoom { scroll.zoomScale = v.zoom }
            let size = v.content(cols: model.screen.cols, lines: model.lineCount)
            if scroll.contentSize != size {
                spacer.frame = CGRect(origin: .zero, size: size)
                scroll.contentSize = size
            }
            scroll.alwaysBounceVertical = size.height > bounds.height
            if scroll.contentOffset != v.offset { scroll.contentOffset = v.offset }
            placeCatcher()
            placeKnobs()
        }

        override func layoutSubviews() {
            super.layoutSubviews()
            rows.frame = bounds
            // A smaller view moves what it shows, which is not the user.
            following = true
            scroll.frame = bounds
            following = false
            model.layout(bounds.size, cell: painter.cell)
            sync()
        }

        // Moving and zooming.

        func viewForZooming(in scrollView: UIScrollView) -> UIView? { spacer }

        func scrollViewDidScroll(_ s: UIScrollView) { moved(ended: !s.isDragging && !s.isDecelerating) }
        func scrollViewDidZoom(_ s: UIScrollView) { moved(ended: false) }
        func scrollViewDidEndDecelerating(_ s: UIScrollView) { moved(ended: true) }
        func scrollViewDidEndZooming(_ s: UIScrollView, with view: UIView?, atScale: CGFloat) { moved(ended: true) }
        func scrollViewDidEndDragging(_ s: UIScrollView, willDecelerate: Bool) { if !willDecelerate { moved(ended: true) } }

        private func moved(ended: Bool) {
            guard !following else { return }
            model.moved(to: scroll.contentOffset, zoom: scroll.zoomScale, ended: ended)
            placeCatcher()
            placeKnobs()
            rows.setNeedsDisplay()
        }

        /// Between the whole width and text that can be read, around the
        /// point of the taps.
        @objc private func zoom(_ g: UITapGestureRecognizer) {
            let least = scroll.minimumZoomScale, to: CGFloat = scroll.zoomScale > (1 + least) / 2 && least < 0.95 ? least : 1
            guard abs(to - scroll.zoomScale) > 0.01 else { return }
            let p = g.location(in: spacer), size = CGSize(width: bounds.width / to, height: bounds.height / to)
            scroll.zoom(to: CGRect(x: p.x - size.width / 2, y: p.y - size.height / 2, width: size.width, height: size.height), animated: !UIAccessibility.isReduceMotionEnabled)
        }

        // Selecting.

        private func addGestures() {
            let tap = UITapGestureRecognizer(target: self, action: #selector(tapped)), twice = UITapGestureRecognizer(target: self, action: #selector(zoom))
            twice.numberOfTapsRequired = 2
            tap.require(toFail: twice)
            let press = UILongPressGestureRecognizer(target: self, action: #selector(selectWords)), drag = UIPanGestureRecognizer(target: self, action: #selector(selectCells))
            press.minimumPressDuration = 0.35
            // A pointer selects as it does at a desk.
            drag.allowedTouchTypes = [NSNumber(value: UITouch.TouchType.indirectPointer.rawValue)]
            drag.maximumNumberOfTouches = 1
            for g in [tap, twice, press, drag] { scroll.addGestureRecognizer(g) }
            addInteraction(menu)
        }

        @objc private func tapped(_ g: UITapGestureRecognizer) {
            menu.dismissMenu()
            model.tap(g.location(in: self))
        }

        @objc private func selectWords(_ g: UILongPressGestureRecognizer) { select(g, whole: true) }
        @objc private func selectCells(_ g: UIPanGestureRecognizer) { select(g, whole: false) }

        private func select(_ g: UIGestureRecognizer, whole: Bool) {
            let at = model.place(g.location(in: self)), screen = model.screen
            switch g.state {
            case .began:
                menu.dismissMenu()
                selecting = at
                model.select(whole ? screen.word(at) : screen.selection(at, at))
                if whole { UISelectionFeedbackGenerator().selectionChanged() }
            case .changed:
                guard let from = selecting else { return }
                var s = screen.selection(from, at)
                if whole {
                    let a = screen.word(from), b = screen.word(at)
                    s = Selection(from: min(a.from, b.from), to: max(a.to, b.to))
                }
                model.select(s)
            case .ended:
                selecting = nil
                offer()
            default: selecting = nil
            }
        }

        @objc private func moveKnob(_ g: UIPanGestureRecognizer) {
            guard let s = model.selection, let k = g.view as? Knob else { return }
            switch g.state {
            case .began:
                menu.dismissMenu()
                // The other end stays.
                selecting = k === knobs[0] ? Place(s.to.line, max(0, s.to.col - 1)) : s.from
            case .changed: if let from = selecting { model.select(model.screen.selection(from, model.place(g.location(in: self)))) }
            default:
                selecting = nil
                offer()
            }
        }

        private func offer() {
            guard let r = selectionRect else { return }
            menu.presentEditMenu(with: UIEditMenuConfiguration(identifier: nil, sourcePoint: CGPoint(x: r.midX, y: max(r.minY, bounds.minY + 1))))
        }

        /// What is seen of the selection.
        private var selectionRect: CGRect? {
            guard let s = model.selection else { return nil }
            let a = corner(s.from), b = corner(s.to), h = model.viewport.cell.height * model.viewport.zoom
            let whole = s.from.line == s.to.line ? CGRect(x: a.x, y: a.y, width: b.x - a.x, height: h) : CGRect(x: 0, y: a.y, width: bounds.width, height: b.y + h - a.y)
            let seen = whole.intersection(bounds)
            return seen.isNull ? nil : seen
        }

        /// The upper left corner of a cell in this view.
        private func corner(_ p: Place) -> CGPoint {
            let v = model.viewport
            return CGPoint(x: CGFloat(p.col) * v.cell.width * v.zoom - v.offset.x, y: CGFloat(p.line - model.screen.all.lowerBound) * v.cell.height * v.zoom - v.offset.y)
        }

        private func placeKnobs() {
            let s = model.selection, h = model.viewport.cell.height * model.viewport.zoom
            for (i, k) in knobs.enumerated() {
                guard let s else {
                    k.isHidden = true
                    continue
                }
                let p = corner(i == 0 ? s.from : s.to)
                k.center = CGPoint(x: p.x, y: i == 0 ? p.y : p.y + h)
                k.isHidden = !bounds.insetBy(dx: -8, dy: -8).contains(k.center)
            }
        }

        func editMenuInteraction(_ interaction: UIEditMenuInteraction, menuFor configuration: UIEditMenuConfiguration, suggestedActions: [UIMenuElement]) -> UIMenu? {
            var items = [UIAction(title: "Copy") { [weak self] _ in self?.copySelection() }]
            if model.isTyping { items.append(UIAction(title: "Paste") { [weak self] _ in self?.catcher.paste(nil) }) }
            return UIMenu(children: items)
        }

        func copySelection() {
            UIPasteboard.general.string = model.selectedText
            model.clearSelection()
        }

        // Typing.

        /// What is being composed shows at the cursor.
        private func placeCatcher() {
            guard let c = model.screen.cursorPlace else { return }
            let z = model.viewport.zoom, p = corner(c)
            let size = painter.cell.height * z
            catcher.font = .monospacedSystemFont(ofSize: 12.5 * z, weight: .regular)
            catcher.frame = CGRect(x: max(0, min(p.x, bounds.width - 40)), y: max(0, min(p.y, bounds.height - size)), width: max(40, bounds.width - p.x), height: size)
        }

        // VoiceOver reads the lines that are seen.
        override var accessibilityValue: String? {
            get {
                let from = model.screen.all.lowerBound
                return model.viewport.lines(of: model.lineCount).map { n in (model.screen.line(from + Int64(n)) ?? []).map(\.text).joined().trimmingCharacters(in: .whitespaces) }
                    .filter { !$0.isEmpty }.joined(separator: "\n")
            }
            set {}
        }

        /// The scroll view is not reached by it: this is one element.
        override func accessibilityScroll(_ direction: UIAccessibilityScrollDirection) -> Bool {
            let done = switch direction {
            case .up: model.turnPage(0, -1)
            case .down: model.turnPage(0, 1)
            case .left: model.turnPage(-1, 0)
            case .right: model.turnPage(1, 0)
            default: false
            }
            if done, let size = model.size {
                let v = model.viewport, seen = v.lines(of: model.lineCount), cols = v.columns(of: size.cols)
                UIAccessibility.post(notification: .pageScrolled, argument: "Lines \(seen.lowerBound + 1) to \(seen.upperBound) of \(model.lineCount), columns \(cols.lowerBound + 1) to \(cols.upperBound) of \(size.cols)")
            }
            return done
        }

        /// A tap has no place for who does not see it.
        override var accessibilityCustomActions: [UIAccessibilityCustomAction]? {
            get {
                var out = model.links.prefix(8).map { l in UIAccessibilityCustomAction(name: "Link: \(l)") { [weak self] _ in self?.model.link = l; return true } }
                out.append(UIAccessibilityCustomAction(name: "Copy What You See") { [weak self] _ in UIPasteboard.general.string = self?.model.visibleText; return true })
                return out
            }
            set {}
        }

        fileprivate func draw(_ dirty: CGRect, _ c: CGContext) {
            let palette = palette, v = model.viewport, screen = model.screen, h = v.cell.height * v.zoom, from = screen.all.lowerBound
            c.setFillColor(palette.background.cgColor)
            c.fill(dirty)
            let cursor = screen.cursorPlace, focused = catcher.isFirstResponder
            for n in v.lines(of: model.lineCount) {
                let y = CGFloat(n) * h - v.offset.y, line = from + Int64(n)
                guard y < dirty.maxY, y + h > dirty.minY, let cells = screen.line(line) else { continue }
                var look = Painter.Look(palette: palette, zoom: v.zoom, scale: traitCollection.displayScale, columns: v.columns(of: screen.cols))
                look.selected = model.selection?.columns(line, screen.cols) ?? 0..<0
                look.cursor = cursor?.line == line ? cursor?.col : nil
                look.cursorShape = screen.cursor.shape.isEmpty ? "block" : screen.cursor.shape
                look.focused = focused
                painter.draw(cells, at: CGPoint(x: -v.offset.x, y: y), look, c)
            }
        }
    }

    private final class RowsView: UIView {
        weak var owner: TerminalCanvas?
        override func draw(_ rect: CGRect) { if let c = UIGraphicsGetCurrentContext() { owner?.draw(rect, c) } }
    }

    /// One end of a selection: a dot, and room for a finger around it.
    private final class Knob: UIView {
        init() {
            super.init(frame: CGRect(x: 0, y: 0, width: 44, height: 44))
            isOpaque = false
        }
        required init?(coder: NSCoder) { fatalError("made in code") }
        override func tintColorDidChange() { setNeedsDisplay() }
        override func draw(_ rect: CGRect) {
            tintColor.setFill()
            UIBezierPath(ovalIn: bounds.insetBy(dx: 16, dy: 16)).fill()
        }
    }

    /// Takes the keys. A text view, since that alone gives dictation, other
    /// scripts and dead keys; it is empty but while something is composed.
    final class KeyCatcher: UITextView, UITextViewDelegate {
        private let model: TerminalModel
        private var repeating: Task<Void, Never>?
        private var pressed: Int?
        private var settling: Task<Void, Never>?
        /// How long text that did not come from a key has to stay as it is:
        /// dictation corrects what it wrote.
        var patience: Duration = .milliseconds(900)

        init(_ model: TerminalModel) {
            self.model = model
            super.init(frame: CGRect(x: 0, y: 0, width: 40, height: 17), textContainer: nil)
            delegate = self
            backgroundColor = .clear
            textContainerInset = .zero
            textContainer.lineFragmentPadding = 0
            isScrollEnabled = false
            autocorrectionType = .no
            autocapitalizationType = .none
            spellCheckingType = .no
            smartQuotesType = .no
            smartDashesType = .no
            smartInsertDeleteType = .no
            inlinePredictionType = .no
            writingToolsBehavior = .none
            isAccessibilityElement = false
            inputAssistantItem.leadingBarButtonGroups = []
            inputAssistantItem.trailingBarButtonGroups = []
        }

        required init?(coder: NSCoder) { fatalError("made in code") }

        // Without this the keyboard's delete key does nothing.
        override var hasText: Bool { true }
        // The pane has its own cursor.
        override func caretRect(for position: UITextPosition) -> CGRect { markedTextRange == nil ? .zero : super.caretRect(for: position) }
        // Touches are the scroll view's.
        override func point(inside point: CGPoint, with event: UIEvent?) -> Bool { false }

        override func resignFirstResponder() -> Bool {
            stopRepeating()
            let done = super.resignFirstResponder()
            if done, model.isTyping { model.isTyping = false }
            return done
        }

        override func insertText(_ s: String) {
            typed += 1
            guard markedTextRange == nil, text.isEmpty else {
                super.insertText(s)
                return take()
            }
            model.type(s)
        }

        override func deleteBackward() {
            if markedTextRange != nil || !text.isEmpty { super.deleteBackward() } else { model.press(.backspace) }
        }

        override func unmarkText() {
            super.unmarkText()
            take()
        }

        func textViewDidChange(_ textView: UITextView) {
            settling?.cancel()
            guard markedTextRange == nil, !text.isEmpty else { return }
            settling = Task { [weak self, patience] in
                try? await Task.sleep(for: patience)
                if !Task.isCancelled { self?.take() }
            }
        }

        /// Sends what has been composed.
        private func take() {
            guard markedTextRange == nil, let s = text, !s.isEmpty else { return }
            settling?.cancel()
            text = ""
            model.type(s)
        }

        // Copy and paste, also from ⌘C and ⌘V.

        override func canPerformAction(_ action: Selector, withSender sender: Any?) -> Bool {
            switch action {
            case #selector(copy(_:)): model.hasSelection
            case #selector(paste(_:)): model.isTyping && UIPasteboard.general.hasStrings
            default: false
            }
        }
        override func copy(_ sender: Any?) { (superview as? TerminalCanvas)?.copySelection() }
        override func paste(_ sender: Any?) { if let s = UIPasteboard.general.string { model.paste(s) } }

        // Hardware keyboards.

        override func pressesBegan(_ presses: Set<UIPress>, with event: UIPressesEvent?) {
            var others: Set<UIPress> = []
            for p in presses {
                // What is being composed has the keys to itself.
                if let k = p.key, markedTextRange == nil, let input = input(k) { hold(k.keyCode.rawValue, input) } else { others.insert(p) }
            }
            guard !others.isEmpty else { return }
            // Another key ends the repeating of the last.
            stopRepeating()
            super.pressesBegan(others, with: event)
            if others.count == 1, let k = others.first?.key { holdText(k) }
        }

        override func pressesEnded(_ presses: Set<UIPress>, with event: UIPressesEvent?) {
            release(presses)
            super.pressesEnded(presses, with: event)
        }

        override func pressesCancelled(_ presses: Set<UIPress>, with event: UIPressesEvent?) {
            release(presses)
            super.pressesCancelled(presses, with: event)
        }

        private func release(_ presses: Set<UIPress>) { if presses.contains(where: { $0.key?.keyCode.rawValue == pressed }) { stopRepeating() } }

        private func input(_ k: UIKey) -> TerminalInput? {
            var m: KeyModifiers = []
            for (flag, bit) in [(UIKeyModifierFlags.shift, KeyModifiers.shift), (.alternate, .alt), (.control, .ctrl), (.command, .super)] where k.modifierFlags.contains(flag) { m.insert(bit) }
            return .pressed(usage: k.keyCode.rawValue, characters: k.characters, plain: k.charactersIgnoringModifiers, m)
        }

        /// A key that types: the text system makes the character, and this
        /// repeats it, as h, j, k and l need it. Not a dead key, nor one that
        /// iOS repeats itself.
        private func holdText(_ k: UIKey) {
            let s = k.characters
            guard k.modifierFlags.isDisjoint(with: [.command, .control]), s.unicodeScalars.count == 1, let c = s.unicodeScalars.first, c.properties.generalCategory != .control, markedTextRange == nil
            else { return }
            holdText(k.keyCode.rawValue, s)
        }
        func holdText(_ usage: Int, _ s: String) {
            pressed = usage
            typed = 0
            repeating = Task { [weak self] in
                try? await Task.sleep(for: .milliseconds(400))
                while !Task.isCancelled, let self, typed <= 1, markedTextRange == nil, text.isEmpty {
                    model.type(s)
                    try? await Task.sleep(for: .milliseconds(40))
                }
            }
        }
        /// How often the text system wrote since a key went down.
        private var typed = 0

        /// Presses are not repeated by iOS while a key is held.
        func hold(_ usage: Int, _ input: TerminalInput) {
            stopRepeating()
            pressed = usage
            model.send(input)
            repeating = Task { [weak self] in
                try? await Task.sleep(for: .milliseconds(400))
                while !Task.isCancelled, let self {
                    model.send(input)
                    try? await Task.sleep(for: .milliseconds(40))
                }
            }
        }

        func stopRepeating() {
            repeating?.cancel()
            repeating = nil
            pressed = nil
        }
    }
#endif
