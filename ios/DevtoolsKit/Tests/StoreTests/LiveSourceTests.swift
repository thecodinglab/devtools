import Foundation
import Testing
import Wire

@testable import Store

@MainActor
@Test func theListShowsWhoWaitsAndWithWhat() async {
    let m = FakeMachine("studio"), n = FakeMachine("attic", id: "0000000000000000000000000000a002")
    let h = m.host(one)
    h.item("a", "I need a decision.")
    h.ask(question("q1", token: "t1"))
    _ = m.host(two)
    m.agent(one, .blocked, since: 5000)
    m.agent(two, .done, since: 9000, pane: "p2")
    n.agent("", .working, since: 7000, cwd: "/dev/kiln/main/sub", pane: "p3")
    n.agent("", .idle, since: 8000, pane: "p4")
    n.catalogRows = [.entries([.with { $0.kind = "worktree"; $0.project = "kiln"; $0.worktree = "main"; $0.path = "/dev/kiln/main"; $0.root = "/dev" }, .with { $0.kind = "bookmark"; $0.path = "/notes" }]), .git(path: "/dev/kiln/main", .with { $0.branch = "trunk" })]
    let b = Bench(m, n)
    #expect(b.source.agents.isEmpty)
    await b.source.unlock()
    await until("details") { b.source.agents.count == 4 && b.source.agents[0].request != nil && b.source.agents[1].outcome != "" && b.source.projects.first?.worktrees.first?.git != nil }
    let rows = b.source.agents
    #expect(rows.map(\.status) == [.needsYou, .done, .working, .idle])
    #expect(rows[0].before == "I need a decision." && rows[0].request?.token == "t1" && rows[0].project == "orchard" && rows[0].branch == "fix")
    #expect(rows[1].outcome == "All tests pass." && rows[2].branch == "trunk" && rows[2].project == "kiln" && rows[2].id == n.machine.id + "/p3")
    #expect(rows.allSatisfy { !$0.stale } && b.source.machines.map(\.reach) == [.online, .online])
    #expect(b.source.projects[0].worktrees[0].git?.branch == "trunk")
    // The final message is asked for once.
    try? await Task.sleep(for: .milliseconds(200))
    #expect(m.hosts[two]!.got(AITurn.self).count == 1)
    // One that is open tells its end all the same, and a failed turn is no
    // finished one.
    let c = b.source.conversation(ConversationRef(machine: m.machine.id, conversation: two))
    c.open()
    await until("live") { c.connection == .live }
    m.hosts[two]!.turn = .with { $0.turn_status = .failed; $0.err = "claude exited"; $0.final_message = "x" }
    m.agent(two, .done, since: 9500, pane: "p2")
    await until("failed") { b.source.agents[1].status == .failed && b.source.agents[1].outcome == "claude exited" }
    m.agent(two, .idle, since: 9600, pane: "p2")
    await until("seen at the desk") { b.source.agents.first { $0.pane == "p2" }?.status == .idle }
    n.reach(false)
    await until("stale") { b.source.agents.filter(\.stale).count == 2 }
    #expect(b.source.machines[1].reach == .notReachable(since: b.clock))
}

@MainActor
@Test func aSecondQuestionIsSeenThoughTheStatusStaysTheSame() async {
    let m = FakeMachine("studio"), h = m.host(one)
    h.ask(question("q1", token: "t1"))
    m.agent(one, .blocked, since: 5000)
    let b = Bench(m)
    await b.source.unlock()
    await until("first") { b.source.agents.first?.request?.token == "t1" }
    // Answered at the desk, and the next one has the same id.
    h.ask(question("q1", token: "t2", "And this?"))
    await until("second") { b.source.agents.first?.request?.token == "t2" }
}

@MainActor
@Test func anAnswerFromTheListReachesItsRequestAlone() async {
    let m = FakeMachine("studio"), h = m.host(one)
    h.ask(question("q1", token: "t1"))
    m.agent(one, .blocked, since: 5000)
    let b = Bench(m), ref = ConversationRef(machine: m.machine.id, conversation: one)
    await b.source.unlock()
    await until("asks") { b.source.agents.first?.request != nil }
    var a = Answer(request: "q1", token: "t1")
    a.answers = ["Which?": ["A"]]
    // The request was replaced a moment ago, under the same id.
    h.ask(question("q1", token: "t2"))
    await b.source.answer(ref, a)
    #expect(h.state.requests.map(\.token) == ["t2"] && b.source.agents[0].answering == .superseded)
    await until("the new one") { b.source.agents[0].request?.token == "t2" && b.source.agents[0].answering == .none }

    a.token = "t2"
    await b.source.answer(ref, a)
    #expect(h.got(AIAnswer.self).last == .with { $0.request = "q1"; $0.token = "t2"; $0.answers = ["Which?": ["A"]] })
    #expect(b.source.agents[0].answering == .answered && b.source.agents[0].status == .working && h.state.requests.isEmpty)
    m.agent(one, .done, since: 6000)
    await until("done") { b.source.agents[0].status == .done && b.source.agents[0].answering == .none }
}

@MainActor
@Test func anAnswerWhoseReplyIsLostIsNeverGivenByItself() async {
    let m = FakeMachine("studio"), h = m.host(one)
    h.ask(question("q1", token: "t1"))
    let b = Bench(m), ref = ConversationRef(machine: m.machine.id, conversation: one)
    await b.source.unlock()
    let c = b.source.conversation(ref)
    let a = Answer(request: "q1", token: "t1")
    // Without a connection there is no answer, and none is kept.
    m.reach(false)
    await until("offline") { b.source.machines[0].reach != .online }
    await c.answer(a)
    #expect(c.answering == .refused(.notSent))
    m.reach(true)
    await until("online") { b.source.machines[0].reach == .online }
    try? await Task.sleep(for: .milliseconds(40))
    #expect(h.got(AIAnswer.self).isEmpty)
    // Lost before it arrived: the same answer again is the answer.
    h.fates = [.lostBefore]
    await c.answer(a)
    #expect(c.answering == .notConfirmed(a) && h.got(AIAnswer.self).isEmpty)
    await c.answer(a)
    #expect(c.answering == .answered && h.got(AIAnswer.self).count == 1)
    // Lost after it arrived: it closed the request, or somebody did.
    h.ask(question("q2", token: "t2"))
    let a2 = Answer(request: "q2", token: "t2")
    h.fates = [.lostAfter]
    await c.answer(a2)
    #expect(c.answering == .notConfirmed(a2))
    await c.answer(a2)
    #expect(c.answering == .closed)
}

@MainActor
@Test func anOlderHostIsAnsweredFromTheOpenConversationOnly() async {
    let m = FakeMachine("studio"), h = m.host(one)
    h.features = []
    h.ask(question("q1", token: ""))
    m.agent(one, .blocked, since: 5000)
    let b = Bench(m), ref = ConversationRef(machine: m.machine.id, conversation: one)
    await b.source.unlock()
    await until("asks") { b.source.agents.first?.request != nil }
    let a = Answer(request: "q1", token: "")
    await b.source.answer(ref, a)
    #expect(b.source.agents[0].answering == .refused(.refused(code: "unsupported", text: "")) && !h.state.requests.isEmpty)
    let c = b.source.conversation(ref)
    c.open()
    await until("live") { c.connection == .live }
    await c.answer(Answer(request: "q0", token: ""))
    #expect(c.answering == .superseded)
    await c.answer(a)
    #expect(c.answering == .answered && h.got(AIAnswer.self) == [.with { $0.request = "q1" }])
}

@MainActor
@Test func stoppingLastsUntilTheHostSaysSo() async {
    let m = FakeMachine("studio"), h = m.host(one)
    h.harness(.turn) { $0.turn = .with { $0.id = "t"; $0.phase = "started" } }
    h.tell { $0.kind = .status; $0.status = .working }
    let b = Bench(m)
    await b.source.unlock()
    let c = b.source.conversation(ConversationRef(machine: m.machine.id, conversation: one))
    c.open()
    await until("live") { c.connection == .live }
    await c.stop()
    #expect(c.stopping && h.got(AIInterrupt.self).count == 1)
    h.harness(.turn) { $0.turn = .with { $0.id = "t"; $0.phase = "ended"; $0.status = .interrupted } }
    await until("stopped") { !c.stopping }
    h.fates = [.refused("ended")]
    h.harness(.turn) { $0.turn = .with { $0.id = "u"; $0.phase = "started" } }
    await until("runs") { c.state.turn == "u" }
    await c.stop()
    #expect(!c.stopping)
}

@MainActor
@Test func olderItemsJoinWithoutAGapAlsoAfterAReconnect() async throws {
    let m = FakeMachine("studio")
    func log(_ r: Range<Int>) -> [Item] { r.map { i in .with { $0.id = "i\(i)"; $0.type = .agent; $0.state = .done; $0.text = "\(i)" } } }
    m.logs[one] = log(0..<150)
    let h = m.host(one)
    let b = Bench(m)
    await b.source.unlock()
    let c = b.source.conversation(ConversationRef(machine: m.machine.id, conversation: one)) as! LiveConversation
    c.open()
    await until("live") { c.connection == .live }
    #expect(c.hasOlder && c.state.omitted == 90)
    try await c.loadOlder()
    #expect((c.older + c.state.items).map(\.id) == (30..<150).map { "i\($0)" } && c.hasOlder)
    // Ten more while the connection was away: the new state begins later.
    m.logs[one]! += log(150..<160)
    m.reach(false)
    await until("offline") { c.connection != .live }
    h.state.items = Array(log(100..<160))
    h.state.omitted = 100
    h.state.seq += 10
    m.reach(true)
    await until("live") { c.connection == .live }
    #expect((c.older + c.state.items).map(\.id) == (30..<160).map { "i\($0)" })
    try await c.loadOlder()
    #expect((c.older + c.state.items).map(\.id) == (0..<160).map { "i\($0)" } && !c.hasOlder)
    // So many that something is missing between: the older ones go.
    m.reach(false)
    await until("offline") { c.connection != .live }
    h.state.items = Array(log(300..<360))
    h.state.omitted = 300
    m.reach(true)
    await until("live") { c.connection == .live }
    #expect(c.older.isEmpty && c.hasOlder && c.state.items.first?.id == "i300")
    // A cut item is read whole.
    #expect(try await c.whole("i301").text == "301 whole" && c.state.items[1].text == "301 whole")
}

@MainActor
@Test func eventsAreFoldedAndThoseOfThePastDropped() async {
    let m = FakeMachine("studio"), h = m.host(one)
    let b = Bench(m)
    await b.source.unlock()
    let c = b.source.conversation(ConversationRef(machine: m.machine.id, conversation: one))
    c.open()
    await until("live") { c.connection == .live }
    h.item("a", "The ", state: .running)
    h.harness(.delta) { $0.delta = .with { $0.item = "a"; $0.field = "text"; $0.text = "race" } }
    await until("folded") { c.state.items.last?.text == "The race" }
    #expect(c.state == h.state)
    c.close()
    c.open()
    await until("live again") { c.connection == .live }
    #expect(c.state == h.state)
}

@MainActor
@Test func whatWasKnownIsShownAtOnceAfterAStart() async {
    let m = FakeMachine("studio"), h = m.host(one)
    h.item("a", "Hello")
    h.ask(question("q1", token: "t1"))
    m.agent(one, .blocked, since: 5000)
    let b = Bench(m), ref = ConversationRef(machine: m.machine.id, conversation: one)
    await b.source.unlock()
    let c = b.source.conversation(ref)
    c.open()
    await until("live") { c.connection == .live && b.source.agents.first?.request != nil }
    b.source.notifications.followed = [ref]
    await b.source.lock()
    #expect(c.connection != .live && !m.started)
    m.reach(false)
    b.reopen()
    #expect(b.source.agents.isEmpty, "nothing before Face ID")
    await b.source.unlock()
    #expect(b.source.agents.first?.stale == true && b.source.agents.first?.request?.token == "t1")
    #expect(b.source.notifications.followed == [ref])
    let d = b.source.conversation(ref)
    #expect(d.state.items.map(\.text) == ["Hello"] && d.seen != nil && d.connection != .live && d.followed)
    #expect(b.source.conversation(ref) === d)
}

@MainActor
@Test func aRemovedPhoneKeepsNothing() async {
    let m = FakeMachine("studio"), h = m.host(one)
    h.item("a", "Secret")
    m.agent(one, .working, since: 5000)
    let b = Bench(m)
    await b.source.unlock()
    let c = b.source.conversation(ConversationRef(machine: m.machine.id, conversation: one))
    c.open()
    await until("live") { c.connection == .live && !b.source.agents.isEmpty }
    m.end(.phone(code: "revoked", text: "removed"))
    await until("forgotten") { b.source.agents.isEmpty }
    #expect(b.source.machines[0].reach == .needsYou(.phone(code: "revoked", text: "removed")) && c.state.items.isEmpty)
    await b.source.lock()
    let left = FileManager.default.enumerator(at: b.directory, includingPropertiesForKeys: nil)?.allObjects.compactMap { $0 as? URL } ?? []
    #expect(!left.contains { (try? String(contentsOf: $0, encoding: .utf8))?.contains("Secret") ?? false })
}

@MainActor
@Test func theMachinesAreToldWhatThisPhoneWants() async {
    let m = FakeMachine("studio"), n = FakeMachine("attic", id: "0000000000000000000000000000a002")
    let b = Bench(m, n), ref = ConversationRef(machine: m.machine.id, conversation: one)
    await b.source.unlock()
    await until("said") { m.called(PushSet.self).count == 1 && n.called(PushSet.self).count == 1 }
    b.source.pushTarget = .with { $0.token = "ab" }
    await until("token") { m.called(PushSet.self).last?.notifications?.token == "ab" && n.called(PushSet.self).last?.notifications?.token == "ab" }
    let count = n.called(PushSet.self).count
    b.source.conversation(ref).followed = true
    b.source.activities[ref] = .with { $0.id = "x"; $0.conversation = one }
    await until("follow") { m.called(PushSet.self).last?.follow == [one] && m.called(PushSet.self).last?.activities.count == 1 }
    #expect(n.called(PushSet.self).count == count, "a choice about another machine")
    let revisions = m.called(PushSet.self).map(\.revision)
    #expect(revisions == revisions.sorted() && Set(revisions).count == revisions.count)
    // A change without a connection is said with the next one.
    m.reach(false)
    await until("offline") { b.source.machines[0].reach != .online }
    b.source.conversation(ref).followed = false
    m.reach(true)
    await until("unfollowed") { m.called(PushSet.self).last?.follow == [] }
}

@MainActor
@Test func aScanThatWasCutIsMadeAgainWithTheServer() async throws {
    let m = FakeMachine("studio")
    m.catalogRows = [.entries([.with { $0.kind = "worktree"; $0.project = "a"; $0.worktree = "main"; $0.path = "/a/main" }])]
    let b = Bench(m)
    await b.source.unlock()
    await until("scanned") { b.source.projects.map(\.name) == ["a"] }
    m.catalogFails = true
    m.catalogRows = [.entries([.with { $0.kind = "worktree"; $0.project = "b"; $0.worktree = "main"; $0.path = "/b/main" }])]
    await b.source.refreshProjects()
    #expect(b.source.projects.map(\.name) == ["a"], "half a scan replaces nothing")
    m.reach(false)
    await until("offline") { b.source.machines[0].reach != .online }
    m.catalogFails = false
    m.reach(true)
    await until("scanned again") { b.source.projects.map(\.name) == ["b"] }
}

@MainActor
@Test func aTestPushWaitsUntilTheMachineKnowsTheToken() async throws {
    let m = FakeMachine("studio")
    let b = Bench(m)
    await b.source.unlock()
    await until("said") { m.called(PushSet.self).count == 1 }
    var known: [String] = []
    m.onCall = { [unowned m] r in
        if let set = r as? PushSet { known.append(set.notifications?.token ?? "") }
        if r is PushTest {
            known.append("test")
            return PushTest.Reply()
        }
        return try m.answer(r)
    }
    b.source.pushTarget = .with { $0.token = "ab" }
    _ = try await b.source.testNotification(on: m.machine.id)
    #expect(known == ["ab", "test"])
}

@MainActor
@Test func aConversationAndAMergeAreRepeatedAsTheSame() async throws {
    let m = FakeMachine("studio")
    var lost = 2
    m.onCall = { [unowned m] r in
        let reply = try m.answer(r)
        if r is AIStart || r is WorktreeMerge, lost > 0 {
            lost -= 1
            throw LinkError.replyLost
        }
        return reply
    }
    let b = Bench(m)
    await b.source.unlock()
    await until("online") { b.source.machines[0].reach == .online }
    var new = NewConversation(machine: m.machine.id, cwd: "/dev/kiln/main", harness: .codex)
    new.prompt = "Go"
    new.photos = [Photo(name: "a.jpg", data: Data([1]))]
    let ref = try await b.source.start(new)
    let starts = m.called(AIStart.self)
    #expect(ref.conversation == new.id && starts.count == 3 && Set(starts).count == 1 && starts[0].images == ["/images/1-a.jpg"])
    lost = 1
    let place = WorktreeRef(machine: m.machine.id, path: "/dev/kiln/x")
    _ = try await b.source.merge(place, .with { $0.head = "h"; $0.main = "m" })
    let merges = m.called(WorktreeMerge.self)
    #expect(merges.count == 2 && Set(merges).count == 1 && merges[0].path == "/dev/kiln/x")
    lost = 9
    await #expect(throws: LinkError.replyLost) { try await b.source.merge(place, .with { $0.head = "h" }) }
    // Adding a worktree is not in the list of what may be repeated.
    m.onCall = { _ in throw LinkError.replyLost }
    let before = m.calls.count
    await #expect(throws: LinkError.replyLost) { try await b.source.addWorktree(on: m.machine.id, project: ProjectRow(machine: m.machine.id, root: "/dev", name: "kiln", worktrees: []), branch: "x", from: "") }
    #expect(m.calls.count == before + 1)
    m.onCall = { _ in AIStart.Reply.with { $0.why = .shell; $0.text = "t"; $0.pane = "p" } }
    await #expect(throws: StartError(why: .shell, text: "t", pane: "p")) { try await b.source.start(new) }
}

@MainActor
@Test func aMachineThatLacksAMethodIsNotAsked() async {
    let m = FakeMachine("studio")
    m.info.methods = [Info.type]
    m.welcome.caps = []
    let b = Bench(m), place = WorktreeRef(machine: m.machine.id, path: "/x")
    await b.source.unlock()
    await until("online") { b.source.machines[0].reach == .online }
    await #expect(throws: LinkError.refused(code: "unsupported", text: "")) { try await b.source.plan(place) }
    await #expect(throws: LinkError.refused(code: "unsupported", text: "")) { _ = try await b.source.watch(machine: m.machine.id, session: "s", pane: "p") }
    #expect(m.calls.isEmpty && !b.source.machines[0].offers(PushSet.self) && !b.source.machines[0].showsTerminals)
}

@MainActor
@Test func aSearchGoesToTheMachinesThatAnswer() async {
    let m = FakeMachine("studio"), n = FakeMachine("attic", id: "0000000000000000000000000000a002")
    n.reach(false)
    let b = Bench(m, n)
    await b.source.unlock()
    await until("settled") { b.source.machines.map(\.reach) == [.online, .notReachable(since: Date(timeIntervalSince1970: 1000))] }
    var all: [SearchResults] = []
    for await r in b.source.search("race") { all.append(r) }
    #expect(all.first?.waiting == ["studio"] && all.first?.failed == ["attic"])
    #expect(all.last?.waiting == [] && all.last?.found.map(\.machine) == [m.machine.id])
}

@MainActor
@Test func aMachinePairedAgainKeepsWhatItHad() async {
    let m = FakeMachine("studio"), h = m.host(one)
    h.item("a", "Hello")
    let b = Bench(m), ref = ConversationRef(machine: m.machine.id, conversation: one)
    await b.source.unlock()
    let c = b.source.conversation(ref)
    c.open()
    await until("live") { c.connection == .live }
    c.followed = true
    var again = m.machine
    again.id = "0000000000000000000000000000b001"
    b.source.add(again)
    #expect(b.source.paired.map(\.id) == [again.id] && b.source.machines.map(\.id) == [again.id])
    let moved = ConversationRef(machine: again.id, conversation: one)
    #expect(b.source.notifications.followed == [moved] && b.source.conversation(moved).state.items.map(\.text) == ["Hello"])
    b.source.forget(machine: again.id)
    #expect(b.source.paired.isEmpty && b.source.machines.isEmpty && b.source.notifications.followed.isEmpty)
}

/// Leaving takes a moment, for what the machines are told last. Who comes
/// back meanwhile is connected, not left with what that visit closed.
@MainActor
@Test func comingBackWhileItIsBeingLeftConnectsAgain() async {
    let m = FakeMachine("studio"), b = Bench(m)
    m.agent(one, .working, since: 5000)
    await b.source.unlock()
    await until("said") { m.called(PushSet.self).count == 1 }
    b.source.activities[ConversationRef(machine: m.machine.id, conversation: one)] = .with { $0.id = "a"; $0.token = "ab" }
    let leaving = Task { await b.source.lock() }
    await Task.yield()
    #expect(!b.source.unlocked)
    await b.source.unlock()
    await leaving.value
    await until("back") { b.source.unlocked && b.source.machines[0].reach == .online && b.source.agents.first?.stale == false }
    // What was to be said is said, by the one visit or by the other.
    #expect(m.called(PushSet.self).contains { $0.activities.map(\.token) == ["ab"] })
}

/// A plain repository is a worktree itself; the projects of devtools have
/// theirs below them.
@MainActor
@Test func aPlainRepositoryIsKnownByItsPlace() {
    func project(_ root: String, _ paths: String...) -> ProjectRow {
        ProjectRow(machine: "m", root: root, name: "kiln", worktrees: paths.map { WorktreeRow(name: "main", path: $0) })
    }
    #expect(project("/dev", "/dev/kiln").isPlain)
    #expect(project("/dev/", "/elsewhere/fix", "/dev/kiln").isPlain)
    #expect(!project("/dev", "/dev/kiln/main", "/dev/kiln/fix").isPlain)
}
