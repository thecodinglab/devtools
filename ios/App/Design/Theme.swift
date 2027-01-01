import SwiftUI
import Transcript
import UIKit

/// The colours of the design (Transcript/Palette.swift) for SwiftUI.
extension Color {
    static let ground = Color(uiColor: Palette.ground)
    static let grouped = Color(uiColor: Palette.grouped)
    static let cell = Color(uiColor: Palette.cell)
    static let sheet = Color(uiColor: Palette.sheet)
    static let sheetCell = Color(uiColor: Palette.sheetCell)
    static let raised = Color(uiColor: Palette.raised)
    static let ink = Color(uiColor: Palette.ink)
    static let muted = Color(uiColor: Palette.muted)
    static let signal = Color(uiColor: Palette.signal)
    static let moving = Color(uiColor: Palette.line)
    static let fault = Color(uiColor: Palette.fault)
    static let onFill = Color(uiColor: Palette.onFill)
    static let rail = Color(uiColor: Palette.rail)
    static let hair = Color(uiColor: Palette.hair)
    static let chevron = Color(uiColor: Palette.chevron)
    static let switchOn = Color(uiColor: Palette.on)
    static let found = Color(uiColor: Palette.found)
}

/// The one place where the type has a voice: the wide headline that says what
/// matters now. Everything else is a text style of the system.
struct Headline: ViewModifier {
    @ScaledMetric private var size: CGFloat
    init(_ size: CGFloat) { _size = ScaledMetric(wrappedValue: size, relativeTo: .largeTitle) }

    func body(content: Content) -> some View {
        content.font(.system(size: size, weight: .bold).width(.expanded)).foregroundStyle(Color.ink)
    }
}

extension View {
    func headline(_ size: CGFloat = 30) -> some View { modifier(Headline(size)) }
    /// Anything that could be typed into a shell, and nothing else.
    func mono(_ style: Font.TextStyle = .footnote) -> some View { font(.system(style, design: .monospaced)) }
    /// A picture in a button of a fixed size grows with the text as far as it
    /// fits there, as those of the system's bars do.
    func glyph() -> some View { dynamicTypeSize(...DynamicTypeSize.xxLarge) }
    func quiet(_ style: Font.TextStyle = .subheadline) -> some View { font(.system(style)).foregroundStyle(Color.muted) }
    /// The line below the title in the bar. The grey the system gives it is
    /// too faint for a text of this size.
    func subtitle(_ text: String) -> some View {
        toolbar { ToolbarItem(placement: .subtitle) { Text(verbatim: text).font(.caption).foregroundStyle(Color.muted).lineLimit(1).truncationMode(.middle) } }
    }
}

/// A name and its value in a grouped list.
struct Fact: View {
    var name, value: String
    init(_ name: String, _ value: String) { (self.name, self.value) = (name, value) }
    var body: some View { LabeledContent(name) { Text(verbatim: value).foregroundStyle(Color.muted) } }
}

/// A button that lies in the content. What floats is glass, by the system.
struct FillButton: ButtonStyle {
    enum Kind { case ink, signal, quiet, plain }
    var kind: Kind = .quiet
    var small = false
    @Environment(\.isEnabled) private var enabled

    func makeBody(configuration: Configuration) -> some View {
        configuration.label
            .font(small ? .subheadline.weight(.semibold) : .body.weight(.semibold))
            .multilineTextAlignment(.center)
            .padding(.horizontal, small ? 14 : 22)
            .padding(.vertical, small ? 8 : 12)
            .frame(maxWidth: small ? nil : .infinity, minHeight: small ? 36 : 50)
            .foregroundStyle(enabled ? ink : .muted)
            .background(enabled ? fill : .raised, in: .capsule)
            .contentShape(.hoverEffect, .capsule).hoverEffect(.highlight)
            // The small one is 36 points high and is hit on 44.
            .padding(.vertical, small ? 4 : 0)
            .contentShape(.rect)
            .padding(.vertical, small ? -4 : 0)
            .opacity(configuration.isPressed ? 0.6 : 1)
    }

    private var ink: Color {
        switch kind {
        case .ink: .ground
        case .signal: .onFill
        case .quiet, .plain: .ink
        }
    }
    private var fill: Color {
        switch kind {
        case .ink: .ink
        case .signal: .signal
        case .quiet: .raised
        case .plain: .clear
        }
    }
}

extension ButtonStyle where Self == FillButton {
    static var ink: FillButton { FillButton(kind: .ink) }
    static var signal: FillButton { FillButton(kind: .signal) }
    static var quiet: FillButton { FillButton() }
    static var bare: FillButton { FillButton(kind: .plain) }
    static var small: FillButton { FillButton(small: true) }
}

/// Rows and answers: the whole of it gives way a little under the finger, and
/// lights up below the pointer.
struct RowButton: ButtonStyle {
    func makeBody(configuration: Configuration) -> some View {
        configuration.label.contentShape(.rect).contentShape(.hoverEffect, .rect(cornerRadius: 14)).hoverEffect(.highlight)
            .opacity(configuration.isPressed ? 0.6 : 1)
    }
}

extension ButtonStyle where Self == RowButton {
    static var row: RowButton { RowButton() }
}

/// The icons of devtools' own, beside the system's. Drawn for 24 points, they
/// grow with the text around them.
struct Icon: View {
    enum Name: String { case agents, projects, machines, changes, branch }
    var name: Name
    @ScaledMetric(relativeTo: .body) private var side: CGFloat = 24

    init(_ name: Name) { self.name = name }

    var body: some View {
        Image(name.rawValue).resizable().scaledToFit().frame(width: side, height: side)
    }
}

/// How a machine is drawn, by what it says it is.
func machineSymbol(_ os: String, _ name: String) -> String {
    let n = name.lowercased()
    if n.contains("book") || n.contains("laptop") { return "laptopcomputer" }
    return os == "linux" ? "server.rack" : "desktopcomputer"
}

/// The device in the user's hand, as the texts call it.
@MainActor let thisDevice = UIDevice.current.userInterfaceIdiom == .pad ? "iPad" : "iPhone"

/// The accessibility sizes, at which what stands beside goes below.
extension DynamicTypeSize {
    var stacks: Bool { isAccessibilitySize }
}

/// A command to type at the machine. It can be copied.
struct CommandBox: View {
    var text: String
    var copies = true
    @State private var copied = false

    var body: some View {
        HStack(alignment: .firstTextBaseline) {
            Text(verbatim: text).mono().frame(maxWidth: .infinity, alignment: .leading).textSelection(.enabled)
        }
        .padding(.horizontal, 11)
        .padding(.vertical, 9)
        .overlay(RoundedRectangle(cornerRadius: 10).strokeBorder(Color.rail, lineWidth: 1))
        .contextMenu { if copies { Button("Copy", systemImage: "doc.on.doc") { UIPasteboard.general.string = text } } }
    }
}
