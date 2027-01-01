import Foundation

/// Lets tasks of the main actor wait until something changed. `wait` begins
/// to wait before anything else of the main actor runs, so a condition that
/// was looked at just before cannot become true unseen.
@MainActor
final class Gate {
    private var waiting: [Int: CheckedContinuation<Void, Never>] = [:]
    private var next = 0

    /// Wakes everybody who waits.
    func open() {
        let all = waiting
        waiting = [:]
        for c in all.values { c.resume() }
    }

    /// Returns at the next `open`, after `most`, or when the task is
    /// cancelled.
    func wait(atMost most: Duration) async {
        next += 1
        let id = next
        let timer = Task { [weak self] in
            try? await Task.sleep(for: most)
            if !Task.isCancelled { self?.wake(id) }
        }
        await withTaskCancellationHandler {
            await withCheckedContinuation { c in
                if Task.isCancelled { c.resume() } else { waiting[id] = c }
            }
        } onCancel: {
            Task { @MainActor [weak self] in self?.wake(id) }
        }
        timer.cancel()
    }

    private func wake(_ id: Int) { waiting.removeValue(forKey: id)?.resume() }
}

/// How long the store waits for what. The tests give it less.
struct Pace: Sendable {
    /// Between two looks at the questions of the list. A second question
    /// right after the first changes no status, so nothing else tells.
    var recheck: Duration = .seconds(30)
    /// Before a relay is tried again; doubled up to 16 times.
    var retry: Duration = .seconds(1)
    /// Before a conversation without a host is looked at again by itself.
    var ended: Duration = .seconds(60)
    /// After a message was taken and before it is no longer looked for in
    /// the transcript.
    var echo: Duration = .seconds(2)
    /// How long a call whose reply was lost waits for the machine.
    var reconnect: Duration = .seconds(30)
    /// How long an answer may take until it is on its way: later it would
    /// come as a surprise.
    var answer: Duration = .seconds(20)
    /// How long leaving the app waits for a push.set that is under way.
    var lastWord: Duration = .seconds(3)
    /// Between two writes of a cache that changes.
    var save: Duration = .seconds(5)
}
