import Store
import SwiftUI
import Transcript
import Wire

/// Machines, their projects, and the worktrees that branch off them.
struct ProjectsScreen: View {
    @Environment(AppModel.self) private var app
    @Environment(Navigator.self) private var nav

    var body: some View {
        ScrollView {
            LazyVStack(alignment: .leading, spacing: 0) {
                if app.source.projects.isEmpty {
                    Text(app.offline ? "None of your machines answers." : "No projects yet. devtools finds them below the directories in its config.").quiet(.body).padding(.horizontal, 16)
                }
                ProjectList()
            }
            .padding(.bottom, 24)
        }
        .background(Color.ground)
        .refreshable { await app.source.refreshProjects() }
        .navigationTitle("Projects")
        .toolbarTitleDisplayMode(.large)
        .toolbar { ToolbarItem(placement: .primaryAction) { Button("New Conversation", systemImage: "plus") { nav.sheet = .new(nil) }.disabled(app.offline) } }
    }
}

struct ProjectList: View {
    @Environment(AppModel.self) private var app

    var body: some View {
        let machines = app.source.machines.filter { m in app.source.projects.contains { $0.machine == m.id } }
        ForEach(machines) { m in
            Text(verbatim: name(m)).font(.subheadline.weight(.semibold)).foregroundStyle(Color.muted).accessibilityAddTraits(.isHeader)
                .padding(.horizontal, 16).padding(.top, m.id == machines.first?.id ? 2 : 18).padding(.bottom, 4)
            ForEach(app.source.projects.filter { $0.machine == m.id }) { ProjectView(project: $0) }
        }
    }

    private func name(_ m: MachineRow) -> String {
        if case .notReachable(let since) = m.reach { return "\(m.name), not reachable \(Times.since(since, app.now))" }
        return m.name
    }
}

/// A project with its main worktree, and the line that forks into the others.
struct ProjectView: View {
    var project: ProjectRow
    /// In the sidebar: the machine stands behind the name, and what the marks
    /// say already is left out.
    var aside = false
    @Environment(AppModel.self) private var app
    @Environment(Navigator.self) private var nav

    var body: some View {
        let main = project.worktrees.first { $0.name == "main" || $0.git?.branch == "main" || $0.name == "master" } ?? project.worktrees.first
        let rest = project.worktrees.filter { $0.id != main?.id }
        let gone = !app.isOnline(project.machine)
        VStack(alignment: .leading, spacing: 0) {
            if let main {
                Button { nav.go(.worktree(WorktreeRef(machine: project.machine, path: main.path))) } label: {
                    LineRow(mark: .place, down: rest.isEmpty ? .none : .rail, bottom: rest.isEmpty ? 11 : 6) {
                        WorktreeText(title: project.name, mono: false, tree: main, agent: agent(main), always: false, gone: gone, machine: aside ? app.name(project.machine) : nil)
                    }
                    .modifier(Chosen(on: aside && isShown(main)))
                }
                .buttonStyle(.row)
            }
            if !rest.isEmpty {
                Branches(tone: gone ? .past : .rail, spacing: 0) {
                    ForEach(rest) { t in
                        let a = agent(t)
                        Button { nav.go(.worktree(WorktreeRef(machine: project.machine, path: t.path))) } label: {
                            HStack(alignment: .firstTextBaseline, spacing: 12) {
                                MarkView(mark: a?.mark ?? (gone ? .unknown : .idle)).alignmentGuide(.firstTextBaseline) { $0[VerticalAlignment.center] + 5 }
                                WorktreeText(title: t.git?.branch.isEmpty == false ? t.git!.branch : t.name, mono: true, tree: t, agent: a, always: true, gone: gone, machine: aside ? "" : nil)
                            }
                            .padding(.vertical, 8)
                            .frame(minHeight: 44)
                            .modifier(Chosen(on: aside && isShown(t), out: 8))
                        }
                        .buttonStyle(.row)
                        .branchEnd()
                    }
                }
                .padding(.bottom, 8)
            }
        }
    }

    private func isShown(_ t: WorktreeRow) -> Bool { nav.root == .worktree(WorktreeRef(machine: project.machine, path: t.path)) }

    /// The agent that matters most in a worktree.
    private func agent(_ t: WorktreeRow) -> AgentRow? {
        app.agents(in: WorktreeRef(machine: project.machine, path: t.path)).min { $0.status < $1.status }
    }
}

/// The name of a worktree, what its agent does below, and what git says
/// beside it.
struct WorktreeText: View {
    var title: String
    var mono: Bool
    var tree: WorktreeRow
    var agent: AgentRow?
    /// Says that nothing runs, too.
    var always: Bool
    var gone: Bool
    /// Set in the sidebar: the machine behind the name, "" for none.
    var machine: String?
    @Environment(AppModel.self) private var app
    @Environment(\.dynamicTypeSize) private var size

    var body: some View {
        VStack(alignment: .leading, spacing: 1) {
            let row = size.stacks ? AnyLayout(VStackLayout(alignment: .leading, spacing: 0)) : AnyLayout(HStackLayout(alignment: .firstTextBaseline, spacing: 8))
            row {
                Group {
                    if mono { Text(verbatim: title).font(.system(machine == nil ? .subheadline : .footnote, design: .monospaced)) } else { Text(verbatim: title).font(.body.weight(.semibold)) }
                }
                .foregroundStyle(Color.ink).lineLimit(size.stacks ? nil : 1).truncationMode(.middle)
                if let machine, !machine.isEmpty { Text(verbatim: machine).quiet(.footnote) }
                if !size.stacks { Spacer(minLength: 0) }
                if let g = tree.git, !(machine == "" && g.changes > 0), let t = Self.git(g) { Text(verbatim: t).quiet(.footnote).monospacedDigit().accessibilityLabel(Self.spoken(g)) }
            }
            if machine != nil {
                if machine == "", let g = tree.git, g.changes > 0, let t = Self.git(g) { Text(verbatim: t).quiet(.footnote) }
            } else if let state {
                Text(state).quiet()
            }
        }
        .multilineTextAlignment(.leading)
    }

    private var state: String? {
        guard let a = agent else { return always ? gone ? "Was idle" : "Idle" : nil }
        if a.stale {
            return switch a.status {
            case .needsYou: "Needed you"
            case .failed: "Had failed"
            case .done: "Was done"
            case .working: "Was working"
            case .idle: "Was idle"
            }
        }
        return a.status == .idle ? "Idle" : a.mark.word + ", " + Times.ago(a.since, app.now)
    }

    /// "8 changed ↑3 ↓2", nil when there is nothing to say.
    static func git(_ g: GitStatus) -> String? {
        var parts: [String] = []
        if g.changes > 0 { parts.append("\(g.changes) changed") }
        if g.ahead > 0 { parts.append("↑\(g.ahead)") }
        if g.behind > 0 { parts.append("↓\(g.behind)") }
        return parts.isEmpty ? nil : parts.joined(separator: " ")
    }
    static func spoken(_ g: GitStatus) -> String {
        [g.changes > 0 ? Words.count(g.changes, "changed file") : nil, g.ahead > 0 ? Words.count(g.ahead, "commit") + " ahead" : nil, g.behind > 0 ? "\(g.behind) behind" : nil]
            .compactMap(\.self).joined(separator: ", ")
    }
}
