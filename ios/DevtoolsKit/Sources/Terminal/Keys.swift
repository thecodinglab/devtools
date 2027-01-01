import Foundation
import Wire

/// The modifiers of `input.key` (internal/proto/keys.go).
public struct KeyModifiers: OptionSet, Hashable, Sendable {
    public let rawValue: Int
    public init(rawValue: Int) { self.rawValue = rawValue }
    public static let shift = KeyModifiers(rawValue: 1), alt = KeyModifiers(rawValue: 2), ctrl = KeyModifiers(rawValue: 4)
    public static let `super` = KeyModifiers(rawValue: 8), hyper = KeyModifiers(rawValue: 16), meta = KeyModifiers(rawValue: 32)
    public static let caps = KeyModifiers(rawValue: 64), num = KeyModifiers(rawValue: 128)
}

/// The keys with a name (internal/proto/keys.go).
public enum NamedKey: String, CaseIterable, Sendable {
    case enter, tab, backspace, escape, space, up, down, left, right, home, end, pageup, pagedown, insert, delete
    case f1, f2, f3, f4, f5, f6, f7, f8, f9, f10, f11, f12

    static let functions = (1...12).map { NamedKey(rawValue: "f\($0)")! }

    /// The key of a usage of the USB keyboard page, which is what UIKey has.
    init?(usage: Int) {
        switch usage {
        case 0x28, 0x58: self = .enter
        case 0x29: self = .escape
        case 0x2A: self = .backspace
        case 0x2B: self = .tab
        case 0x2C: self = .space
        case 0x3A...0x45: self = NamedKey(rawValue: "f\(usage - 0x39)")!
        case 0x49: self = .insert
        case 0x4A: self = .home
        case 0x4B: self = .pageup
        case 0x4C: self = .delete
        case 0x4D: self = .end
        case 0x4E: self = .pagedown
        case 0x4F: self = .right
        case 0x50: self = .left
        case 0x51: self = .down
        case 0x52: self = .up
        default: return nil
        }
    }
}

extension TerminalInput {
    public static func key(_ key: NamedKey, _ modifiers: KeyModifiers = []) -> TerminalInput {
        .key(key.rawValue, modifiers: modifiers.rawValue, text: key == .space && modifiers.subtracting(.shift).isEmpty ? " " : "")
    }

    /// What typing `text` is: a key for one character that has one, a paste
    /// for anything longer, as dictation gives. Nil for nothing.
    static func typed(_ text: String, _ modifiers: KeyModifiers = []) -> TerminalInput? {
        switch text {
        case "": return nil
        case "\n", "\r", "\r\n": return .key(.enter, modifiers)
        case "\t": return .key(.tab, modifiers)
        case " ": return .key(.space, modifiers)
        default: break
        }
        guard text.unicodeScalars.count == 1, let s = text.unicodeScalars.first, s.properties.generalCategory != .control else { return .paste(text) }
        // The key is named without its modifiers: A is shift and a.
        let lower = s.properties.lowercaseMapping
        var name = text, held = modifiers
        if lower != text, lower.unicodeScalars.count == 1 {
            name = lower
            held.insert(.shift)
        }
        // With ctrl or alt a key types no text.
        return .key(name, modifiers: held.rawValue, text: modifiers.isDisjoint(with: [.ctrl, .alt]) ? text : "")
    }

    /// A press on a hardware keyboard, nil for one that the text system
    /// makes a character of, or that is a shortcut of the app.
    /// `characters` is what the key types with its modifiers, `plain` what
    /// it does without them.
    static func pressed(usage: Int, characters: String, plain: String, _ modifiers: KeyModifiers) -> TerminalInput? {
        if modifiers.contains(.super) { return nil }
        let chord = !modifiers.isDisjoint(with: [.ctrl, .alt])
        if let named = NamedKey(usage: usage) {
            return named == .space && !chord ? nil : .key(named, modifiers)
        }
        guard chord, plain.unicodeScalars.count == 1 else { return nil }
        // Some layouts have @, [ or | on the option key: those are typed.
        // Where it gives a letter or sign of no use in a shell it is alt.
        if modifiers.contains(.alt), !modifiers.contains(.ctrl), characters != plain, characters.lowercased() != plain.lowercased(),
            characters.unicodeScalars.count == 1, let c = characters.unicodeScalars.first, c.isASCII, c.value > 0x20, c.value < 0x7f
        {
            return nil
        }
        return typed(plain, modifiers)
    }
}

/// A modifier of the key row: a tap holds it for the next key, a second one
/// until it is tapped again.
public enum HeldKey: Hashable, Sendable {
    case off, next, locked
    mutating func tap() { self = self == .off ? .next : self == .next ? .locked : .off }
    mutating func use() { if self == .next { self = .off } }
}
