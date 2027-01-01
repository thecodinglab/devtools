import CoreGraphics
import Foundation

/// The transcript laid out: what the list shows, in order.
struct Laid: Sendable {
    var rows: [Row] = []
    var layouts: [RowLayout] = []
    /// Where each row begins, and at the end the height of them all.
    var tops: [CGFloat] = [0]
    var width: CGFloat = 0

    var height: CGFloat { tops.last ?? 0 }

    /// The first row that reaches below `y`.
    func row(at y: CGFloat) -> Int {
        var lo = 0, hi = rows.count
        while lo < hi {
            let mid = (lo + hi) / 2
            if tops[mid + 1] <= y { lo = mid + 1 } else { hi = mid }
        }
        return lo
    }
}

/// Makes rows and their layouts away from the main thread. A row that did
/// not change since the last time keeps its layout, so that while an answer
/// streams only its last paragraph is laid out.
actor TranscriptEngine {
    private var maker = RowMaker()
    private var setter = Typesetter(style: Style(), width: 0)
    private var known: [String: (Row, RowLayout)] = [:]

    func lay(_ content: TranscriptContent, toggled: Set<String>, style: Style, width: CGFloat) -> Laid {
        if setter.style != style || setter.width != width {
            setter = Typesetter(style: style, width: width)
            known = [:]
        }
        maker.toggled = toggled
        let rows = maker.rows(content)
        var out = Laid()
        out.width = width
        out.rows = rows
        out.layouts.reserveCapacity(rows.count)
        out.tops.reserveCapacity(rows.count + 1)
        var y: CGFloat = 0, made = 0
        for r in rows {
            let l: RowLayout
            if let k = known[r.id], k.0.laysOutLike(r) {
                l = k.1
            } else {
                l = setter.layout(r)
                known[r.id] = (r, l)
                made += 1
            }
            out.layouts.append(l)
            y += l.height
            out.tops.append(y)
        }
        if known.count > rows.count + 256 {
            let ids = Set(rows.map(\.id))
            known = known.filter { ids.contains($0.key) }
        }
        return out
    }
}

extension Row {
    /// The line and the taps are no part of a layout.
    fileprivate func laysOutLike(_ r: Row) -> Bool {
        part == r.part && first == r.first && last == r.last && (mark == nil) == (r.mark == nil)
    }
}
