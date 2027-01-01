import CoreGraphics
import Foundation

/// A size in cells.
public struct TerminalSize: Hashable, Sendable {
    public var cols: Int
    public var rows: Int
    public init(cols: Int, rows: Int) {
        self.cols = cols
        self.rows = rows
    }
}

/// Which part of the lines a view shows, in points: the view is `size`, a
/// cell is `cell` times `zoom`, and `offset` is where the view begins in the
/// lines.
struct Viewport: Equatable, Sendable {
    var cell = CGSize(width: 8, height: 16)
    var zoom: CGFloat = 1
    var offset = CGPoint.zero
    var size = CGSize.zero

    static let maxZoom: CGFloat = 3

    /// The size of all lines at this zoom.
    func content(cols: Int, lines: Int) -> CGSize {
        CGSize(width: CGFloat(cols) * cell.width * zoom, height: CGFloat(lines) * cell.height * zoom)
    }

    /// The smallest zoom: the whole width is seen, or the text at its size
    /// where that is narrower.
    func minZoom(cols: Int) -> CGFloat {
        guard cols > 0, size.width > 0 else { return 1 }
        return min(1, size.width / (CGFloat(cols) * cell.width))
    }

    /// The lines of which at least a sliver is seen, counted from the first.
    func lines(of count: Int) -> Range<Int> {
        let h = cell.height * zoom
        let a = min(max(0, Int((offset.y / h).rounded(.down))), count)
        return a..<max(a, min(count, Int(((offset.y + size.height) / h).rounded(.up))))
    }

    func columns(of count: Int) -> Range<Int> {
        let w = cell.width * zoom
        let a = min(max(0, Int((offset.x / w).rounded(.down))), count)
        return a..<max(a, min(count, Int(((offset.x + size.width) / w).rounded(.up))))
    }

    /// The line and the column under a point of the view, the nearest there
    /// is.
    func place(_ p: CGPoint, cols: Int, lines: Int) -> (line: Int, col: Int) {
        (
            max(0, min(lines - 1, Int(((offset.y + p.y) / (cell.height * zoom)).rounded(.down)))),
            max(0, min(cols - 1, Int(((offset.x + p.x) / (cell.width * zoom)).rounded(.down))))
        )
    }

    /// How many cells there are room for with the text at its size: what
    /// "Fit to this screen" asks for.
    var room: TerminalSize { TerminalSize(cols: max(2, min(1000, Int(size.width / cell.width))), rows: max(2, min(500, Int(size.height / cell.height)))) }

    /// The offset nearest to `p` that shows no emptiness beyond the lines.
    func clamped(_ p: CGPoint, cols: Int, lines: Int) -> CGPoint {
        let c = content(cols: cols, lines: lines)
        return CGPoint(x: max(0, min(p.x, c.width - size.width)), y: max(0, min(p.y, c.height - size.height)))
    }

    /// The offset that brings a cell into view with the least movement.
    func showing(line: Int, col: Int, cols: Int, lines: Int) -> CGPoint {
        let w = cell.width * zoom, h = cell.height * zoom
        // A little of what is before and after it.
        let x = CGFloat(col) * w, y = CGFloat(line) * h, margin = min(4 * w, size.width / 4)
        return clamped(
            CGPoint(x: max(min(offset.x, x - margin), x + w + margin - size.width), y: max(min(offset.y, y), y + h - size.height)), cols: cols, lines: lines)
    }

    /// The part of `rows` lines from `start` on that is seen, each side from
    /// 0 to 1.
    func part(cols: Int, start: Int, rows: Int) -> CGRect {
        guard cols > 0, rows > 0, size.width > 0 else { return .zero }
        let all = content(cols: cols, lines: rows), from = CGFloat(start) * cell.height * zoom
        let x0 = max(0, min(1, offset.x / all.width)), x1 = max(0, min(1, (offset.x + size.width) / all.width))
        let y0 = max(0, min(1, (offset.y - from) / all.height)), y1 = max(0, min(1, (offset.y + size.height - from) / all.height))
        return CGRect(x: x0, y: y0, width: x1 - x0, height: y1 - y0)
    }
}
