import Foundation
import Testing
import Wire

@testable import Store

// Face ID, leaving and coming back in any order, and what is started again.

@MainActor
@Test func whoLeavesAgainWhileTheLastVisitEndsStaysOut() async {
    let m = FakeMachine("studio")
    m.hangsFor = .milliseconds(60)
    let b = Bench(m)
    await b.source.unlock()
    await until("online") { b.source.machines[0].reach == .online }
    let source = b.source
    // Left, back, left: the last one counts.
    let one = Task { await source.lock() }
    await Task.yield()
    let two = Task { await source.unlock() }
    await Task.yield()
    let three = Task { await source.lock() }
    for t in [one, two, three] { await t.value }
    #expect(!source.unlocked && !m.started && m.dials == 1)
    // Left and back: connected, though the end of the visit took its time.
    await source.unlock()
    await until("again") { m.started && source.machines[0].reach == .online }
    let four = Task { await source.lock() }
    await Task.yield()
    let five = Task { await source.unlock() }
    for t in [four, five] { await t.value }
    await until("back") { m.started && source.machines[0].reach == .online }
    try? await Task.sleep(for: .milliseconds(100))
    #expect(source.unlocked && m.started && m.dials == 3)
}

@MainActor
@Test func oneMachineIsDialledAnewAndNotTheOthers() async {
    let m = FakeMachine("studio"), n = FakeMachine("attic", id: "0000000000000000000000000000a002")
    n.reach(false)
    let b = Bench(m, n)
    await b.source.unlock()
    await until("one is there") { b.source.machines[0].reach == .online && b.source.machines[1].reach != .online }
    n.reach(true)
    await b.source.redial(n.machine.id)
    await until("both") { b.source.machines.allSatisfy { $0.reach == .online } }
    #expect(m.dials == 1 && n.dials == 2)
    // Locked while it hangs up: it stays hung up.
    n.hangsFor = .milliseconds(60)
    let source = b.source
    let redial = Task { await source.redial(n.machine.id) }
    await Task.yield()
    await source.lock()
    await redial.value
    #expect(!m.started && !n.started && n.dials == 2)
    await source.redial(n.machine.id)
    #expect(n.dials == 2, "never while the app is locked")
}

@MainActor
@Test func theRowSaysWhatRunsTheConversation() async {
    let m = FakeMachine("studio"), h = m.host(one)
    h.state.harness = .codex
    h.ask(question("q1", token: "t1"))
    m.agent(one, .blocked, since: 5000)
    m.agent("", .working, since: 6000, pane: "p2")
    m.server { $0.hosts[two] = .with { $0.conversation = two; $0.harness = .codex; $0.status = .working; $0.since = 1 } }
    let b = Bench(m)
    await b.source.unlock()
    await until("said") { b.source.agents.count == 3 && b.source.agents.allSatisfy { $0.harness != nil } }
    #expect(b.source.agents.map(\.harness) == [.codex, .claude, .codex])
    // It is known without the machine too, and follows a switch.
    await b.source.lock()
    m.reach(false)
    b.reopen()
    await b.source.unlock()
    #expect(b.source.agents.first { $0.id == one }?.harness == .codex)
    m.reach(true)
    let c = b.source.conversation(ConversationRef(machine: m.machine.id, conversation: one))
    c.open()
    await until("live") { c.connection == .live }
    h.tell { $0.kind = .segment; $0.segment = .with { $0.harness = .claude } }
    await until("switched") { c.state.harness == .claude }
    #expect(b.source.agents.first { $0.id == one }?.harness == .claude)
}

@MainActor
@Test func theLastStartIsKeptWithTheCacheAndGoesWithItsMachine() async {
    let m = FakeMachine("studio")
    let b = Bench(m)
    await b.source.unlock()
    var last = LastStart()
    last.machine = m.machine.id
    last.project = m.machine.id + "/dev/orchard"
    last.harness = .codex
    last.model = "o"
    b.source.lastStart = last
    b.source.notifications.showsQuestions = true
    await b.source.lock()
    b.reopen()
    #expect(b.source.lastStart == LastStart(), "nothing before Face ID")
    await b.source.unlock()
    #expect(b.source.lastStart == last && b.source.notifications.showsQuestions)
    b.source.forget(machine: m.machine.id)
    #expect(b.source.lastStart == LastStart())
}

@Test func aWorktreeHoldsItsDirectoriesAndNotItsNeighbours() {
    let w = WorktreeRef(machine: "m", path: "/dev/orchard/fix")
    #expect(w.holds("/dev/orchard/fix") && w.holds("/dev/orchard/fix/internal"))
    #expect(!w.holds("/dev/orchard/fix-login") && !w.holds("/dev/orchard") && !w.holds(""))
    #expect(WorktreeRef(machine: "m", path: "/").holds("/etc"))
}

@Test func anotherTryIsTheSameConversationOnlyWhenItAsksForTheSame() {
    var a = StartAttempt()
    var want = NewConversation(machine: "m", cwd: "/dev/orchard/fix", harness: .claude)
    want.prompt = "Fix it"
    let first = a.next(want)
    // Nothing was reached: the same again.
    a.failed(LinkError.notSent)
    #expect(!a.isUnsure && a.next(want) == first)
    // Edited after it failed for certain: the machine would go on with the
    // words of the first try under its id.
    a.failed(StartError(why: .failed, text: "", pane: ""))
    want.prompt = "Fix it well"
    let second = a.next(want)
    #expect(second.id != first.id && second.prompt == "Fix it well" && a.next(want) == second)
    // It may run: whatever is asked for, that one is looked for.
    for e in [StartError(why: .timeout, text: "", pane: ""), StartError(why: .shell, text: "", pane: "", mayBeSent: true), LinkError.replyLost] as [any Error] {
        a.failed(e)
        want.prompt = "Something else"
        #expect(a.isUnsure && a.next(want) == second)
    }
    a.giveUp()
    let third = a.next(want)
    #expect(!a.isUnsure && third.id != second.id && third.prompt == "Something else")
}

@MainActor
@Test func aStartWhosePhotoWasLostWasNoStart() async {
    let m = FakeMachine("studio")
    m.losesUploads = true
    let b = Bench(m)
    await b.source.unlock()
    await until("online") { b.source.machines[0].reach == .online }
    var new = NewConversation(machine: m.machine.id, cwd: "/dev/orchard/fix", harness: .claude)
    new.photos = [Photo(name: "a.jpg", data: Data([1]))]
    await #expect(throws: LinkError.notSent) { try await b.source.start(new) }
    #expect(m.called(AIStart.self).isEmpty)
}

@MainActor
@Test func aFirstMessageThatDidNotSimplyGoWaitsForTheUser() async throws {
    let m = FakeMachine("studio")
    let b = Bench(m)
    await b.source.unlock()
    await until("online") { b.source.machines[0].reach == .online }
    var new = NewConversation(machine: m.machine.id, cwd: "/dev/orchard/fix", harness: .claude)
    new.prompt = "Fix it"
    new.photos = [Photo(name: "a.jpg", data: Data([1]))]
    var first = FirstMessage.uncertain
    m.onCall = { [unowned m] r in
        var reply = try m.answer(r)
        if var s = reply as? AIStart.Reply { s.first = first; reply = s }
        return reply
    }
    let one = b.source.conversation(try await b.source.start(new))
    #expect(one.outbox.map(\.step) == [.uncertain] && one.outbox[0].text == "Fix it")
    let h = m.host(new.id)
    #expect(h.received.isEmpty, "nothing sends it on its own")
    // Taken back, it has its photo; it goes again when the user says so.
    let back = one.takeBack(one.outbox[0].id)
    #expect(back?.text == "Fix it" && back?.photos.map(\.data) == [Data([1])] && one.outbox.isEmpty)
    first = .other
    new.id = "0b0c0d0e-1111-4222-8333-444455556666"
    let two = b.source.conversation(try await b.source.start(new))
    guard case .refused = two.outbox.first?.step else { Issue.record("not refused"); return }
    first = ""
    new.id = "0b0c0d0e-1111-4222-8333-444455557777"
    let three = b.source.conversation(try await b.source.start(new))
    #expect(three.outbox.isEmpty)
}
