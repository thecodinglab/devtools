import Foundation
import Testing

@testable import Wire

/// The repository these sources lie in: the examples are the Go packages'
/// own, never copies.
let repository = URL(filePath: #filePath).deletingLastPathComponent().deletingLastPathComponent()
    .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()

func examples(_ directory: String) throws -> [(name: String, data: Data)] {
    try FileManager.default.contentsOfDirectory(at: repository.appending(path: directory), includingPropertiesForKeys: nil)
        .filter { ["json", "golden"].contains($0.pathExtension) }
        .sorted { $0.lastPathComponent < $1.lastPathComponent }
        .map { ($0.deletingPathExtension().lastPathComponent, try Data(contentsOf: $0)) }
}

/// What is left of a value without the members that say no more than a
/// missing one does.
func said(_ v: JSONValue, dropping: Set<String> = []) -> JSONValue? {
    switch v {
    case .null, .bool(false), .number(0), .string(""): return nil
    case .array(let a): return a.isEmpty ? nil : .array(a.map { said($0, dropping: dropping) ?? .null })
    case .object(let o):
        let m = o.filter { !dropping.contains($0.key) }.compactMapValues { said($0, dropping: dropping) }
        return m.isEmpty ? nil : .object(m)
    default: return v
    }
}

/// Decodes `data` as `type` and holds that encoding it says all the example
/// says: a member this module lacks, or spells differently, fails here.
func expectWhole<T: Message>(_ type: T.Type, _ data: Data, _ name: String, dropping: Set<String> = []) throws {
    let value = try JSONDecoder().decode(type, from: data)
    let again = try JSONDecoder().decode(JSONValue.self, from: JSONEncoder().encode(value))
    let want = try JSONDecoder().decode(JSONValue.self, from: data)
    #expect(said(again, dropping: dropping) == said(want, dropping: dropping), "\(name)")
}

/// The example without the envelope's members. No body has an "id" of its
/// own where the envelope has one.
func body(_ data: Data) throws -> Data {
    guard case .object(var o) = try JSONDecoder().decode(JSONValue.self, from: data) else { return data }
    if o["t"] != nil {
        o["t"] = nil
        o["id"] = nil
    }
    return try JSONEncoder().encode(JSONValue.object(o))
}

private func check(_ dir: String, _ types: [String: any Message.Type], dropping: Set<String> = [], ignoring: Set<String> = []) throws {
    var seen = Set<String>()
    for (name, data) in try examples(dir) {
        if ignoring.contains(name) { continue }
        let key = types[name] != nil ? name : name.split(separator: "-", omittingEmptySubsequences: false).prefix(name.hasPrefix("ok-") ? 2 : 1).joined(separator: "-")
        guard let type = types[key] else {
            #expect(ignoring.contains(key), "\(dir)/\(name) has no type here")
            continue
        }
        seen.insert(key)
        try expectWhole(type, body(data), "\(dir)/\(name)", dropping: dropping)
    }
    #expect(seen == Set(types.keys))
}

@Test func theCallsAndThePairing() throws {
    try check("internal/phone/phonewire/testdata/wire", [
        "info": Info.self, "ok-info": InfoReply.self,
        "items": Items.self, "ok-items": ItemsReply.self,
        "push.set": PushSet.self, "ok-push.set": PushSetReply.self,
        "push.test": PushTest.self, "ok-push.test": PushTest.Reply.self,
        "push.status": PushStatus.self, "ok-push.status": PushStatus.Reply.self,
        "ai.start": AIStart.self, "ok-ai.start": AIStart.Reply.self,
        "worktree.add": WorktreeAdd.self, "ok-worktree.add": WorktreeAdd.Reply.self,
        "image.put": ImagePut.self, "ok-image.put": ImagePut.Reply.self,
        "image.get": ImageGet.self, "ok-image.get": ImageGet.Reply.self,
        "worktree.diff": WorktreeDiff.self, "ok-worktree.diff": WorktreeDiff.Reply.self,
        "worktree.plan": WorktreePlan.self, "ok-worktree.plan": WorktreePlan.Reply.self,
        "worktree.merge": WorktreeMerge.self, "ok-worktree.merge": WorktreeMerge.Reply.self,
        "enroll.keys": EnrollKeys.self, "ok-enroll.keys": EnrollKeys.Reply.self,
        "enroll.proof": EnrollProof.self, "ok-enroll.proof": Done.self,
        "enroll.done": EnrollDone.self, "enroll.refused": EnrollRefused.self,
    ], ignoring: ["err"])
}

@Test func thePayloads() throws {
    try check("internal/phone/phonewire/testdata/push", ["payload": PushPayload.self], ignoring: ["activity"])
    let data = try Data(contentsOf: repository.appending(path: "internal/phone/phonewire/testdata/push/activity-needs-you.json"))
    struct Body: Decodable {
        struct APS: Decodable {
            let state: ActivityState
            enum CodingKeys: String, CodingKey { case state = "content-state" }
        }
        let aps: APS
    }
    let state = try JSONDecoder().decode(Body.self, from: data).aps.state
    #expect(state == ActivityState(state: "needs-you", since: 1_798_537_260, id: "8899aabbccddeeff0011223344556677"))
}

@Test func theServerMessagesTheAppUses() throws {
    let used: [String: any Message.Type] = [
        "welcome": ServerWelcome.self, "state.snapshot": StateSnapshot.self, "state.delta": StateDelta.self,
        "ai.search": Search.self, "ok-ai.search": Search.Reply.self, "view.set": ViewSet.self,
        "view.ok": ViewSet.Reply.self, "frame": Frame.self,
    ]
    // What the app leaves alone: the last upgrade, notices of a search, and
    // the directories of a window's own view.set.
    let dropping: Set<String> = ["upgraded", "notices"]
    for (name, data) in try examples("internal/proto/testdata/wire") {
        let key = name.hasPrefix("ok-") ? name : String(name.split(separator: "-")[0])
        guard let type = used[key], name != "view.set-dir" else { continue }
        try expectWhole(type, body(data), name, dropping: dropping)
    }
}

@Test func theConversationMessages() throws {
    try check("internal/ai/wire/testdata", [
        "ai.hello": AIHello.self, "ai.hello-reply": AIWelcome.self,
        "ai.hello-reply-features": AIWelcome.self, "ai.hello-reply-spawned": AIWelcome.self,
        "ai.state": AIState.self, "ai.state-reply": AIState.Reply.self, "ai.state-reply-limit": AIState.Reply.self,
        "ai.watch": AIWatch.self, "ai.event": AIEvent.self,
        "ai.send": AISend.self, "ai.send-reply": AISend.Reply.self,
        "ai.answer": AIAnswer.self, "ai.interrupt": AIInterrupt.self,
        "ai.item": AIItem.self, "ai.item-reply": AIItem.Reply.self,
        "ai.turn": AITurn.self, "ai.turn-reply": AITurn.Reply.self,
        "ai.turn-needs-you": AITurn.Reply.self, "ai.turn-needs-you-token": AITurn.Reply.self,
        "ai.cancel": AICancel.self, "ai.switch": AISwitch.self, "ai.switch-reply": Done.self,
        "ai.model": AIModel.self, "ai.compact": AICompact.self, "ai.command": AICommand.self,
        "ai.agent": AIAgent.self, "ai.agent-reply": AIAgent.Reply.self, "ai.agent-reply-workflow": AIAgent.Reply.self,
        "ai.rewind": AIRewind.self, "ai.fork": AIFork.self, "ai.fork-reply": AIFork.Reply.self,
        "ai.title": AITitle.self, "ai.unqueue": AIUnqueue.self, "ai.unqueue-reply": AIUnqueue.Reply.self,
        "ai.stopagent": AIStopAgent.self,
    ], dropping: ["credential"], ignoring: [
        // Errors, and what only tools and hosts say.
        "ai.err", "ai.tool", "ai.notify", "ai.complete", "ai.agent-no-transcript", "ai.turn-no-turn",
    ])
}

@Test func theFoldingExamplesDecodeWhole() throws {
    struct File: Decodable {
        struct Checkpoint: Decodable { let state: JSONValue }
        let start: JSONValue
        let events: [JSONValue]
        let checkpoints: [Checkpoint]
    }
    let files = try examples("internal/ai/wire/testdata/folding")
    #expect(files.count > 50)
    for (name, data) in files {
        let file = try JSONDecoder().decode(File.self, from: data)
        for state in [file.start] + file.checkpoints.map(\.state) {
            try expectWhole(ConversationState.self, JSONEncoder().encode(state), name)
        }
        for event in file.events {
            try expectWhole(ConversationEvent.self, JSONEncoder().encode(event), name)
        }
    }
}

@Test func theWordListIsTheMachines() throws {
    let text = try String(contentsOf: repository.appending(path: "internal/phone/phonewire/words.txt"), encoding: .utf8)
    #expect(wordList == text.split(separator: "\n").map(String.init))
    #expect(wordList.count == 2048)
}

@Test func aMessageDecodesFromLittleAndFromMore() throws {
    let empty = try JSONDecoder().decode(ServerAgent.self, from: Data("{}".utf8))
    #expect(empty == ServerAgent())
    let odd = try JSONDecoder().decode(ServerAgent.self, from: Data(#"{"title":null,"status":"dreaming","later":{"a":1}}"#.utf8))
    #expect(odd.title == "" && odd.status.rawValue == "dreaming" && odd.status != .idle)
    #expect(String(decoding: try JSONEncoder().encode(Items.with { $0.item = "i7" }), as: UTF8.self) == #"{"item":"i7"}"#)
}
