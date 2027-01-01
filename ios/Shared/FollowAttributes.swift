import ActivityKit
import Foundation
import Wire

/// The Live Activity of one conversation. The attributes stay on the phone;
/// only the state comes through Apple (docs/mobile-protocol.md, section 9).
/// They are on the Lock Screen for anybody to read, so they do not have the
/// conversation's title: a machine makes that of the user's own first words.
struct FollowAttributes: ActivityAttributes {
    typealias ContentState = Wire.ActivityState

    /// The activity's own: random, and all of it that a machine and Apple
    /// hear (PushActivity.id).
    var id: String
    /// When it was started: iOS ends it `limit` later.
    var started: Date
    var machine: String
    var conversation: String
    /// "" when it is not known.
    var project: String

    /// How long iOS lets an activity run.
    static let limit: TimeInterval = 8 * 60 * 60
    /// A state that is older is no longer shown as if it were so. The
    /// machine says a working one again every 20 minutes
    /// (phonewire.StaleSeconds, RefreshSeconds).
    static let staleAfter: TimeInterval = 30 * 60
}
