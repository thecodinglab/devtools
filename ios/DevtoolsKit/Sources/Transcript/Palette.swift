#if canImport(UIKit)
import UIKit

/// The colours of docs/mobile/screens.html, light and dark, and what each
/// means. Ink, muted, signal and the four grounds of a diff are devtools' own
/// (nix/tests/expected-config-default). A colour never says something alone:
/// each state has its glyph and its word too.
///
/// With Increase Contrast the quiet lines take the colour of secondary text.
public enum Palette {
    public static let ground = color(0xFFFFFF, 0x000000)
    /// Behind an inset grouped list, and its cells.
    public static let grouped = color(0xF1F2F5, 0x000000)
    public static let cell = color(0xFFFFFF, 0x1B1C20)
    /// A sheet, and a group of rows on it.
    public static let sheet = color(0xFFFFFF, 0x1B1C20)
    public static let sheetCell = color(0xF1F2F5, 0x2A2B31)
    /// Answers, fields and quiet buttons.
    public static let raised = color(0xE9EAEE, 0x30323A)

    /// Text, controls, and the prominent button.
    public static let ink = color(0x111214, 0xE6E7EB)
    public static let muted = color(0x55585F, 0xA6A8B0, 0x3D4047, 0xC4C6CD)
    /// Waits for you, and the button that ends it. Nothing else.
    public static let signal = color(0xB04A00, 0xEC8A3F, 0x8F3C00, 0xF5A565)
    /// Moving now. Never a link or a control.
    public static let line = color(0x2A5FC0, 0x82AAF2, 0x1D4A9C, 0xA5C3F8)
    /// Failed, or destructive.
    public static let fault = color(0xB3261E, 0xFF837B, 0x8E1A14, 0xFFA39D)
    public static let onFill = color(0xFFFFFF, 0x111214)

    /// The line where work went by.
    public static let rail = color(0xC3C6CD, 0x4B4E57, 0x55585F, 0xA6A8B0)
    public static let chevron = color(0xA9ACB4, 0x666973, 0x55585F, 0xA6A8B0)
    public static let hair = UIColor { t in
        let strong: CGFloat = t.accessibilityContrast == .high ? 0.45 : 0
        return t.userInterfaceStyle == .dark
            ? UIColor(red: 230 / 255, green: 231 / 255, blue: 235 / 255, alpha: max(0.17, strong))
            : UIColor(red: 17 / 255, green: 18 / 255, blue: 20 / 255, alpha: max(0.13, strong))
    }

    /// The line where it forks into answers, and into ways on after a failure:
    /// the full colour on the ground, so that it stays opaque where two
    /// branches lie on each other.
    public static let signalBranch = color(0xD49C73, 0x824C23, 0x8F3C00, 0xF5A565)
    public static let faultBranch = color(0xD9928E, 0x80423E, 0x8E1A14, 0xFFA39D)

    public static let added = color(0xE6F4E8, 0x1C2E22)
    public static let removed = color(0xFBE9EB, 0x3A2226)
    public static let addedWords = color(0xC6EBCD, 0x214029)
    public static let removedWords = color(0xF6D2D6, 0x642830)
    /// The switch that is on.
    public static let on = color(0x248A3D, 0x30A14E)
    /// A word that was searched for.
    public static let found = color(0xC3D3F2, 0x2A3F68)

    private static func color(_ light: UInt32, _ dark: UInt32, _ lightStrong: UInt32? = nil, _ darkStrong: UInt32? = nil) -> UIColor {
        UIColor { t in
            let strong = t.accessibilityContrast == .high
            return t.userInterfaceStyle == .dark ? solid(strong ? darkStrong ?? dark : dark) : solid(strong ? lightStrong ?? light : light)
        }
    }

    private static func solid(_ v: UInt32) -> UIColor {
        UIColor(red: CGFloat(v >> 16 & 255) / 255, green: CGFloat(v >> 8 & 255) / 255, blue: CGFloat(v & 255) / 255, alpha: 1)
    }
}
#endif
