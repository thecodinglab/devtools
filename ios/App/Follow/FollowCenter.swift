import ActivityKit
import Foundation
import Wire
import os

/// The Live Activities of this app as iOS runs them: `SystemFollowCenter`,
/// or a stand-in in the checks.
@MainActor
protocol FollowCenter: AnyObject {
    /// Whether the user lets this app have any.
    var allowed: Bool { get }
    /// All that are on the screen still, also those that are over.
    var runs: [FollowRun] { get }
    /// Called when a token came or changed, and when one is over.
    var onChange: () -> Void { get set }
    func start(_ attributes: FollowAttributes, _ state: Wire.ActivityState) throws
    func update(_ id: String, _ state: Wire.ActivityState) async
    /// Takes it off the screen at once.
    func end(_ id: String) async
}

struct FollowRun: Hashable {
    var attributes: FollowAttributes
    var state: Wire.ActivityState
    /// Where Apple delivers its updates, in hex, once iOS gave it.
    var token: String?
    /// iOS, or the machine, has ended it: nothing moves it any more.
    var isOver: Bool
}

extension FollowAttributes: Hashable {
    static func == (a: Self, b: Self) -> Bool { a.id == b.id }
    func hash(into h: inout Hasher) { h.combine(id) }
}

@MainActor
final class SystemFollowCenter: FollowCenter {
    var onChange: () -> Void = {}
    /// False in the demo, which has no machine that could use a token and
    /// asks Apple for none.
    private let pushes: Bool
    private var watched: [String: [Task<Void, Never>]] = [:]
    private typealias Run = Activity<FollowAttributes>

    init(pushes: Bool) { self.pushes = pushes }

    var allowed: Bool { ActivityAuthorizationInfo().areActivitiesEnabled }

    var runs: [FollowRun] {
        let all = Run.activities.filter { $0.activityState != .dismissed }
        for a in all where watched[a.id] == nil { watch(a) }
        return all.map { a in
            let over = a.activityState == .ended
            return FollowRun(attributes: a.attributes, state: a.content.state, token: a.pushToken?.hex, isOver: over)
        }
    }

    func start(_ attributes: FollowAttributes, _ state: Wire.ActivityState) throws {
        watch(try Run.request(attributes: attributes, content: content(state), pushType: pushes ? .token : nil))
    }

    func update(_ id: String, _ state: Wire.ActivityState) async {
        await Self.update(id, content(state))
    }

    func end(_ id: String) async {
        await Self.end(id)
    }

    nonisolated private static func update(_ id: String, _ content: ActivityContent<Wire.ActivityState>) async {
        for a in Activity<FollowAttributes>.activities where a.attributes.id == id { await a.update(content) }
    }

    nonisolated private static func end(_ id: String) async {
        for a in Activity<FollowAttributes>.activities where a.attributes.id == id { await a.end(nil, dismissalPolicy: .immediate) }
    }

    private func content(_ state: Wire.ActivityState) -> ActivityContent<Wire.ActivityState> {
        ActivityContent(state: state, staleDate: Date(timeIntervalSinceNow: FollowAttributes.staleAfter))
    }

    private func watch(_ a: Run) {
        let id = a.id
        watched[id] = [
            Task { [weak self] in for await _ in a.pushTokenUpdates { self?.onChange() } },
            Task { [weak self] in
                for await s in a.activityStateUpdates {
                    self?.onChange()
                    if s == .dismissed { break }
                }
                self?.watched.removeValue(forKey: id)?.forEach { $0.cancel() }
            },
        ]
    }
}

extension Data {
    fileprivate var hex: String { map { String(format: "%02x", $0) }.joined() }
}
