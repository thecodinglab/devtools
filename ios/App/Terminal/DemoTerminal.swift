#if DEBUG
    import Foundation
    import SwiftUI
    import Terminal
    import Wire

    /// A pane of the demo, with the screens of docs/mobile/screens.html. It
    /// does what the server does with a size: a passive view has the desk's,
    /// Fit wraps it for this screen, and the end gives it back. What is typed
    /// is echoed at the prompt.
    @MainActor
    final class DemoTerminal: PaneWatch {
        /// What the desk has gone through, for the checks.
        static var log: [String] = []
        /// Every size the desk was asked to take, in order.
        static var sizes: [TerminalSize] = []
        /// The desk's size now.
        static var desk = (cols: 212, rows: 58)

        nonisolated let frames: AsyncStream<Frame>
        nonisolated let clipboard: AsyncStream<Data>
        private let feed: AsyncStream<Frame>.Continuation, copies: AsyncStream<Data>.Continuation
        private let pane: String
        private var size: (cols: Int, rows: Int)
        private var typed = "", seq: UInt64 = 0
        private var running: Task<Void, Never>?
        private static weak var current: DemoTerminal?

        init(pane: String) {
            self.pane = pane
            size = Self.desk
            (frames, feed) = AsyncStream.makeStream()
            (clipboard, copies) = AsyncStream.makeStream()
            Self.current?.end()
            Self.current = self
            Self.log.append("watch")
            show()
            if pane == "fast" { run() }
        }

        /// The connection is lost, as in a tunnel.
        static func cut() { current?.end(); current = nil }

        func send(_ input: TerminalInput) async throws {
            switch input {
            case .key(let key, let mod, let text):
                Self.log.append(mod == 0 ? key : "\(key)+\(mod)")
                if key == "backspace" { typed = String(typed.dropLast()) } else if key == "enter" { typed = "" } else { typed += text }
            case .paste(let t): Self.log.append("paste"); typed += t
            case .scroll: return
            }
            show()
        }
        func wantClipboard(_ on: Bool) async throws { Self.log.append("clipboard \(on)"); if on { copies.yield(Data("from the program".utf8)) } }
        func fit(cols: Int, rows: Int) async throws { Self.log.append("fit"); Self.sizes.append(TerminalSize(cols: cols, rows: rows)); size = (cols, rows); show() }
        func giveBack() async throws { Self.log.append("give back"); size = Self.desk; show() }
        func close() async {
            guard Self.current === self else { return end() }
            Self.log.append("close")
            Self.current = nil
            end()
        }
        private func end() { running?.cancel(); feed.finish(); copies.finish() }

        private func show() {
            var rows: [String], cursor: (Int, Int)?
            switch pane {
            case "nvim": (rows, cursor) = (Self.nvim(size.cols, size.rows), (19, 49))
            case "kiln": (rows, cursor) = Self.wrap(Self.kiln, prompt: Self.kilnPrompt + typed, size)
            default: (rows, cursor) = Self.wrap(Self.tests, prompt: Self.prompt + (typed.isEmpty ? "TZ=UTC" : typed), size)
            }
            send(rows, cursor)
        }

        private func send(_ rows: [String], _ cursor: (Int, Int)?) {
            seq += 1
            feed.yield(.with {
                $0.pane = pane; $0.seq = seq; $0.cols = size.cols; $0.rows = size.rows; $0.full = true
                $0.lines = rows.prefix(size.rows).enumerated().map { y, s in .with { $0.y = y; $0.s = s } }
                if let cursor { $0.cursor = .with { $0.x = cursor.0; $0.y = cursor.1; $0.visible = true; $0.shape = "block" } }
            })
        }

        /// A program that prints a line for each frame of the display: every
        /// row changes each time, in colours.
        private func run() {
            running = Task { [weak self] in
                var n = 0
                let clock = ContinuousClock()
                var next = clock.now
                while !Task.isCancelled, let self {
                    n += 1
                    send((0..<size.rows).map { Self.line(n + $0, size.cols) }, (0, size.rows - 1))
                    next += .microseconds(16_667)
                    try? await clock.sleep(until: next, tolerance: .zero)
                }
            }
        }
        private static func line(_ n: Int, _ cols: Int) -> String {
            var s = "\u{1B}[0;3\(1 + n % 6)m" + String(format: "%06d", n) + "\u{1B}[0m ", used = 7
            for (i, w) in ["compile", "internal/server/view.go", "\u{1B}[0;1mok\u{1B}[0m", "0.412s", "→", "日本", "link", "ld: warning"].enumerated().map({ ($0 + n, $1) }) {
                let plain = w.contains("\u{1B}") ? 2 : w == "日本" ? 4 : w.count
                guard used + plain + 1 < cols else { break }
                s += i % 3 == 0 ? "\u{1B}[0;38;5;\(20 + (n * 7 + i) % 200)m\(w)\u{1B}[0m " : w + " "
                used += plain + 1
            }
            let rest = String(repeating: "0123456789abcdef", count: 16)
            return s + rest.prefix(max(0, cols - used))
        }

        // The texts of the mockups. {b} and the like begin a colour, {} ends it.

        private static func color(_ s: String) -> String {
            var s = s
            for (k, v) in ["{b}": "0;34", "{r}": "0;31", "{g}": "0;32", "{f}": "0;2", "{}": "0"] { s = s.replacing(k, with: "\u{1B}[\(v)m") }
            return s
        }
        private static func plain(_ s: String) -> String { s.replacing(/\{[brgf]?\}/, with: "") }

        /// Lines as a shell has them at this width, the prompt last.
        private static func wrap(_ lines: [String], prompt: String, _ size: (cols: Int, rows: Int)) -> ([String], (Int, Int)?) {
            var out: [String] = []
            for l in lines + [prompt] {
                if plain(l).count <= size.cols { out.append(color(l)); continue }
                // Only plain ones are wrapped: enough for a demo.
                var rest = Substring(plain(l))
                while !rest.isEmpty { out.append(String(rest.prefix(size.cols))); rest = rest.dropFirst(size.cols) }
            }
            let end = plain(prompt).count
            if end > 0, end % size.cols == 0 { out.append("") }
            out = Array(out.suffix(size.rows))
            return (out, (end % size.cols, out.count - 1))
        }

        private static let prompt = "{b}fix/session-expiry{} $ "
        private static let tests = [
            "{b}fix/session-expiry{} $ go test ./...", "ok   orchard/internal/session   0.412s", "ok   orchard/internal/http      1.108s", "ok   orchard/internal/store     0.236s",
            "{r}FAIL{} orchard/internal/mail      0.051s", "{b}fix/session-expiry{} $ go test ./internal/mail", "--- {r}FAIL{}: TestReminderDate (0.00s)",
            "    mail_test.go:58: got \"Dec 28\"", "        want \"Dec 29\"", "{r}FAIL{}", "    see https://pkg.go.dev/time#LoadLocation", "{b}fix/session-expiry{} $ TZ=UTC go test ./internal/...",
            "ok   orchard/internal/session   0.409s", "ok   orchard/internal/mail      0.049s", "{b}fix/session-expiry{} $ git diff --stat",
            " internal/http/login.go         | 18 {g}+++++{}{r}----{}", " internal/session/store.go      | 53 {g}++++++++{}{r}--{}", " internal/session/store_test.go | 69 {g}+++++++++{}{r}-{}", " 5 files changed, +128 -41",
        ]
        private static let kilnPrompt = "{g}kiln{} {b}feature/glaze-presets{} $ "
        private static let kiln = [
            "{g}kiln{} {b}feature/glaze-presets{} $ go run . import presets.json", "read   presets.json", "parsed 12 presets, 2 with warnings", "  {f}celadon-9{}   cone 9 is above the kiln's limit",
            "  {f}shino-old{}   unknown field \"crawl\"", "saved  12 presets", "", "{g}kiln{} {b}feature/glaze-presets{} $ git log --oneline --graph -6", "* {r}9f31c2a{} Import presets from a file",
            "* {r}4b80e17{} Accept presets in the glaze parser", "*   {r}c27d9f0{} Merge fix/slow-startup", "|\\", "| * {r}81aa53e{} Load the catalog on first use", "|/", "* {r}5d0e6b4{} Start 2.3", "",
        ]

        private static func nvim(_ cols: Int, _ rows: Int) -> [String] {
            let code = [
                "{b}package{} session", "", "{b}import{} (", "    \"context\"", "    \"errors\"", "    \"time\"", ")", "", "{f}// ErrExpired is the answer for a session past its time.{}",
                "{b}var{} ErrExpired = errors.New(\"session expired\")", "", "", "", "", "", "", "", "", "", "", "", "", "", "", "", "", "",
                "{b}type{} Store {b}struct{} {", "    db       *DB", "    lifetime time.Duration", "    now      {b}func{}() time.Time", "}", "", "{f}// Get returns the session with this id.{}", "{b}func{} (s *Store) Get(",
                "    ctx context.Context, id string,", ") (*Session, error) {", "    row, err := s.db.Session(ctx, id)", "    {b}if{} err != nil {", "        {b}return{} nil, err", "    }", "    {b}if{} row.Expires.Before(s.now()) {",
                "        {b}return{} nil, ErrExpired", "    }", "    {b}if{} row.Lifetime != s.lifetime {", "        row = s.convert(row)", "        err := s.db.Save(ctx, row)", "        {b}if{} err != nil {",
                "            {b}return{} nil, err", "        }", "    }", "    {b}return{} row, nil", "}",
            ]
            let test = ["{b}func{} TestGet(t *testing.T) {", "    s := newStore(t)", "    s.now = {b}func{}() time.Time { {b}return{} day }", "    s.lifetime = 14 * 24 * time.Hour", "", "    row, err := s.Get(ctx, \"a\")", "    {b}if{} err != nil {", "        t.Fatal(err)", "    }", "}"]
            // The window at the desk is scrolled to the end of the file, with
            // the test beside it.
            let half = cols / 2, first = max(0, code.count - (rows - 2))
            var out = (0..<rows - 1).map { y -> String in
                let n = first + y, left = n < code.count ? String(format: "{f}%2d{} ", n + 1) + code[n] : "{f} ~{}"
                let used = plain(left).count
                guard cols >= 120, y < test.count + 20 else { return color(left) }
                let right = y >= 20 && y - 20 < test.count ? test[y - 20] : ""
                return color(left + String(repeating: " ", count: max(0, half - used)) + "{f}│{} " + right)
            }
            out.append("\u{1B}[0;7m" + "internal/session/store.go".padding(toLength: cols, withPad: " ", startingAt: 0) + "\u{1B}[0m")
            return out
        }

        private static var entered = false
        /// Brings the screen into the state of its mockup.
        static func enter(_ s: TerminalSession, aside: Bool) async {
            guard DemoStage.isAsked, DemoStage.id == "terminal-fit" || aside && DemoStage.id == "ipad-terminal" else { return }
            if entered { return }
            entered = true
            while s.phase != .live { try? await Task.sleep(for: .milliseconds(50)) }
            s.fit(true)
            await s.type { true }
            try? await Task.sleep(for: .milliseconds(900))
            if DemoStage.id == "terminal-fit" { s.model.tapCtrl() }
        }
    }
#endif
