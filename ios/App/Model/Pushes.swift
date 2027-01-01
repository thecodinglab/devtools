import Observation
import Store
import Transcript
import UIKit
import UserNotifications
import Wire

/// What is seen of the app from outside, on the side of the app: it asks iOS
/// for notifications and gives the machines the token, keeps the badge, the
/// widgets (Glance) and the Live Activity (Follower), and goes where a tap
/// leads. An answer given in a notification goes out after Face ID
/// (PushReply).
@MainActor
final class Pushes: NSObject {
    static let shared = Pushes()

    private weak var model: AppModel?
    private var token: PushTarget?
    /// Tapped while the app was locked: where it leads, and the tap itself
    /// when an answer was chosen with it.
    private var waiting: (go: (AppModel) -> Void, answer: PushTap?)?
    private weak var observed: AppModel?
    private let glance = Glance()
    private let reply = PushReply()
    private(set) var follower = Follower(SystemFollowCenter(pushes: !isDemo))

    #if DEBUG
        /// Asks nothing of Apple.
        static let isDemo = DemoStage.isAsked
        func use(_ f: Follower) { follower = f }
    #else
        static let isDemo = false
    #endif

    /// iOS gives the token of this start. No Face ID is needed for that, so
    /// the machines have it with the first word of a visit.
    func register() async {
        guard !Self.isDemo else {
            if model?.allowed == nil { model?.allowed = .authorized }
            return
        }
        let status = await UNUserNotificationCenter.current().notificationSettings().authorizationStatus
        model?.allowed = status
        switch status {
        case .authorized, .provisional, .ephemeral: UIApplication.shared.registerForRemoteNotifications()
        default: token = nil; model?.source.pushTarget = nil
        }
    }

    /// Face ID has come; no machine was reached yet.
    func opening(_ m: AppModel) {
        model = m
        if let token { m.source.pushTarget = token }
        follower.opening(m)
    }

    /// The app is open, with what it last knew.
    func opened(_ m: AppModel) {
        model = m
        if !Self.isDemo { readShowsQuestions(m) }
        follower.opened(m)
        observe(m)
        glance.changed(m)
        Task {
            await register()
            await tidy(m, tests: true)
        }
        let tap = waiting
        waiting = nil
        tap?.go(m)
    }

    /// The app is left: what waits now is the badge and what the widgets
    /// count from.
    func left(_ m: AppModel) async {
        glance.keep(m, leaving: true)
        reply.leaving(m)
        await follower.leaving()
    }

    /// Whether the app may notify; asks the user once.
    func ask() async -> Bool {
        let on = (try? await UNUserNotificationCenter.current().requestAuthorization(options: [.alert, .badge, .sound])) ?? false
        await register()
        if on, let model { glance.keep(model, leaving: true) }
        return on
    }

    func forget(_ machine: String) { glance.forget(machine) }

    /// Whether the Lock Screen may show the questions. The extension goes by
    /// the file it shares with the app, so that is written first, and what
    /// the app shows is what it says then. Throws when it was not written.
    func showsQuestions(_ on: Bool, _ m: AppModel) throws {
        defer { readShowsQuestions(m) }
        try glance.showsQuestions(on)
        // What is on the Lock Screen already was written with leave.
        if !on { takeAway() }
        glance.changed(m)
    }

    func readShowsQuestions(_ m: AppModel) {
        guard let on = glance.showsQuestions, m.source.notifications.showsQuestions != on else { return }
        m.source.notifications.showsQuestions = on
    }

    /// Every notification, and the words of the buttons, which iOS keeps.
    private func takeAway() {
        let center = UNUserNotificationCenter.current()
        center.removeAllDeliveredNotifications()
        center.setNotificationCategories([])
    }

    /// Nothing of the user's stays outside the app, and nothing waits for the
    /// next Face ID.
    func erase(_ m: AppModel) async throws {
        waiting = nil
        reply.leaving(m)
        await follower.erase()
        takeAway()
        try await glance.erase()
    }

    /// The rows, the machines and what is followed, again after each change.
    private func observe(_ m: AppModel) {
        guard observed !== m else { return }
        observed = m
        track(m)
    }

    private func track(_ m: AppModel) {
        withObservationTracking {
            _ = m.source.agents
            _ = m.source.machines
            _ = m.source.notifications
        } onChange: { [weak self, weak m] in
            Task { @MainActor in
                guard let self, let m else { return }
                self.track(m)
                self.follower.changed()
                guard m.lock.state == .open else { return }
                self.glance.changed(m)
                await self.tidy(m, tests: false)
            }
        }
    }

    /// Takes away the notifications of every machine the app hears now: the
    /// list says it, and what was answered at the desk no longer waits. Those
    /// of a machine that is not there stay, since the app knows no more.
    private func tidy(_ m: AppModel, tests: Bool) async {
        let center = UNUserNotificationCenter.current()
        let all = await Self.delivered()
        guard m.lock.state == .open else { return }
        let gone = all.filter { n in
            guard let t = n.target else { return true }
            if t.kind == PushKind.test.rawValue { return tests }
            return m.machine(t.machine) == nil || m.isOnline(t.machine)
        }
        if !gone.isEmpty { center.removeDeliveredNotifications(withIdentifiers: gone.map(\.id)) }
    }

    /// None while the keychain does not give the key: it cannot be told then
    /// what they are about.
    nonisolated private static func delivered() async -> [(id: String, target: PushNotice.Target?)] {
        guard let key = try? vault.key() else { return [] }
        return await UNUserNotificationCenter.current().deliveredNotifications().map {
            ($0.request.identifier, PushTap(userInfo: $0.request.content.userInfo, action: "", text: nil, key: key)?.target)
        }
    }

    /// Holds the key with which the extension vouches for where a tap leads.
    nonisolated static let vault = PushVault(group: Identifiers.keychainGroup)

    // Where a tap leads.

    /// Now, or once the app was opened with Face ID.
    private func whenOpen(answer: PushTap? = nil, _ go: @escaping (AppModel) -> Void) {
        guard let model, model.lock.state == .open else {
            waiting = (go, answer)
            return
        }
        go(model)
    }

    func follow(_ tap: PushTap) {
        whenOpen(answer: tap.request == nil ? nil : tap) { [reply] app in
            if let ref = Self.lead(tap, app) { reply.give(tap, to: ref, app) }
        }
    }

    /// Goes where a tap leads; gives the conversation when it is one.
    private static func lead(_ tap: PushTap, _ app: AppModel) -> ConversationRef? {
        // It came to be seen, and leads nowhere.
        if tap.target.kind == PushKind.test.rawValue { return nil }
        guard isPaired(tap.target.machine, app) else { return nil }
        if tap.target.conversation.isEmpty {
            app.wanted = tap.target.pane.isEmpty ? nil : .plain(tap.target.machine + "/" + tap.target.pane)
            return nil
        }
        let ref = ConversationRef(machine: tap.target.machine, conversation: tap.target.conversation)
        app.wanted = .conversation(ref)
        return ref
    }

    /// The app was left before Face ID came. The next Face ID may be days
    /// away and for something else: it still leads to the question, and says
    /// that the answer was not given instead of giving it.
    func wentAway() {
        guard let tap = waiting?.answer else { return }
        waiting = ({ [reply] app in if let ref = Self.lead(tap, app) { reply.wasLeft(tap, ref, app) } }, nil)
    }

    override private init() {
        super.init()
        NotificationCenter.default.addObserver(forName: UIApplication.didEnterBackgroundNotification, object: nil, queue: .main) { [weak self] _ in
            MainActor.assumeIsolated { self?.wentAway() }
        }
    }

    /// A tap on a widget or on the Live Activity.
    func open(_ url: URL) {
        guard let target = GlanceTarget(url) else { return }
        whenOpen { app in
            switch target {
            case .agents: break  // the window goes there itself
            case .conversation(let machine, let id):
                if Self.isPaired(machine, app) { app.wanted = .conversation(ConversationRef(machine: machine, conversation: id)) }
            case .pane(let machine, let id):
                if Self.isPaired(machine, app) { app.wanted = .plain(machine + "/" + id) }
            }
        }
    }

    private static func isPaired(_ machine: String, _ app: AppModel) -> Bool {
        if app.machine(machine) != nil { return true }
        app.alert = .init(title: "Not paired any more", text: "It came from a machine that this \(thisDevice) no longer knows. Nothing was sent.")
        return false
    }

    func registered(_ data: Data) {
        token = .with {
            $0.token = data.map { String(format: "%02x", $0) }.joined()
            $0.environment = PushTarget.ofThisBuild
            $0.topic = Bundle.main.bundleIdentifier ?? ""
        }
        if let model { model.source.pushTarget = token }
    }

    /// While the app is open, its list says it. A test has to be seen all the
    /// same, and so has a word of a machine the app does not reach.
    func shows(_ target: PushNotice.Target?) -> Bool {
        guard let model, model.lock.state == .open, let target, target.kind != PushKind.test.rawValue else { return true }
        return !model.isOnline(target.machine)
    }
}

/// With handlers, not async: UIKit ends the app when it is told on another
/// thread than the main one that a tap was handled.
extension Pushes: UNUserNotificationCenterDelegate {
    nonisolated func userNotificationCenter(_: UNUserNotificationCenter, didReceive response: UNNotificationResponse, withCompletionHandler done: @escaping () -> Void) {
        // nil for one that nobody vouched for: it opens the app and no more.
        let tap = PushTap(
            userInfo: response.notification.request.content.userInfo, action: response.actionIdentifier,
            text: (response as? UNTextInputNotificationResponse)?.userText, key: try? Self.vault.key())
        nonisolated(unsafe) let done = done
        DispatchQueue.main.async {
            if let tap { self.follow(tap) }
            done()
        }
    }

    nonisolated func userNotificationCenter(_: UNUserNotificationCenter, willPresent n: UNNotification, withCompletionHandler done: @escaping (UNNotificationPresentationOptions) -> Void) {
        let target = PushTap(userInfo: n.request.content.userInfo, action: "", text: nil, key: try? Self.vault.key())?.target
        nonisolated(unsafe) let done = done
        DispatchQueue.main.async { done(self.shows(target) ? [.banner, .list, .sound, .badge] : []) }
    }
}

final class AppDelegate: UIResponder, UIApplicationDelegate {
    override func buildMenu(with builder: any UIMenuBuilder) {
        super.buildMenu(with: builder)
        MenuBar.arrange(builder)
    }

    func application(_: UIApplication, didFinishLaunchingWithOptions _: [UIApplication.LaunchOptionsKey: Any]?) -> Bool {
        UNUserNotificationCenter.current().delegate = Pushes.shared
        // Only a phone that was paired has asked for them (`ask`).
        Task { await Pushes.shared.register() }
        #if DEBUG
            GlanceDebug.begin()
        #endif
        // The number of those that wait has the colour of what waits.
        let bar = UITabBarAppearance()
        for item in [bar.stackedLayoutAppearance, bar.inlineLayoutAppearance, bar.compactInlineLayoutAppearance] {
            for state in [item.normal, item.selected] {
                state.badgeBackgroundColor = Palette.signal
                state.badgeTextAttributes = [.foregroundColor: Palette.onFill]
            }
        }
        UITabBar.appearance().standardAppearance = bar
        return true
    }

    func application(_: UIApplication, didRegisterForRemoteNotificationsWithDeviceToken token: Data) { Pushes.shared.registered(token) }
}
