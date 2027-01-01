import Foundation
import UserNotifications
import WidgetKit
import Wire
import os

/// Decrypts a notification (docs/mobile-protocol.md, section 9): it shows
/// what a paired machine signed for this phone, once, and otherwise a
/// sentence of its own, and keeps nothing (`PushShown`). Nothing of the
/// notification as it came is ever handed on. How much is shown is the
/// user's choice, in the app group. iOS calls it on threads of its own: all
/// it holds is `pending`, behind a lock.
final class NotificationService: UNNotificationServiceExtension, @unchecked Sendable {
    /// Who waits for the notification. iOS calls `serviceExtensionTimeWillExpire`
    /// on another thread, and the handler may be called once only.
    private let pending = OSAllocatedUnfairLock<((UNNotificationContent) -> Void)?>(uncheckedState: nil)

    override func didReceive(_ request: UNNotificationRequest, withContentHandler contentHandler: @escaping (UNNotificationContent) -> Void) {
        pending.withLockUnchecked { $0 = contentHandler }
        let shown: PushShown
        do {
            shown = try PushShown(
                opening: request.content.userInfo, vault: PushVault(group: Identifiers.keychainGroup),
                directory: FileManager.default.containerURL(forSecurityApplicationGroupIdentifier: Identifiers.appGroup))
        } catch {
            // Never what was in it: only that it stays generic, and why.
            Logger(subsystem: "devtools", category: "push").notice("not opened: \(String(describing: type(of: error)), privacy: .public)")
            finish(Self.content(.generic))
            return
        }
        // Its numbers are in the app group now.
        WidgetCenter.shared.reloadTimelines(ofKind: PushInbox.widget)
        let content = Self.content(shown)
        guard let notice = shown.notice, !notice.buttons.isEmpty else {
            finish(content)
            return
        }
        let ready = Ready(content: content, category: Self.category(notice))
        // The words of the buttons are those of a category, which has to be
        // known before the notification is shown.
        UNUserNotificationCenter.current().getNotificationCategories { [self] known in
            let center = UNUserNotificationCenter.current()
            center.setNotificationCategories(Self.adding(ready.category, to: known))
            // Setting has no end that is told; once they can be read back,
            // they are in place.
            center.getNotificationCategories { [self] now in
                if now.contains(where: { $0.identifier == ready.category.identifier }) {
                    ready.content.categoryIdentifier = ready.category.identifier
                }
                finish(ready.content)
            }
        }
    }

    override func serviceExtensionTimeWillExpire() {
        finish(Self.content(.generic))
    }

    /// The notification itself, made anew.
    private static func content(_ shown: PushShown) -> UNMutableNotificationContent {
        let content = UNMutableNotificationContent()
        content.title = shown.title
        content.subtitle = shown.subtitle
        content.body = shown.body
        content.threadIdentifier = shown.thread
        content.badge = shown.badge.map { NSNumber(value: $0) }
        content.sound = .default
        content.userInfo = shown.userInfo
        return content
    }

    private func finish(_ content: UNNotificationContent) {
        let handler = pending.withLockUnchecked { p in
            defer { p = nil }
            return p
        }
        handler?(content)
    }

    /// Used by one callback after the other.
    private struct Ready: @unchecked Sendable {
        let content: UNMutableNotificationContent
        let category: UNNotificationCategory
    }

    /// The buttons of this notification. Each opens the app, which asks for
    /// Face ID and only then sends the answer: nothing is sent from here.
    private static func category(_ notice: PushNotice) -> UNNotificationCategory {
        var actions: [UNNotificationAction] = notice.buttons.enumerated().map { i, label in
            UNNotificationAction(identifier: PushNotice.optionAction(i), title: label, options: [.foreground])
        }
        if notice.reply {
            actions.append(
                UNTextInputNotificationAction(
                    identifier: PushNotice.replyAction, title: "Reply…", options: [.foreground], icon: UNNotificationActionIcon(systemImageName: "arrow.up"),
                    textInputButtonTitle: "Answer", textInputPlaceholder: "Your own words"))
        }
        return UNNotificationCategory(identifier: notice.category, actions: actions, intentIdentifiers: [])
    }

    /// How many sets of buttons are kept, for the notifications that are
    /// still there. A notification whose set is gone opens the app.
    private static let maxCategories = 24

    private static func adding(_ new: UNNotificationCategory, to known: Set<UNNotificationCategory>) -> Set<UNNotificationCategory> {
        var all = known.filter { $0.identifier != new.identifier }
        let ours = all.filter { $0.identifier.hasPrefix(PushNotice.categoryPrefix) }
        // They have no age: which ones go is left to chance.
        for old in ours.prefix(max(0, ours.count + 1 - maxCategories)) { all.remove(old) }
        all.insert(new)
        return all
    }
}
