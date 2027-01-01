import Foundation
import Observation
import Wire

/// A pane that is watched for as long as its screen is seen. It watches
/// passively first and after every break, so that nothing changes at the
/// desk but while the user fits the pane to this screen; it takes keys only
/// after the user was asked for; and it gives the size back when it ends.
///
/// The screen runs `run()` while it is seen and the app is open, and shows
/// `TerminalView(session:)`, which stays the same through every break.
@MainActor
@Observable
public final class TerminalSession {
    public enum Phase: Hashable, Sendable {
        /// Asked for, and nothing has come yet.
        case opening
        case live
        /// The machine is not there. It is tried again by itself, and the
        /// last screen stands meanwhile.
        case lost(LinkError)
        /// Not tried again before `again()`.
        case over(Over)
    }

    public enum Over: Hashable, Sendable {
        /// The pane is not there: closed, or never started.
        case closed
        /// Another screen of this app watches a pane of the machine, which
        /// shows one at a time.
        case elsewhere
        /// devtools there is too old to show a pane without changing the
        /// window at the desk.
        case unsupported
        /// The terminal sends what this app cannot draw, and why.
        case unreadable(String)
        /// The machine refused, in its words.
        case refused(String)
    }

    public let model = TerminalModel()
    public private(set) var phase = Phase.opening
    /// The pane has the size of this screen, or is about to: the window at
    /// the desk follows.
    public private(set) var fits = false
    /// The pane is fitted, and the desk has taken its size again since: the
    /// window that was used last has it.
    public private(set) var isRetaken = false
    /// Why the pane was not fitted, until the next try.
    public private(set) var notFitted: LinkError?
    /// Something was typed that did not go to the machine. Until the next
    /// key that does.
    public private(set) var unsent = false
    /// The screen of the watch that runs is shown, so that a key is for what
    /// the user sees. Not from the end of a watch to the first whole frame of
    /// the next: another program may be there by then.
    public private(set) var takesKeys = false
    /// The user has shown who they are since this screen was opened.
    public private(set) var mayType = false
    /// What the program copies comes to `copied`.
    public var takesClipboard = false { didSet { arrange() } }
    @ObservationIgnored public var copied: @MainActor (Data) -> Void = { _ in }
    /// A tap where there is neither a link nor a selection.
    @ObservationIgnored public var tapped: @MainActor () -> Void = {}

    @ObservationIgnored private let machine: String
    @ObservationIgnored private let open: () async throws -> any PaneWatch
    /// Counts the runs, and the watches of all of them: what began in an
    /// earlier one has no say any more.
    @ObservationIgnored private var runs = 0
    @ObservationIgnored private var watches = 0
    @ObservationIgnored private var isRunning = false
    @ObservationIgnored private var watch: (any PaneWatch)?
    @ObservationIgnored private var queue: AsyncStream<(TerminalInput, Int)>.Continuation?
    @ObservationIgnored private var isGone = false
    @ObservationIgnored private var tries = 0
    @ObservationIgnored private var pausing: Task<Void, Never>?
    @ObservationIgnored private var nudged = false
    /// Counts the frames, for who waits for the next one.
    @ObservationIgnored private var frames = 0

    /// `machine` is the same for all panes that cannot be watched at once.
    public init(machine: String, watch: @escaping () async throws -> any PaneWatch) {
        self.machine = machine
        open = watch
        model.roomChanged = { [weak self] in self?.arrange() }
        model.actions = actions
    }

    /// What the view of the pane asks of this session.
    public var actions: TerminalActions { TerminalActions(tap: { [weak self] in self?.tapped() }) { [weak self] in self?.take($0) } }

    // Watching.

    /// Watches until its task is cancelled, which gives everything back.
    public func run() async {
        runs += 1
        let run = runs
        reset()
        isRunning = true
        Self.register(self)
        let (inputs, feed) = AsyncStream.makeStream(of: (TerminalInput, Int).self)
        queue = feed
        // One after the other, in the order they were typed.
        let sender = Task { [weak self] in for await (input, n) in inputs { await self?.pass(input, n) } }
        while !Task.isCancelled, runs == run { await follow(run) }
        feed.finish()
        sender.cancel()
        guard runs == run else { return }
        isRunning = false
        reset()
        Self.leave(self)
    }

    /// One watch, from its start to why it ended, and the wait for the next.
    private func follow(_ run: Int) async {
        let w: any PaneWatch
        Self.front[machine] = Weak(self)
        do {
            w = try await open()
        } catch {
            guard !Task.isCancelled, runs == run else { return }
            return await fail(error)
        }
        guard !Task.isCancelled, runs == run, !isGone else {
            await Self.close(w)
            if isGone, runs == run { await end(.closed) }
            return
        }
        watches += 1
        watch = w
        done = Order(fit: nil, clipboard: false)
        let clipboard = Task { [weak self] in for await d in w.clipboard { if let self, takesClipboard { copied(d) } } }
        arrange()
        var unread: String?
        for await f in w.frames {
            if Task.isCancelled || runs != run { break }
            // The screen that stands is of the watch before: what is only a
            // change of one says nothing of it.
            guard takesKeys || f.full else {
                unread = "a change of a screen that was not sent"
                break
            }
            model.apply(f)
            if let why = model.problem {
                unread = why
                break
            }
            frames += 1
            tries = 0
            if phase != .live { phase = .live }
            if !takesKeys { takesKeys = true }
            look()
        }
        clipboard.cancel()
        if runs == run { keysEnd() }
        // Closing gives back the size, whatever becomes of this task.
        await Self.close(w)
        guard !Task.isCancelled, runs == run else { return }
        watch = nil
        if isGone { return await end(.closed) }
        if let unread {
            // A whole frame mends a single bad one.
            unreadable += 1
            return unreadable < 3 ? await pause(.milliseconds(300)) : await end(.unreadable(unread))
        }
        unreadable = 0
        if let now = Self.front[machine]?.value, now !== self { return await end(.elsewhere) }
        // The next try says whether it was the machine or the pane.
        tries += 1
        await pause(.milliseconds(tries > 1 ? 1000 : 100))
    }
    @ObservationIgnored private var unreadable = 0

    /// No key goes out before the next whole frame, nor does one that is held.
    private func keysEnd() {
        if takesKeys { takesKeys = false }
        model.keysEnd()
    }

    /// In a task of its own: one that was cancelled would not send any more.
    private static func close(_ w: any PaneWatch) async { await Task { await w.close() }.value }

    private func fail(_ error: any Error) async {
        switch error as? LinkError {
        case .refused("unsupported", _): await end(.unsupported)
        case .refused("no-pane", _), .refused("no-session", _): await end(.closed)
        case .refused(_, let text): await end(.refused(text))
        case let e:
            phase = .lost(e ?? .notReachable)
            tries += 1
            await pause(.milliseconds(500 << min(tries - 1, 4)))
        }
    }

    private func end(_ over: Over) async {
        phase = .over(over)
        fits = false
        isRetaken = false
        model.isTyping = false
        await pause(nil)
    }

    /// Until the time is over or somebody wants the next try now.
    private func pause(_ time: Duration?) async {
        if !nudged {
            let sleep = Task { _ = try? await Task.sleep(for: time ?? .seconds(1 << 30)) }
            pausing = sleep
            await withTaskCancellationHandler { await sleep.value } onCancel: { sleep.cancel() }
            pausing = nil
        }
        nudged = false
    }

    /// Tries now: the user asked for it, or the machine is there again.
    public func again() {
        guard isRunning, watch == nil else { return }
        if case .over = phase { phase = .opening }
        (tries, unreadable, isGone) = (0, 0, false)
        nudged = true
        pausing?.cancel()
    }

    /// The pane was closed. The server only stops sending then: who reads
    /// its state knows.
    public func close() {
        guard isRunning, !isGone, phase != .over(.closed) else { return }
        isGone = true
        if let watch { Task { await Self.close(watch) } }
    }

    private func reset() {
        (phase, watch, queue) = (.opening, nil, nil)
        (fits, isRetaken, notFitted, unsent, mayType, isGone, nudged) = (false, false, nil, false, false, false, false)
        (tries, unreadable, settled) = (0, 0, nil)
        model.isTyping = false
        keysEnd()
    }

    // One pane of a machine is watched at a time, by the screen that asked
    // last.

    private struct Weak { weak var value: TerminalSession?; init(_ s: TerminalSession) { value = s } }
    private static var front: [String: Weak] = [:]
    private static var all: [Weak] = []

    private static func register(_ s: TerminalSession) { all = all.filter { $0.value != nil && $0.value !== s } + [Weak(s)] }

    /// The one that had to stop for `s` goes on.
    private static func leave(_ s: TerminalSession) {
        all.removeAll { $0.value == nil || $0.value === s }
        guard front[s.machine]?.value === s else { return }
        front[s.machine] = nil
        all.last { $0.value?.machine == s.machine && $0.value?.phase == .over(.elsewhere) }?.value?.again()
    }

    // The size.

    /// What this screen wants of a watch.
    private struct Order: Equatable {
        var fit: TerminalSize?
        var clipboard: Bool
    }
    private var order: Order { Order(fit: fits ? model.room : nil, clipboard: takesClipboard) }
    @ObservationIgnored private var done = Order(fit: nil, clipboard: false)
    @ObservationIgnored private var isArranging = false
    /// The size of the pane once it was fitted.
    @ObservationIgnored private var settled: TerminalSize?

    /// Takes the size of this screen, or gives it back.
    public func fit(_ on: Bool) {
        guard isRunning, on != fits else { return }
        fits = on
        (isRetaken, notFitted) = (false, nil)
        if on { model.showText() }
        arrange()
    }

    /// Takes the size again after the desk did.
    public func fitAgain() {
        guard fits else { return }
        isRetaken = false
        done.fit = nil
        arrange()
    }

    private func arrange() {
        guard !isArranging, watch != nil, order != done else { return }
        isArranging = true
        Task {
            let n = watches
            await settle(n)
            isArranging = false
            // The next watch began meanwhile, or something else was wanted.
            if n != watches || watch != nil && order != done { arrange() }
        }
    }

    private func settle(_ n: Int) async {
        while n == watches, let w = watch, order != done {
            // A turn or the keyboard changes the room in steps, and every
            // one would wrap the lines at the desk anew.
            var next = order
            if done.fit != nil, next.fit != nil {
                repeat {
                    next = order
                    try? await Task.sleep(for: .milliseconds(250))
                } while order != next
                guard n == watches, watch != nil else { return }
                if next == done { return }
            }
            do {
                if let size = next.fit {
                    if size != done.fit { try await take(size, w, n) }
                    if next.clipboard != done.clipboard { try await w.wantClipboard(next.clipboard) }
                } else {
                    settled = nil
                    if next.clipboard != done.clipboard { try await w.wantClipboard(next.clipboard) }
                    if done.fit != nil { try await w.giveBack() }
                }
                if n == watches { done = next }
            } catch {
                guard n == watches, watch != nil else { return }
                if case .refused? = error as? LinkError {
                    fits = false
                    notFitted = error as? LinkError
                }
                // Nobody knows what size the pane has now. A new watch is a
                // passive one, and gives back what this one has taken.
                watch = nil
                keysEnd()
                await Self.close(w)
                return
            }
        }
    }

    /// Gives the pane `size`. The session has the size that is asked for,
    /// and beside others a pane gets a part of it: then more is asked for,
    /// until this pane is as large as the screen.
    private func take(_ size: TerminalSize, _ w: any PaneWatch, _ n: Int) async throws {
        let before = model.size
        settled = nil
        var ask = size
        for _ in 0..<4 {
            let seen = frames
            try await w.fit(cols: ask.cols, rows: ask.rows)
            guard let got = await rest(after: seen, n), n == watches, order.fit == size else { return }
            settled = got
            // The desk's own size: its window was used at the same moment.
            if got == size || got == before { break }
            func more(_ asked: Int, _ got: Int, _ want: Int, _ most: Int) -> Int {
                got == want ? asked : max(want, min(most, Int((Double(asked * want) / Double(max(got, 1))).rounded(.up))))
            }
            let next = TerminalSize(cols: more(ask.cols, got.cols, size.cols, Screen.maxCols), rows: more(ask.rows, got.rows, size.rows, Screen.maxRows))
            if next == ask { break }
            ask = next
        }
        look()
    }

    /// The size of the pane once it has stopped changing.
    private func rest(after seen: Int, _ n: Int) async -> TerminalSize? {
        var last = model.size, still = 0
        for _ in 0..<60 {
            try? await Task.sleep(for: .milliseconds(50))
            if n != watches || watch == nil { return nil }
            if model.size != last || frames == seen { still = 0 } else { still += 1 }
            last = model.size
            if still >= 4 { return last }
        }
        return last
    }

    private func look() {
        let now = fits && settled != nil && model.size != settled
        if now != isRetaken, !isArranging || !now { isRetaken = now }
    }

    // Typing.

    /// Shows the keyboard, the first time after `confirm`.
    public func type(_ confirm: () async -> Bool) async {
        guard isRunning, phase == .live else { return }
        if !mayType {
            let run = runs
            guard await confirm(), runs == run, isRunning, phase == .live else { return }
            mayType = true
        }
        unsent = false
        model.isTyping = true
        model.showEnd()
    }

    private func take(_ input: TerminalInput) {
        if case .scroll = input {
            if watch != nil { queue?.yield((input, watches)) }
            return
        }
        guard mayType else { return }
        guard watch != nil, takesKeys else { return unsent = true }
        queue?.yield((input, watches))
    }

    private func pass(_ input: TerminalInput, _ n: Int) async {
        var sent = false
        // A key for the program that was seen is not for the one that may
        // be there after a break.
        if n == watches, let watch { sent = (try? await watch.send(input)) != nil }
        if case .scroll = input { return }
        if unsent == sent { unsent = !sent }
    }
}
