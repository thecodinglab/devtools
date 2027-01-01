import Foundation
import Link
import Observation
import Store
import SwiftUI
import Transcript
import UserNotifications
import Wire

/// What the windows of the app share: the data, the lock, and what the user
/// has begun and not sent, which survives scrolling and going elsewhere but
/// not the end of the app.
@MainActor
@Observable
final class AppModel {
    let source: any DataSource
    let lock: AppLock
    /// The time the screens count from; it moves every few seconds.
    private(set) var now: Date
    var drafts: [ConversationRef: Draft] = [:]
    /// The last words the app has for something that went wrong, shown once.
    var alert: Problem?
    /// Where the next window goes once the app is open.
    var wanted: Route?
    /// What was answered here lately, for the list to show how it went on.
    private(set) var given: [ConversationRef: Given] = [:]

    /// What iOS lets the app notify of, nil until it was asked.
    var allowed: UNAuthorizationStatus?
    /// Why the list of machines could not be read, "" once it was. It is
    /// there: the app neither shows an empty one nor writes over it.
    private(set) var unread = ""

    private var forms: [String: RequestForm] = [:]
    @ObservationIgnored private var keys: DeviceKeys?
    @ObservationIgnored private var list: PairedList?
    @ObservationIgnored private var timer: Timer?

    struct Draft: Equatable {
        var text = ""
        var photos: [Photo] = []
        var isEmpty: Bool { text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty && photos.isEmpty }

        /// A message that was taken back to change it goes before what is
        /// written already: neither is lost, and the first stays first.
        mutating func putBefore(_ text: String, _ photos: [Photo]) {
            let rest = self.text.trimmingCharacters(in: .whitespacesAndNewlines)
            self.text = rest.isEmpty ? text : text.isEmpty ? self.text : text + "\n\n" + self.text
            self.photos = photos + self.photos
        }
    }

    struct Problem: Identifiable, Equatable {
        let id = UUID()
        var title: String
        var text: String
        /// Does it once more, where that is safe.
        var again: (@MainActor () -> Void)?
        static func == (a: Self, b: Self) -> Bool { a.id == b.id }
    }

    struct Given: Equatable {
        var question: String
        var answer: String
        var at: Date
    }

    /// Over the machines this phone is paired with.
    static func live() -> AppModel {
        let vault = PushVault(group: Identifiers.keychainGroup)
        let keys = DeviceKeys(group: Identifiers.privateKeychainGroup, vault: vault)
        let list = PairedList(vault: vault)
        let directory = URL.applicationSupportDirectory.appending(path: "devtools")
        let version = "\(Bundle.main.infoDictionary?["CFBundleShortVersionString"] ?? "0") (\(Bundle.main.infoDictionary?["CFBundleVersion"] ?? "0"))"
        let source = LiveSource(directory: directory, machines: list.machines) { SSHLink($0, keys: keys) } pairing: {
            // Without its keys the pairing fails at its first step and says why.
            let halves = try? keys.publicKeys()
            return SSHPairing(keys: keys, sshKey: halves?.ssh ?? Data(), pushKey: halves?.push ?? Data(), appVersion: version)
        }
        // One that could not be read has something in it, as far as anybody
        // knows.
        weak var model: AppModel?
        let m = AppModel(source: source, lock: AppLock(keys: keys) { !source.paired.isEmpty || model?.unread.isEmpty == false })
        model = m
        // The lock closes at once, the visit ends after a wait for iOS.
        source.isOpen = { [weak m] in m?.lock.state == .open }
        m.keys = keys
        m.took(list)
        m.lock.onOpen = { [unowned m] in
            if !m.unread.isEmpty { m.readMachines() }
            Pushes.shared.opening(m)
            await source.unlock()
            // The app may have been left meanwhile. What waits for Face ID
            // waits for the next one then.
            if m.lock.state == .open { Pushes.shared.opened(m) }
        }
        m.lock.onErase = { [unowned m] in try await m.erase() }
        m.lock.onClose = { [unowned m] in
            await Pushes.shared.left(m)
            // The user may be back already.
            if m.lock.state != .open { await source.lock() }
        }
        return m
    }

    /// `at` stops the clock, for the demo.
    init(source: any DataSource, lock: AppLock, at: Date? = nil) {
        self.source = source
        self.lock = lock
        now = at ?? Date()
        lock.onOpen = { [unowned self] in Pushes.shared.opening(self); Pushes.shared.opened(self) }
        lock.onClose = { [unowned self] in await Pushes.shared.left(self) }
        guard at == nil else { return }
        timer = Timer.scheduledTimer(withTimeInterval: 10, repeats: true) { [weak self] _ in
            MainActor.assumeIsolated { self?.now = Date() }
        }
    }

    // Machines.

    func machine(_ id: String) -> MachineRow? { source.machines.first { $0.id == id } }
    func name(_ id: String) -> String { machine(id)?.name ?? "the machine" }
    func isOnline(_ id: String) -> Bool { machine(id)?.reach == .online }

    /// No machine answers, and none is being dialled.
    var offline: Bool {
        !source.machines.isEmpty && source.machines.allSatisfy {
            switch $0.reach {
            case .online, .connecting: false
            default: true
            }
        }
    }

    /// Whether the machine has a method of `devtools phone call`. One that is
    /// not connected is given the benefit of the doubt.
    func can(_ machine: String, _ method: String) -> Bool {
        guard let info = self.machine(machine)?.info else { return true }
        return info.methods.contains(method)
    }

    /// Keeps a machine that was just paired, but never without a face: it
    /// trusts the machine from then on, and what is kept needs the lock.
    func add(_ m: PairedMachine) throws {
        guard lock.isProven else { throw LinkError.locked }
        source.add(m)
        keepMachines()
        lock.drawCovers()
    }

    /// Everything of the user's goes, on the disk, in memory and outside the
    /// app, and the keys last: until then the app stays as locked as it was
    /// (AppLock.startOver).
    private func erase() async throws {
        guard let keys, let live = source as? LiveSource else { return }
        try await Pushes.shared.erase(self)
        try await live.erase()
        Windows.shared.erase()
        (drafts, forms, given, alert, wanted) = ([:], [:], [:], nil, nil)
        try keys.renew()
        // One may have come in between, for the keys of before.
        try? await Pushes.shared.erase(self)
        readMachines()
    }

    func forget(_ machine: String) {
        source.forget(machine: machine)
        Pushes.shared.forget(machine)
        keepMachines()
    }

    private func keepMachines() {
        guard list != nil, let live = source as? LiveSource else { return }
        do { try list?.set(live.paired) } catch { report("The machine could not be kept", error) }
    }

    private func took(_ l: PairedList) {
        list = l
        unread = l.trouble.map { ($0 as? KeychainError).map { "iOS did not give it out (\($0.status))." } ?? "It is not in a form this version of the app can read." } ?? ""
        for m in l.machines { source.add(m) }
    }

    /// Reads the list of machines once more.
    func readMachines() {
        guard var l = list else { return }
        l.read()
        took(l)
    }

    /// Begins an empty list in the place of one that cannot be read.
    func startOver() {
        guard var l = list else { return }
        do { try l.startOver(); took(l) } catch { report("The list could not be replaced", error) }
    }

    /// The user hears of nothing while the app is closed.
    var isSilent: Bool { allowed == .denied || allowed == .notDetermined }

    /// Asks iOS, or leads to where the user has said no.
    func allowNotifications() {
        if allowed == .denied, let u = URL(string: UIApplication.openNotificationSettingsURLString) { UIApplication.shared.open(u) } else { Task { _ = await lock.asked { await Pushes.shared.ask() } } }
    }

    func draft(_ ref: ConversationRef) -> Binding<Draft> {
        Binding { self.drafts[ref] ?? Draft() } set: { self.drafts[ref] = $0 }
    }

    /// Takes a queued message back into the field.
    func edit(_ q: Queued, of ref: ConversationRef) async {
        await trying("The message was not taken back") {
            let back = try await source.conversation(ref).unqueue(q.ref)
            drafts[ref, default: .init()].putBefore(back.text, [])
            if back.photos > 0 {
                alert = .init(title: back.photos == 1 ? "Its photo did not come back" : "Its photos did not come back", text: "The message is in the field again without \(back.photos == 1 ? "it" : "them"). Add \(back.photos == 1 ? "it" : "them") anew.")
            }
        }
    }

    // Agents.

    func row(_ ref: ConversationRef) -> AgentRow? { source.agents.first { $0.conversation == ref } }

    /// Where a conversation works, as far as it is known.
    func place(_ ref: ConversationRef) -> WorktreeRef? {
        let cwd = row(ref)?.cwd ?? source.conversation(ref).state.session.cwd
        guard !cwd.isEmpty else { return nil }
        return WorktreeRef(machine: ref.machine, path: tree(ref.machine, cwd)?.path ?? cwd)
    }

    /// The worktree a directory is in.
    func tree(_ machine: String, _ cwd: String) -> WorktreeRow? {
        source.projects.filter { $0.machine == machine }.flatMap(\.worktrees).filter { WorktreeRef(machine: machine, path: $0.path).holds(cwd) }.max { $0.path.count < $1.path.count }
    }

    /// Who works in a worktree, without the agents of agents.
    func agents(in place: WorktreeRef) -> [AgentRow] { source.agents.filter { $0.machine == place.machine && $0.parent.isEmpty && place.holds($0.cwd) } }

    /// What runs a conversation. The row knows it without the conversation,
    /// which would first be read from the disk.
    func harness(_ ref: ConversationRef) -> HarnessName {
        if let h = row(ref)?.harness { return h }
        let h = source.conversation(ref).state.harness
        return h.rawValue.isEmpty ? .claude : h
    }

    func worktree(_ w: WorktreeRef) -> (ProjectRow, WorktreeRow)? {
        for p in source.projects where p.machine == w.machine {
            if let t = p.worktrees.first(where: { $0.path == w.path }) { return (p, t) }
        }
        return nil
    }

    // Answers.

    /// Names one request, also against the one asked after it.
    func key(_ ref: ConversationRef, _ r: OpenRequest) -> String { ref.machine + ref.conversation + (r.token.isEmpty ? r.id : r.token) }

    /// What is filled in for a request. The list and the conversation show
    /// the same one.
    func form(_ ref: ConversationRef, _ r: OpenRequest) -> Binding<RequestForm> {
        let key = key(ref, r)
        return Binding {
            self.forms[key]?.following(r) ?? RequestForm(r, harness: self.harness(ref))
        } set: {
            self.forms[key] = $0
        }
    }

    func send(_ answer: Answer, to ref: ConversationRef, _ r: OpenRequest) {
        given[ref] = Given(question: r.headline, answer: answer.told, at: now)
        Task {
            await source.answer(ref, answer)
            if row(ref)?.answering == .answered { forms[key(ref, r)] = nil }
            // A list that is read again later shows the agent in its place.
            try? await Task.sleep(for: .seconds(30))
            given[ref] = nil
        }
    }

    // Starting.

    /// Starts the host of a conversation again, and nothing else.
    func resume(_ ref: ConversationRef) async {
        let state = source.conversation(ref).state
        let new = NewConversation(id: ref.conversation, machine: ref.machine, cwd: row(ref)?.cwd ?? state.session.cwd, harness: state.harness)
        do { _ = try await source.start(new) } catch { report("The conversation was not resumed", error) }
    }

    func report(_ title: String, _ error: any Error) {
        if error is CancellationError { return }
        alert = Problem(title: title, text: Say.error(error))
    }

    #if DEBUG
        func fill(_ ref: ConversationRef, _ r: OpenRequest, _ set: (inout RequestForm) -> Void) {
            var f = form(ref, r).wrappedValue
            set(&f)
            form(ref, r).wrappedValue = f
        }
        func pretend(_ ref: ConversationRef, _ g: Given) { given[ref] = g }
        func pretend(unread text: String) { unread = text }
    #endif
}

extension OpenRequest {
    /// What is asked, in one sentence.
    var headline: String {
        switch kind {
        case .question: questions.first?.text ?? title
        case .approval: approvalQuestion
        default: title.isEmpty ? "A tool server needs something" : "The tool server “\(title)” needs \(fieldsNeeded)"
        }
    }

    private var approvalQuestion: String {
        switch title.lowercased() {
        case "bash", "command", "shell", "": "Run this command?"
        case "edit", "write", "file change", "multiedit": "Make this change?"
        default: "Allow \(title)?"
        }
    }

    private var fieldsNeeded: String {
        let n = RequestForm(self, harness: .claude).fields.count
        let words = ["something", "one thing", "two things", "three things", "four things", "five things", "six things"]
        return n < words.count ? words[n] : "\(n) things"
    }
}

extension Answer {
    /// What was answered, as the list says it afterwards.
    @MainActor var told: String {
        if !decision.isEmpty { return Say.decision(decision) }
        let all = answers.values.flatMap { $0 }
        return all.isEmpty ? "Declined" : all.map { Say.label($0).0 }.joined(separator: ", ")
    }
}

/// The words for what a machine sends as codes.
@MainActor
enum Say {
    /// An answer without the mark a harness gives the one it suggests, and
    /// whether it had one.
    static func label(_ l: String) -> (String, suggested: Bool) { AnswerWords.option(l) }

    static func detail(_ o: QuestionOption) -> String {
        label(o.label).suggested ? ("Suggested. " + o.description).trimmingCharacters(in: .whitespaces) : o.description
    }

    static func decision(_ d: String) -> String { AnswerWords.decision(d) }

    static func error(_ e: any Error) -> String {
        if let s = e as? StartError {
            return switch s.why {
            case .timeout: "The agent did not answer within 20 seconds. Its terminal may say why."
            case .shell: "This machine opens its panes with a shell of its own, so nothing can be started from here."
            default: s.text.isEmpty ? "The agent did not start. Its terminal may say why." : s.text
            }
        }
        guard let l = e as? LinkError else { return e.localizedDescription }
        return link(l)
    }

    /// What is wrong, and what can be done about it.
    static func link(_ l: LinkError) -> String {
        switch l {
        case .notReachable: "Not reachable. If it is asleep, wake it there."
        case .hostKeyChanged: "It shows another identity than the one you paired with. If you did not set it up anew, somebody may be in between."
        case .loginRefused: "It refuses the key of this \(thisDevice). Pair it again."
        case .locked: "The app was locked."
        case .keyLost: "The key of this \(thisDevice) is gone, since \(Biometry.name) was set up anew. Pair again."
        case .phone(let code, let text):
            switch code {
            case "revoked": "This \(thisDevice) was removed there."
            case "unknown-device": "It does not know this \(thisDevice). Pair it again."
            case "no-endpoint": "The agent runs, and cannot be reached from here. Its terminal shows it."
            default: text.isEmpty ? "It answered with an error (\(code))." : text
            }
        case .noDevtools: "devtools is missing there, or too old for this app."
        case .appTooOld: "It is newer than this app. Update the app."
        case .refused(let code, let text): text.isEmpty ? "It refused (\(code))." : text
        case .replyLost: "The connection ended before the answer came. It may have been done."
        case .notSent: "Nothing was sent, since the connection ended."
        case .malformed: "It sent something this app does not understand. One of the two may need an update."
        }
    }
}
