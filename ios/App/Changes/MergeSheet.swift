import Store
import SwiftUI
import Transcript
import Wire

/// Merging a worktree into main: what will happen and where, or what is in
/// the way. Nothing happens before the button, and Face ID after it.
struct MergeSheet: View {
    var place: WorktreeRef
    var from: ConversationRef?
    @Environment(AppModel.self) private var app
    @Environment(Navigator.self) private var nav
    @Environment(\.dismiss) private var dismiss

    @State private var plan: WorktreePlan.Reply?
    @State private var failed = ""
    @State private var squash = false
    @State private var remove = false
    @State private var subject = ""
    @State private var text = ""
    @State private var merging = false
    @State private var done: WorktreeMerge.Reply?
    /// Said above the plan when it was read again.
    @State private var again = ""
    @State private var height: CGFloat = 480
    @Environment(\.accessibilityReduceMotion) private var still

    var body: some View {
        NavigationStack {
            ScrollView {
                VStack(alignment: .leading, spacing: 0) { content }
                    .padding(.bottom, 16)
                    .onGeometryChange(for: CGFloat.self) { $0.size.height } action: { height = $0 }
            }
            .scrollBounceBehavior(.basedOnSize)
            .background(Color.sheet)
            .navigationTitle("Merge into \(main)").toolbarTitleDisplayMode(.inline)
            .toolbar { CloseButton() }
        }
        .presentationDetents([.height(height + 70), .large])
        .interactiveDismissDisabled(merging)
        .task {
            await load()
            #if DEBUG
                DemoStage.squash(&squash)
            #endif
        }
    }

    private var main: String { plan.map { $0.main_branch.isEmpty ? "main" : $0.main_branch } ?? "main" }
    private var machine: String { app.name(place.machine) }
    private var style: MergeStyle { squash ? .squash : .rebase }

    @ViewBuilder private var content: some View {
        if let done, let plan {
            finished(done, plan)
        } else if let plan {
            let blockers = plan.blockers.filter { $0.style.rawValue.isEmpty || $0.style == style }
            if !again.isEmpty { Text(verbatim: again).quiet().padding(.leading, Gutter.text).padding(.trailing, Gutter.trailing).padding(.bottom, 4) }
            if !blockers.isEmpty { inTheWay(blockers) } else if !plan.conflicts.isEmpty { conflict(plan) } else { ready(plan) }
        } else if failed.isEmpty {
            HStack(spacing: 10) { ProgressView(); Text("Looking at \(machine)").quiet(.body) }.padding(24)
        } else {
            VStack(alignment: .leading, spacing: 16) {
                Text(verbatim: failed).quiet(.body)
                Button("Try Again") { failed = ""; Task { await load() } }.buttonStyle(.quiet)
            }
            .padding(24)
        }
    }

    private func load() async {
        do {
            let p = try await app.source.plan(place)
            plan = p
            if subject.isEmpty, text.isEmpty {
                let parts = p.message.split(separator: "\n", maxSplits: 1, omittingEmptySubsequences: false)
                subject = parts.first.map(String.init) ?? ""
                text = parts.count > 1 ? String(parts[1]).trimmingCharacters(in: .whitespacesAndNewlines) : ""
            }
        } catch { failed = Say.error(error) }
    }

    // Possible.

    private func newer(_ p: WorktreePlan.Reply, _ conflicts: String) -> String {
        p.behind == 0 ? "Nothing newer, \(conflicts)" : "\(Words.count(p.behind, "newer commit")), \(conflicts)"
    }

    @ViewBuilder private func ready(_ p: WorktreePlan.Reply) -> some View {
        let commits = Words.count(p.count, "commit")
        MergeStep(title: main, down: .rail, lines: [newer(p, "no conflicts")])
        MergeStep(title: p.branch, mono: true, up: .rail, down: .rail, lines: [
            "\(commits), \(Words.count(p.files, "file")), +\(p.additions) −\(p.deletions)",
            squash ? p.count == 1 ? "Becomes one commit on top of \(main)" : "Become one commit on top of \(main)"
                : p.behind == 0 ? "\(main) moves on to \(p.count == 1 ? "it" : "them")" : "Rewrites the \(commits) on top of \(main)",
        ])
        MergeStep(title: "\(main) on \(machine)", up: .rail, lines: ["Stays local. Nothing is pushed."])
        VStack(alignment: .leading, spacing: 0) {
            Toggle("Squash into one commit", isOn: $squash.animation(still ? nil : .snappy)).padding(.vertical, 10)
            if squash {
                Divider().overlay(Color.hair)
                VStack(alignment: .leading, spacing: 4) {
                    Text("Message of the commit").quiet(.footnote)
                    TextField("Subject", text: $subject, axis: .vertical).font(.body.weight(.semibold)).lineLimit(1...3)
                    TextField("Description", text: $text, axis: .vertical).lineLimit(1...10)
                }
                .padding(.vertical, 10)
            }
            Divider().overlay(Color.hair)
            Toggle("Remove the worktree afterwards", isOn: $remove.animation(still ? nil : .snappy)).padding(.vertical, 10)
            if remove { Text("Files git ignores there, such as .env or builds, are deleted with it.").quiet(.footnote).padding(.bottom, 10) }
        }
        .tint(.switchOn)
        .disabled(merging)
        .padding(.horizontal, 14)
        .background(Color.sheetCell, in: .rect(cornerRadius: 18))
        .padding(.horizontal, 16)
        .padding(.top, 12)
        Button { Task { await merge(p) } } label: {
            if merging { HStack(spacing: 8) { ProgressView(); Text("Merging") } } else { Text(squash ? "Squash and Merge into \(main)" : "Merge into \(main)") }
        }
        .buttonStyle(.ink)
        .disabled(merging || squash && subject.trimmingCharacters(in: .whitespaces).isEmpty)
        .padding(.horizontal, 16)
        .padding(.top, 16)
    }

    private func merge(_ p: WorktreePlan.Reply) async {
        merging = true
        defer { merging = false }
        guard await app.lock.confirm("Merge \(p.branch) into \(main) on \(machine)") else { return }
        do {
            done = try await app.source.merge(place, .with {
                $0.path = place.path; $0.head = p.head; $0.main = p.main; $0.style = style; $0.remove = remove
                if squash { $0.message = text.isEmpty ? subject : subject + "\n\n" + text }
            })
        } catch {
            // What is true now: the plan is read again, and says it.
            if case LinkError.refused(let code, let text) = error, ["moved", "blocked", "conflict", "busy"].contains(code) {
                again = code == "moved" ? "Something was committed since. This is how it stands now." : text
                await load()
            } else if case LinkError.replyLost = error {
                // It may be merged. The plan from before says nothing of
                // that, so it is not shown until there is a new one.
                again = "The connection ended before \(machine) said whether it merged. This is how it stands now."
                plan = nil
                await load()
                if let now = plan {
                    switch MergeOutcome(p, now) {
                    case .merged: again = "The connection ended before \(machine) said whether it merged. It did: \(main) has all of the branch."
                    case .notMerged: again = "The connection ended before \(machine) said whether it merged. So far it did not: \(main) is where it was."
                    case .unknown: break
                    }
                } else { failed = "It may have been merged: the connection ended before \(machine) said so. " + failed }
            } else {
                app.report("Not merged", error)
            }
        }
    }

    // In the way.

    @ViewBuilder private func inTheWay(_ all: [Blocker]) -> some View {
        LineRow(mark: .failed, down: .fault, bottom: 9) {
            VStack(alignment: .leading, spacing: 1) {
                Text(all.count == 1 ? "1 thing is in the way" : "\(all.count) things are in the way").font(.body.weight(.semibold)).foregroundStyle(Color.ink)
                Text("Nothing was changed.").quiet()
            }
        }
        Branches(tone: .fault) {
            ForEach(Array(all.enumerated()), id: \.offset) { _, b in
                if b.kind == .agent, !b.conversation.isEmpty {
                    Button { dismiss(); nav.go(.conversation(ConversationRef(machine: place.machine, conversation: b.conversation))) } label: { AnswerLabel(title: title(b), detail: remedy(b)) }
                        .buttonStyle(.row).branchEnd()
                } else if b.kind == .mergeCommits {
                    Button { withAnimation(still ? nil : .snappy) { squash = true } } label: { AnswerLabel(title: title(b), detail: remedy(b)) }.buttonStyle(.row).branchEnd()
                } else {
                    AnswerLabel(title: title(b), detail: remedy(b)).accessibilityElement(children: .combine).branchEnd()
                }
            }
        }
        VStack(spacing: 10) {
            Button("Merge into \(main)") {}.buttonStyle(.ink).disabled(true)
            HStack {
                Text(all.count == 1 ? "Available when it is settled" : all.count == 2 ? "Available when both are settled" : "Available when all are settled").quiet(.footnote)
                Button("Look Again") { Task { await load() } }.font(.footnote.weight(.semibold)).padding(.vertical, 14).contentShape(.rect).padding(.vertical, -14)
            }
        }
        .frame(maxWidth: .infinity)
        .padding(.horizontal, 16)
        .padding(.top, 20)
    }

    private func title(_ b: Blocker) -> String {
        switch b.kind {
        case .mainDirty: "\(main) has \(Words.count(b.count, "changed file"))"
        case .worktreeDirty: "\(Words.count(b.count, "changed file")) \(b.count == 1 ? "is" : "are") not committed"
        case .agent: b.status == .blocked ? "An agent waits in this worktree" : "An agent works in this worktree"
        case .detached: "No branch is checked out"
        case .main: "This is \(main) itself"
        case .mergeCommits: "The branch has merges in it"
        case .nothing: "There is nothing to merge"
        case .operation: "Another git operation is under way"
        case .unknown: "\(machine) cannot say if an agent works here"
        default: b.text.isEmpty ? b.kind.rawValue : b.text
        }
    }

    private func remedy(_ b: Blocker) -> String {
        switch b.kind {
        case .mainDirty: return "Commit it or put it aside on \(machine). Merging would mix with it."
        case .worktreeDirty: return "Ask the agent to commit, or put them aside on \(machine)."
        case .agent:
            let name = b.title.isEmpty ? "The agent" : b.title
            return "\(name), for \(Words.spoken(app.now.timeIntervalSince(Times.date(b.since)))). \(b.status == .blocked ? "Answer it or stop it." : "Wait for it or stop it.")"
        case .detached: return "Check a branch out on \(machine)."
        case .main: return "Merge from the worktree of another branch."
        case .mergeCommits: return "A rebase would drop them. Tap to squash into one commit instead."
        case .nothing: return "\(main) has all of the branch."
        case .operation: return "Finish or abort it on \(machine)."
        case .unknown: return "Start the devtools server there."
        default: return b.text
        }
    }

    // A conflict.

    @ViewBuilder private func conflict(_ p: WorktreePlan.Reply) -> some View {
        let files = p.conflicts.map(\.file), name = files[0].split(separator: "/").last.map(String.init) ?? files[0]
        MergeStep(title: main, down: .rail, lines: [newer(p, Words.count(files.count, "conflict"))])
        LineRow(mark: .failed, up: .rail, down: .fault, bottom: 9) {
            VStack(alignment: .leading, spacing: 2) {
                Text(verbatim: files.count == 1 ? "\(name) was changed on both sides" : "\(files.count) files were changed on both sides").font(.title3.weight(.semibold)).foregroundStyle(Color.ink)
                Text("Nothing was merged. \(main) and the branch are as they were.").quiet()
            }
        }
        Branches(tone: .fault) {
            if let from {
                let title = app.source.conversation(from).state.title
                Button {
                    app.source.conversation(from).send(request(p), photos: [], delivery: .queue)
                    app.sent(from)
                    dismiss()
                    nav.back(to: .conversation(from))
                } label: { AnswerLabel(title: "Ask the agent to resolve it", detail: "Sends the conflict to \(title.isEmpty ? "the conversation" : title). Then you merge again.") }
                    .buttonStyle(.row).branchEnd()
            } else {
                Button { nav.sheet = .new(place) } label: { AnswerLabel(title: "Ask an agent to resolve it", detail: "Starts a conversation in this worktree") }.buttonStyle(.row).branchEnd()
            }
            if let t = app.source.terminals(in: place).first {
                Button { dismiss(); nav.go(.terminal(TerminalRef(machine: t.machine, session: t.session, pane: t.pane))) } label: { AnswerLabel(title: "Open a terminal", detail: "In the worktree on \(machine)") }
                    .buttonStyle(.row).branchEnd()
            }
        }
        VStack(alignment: .leading, spacing: 8) {
            ForEach(p.conflicts.prefix(20), id: \.file) { c in Text(verbatim: ([c.file] + lines(c)).joined(separator: "\n")).mono(.caption).foregroundStyle(Color.muted) }
        }
        .padding(.leading, Gutter.text)
        .padding(.trailing, Gutter.trailing)
        .padding(.top, 16)
    }

    private func lines(_ c: MergeConflict) -> [String] {
        c.lines.isEmpty ? c.kind.isEmpty ? [] : [c.kind] : c.lines.map { $0.start == $0.end ? "line \($0.start)" : "lines \($0.start) to \($0.end)" }
    }

    private func request(_ p: WorktreePlan.Reply) -> String {
        let files = p.conflicts.map { c in "- \(c.file)" + (c.lines.isEmpty ? "" : " (\(lines(c).joined(separator: ", ")))") }
        return "Rebase \(p.branch) onto \(main) and resolve the conflicts. These files were changed on both sides:\n\n" + files.joined(separator: "\n")
    }

    // Merged.

    @ViewBuilder private func finished(_ r: WorktreeMerge.Reply, _ p: WorktreePlan.Reply) -> some View {
        LineRow(mark: .done, down: r.unfinished.isEmpty && !r.removed ? .none : .rail) {
            VStack(alignment: .leading, spacing: 1) {
                Text("\(main) on \(machine) has \(squash ? "the squashed commit" : r.commits == 1 ? "the commit" : "the \(r.commits) commits")").font(.body.weight(.semibold)).foregroundStyle(Color.ink)
                Text("Nothing was pushed.").quiet()
            }
        }
        if r.removed { LineRow(mark: .done, up: .rail, down: r.unfinished.isEmpty ? .none : .rail) { Text("The worktree \(p.branch) was removed").foregroundStyle(Color.ink) } }
        ForEach(Array(r.unfinished.enumerated()), id: \.offset) { n, u in
            LineRow(mark: .failed, up: .rail, down: n == r.unfinished.count - 1 ? .none : .rail) {
                VStack(alignment: .leading, spacing: 1) {
                    Text(u.step == "remove" ? "The worktree was not removed" : "The branch kept its old commits").font(.body.weight(.semibold)).foregroundStyle(Color.ink)
                    Text(verbatim: u.text).quiet()
                }
            }
        }
        Button("Done") { dismiss() }.buttonStyle(.ink).padding(.horizontal, 16).padding(.top, 16)
            .sensoryFeedback(.success, trigger: true, condition: { _, _ in true })
    }
}

private struct MergeStep: View {
    var title: String
    var mono = false
    var up: Strand = .none
    var down: Strand = .none
    var lines: [String]

    var body: some View {
        LineRow(mark: .said, up: up, down: down, top: 8, bottom: 8) {
            VStack(alignment: .leading, spacing: 1) {
                Text(verbatim: title).font(mono ? .system(.subheadline, design: .monospaced).weight(.semibold) : .body.weight(.semibold)).foregroundStyle(Color.ink)
                ForEach(lines, id: \.self) { Text(verbatim: $0).quiet() }
            }
        }
        .accessibilityElement(children: .combine)
    }
}
