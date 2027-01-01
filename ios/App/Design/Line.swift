import SwiftUI
import Transcript

/// A mark of the line, as the transcript draws it.
struct MarkView: View {
    var mark: Mark
    var scale: CGFloat = 1
    @ScaledMetric(relativeTo: .body) private var text: CGFloat = 1

    /// The line stays where it is at every size of the text; its marks grow
    /// a little.
    static func grown(_ text: CGFloat) -> CGFloat { min(max(text, 1), 1.3) }

    var body: some View {
        let side = Mark.box * scale * Self.grown(text)
        Canvas { c, size in
            let s = mark.shape
            c.scaleBy(x: size.width / Mark.box, y: size.height / Mark.box)
            let color = GraphicsContext.Shading.color(Color(uiColor: mark.color))
            if s.width > 0 {
                c.stroke(Path(s.path), with: color, style: StrokeStyle(lineWidth: s.width, lineCap: s.dash.isEmpty ? .round : .butt, lineJoin: .round, dash: s.dash))
            } else {
                c.fill(Path(s.path), with: color)
            }
        }
        .frame(width: side, height: side)
        .accessibilityHidden(true)
    }
}

/// Something beside the line: its mark at the first line of its text, and
/// the line above and below it. The base of every list that has the line.
struct LineRow<Content: View>: View {
    var mark: Mark?
    var up: Strand = .none
    var down: Strand = .none
    /// The distance above and below the text.
    var top: CGFloat = 11
    var bottom: CGFloat = 11
    @ViewBuilder var content: Content
    @ScaledMetric(relativeTo: .body) private var line: CGFloat = 22
    @ScaledMetric(relativeTo: .body) private var scale: CGFloat = 1

    var body: some View {
        content
            .frame(maxWidth: Gutter.measure, alignment: .leading)
            .padding(.leading, Gutter.text)
            .padding(.trailing, Gutter.trailing)
            .padding(.top, top)
            .padding(.bottom, bottom)
            .frame(maxWidth: .infinity, minHeight: 44, alignment: .topLeading)
            .background(alignment: .topLeading) {
                let y = top + line / 2, clear = mark == nil ? 0 : Gutter.clear * MarkView.grown(scale)
                GeometryReader { g in
                    StrandView(strand: up, from: 0, to: y - clear)
                    StrandView(strand: down, from: y + clear, to: g.size.height)
                    if let mark { MarkView(mark: mark).position(x: Gutter.x, y: y) }
                }
                .accessibilityHidden(true)
            }
    }
}

struct StrandView: View {
    var strand: Strand
    var from: CGFloat
    var to: CGFloat
    var x: CGFloat = Gutter.x

    var body: some View {
        if strand != .none, to > from {
            Path { p in
                p.move(to: CGPoint(x: x, y: from))
                p.addLine(to: CGPoint(x: x, y: to))
            }
            .stroke(Color(uiColor: strand.color), style: StrokeStyle(lineWidth: Gutter.width, dash: strand == .dashed ? [4, 4] : []))
        }
    }
}

/// Where a branch ends: the leading edge of an answer.
struct BranchEnd: Equatable {
    var frame: Anchor<CGRect>
    var chosen: Bool
}

struct BranchEnds: PreferenceKey {
    static let defaultValue: [BranchEnd] = []
    static func reduce(value: inout [BranchEnd], nextValue: () -> [BranchEnd]) { value += nextValue() }
}

extension View {
    /// The line forks to this view.
    func branchEnd(chosen: Bool = false) -> some View {
        anchorPreference(key: BranchEnds.self, value: .bounds) { [BranchEnd(frame: $0, chosen: chosen)] }
    }
}

/// The signature of the app: the line that stopped at a question goes on into
/// each of the answers. The branch that is chosen is drawn through in the
/// full colour, from the mark to the answer.
struct Branches<Content: View>: View {
    enum Tone { case signal, fault, rail, line, past }
    var tone: Tone = .signal
    /// The line goes on past the last answer, to what follows.
    var onward = false
    var spacing: CGFloat = 8
    @ViewBuilder var content: Content
    @Environment(\.accessibilityReduceMotion) private var still

    var body: some View {
        VStack(alignment: .leading, spacing: spacing) { content }
            .frame(maxWidth: Gutter.measure, alignment: .leading)
            .padding(.leading, Gutter.text)
            .padding(.trailing, Gutter.trailing)
            .frame(maxWidth: .infinity, alignment: .leading)
            .backgroundPreferenceValue(BranchEnds.self) { ends in
                GeometryReader { g in
                    let rects = ends.map { (g[$0.frame], $0.chosen) }
                    BranchShape(ends: rects.map(\.0))
                        .stroke(quiet, style: StrokeStyle(lineWidth: Gutter.width, dash: tone == .past ? [4, 4] : []))
                    if onward {
                        StrandView(strand: .rail, from: (rects.last.map { BranchShape.joint($0.0) } ?? 0), to: g.size.height)
                    }
                    ForEach(Array(rects.enumerated()), id: \.offset) { _, r in
                        BranchShape(ends: [r.0])
                            .trim(from: 0, to: r.1 ? 1 : 0)
                            .stroke(strong, style: StrokeStyle(lineWidth: Gutter.width))
                            .opacity(r.1 ? 1 : 0)
                            .animation(still ? .none : .easeOut(duration: 0.3), value: r.1)
                    }
                }
                .accessibilityHidden(true)
            }
    }

    private var quiet: Color {
        switch tone {
        case .signal: Color(uiColor: Palette.signalBranch)
        case .fault: Color(uiColor: Palette.faultBranch)
        case .line: .moving
        case .rail, .past: .rail
        }
    }
    private var strong: Color { tone == .fault ? .fault : .signal }
}

/// One line down from the top, and out of it a bend to each end.
struct BranchShape: Shape {
    var ends: [CGRect]
    var x: CGFloat = Gutter.x

    /// Where the branch meets an answer: at its first line of text.
    static func joint(_ r: CGRect) -> CGFloat { r.minY + min(r.height / 2, 24) }

    func path(in _: CGRect) -> Path {
        var p = Path()
        for r in ends {
            let y = Self.joint(r)
            p.move(to: CGPoint(x: x, y: 0))
            p.addLine(to: CGPoint(x: x, y: y - Gutter.turn))
            p.addArc(tangent1End: CGPoint(x: x, y: y), tangent2End: CGPoint(x: x + Gutter.turn, y: y), radius: Gutter.turn)
            p.addLine(to: CGPoint(x: r.minX - 3, y: y))
        }
        return p
    }
}

/// An answer, or a way to go on: the end of a branch.
struct AnswerLabel: View {
    enum Box { case none, off, on }
    var title: String
    var detail = ""
    var chosen = false
    var box: Box = .none
    var quiet = false
    var symbol: String?

    var body: some View {
        HStack(spacing: 10) {
            VStack(alignment: .leading, spacing: 1) {
                Text(verbatim: title)
                    .font(.body.weight(chosen ? .semibold : quiet ? .regular : .medium))
                    .foregroundStyle(quiet && !chosen ? Color.muted : .ink)
                if !detail.isEmpty { Text(verbatim: detail).quiet() }
            }
            .frame(maxWidth: .infinity, alignment: .leading)
            switch box {
            case .none:
                if chosen { Image(systemName: "checkmark").font(.body.weight(.semibold)).foregroundStyle(Color.signal) }
            case .off:
                Image(systemName: "square").font(.title2.weight(.light)).foregroundStyle(Color.muted)
            case .on:
                Image(systemName: "checkmark.square.fill").font(.title2).foregroundStyle(Color.onFill, Color.signal)
            }
        }
        .multilineTextAlignment(.leading)
        .padding(.horizontal, 14)
        .padding(.vertical, 12)
        .frame(minHeight: 48)
        .background(quiet ? .clear : Color.raised, in: .rect(cornerRadius: 14))
        .overlay {
            RoundedRectangle(cornerRadius: 14).strokeBorder(chosen ? Color.signal : quiet ? Color.hair : .clear, lineWidth: chosen ? 2 : 1)
        }
        .contentShape(.rect(cornerRadius: 14))
    }
}
