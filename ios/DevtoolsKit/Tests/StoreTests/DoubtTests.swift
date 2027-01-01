import Foundation
import Testing
import Wire

@testable import Store

// What nobody can know stays open until something settles it, and nothing
// goes out that could not be told from a repeat later.

@MainActor
private func open(_ b: Bench, _ id: String = one) async -> LiveConversation {
    await b.source.unlock()
    let c = b.source.conversation(ConversationRef(machine: b.machines[0].machine.id, conversation: id)) as! LiveConversation
    c.open()
    await until("live") { c.connection == .live }
    return c
}

@MainActor
@Test func aMessageThatWentWithoutAnIDIsNotRepeatedWithOne() async {
    let m = FakeMachine("studio"), h = m.host(one)
    h.features = []
    let b = Bench(m), c = await open(b)
    h.fates = [.lostAfter]
    // The app ends before it hears of the loss.
    c.send("Once", photos: [], delivery: .queue)
    await until("received") { h.received.count == 1 }
    m.reach(false)
    await b.source.lock()
    // As the disk has it when the app was ended at that very moment.
    let outbox = b.directory.appending(path: "machines/\(m.machine.id)/outbox/\(one).json")
    if var all = (try? Data(contentsOf: outbox)).flatMap({ try? JSONDecoder().decode([StoredMessage].self, from: $0) }) {
        for i in all.indices { all[i].outgoing.step = .sending }
        try? JSONEncoder().encode(all).write(to: outbox)
    }
    b.reopen()
    // devtools is newer there by now.
    h.features = [.stateLimit, .clientID, .requestToken]
    m.reach(true)
    await b.source.unlock()
    let d = b.source.conversation(c.ref)
    d.open()
    await until("uncertain") { d.outbox.first?.step == .uncertain }
    try? await Task.sleep(for: .milliseconds(50))
    #expect(h.received.count == 1)
}

@MainActor
@Test func nothingIsSentThatCouldNotBeWrittenDown() async throws {
    let m = FakeMachine("studio"), h = m.host(one)
    let b = Bench(m), c = await open(b)
    let outbox = b.directory.appending(path: "machines/\(m.machine.id)/outbox").path(percentEncoded: false)
    try FileManager.default.createDirectory(atPath: outbox, withIntermediateDirectories: true)
    // As a disk that is full.
    try FileManager.default.setAttributes([.posixPermissions: 0o500], ofItemAtPath: outbox)
    defer { try? FileManager.default.setAttributes([.posixPermissions: 0o700], ofItemAtPath: outbox) }
    c.send("Once", photos: [], delivery: .queue)
    await until("refused") { if case .refused = c.outbox.first?.step { true } else { false } }
    #expect(h.received.isEmpty)
    try FileManager.default.setAttributes([.posixPermissions: 0o700], ofItemAtPath: outbox)
    if let left = c.outbox.first { c.resend(left.id) }
    await until("sent") { h.received.map(\.text) == ["Once"] && c.outbox.isEmpty }
}

@MainActor
@Test func aMachineThatIsForgottenWhileItHangsUpIsNeverDialledAgain() async {
    let m = FakeMachine("studio")
    let b = Bench(m)
    await b.source.unlock()
    await until("online") { b.source.machines.first?.reach == .online }
    m.hangsFor = .milliseconds(100)
    let again = Task { await b.source.redial(m.machine.id) }
    try? await Task.sleep(for: .milliseconds(20))
    b.source.forget(machine: m.machine.id)
    await again.value
    try? await Task.sleep(for: .milliseconds(250))
    #expect(!m.online && m.dials == 1, "dialled \(m.dials) times")
}

@MainActor
@Test func aMachineThatIsPairedAnewWhileItHangsUpIsDialledOnce() async {
    let m = FakeMachine("studio"), n = FakeMachine("studio", id: "0000000000000000000000000000a002")
    let b = Bench(m)
    b.machines.append(n)
    b.reopen(paired: [m.machine])
    await b.source.unlock()
    await until("online") { b.source.machines.first?.reach == .online }
    m.hangsFor = .milliseconds(100)
    let again = Task { await b.source.redial(m.machine.id) }
    try? await Task.sleep(for: .milliseconds(20))
    b.source.add(PairedMachine(id: n.machine.id, name: "studio", user: "me", port: 22, addresses: ["studio"], hostKey: m.machine.hostKey, signKey: m.machine.signKey))
    await again.value
    await until("the new one") { n.online }
    try? await Task.sleep(for: .milliseconds(250))
    #expect(!m.online && m.dials == 1 && b.source.machines.map(\.id) == [n.machine.id])
}

@MainActor
@Test(arguments: ["user", "signKey"])
func anotherAccountOfTheSameMachineIsAnotherMachine(differs: String) async {
    let m = FakeMachine("studio"), h = m.host(one)
    h.item("a", "Secret")
    let b = Bench(m), c = await open(b)
    b.source.notifications.followed = [c.ref]
    m.reach(false)
    await until("offline") { c.connection != .live }
    c.send("Later", photos: [], delivery: .queue)
    let other = PairedMachine(
        id: "0000000000000000000000000000a002", name: "studio", user: differs == "user" ? "you" : "me", port: 22, addresses: ["studio"], hostKey: m.machine.hostKey,
        signKey: differs == "signKey" ? Data([9]) : m.machine.signKey)
    b.source.add(other)
    #expect(b.source.paired == [m.machine, other])
    #expect(b.source.notifications.followed == [c.ref] && c.outbox.map(\.text) == ["Later"])
    let theirs = b.source.conversation(ConversationRef(machine: other.id, conversation: one))
    #expect(theirs.outbox.isEmpty && theirs.state.items.isEmpty)
}

@MainActor
@Test(arguments: ["busy", "moved", "no-worktree"])
func aMergeThatMayBeDoneIsNotCalledRefused(code: String) async {
    let m = FakeMachine("studio")
    var asked = 0
    m.onCall = { [unowned m] r in
        guard r is WorktreeMerge else { return try m.answer(r) }
        asked += 1
        throw asked == 1 ? LinkError.replyLost : .refused(code: code, text: "No.")
    }
    let b = Bench(m)
    await b.source.unlock()
    await until("online") { b.source.machines[0].reach == .online }
    let place = WorktreeRef(machine: m.machine.id, path: "/dev/kiln/x")
    await #expect(throws: LinkError.replyLost) { try await b.source.merge(place, .with { $0.head = "h"; $0.main = "m" }) }
    // One that is refused at once is refused.
    await #expect(throws: LinkError.refused(code: code, text: "No.")) { try await b.source.merge(place, .with { $0.head = "h"; $0.main = "m" }) }
}

@Test func aStartNobodyKnowsTheEndOfStaysInDoubt() {
    var a = StartAttempt()
    var want = NewConversation(machine: "m", cwd: "/dev/orchard/fix", harness: .claude)
    want.prompt = "Fix it"
    let first = a.next(want)
    a.failed(LinkError.replyLost)
    want.prompt = "Something else"
    // None of these says what became of the first try.
    for e in [LinkError.notSent, .notReachable, .locked, .refused(code: "no-server", text: ""), .phone(code: "busy", text: "")] as [any Error] + [StartError(why: .shell, text: "", pane: "")] {
        a.failed(e)
        #expect(a.isUnsure && a.next(want) == first, "\(e)")
    }
}

// A start whose end nobody knows.

extension FakeMachine {
    /// What becomes of a start; the rest is answered as ever.
    fileprivate func starts(_ how: @escaping () throws -> AIStart.Reply) { onCall = { [unowned self] r in r is AIStart ? try how() : try answer(r) } }
}

@MainActor
private func starting(_ m: FakeMachine) async -> (Bench, NewConversation) {
    let b = Bench(m)
    await b.source.unlock()
    await until("online") { b.source.machines[0].reach == .online }
    var new = NewConversation(machine: m.machine.id, cwd: "/dev/orchard/fix", harness: .claude)
    new.prompt = "Fix it"
    new.photos = [Photo(name: "a.jpg", data: Data([1, 2]))]
    return (b, new)
}

@MainActor
@Test func aStartInDoubtSurvivesTheAppAndIsSettledByTheMachine() async throws {
    let m = FakeMachine("studio")
    let (b, new) = await starting(m)
    m.starts { throw LinkError.replyLost }
    await #expect(throws: LinkError.replyLost) { try await b.source.start(new) }
    #expect(b.source.doubts == [new])
    // Without a connection it is as open as before.
    m.reach(false)
    await until("offline") { b.source.machines[0].reach != .online }
    await #expect(throws: LinkError.notSent) { try await b.source.start(new) }
    #expect(b.source.doubts == [new])
    await b.source.lock()
    b.reopen()
    m.reach(true)
    await b.source.unlock()
    #expect(b.source.doubts == [new])
    await until("online") { b.source.machines[0].reach == .online }

    var attempt = StartAttempt(doubt: new)
    var changed = new
    changed.prompt = "Something else"
    #expect(attempt.isUnsure && attempt.next(changed) == new)
    // It did not start this time, which says nothing of the first.
    m.starts { AIStart.Reply.with { $0.why = .shell } }
    await #expect(throws: StartError.self) { try await b.source.start(new) }
    #expect(b.source.doubts == [new])
    m.starts { AIStart.Reply.with { $0.why = .failed; $0.unsent = true } }
    await #expect(throws: StartError(why: .failed, text: "", pane: "", unsent: true)) { try await b.source.start(new) }
    #expect(b.source.doubts.isEmpty)
    attempt.failed(StartError(why: .failed, text: "", pane: "", unsent: true))
    #expect(!attempt.isUnsure && attempt.next(changed).id != new.id)

    // One that is found, and one that the user gives up.
    m.starts { throw LinkError.replyLost }
    await #expect(throws: LinkError.replyLost) { try await b.source.start(new) }
    m.onCall = nil
    #expect(try await b.source.start(new).conversation == new.id && b.source.doubts.isEmpty)
    m.starts { AIStart.Reply.with { $0.why = .timeout } }
    changed.id = two
    await #expect(throws: StartError.self) { try await b.source.start(changed) }
    #expect(b.source.doubts == [changed])
    b.source.giveUp(changed.id)
    #expect(b.source.doubts.isEmpty)
    await b.source.lock()
    b.reopen()
    await b.source.unlock()
    #expect(b.source.doubts.isEmpty)
}

@MainActor
@Test func anAppThatEndsWhileItStartsAConversationKnowsOfItLater() async {
    let m = FakeMachine("studio")
    let (b, new) = await starting(m)
    // As it lies on the disk while the machine is asked.
    var there: [String] = []
    m.onCall = { r in
        if r is AIStart { there = (try? FileManager.default.contentsOfDirectory(atPath: b.directory.appending(path: "starts").path(percentEncoded: false))) ?? [] }
        return try m.answer(r)
    }
    _ = try? await b.source.start(new)
    #expect(there == [new.id])
    // One that was refused at once did not start.
    m.starts { throw LinkError.refused(code: "no-dir", text: "") }
    var other = new
    other.id = two
    _ = try? await b.source.start(other)
    #expect(b.source.doubts.isEmpty)
}

@MainActor
@Test func aFirstMessageThatMayHaveGoneIsKeptUntilItsConversationIsThereAndThenOnce() async throws {
    let m = FakeMachine("studio")
    let (b, new) = await starting(m)
    // The host died with it, and no other came up.
    m.starts { AIStart.Reply.with { $0.why = .shell; $0.first = .uncertain } }
    await #expect(throws: StartError(why: .shell, text: "", pane: "", mayBeSent: true)) { try await b.source.start(new) }
    #expect(b.source.doubts == [new], "whoever closes the sheet finds it again")
    let h = m.host(new.id)
    m.starts { AIStart.Reply.with { $0.started = true; $0.first = .uncertain } }
    let ref = try await b.source.start(new)
    _ = try await b.source.start(new)
    // Resumed without words, it says the same, and brings nothing.
    _ = try await b.source.start(NewConversation(id: new.id, machine: new.machine, cwd: new.cwd, harness: .claude))
    let c = b.source.conversation(ref)
    #expect(b.source.doubts.isEmpty && c.outbox.map(\.step) == [.uncertain] && c.outbox[0].text == "Fix it" && c.outbox[0].photos == 1)
    c.open()
    await until("live") { c.connection == .live }
    try? await Task.sleep(for: .milliseconds(50))
    #expect(h.received.isEmpty)
    c.resend(c.outbox[0].id)
    await until("the user sent it") { c.outbox.isEmpty && h.received.count == 1 }
    #expect(h.received[0].client != new.id && h.received[0].images.count == 1)
}

// The app is left.

@MainActor
@Test func onceTheAppIsLeftNothingMoreGoesOut() async {
    let m = FakeMachine("studio"), h = m.host(one)
    let b = Bench(m), c = await open(b)
    var isOpen = true
    b.source.isOpen = { isOpen && h.received.isEmpty }
    // It is left while the first is on its way; the end of the visit, which
    // waits for iOS, has not begun.
    for t in ["One", "Two", "Three"] { c.send(t, photos: [], delivery: .queue) }
    await until("the first") { h.received.count == 1 }
    try? await Task.sleep(for: .milliseconds(60))
    #expect(h.received.map(\.text) == ["One"] && c.connection == .live)
    #expect(c.outbox.allSatisfy { $0.step == .waiting || $0.text == "One" })
    isOpen = false
    await #expect(throws: LinkError.locked) { try await c.compact() }
    await #expect(throws: LinkError.locked) { try await b.source.merge(WorktreeRef(machine: m.machine.id, path: "/x"), .with { $0.head = "h" }) }
    h.ask(question("q", token: "t1"))
    var a = Answer(request: "q", token: "t1")
    a.answers = ["Which?": ["A"]]
    await b.source.answer(c.ref, a)
    #expect(c.answering == .refused(.locked) && h.got(AIAnswer.self).isEmpty && m.called(WorktreeMerge.self).isEmpty)
    // The last word of what this phone wants is said all the same.
    let before = m.called(PushSet.self).count
    b.source.pushTarget = .with { $0.token = "aa" }
    await until("push.set") { m.called(PushSet.self).count > before }
    // Back at once: it goes on where it stopped.
    b.source.isOpen = { true }
    await b.source.unlock()
    await until("the rest") { h.received.map(\.text) == ["One", "Two", "Three"] }
}

@MainActor
@Test func anAnswerThatFindsNoFreeRelayInTimeIsNotSentLater() async {
    let m = FakeMachine("studio"), h = m.host(one)
    h.ask(question("q", token: "t1"))
    let b = Bench(m)
    await b.source.unlock()
    await until("online") { b.source.machines[0].reach == .online }
    m.holdsRelays = true
    var a = Answer(request: "q", token: "t1")
    a.answers = ["Which?": ["A"]]
    let ref = ConversationRef(machine: m.machine.id, conversation: one)
    await b.source.answer(ref, a, by: .now + .milliseconds(80))
    #expect((b.source.conversation(ref) as! LiveConversation).answering == .refused(.notSent))
    m.holdsRelays = false
    try? await Task.sleep(for: .milliseconds(100))
    #expect(h.got(AIAnswer.self).isEmpty)
    await b.source.answer(ref, a, by: .now + .seconds(5))
    #expect(h.got(AIAnswer.self).count == 1)
}
