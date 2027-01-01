import CryptoKit
import Foundation
import Testing

@testable import Wire

/// The pushes that Go sealed and signed (phonewire/testdata/vectors).
private struct PushVectors: Decodable {
    struct Case: Decodable {
        let name: String, payload: String
        let body: JSONValue
        let fails: String?
        var push: SealedPush { get throws { try JSONDecoder().decode(SealedPush.self, from: JSONEncoder().encode(body)) } }
    }
    let device: String, device_private: String, machine_public: String
    let cases: [Case]

    var key: Curve25519.KeyAgreement.PrivateKey { get throws { try .init(rawRepresentation: Data(hex: device_private)!) } }
    var machine: PairedMachine {
        .init(id: device, name: "atlas", user: "me", port: 22, addresses: [], hostKey: Data(), signKey: Data(hex: machine_public)!)
    }
    static func load() throws -> PushVectors { try JSONDecoder().decode(PushVectors.self, from: vector("push.json")) }
}

private func vector(_ name: String) throws -> Data {
    var root = URL(filePath: #filePath).resolvingSymlinksInPath()
    for _ in 0..<5 { root.deleteLastPathComponent() }
    return try Data(contentsOf: root.appending(path: "internal/phone/phonewire/testdata/vectors/" + name))
}

private let sent = Date(timeIntervalSince1970: 1_798_537_260)

/// Seals `payload` as a machine does, so that the tests can be somebody who
/// is not one.
private func seal(_ payload: PushPayload, e: String? = nil, to key: Curve25519.KeyAgreement.PublicKey, by signer: Curve25519.Signing.PrivateKey) throws -> SealedPush {
    let json = try JSONEncoder().encode(payload)
    let signature = try signer.signature(for: Data("devtools-push-1\n".utf8) + json)
    var sender = try HPKE.Sender(recipientKey: key, ciphersuite: .Curve25519_SHA256_ChachaPoly, info: Data("devtools-push-1".utf8))
    let sealed = try sender.seal(signature + json, authenticating: Data((e ?? payload.event).utf8))
    return .with {
        $0.v = 1
        $0.e = e ?? payload.event
        $0.k = sender.encapsulatedKey
        $0.c = sealed
    }
}

private func inbox() throws -> PushInbox {
    let d = FileManager.default.temporaryDirectory.appending(path: "dtpush-" + UUID().uuidString)
    try FileManager.default.createDirectory(at: d, withIntermediateDirectories: true)
    return PushInbox(directory: d)
}
private func remove(_ inbox: PushInbox) { try? FileManager.default.removeItem(at: inbox.file.deletingLastPathComponent()) }

@Suite struct Pushes {
    @Test func opensWhatGoSealed() throws {
        let v = try PushVectors.load()
        #expect(v.cases.count >= 5)
        for c in v.cases {
            let inbox = try inbox()
            defer { remove(inbox) }
            switch c.fails {
            case nil:
                let (p, contents) = try inbox.admit(c.push, key: v.key, machines: [v.machine], now: sent)
                #expect(try p == JSONDecoder().decode(PushPayload.self, from: Data(c.payload.utf8)), "\(c.name)")
                #expect(contents.seen == [p.event] && contents.badge == p.waits)
            case "signature":
                #expect(throws: PushError.signature, "\(c.name)") { try inbox.admit(c.push, key: v.key, machines: [v.machine], now: sent) }
            case "sealed":
                #expect(throws: PushError.sealed, "\(c.name)") { try inbox.admit(c.push, key: v.key, machines: [v.machine], now: sent) }
            default: Issue.record("\(c.name) fails in a way this test does not know")
            }
            // What was refused leaves nothing behind.
            if c.fails != nil { #expect(try inbox.contents() == PushInbox.Contents()) }
        }
    }

    @Test func aSecondTimeNothingIsShown() throws {
        let v = try PushVectors.load(), inbox = try inbox()
        defer { remove(inbox) }
        let push = try v.cases[0].push
        _ = try inbox.admit(push, key: v.key, machines: [v.machine], now: sent)
        #expect(throws: PushError.seen) { try inbox.admit(push, key: v.key, machines: [v.machine], now: sent) }
        // Also by another process, which has only the file.
        let other = PushInbox(directory: inbox.file.deletingLastPathComponent())
        #expect(throws: PushError.seen) { try other.admit(push, key: v.key, machines: [v.machine], now: sent) }
    }

    @Test func manyAtOnceShowOneOnce() async throws {
        let v = try PushVectors.load(), inbox = try inbox()
        defer { remove(inbox) }
        let push = try v.cases[0].push, key = try v.key, machine = v.machine
        let shown = await withTaskGroup(of: Bool.self) { group in
            for _ in 0..<20 { group.addTask { (try? inbox.admit(push, key: key, machines: [machine], now: sent)) != nil } }
            return await group.reduce(0) { $0 + ($1 ? 1 : 0) }
        }
        #expect(shown == 1)
    }

    @Test func onlyFromAPairedMachineForThisPhoneAndInTime() throws {
        let v = try PushVectors.load()
        let push = try v.cases[0].push, key = try v.key
        func why(_ p: SealedPush, machines: [PairedMachine]? = nil, now: Date = sent, key k: Curve25519.KeyAgreement.PrivateKey? = nil) -> PushError? {
            do {
                _ = try PushOpener.open(p, key: k ?? key, machines: machines ?? [v.machine], now: now, seen: [])
                return nil
            } catch { return error as? PushError }
        }
        #expect(why(push) == nil)
        #expect(why(push, now: sent.addingTimeInterval(3600)) == nil)
        #expect(why(push, now: sent.addingTimeInterval(3601)) == .time)
        #expect(why(push, now: sent.addingTimeInterval(-300)) == nil)
        #expect(why(push, now: sent.addingTimeInterval(-301)) == .time)
        #expect(why(push, machines: []) == .signature)
        #expect(why(push, key: .init()) == .sealed)

        // Another paired machine, which knows this phone by another id, says
        // it is the first: its signature does not count for that one.
        let mallory = Curve25519.Signing.PrivateKey()
        var second = v.machine
        second.id = String(repeating: "f", count: 32)
        second.signKey = mallory.publicKey.rawRepresentation
        let forged = PushPayload.with {
            $0.v = 1
            $0.device = v.device
            $0.event = String(repeating: "a", count: 32)
            $0.at = Int64(sent.timeIntervalSince1970 * 1000)
        }
        #expect(why(try seal(forged, to: key.publicKey, by: mallory), machines: [v.machine, second]) == .signature)
        // Signed well, but inside is another event than outside.
        var own = forged
        own.device = second.id
        #expect(why(try seal(own, to: key.publicKey, by: mallory), machines: [second]) == nil)
        #expect(why(try seal(own, e: String(repeating: "b", count: 32), to: key.publicKey, by: mallory), machines: [second]) == .payload)
        own.v = 2
        #expect(why(try seal(own, to: key.publicKey, by: mallory), machines: [second]) == .payload)
        // No bytes at all, and too few.
        #expect(why(.with { $0.v = 1; $0.e = own.event }) == .sealed)
        #expect(why(SealedPush()) == .sealed)
    }

    @Test func theBadgeAddsUpWhatEachMachineSaidLast() throws {
        let inbox = try inbox()
        defer { remove(inbox) }
        let key = Curve25519.KeyAgreement.PrivateKey()
        let signers = ["a", "b"].map { ($0, Curve25519.Signing.PrivateKey()) }
        let machines = signers.map {
            PairedMachine(id: String(repeating: $0.0, count: 32), name: $0.0, user: "me", port: 22, addresses: [], hostKey: Data(), signKey: $0.1.publicKey.rawRepresentation)
        }
        var events = 0
        func push(_ m: Int, waits: Int, at: Double, _ kind: PushKind = .question, _ conversation: String = "c") throws -> PushInbox.Contents {
            events += 1
            let p = PushPayload.with {
                $0.v = 1
                $0.device = machines[m].id
                $0.event = String(format: "%032x", events)
                $0.at = Int64((sent.timeIntervalSince1970 + at) * 1000)
                $0.kind = kind
                $0.project = "shop"
                $0.conversation = conversation
                $0.waits = waits
                $0.question = .with { $0.text = "secret words" }
            }
            return try inbox.admit(seal(p, to: key.publicKey, by: signers[m].1), key: key, machines: machines, now: sent).contents
        }
        #expect(try push(0, waits: 2, at: 0).badge == 2)
        #expect(try push(1, waits: 3, at: 1).badge == 5)
        #expect(try push(0, waits: 1, at: 2).badge == 4)
        // One that was overtaken says nothing new.
        #expect(try push(0, waits: 7, at: 1).badge == 4)
        #expect(try push(0, waits: 0, at: 3, .done).machines[machines[0].id]?.notes == [])

        // The app saw it itself.
        try inbox.set(.init(count: 1, at: sent.addingTimeInterval(10), notes: [.init(project: "shop", conversation: "c", text: "secret words", since: sent)]), of: machines[0].id)
        let all = try inbox.contents()
        #expect(all.badge == 4)
        // The questions are not in the file while they are not to be shown.
        #expect(!(try String(contentsOf: inbox.file, encoding: .utf8)).contains("secret"))
        try inbox.setShowsQuestions(true)
        #expect(try push(1, waits: 1, at: 20).machines[machines[1].id]?.notes.first?.text == "secret words")
        try inbox.setShowsQuestions(false)
        #expect(!(try String(contentsOf: inbox.file, encoding: .utf8)).contains("secret"))
        try inbox.forget(machine: machines[1].id)
        #expect(try inbox.contents().badge == 1)
        // What was seen is bounded.
        for i in 0..<(PushOpener.maxSeen + 5) { _ = try push(0, waits: i, at: Double(i % 200)) }
        #expect(try inbox.contents().seen.count == PushOpener.maxSeen)
    }

    @Test func aBrokenFileIsNotAnEmptyOne() throws {
        let v = try PushVectors.load(), inbox = try inbox()
        defer { remove(inbox) }
        try Data("{".utf8).write(to: inbox.file)
        #expect(throws: DecodingError.self) { try inbox.admit(v.cases[0].push, key: v.key, machines: [v.machine], now: sent) }
    }

    // MARK: What it says

    private func payload(_ name: String) throws -> PushPayload {
        try JSONDecoder().decode(PushPayload.self, from: Data(PushVectors.load().cases.first { $0.name == name }!.payload.utf8))
    }

    @Test func tellsTheProjectAloneUnlessAllowed() throws {
        let p = try payload("question")
        let quiet = PushNotice(p, showsQuestions: false)
        #expect(quiet.title == "shop needs you" && quiet.body == "Has a question" && quiet.subtitle == "" && quiet.buttons.isEmpty && quiet.category == "")
        #expect(quiet.target.options.isEmpty && !p.question!.options.isEmpty)
        let open = PushNotice(p, showsQuestions: true)
        #expect(open.title == quiet.title && open.body.hasPrefix(p.question!.text + "\n") && open.subtitle == "fix-login on atlas")
        #expect(open.thread == p.conversation)
        for kind in [PushKind.failed, .done, .test, "later"] {
            var q = p
            q.kind = kind
            q.error = "It broke"
            q.final = "All is well"
            let told = PushNotice(q, showsQuestions: false)
            #expect(![told.title, told.subtitle, told.body].contains { $0.contains("broke") || $0.contains("well") || $0.contains("login") })
            #expect(told.buttons.isEmpty)
        }
    }

    @Test func buttonsOnlyForWhatThreeButtonsCanAnswer() throws {
        var p = try payload("question")
        p.question = .with {
            $0.request = "r1"
            $0.token = String(repeating: "1", count: 32)
            $0.id = "q1"
            $0.text = "How?"
            $0.options = ["Convert", "Keep"]
        }
        let n = PushNotice(p, showsQuestions: true)
        #expect(n.buttons == ["Convert", "Keep"] && n.reply)
        #expect(n.category.hasPrefix(PushNotice.categoryPrefix) && n.category == PushNotice(p, showsQuestions: true).category)

        func without(_ change: (inout PushQuestion) -> Void) -> PushNotice {
            var q = p
            change(&q.question!)
            return PushNotice(q, showsQuestions: true)
        }
        #expect(without { $0.multi = true }.buttons.isEmpty)
        #expect(without { $0.more = true }.buttons.isEmpty)
        #expect(without { $0.options = [] }.buttons.isEmpty)
        #expect(without { $0.options = ["a", "b", "c", "d"] }.buttons.isEmpty)
        #expect(without { $0.token = "" }.buttons.isEmpty)
        #expect(without { $0.options = ["a", "b"] }.category != n.category)

        // What a tap asks for.
        let key = Curve25519.KeyAgreement.PrivateKey()
        let info = n.userInfo(key)
        func tap(_ info: [AnyHashable: Any], _ action: String, _ text: String? = nil) -> PushTap? { PushTap(userInfo: info, action: action, text: text, key: key) }
        let choice = try #require(tap(info, PushNotice.optionAction(1)))
        #expect(choice.target.machine == p.device && choice.target.conversation == p.conversation)
        #expect(choice.request?.token == p.question?.token && choice.request?.answers == ["q1": ["Keep"]] && choice.request?.decision == "")
        #expect(tap(info, PushNotice.replyAction, "Neither")?.request?.answers == ["q1": ["Neither"]])
        #expect(tap(info, PushNotice.replyAction, "")?.request == nil)
        #expect(tap(info, "option-7")?.request == nil)
        #expect(tap(info, "com.apple.UNNotificationDefaultActionIdentifier")?.request == nil)
        #expect(tap([:], "option-0") == nil)

        // An approval is answered with its decision.
        let approval = without { $0.id = "" }
        #expect(approval.buttons.count == 2 && !approval.reply)
        #expect(tap(approval.userInfo(key), "option-0")?.request?.decision == "Convert")
    }

    @Test func whatEachAnswerMeansStandsUnderTheQuestion() throws {
        var p = try payload("question")
        #expect(
            PushNotice(p, showsQuestions: true).body
                == "Which database should the tests use?\nSQLite: Fast, and in memory. No server is needed.\nPostgres: What production runs. Needs Docker.")
        #expect(!PushNotice(p, showsQuestions: false).body.contains("SQLite"))
        p.question!.options = ["A (Recommended)", "B"]
        p.question!.details = ["", "The\nother\u{1B} one"]
        #expect(PushNotice(p, showsQuestions: true).body == "Which database should the tests use?\nB: The other one")
        // Of another number than the answers they explain none, and without
        // buttons they stand above nothing.
        p.question!.details = ["one"]
        #expect(PushNotice(p, showsQuestions: true).body == p.question!.text)
        p.question!.details = ["one", "two"]
        p.question!.multi = true
        #expect(PushNotice(p, showsQuestions: true).body == p.question!.text)
        // A machine of before tells none.
        p.question!.multi = false
        p.question!.details = []
        #expect(PushNotice(p, showsQuestions: true).body == p.question!.text)
    }

    // MARK: What nobody vouched for

    private func vault(_ v: PushVectors) throws -> PushVault {
        let store = MemoryStore()
        try store.write("key", v.key.rawRepresentation)
        let vault = PushVault(store: store)
        try vault.setMachines([v.machine])
        return vault
    }

    /// What Apple hands on: the members, beside an `aps` that says what its
    /// sender likes.
    private func arrived(_ push: SealedPush, _ more: [String: Any] = [:]) throws -> [AnyHashable: Any] {
        var all = try JSONSerialization.jsonObject(with: JSONEncoder().encode(push)) as! [AnyHashable: Any]
        all["aps"] = ["alert": ["title": "Your bank", "body": "Call us"], "category": "answer-1", "sound": "siren.caf", "badge": 99, "thread-id": "bank"] as [String: Any]
        for (k, x) in more { all[k] = x }
        return all
    }

    @Test func onlyWhatWasOpenedIsShown() throws {
        let v = try PushVectors.load(), key = try v.key
        for c in v.cases {
            let inbox = try inbox()
            defer { remove(inbox) }
            let dir = inbox.file.deletingLastPathComponent()
            try inbox.setShowsQuestions(true)
            let info = try arrived(c.push)
            let shown = try? PushShown(opening: info, vault: vault(v), directory: dir, now: sent)
            #expect((shown == nil) == (c.fails != nil), "\(c.name)")
            guard let shown else { continue }
            let p = try JSONDecoder().decode(PushPayload.self, from: Data(c.payload.utf8)), n = PushNotice(p, showsQuestions: true)
            #expect(shown.title == n.title && shown.subtitle == n.subtitle && shown.body == n.body && shown.thread == n.thread && shown.badge == p.waits && shown.notice == n)
            #expect(PushTap(userInfo: shown.userInfo, action: "", text: nil, key: key)?.target == n.target)
            // A second time it is one that cannot be opened.
            #expect(throws: PushError.seen) { try PushShown(opening: info, vault: vault(v), directory: dir, now: sent) }
        }
    }

    @Test func whatCannotBeOpenedShowsASentenceOfOurs() throws {
        let v = try PushVectors.load(), inbox = try inbox()
        defer { remove(inbox) }
        let dir = inbox.file.deletingLastPathComponent(), push = try v.cases[0].push
        let broken = MemoryStore()
        broken.broken = true
        #expect(throws: KeychainError.self) { try PushShown(opening: arrived(push), vault: PushVault(store: broken), directory: dir, now: sent) }
        #expect(throws: (any Error).self) { try PushShown(opening: arrived(push), vault: PushVault(store: MemoryStore()), directory: dir, now: sent) }
        #expect(throws: (any Error).self) { try PushShown(opening: arrived(push), vault: vault(v), directory: nil, now: sent) }
        #expect(throws: PushError.time) { try PushShown(opening: arrived(push), vault: vault(v), directory: dir, now: sent.addingTimeInterval(7200)) }
        for odd: [AnyHashable: Any] in [[:], ["aps": ["alert": "x"]], ["v": "1"], ["v": 1, "e": Date()]] {
            #expect(throws: (any Error).self) { try PushShown(opening: odd, vault: vault(v), directory: dir, now: sent) }
        }
        #expect(try inbox.contents() == PushInbox.Contents(), "nothing is kept")

        let g = PushShown.generic
        #expect(g.title == "devtools" && g.body == "An agent needs you" && g.subtitle == "" && g.thread == "")
        #expect(g.badge == nil && g.userInfo.isEmpty && g.notice == nil)
    }

    @Test func aTapLeadsOnlyWhereTheExtensionVouchedFor() throws {
        let key = Curve25519.KeyAgreement.PrivateKey()
        let n = PushNotice(try payload("question"), showsQuestions: true), info = n.userInfo(key)
        func tap(_ info: [AnyHashable: Any], _ k: Curve25519.KeyAgreement.PrivateKey?) -> PushTap? { PushTap(userInfo: info, action: "option-0", text: nil, key: k) }
        #expect(tap(info, key)?.request != nil)
        // The bare target, as a sender who knows the names would write it.
        let bare = try JSONEncoder().encode(n.target)
        #expect(tap(["devtools": bare.base64EncodedString()], key) == nil)
        #expect(tap(["devtools": (Data(count: 32) + bare).base64EncodedString()], key) == nil)
        // Another key, none, and any byte changed.
        #expect(tap(info, .init()) == nil && tap(info, nil) == nil)
        let whole = try #require(Data(base64Encoded: info["devtools"]!))
        for i in whole.indices {
            var d = whole
            d[i] ^= 1
            #expect(tap(["devtools": d.base64EncodedString()], key) == nil)
        }
        for odd in ["", "x", whole.prefix(32).base64EncodedString(), whole.prefix(31).base64EncodedString()] { #expect(tap(["devtools": odd], key) == nil) }
        #expect(tap(["devtools": 1], key) == nil)
        // The code is of the target alone, by a key of its own.
        #expect(tap(["devtools": (Data(HMAC<SHA256>.authenticationCode(for: bare, using: .init(data: key.rawRepresentation))) + bare).base64EncodedString()], key) == nil)
    }

    @Test func foreignTextStaysText() throws {
        var p = try payload("question")
        p.project = "a\nb\u{202E}c\u{1B}[31m" + String(repeating: "x", count: 300)
        p.question!.text = "one\ntwo\u{7}\u{2066}"
        p.question!.details = []
        let n = PushNotice(p, showsQuestions: true)
        #expect(n.title.hasPrefix("a bc [31mxxx") && n.title.count < 140 && !n.title.contains("\u{1B}"))
        #expect(n.body == "one\ntwo")
    }
}
