import Foundation
import NIOCore
import NIOSSH
import Synchronization
import Wire

/// When something was last heard. What counts are bytes and not messages: a
/// long message over a slow network takes its time, and the machine is
/// there while it comes.
final class Pulse: Sendable {
    private let last = Mutex(ContinuousClock.now)
    func beat() { last.withLock { $0 = .now } }
    /// How long it has been silent.
    var silence: Duration { ContinuousClock.now - last.withLock { $0 } }
}

/// The input and the output of one command on the machine. One task reads.
/// What was not read yet is bounded: beyond that the machine has to wait.
final class ExecChannel: Sendable {
    private struct State {
        var channel: (any Channel)?
        var chunks: [Data] = []
        var held = 0
        /// The channel is told not to read on.
        var paused = false
        /// Nothing more comes.
        var ended = false
        var closed = false
        var reader: CheckedContinuation<Data?, Never>?
        var status: Int?
    }

    private let state = Mutex(State())
    private let over = OneShot<Void>()
    /// Of the output of the command, and of the whole connection: while
    /// another channel is busy, the bytes of this one wait behind its.
    let pulse = Pulse(), connection: Pulse

    init(connection: Pulse) { self.connection = connection }

    static let maxHeld = 1 << 20

    /// The next bytes, nil at the end of the output, also when the channel
    /// was closed from here. A task that is cancelled closes the channel.
    func read() async -> Data? {
        await withTaskCancellationHandler {
            await withCheckedContinuation { c in
                enum Now { case give(Data?, resume: (any Channel)?), wait }
                let now: Now = state.withLock { s in
                    if !s.chunks.isEmpty {
                        let all = s.chunks.count == 1 ? s.chunks[0] : Data(s.chunks.joined())
                        s.chunks = []
                        s.held = 0
                        defer { s.paused = false }
                        return .give(all, resume: s.paused ? s.channel : nil)
                    }
                    if s.ended { return .give(nil, resume: nil) }
                    precondition(s.reader == nil, "a channel has one reader")
                    s.reader = c
                    return .wait
                }
                guard case .give(let data, let resume) = now else { return }
                if let resume {
                    resume.setOption(ChannelOptions.autoRead, value: true).whenSuccess { resume.read() }
                }
                c.resume(returning: data)
            }
        } onCancel: {
            close()
        }
    }

    /// Hands bytes to the channel, in the order of the calls, and says how
    /// that went: nil when they are on their way, `notSent` when the channel
    /// was closed before, `replyLost` when some of them may have gone.
    func post(_ data: Data, _ done: @escaping @Sendable (LinkError?) -> Void) {
        guard let channel = state.withLock({ $0.closed ? nil : $0.channel }) else {
            done(.notSent)
            return
        }
        let bytes = SSHChannelData(type: .channel, data: .byteBuffer(channel.allocator.buffer(bytes: data)))
        channel.writeAndFlush(bytes).whenComplete { result in
            switch result {
            case .success: done(nil)
            case .failure(ChannelError.ioOnClosedChannel), .failure(ChannelError.alreadyClosed), .failure(ChannelError.outputClosed):
                done(.notSent)
            case .failure: done(.replyLost)
            }
        }
    }

    /// `post`, and waits. It ends when the machine has taken the bytes or
    /// the channel is closed.
    func write(_ data: Data) async throws {
        let sent = OneShot<Void>()
        post(data) { sent.resolve($0.map { .failure($0) } ?? .success(())) }
        try await sent.value(cancelled: .replyLost)
    }

    /// Ends the channel. Bytes that came before can still be read.
    func close() {
        let (channel, reader) = state.withLock { s in
            defer { s.reader = nil }
            s.closed = true
            s.ended = true
            return (s.channel, s.reader)
        }
        reader?.resume(returning: nil)
        channel?.close(promise: nil)
    }

    /// The exit status of the command, once it ended by itself; nil when a
    /// signal or the end of the connection ended it, or when it does not
    /// tell within two seconds.
    func exitStatus() async -> Int? {
        let late = after(.seconds(2)) { [over] in over.resolve(.success(())) }
        defer { late.cancel() }
        try? await over.value(cancelled: .notSent)
        return state.withLock { $0.status }
    }

    // What the handler tells, on the event loop.

    fileprivate func opened(_ channel: any Channel) -> Bool {
        state.withLock { s in
            s.channel = channel
            return !s.closed
        }
    }

    fileprivate func received(_ data: Data) {
        pulse.beat()
        let (reader, pause) = state.withLock { s -> (CheckedContinuation<Data?, Never>?, (any Channel)?) in
            if let r = s.reader {
                s.reader = nil
                return (r, nil)
            }
            s.chunks.append(data)
            s.held += data.count
            guard s.held > Self.maxHeld, !s.paused else { return (nil, nil) }
            s.paused = true
            return (nil, s.channel)
        }
        reader?.resume(returning: data)
        _ = pause?.setOption(ChannelOptions.autoRead, value: false)
    }

    fileprivate func exited(_ status: Int) {
        state.withLock { $0.status = status }
        over.resolve(.success(()))
    }

    fileprivate func endOfOutput() {
        let reader = state.withLock { s in
            defer { s.reader = nil }
            s.ended = true
            return s.reader
        }
        reader?.resume(returning: nil)
    }

    fileprivate func gone() {
        state.withLock { $0.closed = true }
        endOfOutput()
        over.resolve(.success(()))
    }
}

/// Starts the command once the channel is open, and passes what comes to
/// its ExecChannel. What the command writes to its standard error is not
/// for the app.
final class ExecHandler: ChannelInboundHandler {
    typealias InboundIn = SSHChannelData

    private let exec: ExecChannel
    private let command: String
    private let opened: OneShot<Void>

    init(_ exec: ExecChannel, command: String, opened: OneShot<Void>) {
        self.exec = exec
        self.command = command
        self.opened = opened
    }

    func channelActive(context: ChannelHandlerContext) {
        guard exec.opened(context.channel) else {
            context.close(promise: nil)
            return
        }
        // Without a reply: a machine that refuses it closes the channel,
        // which is heard as well.
        context.triggerUserOutboundEvent(SSHChannelRequestEvent.ExecRequest(command: command, wantReply: false), promise: nil)
        opened.resolve(.success(()))
        context.fireChannelActive()
    }

    func channelRead(context: ChannelHandlerContext, data: NIOAny) {
        let data = unwrapInboundIn(data)
        guard data.type == .channel, case .byteBuffer(let bytes) = data.data, bytes.readableBytes > 0 else { return }
        exec.received(Data(bytes.readableBytesView))
    }

    func userInboundEventTriggered(context: ChannelHandlerContext, event: Any) {
        switch event {
        case ChannelEvent.inputClosed: exec.endOfOutput()
        case let e as SSHChannelRequestEvent.ExitStatus: exec.exited(e.exitStatus)
        default: break
        }
        context.fireUserInboundEventTriggered(event)
    }

    func channelInactive(context: ChannelHandlerContext) {
        exec.gone()
        context.fireChannelInactive()
    }

    func errorCaught(context: ChannelHandlerContext, error: any Error) {
        context.close(promise: nil)
    }

    func handlerRemoved(context: ChannelHandlerContext) {
        // Also when the channel never became active.
        opened.resolve(.failure(LinkError.notSent))
        exec.gone()
    }
}
