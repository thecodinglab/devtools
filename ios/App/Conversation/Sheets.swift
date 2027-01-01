import Store
import SwiftUI
import Transcript
import Wire

/// The way out of a sheet, at its leading edge.
struct CloseButton: ToolbarContent {
    @Environment(\.dismiss) private var dismiss
    var body: some ToolbarContent {
        ToolbarItem(placement: .cancellationAction) { Button("Close", systemImage: "xmark") { dismiss() }.keyboardShortcut(.cancelAction) }
    }
}

/// The model of a conversation, as the machine's harness offers them.
struct ModelSheet: View {
    var ref: ConversationRef
    @Environment(AppModel.self) private var app
    @Environment(\.dismiss) private var dismiss
    @State private var models: [ModelInfo]?
    @State private var failed = ""
    @State private var model = ""
    @State private var effort = ""
    @State private var busy = false

    var body: some View {
        let m = app.source.conversation(ref), h = m.state.harness
        NavigationStack {
            Form {
                if let models {
                    if models.isEmpty { Text("\(Words.harness(h)) named no models on \(app.name(ref.machine)).").quiet() }
                    Section { ForEach(models, id: \.id) { Pick(title: $0.id, on: $0.id == model, choice: $model, value: $0.id) } }
                    if let efforts = models.first(where: { $0.id == model })?.efforts, !efforts.isEmpty {
                        Section { ForEach(efforts, id: \.self) { Pick(title: $0.prefix(1).uppercased() + $0.dropFirst(), on: $0 == effort, choice: $effort, value: $0) } } header: { Head("Effort") }
                    }
                } else if failed.isEmpty {
                    HStack(spacing: 10) { ProgressView(); Text("Asking \(app.name(ref.machine))").quiet(.body) }
                } else {
                    Text(verbatim: failed).quiet(.body)
                }
            }
            .navigationTitle("Model").toolbarTitleDisplayMode(.inline)
            .toolbar {
                CloseButton()
                ToolbarItem(placement: .confirmationAction) {
                    Button("Set Model") {
                        busy = true
                        Task {
                            await app.trying("The model was not changed") { try await m.setModel(model, effort: effort); dismiss() }
                            busy = false
                        }
                    }
                    .disabled(busy || model.isEmpty || model == m.state.session.model && effort == m.state.session.effort)
                }
            }
        }
        .presentationDetents([.medium, .large])
        .task {
            model = m.state.session.model
            effort = m.state.session.effort
            do { models = try await app.source.harnesses(on: ref.machine).first { $0.harness == h }?.models ?? [] } catch { failed = Say.error(error) }
        }
    }

    struct Pick: View {
        var title: String
        var on: Bool
        @Binding var choice: String
        var value: String
        var body: some View {
            Button { choice = value } label: {
                HStack {
                    Text(verbatim: title).foregroundStyle(Color.ink)
                    Spacer()
                    if on { Image(systemName: "checkmark").fontWeight(.semibold) }
                }
                .contentShape(.rect)
            }
            .accessibilityAddTraits(on ? .isSelected : [])
        }
    }
}

/// The user's messages, to go back to before one of them.
struct RewindSheet: View {
    var ref: ConversationRef
    @Environment(AppModel.self) private var app
    @Environment(\.dismiss) private var dismiss
    @State private var chosen: Item?

    var body: some View {
        let m = app.source.conversation(ref)
        let said = (m.older + m.state.items).filter { $0.type == .user && !$0.text.isEmpty }.reversed()
        NavigationStack {
            ScrollView {
                LazyVStack(alignment: .leading, spacing: 0) {
                    Text("The conversation goes on from before the message you choose. Files stay as they are now.").quiet()
                        .padding(.leading, Gutter.text).padding(.trailing, Gutter.trailing).padding(.vertical, 8)
                    if said.isEmpty { Text("You have not written anything in it.").quiet(.body).padding(.leading, Gutter.text).padding(.top, 8) }
                    ForEach(Array(said)) { item in
                        Button { chosen = item } label: {
                            LineRow(mark: .you, up: item.id == said.first?.id ? .none : .rail, down: item.id == said.last?.id ? .none : .rail) {
                                Text(verbatim: item.text).font(.body.weight(.semibold)).foregroundStyle(Color.ink).lineLimit(4).multilineTextAlignment(.leading)
                            }
                        }
                        .buttonStyle(.row)
                    }
                }
            }
            .navigationTitle("Go back to a message").toolbarTitleDisplayMode(.inline)
            .toolbar { CloseButton() }
            .confirmationDialog("Go back to before this message?", isPresented: Binding { chosen != nil } set: { if !$0 { chosen = nil } }, titleVisibility: .visible, presenting: chosen) { item in
                Button("Go Back", role: .destructive) { Task { await app.trying("The conversation was not changed") { try await m.rewind(to: item.id) }; dismiss() } }
            } message: { _ in Text("This message and what came after it leave the conversation. Files stay as they are now.") }
        }
        .presentationDetents([.medium, .large])
    }
}

/// What a subagent does, or a workflow with its agents.
struct AgentTranscriptScreen: View {
    var ref: ConversationRef
    var item: String
    var sub: String
    @Environment(AppModel.self) private var app
    @Environment(Navigator.self) private var nav
    @State private var doc: AgentDoc?
    @State private var failed = ""
    @State private var link: URL?

    var body: some View {
        let m = app.source.conversation(ref)
        let running = (m.state.items.last { $0.id == item }?.state ?? doc?.state) == .running
        Group {
            if let doc {
                if doc.agents.isEmpty { transcript(doc, m) } else { workflow(doc) }
            } else {
                VStack(spacing: 12) {
                    if failed.isEmpty { ProgressView() } else { Text(verbatim: failed).quiet(.body).multilineTextAlignment(.center) }
                }
                .padding(24).frame(maxWidth: .infinity, maxHeight: .infinity)
            }
        }
        .background(Color.ground)
        .navigationTitle(doc.map { $0.title.isEmpty ? "Agent" : $0.title } ?? "Agent")
        .subtitle("in \(m.state.title.isEmpty ? "a new conversation" : m.state.title)")
        .toolbarTitleDisplayMode(.inline)
        .toolbar {
            if running, sub.isEmpty {
                ToolbarItem(placement: .primaryAction) {
                    Button("Stop This Agent", systemImage: "stop.fill") { Task { await app.trying("The agent was not stopped") { try await m.stopAgent(item) } } }
                }
            }
        }
        .modifier(AskedLink(link: $link))
        // It is read again as often as something of it changed.
        .task(id: running) {
            m.open()
            defer { m.close() }
            repeat {
                do { doc = try await m.agent(item, sub: sub); failed = "" } catch { if doc == nil { failed = Say.error(error) } }
                try? await Task.sleep(for: .seconds(2))
            } while running && !Task.isCancelled
        }
    }

    private func transcript(_ doc: AgentDoc, _ m: any ConversationModel) -> some View {
        TranscriptView(
            content: TranscriptContent(items: doc.items, omitted: doc.omitted, turn: doc.state == .running ? doc.items.last?.turn ?? "" : ""),
            actions: TranscriptActions(
                // What a machine tells of an agent is all of it, cut to what
                // fits: nothing older, no whole item and no photo is behind it.
                loadOlder: {}, showWhole: { _ in }, openAgent: { _ in }, openFile: { _, _ in openChanges() }, openLink: { link = $0 },
                image: { _, _ in throw LinkError.notSent })
        )
    }

    private func openChanges() {
        guard let place = app.place(ref) else { return }
        nav.go(.changes(place, from: ref))
    }

    private func workflow(_ doc: AgentDoc) -> some View {
        ScrollView {
            LazyVStack(alignment: .leading, spacing: 0) {
                ForEach(doc.phases.isEmpty ? [""] : doc.phases, id: \.self) { phase in
                    let agents = doc.agents.filter { doc.phases.isEmpty || $0.phase == phase }
                    if !phase.isEmpty { SectionTitle(phase).padding(.leading, Gutter.text) }
                    ForEach(agents, id: \.id) { a in
                        Button { nav.go(.agent(ref, item: item, sub: a.id)) } label: {
                            LineRow(mark: a.state == .running ? .working : a.state == .failed ? .failed : a.state == .done ? .done : .idle) {
                                VStack(alignment: .leading, spacing: 1) {
                                    HStack(alignment: .firstTextBaseline) {
                                        Text(verbatim: a.label.isEmpty ? a.type : a.label).font(.body.weight(.semibold)).foregroundStyle(Color.ink)
                                        Spacer()
                                        if a.duration > 0 { Text(Words.duration(a.duration)).quiet(.footnote) }
                                    }
                                    Text(verbatim: a.err.isEmpty ? a.result.isEmpty ? a.state == .running ? "Working" : "" : a.result.plain() : a.err).quiet().lineLimit(2).multilineTextAlignment(.leading)
                                }
                            }
                        }
                        .buttonStyle(.row)
                    }
                }
            }
            .padding(.vertical, 8)
        }
    }
}

/// A Claude or Codex that was started without devtools ai.
struct PlainAgentScreen: View {
    var id: String
    @Environment(AppModel.self) private var app
    @Environment(Navigator.self) private var nav

    var body: some View {
        let row = app.source.agents.first { $0.id == id }
        ScrollView {
            if let row {
                VStack(alignment: .leading, spacing: 6) {
                    LineRow(mark: row.mark) {
                        VStack(alignment: .leading, spacing: 4) {
                            Text(state(row)).font(.body.weight(.semibold)).foregroundStyle(Color.ink)
                            Text("It was started in a terminal, without devtools ai. That gives its state and its title, and the rest is on its screen.").quiet()
                        }
                    }
                    Button("Open Its Terminal") { nav.go(.terminal(TerminalRef(machine: row.machine, session: row.session, pane: row.pane))) }
                        .buttonStyle(.quiet)
                        .disabled(row.stale)
                        .frame(maxWidth: 400)
                        .padding(.leading, Gutter.text)
                        .padding(.trailing, Gutter.trailing)
                }
            } else {
                let machine = id.split(separator: "/").first.map(String.init) ?? ""
                Text(app.isOnline(machine) ? "This agent has ended." : "\(app.name(machine)) is not reachable, so there is nothing to see of this agent.").quiet(.body).padding(24)
            }
        }
        .background(Color.ground)
        .navigationTitle(row?.project ?? "Agent")
        .subtitle(row.map { "\($0.branch) on \(app.name($0.machine))" } ?? "")
        .toolbarTitleDisplayMode(.inline)
        .toolbar {
            if let row {
                ToolbarItem(placement: .primaryAction) {
                    Menu("More", systemImage: "ellipsis") {
                        Button { nav.go(.worktree(WorktreeRef(machine: row.machine, path: row.cwd))) } label: { Label { Text("Show Its Worktree") } icon: { Image("branch") } }
                        if !row.title.isEmpty { Button("Copy Its Title", systemImage: "doc.on.doc") { UIPasteboard.general.string = row.title } }
                    }
                }
            }
        }
    }

    private func state(_ r: AgentRow) -> String {
        let who = Words.harness(HarnessName(rawValue: r.kind.rawValue)), time = Words.spoken(app.now.timeIntervalSince(r.since))
        return switch r.stale ? .none : Optional(r.status) {
        case .needsYou: "\(who), needs you for \(time)"
        case .working: "\(who), working for \(time)"
        case .done: "\(who), done"
        case .failed: "\(who), failed"
        case .idle: "\(who), idle for \(time)"
        case nil: "\(who), last heard \(Times.spoken(r.since, app.now))"
        }
    }
}

extension Words {
    /// "4 min", "3 h", "2 days".
    static func spoken(_ s: TimeInterval) -> String {
        s < 3600 ? "\(max(1, Int(s / 60))) min" : s < 48 * 3600 ? "\(Int(s / 3600)) h" : "\(Int(s / 86400)) days"
    }
}
