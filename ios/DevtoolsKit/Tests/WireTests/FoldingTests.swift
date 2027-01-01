import Foundation
import Testing

@testable import Wire

private struct FoldingFile: Decodable {
    struct Checkpoint: Decodable {
        let seq: UInt64
        let cut: [String]
        let state: ConversationState
    }
    let start: ConversationState
    let events: [ConversationEvent]
    let checkpoints: [Checkpoint]
}

/// Every recorded conversation of both harnesses, and those made up for what
/// no recording shows, fold to the states the Go code wrote.
@Test func theRecordedConversationsFoldAsInGo() throws {
    let files = try examples("internal/ai/wire/testdata/folding")
    #expect(files.count >= 54)
    var checked = 0
    for (name, data) in files {
        let file = try JSONDecoder().decode(FoldingFile.self, from: data)
        var state = file.start, cut: Set<String> = [], checkpoints = file.checkpoints[...]
        for event in file.events {
            state.fold(event, cut: &cut)
            while let c = checkpoints.first, c.seq == event.seq {
                #expect(state == c.state, "\(name) after \(c.seq)")
                #expect(cut.sorted() == c.cut, "\(name) after \(c.seq)")
                checkpoints.removeFirst()
                checked += 1
            }
        }
        #expect(checkpoints.isEmpty, "\(name) has checkpoints that were never reached")
    }
    #expect(checked > files.count)
}

private func put(_ id: String, _ seq: UInt64) -> ConversationEvent {
    .with { $0.seq = seq; $0.kind = .harness; $0.harness = .with { $0.kind = .item; $0.item = .with { $0.id = id; $0.type = .agent } } }
}

/// The rule the examples leave out for its size: conv.MaxItems.
@Test func aboveFiveThousandItemsTheOldestTenthGoes() {
    var state = ConversationState(), cut: Set<String> = []
    state.omitted = 7
    state.history = 600
    for i in 0..<5000 { state.items.append(.with { $0.id = "i\(i)" }) }
    state.fold(put("i4999", 1), cut: &cut)
    #expect(state.items.count == 5000 && state.omitted == 7)
    state.fold(put("new", 2), cut: &cut)
    #expect(state.items.count == 4501 && state.omitted == 507 && state.history == 100)
    #expect(state.items.first?.id == "i500" && state.items.last?.id == "new")
}

@Test func theSegmentsAreBounded() {
    var state = ConversationState(), cut: Set<String> = []
    for i in 1...1001 {
        state.fold(.with { $0.seq = UInt64(i); $0.kind = .segment; $0.segment = .with { $0.harness = .codex; $0.at_item = i } }, cut: &cut)
    }
    #expect(state.segments.count == 1000 && state.segments.first?.at_item == 2)
}

@Test func whatThisBuildDoesNotKnowAsksForTheState() throws {
    func needs(_ json: String) throws -> Bool { try JSONDecoder().decode(ConversationEvent.self, from: Data(json.utf8)).needsState }
    #expect(try needs(#"{"kind":"resync"}"#))
    #expect(try needs(#"{"seq":4,"kind":"later","later":{}}"#))
    #expect(try needs(#"{"seq":4,"kind":"harness","harness":{"kind":"later"}}"#))
    #expect(try needs(#"{"seq":4,"kind":"rewind","rewind":{"item":"i"}}"#))
    #expect(try !needs(#"{"seq":4,"kind":"harness","harness":{"kind":"notice","notice":{"code":"later"}}}"#))
    #expect(try !needs(#"{"seq":4,"kind":"status","status":"later"}"#))
    var state = ConversationState.with { $0.title = "t" }, cut: Set<String> = []
    state.fold(.with { $0.seq = 9; $0.kind = "later" }, cut: &cut)
    #expect(state == .with { $0.title = "t"; $0.seq = 9 })
}

@Test func aTimeOfTheWireIsExact() throws {
    let a = try #require(WireTime("2026-12-29T09:41:00.123456789Z")), b = try #require(WireTime("2026-12-29T10:41:00.12345679+01:00"))
    #expect(a.seconds == 1_798_537_260 && a.nanoseconds == 123_456_789 && a < b && a.seconds == b.seconds)
    #expect(WireTime("2024-02-29T00:00:00Z")?.seconds == 1_709_164_800 && WireTime("1970-01-01T00:00:00-00:30")?.seconds == 1800)
    for bad in ["", "0001-01-01T00:00:00Z", "2026-12-29", "2026-12-29T09:41:00", "2026-13-29T09:41:00Z", "2026-12-29T09:41:00.Z", "2026-12-29T09:41:00Zx"] {
        #expect(WireTime(bad) == nil, "\(bad)")
    }
    #expect("aé".cut(bytes: 2) == "a" && "aé".cut(bytes: 3) == "aé" && "👍🏽".cut(bytes: 5) == "👍")
}

/// Both notices of a turn that hangs are shown until one says it goes on.
@Test(arguments: ["stalled", "retry_stalled"]) func aTurnThatHangsSaysSo(code: String) {
    func notice(_ code: String, _ seq: UInt64) -> ConversationEvent {
        .with { $0.seq = seq; $0.kind = .harness; $0.harness = .with { $0.kind = .notice; $0.notice = .with { $0.code = code; $0.text = "no answer" } } }
    }
    var state = ConversationState(), cut: Set<String> = []
    state.fold(notice(code, 1), cut: &cut)
    #expect(state.stall?.code == code && state.stall?.text == "no answer")
    state.fold(notice("another", 2), cut: &cut)
    #expect(state.stall?.code == code)
    state.fold(notice("stall_cleared", 3), cut: &cut)
    #expect(state.stall == nil)
}
