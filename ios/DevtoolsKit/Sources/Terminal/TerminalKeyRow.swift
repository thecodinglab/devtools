import SwiftUI
#if canImport(UIKit)
    import UIKit
#endif

/// The keys a phone's keyboard has not, for above it. ctrl and alt are held
/// for the next key, and stay after a second tap.
public struct TerminalKeyRow: View {
    @Bindable private var model: TerminalModel
    public init(model: TerminalModel) { self.model = model }

    public var body: some View {
        HStack(spacing: 4) {
            key("esc", "Escape", .escape)
            key("tab", "Tab", .tab)
            held("ctrl", "Control", model.ctrl) { model.tapCtrl() }
            held("alt", "Alt", model.alt) { model.tapAlt() }
            arrow("arrow.left", "Left", .left)
            arrow("arrow.down", "Down", .down)
            arrow("arrow.up", "Up", .up)
            arrow("arrow.right", "Right", .right)
            Menu {
                Button("Hide Keyboard", systemImage: "keyboard.chevron.compact.down") { model.isTyping = false }
                #if canImport(UIKit)
                    Button("Paste", systemImage: "doc.on.clipboard") { if let s = UIPasteboard.general.string { model.paste(s) } }
                #endif
                Section {
                    more("Shift Tab", .tab, .shift)
                    more("Shift Enter", .enter, .shift)
                    more("Page Up", .pageup)
                    more("Page Down", .pagedown)
                    more("Home", .home)
                    more("End", .end)
                    more("Forward Delete", .delete)
                }
                Menu("F1 to F12") { ForEach(NamedKey.functions, id: \.self) { more($0.rawValue.uppercased(), $0) } }
            } label: { Image(systemName: "ellipsis").modifier(KeyFace()) }
                .accessibilityLabel("More Keys")
        }
        .buttonStyle(.plain)
        .font(.system(size: 16, weight: .medium))
        .padding(.horizontal, 4)
        .padding(.vertical, 2)
        .frame(height: 48)
        .glassEffect(.regular.interactive(), in: .capsule)
        // The letters of a key have no more room in larger type.
        .dynamicTypeSize(...DynamicTypeSize.large)
    }

    private func key(_ text: String, _ name: String, _ key: NamedKey) -> some View {
        Button { model.press(key) } label: { Text(text).modifier(KeyFace()) }.accessibilityLabel(name)
    }

    private func more(_ name: String, _ key: NamedKey, _ shift: KeyModifiers = []) -> some View { Button(name) { model.press(key, shift) } }

    private func arrow(_ symbol: String, _ name: String, _ key: NamedKey) -> some View {
        Button { model.press(key) } label: { Image(systemName: symbol).modifier(KeyFace()) }
            .buttonRepeatBehavior(.enabled)
            .accessibilityLabel(name)
    }

    private func held(_ text: String, _ name: String, _ state: HeldKey, _ tap: @escaping () -> Void) -> some View {
        Button(action: tap) {
            Text(text).underline(state == .locked).modifier(KeyFace(isOn: state != .off))
        }
        .accessibilityLabel(name)
        .accessibilityValue(state == .off ? "Off" : state == .next ? "For the next key" : "On")
        .accessibilityAddTraits(state == .off ? [] : .isSelected)
    }
}

private struct KeyFace: ViewModifier {
    @Environment(\.colorScheme) private var scheme
    var isOn = false
    // The styles of the system let the glass through, and a key that is held
    // would be hard to tell.
    private var ink: Color { scheme == .dark ? .white : .black }
    func body(content: Content) -> some View {
        content
            .lineLimit(1)
            .minimumScaleFactor(0.7)
            .frame(maxWidth: .infinity, maxHeight: .infinity)
            .foregroundStyle(isOn ? scheme == .dark ? .black : .white : ink)
            .background(isOn ? ink : .clear, in: .capsule)
            .contentShape(.capsule)
    }
}

/// The whole pane in small, with a frame around the part that is seen. It
/// has the shape of the pane; the screen around gives it a width.
public struct TerminalMap: View {
    private let model: TerminalModel
    public init(model: TerminalModel) { self.model = model }

    public var body: some View {
        let _ = model.revision
        let size = model.size ?? TerminalSize(cols: 80, rows: 24), part = model.part, bars = TerminalMap.bars(model.screen)
        Canvas { c, r in
            let w = r.width / CGFloat(size.cols), h = r.height / CGFloat(size.rows)
            var text = Path()
            for b in bars { text.addRect(CGRect(x: CGFloat(b.cols.lowerBound) * w, y: (CGFloat(b.row) + 0.25) * h, width: CGFloat(b.cols.count) * w, height: max(0.5, h * 0.5))) }
            c.fill(text, with: .style(.tertiary))
            guard part.height > 0, part.width > 0 else { return }
            let seen = CGRect(x: part.minX * r.width, y: part.minY * r.height, width: part.width * r.width, height: part.height * r.height)
            c.stroke(Path(roundedRect: seen.insetBy(dx: 1, dy: 1), cornerRadius: min(5, seen.height / 3)), with: .style(.primary), lineWidth: 2)
        }
        // A cell is about twice as high as it is wide.
        .aspectRatio(CGFloat(size.cols) / (CGFloat(size.rows) * 2.2), contentMode: .fit)
        .background(.quaternary.opacity(0.4), in: .rect(cornerRadius: 8))
        .clipShape(.rect(cornerRadius: 8))
        .accessibilityElement()
        .accessibilityLabel("The part of the terminal you see")
        .accessibilityValue("\(Int((part.width * 100).rounded())) percent of its width, \(Int((part.height * 100).rounded())) percent of its height")
    }

    struct Bar: Equatable {
        var row: Int
        var cols: Range<Int>
    }

    /// Where there is text: runs with at most one blank in them.
    nonisolated static func bars(_ screen: Screen) -> [Bar] {
        var out: [Bar] = []
        for (row, cells) in screen.lines.enumerated() {
            var from: Int?, last = 0
            for (i, c) in cells.enumerated() where c.text != " " {
                if let f = from, i - last > 2 {
                    out.append(Bar(row: row, cols: f..<last + 1))
                    from = i
                } else if from == nil {
                    from = i
                }
                last = i
            }
            if let f = from { out.append(Bar(row: row, cols: f..<last + 1)) }
        }
        return out
    }
}
