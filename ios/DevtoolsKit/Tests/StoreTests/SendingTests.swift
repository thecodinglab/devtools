import Foundation
import Testing
import Wire

@testable import Store

// Section 8 of docs/mobile-plan.md: a message is sent at most once, and the
// app says when it cannot know.

@MainActor
private func open(_ b: Bench, _ id: String = one) async -> LiveConversation {
    await b.source.unlock()
    let c = b.source.conversation(ConversationRef(machine: b.machines[0].machine.id, conversation: id)) as! LiveConversation
    c.open()
    await until("live") { c.connection == .live }
    return c
}

@MainActor
@Test func aMessageLeavesTheOutboxOnceTheStateShowsIt() async {
    let m = FakeMachine("studio"), h = m.host(one)
    let b = Bench(m), c = await open(b)
    c.send("First", photos: [], delivery: .queue)
    #expect(c.outbox.map(\.text) == ["First"])
    // The item takes it out, the status is an event of its own.
    await until("shown") { c.outbox.isEmpty && c.state.status == .working }
    #expect(c.state.items.last?.text == "First")
    // While a turn runs it is queued, and can be taken back.
    c.send("Second", photos: [], delivery: .steer)
    await until("queued") { c.outbox.isEmpty && c.state.queue.count == 1 }
    #expect(h.received.map(\.delivery) == [.queue, .steer])
    let ref = c.state.queue[0].ref
    let back = try? await c.unqueue(ref)
    #expect(back?.text == "Second" && back?.photos == 0)
    await until("taken back") { c.state.queue.isEmpty }
    // Two at once keep their order.
    for i in 0..<5 { c.send("n\(i)", photos: [], delivery: .queue) }
    await until("all") { c.outbox.isEmpty }
    #expect(h.received.suffix(5).map(\.text) == (0..<5).map { "n\($0)" })
}

@MainActor
@Test(arguments: [true, false])
func aLostReplyIsAskedForAgainUnderTheSameID(arrived: Bool) async {
    let m = FakeMachine("studio"), h = m.host(one)
    let b = Bench(m), c = await open(b)
    h.fates = [arrived ? .lostAfter : .lostBefore, arrived ? .lostAfter : .lostBefore]
    c.send("Once", photos: [], delivery: .queue)
    await until("sent") { c.outbox.isEmpty && h.received.count == 1 }
    try? await Task.sleep(for: .milliseconds(50))
    #expect(h.received.map(\.text) == ["Once"])
    #expect(c.state.items.filter { $0.type == .user }.count == 1)
}

@MainActor
@Test func aHostThatCannotTellARepeatNeverGetsOne() async {
    let m = FakeMachine("studio"), h = m.host(one)
    h.features = []
    let b = Bench(m), c = await open(b)
    h.fates = [.lostAfter]
    c.send("Once", photos: [], delivery: .queue)
    await until("uncertain") { c.outbox.first?.step == .uncertain }
    #expect(h.received.count == 1 && h.received[0].client == "")
    try? await Task.sleep(for: .milliseconds(60))
    #expect(h.received.count == 1)
    // Only the user sends it again.
    c.resend(c.outbox[0].id)
    await until("sent again") { h.received.count == 2 }
}

@MainActor
@Test(arguments: ["uncertain", "client-too-old"])
func whatTheHostCannotTellTheUserDecides(code: String) async {
    let m = FakeMachine("studio"), h = m.host(one)
    let b = Bench(m), c = await open(b)
    h.fates = [.refused(code)]
    c.send("Once", photos: [], delivery: .queue)
    await until("uncertain") { c.outbox.first?.step == .uncertain }
    let old = c.outbox[0].id
    // A later message does not wait for the decision.
    c.send("Next", photos: [], delivery: .queue)
    await until("next") { h.received.map(\.text) == ["Next"] }
    c.resend(old)
    await until("sent as a new message") { h.received.count == 2 && c.outbox.isEmpty }
    #expect(h.received[1].text == "Once" && h.received[1].client != old)
}

@MainActor
@Test func aRefusedMessageStaysWithItsReason() async {
    let m = FakeMachine("studio"), h = m.host(one)
    let b = Bench(m), c = await open(b)
    h.fates = [.refused("internal")]
    c.send("Once", photos: [], delivery: .queue)
    await until("refused") { c.outbox.first?.step == .refused("No: internal") }
    #expect(h.received.isEmpty)
    c.discard(c.outbox[0].id)
    #expect(c.outbox.isEmpty)
}

@MainActor
@Test func aMessageIsTakenBackWithItsPhotosUnlessItIsBeingSent() async {
    let m = FakeMachine("studio"), h = m.host(one)
    let b = Bench(m), c = await open(b)
    m.reach(false)
    await until("offline") { c.connection != .live }
    let photo = Photo(name: "desk.jpg", data: Data([1, 2, 3]))
    c.send("Look", photos: [photo], delivery: .queue)
    // Also by the app that was started again: only the disk has them then.
    await b.source.lock()
    b.reopen()
    await b.source.unlock()
    let d = b.source.conversation(c.ref)
    let back = d.takeBack(d.outbox[0].id)
    #expect(back?.text == "Look" && back?.photos == [photo] && d.outbox.isEmpty)
    #expect(d.takeBack("no such message") == nil)
    m.reach(true)
    try? await Task.sleep(for: .milliseconds(60))
    #expect(h.received.isEmpty)
    // One the host has is not taken from under it.
    d.open()
    await until("live") { d.connection == .live }
    h.works = false
    d.send("Now", photos: [], delivery: .queue)
    await until("taken") { if case .taken = d.outbox.first?.step { true } else { false } }
    #expect(d.takeBack(d.outbox[0].id) == nil && d.outbox.count == 1)
}

@MainActor
@Test func aHostThatDiedWithAMessageLeavesItUncertainAndIsNotResumed() async {
    let m = FakeMachine("studio"), h = m.host(one)
    m.logs[one] = [.with { $0.id = "a"; $0.type = .agent; $0.text = "Hello" }]
    let b = Bench(m), c = await open(b)
    h.fates = [.lostBefore]
    m.hosts[one] = nil
    c.send("Once", photos: [], delivery: .queue)
    await until("uncertain") { c.outbox.first?.step == .uncertain && c.connection == .ended }
    #expect(m.called(AIStart.self).isEmpty && h.received.isEmpty)
    // And the new host of a crash that wrote the id down says so itself.
    let h2 = m.host(two)
    let d = b.source.conversation(ConversationRef(machine: m.machine.id, conversation: two)) as! LiveConversation
    d.open()
    await until("live") { d.connection == .live }
    h2.fates = [.lostBefore]
    d.send("Twice", photos: [], delivery: .queue)
    h2.clients[d.outbox[0].id] = ""
    await until("uncertain") { d.outbox.first?.step == .uncertain }
    #expect(h2.received.isEmpty)
}

@MainActor
@Test func whatWasWrittenOfflineGoesOutUnlessTheConversationMovedOn() async {
    let m = FakeMachine("studio"), h = m.host(one)
    h.item("a", "Hello")
    let b = Bench(m), c = await open(b)
    m.reach(false)
    await until("offline") { c.connection == .offline(.notReachable) || c.connection == .offline(.replyLost) }
    #expect(c.state.items.last?.text == "Hello" && c.seen != nil)
    c.send("One", photos: [], delivery: .queue)
    #expect(c.outbox.first?.step == .waiting)
    m.reach(true)
    await until("sent") { h.received.map(\.text) == ["One"] && c.outbox.isEmpty }

    m.reach(false)
    await until("offline") { c.connection != .live }
    c.send("Two", photos: [], delivery: .queue)
    h.item("b", "Meanwhile")
    m.reach(true)
    await until("asks") { c.outbox.first?.step == .movedOn }
    try? await Task.sleep(for: .milliseconds(40))
    #expect(h.received.count == 1)
    c.resend(c.outbox[0].id)
    await until("sent") { h.received.map(\.text) == ["One", "Two"] && c.outbox.isEmpty }
}

@MainActor
@Test(arguments: [true, false])
func anAppThatWasEndedWhileSendingAsksUnderTheSameID(arrived: Bool) async throws {
    let m = FakeMachine("studio"), h = m.host(one)
    let b = Bench(m), c = await open(b)
    h.fates = [arrived ? .lostAfter : .lostBefore]
    // The connection goes with the reply, and the app with it.
    c.send("Once", photos: [], delivery: .queue)
    let id = try #require(c.outbox.first?.id)
    await until("asked") { h.fates.isEmpty }
    m.reach(false)
    await b.source.lock()
    #expect(h.received.map(\.client) == (arrived ? [id] : []))
    let before = h.sends.count
    b.reopen()
    m.reach(true)
    await b.source.unlock()
    let d = b.source.conversation(c.ref) as! LiveConversation
    #expect(d.outbox.map(\.id) == [id])
    d.open()
    await until("settled") { d.connection == .live && d.outbox.isEmpty }
    // It asked again, for the same message, which is there once.
    #expect(h.sends.count == before + 1 && Set(h.sends) == [.with { $0.text = "Once"; $0.delivery = .queue; $0.client = id }])
    #expect(h.received.map(\.client) == [id] && h.received.map(\.text) == ["Once"])
}

@MainActor
@Test func anOutboxIsSentAfterAStartWithoutOpeningTheConversation() async {
    let m = FakeMachine("studio"), h = m.host(one)
    m.reach(false)
    let b = Bench(m)
    await b.source.unlock()
    let c = b.source.conversation(ConversationRef(machine: m.machine.id, conversation: one)) as! LiveConversation
    c.send("Later", photos: [Photo(name: "a.png", data: Data([1, 2]))], delivery: .queue)
    await b.source.lock()
    b.reopen()
    m.reach(true)
    await b.source.unlock()
    await until("sent") { h.received.map(\.text) == ["Later"] }
    #expect(h.received[0].images == ["/images/1-a.png"] && m.uploads.map(\.data) == [Data([1, 2])])
}

@MainActor
@Test func aConversationWithoutAHostIsReadAndResumedByAMessage() async {
    let m = FakeMachine("studio")
    m.logs[one] = (0..<100).map { i in .with { $0.id = "i\(i)"; $0.type = .agent; $0.state = .done; $0.text = "\(i)" } }
    let b = Bench(m)
    await b.source.unlock()
    let c = b.source.conversation(ConversationRef(machine: m.machine.id, conversation: one)) as! LiveConversation
    c.open()
    await until("read") { c.connection == .ended }
    #expect(c.state.title == "From the log" && c.state.items.count == 60 && c.state.omitted == 40 && c.hasOlder)
    #expect(m.called(AIStart.self).isEmpty, "reading starts nothing")
    await #expect(throws: LinkError.notSent) { try await c.compact() }
    c.send("Go on", photos: [], delivery: .queue)
    await until("sent") { m.hosts[one]?.received.map(\.text) == ["Go on"] && c.outbox.isEmpty }
    #expect(m.called(AIStart.self) == [.with { $0.conversation = one }] && c.connection == .live)
}

@MainActor
@Test func aResumeThatFailsKeepsTheMessage() async {
    let m = FakeMachine("studio")
    m.logs[one] = [.with { $0.id = "a" }]
    m.onCall = { [unowned m] r in
        if r is AIStart { return AIStart.Reply.with { $0.why = .failed; $0.text = "claude is not logged in" } }
        return try m.answer(r)
    }
    let b = Bench(m)
    await b.source.unlock()
    let c = b.source.conversation(ConversationRef(machine: m.machine.id, conversation: one)) as! LiveConversation
    c.open()
    await until("read") { c.connection == .ended }
    c.send("Go on", photos: [], delivery: .queue)
    await until("refused") { c.outbox.first?.step == .refused("claude is not logged in") && c.connection == .ended }
}

@MainActor
@Test func aHostWithoutPhotosRefusesTheMessageAndNotOnlyThePhoto() async {
    let m = FakeMachine("studio"), h = m.host(one)
    h.images = false
    let b = Bench(m), c = await open(b)
    c.send("Look", photos: [Photo(name: "a.png", data: Data([1]))], delivery: .queue)
    await until("refused") { if case .refused = c.outbox.first?.step { true } else { false } }
    #expect(h.received.isEmpty && m.uploads.isEmpty)
}

@MainActor
@Test func aMessageTheHarnessDroppedIsNotShownForever() async {
    let m = FakeMachine("studio"), h = m.host(one)
    h.works = false
    let b = Bench(m), c = await open(b)
    c.send("Gone", photos: [], delivery: .queue)
    await until("taken") { c.outbox.first?.step == .taken(ref: "ref1") }
    await until("forgotten") { c.outbox.isEmpty }
}

/// The connection is cut at every request in turn, before and after it was
/// done: nothing is received twice, and nothing is lost unsaid.
@MainActor
@Test func cutAnywhereNoMessageArrivesTwice() async {
    for lost in 0..<4 {
        for after in [true, false] {
            let m = FakeMachine("studio"), h = m.host(one)
            let b = Bench(m), c = await open(b)
            h.fates = (0..<4).map { $0 == lost ? (after ? .lostAfter : .lostBefore) : .fine }
            for i in 0..<4 { c.send("m\(i)", photos: [], delivery: .queue) }
            await until("all, cut at \(lost)") { h.received.count == 4 && c.outbox.isEmpty }
            #expect(h.received.map(\.text) == ["m0", "m1", "m2", "m3"], "cut at \(lost)")
        }
    }
}

@MainActor
@Test func aReplyThatNeverComesOverALiveConnectionIsAskedForAgain() async {
    let m = FakeMachine("studio"), h = m.host(one)
    let b = Bench(m), c = await open(b)
    h.fates = [.silent, .silent]
    c.send("Once", photos: [], delivery: .queue)
    await until("sent") { c.outbox.isEmpty && h.received.count == 1 }
    #expect(m.relays == 1)
}

@MainActor
@Test func aMessageGoesOutThoughTheConversationIsClosedAtOnce() async {
    let m = FakeMachine("studio"), h = m.host(one)
    let b = Bench(m)
    do {
        let c = await open(b)
        c.send("Bye", photos: [], delivery: .queue)
        c.close()
    }
    await until("sent") { h.received.map(\.text) == ["Bye"] }
    await until("closed") { h.connected == 0 }
}

@MainActor
@Test func closedAndOpenedAtOnceItStaysConnected() async {
    let m = FakeMachine("studio"), h = m.host(one)
    let b = Bench(m), c = await open(b)
    for _ in 0..<5 {
        c.close()
        c.open()
    }
    await until("live") { c.connection == .live }
    try? await Task.sleep(for: .milliseconds(30))
    #expect(c.connection == .live && c.isLive && h.connected == 1)
    c.send("Still here", photos: [], delivery: .queue)
    await until("sent") { h.received.count == 1 && c.outbox.isEmpty }
}

// A repeat may be the first the host sees of a message, so it is whole.

private let desk = Photo(name: "desk.jpg", data: Data([1, 2, 3]))

@MainActor
@Test(arguments: [true, false])
func aRepeatCarriesThePhotosToo(arrived: Bool) async {
    let m = FakeMachine("studio"), h = m.host(one)
    let b = Bench(m), c = await open(b)
    h.fates = [arrived ? .lostAfter : .lostBefore, arrived ? .lostAfter : .lostBefore]
    c.send("Look", photos: [desk], delivery: .queue)
    await until("sent") { c.outbox.isEmpty && h.received.count == 1 }
    try? await Task.sleep(for: .milliseconds(50))
    #expect(h.received.map(\.images) == [["/images/1-desk.jpg"]])
    #expect(m.uploads.count == 1, "the file that lies there is used again")
}

/// An app that asked, and ended before the host got it.
@MainActor
private func ended(whileSending text: String, _ m: FakeMachine, _ h: Host) async -> (Bench, LiveConversation) {
    let b = Bench(m), c = await open(b)
    h.fates = [.lostBefore]
    c.send(text, photos: [desk], delivery: .queue)
    await until("asked") { h.fates.isEmpty }
    m.reach(false)
    await b.source.lock()
    #expect(h.received.isEmpty && c.outbox.map(\.text) == [text])
    b.reopen()
    return (b, c)
}

@MainActor
@Test func anAppThatEndedBeforeTheMessageArrivedSendsItWithItsPhotos() async {
    let m = FakeMachine("studio"), h = m.host(one)
    let (b, c) = await ended(whileSending: "Look", m, h)
    m.reach(true)
    await b.source.unlock()
    await until("sent") { h.received.count == 1 && b.source.conversation(c.ref).outbox.isEmpty }
    #expect(h.received.map(\.images) == [["/images/1-desk.jpg"]] && m.uploads.count == 1)
}

@MainActor
@Test func aRepeatUploadsAPhotoAgainThatTheMachineMayHaveRemoved() async {
    let m = FakeMachine("studio"), h = m.host(one)
    let (b, c) = await ended(whileSending: "Look", m, h)
    b.clock += 7 * 3600
    m.reach(true)
    await b.source.unlock()
    await until("sent") { h.received.count == 1 && b.source.conversation(c.ref).outbox.isEmpty }
    #expect(h.received.map(\.images) == [["/images/2-desk.jpg"]] && m.uploads.map(\.data) == [desk.data, desk.data])
}

@MainActor
@Test func aRepeatWhosePhotoIsGoneIsUncertainAndNeverSentWithoutIt() async {
    let m = FakeMachine("studio"), h = m.host(one)
    let (b, c) = await ended(whileSending: "Look", m, h)
    try? FileManager.default.removeItem(at: b.directory.appending(path: "machines/\(m.machine.id)/photos/\(desk.id.uuidString.lowercased())"))
    b.clock += 7 * 3600
    m.reach(true)
    await b.source.unlock()
    await until("uncertain") { b.source.conversation(c.ref).outbox.first?.step == .uncertain }
    try? await Task.sleep(for: .milliseconds(50))
    #expect(h.received.isEmpty)
    // Sent again by the user it says why it cannot be: this one was not.
    b.source.conversation(c.ref).resend(b.source.conversation(c.ref).outbox[0].id)
    await until("refused") { b.source.conversation(c.ref).outbox.first?.step == .refused("The photo is no longer on this phone.") }
    #expect(h.received.isEmpty)
}

@MainActor
@Test func aRepeatThatAnotherHostTakesNoPhotosOfIsUncertain() async {
    let m = FakeMachine("studio"), h = m.host(one)
    let (b, c) = await ended(whileSending: "Look", m, h)
    h.images = false
    m.reach(true)
    await b.source.unlock()
    await until("uncertain") { b.source.conversation(c.ref).outbox.first?.step == .uncertain }
    #expect(h.received.isEmpty)
}

@MainActor
@Test func aRepeatWhosePhotoCannotBeUploadedYetIsNotShownAsUnsent() async {
    let m = FakeMachine("studio"), h = m.host(one)
    let (b, c) = await ended(whileSending: "Look", m, h)
    b.clock += 7 * 3600
    m.losesUploads = true
    m.reach(true)
    await b.source.unlock()
    let d = b.source.conversation(c.ref)
    await until("tried") { m.uploads.count > 2 }
    #expect(d.outbox.first.map { $0.step == .sending || $0.step == .uploading } == true)
    m.losesUploads = false
    await until("sent") { h.received.count == 1 && d.outbox.isEmpty }
    #expect(h.received.first?.images.count == 1)
}

@MainActor
@Test func aPhotoTheHostNoLongerFindsIsUploadedAgainOnce() async {
    let m = FakeMachine("studio"), h = m.host(one)
    let b = Bench(m), c = await open(b)
    h.fates = [.refused("no-image")]
    c.send("Look", photos: [desk], delivery: .queue)
    await until("sent") { h.received.count == 1 && c.outbox.isEmpty }
    #expect(h.received.map(\.images) == [["/images/2-desk.jpg"]])
    // A host that never finds one is not asked for ever.
    h.fates = [.refused("no-image"), .refused("no-image")]
    c.send("Again", photos: [desk], delivery: .queue)
    await until("refused") { c.outbox.first?.step == .refused("No: no-image") }
    #expect(h.received.count == 1 && m.uploads.count == 4)
}
