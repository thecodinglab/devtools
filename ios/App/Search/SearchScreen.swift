import Store
import SwiftUI
import Transcript
import Wire

/// Titles, messages and worktrees of every machine that is connected.
struct SearchScreen: View {
    @Environment(AppModel.self) private var app
    @Environment(Navigator.self) private var nav
    @State private var scope = Scope.all
    @State private var results = SearchResults()

    enum Scope: String, CaseIterable { case all = "All", conversations = "Conversations", worktrees = "Worktrees" }

    private var text: String { nav.query }

    var body: some View {
        @Bindable var nav = nav
        ScrollView {
            LazyVStack(alignment: .leading, spacing: 0) {
                Picker("What to search", selection: $scope) { ForEach(Scope.allCases, id: \.self) { Text($0.rawValue) } }
                    .pickerStyle(.segmented).padding(.horizontal, 16).padding(.vertical, 8)
                SearchFound(text: text, scope: scope, results: results)
            }
            .padding(.bottom, 24)
        }
        .scrollDismissesKeyboard(.immediately)
        .background(Color.ground)
        .searchable(text: $nav.query, prompt: "Conversations and worktrees")
        .navigationTitle("Search").toolbarTitleDisplayMode(.inline)
        .toolbarVisibility(.hidden, for: .navigationBar)
        .searching(text, $results)
        #if DEBUG
            .task { if DemoStage.id == "search" { nav.query = "expiry" } }
        #endif
    }
}

extension View {
    /// Keeps `results` those of `text`, once the user pauses.
    func searching(_ text: String, _ results: Binding<SearchResults>) -> some View { modifier(Searching(text: text, results: results)) }
}

private struct Searching: ViewModifier {
    var text: String
    @Binding var results: SearchResults
    @Environment(AppModel.self) private var app
    func body(content: Content) -> some View {
        content.task(id: text) {
            let t = text.trimmingCharacters(in: .whitespaces)
            guard t.count > 1 else { results = SearchResults(); return }
            try? await Task.sleep(for: .milliseconds(250))
            guard !Task.isCancelled else { return }
            for await r in app.source.search(t) { results = r }
        }
    }
}

/// What was found, and which machines were not asked.
struct SearchFound: View {
    var text: String
    var scope: SearchScreen.Scope
    var results: SearchResults
    @Environment(AppModel.self) private var app
    @Environment(Navigator.self) private var nav

    var body: some View {
        let t = text.trimmingCharacters(in: .whitespaces)
        let trees = scope == .conversations || t.count < 2 ? [] : self.trees(t)
        let talks = scope == .worktrees ? [] : results.found
        ForEach(talks, id: \.self) { f in
            Button { nav.go(.conversation(ref(f))) } label: {
                LineRow(mark: mark(f)) {
                    VStack(alignment: .leading, spacing: 1) {
                        HStack(alignment: .firstTextBaseline, spacing: 8) {
                            Text(Self.marked(f.conversation.title.isEmpty ? "New conversation" : f.conversation.title, t)).font(.body.weight(.semibold)).foregroundStyle(Color.ink).frame(maxWidth: .infinity, alignment: .leading)
                            if let d = Words.date(f.conversation.updated) { Text(Times.ago(d, app.now)).quiet(.footnote) }
                        }
                        if !f.conversation.snippet.isEmpty { Text(Self.marked(f.conversation.snippet, t)).font(.subheadline).foregroundStyle(Color.ink).lineLimit(2) }
                        Text(verbatim: [f.conversation.worktree.split(separator: "/").first.map(String.init) ?? "", app.name(f.machine)].filter { !$0.isEmpty }.joined(separator: ", ")).quiet(.footnote)
                    }
                    .multilineTextAlignment(.leading)
                }
            }
            .buttonStyle(.row)
        }
        ForEach(trees, id: \.0) { place, p, w in
            Button { nav.go(.worktree(place)) } label: {
                LineRow {
                    VStack(alignment: .leading, spacing: 1) {
                        Text(Self.marked(w.git?.branch.isEmpty == false ? w.git!.branch : w.name, t)).font(.system(.subheadline, design: .monospaced).weight(.semibold)).foregroundStyle(Color.ink)
                        Text("Worktree in \(p.name), \(app.name(p.machine))").quiet(.footnote)
                    }
                }
                .overlay(alignment: .topLeading) { Icon(.branch).foregroundStyle(Color.chevron).scaleEffect(0.75).padding(.top, 10).padding(.leading, Gutter.x - 12) }
            }
            .buttonStyle(.row)
        }
        if t.count < 2 {
            Text("Finds titles, messages and worktrees of every connected machine.").quiet().padding(.leading, Gutter.text).padding(.trailing, Gutter.trailing).padding(.top, 12)
        } else {
            VStack(alignment: .leading, spacing: 6) {
                if talks.isEmpty, trees.isEmpty, results.waiting.isEmpty { Text("Nothing has “\(t)” in it.").quiet(.body) }
                if scope != .worktrees {
                    if !results.waiting.isEmpty { HStack(spacing: 8) { ProgressView().controlSize(.small); Text("Asking \(results.waiting.formatted(.list(type: .and)))").quiet(.footnote) } }
                    if !results.failed.isEmpty {
                        Text("\(results.failed.formatted(.list(type: .and).locale(Locale(identifier: "en_GB")))) \(results.failed.count == 1 ? "was not searched. It is" : "were not searched. They are") not connected.").quiet(.footnote)
                    }
                }
            }
            .padding(.leading, Gutter.text).padding(.trailing, Gutter.trailing).padding(.top, 10)
        }
    }

    private func ref(_ f: SearchResults.Found) -> ConversationRef {
        ConversationRef(machine: f.machine, conversation: f.conversation.ref.split(separator: ":").last.map(String.init) ?? f.conversation.ref)
    }

    private func mark(_ f: SearchResults.Found) -> Mark {
        app.row(ref(f))?.mark ?? (f.conversation.status == .blocked ? .needsYou : f.conversation.status == .working ? .working : .idle)
    }

    private func trees(_ t: String) -> [(WorktreeRef, ProjectRow, WorktreeRow)] {
        app.source.projects.flatMap { p in
            p.worktrees.filter { ($0.git?.branch ?? "").localizedCaseInsensitiveContains(t) || $0.name.localizedCaseInsensitiveContains(t) || p.name.localizedCaseInsensitiveContains(t) }
                .map { (WorktreeRef(machine: p.machine, path: $0.path), p, $0) }
        }
        .prefix(20).map(\.self)
    }

    /// The text with what was looked for marked in it, however it is written.
    static func marked(_ s: String, _ t: String) -> AttributedString {
        var out = AttributedString(s.plain())
        guard !t.isEmpty else { return out }
        var from = out.startIndex
        while let r = out[from...].range(of: t, options: [.caseInsensitive, .diacriticInsensitive]) {
            out[r].backgroundColor = Color.found
            from = r.upperBound
        }
        return out
    }
}
