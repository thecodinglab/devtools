import CoreGraphics
import Foundation

/// The colours of a pane as this phone shows it: those a program leaves to
/// the terminal. The server draws the desktop's exact ones as they are.
public struct TerminalPalette: Hashable, Sendable {
    public struct RGB: Hashable, Sendable {
        public var r: UInt8, g: UInt8, b: UInt8
        public init(_ hex: UInt32) {
            r = UInt8(hex >> 16 & 0xff)
            g = UInt8(hex >> 8 & 0xff)
            b = UInt8(hex & 0xff)
        }
        init(_ r: UInt8, _ g: UInt8, _ b: UInt8) { (self.r, self.g, self.b) = (r, g, b) }

        var cgColor: CGColor { CGColor(srgbRed: CGFloat(r) / 255, green: CGFloat(g) / 255, blue: CGFloat(b) / 255, alpha: 1) }

        func mixed(_ part: Double, with o: RGB) -> RGB {
            func mix(_ a: UInt8, _ b: UInt8) -> UInt8 { UInt8((Double(a) * (1 - part) + Double(b) * part).rounded()) }
            return RGB(mix(r, o.r), mix(g, o.g), mix(b, o.b))
        }

        private var luminance: Double {
            func linear(_ v: UInt8) -> Double {
                let c = Double(v) / 255
                return c <= 0.04045 ? c / 12.92 : pow((c + 0.055) / 1.055, 2.4)
            }
            return 0.2126 * linear(r) + 0.7152 * linear(g) + 0.0722 * linear(b)
        }

        /// The contrast of WCAG, 1 to 21.
        func contrast(_ o: RGB) -> Double {
            let (a, b) = (luminance, o.luminance)
            return (max(a, b) + 0.05) / (min(a, b) + 0.05)
        }
    }

    public var foreground: RGB
    public var background: RGB
    public var cursor: RGB
    public var selection: RGB
    /// Black, red, green, yellow, blue, magenta, cyan, white, and the eight
    /// bright ones.
    public var sixteen: [RGB]

    public init(foreground: RGB, background: RGB, cursor: RGB, selection: RGB, sixteen: [RGB]) {
        self.foreground = foreground
        self.background = background
        self.cursor = cursor
        self.selection = selection
        self.sixteen = sixteen
    }

    /// The two whites are for text on a coloured background; on the plain one
    /// `colors` makes them dark enough.
    public static let light = TerminalPalette(
        foreground: RGB(0x1c1c1e), background: RGB(0xffffff), cursor: RGB(0x1c1c1e), selection: RGB(0xb9d5fb),
        sixteen: [
            0x1c1c1e, 0xb3261e, 0x1e7a34, 0x8a6100, 0x2458c5, 0x8b3fa8, 0x0f7285, 0xd1d1d6,
            0x636366, 0xd13b32, 0x2a9145, 0xa87600, 0x3d73e6, 0xa655c4, 0x178ca3, 0xffffff,
        ].map { RGB($0) })
    public static let dark = TerminalPalette(
        foreground: RGB(0xebebf0), background: RGB(0x000000), cursor: RGB(0xebebf0), selection: RGB(0x2f4f7d),
        sixteen: [
            0x48484a, 0xff7a70, 0x7fd08f, 0xe5c06b, 0x86aeff, 0xd79bee, 0x77cfe0, 0xd1d1d6,
            0x8e8e93, 0xff9d95, 0xa1e2ad, 0xf2d691, 0xa9c5ff, 0xe6bbf6, 0x9fe2ee, 0xffffff,
        ].map { RGB($0) })

    /// The colour a cell names; `standard` is what its own colour is.
    func rgb(_ c: TerminalColor, standard: RGB) -> RGB {
        switch c {
        case .standard: return standard
        case .rgb(let r, let g, let b): return RGB(r, g, b)
        case .palette(let n): return sixteen.indices.contains(Int(n)) ? sixteen[Int(n)] : standard
        case .indexed(let n) where n < 16: return rgb(.palette(n), standard: standard)
        case .indexed(let n) where n < 232:
            // A cube of six steps for each colour.
            func step(_ v: UInt8) -> UInt8 { v == 0 ? 0 : 55 + 40 * v }
            let i = n - 16
            return RGB(step(i / 36), step(i / 6 % 6), step(i % 6))
        case .indexed(let n):
            let v = 8 + 10 * (n - 232)
            return RGB(v, v, v)
        }
    }

    /// `text` as it is drawn on `back`: seen, whatever a program chose.
    /// Text in the colour of its background, or nearly, can be selected and
    /// copied like any other, and a command could hide in it. It is shown
    /// rather than left out of the copy: which colours are the same depends
    /// on the appearance of this phone, and the desk shows some of it. What
    /// is faint on purpose is above the limit and stays.
    static func seen(_ text: RGB, on back: RGB) -> RGB {
        guard text.contrast(back) < 1.5 else { return text }
        let far = RGB(back.contrast(RGB(0)) > back.contrast(RGB(0xffffff)) ? 0 : 0xffffff)
        var part = 0.25
        while part < 1, text.mixed(part, with: far).contrast(back) < 2.5 { part += 0.25 }
        return text.mixed(part, with: far)
    }

    /// The colours a cell is drawn in.
    func colors(_ s: CellStyle) -> (text: RGB, back: RGB) {
        var text = rgb(s.foreground, standard: foreground), back = rgb(s.background, standard: background)
        let reverse = s.attributes.contains(.reverse)
        // A program at a dark desk writes in light colours. On a light phone
        // they would not be seen where it left the background alone.
        if s.background == .standard, s.foreground != .standard, !reverse {
            var part = 0.25
            while text.contrast(back) < 2.5, part <= 1 {
                text = text.mixed(part, with: foreground)
                part += 0.25
            }
        }
        if reverse { swap(&text, &back) }
        if s.attributes.contains(.faint) { text = text.mixed(0.45, with: back) }
        return (text, back)
    }
}
