#if DEBUG
    import Foundation
    import Observation
    import Store
    import Wire

    /// The machines, agents and conversations of docs/mobile/screens.html, for
    /// screenshots and for trying the screens without a machine. Debug builds
    /// show it when they are started with `-demo`; `-screen` and the id of a
    /// screen there bring the app into that very state (DemoStage). It
    /// connects to nothing. What the user does changes it as the answer of a
    /// machine would, a moment later.
    @MainActor
    @Observable
    final class DemoWorld: DataSource {
        var machines: [MachineRow] = []
        var agents: [AgentRow] = []
        var projects: [ProjectRow] = []
        var notifications = NotificationSettings()
        var lastStart = LastStart()
        /// What becomes of the next starts, the first of them first, and what
        /// was asked for.
        @ObservationIgnored var starts: [any Error] = []
        @ObservationIgnored private(set) var started: [NewConversation] = []
        /// The starts nobody knows the end of, as the machines keep them.
        var doubts: [NewConversation] = []
        func giveUp(_ conversation: String) { doubts.removeAll { $0.id == conversation } }
        /// The machines that were dialled anew.
        @ObservationIgnored private(set) var dialled: [String] = []
        func redial(_ machine: String) async { dialled.append(machine); try? await Task.sleep(for: delay) }
        func runs(_ ref: ConversationRef, _ h: HarnessName) { for i in agents.indices where agents[i].conversation == ref { agents[i].harness = h } }
        var pushTarget: PushTarget?
        var activities: [ConversationRef: PushActivity] = [:]
        var planned = WorktreePlan.Reply()
        @ObservationIgnored private var talks: [ConversationRef: DemoTalk] = [:]
        @ObservationIgnored let delay = Duration.milliseconds(700)
        /// What becomes of an answer, when it is not taken.
        @ObservationIgnored var verdict: Answering?

        /// 29 December 2026, 9:41 where the phone is.
        static let now = Calendar.current.date(from: DateComponents(year: 2026, month: 12, day: 29, hour: 9, minute: 41))!
        nonisolated static let studio = "a001", attic = "a002", notebook = "a003", cellar = "a004"
        static func at(_ hour: Int, _ minute: Int, day: Int = 29) -> Date {
            Calendar.current.date(from: DateComponents(year: 2026, month: 12, day: day, hour: hour, minute: minute))!
        }
        static func ago(_ minutes: Double) -> Date { now.addingTimeInterval(-minutes * 60) }

        init() {
            machines = [
                machine(Self.studio, "studio", "darwin", .online),
                machine(Self.attic, "attic", "linux", .online),
                machine(Self.notebook, "notebook", "darwin", .notReachable(since: Self.at(9, 12)), seen: Self.at(9, 12)),
                machine(Self.cellar, "cellar", "linux", .online, seen: Self.at(20, 0, day: 27)),
            ]
            machines[3].server = nil
            agents = [Self.expiry(), Self.bulk(), Self.maps(), Self.accents(12), Self.glaze(4)]
            projects = [
                project(Self.studio, "orchard", [("main", "main", 0, 0, 0), ("session-expiry", "fix/session-expiry", 0, 3, 2), ("go-1-27", "chore/go-1-27", 0, 1, 4)]),
                project(Self.studio, "kiln", [("main", "main", 0, 0, 0), ("glaze-presets", "feature/glaze-presets", 8, 0, 0)]),
                project(Self.attic, "ferry", [("main", "main", 0, 0, 2), ("bulk-import", "feature/bulk-import", 9, 2, 0)]),
                project(Self.attic, "fieldnotes", [("main", "main", 3, 0, 0), ("offline-maps", "feature/offline-maps", 5, 0, 0)]),
                project(Self.notebook, "orchard", [("main", "main", 2, 0, 0), ("passkeys", "spike/passkeys", 0, 6, 0)]),
            ]
            planned = Self.plan
            notifications.showsQuestions = false
        }

        static let methods = [
            Info.type, Items.type, PushSet.type, PushTest.type, PushStatus.type, AIStart.type, WorktreeAdd.type, ImagePut.type, ImageGet.type,
            WorktreeDiff.type, WorktreePlan.type, WorktreeMerge.type,
        ]

        private func machine(_ id: String, _ name: String, _ os: String, _ reach: Reach, seen: Date = now) -> MachineRow {
            let info = InfoReply.with {
                $0.protocol = phoneVersion; $0.version = "0.1.0"; $0.machine = name; $0.os = os; $0.methods = Self.methods; $0.notifies = true
                $0.server = .with { $0.running = true; $0.version = "0.1.0" }
            }
            let server = ServerWelcome.with { $0.version = "0.1.0"; $0.caps = [.catalog, .agents, .aiNotices, .aiOpen, .viewPassive] }
            return MachineRow(id: id, name: name, reach: reach, info: info, server: server, seen: seen)
        }

        private func project(_ machine: String, _ name: String, _ trees: [(String, String, Int, Int, Int)]) -> ProjectRow {
            ProjectRow(machine: machine, root: "/Users/me/dev", name: name, worktrees: trees.map { t in
                WorktreeRow(name: t.0, path: "/Users/me/dev/\(name)/\(t.0)", git: .with { $0.branch = t.1; $0.changes = t.2; $0.ahead = t.3; $0.behind = t.4; $0.has_upstream = true })
            })
        }

        // Agents.

        static func row(_ n: Int, _ machine: String, _ status: RowStatus, _ title: String, _ project: String, _ branch: String, _ tree: String, _ minutes: Double) -> AgentRow {
            let id = String(format: "00000000-0000-4000-8000-%012d", n)
            var a = AgentRow(
                id: id, machine: machine, pane: "p\(n)", session: "s\(n)", conversation: ConversationRef(machine: machine, conversation: id), kind: .ai,
                status: status, title: title, project: project, branch: branch, cwd: "/Users/me/dev/\(project)/\(tree)", since: ago(minutes))
            a.harness = .claude
            return a
        }
        static func expiry(_ status: RowStatus = .needsYou, _ minutes: Double = 2) -> AgentRow {
            var a = row(1, studio, status, "Session expiry", "orchard", "fix/session-expiry", "session-expiry", minutes)
            a.before = "The new lifetime is in and tested. Existing rows still carry the old 90 day expiry, so I need a decision before I migrate them."
            if status == .needsYou { a.request = sessions }
            return a
        }
        static func bulk() -> AgentRow {
            var a = row(2, attic, .needsYou, "Bulk import", "ferry", "feature/bulk-import", "bulk-import", 6)
            a.request = ask("b", [unreadable])
            return a
        }
        static func maps() -> AgentRow {
            var a = row(3, attic, .failed, "Offline maps", "fieldnotes", "feature/offline-maps", "offline-maps", 20)
            a.outcome = "Claude Code exited unexpectedly"
            return a
        }
        static func accents(_ minutes: Double) -> AgentRow {
            var a = row(4, attic, .done, "Accents in search", "fieldnotes", "main", "main", minutes)
            a.outcome = "Search now ignores accents. All 214 tests pass."
            return a
        }
        static func glaze(_ minutes: Double) -> AgentRow { row(5, studio, .working, "Glaze presets", "kiln", "feature/glaze-presets", "glaze-presets", minutes) }
        static func go() -> AgentRow {
            var a = row(6, studio, .needsYou, "Go 1.27", "orchard", "chore/go-1-27", "go-1-27", 1)
            a.request = .with {
                $0.id = "g"; $0.token = "g"; $0.kind = .approval; $0.title = "Bash"; $0.decisions = ["allow", "deny"]
                $0.text = "cd ../main && git stash list && \\\n  go test -bench=. ./internal/store"
                $0.reason = "This command changes directory before running a version-control command."
            }
            return a
        }
        static func slow() -> AgentRow { row(7, studio, .working, "Slow startup", "kiln", "main", "main", 3) }
        static func terminal() -> AgentRow {
            AgentRow(
                id: studio + "/p8", machine: studio, pane: "p8", session: "s8", conversation: nil, kind: .claude, status: .idle, title: "Claude Code in a terminal",
                project: "kiln", branch: "main", cwd: "/Users/me/dev/kiln/main", since: ago(180))
        }
        static func passkeys() -> AgentRow {
            var a = row(9, notebook, .idle, "Passkeys", "orchard", "spike/passkeys", "passkeys", 29)
            a.stale = true
            return a
        }

        static func question(_ text: String, _ options: [(String, String)], multi: Bool = false) -> Question {
            .with {
                $0.id = text; $0.text = text; $0.other = true; $0.blocking = true; $0.multi = multi
                $0.options = options.map { o in .with { $0.label = o.0; $0.description = o.1 } }
            }
        }
        static func ask(_ token: String, _ questions: [Question]) -> OpenRequest {
            .with { $0.id = "request-" + token; $0.kind = .question; $0.token = token; $0.questions = questions }
        }
        static let sessions = ask("a", [question("How should existing sessions be handled when the new expiry ships?", [
            ("Convert on the next request (Recommended)", "Nobody is logged out. Old rows stay up to 90 days."),
            ("Keep until they expire", "No migration. Two lifetimes until March."),
            ("Sign everyone out once", "One lifetime from today. About 1,900 people log in again."),
        ])])
        static let unreadable = question("What should happen to rows that cannot be read?", [("Skip them and list them", ""), ("Stop the import", "")])
        static let formats = question("Which formats should it accept?", [
            ("CSV", "The two files from the uploads folder"), ("Excel", "Adds a dependency of 4 MB"), ("JSON", "What the API already exports"),
        ], multi: true)
        static let form = OpenRequest.with {
            $0.id = "f"; $0.token = "f"; $0.kind = .elicitation; $0.title = "tiles"; $0.decisions = ["accept", "decline"]
            $0.text = "To download a region for the test."
            $0.schema = """
                {"type":"object","required":["region","detail","token"],"properties":{
                "region":{"type":"string","title":"Region"},
                "detail":{"type":"string","title":"Detail","oneOf":[{"const":"12","title":"Up to zoom 12"},{"const":"14","title":"Up to zoom 14"},{"const":"16","title":"Up to zoom 16"}]},
                "token":{"type":"string","title":"Access token","format":"password"}}}
                """
        }

        // What the screens ask for.

        func refreshProjects() async { try? await Task.sleep(for: delay) }
        func conversation(_ ref: ConversationRef) -> any ConversationModel { talk(ref) }

        func talk(_ ref: ConversationRef) -> DemoTalk {
            if let t = talks[ref] { return t }
            let t = DemoTalk(ref, agents.first { $0.conversation == ref }, self)
            talks[ref] = t
            return t
        }

        /// What was answered.
        @ObservationIgnored private(set) var answers: [Answer] = []
        func answer(_ ref: ConversationRef, _ answer: Answer, by end: ContinuousClock.Instant?) async {
            guard let i = agents.firstIndex(where: { $0.conversation == ref }) else { return }
            answers.append(answer)
            agents[i].answering = .sending
            try? await Task.sleep(for: delay)
            guard let i = agents.firstIndex(where: { $0.conversation == ref }) else { return }
            if let verdict { agents[i].answering = verdict; return }
            agents[i].answering = .answered
            agents[i].request = nil
            agents[i].status = .working
            agents[i].since = Self.now
            talk(ref).answered(answer)
        }

        func search(_ text: String) -> AsyncStream<SearchResults> {
            func found(_ machine: String, _ id: String, _ title: String, _ snippet: String, _ tree: String, _ date: Date, _ status: ConversationStatus) -> SearchResults.Found {
                .init(machine: machine, conversation: .with {
                    $0.ref = "devtools:" + id; $0.title = title; $0.snippet = snippet; $0.worktree = tree; $0.cwd = "/Users/me/dev/" + tree
                    $0.updated = date.formatted(.iso8601); $0.status = status; $0.live = status != .ended
                })
            }
            var r = SearchResults()
            r.found = [
                found(Self.studio, agents.first?.id ?? "1", "Session expiry", "Existing rows still carry the old 90 day expiry, so I need a decision", "orchard/session-expiry", Self.ago(2), .blocked),
                found(Self.studio, "21", "Cookie flags on the login page", "The cookie’s expiry follows the session, not the browser.", "orchard/main", Self.at(15, 0, day: 25), .ended),
                found(Self.attic, "22", "Tile cache eviction", "Eviction is by age. An expiry per region would need another table", "fieldnotes/main", Self.at(15, 0, day: 14), .ended),
            ].filter { ($0.conversation.title + $0.conversation.snippet).localizedCaseInsensitiveContains(text) }
            r.failed = ["notebook", "cellar"]
            return AsyncStream { $0.yield(r); $0.finish() }
        }

        func harnesses(on machine: String) async throws -> [HarnessInfo] {
            [
                .with {
                    $0.harness = .claude; $0.available = true; $0.logged_in = true
                    $0.models = ["Opus 5.5", "Sonnet 5"].map { id in .with { $0.id = id; $0.efforts = ["low", "medium", "high"] } }
                },
                .with { $0.harness = .codex; $0.available = true; $0.logged_in = true; $0.models = [.with { $0.id = "gpt-6.3-astra"; $0.efforts = ["low", "medium", "high"] }] },
            ]
        }

        func addWorktree(on machine: String, project: ProjectRow, branch: String, from: String) async throws -> String {
            try await Task.sleep(for: delay)
            let name = branch.split(separator: "/").last.map(String.init) ?? branch
            let path = project.root + "/" + project.name + "/" + name
            if let i = projects.firstIndex(where: { $0.id == project.id }) { projects[i].worktrees.append(WorktreeRow(name: name, path: path, git: .with { $0.branch = branch })) }
            return path
        }

        func start(_ new: NewConversation) async throws -> ConversationRef {
            started.append(new)
            try await Task.sleep(for: delay)
            if !starts.isEmpty {
                let e = starts.removeFirst()
                if (e as? StartError)?.why == .timeout, !doubts.contains(new) { doubts.append(new) }
                throw e
            }
            giveUp(new.id)
            let ref = ConversationRef(machine: new.machine, conversation: new.id), parts = new.cwd.split(separator: "/").map(String.init)
            if let i = agents.firstIndex(where: { $0.conversation == ref }) {
                agents[i].status = .idle
                agents[i].outcome = ""
                talk(ref).resumed()
                return ref
            }
            agents.append(AgentRow(
                id: new.id, machine: new.machine, conversation: ref, kind: .ai, status: .working, title: String(new.prompt.prefix(40)), project: parts.dropLast().last ?? "",
                branch: parts.last ?? "", cwd: new.cwd, since: Self.now))
            talk(ref).send(new.prompt, photos: new.photos, delivery: .queue)
            return ref
        }

        func diff(_ place: WorktreeRef, base: DiffBaseKind, file: String) async throws -> WorktreeDiff.Reply { Self.changes }
        /// The reply to the next merge does not arrive.
        @ObservationIgnored var lost = false
        func plan(_ place: WorktreeRef) async throws -> WorktreePlan.Reply { planned }
        func merge(_ place: WorktreeRef, _ merge: WorktreeMerge) async throws -> WorktreeMerge.Reply {
            try await Task.sleep(for: delay)
            if lost { lost = false; throw LinkError.replyLost }
            return .with { $0.main = "9f2c41d0"; $0.branch = "fix/session-expiry"; $0.commits = merge.style == .squash ? 1 : 3; $0.removed = merge.remove }
        }

        func terminals(in place: WorktreeRef) -> [TerminalRow] {
            var all = [TerminalRow(machine: place.machine, session: "s1", pane: place.path.contains("/kiln/") ? "kiln" : "t1", name: "zsh", title: "go test ./...", cwd: place.path)]
            if place.machine == Self.studio { all.append(TerminalRow(machine: place.machine, session: "s2", pane: "t2", name: "server", title: "air -c .air.toml", cwd: place.path)) }
            return all
        }
        func watch(machine: String, session: String, pane: String) async throws -> any PaneWatch {
            try await Task.sleep(for: .milliseconds(200))
            guard machines.contains(where: { $0.id == machine && $0.reach == .online }) else { throw LinkError.notSent }
            guard !old else { throw LinkError.refused(code: "unsupported", text: "") }
            guard !closed.contains(pane) else { throw LinkError.refused(code: "no-pane", text: "") }
            return DemoTerminal(pane: pane)
        }
        /// The panes that were closed at the desk.
        var closed: Set<String> = []
        /// The machines are too old for passive views.
        var old = false
        func pane(_ id: String, on machine: String) -> PaneKnown {
            guard machines.contains(where: { $0.id == machine && $0.reach == .online }) else { return .unknown }
            guard !closed.contains(id) else { return .gone }
            let kiln = id == "kiln" || id == "p5"
            return .here(PaneRow(terminal: TerminalRow(
                machine: machine, session: "s1", pane: id, name: id == "nvim" ? "nvim" : id == "p8" ? "claude" : "zsh", cwd: "/Users/me/dev/" + (kiln ? "kiln/glaze-presets" : "orchard/session-expiry"))))
        }

        func testNotification(on machine: String) async throws -> Delivery {
            try await Task.sleep(for: delay)
            return .with { $0.at = Int64(Self.now.timeIntervalSince1970 * 1000); $0.state = .sent; $0.status = 200; $0.attempts = 1 }
        }
        func deliveries(on machine: String) async throws -> PushStatus.Reply {
            .with {
                $0.notifies = machine != Self.cellar
                if !$0.notifies { $0.notifies_not = .noServer }
                $0.last = machine == Self.attic
                    ? .with { $0.at = Int64(Self.at(9, 20).timeIntervalSince1970 * 1000); $0.state = .failed; $0.status = 403; $0.reason = "InvalidProviderToken"; $0.attempts = 1 }
                    : .with { $0.at = Int64(Self.at(9, 39).timeIntervalSince1970 * 1000); $0.state = .sent; $0.status = 200; $0.attempts = 1 }
            }
        }

        /// In the place of the pairing of the demo.
        @ObservationIgnored var pairing: (any Pairing)?
        func pair() -> any Pairing { pairing ?? DemoPair() }
        func add(_ machine: PairedMachine) { if !machines.contains(where: { $0.id == machine.id }) { machines.append(MachineRow(id: machine.id, name: machine.name, reach: .connecting)) } }
        func forget(machine: String) {
            machines.removeAll { $0.id == machine }
            agents.removeAll { $0.machine == machine }
            projects.removeAll { $0.machine == machine }
        }
        func unlock() async {}
        func lock() async {}

        // The change of the mockups.

        static let changes = WorktreeDiff.Reply.with {
            $0.base = .with { $0.kind = .main; $0.ref = "main"; $0.commit = "9f2c41d0" }
            $0.additions = 128
            $0.deletions = 41
            func file(_ path: String, _ add: Int, _ del: Int, _ hunks: [DiffHunk]) -> DiffFile {
                .with { $0.path = path; $0.op = .modify; $0.additions = add; $0.deletions = del; $0.hunks = hunks }
            }
            func line(_ op: LineOp, _ old: Int, _ new: Int, _ text: String, _ emph: String = "") -> DiffLine {
                .with {
                    $0.op = op; $0.old = old; $0.new = new; $0.text = text
                    if let r = text.range(of: emph) {
                        let from = text.utf8.distance(from: text.startIndex, to: r.lowerBound)
                        $0.emph = [.with { $0.start = from; $0.end = from + emph.utf8.count }]
                    }
                }
            }
            $0.files = [
                file("internal/session/store.go", 42, 11, [.with {
                    $0.old_start = 38; $0.old_lines = 8; $0.new_start = 38; $0.new_lines = 14; $0.section = "func (s *Store) Get"
                    $0.lines = [
                        line(.context, 38, 38, "row, err := s.db.Session(ctx, id)"), line(.context, 39, 39, "if err != nil {"),
                        line(.context, 40, 40, "    return nil, err"), line(.context, 41, 41, "}"),
                        line(.delete, 42, 0, "if row.Expires.Before(time.Now()) {", "time.Now()"), line(.add, 0, 42, "if row.Expires.Before(s.now()) {", "s.now()"),
                        line(.context, 43, 43, "    return nil, ErrExpired"), line(.context, 44, 44, "}"),
                        line(.add, 0, 45, "if row.Lifetime != s.lifetime {"), line(.add, 0, 46, "    row = s.convert(row)"),
                        line(.add, 0, 47, "    if err := s.db.Save(ctx, row); err != nil {"), line(.add, 0, 48, "        return nil, err"),
                        line(.add, 0, 49, "    }"), line(.add, 0, 50, "}"), line(.context, 45, 51, "return row, nil"),
                    ]
                }]),
                file("internal/session/store_test.go", 61, 8, [.with {
                    $0.old_start = 12; $0.old_lines = 1; $0.new_start = 12; $0.new_lines = 3; $0.section = "func TestGet"
                    $0.lines = [line(.context, 12, 12, "s := newStore(t)"), line(.add, 0, 13, "s.now = func() time.Time { return day }"), line(.add, 0, 14, "s.lifetime = 14 * 24 * time.Hour")]
                }]),
                file("internal/http/login.go", 9, 9, []), file("docs/sessions.md", 14, 3, []), file("migrations/0019_lifetime.sql", 2, 10, []),
            ]
        }

        static let plan = WorktreePlan.Reply.with {
            $0.project = "orchard"; $0.branch = "fix/session-expiry"; $0.head = "b1"; $0.main_branch = "main"; $0.main_path = "/Users/me/dev/orchard/main"
            $0.main = "9f2c41d0"; $0.base = "8a"; $0.count = 3; $0.behind = 2; $0.files = 5; $0.additions = 128; $0.deletions = 41
            $0.commits = ["shorten the session lifetime to 14 days", "convert old rows on the next request", "test the new lifetime"].map { s in .with { $0.commit = s; $0.subject = s } }
            $0.message = "Limit sessions to 14 days\n\nOld rows are converted on the next request, so nobody is logged out."
        }
    }

    struct DemoPair: Pairing {
        func begin(code: String, deviceName: String) async throws -> [String] {
            try await Task.sleep(for: .milliseconds(600))
            return ["copper", "lantern", "river"]
        }
        func finish() async throws -> PairedMachine {
            try await Task.sleep(for: .seconds(4))
            return PairedMachine(id: DemoWorld.studio, name: "studio", user: "me", port: 22, addresses: ["studio.example"], hostKey: Data(count: 32), signKey: Data(count: 32))
        }
        func keysCode(deviceName: String) async throws -> String { "devtools-keys-1.demo" }
        func manual(machineCode: String) throws -> PairedMachine { throw LinkError.malformed("") }
        func cancel() async {}
    }
#endif
