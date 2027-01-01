import Foundation
import Testing

@testable import Wire

@Test func aMessageComesBackHoweverItsBytesAreCut() throws {
    let first = try encode(Items.with { $0.conversation = "c"; $0.limit = 3 }, id: 7)
    let second = try encode(AIEvent.with { $0.event = .with { $0.kind = .title; $0.title = "a/b ä" } }, type: AIEvent.type, id: nil)
    let all = first + second
    for size in [1, 3, 5, all.count] {
        var d = FrameDecoder(), got: [Envelope] = []
        for i in stride(from: 0, to: all.count, by: size) { got += try d.add(all[i..<min(i + size, all.count)]) }
        #expect(got.map(\.type) == ["items", "ai.event"] && got.map(\.id) == [7, nil] && !d.isPartial)
        #expect(try got[0].decode(Items.self) == .with { $0.conversation = "c"; $0.limit = 3 })
        #expect(try got[1].decode(AIEvent.self).event.title == "a/b ä")
    }
}

@Test func aLengthThatIsNoneAndABodyThatIsNoneEndTheChannel() throws {
    let bad: [[UInt8]] = [[0, 0, 0, 0], [0, 0x40, 0, 1], [0xFF, 0xFF, 0xFF, 0xFF], [0, 0, 0, 2, 0x7B, 0x7D], [0, 0, 0, 2, 0x5B, 0x5D], [0, 0, 0, 1, 0x20]]
    for bytes in bad {
        var d = FrameDecoder()
        #expect(throws: LinkError.self) { try d.add(Data(bytes)) }
    }
    var d = FrameDecoder()
    #expect(try d.add(Data([0, 0x40, 0, 0, 1])).isEmpty && d.isPartial)
    #expect(throws: LinkError.self) { try encode(ImagePut.with { $0.name = String(repeating: "x", count: maxMessage) }, id: 1) }
}

@Test func bytesBehindAReplyStayBytes() throws {
    let photo = Data([0, 0, 0, 0, 1, 2])
    var d = FrameDecoder()
    d.append(try encode(ImageGet.Reply.with { $0.size = 6 }, type: "ok", id: 1) + photo.prefix(2))
    let reply = try #require(try d.next())
    #expect(try reply.reply(ImageGet.Reply.self).size == 6)
    #expect(d.rest() == photo.prefix(2) && d.rest().isEmpty)
}

@Test func anErrIsItsError() throws {
    let e = try Envelope(Data(#"{"t":"err","id":3,"code":"moved","text":"main moved","later":1}"#.utf8))
    #expect(e.refusal == .refused(code: "moved", text: "main moved"))
    #expect(throws: LinkError.refused(code: "moved", text: "main moved")) { try e.reply(Done.self) }
    let odd = try Envelope(Data(#"{"t":"err","id":3,"code":null}"#.utf8))
    #expect(odd.refusal == .refused(code: "", text: ""))
}

@Test func everyServerAndConversationExampleHasAnEnvelope() throws {
    for dir in ["internal/proto/testdata/wire", "internal/ai/wire/testdata", "internal/phone/phonewire/testdata/wire"] {
        for (name, data) in try examples(dir) { #expect(throws: Never.self, "\(name)") { try Envelope(data) } }
    }
}

@Test func aMissingMessageInAMessageSaysNothing() throws {
    let state = try JSONDecoder().decode(ConversationState.self, from: Data(#"{"id":"c"}"#.utf8))
    #expect(state == .with { $0.id = "c" })
    let frame = try JSONDecoder().decode(Frame.self, from: Data(#"{"pane":"p","cursor":null}"#.utf8))
    #expect(frame.cursor == TerminalCursor() && frame.modes == TerminalModes())
}

@Test func aClientIDCarriesItsTimeAndSortsByIt() {
    let id = clientID(at: Date(timeIntervalSince1970: 1_798_537_260.5))
    let digits = id.replacingOccurrences(of: "-", with: "")
    #expect(UInt64(digits.prefix(12), radix: 16) == 1_798_537_260_500)
    #expect(Array(digits)[12] == "7" && "89ab".contains(Array(digits)[16]) && id == id.lowercased())
    #expect(id < clientID(at: Date(timeIntervalSince1970: 1_798_537_261)) && id != clientID(at: Date(timeIntervalSince1970: 1_798_537_260.5)))
}
