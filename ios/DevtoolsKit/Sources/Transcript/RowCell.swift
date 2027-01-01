#if canImport(UIKit)
import CoreText
import UIKit

/// A row of the transcript, drawn in one go from its layout.
final class RowCell: UICollectionViewCell, UIGestureRecognizerDelegate {
    static let name = "row"
    let canvas = RowCanvas()
    private var pictures: [UIImageView] = []
    private var loads: [Task<Void, Never>] = []
    private var caret: CALayer?
    private(set) var row: Row?
    private var generation = -1
    var openLink: ((URL) -> Void)?

    override init(frame: CGRect) {
        super.init(frame: frame)
        contentView.clipsToBounds = true
        canvas.frame = contentView.bounds
        canvas.autoresizingMask = [.flexibleWidth, .flexibleHeight]
        contentView.addSubview(canvas)
        let tap = UITapGestureRecognizer(target: self, action: #selector(tapped))
        tap.delegate = self
        addGestureRecognizer(tap)
        isAccessibilityElement = true
        registerForTraitChanges([UITraitUserInterfaceStyle.self, UITraitAccessibilityContrast.self]) { (cell: RowCell, _) in
            cell.canvas.setNeedsDisplay()
            if cell.caret != nil { cell.blink(cell.canvas.layout.caret) }
        }
    }

    required init?(coder: NSCoder) { fatalError("not in a storyboard") }

    override var isHighlighted: Bool {
        didSet { canvas.alpha = isHighlighted && row?.tap != nil ? 0.55 : 1 }
    }

    /// `generation` changes with the width and the size of the text.
    func show(_ row: Row, _ layout: RowLayout, generation: Int, image: ((Int) async throws -> Data)?) {
        guard self.row != row || self.generation != generation else { return }
        self.row = row
        self.generation = generation
        // Below a pointer, what a tap does something with.
        hoverStyle = row.tap != nil || !layout.images.isEmpty || !layout.links.isEmpty ? UIHoverStyle(effect: .highlight, shape: .rect(cornerRadius: 10)) : nil
        canvas.row = row
        canvas.layout = layout
        canvas.setNeedsDisplay()
        blink(layout.caret)
        pictures(layout.images, image)
    }

    private func blink(_ rect: CGRect?) {
        guard let rect else {
            caret?.removeFromSuperlayer()
            caret = nil
            return
        }
        if caret == nil {
            let c = CALayer()
            if !UIAccessibility.isReduceMotionEnabled {
                let a = CABasicAnimation(keyPath: "opacity")
                a.fromValue = 1
                a.toValue = 0.25
                a.duration = 0.55
                a.autoreverses = true
                a.repeatCount = .infinity
                c.add(a, forKey: "blink")
            }
            contentView.layer.addSublayer(c)
            caret = c
        }
        CATransaction.begin()
        CATransaction.setDisableActions(true)
        caret?.frame = rect
        caret?.backgroundColor = Palette.line.resolvedColor(with: traitCollection).cgColor
        CATransaction.commit()
    }

    private func pictures(_ rects: [CGRect], _ image: ((Int) async throws -> Data)?) {
        loads.forEach { $0.cancel() }
        loads = []
        while pictures.count > rects.count { pictures.removeLast().removeFromSuperview() }
        while pictures.count < rects.count {
            let v = UIImageView()
            v.contentMode = .scaleAspectFill
            v.clipsToBounds = true
            v.layer.cornerRadius = 10
            v.backgroundColor = Palette.raised
            contentView.addSubview(v)
            pictures.append(v)
        }
        for (n, r) in rects.enumerated() {
            let v = pictures[n]
            v.frame = r
            v.image = nil
            guard let image else { continue }
            loads.append(Task {
                guard let data = try? await image(n), let full = UIImage(data: data) else { return }
                let small = await full.byPreparingThumbnail(ofSize: CGSize(width: 192, height: 192 * full.size.height / max(full.size.width, 1)))
                if !Task.isCancelled { v.image = small ?? full }
            })
        }
    }

    /// The photo at a point of the cell.
    func photo(at p: CGPoint) -> Int? { canvas.layout.images.firstIndex { $0.contains(p) } }

    // Links take a tap before the row does.

    private func link(at p: CGPoint) -> URL? {
        canvas.layout.links.first { $0.rect.insetBy(dx: -6, dy: -9).contains(p) }?.url
    }

    override func gestureRecognizerShouldBegin(_ g: UIGestureRecognizer) -> Bool {
        guard g.view === self, g is UITapGestureRecognizer else { return super.gestureRecognizerShouldBegin(g) }
        return link(at: g.location(in: self)) != nil
    }

    @objc private func tapped(_ g: UITapGestureRecognizer) {
        if let u = link(at: g.location(in: self)) { openLink?(u) }
    }

    override func prepareForReuse() {
        super.prepareForReuse()
        loads.forEach { $0.cancel() }
        loads = []
        isHighlighted = false
    }
}

final class RowCanvas: UIView {
    var row: Row?
    var layout = RowLayout()

    override init(frame: CGRect) {
        super.init(frame: frame)
        isOpaque = true
        backgroundColor = Palette.ground
        contentMode = .redraw
        isUserInteractionEnabled = false
    }

    required init?(coder: NSCoder) { fatalError("not in a storyboard") }

    override func draw(_ rect: CGRect) {
        guard let row, let c = UIGraphicsGetCurrentContext() else { return }
        Palette.ground.setFill()
        c.fill(bounds)
        shapes(c)
        line(row, c)
        for m in layout.small { m.0.draw(in: c, at: m.1, scale: m.2) }
        if let m = row.mark, let at = layout.markAt { m.draw(in: c, at: at, scale: layout.markScale) }
        if let (at, open) = layout.chevron { chevron(at, open, c) }
        text(c)
    }

    private func shapes(_ c: CGContext) {
        for s in layout.shapes {
            let color = switch s.fill {
            case .raised: Palette.raised
            case .rail: Palette.rail
            case .hair: Palette.hair
            case .added: Palette.added
            case .removed: Palette.removed
            }
            let half = s.stroke / 2
            let p = UIBezierPath(roundedRect: s.rect.insetBy(dx: half, dy: half), cornerRadius: s.radius)
            if s.stroke > 0 {
                color.setStroke()
                p.lineWidth = s.stroke
                p.stroke()
            } else {
                color.setFill()
                p.fill()
            }
        }
    }

    private func line(_ row: Row, _ c: CGContext) {
        let h = bounds.height
        if let b = layout.branch {
            // The branch to an agent, and the line that goes on past it.
            if row.down != .none { row.down.draw(in: c, from: b.y - Gutter.turn, to: h) }
            row.up.draw(in: c, from: 0, to: b.y - Gutter.turn)
            let on = layout.small.first?.0 == .working
            c.setStrokeColor((on ? Palette.line : Palette.rail).cgColor)
            c.setLineWidth(Gutter.width)
            c.setLineDash(phase: 0, lengths: [])
            c.move(to: CGPoint(x: Gutter.x, y: b.y - Gutter.turn))
            c.addArc(tangent1End: CGPoint(x: Gutter.x, y: b.y), tangent2End: CGPoint(x: Gutter.x + Gutter.turn, y: b.y), radius: Gutter.turn)
            c.addLine(to: CGPoint(x: b.x - Gutter.clear, y: b.y))
            c.strokePath()
            return
        }
        guard let m = layout.markAt, row.mark != nil else {
            row.up.draw(in: c, from: 0, to: row.down == .none ? h - 11 : h)
            return
        }
        let clear = Gutter.clear * layout.markScale
        row.up.draw(in: c, from: 0, to: m.y - clear)
        row.down.draw(in: c, from: m.y + clear, to: h)
    }

    private func chevron(_ at: CGPoint, _ open: Bool, _ c: CGContext) {
        c.setStrokeColor(Palette.chevron.cgColor)
        c.setLineWidth(1.6)
        c.setLineCap(.round)
        c.setLineJoin(.round)
        c.setLineDash(phase: 0, lengths: [])
        c.addLines(between: open
            ? [CGPoint(x: at.x - 4, y: at.y - 2), CGPoint(x: at.x, y: at.y + 2.4), CGPoint(x: at.x + 4, y: at.y - 2)]
            : [CGPoint(x: at.x - 2, y: at.y - 4), CGPoint(x: at.x + 2.4, y: at.y), CGPoint(x: at.x - 2, y: at.y + 4)])
        c.strokePath()
    }

    private func text(_ c: CGContext) {
        c.textMatrix = CGAffineTransform(scaleX: 1, y: -1)
        let colors = [Palette.ink, Palette.muted, Palette.fault, Palette.line, Palette.ink].map { $0.resolvedColor(with: traitCollection).cgColor }
        for l in layout.lines {
            for run in CTLineGetGlyphRuns(l.line) as! [CTRun] {
                let a = CTRunGetAttributes(run) as NSDictionary
                let role = a[Typesetter.role] as? Int ?? 0
                let code = a[Typesetter.mark] != nil, struck = a[Typesetter.struck] != nil, link = a[Typesetter.link] != nil
                if code || struck || link {
                    var p = CGPoint.zero, up: CGFloat = 0, down: CGFloat = 0
                    CTRunGetPositions(run, CFRange(location: 0, length: 1), &p)
                    let w = CTRunGetTypographicBounds(run, CFRange(location: 0, length: 0), &up, &down, nil)
                    let x = l.at.x + p.x
                    if code {
                        Palette.raised.setFill()
                        UIBezierPath(roundedRect: CGRect(x: x - 2, y: l.at.y - up - 1, width: w + 4, height: up + down + 2), cornerRadius: 4).fill()
                    }
                    c.setFillColor(colors[role])
                    if struck { c.fill(CGRect(x: x, y: l.at.y - up * 0.32, width: w, height: 1)) }
                    if link { c.fill(CGRect(x: x, y: l.at.y + 2.5, width: w, height: 1)) }
                }
                c.setFillColor(colors[role])
                c.textPosition = l.at
                CTRunDraw(run, c, CFRange(location: 0, length: 0))
            }
        }
    }
}

extension Mark {
    public var color: UIColor {
        switch self {
        case .you, .done: Palette.ink
        case .said, .idle, .unknown: Palette.muted
        case .working: Palette.line
        case .needsYou: Palette.signal
        case .failed: Palette.fault
        case .place: Palette.rail
        }
    }

    func draw(in c: CGContext, at: CGPoint, scale: CGFloat) {
        let s = shape
        c.saveGState()
        c.translateBy(x: at.x - Self.box / 2 * scale, y: at.y - Self.box / 2 * scale)
        c.scaleBy(x: scale, y: scale)
        c.addPath(s.path)
        if s.width > 0 {
            c.setStrokeColor(color.cgColor)
            c.setLineWidth(s.width)
            c.setLineCap(s.dash.isEmpty ? .round : .butt)
            c.setLineJoin(.round)
            c.setLineDash(phase: 0, lengths: s.dash)
            c.strokePath()
        } else {
            c.setFillColor(color.cgColor)
            c.fillPath()
        }
        c.restoreGState()
    }
}

extension Strand {
    public var color: UIColor {
        switch self {
        case .none: .clear
        case .rail, .dashed: Palette.rail
        case .line: Palette.line
        case .signal: Palette.signalBranch
        case .fault: Palette.faultBranch
        }
    }

    func draw(in c: CGContext, from: CGFloat, to: CGFloat) {
        guard self != .none, to > from else { return }
        c.setStrokeColor(color.cgColor)
        c.setLineWidth(Gutter.width)
        c.setLineCap(.butt)
        c.setLineDash(phase: 0, lengths: self == .dashed ? [4, 4] : [])
        c.move(to: CGPoint(x: Gutter.x, y: from))
        c.addLine(to: CGPoint(x: Gutter.x, y: to))
        c.strokePath()
    }
}
#endif
