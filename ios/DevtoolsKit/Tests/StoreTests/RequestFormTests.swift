import Foundation
import Testing
import Wire

@testable import Store

private func ask(_ text: String, _ options: [String], multi: Bool = false, other: Bool = false, secret: Bool = false) -> Question {
    .with { $0.id = "id:" + text; $0.text = text; $0.options = options.map { o in .with { $0.label = o } }; $0.multi = multi; $0.other = other; $0.secret = secret }
}

@Test func aTapChoosesAndASecondOneTakesItBack() {
    var f = RequestForm(.with { $0.id = "r"; $0.token = "t"; $0.kind = .question; $0.questions = [ask("Q", ["A", "B"], other: true)] }, harness: .claude)
    #expect(f.answer == nil && !f.isAnswered && f.takesWords)
    f.choose("A")
    f.choose("B")
    #expect(f.isChosen("B") && !f.isChosen("A") && f.answer?.answers == ["id:Q": ["B"]] && f.answer?.token == "t" && f.answer?.request == "r")
    f.choose("B")
    f.choose("no such option")
    #expect(f.answer == nil)
    // Own words and a choice replace each other.
    f.choose("A")
    f.ownWords = "  neither \n"
    #expect(!f.isChosen("A") && f.answer?.answers == ["id:Q": ["neither"]])
    f.choose("A")
    #expect(f.ownWords == "" && f.answer?.answers == ["id:Q": ["A"]])
}

@Test func severalQuestionsAreAskedInTurnAndAnsweredTogether() {
    let r = OpenRequest.with { $0.kind = .question; $0.questions = [ask("Formats", ["CSV", "Excel", "JSON"], multi: true, other: true), ask("Rows", ["Skip", "Stop"]), ask("Key", [], secret: true)] }
    var f = RequestForm(r, harness: .codex)
    f.goOn()
    #expect(f.index == 0 && f.next?.text == "Rows", "no answer, no next one")
    f.choose("JSON")
    f.choose("CSV")
    f.ownWords = "YAML"
    f.goOn()
    #expect(f.index == 1 && f.answer == nil && !f.takesWords)
    f.ownWords = "ignored"
    #expect(f.ownWords == "")
    f.choose("Skip")
    f.goOn()
    f.ownWords = "s3cret"
    f.goOn()
    #expect(f.index == 2 && f.next == nil)
    f.goBack()
    f.goBack()
    #expect(f.isChosen("CSV") && f.ownWords == "YAML")
    #expect(f.answer?.answers == ["id:Formats": ["CSV", "JSON", "YAML"], "id:Rows": ["Skip"], "id:Key": ["s3cret"]])
    #expect(f.following(r) == f && f.following(.with { $0.id = "other"; $0.kind = .question }).answer == nil)
}

@Test func anApprovalHasTheDecisionsOfItsHarnessAndADecline() {
    let r = OpenRequest.with { $0.kind = .approval; $0.decisions = ["allow", "deny"] }
    var f = RequestForm(r, harness: .claude)
    #expect(f.answer == nil)
    f.decide("later")
    f.decide("allow")
    #expect(f.answer?.decision == "allow" && f.answer?.content == nil)
    #expect(f.takesReason && f.decline("use the\n bench  here")?.message == "use the bench here" && f.decline()?.decision == "deny")
    // Codex: its cancel would interrupt the turn, and it takes no reason.
    let codex = RequestForm(.with { $0.kind = .approval; $0.decisions = ["accept", "acceptForSession", "cancel", "decline"] }, harness: .codex)
    #expect(!codex.takesReason && codex.decline("because") == { var a = Answer(request: "", token: ""); a.decision = "decline"; return a }())
    #expect(!RequestForm(.with { $0.kind = .approval; $0.decisions = ["accept"] }, harness: .codex).canDecline)
    let question = RequestForm(.with { $0.id = "q"; $0.kind = .question; $0.questions = [ask("Q", ["A"])] }, harness: .claude)
    #expect(question.decline("no") == { var a = Answer(request: "q", token: ""); a.message = "no"; return a }())
}

@Test func aReasonSaysNoAndIsNotLostByTappingDeny() {
    var f = RequestForm(.with { $0.kind = .approval; $0.decisions = ["allow", "deny"] }, harness: .claude)
    f.reason = "  "
    #expect(f.decision.isEmpty, "a space is no reason")
    f.reason = "use the\n bench"
    #expect(f.decision == "deny" && f.answer?.message == "use the bench")
    f.decide("deny")
    #expect(f.answer?.decision == "deny" && f.answer?.message == "use the bench")
    // The other decision has no reason, and is taken back as ever.
    f.decide("allow")
    #expect(f.reason.isEmpty && f.answer?.decision == "allow" && f.answer?.message == "")
    f.decide("allow")
    #expect(f.answer == nil)
    f.decide("deny")
    f.decide("deny")
    #expect(f.answer == nil, "without a reason a second tap takes it back")
    var codex = RequestForm(.with { $0.kind = .approval; $0.decisions = ["accept", "decline"] }, harness: .codex)
    codex.reason = "no"
    #expect(codex.reason.isEmpty && codex.decision.isEmpty)
}

private let schema = #"""
{"type":"object","properties":{"region":{"type":"string","title":"Region","description":"Where"},"detail":{"type":"integer","minimum":1,"maximum":18,"default":14},
"access_token":{"type":"string"},"cache":{"type":"boolean","default":true},"kind":{"type":"string","enum":["r","v"],"enumNames":["Raster","Vector"]},
"tags":{"type":"array","items":{"anyOf":[{"const":"a","title":"One"},{"const":"b","title":"Two"}]}},"mail":{"type":"string","format":"email"},"odd":{"type":"object","properties":{"region":{}}}},
"required":["region","access_token","kind"]}
"""#

@Test func theFormOfAToolServer() throws {
    var f = RequestForm(.with { $0.id = "7"; $0.token = "t"; $0.kind = .elicitation; $0.decisions = ["accept", "decline", "cancel"]; $0.schema = schema }, harness: .codex)
    #expect(f.fields.map(\.name) == ["region", "detail", "access_token", "cache", "kind", "tags", "mail", "odd"], "in the order of the text")
    #expect(f.fields.filter(\.hidden).map(\.name) == ["access_token"] && f.fields[0].title == "Region" && f.fields[0].help == "Where")
    #expect(f.fields[4].kind == .choice([.init(value: "r", title: "Raster"), .init(value: "v", title: "Vector")], many: false) && f.fields[7].kind == .json)
    #expect(f.wrong == ["region": .missing, "access_token": .missing, "kind": .missing] && f.answer == nil)
    f.values["region"] = .text("Tyrol")
    f.values["access_token"] = .text("x")
    f.values["kind"] = .chosen(["v"])
    #expect(f.answer?.content == .object(["region": .string("Tyrol"), "detail": .number(14), "access_token": .string("x"), "cache": .bool(true), "kind": .string("v")]))
    f.values["detail"] = .text("19")
    #expect(f.wrong == ["detail": .tooLarge(18)])
    f.values["detail"] = .text("1.5")
    #expect(f.wrong == ["detail": .notANumber])
    f.values["detail"] = .text("")
    f.values["mail"] = .text("nobody")
    f.values["odd"] = .text("{")
    #expect(f.wrong == ["mail": .notThis(format: "email"), "odd": .notThis(format: "json")])
    f.values["mail"] = .text("a@b.example")
    f.values["odd"] = .text(#"{"region":1}"#)
    f.values["tags"] = .chosen(["b"])
    let a = try #require(f.answer)
    #expect(a.decision == "accept" && a.content == .object(["region": .string("Tyrol"), "access_token": .string("x"), "cache": .bool(true), "kind": .string("v"), "tags": .array([.string("b")]), "mail": .string("a@b.example"), "odd": .object(["region": .number(1)])]))
    #expect(f.decline("why")?.decision == "decline" && f.decline("why")?.message == "")
    // A server that sends no schema gets an empty object.
    #expect(RequestForm(.with { $0.kind = .elicitation; $0.decisions = ["accept"] }, harness: .claude).answer?.content == .object([:]))
}

@Test func anotherChoiceIsNeverSentAsTheAnswerNobodyConfirmed() {
    let r = OpenRequest.with { $0.id = "r"; $0.token = "t"; $0.kind = .approval; $0.decisions = ["allow", "deny"] }
    var f = RequestForm(r, harness: .claude)
    f.decide("allow")
    let allow = f.answer!, lost = Answering.notConfirmed(allow)
    #expect(f.again(lost) == allow && f.again(.none) == nil && f.again(.refused(.notSent)) == nil)
    f.decide("deny")
    #expect(f.again(lost) == nil && f.answer?.decision == "deny")
    f.reason = "Not here"
    #expect(f.again(lost) == nil)
    f.decide("allow")
    #expect(f.again(lost) == allow, "the same once more")
    // The app was ended meanwhile: the form is empty.
    #expect(RequestForm(r, harness: .claude).again(lost) == allow)

    // One question of several was changed: there is nothing to send yet.
    let q = OpenRequest.with { $0.kind = .question; $0.questions = [ask("Rows", ["Skip", "Stop"]), ask("Key", ["A", "B"])] }
    var g = RequestForm(q, harness: .codex)
    g.choose("Skip")
    g.goOn()
    g.choose("A")
    let both = Answering.notConfirmed(g.answer!)
    #expect(g.again(both) != nil)
    g.choose("A")
    #expect(g.again(both) == nil && g.answer == nil)

    // A form that was declined can still be accepted.
    let e = RequestForm(.with { $0.kind = .elicitation; $0.decisions = ["accept", "decline"] }, harness: .codex)
    #expect(e.again(.notConfirmed(e.decline()!)) == nil && e.answer?.decision == "accept")
}

@Test func theHeadsSayWhatBecameOfAMerge() {
    func plan(_ main: String, _ head: String, _ blockers: [BlockKind] = []) -> WorktreePlan.Reply {
        .with { $0.main = main; $0.head = head; $0.blockers = blockers.map { k in .with { $0.kind = k } } }
    }
    let before = plan("m1", "h1")
    #expect(MergeOutcome(before, plan("m2", "h2", [.nothing])) == .merged, "rebased")
    #expect(MergeOutcome(before, plan("h1", "h1", [.nothing])) == .merged, "moved on")
    #expect(MergeOutcome(before, before) == .notMerged)
    #expect(MergeOutcome(before, plan("m1", "h1", [.operation])) == .unknown, "at it still")
    #expect(MergeOutcome(before, plan("m2", "h1")) == .unknown, "somebody else's")
    #expect(MergeOutcome(before, plan("m1", "h2")) == .unknown)
}
