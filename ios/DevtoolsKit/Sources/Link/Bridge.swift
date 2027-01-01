import Foundation
import Synchronization
import Wire

// What only a bridge says; the messages with a meaning of their own are in
// Wire/Server.swift. internal/proto explains each.

private struct Empty: Message { init() {} }
private struct Refuse: Message {
    @Field var code: String
    @Field var text: String
}
private struct CatalogItems: Message { @Field var items: [CatalogEntry] }
private struct CatalogGit: Message {
    @Field var path: String
    var git = GitStatus()
}
private struct CatalogFailure: Message {
    @Field var path: String
    @Field var text: String
}
private struct InputKey: Message {
    @Field var pane: String
    @Field var key: String
    @Field var mod: Int
    @Field var text: String
}
private struct InputPaste: Message {
    @Field var pane: String
    @Field var text: String
    @Field var more: Bool
}
private struct PaneScroll: Message {
    @Field var pane: String
    var top: Int64?
}
private struct ClipboardEvent: Message {
    @Field var pane: String
    @Field var data: Data
}

/// The connection to the server of a machine, over the bridge. It holds the
/// state of the server and the one pane that is watched.
actor Bridge {
    nonisolated let welcome: ServerWelcome
    private nonisolated let port: MessagePort
    private var state: ServerState?
    /// A `state.get` is on its way: deltas are of no use until it is there.
    private var refreshing = false
    private var catalogs: [UInt64: AsyncThrowingStream<CatalogUpdate, any Error>.Continuation] = [:]
    private var watch: Watch?

    /// The pane that is watched, and how far that has come.
    private struct Watch {
        let pane: WatchedPane
        /// The `view.set` whose `view.ok` is still to come. Frames before it
        /// are of an earlier view.
        var starting: UInt64?
        var started: OneShot<Void>?
        var pieces: Frame?
        /// The next frame has to be whole: one was lost.
        var lost = false
    }

    /// The server pings, and so does the app, every 5 s. A connection that
    /// brings nothing for `silence` is dead; one that does, but nothing of
    /// the server for `stuck`, is of no use either.
    static let ping: Duration = .seconds(5), silence: Duration = .seconds(15), stuck: Duration = .seconds(60)
    static let patience: Duration = .seconds(60)
    /// `input.paste.text` in one message (proto.MaxPaste).
    static let maxPaste = 256 << 10

    static let caps: [Capability] = [
        .catalog, .agents, .viewPassive, "stateget", "tree", "zoom", "ai-hosts", "ai-index",
    ]

    /// Opens the bridge and says hello. Throws `phone` with "no-server"
    /// while no server runs there, `refused` when the server does not take
    /// this app, and what PhoneChannel.open throws.
    static func open(on connection: SSHConnection) async throws -> Bridge {
        let channel = try await PhoneChannel.open("bridge", on: connection, bridge: true)
        let timer = after(PhoneChannel.patience) { channel.close() }
        defer { timer.cancel() }
        do {
            let hello = ServerHello.with {
                $0.version = appVersion
                $0.caps = caps
            }
            try await channel.exec.write(encode(hello, type: ServerHello.type, id: nil))
            while let message = try await channel.next() {
                switch message.type {
                case ServerWelcome.type: return Bridge(channel, try message.decode())
                case "refuse":
                    let r = try message.decode(Refuse.self)
                    throw LinkError.refused(code: r.code, text: r.text)
                default: continue
                }
            }
            throw LinkError.notReachable
        } catch {
            channel.close()
            throw error
        }
    }

    private init(_ channel: PhoneChannel, _ welcome: ServerWelcome) {
        port = MessagePort(channel)
        self.welcome = welcome
    }

    nonisolated func has(_ cap: Capability) -> Bool { welcome.caps.contains(cap) }

    /// Reads until the bridge ends, and gives the state after every change.
    /// True when the machine had fallen silent: its connection is then dead,
    /// whatever ssh says.
    func run(_ changed: @escaping @Sendable (ServerState) async -> Void) async -> Bool {
        let silent = OneShot<Void>()
        let pinger = Task { [port] in
            while !Task.isCancelled {
                try? await Task.sleep(for: Self.ping)
                if Task.isCancelled { return }
                let exec = port.channel.exec
                if exec.connection.silence > Self.silence || exec.pulse.silence > Self.stuck {
                    silent.resolve(.success(()))
                    port.channel.close()
                    return
                }
                try? port.notify(Empty(), type: "ping")
            }
        }
        defer { pinger.cancel() }
        // The end of the bridge is the same whether the server sent
        // something that is no message or nothing more: a new one is opened.
        try? await port.run { message in
            if let state = await self.take(message) { await changed(state) }
        }
        end()
        return silent.isResolved
    }

    nonisolated func close() { port.channel.close() }

    private func end() {
        for c in catalogs.values { c.finish(throwing: LinkError.notReachable) }
        catalogs = [:]
        endWatch(.notReachable)
    }

    nonisolated func ask<R: WireRequest>(_ request: R) async throws -> R.Reply {
        try await port.ask(request, within: Self.patience)
    }

    /// One message, and the state when it changed that.
    private func take(_ message: Envelope) -> ServerState? {
        if let id = message.id, let catalog = catalogs[id] {
            take(message, for: catalog, id)
            return nil
        }
        if let id = message.id, watch?.starting == id {
            shown(message)
            return nil
        }
        switch message.type {
        case StateSnapshot.type:
            guard let s = try? message.decode(StateSnapshot.self) else { return refresh() }
            refreshing = false
            state = ServerState(s)
            return state
        case StateDelta.type:
            // One that came between the request for the snapshot and the
            // snapshot is in that already.
            guard !refreshing, var s = state, let d = try? message.decode(StateDelta.self) else { return nil }
            if d.rev <= s.rev { return nil }
            guard s.apply(d) else { return refresh() }
            state = s
            return s
        case Frame.type:
            if let f = try? message.decode(Frame.self) { take(f) }
        case "event.clipboard":
            if let c = try? message.decode(ClipboardEvent.self), let w = watch, w.starting == nil, w.pane.pane == c.pane {
                w.pane.copied(c.data)
            }
        case "view.ended": endWatch(nil)
        default: break
        }
        return nil
    }

    private func refresh() -> ServerState? {
        refreshing = (try? port.post(Empty(), type: "state.get")) != nil
        return nil
    }

    // The catalog.

    func catalog() -> AsyncThrowingStream<CatalogUpdate, any Error> {
        let (stream, c) = AsyncThrowingStream.makeStream(of: CatalogUpdate.self)
        guard has(.catalog), let id = try? port.post(Empty(), type: "catalog.watch") else {
            c.finish(throwing: has(.catalog) ? LinkError.notSent : .refused(code: "unsupported", text: ""))
            return stream
        }
        // The server has one per connection: a new one ends the last.
        for old in catalogs.values { old.finish() }
        catalogs = [id: c]
        c.onTermination = { [weak self] why in
            guard case .cancelled = why else { return }
            Task { await self?.stopCatalog(id) }
        }
        return stream
    }

    private func stopCatalog(_ id: UInt64) {
        guard catalogs.removeValue(forKey: id) != nil else { return }
        try? port.notify(Empty(), type: "catalog.stop", id: id)
    }

    private func take(_ message: Envelope, for catalog: AsyncThrowingStream<CatalogUpdate, any Error>.Continuation, _ id: UInt64) {
        do {
            switch message.type {
            case "catalog.item": catalog.yield(.entries(try message.decode(CatalogItems.self).items))
            case "catalog.git":
                let g = try message.decode(CatalogGit.self)
                catalog.yield(.git(path: g.path, g.git))
            case "catalog.error":
                let e = try message.decode(CatalogFailure.self)
                catalog.yield(.failed(path: e.path, text: e.text))
            case "catalog.done":
                catalogs[id] = nil
                catalog.finish()
            default:
                if let e = message.refusal { throw e }
            }
        } catch {
            catalogs[id] = nil
            catalog.finish(throwing: error)
        }
    }

    // The watched pane.

    /// Shows `pane` passively and gives it once the server does.
    func watch(session: String, pane: String) async throws -> WatchedPane {
        guard has(.viewPassive) else { throw LinkError.refused(code: "unsupported", text: "") }
        endWatch(nil)
        let watched = WatchedPane(bridge: self, session: session, pane: pane)
        let started = OneShot<Void>()
        watch = Watch(pane: watched)
        try view(of: watched, passive(watched), started: started)
        let timer = after(PhoneChannel.patience) { started.resolve(.failure(LinkError.replyLost)) }
        defer { timer.cancel() }
        do {
            try await started.value(cancelled: .replyLost)
        } catch {
            if watch?.pane === watched { leave(watched) }
            throw error
        }
        return watched
    }

    private func passive(_ w: WatchedPane) -> ViewSet {
        .with {
            $0.session = w.session
            $0.pane = w.pane
            $0.passive = true
            $0.clipboard = w.wantsClipboard
        }
    }

    /// Sends a `view.set` for the pane; its frames count from the reply on.
    /// The first frame after it is whole.
    fileprivate func view(of w: WatchedPane, _ set: ViewSet, started: OneShot<Void>? = nil) throws {
        guard watch?.pane === w else { throw LinkError.notSent }
        // An earlier one that is still to be answered is done with.
        watch?.started?.resolve(.failure(LinkError.notSent))
        watch?.starting = try port.post(set, type: ViewSet.type)
        watch?.started = started
        watch?.pieces = nil
        watch?.lost = false
    }

    fileprivate func again(_ w: WatchedPane, fit: (cols: Int, rows: Int)?) async throws {
        let done = OneShot<Void>()
        var set = passive(w)
        if let fit {
            set.passive = false
            set.clipboard = false
            set.cols = fit.cols
            set.rows = fit.rows
        }
        try view(of: w, set, started: done)
        let timer = after(PhoneChannel.patience) { done.resolve(.failure(LinkError.replyLost)) }
        defer { timer.cancel() }
        try await done.value(cancelled: .replyLost)
    }

    private func shown(_ message: Envelope) {
        let started = watch?.started
        watch?.starting = nil
        watch?.started = nil
        if let e = message.refusal {
            started?.resolve(.failure(e))
            // The server goes on with the view it had, which may be a pane
            // in the size of this screen: nobody here knows of it any more,
            // so it has to end there too.
            endWatch(e)
            clearView()
        } else {
            started?.resolve(.success(()))
        }
    }

    private func take(_ f: Frame) {
        guard let w = watch, w.starting == nil, w.pane.pane == f.pane, !w.lost else { return }
        var whole = f
        if var p = w.pieces {
            guard p.seq == f.seq else { return again() }
            // A later piece brings the rest of the rows, and the last one
            // the cursor and the modes that count.
            p.lines.append(contentsOf: f.lines)
            whole.lines = p.lines
        }
        if f.more {
            watch?.pieces = whole
            return
        }
        watch?.pieces = nil
        if !w.pane.show(whole) { again() }
    }

    /// The screen draws more slowly than the frames come, or one of them is
    /// lost. A frame says what changed since the last, so all of it has to
    /// be shown again.
    private func again() {
        guard let w = watch?.pane else { return }
        watch?.lost = true
        Task {
            try? await Task.sleep(for: .milliseconds(300))
            guard self.watch?.pane === w, self.watch?.lost == true else { return }
            try? self.view(of: w, w.view ?? self.passive(w))
        }
    }

    fileprivate func input(_ w: WatchedPane, _ input: TerminalInput) throws {
        guard watch?.pane === w else { throw LinkError.notSent }
        switch input {
        case .key(let key, let modifiers, let text):
            try port.notify(.with { $0.pane = w.pane; $0.key = key; $0.mod = modifiers; $0.text = text } as InputKey, type: "input.key")
        case .paste(let text):
            let pieces = split(text, Self.maxPaste)
            for (i, piece) in pieces.enumerated() {
                try port.notify(.with { $0.pane = w.pane; $0.text = piece; $0.more = i < pieces.count - 1 } as InputPaste, type: "input.paste")
            }
        case .scroll(let top):
            try port.notify(.with { $0.pane = w.pane; $0.top = top } as PaneScroll, type: "pane.scroll")
        }
    }

    fileprivate func leave(_ w: WatchedPane) {
        guard watch?.pane === w else { return }
        endWatch(nil)
        clearView()
    }

    /// Nothing is shown any more, and the desk has its size again.
    private func clearView() { try? port.notify(Empty(), type: "view.clear") }

    private func endWatch(_ error: LinkError?) {
        watch?.started?.resolve(.failure(error ?? .notSent))
        watch?.pane.end()
        watch = nil
    }
}

/// `text` in pieces of at most `most` bytes, none of which cuts a character.
func split(_ text: String, _ most: Int) -> [String] {
    var out: [String] = [], piece = "", held = 0
    for c in text.unicodeScalars {
        let n = UTF8.width(c)
        if held + n > most {
            out.append(piece)
            piece = ""
            held = 0
        }
        piece.unicodeScalars.append(c)
        held += n
    }
    return out + (piece.isEmpty ? [] : [piece])
}

let appVersion = Bundle.main.object(forInfoDictionaryKey: "CFBundleShortVersionString") as? String ?? "0"

/// A pane that is watched, until it is closed or another one is.
final class WatchedPane: PaneWatch {
    let session: String
    let pane: String
    let frames: AsyncStream<Frame>
    let clipboard: AsyncStream<Data>
    private let bridge: Bridge
    private let framesIn: AsyncStream<Frame>.Continuation
    private let clipboardIn: AsyncStream<Data>.Continuation
    private struct State {
        var clipboard = false
        var fit: ViewSet?
    }
    private let state = Mutex(State())

    /// How many frames wait for the screen before they are given up for a
    /// new whole one.
    static let depth = 128

    init(bridge: Bridge, session: String, pane: String) {
        self.bridge = bridge
        self.session = session
        self.pane = pane
        (frames, framesIn) = AsyncStream.makeStream(bufferingPolicy: .bufferingOldest(Self.depth))
        (clipboard, clipboardIn) = AsyncStream.makeStream(bufferingPolicy: .bufferingNewest(1))
    }

    var wantsClipboard: Bool { state.withLock { $0.clipboard } }
    /// The ordinary view, while the pane is fit to this screen.
    var view: ViewSet? { state.withLock { $0.fit } }

    /// False when the frame was not taken.
    func show(_ f: Frame) -> Bool {
        if case .dropped = framesIn.yield(f) { return false }
        return true
    }
    func copied(_ d: Data) { clipboardIn.yield(d) }
    func end() {
        framesIn.finish()
        clipboardIn.finish()
    }

    func send(_ input: TerminalInput) async throws { try await bridge.input(self, input) }

    func wantClipboard(_ on: Bool) async throws {
        state.withLock { $0.clipboard = on }
        // An ordinary view gets the clipboard as any window does.
        if view == nil { try await bridge.again(self, fit: nil) }
    }

    func fit(cols: Int, rows: Int) async throws {
        state.withLock {
            $0.fit = .with { v in
                v.session = session
                v.pane = pane
                v.cols = cols
                v.rows = rows
            }
        }
        try await bridge.again(self, fit: (cols, rows))
    }

    func giveBack() async throws {
        state.withLock { $0.fit = nil }
        try await bridge.again(self, fit: nil)
    }

    func close() async { await bridge.leave(self) }
}
