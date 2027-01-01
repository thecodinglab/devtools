import Foundation
import Synchronization
import Wire

/// A value that arrives once, from any thread, for one reader. The first
/// `resolve` counts, later ones change nothing.
final class OneShot<Value: Sendable>: Sendable {
    private enum State {
        case empty
        case waiting(CheckedContinuation<Value, any Error>)
        case full(Result<Value, any Error>)
    }
    private let state = Mutex(State.empty)

    @discardableResult
    func resolve(_ result: Result<Value, any Error>) -> Bool {
        let (first, reader): (Bool, CheckedContinuation<Value, any Error>?) = state.withLock { s in
            switch s {
            case .empty:
                s = .full(result)
                return (true, nil)
            case .waiting(let c):
                s = .full(result)
                return (true, c)
            case .full:
                return (false, nil)
            }
        }
        reader?.resume(with: result)
        return first
    }

    var isResolved: Bool {
        state.withLock { if case .full = $0 { true } else { false } }
    }

    /// Waits for the value. A reader that is cancelled gets `cancelled`,
    /// which then is the value.
    func value(cancelled: LinkError) async throws -> Value {
        try await withTaskCancellationHandler {
            try await withCheckedThrowingContinuation { c in
                let now: Result<Value, any Error>? = state.withLock { s in
                    switch s {
                    case .empty:
                        s = .waiting(c)
                        return nil
                    case .full(let r):
                        return r
                    case .waiting:
                        preconditionFailure("a OneShot has one reader")
                    }
                }
                if let now { c.resume(with: now) }
            }
        } onCancel: {
            resolve(.failure(cancelled))
        }
    }
}

/// Runs `late` after `time`, unless it is cancelled before.
func after(_ time: Duration, _ late: @escaping @Sendable () -> Void) -> Task<Void, Never> {
    Task {
        try? await Task.sleep(for: time)
        if !Task.isCancelled { late() }
    }
}

/// So many at once; who comes later waits, in order.
actor Slots {
    private var free: Int
    private var waiting: [(id: Int, turn: OneShot<Void>)] = []
    private var made = 0

    init(_ count: Int) { free = count }

    /// Waits for a slot, which the caller gives back with `leave`. Throws
    /// `notSent` when the task is cancelled first; it then has none.
    func enter() async throws {
        if Task.isCancelled { throw LinkError.notSent }
        if free > 0 {
            free -= 1
            return
        }
        made += 1
        let id = made
        let turn = OneShot<Void>()
        waiting.append((id, turn))
        do {
            try await turn.value(cancelled: .notSent)
        } catch {
            // `leave` takes a turn out before it gives it away, and gives it
            // to the next one when nobody waits for it any more.
            waiting.removeAll { $0.id == id }
            throw error
        }
    }

    func leave() {
        while !waiting.isEmpty {
            if waiting.removeFirst().turn.resolve(.success(())) { return }
        }
        free += 1
    }
}

/// A value and those who follow it. Each gets the present one first and
/// then, when it is slow, the newest `depth` of what came since.
struct Followed<Value: Sendable> {
    private(set) var value: Value
    private let depth: Int
    private var readers: [Int: AsyncStream<Value>.Continuation] = [:]
    private var made = 0

    init(_ value: Value, depth: Int) {
        self.value = value
        self.depth = depth
    }

    mutating func set(_ value: Value) {
        self.value = value
        for r in readers.values { r.yield(value) }
    }

    /// `gone` is called with the number of the reader once it has ended.
    mutating func follow(_ gone: @escaping @Sendable (Int) -> Void) -> AsyncStream<Value> {
        made += 1
        let id = made
        let (stream, c) = AsyncStream.makeStream(of: Value.self, bufferingPolicy: .bufferingNewest(depth))
        c.onTermination = { _ in gone(id) }
        c.yield(value)
        readers[id] = c
        return stream
    }

    mutating func drop(_ id: Int) { readers[id] = nil }
}
