import Store
import SwiftUI
import Transcript
import Wire

/// What is open and chosen in the changes of a worktree.
@MainActor
@Observable
final class ChangesModel {
    var base = DiffBaseKind.main
    var reply: WorktreeDiff.Reply?
    var failed = ""
    var open: Set<String> = []
    var chosen: LineChoice?
    var question = ""
}

/// What a worktree changed: one file open, the others folded. A tap chooses
/// lines to ask the agent about.
struct ChangesScreen: View {
    var place: WorktreeRef
    var from: ConversationRef?
    /// Beside a conversation, where the bar of the window is not its own.
    var aside = false
    @Environment(AppModel.self) private var app
    @Environment(Navigator.self) private var nav
    @Environment(\.dynamicTypeSize) private var size

    // Kept by the window, for a panel that makes way and comes back.
    private var kept: ChangesModel { nav.changes(place) }
    private var base: DiffBaseKind { kept.base }
    private var reply: WorktreeDiff.Reply? { get { kept.reply } nonmutating set { kept.reply = newValue } }
    private var failed: String { get { kept.failed } nonmutating set { kept.failed = newValue } }
    private var open: Set<String> { get { kept.open } nonmutating set { kept.open = newValue } }
    private var chosen: LineChoice? { get { kept.chosen } nonmutating set { kept.chosen = newValue } }
    private var question: String { get { kept.question } nonmutating set { kept.question = newValue } }
    @State private var asking = false
    @State private var target: Change?
    @State private var at = -1
    @State private var dictation = Dictation()
    @Environment(\.accessibilityReduceMotion) private var still

    var body: some View {
        ScrollViewReader { scroll in
            ScrollView {
                LazyVStack(alignment: .leading, spacing: 0, pinnedViews: .sectionHeaders) {
                    if let reply {
                        if reply.files.isEmpty { Text(nothing).quiet(.body).padding(24) }
                        ForEach(reply.files, id: \.path) { file($0) }
                        if reply.omitted > 0 { Text("\(Words.count(reply.omitted, "more file")) \(reply.omitted == 1 ? "is" : "are") not shown.").quiet().padding(16) }
                    } else if failed.isEmpty {
                        ProgressView().frame(maxWidth: .infinity).padding(40)
                    } else {
                        VStack(alignment: .leading, spacing: 16) {
                            Text(verbatim: failed).quiet(.body)
                            Button("Try Again") { failed = ""; Task { await load() } }.buttonStyle(.quiet)
                        }
                        .padding(24)
                    }
                }
                .padding(.bottom, 24)
            }
            .scrollDismissesKeyboard(.interactively)
            .refreshable { await load() }
            .onChange(of: target) {
                guard let target else { return }
                withAnimation(still ? nil : .snappy) { scroll.scrollTo(target, anchor: UnitPoint(x: 0, y: 0.15)) }
            }
            #if DEBUG
                .onChange(of: chosen) { if DemoStage.isAsked, let c = chosen, c.path != reply?.files.first?.path { scroll.scrollTo(c.path) } }
            #endif
        }
        .background(Color.ground)
        .task(id: base) { await load() }
        .onDisappear { dictation.stop() }
        .modifier(ChangesBar(shown: !aside, title: title, subtitle: "against \(against)"))
        .toolbar {
            if !aside {
                if nav.wide {
                    // The bar at the bottom would reach under the sidebar.
                    ToolbarItemGroup(placement: .primaryAction) { steps }
                    ToolbarItem(placement: .primaryAction) { middle }
                    ToolbarItemGroup(placement: .primaryAction) { merge; more }
                } else {
                    ToolbarItem(placement: .primaryAction) { more }
                    ToolbarItemGroup(placement: .bottomBar) { steps }
                    ToolbarSpacer(.flexible, placement: .bottomBar)
                    ToolbarItem(placement: .bottomBar) { middle }
                    ToolbarSpacer(.flexible, placement: .bottomBar)
                    ToolbarItem(placement: .bottomBar) { merge }
                }
            }
        }
        .toolbarVisibility(.hidden, for: .tabBar)
        .safeAreaBar(edge: .top) {
            if aside {
                HStack(spacing: 10) {
                    middle.padding(.horizontal, 16).frame(minHeight: 44).glassEffect(.regular.interactive(), in: .capsule)
                    Text(title).quiet()
                    Spacer()
                    merge.labelStyle(.iconOnly).frame(width: 44, height: 44).glyph().glassEffect(.regular.interactive(), in: .circle)
                }
                .foregroundStyle(Color.ink).padding(.horizontal, 16).padding(.vertical, 6)
            }
        }
        .sheet(isPresented: $asking) {
            NavigationStack {
                ScrollView { askCard.padding(16) }
                    .navigationTitle("Ask about it").toolbarTitleDisplayMode(.inline).toolbar { CloseButton() }
            }
            .presentationDetents([.medium, .large])
        }
    }

    /// Against what, or at sizes where no card fits between the lines, the
    /// way to ask about those chosen.
    @ViewBuilder private var middle: some View { if size.stacks, chosen != nil { ask } else { baseMenu } }

    private var nothing: String { base == .uncommitted ? "Everything here is committed." : "Nothing here differs from \(against)." }
    private var against: String {
        switch reply?.base.kind ?? base {
        case .uncommitted: "the last commit"
        case .upstream: "its upstream"
        default: reply.map { $0.base.ref.isEmpty ? "main" : $0.base.ref } ?? "main"
        }
    }
    private var title: String {
        if size.stacks, let c = chosen { return c.path.split(separator: "/").last.map(String.init) ?? c.path }
        return reply.map { Words.count($0.files.count + $0.omitted, "file") } ?? "Changes"
    }

    private func load() async {
        do {
            let r = try await app.source.diff(place, base: base, file: "")
            let first = reply == nil
            if r != reply { chosen = nil }
            reply = r
            if first, let f = r.files.first { open = [f.path] }
            #if DEBUG
                DemoStage.choose(&chosen, &question, in: r)
            #endif
        } catch LinkError.refused("no-worktree", _) {
            // Removed since, as after a merge from here.
            reply = nil
            chosen = nil
            failed = "This worktree is no longer there."
        } catch { if reply == nil { failed = Say.error(error) } else { app.report("The changes were not read again", error) } }
    }

    // One file.

    private func file(_ f: DiffFile) -> some View {
        let isOpen = open.contains(f.path)
        return Section {
            if isOpen {
                if f.binary { Text("A binary file.").quiet().padding(16) }
                ForEach(Array(f.hunks.enumerated()), id: \.offset) { n, h in
                    Text(verbatim: h.section.isEmpty ? " " : h.section).mono(.caption).foregroundStyle(Color.muted)
                        .padding(.leading, 50).padding(.top, n == 0 ? 6 : 14).padding(.bottom, 2).id(Change(path: f.path, hunk: n))
                    ForEach(Array(h.lines.enumerated()), id: \.offset) { i, line in
                        let on = chosen.map { $0.path == f.path && $0.hunk == n && $0.lines.contains(i) } ?? false
                        Button { choose(f, n, i) } label: { CodeLine(line: line, chosen: on) }
                            .buttonStyle(.plain).hoverEffect(.highlight)
                            .accessibilityAddTraits(on ? .isSelected : [])
                        if !size.stacks, let c = chosen, c.path == f.path, c.hunk == n, c.end == i { askCard.padding(8) }
                    }
                }
                if f.truncated || f.hunks.isEmpty && !f.binary { WholeFile(file: f) { try await app.source.diff(place, base: base, file: f.path).files.first } got: { put($0) } }
                Color.clear.frame(height: 8)
            }
        } header: {
            Button {
                if isOpen { open.remove(f.path); if chosen?.path == f.path { chosen = nil } } else { open.insert(f.path) }
            } label: { FileHead(file: f, open: isOpen) }
                .buttonStyle(.row)
                .id(f.path)
        }
    }

    private func put(_ f: DiffFile) {
        guard let i = reply?.files.firstIndex(where: { $0.path == f.path }) else { return }
        reply?.files[i] = f
    }

    /// The whole changed block of a line, or the line alone when it did not
    /// change. A tap on what is chosen lets it go.
    private func choose(_ f: DiffFile, _ hunk: Int, _ i: Int) {
        if let c = chosen, c.path == f.path, c.hunk == hunk, c.lines.contains(i) {
            chosen = nil
            return
        }
        chosen = LineChoice(path: f.path, hunk: hunk, lines: LineChoice.block(f.hunks[hunk].lines, i))
    }

    // Asking.

    private var hunk: DiffHunk? {
        guard let c = chosen, let f = reply?.files.first(where: { $0.path == c.path }), f.hunks.indices.contains(c.hunk) else { return nil }
        return f.hunks[c.hunk]
    }

    /// Who is asked: the conversation one comes from, else the one that was
    /// last at work here.
    private var agent: ConversationRef? {
        from ?? app.agents(in: place).compactMap(\.conversation).first
    }

    private var askCard: some View {
        AskCard(
            choice: Binding { chosen ?? LineChoice(path: "", hunk: 0, lines: 0...0) } set: { chosen = $0 }, lines: hunk?.lines ?? [], question: Binding { question } set: { question = $0 },
            to: agent.map { Words.harness(app.harness($0)) }, dictation: dictation
        ) {
            guard let agent, let chosen, let hunk else { return }
            dictation.stop()
            app.source.conversation(agent).send(chosen.message(hunk.lines, question), photos: [], delivery: .queue)
            app.sent(agent)
            question = ""
            self.chosen = nil
            asking = false
            // The question is seen where it went.
            if !aside { nav.back(to: .conversation(agent)) } else if !nav.sideFits { nav.show(side: nil) }
        }
    }

    private var ask: some View { Button("Ask About It") { asking = true }.fontWeight(.semibold) }

    // The bars.

    private var baseMenu: some View {
        Menu {
            Picker("Compare", selection: Binding { base } set: { kept.base = $0 }) {
                Text("Against main").tag(DiffBaseKind.main)
                Text("Against its upstream").tag(DiffBaseKind.upstream)
                Text("Not committed").tag(DiffBaseKind.uncommitted)
            }
        } label: {
            HStack(spacing: 6) {
                Text(base == .main ? "Against main" : base == .upstream ? "Against its upstream" : "Not committed")
                Image(systemName: "chevron.down").imageScale(.small).foregroundStyle(Color.muted)
            }
        }
    }

    @ViewBuilder private var steps: some View {
        Button("Previous Change", systemImage: "chevron.up") { step(-1) }.disabled(changes.isEmpty)
        Button("Next Change", systemImage: "chevron.down") { step(1) }.disabled(changes.isEmpty)
    }

    private var merge: some View {
        Button { nav.sheet = .merge(place, from: from ?? agent) } label: { Label { Text("Merge into main") } icon: { Image("branch") } }
            .disabled(!app.can(place.machine, WorktreeMerge.type))
    }

    private var more: some View {
        Menu("More", systemImage: "ellipsis") {
            Button("Open All Files", systemImage: "arrow.up.and.line.horizontal.and.arrow.down") { open = Set(reply?.files.map(\.path) ?? []) }
            Button("Fold All Files", systemImage: "arrow.down.and.line.horizontal.and.arrow.up") { open = []; chosen = nil }
            Button("Copy the Path", systemImage: "doc.on.doc") { UIPasteboard.general.string = place.path }
        }
    }

    struct Change: Hashable { var path: String; var hunk: Int }
    private var changes: [Change] { (reply?.files ?? []).flatMap { f in f.hunks.indices.map { Change(path: f.path, hunk: $0) } } }

    private func step(_ by: Int) {
        let all = changes
        guard !all.isEmpty else { return }
        at = min(max(at + by, 0), all.count - 1)
        open.insert(all[at].path)
        target = all[at]
    }
}

/// The title only where the bar is the screen's own.
private struct ChangesBar: ViewModifier {
    var shown: Bool
    var title, subtitle: String
    func body(content: Content) -> some View {
        if shown { content.navigationTitle(title).subtitle(subtitle).toolbarTitleDisplayMode(.inline) } else { content }
    }
}

/// Reads a file of which the first answer had only the start.
private struct WholeFile: View {
    var file: DiffFile
    var read: () async throws -> DiffFile?
    var got: (DiffFile) -> Void
    @State private var busy = false
    @State private var failed = ""

    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            if !failed.isEmpty { Text(verbatim: failed).quiet() }
            Button(busy ? "Reading" : file.hunks.isEmpty ? "Show This File" : "Show the Rest") {
                busy = true
                Task {
                    do {
                        if let f = try await read(), !f.hunks.isEmpty, f != file { got(f) } else { failed = file.hunks.isEmpty ? "Only its name or its mode changed." : "The rest is too long to be shown here." }
                    } catch { failed = Say.error(error) }
                    busy = false
                }
            }
            .buttonStyle(.small).disabled(busy)
        }
        .padding(.leading, 50).padding(.vertical, 10)
    }
}

private struct FileHead: View {
    var file: DiffFile
    var open: Bool
    @Environment(\.dynamicTypeSize) private var size

    var body: some View {
        VStack(spacing: 0) {
            HStack(alignment: .firstTextBaseline, spacing: 10) {
                Image(systemName: "chevron.right").font(.caption.weight(.semibold)).foregroundStyle(Color.muted).rotationEffect(.degrees(open ? 90 : 0))
                VStack(alignment: .leading, spacing: 2) {
                    Text(verbatim: size.stacks ? file.path.split(separator: "/").suffix(2).joined(separator: "/") : file.path).font(.system(.footnote, design: .monospaced).weight(.semibold))
                        .foregroundStyle(Color.ink).lineLimit(size.stacks ? nil : 1).truncationMode(.head)
                    if let note { Text(note).quiet(.caption) }
                }
                Spacer(minLength: 0)
                if !size.stacks { Text(verbatim: "+\(file.additions) −\(file.deletions)").quiet(.footnote).monospacedDigit().fixedSize() }
            }
            .padding(.horizontal, 16)
            .frame(minHeight: 44)
            Rectangle().fill(Color.hair).frame(height: 1)
        }
        .background(Color.ground)
        .accessibilityElement(children: .ignore)
        .accessibilityLabel("\(file.path), \(file.additions) added, \(file.deletions) removed\(note.map { ", " + $0 } ?? "")")
        .accessibilityValue(open ? "Open" : "Folded")
        .accessibilityAddTraits([.isButton, .isHeader])
    }

    private var note: String? {
        switch file.op {
        case .add: "New"
        case .delete: "Deleted"
        case .rename: file.old_path.isEmpty ? "Renamed" : "Was \(file.old_path)"
        default: nil
        }
    }
}

/// A line of code. A long one wraps to its own indent.
struct CodeLine: View {
    var line: DiffLine
    var chosen: Bool
    @Environment(\.dynamicTypeSize) private var size
    @ScaledMetric(relativeTo: .caption) private var letter: CGFloat = 7.23
    @ScaledMetric(relativeTo: .caption) private var numbers: CGFloat = 26
    @ScaledMetric(relativeTo: .caption) private var sign: CGFloat = 16

    var body: some View {
        let (indent, text) = Self.code(line)
        HStack(alignment: .firstTextBaseline, spacing: 0) {
            if !size.stacks {
                Text(verbatim: String(line.op == .delete ? line.old : line.new)).font(.system(.caption2, design: .monospaced)).foregroundStyle(Color.muted)
                    .lineLimit(1).minimumScaleFactor(0.6).frame(width: numbers, alignment: .trailing).padding(.leading, 6)
            }
            Text(verbatim: line.op == .add ? "+" : line.op == .delete ? "−" : " ").frame(width: sign)
            // Code is no language, and a hyphen at the end of a line would be
            // read as a part of it.
            Text(text).typesettingLanguage(.init(identifier: "zxx")).padding(.leading, CGFloat(indent) * letter).frame(maxWidth: .infinity, alignment: .leading)
        }
        .font(.system(.caption, design: .monospaced))
        .foregroundStyle(Color.ink)
        .padding(.trailing, 12)
        .padding(.vertical, 1.5)
        .background(line.op == .add ? Color(uiColor: Palette.added) : line.op == .delete ? Color(uiColor: Palette.removed) : .clear)
        .overlay(alignment: .leading) { if chosen { Rectangle().fill(Color.ink).frame(width: 3) } }
        .contentShape(.rect)
        .accessibilityElement(children: .ignore)
        .accessibilityLabel("\(line.op == .add ? "Added" : line.op == .delete ? "Removed" : "Line") \(line.op == .delete ? line.old : line.new): \(line.text)")
        .accessibilityAddTraits(.isButton)
    }

    /// The indent in letters, and the rest with its colours. Spans count the
    /// bytes of the text; one outside it is left out.
    static func code(_ l: DiffLine) -> (Int, AttributedString) {
        let bytes = Array(l.text.utf8)
        var indent = 0, start = 0
        while start < bytes.count, bytes[start] == 0x20 || bytes[start] == 0x09 {
            indent += bytes[start] == 0x09 ? 4 : 1
            start += 1
        }
        func valid(_ s: [DiffSpan]) -> [DiffSpan] { s.filter { $0.start >= 0 && $0.start < $0.end && $0.end <= bytes.count } }
        let spans = valid(l.spans), emph = valid(l.emph)
        let cuts = Set([start, bytes.count] + (spans + emph).flatMap { [max($0.start, start), max($0.end, start)] }).sorted()
        var out = AttributedString()
        for (a, b) in zip(cuts, cuts.dropFirst()) {
            var piece = AttributedString(String(decoding: bytes[a..<b], as: UTF8.self).replacingOccurrences(of: "\t", with: "    "))
            for word in spans.filter({ $0.start <= a && b <= $0.end }).flatMap({ $0.class.split(separator: " ") }) {
                switch word {
                case "muted", "comment": piece.foregroundColor = .muted
                case "accent": piece.foregroundColor = .moving
                case "warning": piece.foregroundColor = .signal
                case "error": piece.foregroundColor = .fault
                case "strong", "bold": piece.font = .system(.caption, design: .monospaced).bold()
                case "italic": piece.font = .system(.caption, design: .monospaced).italic()
                case "underline": piece.underlineStyle = .single
                default: break
                }
            }
            if emph.contains(where: { $0.start <= a && b <= $0.end }) { piece.backgroundColor = Color(uiColor: l.op == .delete ? Palette.removedWords : Palette.addedWords) }
            out += piece
        }
        return (min(indent, 40), out)
    }
}
