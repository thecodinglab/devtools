import CoreGraphics

/// Draws the characters that programs build frames, bars and pictures from:
/// lines, blocks and the corners of a prompt. A font's own do not meet from
/// row to row, since the rows here are higher than its letters.
enum Boxes {
    static func draws(_ s: UnicodeScalar) -> Bool { (0x2500...0x259F).contains(s.value) || (0xE0B0...0xE0B3).contains(s.value) }

    /// What only pictures are made of, which hides no words: the above, the
    /// dots of braille and the smaller blocks.
    static func isPicture(_ s: UnicodeScalar) -> Bool { draws(s) || (0x2800...0x28FF).contains(s.value) || (0x1FB00...0x1FBAF).contains(s.value) }

    /// The arms of U+2500 to U+257F: left, up, right, down; 1 is light, 2
    /// heavy, 3 double. Arcs and diagonals have none.
    private static let arms: [[UInt8]] = """
        1010 2020 0101 0202 1010 2020 0101 0202 1010 2020 0101 0202 0011 0021 0012 0022 1001 2001 1002 2002 0110 0120 0210 0220 1100 2100 1200 2200 \
        0111 0121 0211 0112 0212 0221 0122 0222 1101 2101 1201 1102 1202 2201 2102 2202 1011 2011 1021 2021 1012 2012 1022 2022 1110 2110 1120 2120 \
        1210 2210 1220 2220 1111 2111 1121 2121 1211 1112 1212 2211 1221 2112 1122 2221 2122 2212 1222 2222 1010 2020 0101 0202 3030 0303 0031 0013 \
        0033 3001 1003 3003 0130 0310 0330 3100 1300 3300 0131 0313 0333 3101 1303 3303 3031 1013 3033 3130 1310 3330 3131 1313 3333 0000 0000 0000 \
        0000 0000 0000 0000 1000 0100 0010 0001 2000 0200 0020 0002 1020 0102 2010 0201
        """.split(separator: " ").map { $0.utf8.map { $0 - 0x30 } }

    /// Fills the character into `r`, y going down, in the fill colour of the
    /// context. `pixel` is one of the display.
    static func draw(_ s: UnicodeScalar, _ r: CGRect, pixel: CGFloat, _ c: CGContext) {
        switch s.value {
        case 0x2580...0x259F: block(s.value, r, c)
        case 0x256D...0x2570: arc(s.value, r, pixel, c)
        case 0x2571...0x2573: diagonal(s.value, r, pixel, c)
        case 0xE0B0...0xE0B3: point(s.value, r, pixel, c)
        case 0x2504...0x250B: dashes(s.value, s.value < 0x2508 ? 3 : 4, r, pixel, c)
        case 0x254C...0x254F: dashes(s.value, 2, r, pixel, c)
        default: lines(arms[Int(s.value - 0x2500)], r, pixel, c)
        }
    }

    private static func light(_ r: CGRect, _ pixel: CGFloat) -> CGFloat { max(pixel, (r.width * 0.13 / pixel).rounded() * pixel) }

    /// Where a line `w` wide begins that has its middle at `m`, on a pixel.
    private static func edge(_ m: CGFloat, _ w: CGFloat, _ pixel: CGFloat) -> CGFloat { ((m - w / 2) / pixel).rounded() * pixel }

    private static func lines(_ a: [UInt8], _ r: CGRect, _ pixel: CGFloat, _ c: CGContext) {
        let t = light(r, pixel)
        // The distance of the two lines of a double one from the middle.
        let gap = max(t * 1.5, pixel)
        // How far past the middle the lines reach, so that a corner is full.
        let widest = CGFloat(a.contains(2) ? 2 : 1) * t
        for (i, kind) in a.enumerated() where kind != 0 {
            let before = a[(i + 3) % 4], after = a[(i + 1) % 4], opposite = a[(i + 2) % 4]
            func arm(at side: CGFloat, from end: CGFloat, _ w: CGFloat) {
                // Along the arm: from its edge to `end` past the middle.
                switch i {
                case 0: c.fill(rect(r.minX, edge(r.midY + side, w, pixel), edge(r.midX + end, 0, pixel), nil, w))
                case 1: c.fill(rect(edge(r.midX + side, w, pixel), r.minY, nil, edge(r.midY + end, 0, pixel), w))
                case 2: c.fill(rect(edge(r.midX - end, 0, pixel), edge(r.midY + side, w, pixel), r.maxX, nil, w))
                default: c.fill(rect(edge(r.midX + side, w, pixel), edge(r.midY - end, 0, pixel), nil, r.maxY, w))
                }
            }
            if kind == 3 {
                for side in [-gap, gap] {
                    // The arm on this side, and the one on the other. For the
                    // arms left and right the upper side is up.
                    let up = i % 2 == 0 ? a[1] : a[0], down = i % 2 == 0 ? a[3] : a[2]
                    let near = side < 0 ? up : down, far = side < 0 ? down : up
                    let end: CGFloat = near == 3 ? -gap + t / 2 : far == 3 && opposite == 0 ? gap + t / 2 : near != 0 || far != 0 ? t / 2 : 0
                    arm(at: side, from: end, t)
                }
            } else {
                let end: CGFloat =
                    before == 3 || after == 3
                    ? opposite != 0 ? 0 : before == 3 && after == 3 ? -gap : gap + t / 2
                    : before != 0 || after != 0 ? widest / 2 : 0
                arm(at: 0, from: end, kind == 2 ? 2 * t : t)
            }
        }
    }

    /// A rectangle between two corners, `w` wide where one has no other end.
    private static func rect(_ x: CGFloat, _ y: CGFloat, _ x1: CGFloat?, _ y1: CGFloat?, _ w: CGFloat) -> CGRect {
        CGRect(x: x, y: y, width: x1.map { max(0, $0 - x) } ?? w, height: y1.map { max(0, $0 - y) } ?? w)
    }

    private static func dashes(_ v: UInt32, _ n: Int, _ r: CGRect, _ pixel: CGFloat, _ c: CGContext) {
        let t = light(r, pixel) * (v % 2 == 1 ? 2 : 1), down = v & 2 != 0
        let length = (down ? r.height : r.width) / CGFloat(n)
        for i in 0..<n {
            let a = CGFloat(i) * length + length * 0.2
            c.fill(
                down
                    ? CGRect(x: edge(r.midX, t, pixel), y: r.minY + a, width: t, height: length * 0.6)
                    : CGRect(x: r.minX + a, y: edge(r.midY, t, pixel), width: length * 0.6, height: t))
        }
    }

    private static func stroke(_ c: CGContext, _ w: CGFloat, _ path: (CGContext) -> Void) {
        c.beginPath()
        path(c)
        c.setLineWidth(w)
        c.replacePathWithStrokedPath()
        c.fillPath()
    }

    private static func arc(_ v: UInt32, _ r: CGRect, _ pixel: CGFloat, _ c: CGContext) {
        let t = light(r, pixel), x = edge(r.midX, t, pixel) + t / 2, y = edge(r.midY, t, pixel) + t / 2
        // ╭ ╮ ╯ ╰
        let right = v == 0x256D || v == 0x2570, down = v == 0x256D || v == 0x256E
        let sx = right ? r.maxX : r.minX, sy = down ? r.maxY : r.minY
        stroke(c, t) {
            $0.move(to: CGPoint(x: sx, y: y))
            $0.addArc(tangent1End: CGPoint(x: x, y: y), tangent2End: CGPoint(x: x, y: sy), radius: min(r.width, r.height) / 2)
            $0.addLine(to: CGPoint(x: x, y: sy))
        }
    }

    private static func diagonal(_ v: UInt32, _ r: CGRect, _ pixel: CGFloat, _ c: CGContext) {
        c.saveGState()
        c.clip(to: r)
        if v != 0x2572 { stroke(c, light(r, pixel)) { $0.move(to: CGPoint(x: r.minX, y: r.maxY)); $0.addLine(to: CGPoint(x: r.maxX, y: r.minY)) } }
        if v != 0x2571 { stroke(c, light(r, pixel)) { $0.move(to: CGPoint(x: r.minX, y: r.minY)); $0.addLine(to: CGPoint(x: r.maxX, y: r.maxY)) } }
        c.restoreGState()
    }

    /// The points of a prompt: solid or a line, to the right or to the left.
    private static func point(_ v: UInt32, _ r: CGRect, _ pixel: CGFloat, _ c: CGContext) {
        let right = v < 0xE0B2, from = right ? r.minX : r.maxX, to = right ? r.maxX : r.minX
        func path(_ c: CGContext) {
            c.move(to: CGPoint(x: from, y: r.minY))
            c.addLine(to: CGPoint(x: to, y: r.midY))
            c.addLine(to: CGPoint(x: from, y: r.maxY))
        }
        if v % 2 == 0 {
            c.beginPath()
            path(c)
            c.closePath()
            c.fillPath()
        } else {
            stroke(c, light(r, pixel), path)
        }
    }

    private static func block(_ v: UInt32, _ r: CGRect, _ c: CGContext) {
        func part(_ x: CGFloat, _ y: CGFloat, _ w: CGFloat, _ h: CGFloat) {
            c.fill(CGRect(x: r.minX + x * r.width, y: r.minY + y * r.height, width: w * r.width, height: h * r.height))
        }
        switch v {
        case 0x2580: part(0, 0, 1, 0.5)
        case 0x2581...0x2588:
            let h = CGFloat(v - 0x2580) / 8
            part(0, 1 - h, 1, h)
        case 0x2589...0x258F: part(0, 0, CGFloat(0x2590 - v) / 8, 1)
        case 0x2590: part(0.5, 0, 0.5, 1)
        case 0x2591...0x2593:
            c.saveGState()
            c.setAlpha(CGFloat(v - 0x2590) / 4)
            part(0, 0, 1, 1)
            c.restoreGState()
        case 0x2594: part(0, 0, 1, 0.125)
        case 0x2595: part(0.875, 0, 0.125, 1)
        default:
            // The quarters: upper left 1, upper right 2, lower left 4,
            // lower right 8.
            let q = [4, 8, 1, 13, 9, 7, 11, 2, 6, 14][Int(v - 0x2596)]
            for i in 0..<4 where q & 1 << i != 0 { part(i % 2 == 0 ? 0 : 0.5, i < 2 ? 0 : 0.5, 0.5, 0.5) }
        }
    }
}
