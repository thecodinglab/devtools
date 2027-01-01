import SwiftUI
import Transcript
import Wire

/// The lines of a change that are asked about, by their place in the hunk.
struct LineChoice: Hashable {
    var path: String
    var hunk: Int
    var lines: ClosedRange<Int>
    /// Where the card is: below the block that was tapped, wherever the
    /// range is narrowed to.
    var end: Int

    init(path: String, hunk: Int, lines: ClosedRange<Int>) {
        self.path = path
        self.hunk = hunk
        self.lines = lines
        end = lines.upperBound
    }

    /// The changed lines around line `i`, or it alone.
    static func block(_ all: [DiffLine], _ i: Int) -> ClosedRange<Int> {
        guard all[i].op != .context else { return i...i }
        var a = i, b = i
        while a > 0, all[a - 1].op != .context { a -= 1 }
        while b + 1 < all.count, all[b + 1].op != .context { b += 1 }
        return a...b
    }

    mutating func moveStart(_ by: Int) { lines = min(max(lines.lowerBound + by, 0), lines.upperBound)...lines.upperBound }
    mutating func moveEnd(_ by: Int, count: Int) {
        lines = lines.lowerBound...min(max(lines.upperBound + by, lines.lowerBound), max(count - 1, lines.lowerBound))
        end = max(end, lines.upperBound)
    }

    static func number(_ l: DiffLine) -> Int { l.op == .delete ? l.old : l.new }

    /// What the agent gets: the file, the lines, the code, the question.
    func message(_ all: [DiffLine], _ question: String) -> String {
        guard all.indices.contains(lines.upperBound) else { return question }
        let part = all[lines], a = Self.number(part.first!), b = Self.number(part.last!)
        let place = a == b ? "\(path), line \(a)" : "\(path), lines \(a) to \(b)"
        let marked = part.contains { $0.op != .context }
        let code = part.map { (marked ? $0.op.rawValue : "") + $0.text }.joined(separator: "\n")
        // A fence that the code itself cannot close.
        var fence = "```"
        while code.contains(fence) { fence += "`" }
        return "\(place):\n\n\(fence)\(marked ? "diff" : "")\n\(code)\n\(fence)\n\n\(question.trimmingCharacters(in: .whitespacesAndNewlines))"
    }
}

/// Which lines, and what about them.
struct AskCard: View {
    @Binding var choice: LineChoice
    var lines: [DiffLine]
    @Binding var question: String
    /// Who gets it; nil when nobody works here.
    var to: String?
    var dictation: Dictation
    var send: () -> Void

    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            ViewThatFits(in: .horizontal) {
                HStack(spacing: 8) { from; Spacer(minLength: 0); until }
                VStack(alignment: .leading, spacing: 8) { from; until }
            }
            .font(.subheadline)
            TextField("What about it?", text: $question, prompt: Text("What about it?").foregroundStyle(Color.muted), axis: .vertical).lineLimit(1...6)
                .focusedValue(\.mainAction, MainAction(title: "Ask About It", isReady: ready, act: send))
            HStack(spacing: 0) {
                Text(to.map { "To \($0), with the file and the lines" } ?? "No agent works in this worktree").quiet(.footnote)
                Spacer(minLength: 0)
                MicButton(dictation: dictation, text: $question)
                Button(action: send) {
                    Image(systemName: "arrow.up").font(.body.weight(.bold)).foregroundStyle(ready ? Color.cell : .muted).frame(width: 34, height: 34).glyph().background(ready ? Color.ink : .clear, in: .circle)
                        .frame(width: 44, height: 44).contentShape(.rect)
                }
                .buttonStyle(.plain).hoverEffect(.highlight).disabled(!ready).accessibilityLabel("Send")
            }
            .padding(.trailing, -6)
        }
        .padding(.horizontal, 14)
        .padding(.top, 10)
        .padding(.bottom, 4)
        .background(Color.raised, in: .rect(cornerRadius: 18))
        .saysWhy(of: dictation)
    }

    private var ready: Bool { to != nil && !question.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty }

    private func number(_ i: Int) -> String { lines.indices.contains(i) ? String(LineChoice.number(lines[i])) : "" }

    private var from: some View {
        HStack(spacing: 8) {
            Text("From line").foregroundStyle(Color.muted)
            Text(number(choice.lines.lowerBound)).fontWeight(.semibold).monospacedDigit()
            Steps(name: "First line", value: number(choice.lines.lowerBound)) { choice.moveStart($0) }
        }
    }
    private var until: some View {
        HStack(spacing: 8) {
            Text("to").foregroundStyle(Color.muted)
            Text(number(choice.lines.upperBound)).fontWeight(.semibold).monospacedDigit()
            Steps(name: "Last line", value: number(choice.lines.upperBound)) { choice.moveEnd($0, count: lines.count) }
        }
    }

    private struct Steps: View {
        var name, value: String
        var move: (Int) -> Void
        var body: some View {
            HStack(spacing: 0) {
                Button { move(-1) } label: { Image(systemName: "minus").frame(width: 38, height: 36).glyph().contentShape(.rect.inset(by: -4)) }
                Button { move(1) } label: { Image(systemName: "plus").frame(width: 38, height: 36).glyph().contentShape(.rect.inset(by: -4)) }
            }
            .buttonStyle(.plain).hoverEffect(.highlight)
            .fontWeight(.medium)
            .background(Color.cell, in: .capsule)
            .accessibilityElement(children: .ignore)
            .accessibilityLabel(name)
            .accessibilityValue(value)
            .accessibilityAdjustableAction { move($0 == .increment ? 1 : -1) }
        }
    }
}
