import Testing
import Wire

@testable import Transcript

@Test func contentIsEqualUntilAnItemChanges() {
    let item = Item.with { $0.id = "i1"; $0.text = "a" }
    var changed = item
    changed.text = "ab"
    #expect(TranscriptContent(items: [item]) == TranscriptContent(items: [item]))
    #expect(TranscriptContent(items: [item]) != TranscriptContent(items: [changed]))
}
