import Foundation
import Synchronization
import Wire

/// Requests and their replies on a channel that both sides speak on. One
/// task runs `run`, which passes every message that is not the reply to an
/// `ask` to its reader, in the order they came; anybody may ask.
final class MessagePort: Sendable {
    private struct State {
        var last: UInt64 = 0
        var asked: [UInt64: OneShot<Envelope>] = [:]
        var ended = false
    }

    private let state = Mutex(State())
    let channel: PhoneChannel

    init(_ channel: PhoneChannel) { self.channel = channel }

    /// Sends a request and waits for its reply. Throws `refused` for an err,
    /// `notSent` when it did not go out, and `replyLost` when the channel
    /// ended, the time passed or the task was cancelled before the reply.
    /// `late` hears the id of a request that was given up while the channel
    /// goes on.
    func ask<R: WireRequest>(_ request: R, within time: Duration, late: (@Sendable (UInt64) -> Void)? = nil) async throws -> R.Reply {
        let reply = OneShot<Envelope>()
        let id = try send(request, type: R.type, reply: reply)
        let timer = after(time) { reply.resolve(.failure(LinkError.replyLost)) }
        defer {
            timer.cancel()
            state.withLock { $0.asked[id] = nil }
        }
        do {
            return try await reply.value(cancelled: .replyLost).reply()
        } catch LinkError.replyLost {
            if !state.withLock({ $0.ended }) { late?(id) }
            throw LinkError.replyLost
        }
    }

    /// Sends a request whose reply the reader of `run` gets, in its place
    /// among the other messages; gives its id.
    @discardableResult
    func post<M: Message>(_ message: M, type: String) throws -> UInt64 {
        try send(message, type: type, reply: nil)
    }

    /// Sends a message that has no reply, with the id of an earlier request
    /// where it is about one.
    func notify<M: Message>(_ message: M, type: String, id: UInt64? = nil) throws {
        let data = try encode(message, type: type, id: id)
        guard !state.withLock({ $0.ended }) else { throw LinkError.notSent }
        channel.exec.post(data) { _ in }
    }

    private func send<M: Message>(_ message: M, type: String, reply: OneShot<Envelope>?) throws -> UInt64 {
        let id = state.withLock { s in
            s.last += 1
            return s.last
        }
        let data = try encode(message, type: type, id: id)
        let ended = state.withLock { s in
            if !s.ended, let reply { s.asked[id] = reply }
            return s.ended
        }
        guard !ended else { throw LinkError.notSent }
        channel.exec.post(data) { error in
            if let error { reply?.resolve(.failure(error)) }
        }
        return id
    }

    /// Reads until the channel ends, and then ends every `ask`. Throws
    /// `malformed`, or what `reader` throws; the channel is closed after it.
    func run(_ reader: @Sendable (Envelope) async throws -> Void) async throws {
        defer {
            channel.close()
            let asked = state.withLock { s in
                defer { s.asked = [:] }
                s.ended = true
                return s.asked
            }
            for a in asked.values { a.resolve(.failure(LinkError.replyLost)) }
        }
        while let message = try await channel.next() {
            let asked = state.withLock { s in message.id.flatMap { s.asked.removeValue(forKey: $0) } }
            if let asked {
                asked.resolve(.success(message))
            } else {
                try await reader(message)
            }
        }
    }
}
