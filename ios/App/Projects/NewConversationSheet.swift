import PhotosUI
import Store
import SwiftUI
import Transcript
import Wire

/// A new conversation: the prompt first, and where it runs filled in from
/// the last time.
struct NewConversationSheet: View {
    var place: WorktreeRef?
    @Environment(AppModel.self) private var app
    @Environment(Navigator.self) private var nav
    @Environment(\.dismiss) private var dismiss
    @FocusState private var focus: Field?
    private enum Field { case prompt, branch }

    @State private var prompt = ""
    @State private var photos: [Photo] = []
    @State private var project: ProjectRow?
    /// The worktree it runs in, when it is no new one.
    @State private var tree = ""
    @State private var isNew = true
    @State private var branch = ""
    @State private var harnesses: [HarnessInfo] = []
    @State private var harness = HarnessName.claude
    @State private var model = ""
    @State private var dictation = Dictation()
    @State private var picks: [PhotosPickerItem] = []
    @State private var camera = false
    @State private var picking = false
    @State private var busy = false
    @State private var failure: StartError?
    /// The worktree that was made, when only the start failed.
    @State private var made = ""
    /// Knows which conversation the next try is for.
    @State private var attempt = StartAttempt()
    @Environment(\.dynamicTypeSize) private var size
    @Environment(\.accessibilityReduceMotion) private var still

    var body: some View {
        NavigationStack {
            ScrollView {
                VStack(alignment: .leading, spacing: 14) {
                    TextField("What should be done?", text: $prompt, prompt: Text("What should be done?").foregroundStyle(Color.muted), axis: .vertical)
                        .font(.title3).lineLimit(3...12).focused($focus, equals: .prompt).disabled(attempt.isUnsure)
                    if dictation.isOn {
                        Button { dictation.stop() } label: { Label("Listening", systemImage: "mic").font(.subheadline).foregroundStyle(Color.muted).symbolEffect(.pulse) }
                            .frame(minHeight: 44).padding(.vertical, -8).accessibilityHint("Stops listening")
                    }
                    attachments.disabled(attempt.isUnsure)
                    if let failure { failed(failure) }
                    choices
                }
                .padding(16)
            }
            .scrollDismissesKeyboard(.interactively)
            .background(Color.sheet)
            .navigationTitle("New conversation").toolbarTitleDisplayMode(.inline)
            .toolbar {
                CloseButton()
                ToolbarItem(placement: .confirmationAction) {
                    Button { Task { await start() } } label: { if busy { ProgressView() } else { Text(attempt.isUnsure ? "Try Again" : "Start").foregroundStyle(ready ? Color.ground : .muted) } }
                        .buttonStyle(.glassProminent).tint(.ink).disabled(!ready)
                }
            }
        }
        .interactiveDismissDisabled(!prompt.isEmpty || busy)
        .mainAction(of: nav, MainAction(title: "Start", isReady: ready) { Task { await start() } })
        .task { fill() }
        .task(id: project?.machine) { await ask() }
        // A worktree that was made for another choice is not the one to
        // start in.
        .onChange(of: [project?.id ?? "", branch]) { if !busy { made = "" } }
        .onDisappear { dictation.stop() }
        .photosPicker(isPresented: $picking, selection: $picks, maxSelectionCount: 8, matching: .images)
        .onChange(of: picks) {
            let new = picks
            picks = []
            Task { for p in new { if let d = try? await p.loadTransferable(type: Data.self), let photo = await Photo.converted(d) { photos.append(photo) } } }
        }
        .fullScreenCover(isPresented: $camera) { CameraView { d in Task { if let p = await Photo.converted(d) { photos.append(p) } } }.ignoresSafeArea() }
        .saysWhy(of: dictation)
    }

    /// The photos stand before the buttons while they leave room for them,
    /// and scroll in a row of their own when they are more.
    private var attachments: some View {
        VStack(alignment: .leading, spacing: 12) {
            if photos.count > 2 { PhotoStrip(photos: $photos) }
            HStack(spacing: 10) {
                if (1...2).contains(photos.count) { PhotoStrip(photos: $photos).fixedSize(horizontal: true, vertical: false) }
                Menu {
                    Button("Choose Photos", systemImage: "photo.on.rectangle") { picking = true }
                    if UIImagePickerController.isSourceTypeAvailable(.camera) { Button("Take a Photo", systemImage: "camera") { camera = true } }
                } label: { round("plus") }
                    .modifier(RoundControl(label: "Add a Photo"))
                    .disabled(project.map { !app.can($0.machine, ImagePut.type) } ?? false)
                if !dictation.isOn { Button { dictation.toggle(into: $prompt) } label: { round("mic") }.modifier(RoundControl(label: "Dictate")) }
            }
        }
    }

    private func round(_ symbol: String) -> some View {
        Image(systemName: symbol).font(.body).frame(width: 44, height: 44).glyph().background(Color.raised, in: .circle)
    }

    private struct RoundControl: ViewModifier {
        var label: String
        func body(content: Content) -> some View {
            content.buttonStyle(.plain).contentShape(.hoverEffect, .circle).hoverEffect(.highlight).accessibilityLabel(label)
        }
    }

    private var choices: some View {
        VStack(spacing: 0) {
            Choice(symbol: "folder", name: "Project") {
                Menu {
                    ForEach(app.source.machines.filter { $0.reach == .online && $0.server != nil }) { m in
                        Section(m.name) { ForEach(app.source.projects.filter { $0.machine == m.id }) { p in Button(p.name) { choose(p) } } }
                    }
                } label: { Value(text: project.map { "\($0.name) on \(app.name($0.machine))" } ?? attempt.doubt.map { "\(name($0.cwd)) on \(app.name($0.machine))" } ?? "Choose") }
            }
            Divider().overlay(Color.hair).padding(.leading, 50)
            Choice(icon: .branch, name: "New worktree") { Toggle("New worktree", isOn: $isNew.animation(still ? nil : .snappy)).labelsHidden().tint(.switchOn).disabled(!branches) }
            if !branches {
                Text(project?.isPlain == true ? "This is a plain repository. To add worktrees, run devtools migrate in it." : "Update devtools on \(project.map { app.name($0.machine) } ?? "the machine") to add worktrees from here.")
                    .quiet(.footnote).frame(maxWidth: .infinity, alignment: .leading).padding(.leading, 50).padding(.trailing, 14).padding(.bottom, 10)
            }
            Divider().overlay(Color.hair).padding(.leading, 50)
            if isNew {
                Choice(name: "Branch") {
                    TextField("fix/…", text: $branch).mono(.subheadline).multilineTextAlignment(.trailing).textInputAutocapitalization(.never).autocorrectionDisabled()
                        .focused($focus, equals: .branch).submitLabel(.done).accessibilityLabel("Branch")
                }
            } else {
                Choice(name: "Worktree") {
                    Menu { ForEach(project?.worktrees ?? []) { t in Button(t.name) { tree = t.path } } } label: {
                        Value(text: project?.worktrees.first { $0.path == tree }?.name ?? attempt.doubt.map { name($0.cwd) } ?? "Choose")
                    }
                }
            }
            Divider().overlay(Color.hair).padding(.leading, 50)
            Choice(symbol: "bolt", name: "Agent") {
                Menu {
                    ForEach(harnesses, id: \.harness.rawValue) { h in
                        if h.available, h.logged_in {
                            Section(Words.harness(h.harness)) {
                                if h.models.isEmpty { Button("Its Default Model") { harness = h.harness; model = "" } }
                                ForEach(h.models, id: \.id) { m in Button(m.id) { harness = h.harness; model = m.id } }
                            }
                        } else {
                            Text("\(Words.harness(h.harness)): " + (h.error.isEmpty ? h.available ? "not logged in" : "not installed" : h.error))
                        }
                    }
                } label: { Value(text: Words.harness(harness) + (model.isEmpty ? "" : ", " + model)) }
            }
        }
        .background(Color.sheetCell, in: .rect(cornerRadius: 18))
        .disabled(busy || attempt.isUnsure)
    }

    private struct Choice<Control: View>: View {
        var symbol: String?
        var icon: Icon.Name?
        var name: String
        @ViewBuilder var control: Control
        @Environment(\.dynamicTypeSize) private var size
        var body: some View {
            let row = size.stacks ? AnyLayout(VStackLayout(alignment: .leading, spacing: 4)) : AnyLayout(HStackLayout(spacing: 14))
            row {
                HStack(spacing: 14) {
                    Group { if let icon { Icon(icon) } else if let symbol { Image(systemName: symbol).fontWeight(.medium) } else { Color.clear } }.frame(width: 22, height: 22).glyph().accessibilityHidden(true)
                    Text(name).foregroundStyle(Color.ink)
                }
                .fixedSize(horizontal: false, vertical: true)
                control.frame(maxWidth: .infinity, alignment: size.stacks ? .leading : .trailing)
            }
            .padding(.horizontal, 14)
            .padding(.vertical, 6)
            .frame(minHeight: 48)
        }
    }

    private struct Value: View {
        var text: String
        var body: some View {
            HStack(spacing: 6) {
                Text(verbatim: text).lineLimit(1).truncationMode(.middle)
                Image(systemName: "chevron.down").font(.caption2.weight(.semibold)).foregroundStyle(Color.chevron)
            }
            .foregroundStyle(Color.muted).frame(minHeight: 36).contentShape(.rect)
        }
    }

    private func failed(_ f: StartError) -> some View {
        VStack(alignment: .leading, spacing: 8) {
            Text(attempt.isUnsure ? "It may have started" : "It did not start").font(.body.weight(.semibold)).foregroundStyle(Color.fault)
            Text(verbatim: Say.error(f)).quiet()
            if attempt.isUnsure { Text("Try Again looks for it first, and starts it only if it is not there. To change something, start another one.").quiet() }
            ViewThatFits(in: .horizontal) {
                HStack(spacing: 8) { ways(f) }
                VStack(alignment: .leading, spacing: 8) { ways(f) }
            }
            .buttonStyle(.small)
        }
    }

    @ViewBuilder private func ways(_ f: StartError) -> some View {
        if !f.pane.isEmpty, let p = project {
            Button("Show Its Terminal") { dismiss(); nav.go(.terminal(TerminalRef(machine: p.machine, session: "", pane: f.pane))) }
        }
        if attempt.isUnsure { Button("Start Another One") {
                if let d = attempt.doubt { app.source.giveUp(d.id) }
                attempt.giveUp()
                failure = nil
                if project == nil { fill() } else { Task { await ask() } }
            } }
    }

    // What it does.

    /// Whether a new worktree can be made in the chosen project.
    private var branches: Bool { project.map { !$0.isPlain && app.can($0.machine, WorktreeAdd.type) } ?? true }

    private var ready: Bool {
        if attempt.isUnsure { return !busy }
        return !busy && project != nil && (!prompt.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty || !photos.isEmpty)
            && (isNew ? !branch.trimmingCharacters(in: .whitespaces).isEmpty : !tree.isEmpty)
    }

    private func name(_ path: String) -> String { path.split(separator: "/").last.map(String.init) ?? path }

    private func fill() {
        guard project == nil else { return }
        // One of before, whose end nobody knows, comes first: another start
        // of the same may be the second.
        if !attempt.isUnsure, let d = app.source.doubts.first { return take(d) }
        let last = app.source.lastStart
        harness = last.harness
        model = last.model
        if let place, let (p, t) = app.worktree(place) {
            project = p
            tree = t.path
            isNew = false
        } else {
            let there = app.source.projects.filter { app.isOnline($0.machine) }
            project = there.first { $0.id == last.project } ?? there.first
            tree = project?.worktrees.first?.path ?? ""
        }
        if !branches { isNew = false }
        focus = .prompt
        #if DEBUG
            DemoStage.fill(prompt: $prompt, branch: $branch, photos: $photos, model: $model)
        #endif
    }

    private func take(_ d: NewConversation) {
        attempt = StartAttempt(doubt: d)
        (prompt, photos, harness, model) = (d.prompt, d.photos, d.harness, d.model)
        (project, tree, isNew) = (app.worktree(WorktreeRef(machine: d.machine, path: d.cwd))?.0, d.cwd, false)
        failure = StartError(why: .failed, text: "You left, or the connection ended, before \(app.name(d.machine)) said whether it did.", pane: "")
    }

    private func choose(_ p: ProjectRow) {
        project = p
        tree = p.worktrees.first?.path ?? ""
        if !branches { isNew = false }
    }

    private func ask() async {
        guard let m = project?.machine, !attempt.isUnsure else { return }
        harnesses = (try? await app.source.harnesses(on: m)) ?? []
        // One that this machine has not is no choice.
        let usable = harnesses.filter { $0.available && $0.logged_in }
        if !usable.isEmpty, !usable.contains(where: { $0.harness == harness }) { harness = usable[0].harness; model = "" }
        if let h = usable.first(where: { $0.harness == harness }), !model.isEmpty, !h.models.contains(where: { $0.id == model }) { model = "" }
    }

    private func start() async {
        if let doubt = attempt.doubt {
            dictation.stop()
            busy = true
            defer { busy = false }
            return await start(doubt, in: project)
        }
        guard let p = project else { return }
        dictation.stop()
        busy = true
        failure = nil
        defer { busy = false }
        if isNew, made.isEmpty {
            do {
                made = try await app.source.addWorktree(on: p.machine, project: p, branch: branch.trimmingCharacters(in: .whitespaces), from: "")
            } catch {
                failure = StartError(why: .failed, text: Say.error(error), pane: "")
                return
            }
        }
        var want = NewConversation(machine: p.machine, cwd: isNew ? made : tree, harness: harness)
        want.model = model
        want.prompt = prompt.trimmingCharacters(in: .whitespacesAndNewlines)
        want.photos = photos
        await start(attempt.next(want), in: p)
    }

    private func start(_ new: NewConversation, in p: ProjectRow?) async {
        do {
            let ref = try await app.source.start(new)
            // One that waits for the user's word was not sent.
            let asks = app.source.conversation(ref).outbox.contains { $0.step.asks }
            if !asks, !new.prompt.isEmpty || !new.photos.isEmpty { app.sent(ref, project: p?.name ?? "") }
            if let p {
                var last = LastStart()
                last.machine = p.machine
                last.project = p.id
                last.harness = new.harness
                last.model = new.model
                app.source.lastStart = last
            }
            dismiss()
            nav.show(.conversation(ref))
        } catch {
            attempt.failed(error)
            failure = error as? StartError ?? StartError(why: .failed, text: Say.error(error), pane: "")
        }
    }
}
