import CoreGraphics

/// How a mark is drawn: a path in a box of 22 by 22 points around its
/// centre, filled, or stroked with `width`.
public struct MarkShape {
    public var path: CGPath
    /// 0 fills.
    public var width: CGFloat
    public var dash: [CGFloat] = []
}

extension Mark {
    public static let box: CGFloat = 22

    public var shape: MarkShape {
        let p = CGMutablePath()
        func dot(_ r: CGFloat) { p.addEllipse(in: CGRect(x: 11 - r, y: 11 - r, width: 2 * r, height: 2 * r)) }
        switch self {
        case .you:
            p.addLines(between: [CGPoint(x: 8, y: 4.5), CGPoint(x: 14.5, y: 11), CGPoint(x: 8, y: 17.5)])
            return MarkShape(path: p, width: 2.6)
        case .said:
            dot(4)
        case .working:
            dot(6.5)
        case .place:
            dot(5)
        case .needsYou:
            p.addLines(between: [CGPoint(x: 11, y: 1.5), CGPoint(x: 20.5, y: 11), CGPoint(x: 11, y: 20.5), CGPoint(x: 1.5, y: 11)])
            p.closeSubpath()
        case .done:
            p.addLines(between: [CGPoint(x: 4.5, y: 11.5), CGPoint(x: 8.8, y: 16.2), CGPoint(x: 17.5, y: 6)])
            return MarkShape(path: p, width: 2.4)
        case .failed:
            p.addLines(between: [CGPoint(x: 5.5, y: 5.5), CGPoint(x: 16.5, y: 16.5)])
            p.addLines(between: [CGPoint(x: 16.5, y: 5.5), CGPoint(x: 5.5, y: 16.5)])
            return MarkShape(path: p, width: 2.6)
        case .idle:
            dot(5.7)
            return MarkShape(path: p, width: 2)
        case .unknown:
            dot(5.7)
            return MarkShape(path: p, width: 2, dash: [3, 2.97])
        }
        return MarkShape(path: p, width: 0)
    }

    /// For VoiceOver, before what the row says.
    public var word: String {
        switch self {
        case .you: "You"
        case .said: "Agent"
        case .working: "Working"
        case .needsYou: "Needs you"
        case .done: "Done"
        case .failed: "Failed"
        case .idle: "Idle"
        case .unknown: "Last known"
        case .place: ""
        }
    }
}

/// Where the line and what stands beside it lie, from the leading edge. The
/// same on every screen of the app, whatever the size of the text.
public enum Gutter {
    /// The centre of the marks and of the line.
    public static let x: CGFloat = 28
    /// Where text begins.
    public static let text: CGFloat = 52
    public static let trailing: CGFloat = 16
    public static let width: CGFloat = 2
    /// The line keeps this distance from the centre of a mark.
    public static let clear: CGFloat = 12
    /// The radius where the line turns into a branch.
    public static let turn: CGFloat = 12
    /// A paragraph is never wider than this.
    public static let measure: CGFloat = 700
}
