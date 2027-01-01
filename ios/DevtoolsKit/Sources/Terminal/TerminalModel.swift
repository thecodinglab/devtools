import CoreGraphics
import Foundation
import Observation
import Wire

/// A terminal as the screen around `TerminalView` sees it: what is shown,
/// which part of it, and what the keyboard does. The screen makes one for
/// each pane it opens and gives it to the view, to `TerminalKeyRow` and to
/// `TerminalMap`.
@MainActor
@Observable
public final class TerminalModel {
    // What there is.

    /// The size of the pane, nil until its first frame.
    public private(set) var size: TerminalSize?
    /// The cells there is room for with the text at its size: what "Fit to
    /// this screen" asks for. While the pane is fitted, a change of it is to
    /// be asked for again (a rotation, the keyboard).
    public private(set) var room = TerminalSize(cols: 2, rows: 2)
    /// The part of the pane's screen that is seen, each side from 0 to 1.
    public private(set) var part = CGRect.zero
    /// Whether the end is shown, where new output comes.
    public private(set) var follows = true
    /// Why the last frame could not be shown. The screen stays as it was
    /// until a whole frame comes: watching the pane again gives one.
    public private(set) var problem: String?

    // What the user does.

    /// The keyboard writes to the pane. The screen sets it after Face ID;
    /// it goes when the keyboard does.
    public var isTyping = false { didSet { if !isTyping { (ctrl, alt) = (.off, .off) } } }
    /// The modifiers of the key row.
    public private(set) var ctrl = HeldKey.off
    public private(set) var alt = HeldKey.off
    /// The link that was tapped. The screen shows its address, asks, and
    /// sets it back to nil.
    public var link: String?
    public private(set) var hasSelection = false
    /// The colours, nil for those of the appearance.
    public var palette: TerminalPalette?

    public init() {}

    public func tapCtrl() { if isTyping { ctrl.tap() } }
    public func tapAlt() { if isTyping { alt.tap() } }

    /// Presses a key of the key row.
    public func press(_ key: NamedKey, _ modifiers: KeyModifiers = []) { send(.key(key, useHeld().union(modifiers))) }

    /// Writes text to the pane as a paste, whatever it is.
    public func paste(_ text: String) { if !text.isEmpty { send(.paste(text)) } }

    /// Goes to the end, where new output comes.
    public func showEnd() {
        follows = true
        settle()
    }

    /// Text at its size, instead of the whole width or something enlarged.
    public func showText() {
        viewport.zoom = 1
        settle()
    }

    /// The whole pane is in view.
    public var showsAll: Bool { part.width > 0.995 && part.height > 0.995 }

    /// The text of the lines in view.
    public var visibleText: String {
        let from = screen.all.lowerBound
        return viewport.lines(of: lineCount).map { n in (screen.line(from + Int64(n)) ?? []).map(\.text).joined().replacing(/\ +$/, with: "") }.joined(separator: "\n")
    }

    /// A page further, for who cannot drag. False at the end of the way.
    func turnPage(_ x: Int, _ y: Int) -> Bool {
        let v = viewport
        let to = v.clamped(CGPoint(x: v.offset.x + CGFloat(x) * v.size.width * 0.9, y: v.offset.y + CGFloat(y) * v.size.height * 0.9), cols: screen.cols, lines: lineCount)
        guard to != v.offset else { return false }
        moved(to: to, zoom: v.zoom, ended: true)
        redraw(nil)
        return true
    }

    /// The addresses in view.
    var links: [String] {
        let from = screen.all.lowerBound, seen = viewport.lines(of: lineCount)
        return screen.links(from + Int64(seen.lowerBound)..<from + Int64(seen.upperBound))
    }

    /// The selected text, as far as it is on this phone.
    public var selectedText: String { selection.map(screen.text) ?? "" }
    public func clearSelection() { select(nil) }

    // Between the model and its view.

    @ObservationIgnored var actions = TerminalActions { _ in }
    /// The view draws again: rows of the screen, or everything for nil. The
    /// part it shows may have changed too.
    @ObservationIgnored var redraw: @MainActor (IndexSet?) -> Void = { _ in }
    @ObservationIgnored private(set) var screen = Screen()
    @ObservationIgnored private(set) var viewport = Viewport()
    @ObservationIgnored private(set) var selection: Selection?
    /// Counts the frames, so that the map draws with each.
    private(set) var revision = 0
    /// A scroll position was asked for and has not come.
    @ObservationIgnored private var asking: Task<Void, Never>?

    /// What repeats a held key stops: the screen it was held for is over.
    @ObservationIgnored var keysEnd: @MainActor () -> Void = {}

    /// `room` is another one.
    @ObservationIgnored var roomChanged: @MainActor () -> Void = {}

    var lineCount: Int { Int(screen.all.count) }
    /// The rows of the server's screen in the lines.
    var firstRow: Int { Int(screen.top - screen.all.lowerBound) }

    func apply(_ frame: Frame) {
        let before = screen
        let change: Screen.Change
        do throws(RowError) {
            change = try screen.apply(frame)
        } catch {
            // Never what the row held.
            problem = "The terminal sent something this app does not show (\(error.why))."
            return
        }
        problem = nil
        let size = TerminalSize(cols: screen.cols, rows: screen.rows)
        let began = self.size == nil, renewed = size != self.size || screen.modes.alt != before.modes.alt
        if renewed { self.size = size }
        if let s = selection, renewed || !stands(s, from: before) { select(nil) }
        if case .all = change {
            asking?.cancel()
            asking = nil
        }
        let old = viewport
        if began || renewed {
            follows = true
            viewport.zoom = max(viewport.zoom, viewport.minZoom(cols: screen.cols))
        }
        // The lines that are read stay where they are while others go in
        // front of them.
        viewport.offset.y -= CGFloat(screen.all.lowerBound - before.all.lowerBound) * viewport.cell.height * viewport.zoom
        settle(draw: false)
        revision += 1
        if case .rows(var rows) = change, viewport == old {
            // The cursor leaves one row and comes to another.
            for s in [before, screen] { if let c = s.cursorPlace, c.line >= screen.top, c.line < screen.top + Int64(screen.rows) { rows.insert(Int(c.line - screen.top)) } }
            redraw(rows)
        } else {
            redraw(nil)
        }
    }

    /// Whether what is selected is still what was selected.
    private func stands(_ s: Selection, from old: Screen) -> Bool {
        guard s.from.line >= screen.all.lowerBound else { return false }
        return (s.from.line...s.to.line).allSatisfy { n in
            // A line that is not here cannot have changed: only the live
            // screen does.
            guard let new = screen.line(n), let was = old.line(n) else { return true }
            let cols = s.columns(n, screen.cols)
            return new.dropFirst(cols.lowerBound).prefix(cols.count).elementsEqual(was.dropFirst(cols.lowerBound).prefix(cols.count))
        }
    }

    /// The view has another size, or its text another size at zoom 1.
    func layout(_ size: CGSize, cell: CGSize) {
        guard size != viewport.size || cell != viewport.cell else { return }
        viewport.size = size
        viewport.cell = cell
        viewport.zoom = max(viewport.zoom, viewport.minZoom(cols: screen.cols))
        let other = viewport.room != room
        if other { room = viewport.room }
        settle()
        if other { roomChanged() }
    }

    /// The user moved or zoomed the view. `ended` says that it has come to
    /// rest: at the end it follows the output again.
    func moved(to offset: CGPoint, zoom: CGFloat, ended: Bool) {
        viewport.offset = offset
        viewport.zoom = zoom
        let now = atEnd
        if !now { if follows { follows = false } } else if ended, !follows { follows = true }
        look()
    }

    /// Whether what following shows is in view, but for half a row.
    private var atEnd: Bool { screen.isLive && viewport.offset.y >= rest().y - viewport.cell.height * viewport.zoom / 2 }

    /// Where a view that follows stands: at the end of the text, and at the
    /// cursor where that is farther up. Below a prompt that has not come so
    /// far down yet there is nothing to see.
    private func rest() -> CGPoint {
        var v = viewport
        v.offset.y = .greatestFiniteMagnitude
        v.offset = v.clamped(v.offset, cols: screen.cols, lines: lineCount)
        let h = v.cell.height * v.zoom, last = max(screen.lastText, screen.cursor.visible ? screen.cursor.y : 0), live = Int(screen.base - screen.all.lowerBound)
        v.offset.y = min(v.offset.y, max(CGFloat(live) * h, CGFloat(live + last + 1) * h - v.size.height))
        guard let c = screen.cursorPlace, screen.all.contains(c.line) else { return CGPoint(x: viewport.offset.x, y: v.offset.y) }
        v.offset.x = viewport.offset.x
        let line = Int(c.line - screen.all.lowerBound)
        let seen = v.showing(line: line, col: c.col, cols: screen.cols, lines: lineCount)
        // Sideways it follows only who types: a watcher chose that part.
        return CGPoint(x: isTyping ? seen.x : viewport.offset.x, y: seen.y)
    }

    private func settle(draw: Bool = true) {
        viewport.offset = viewport.clamped(follows ? rest() : viewport.offset, cols: screen.cols, lines: lineCount)
        look()
        if draw { redraw(nil) }
    }

    /// Publishes which part is seen, and asks for lines that are not here.
    private func look() {
        let part = viewport.part(cols: screen.cols, start: firstRow, rows: screen.rows)
        if part != self.part { self.part = part }
        guard asking == nil, size != nil else { return }
        let shown = viewport.lines(of: lineCount), from = screen.all.lowerBound
        guard !shown.isEmpty, let want = screen.wanted(from + Int64(shown.lowerBound)..<from + Int64(shown.upperBound)) else { return }
        actions.send(.scroll(top: want))
        // One at a time, or a fling would ask for every line on its way. A
        // frame that never comes does not hold up the next.
        asking = Task { [weak self] in
            try? await Task.sleep(for: .milliseconds(400))
            guard !Task.isCancelled, let self else { return }
            asking = nil
            look()
        }
    }

    /// The view is gone.
    func stop() {
        asking?.cancel()
        asking = nil
    }

    // Selecting.

    /// The place under a point of the view.
    func place(_ p: CGPoint) -> Place {
        let at = viewport.place(p, cols: max(screen.cols, 1), lines: max(lineCount, 1))
        return Place(screen.all.lowerBound + Int64(at.line), at.col)
    }

    func select(_ s: Selection?) {
        guard s != selection else { return }
        selection = s
        if hasSelection != (s != nil) { hasSelection = s != nil }
        redraw(nil)
    }

    /// A tap: it ends a selection, else it opens a link.
    func tap(_ p: CGPoint) {
        if selection != nil { return select(nil) }
        let address = screen.link(place(p))
        if address.isEmpty { actions.tap() } else { link = address }
    }

    // Typing.

    private func useHeld() -> KeyModifiers {
        var m: KeyModifiers = []
        if ctrl != .off { m.insert(.ctrl) }
        if alt != .off { m.insert(.alt) }
        ctrl.use()
        alt.use()
        return m
    }

    /// Text of the keyboard or of dictation.
    func type(_ text: String) {
        guard isTyping else { return }
        // Dictated words are no key to hold ctrl for: it waits.
        if case .paste(let t)? = TerminalInput.typed(text) { return send(.paste(t)) }
        if let input = TerminalInput.typed(text, useHeld()) { send(input) }
    }

    /// Everything that goes to the program, only while the user types.
    func send(_ input: TerminalInput) {
        guard isTyping else { return }
        actions.send(input)
        select(nil)
        if !follows { showEnd() }
    }
}
