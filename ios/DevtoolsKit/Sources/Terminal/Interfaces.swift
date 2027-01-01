import Foundation
import Wire

/// What the terminal view asks of the screen around it. `TerminalSession`
/// gives them for a pane that is watched; who has frames of its own passes
/// the input to `PaneWatch.send`, after Face ID for the first one
/// (docs/mobile-plan.md, section 3).
public struct TerminalActions {
    public var send: @MainActor (TerminalInput) -> Void
    /// A tap where there is neither a link nor a selection.
    public var tap: @MainActor () -> Void
    public init(tap: @escaping @MainActor () -> Void = {}, send: @escaping @MainActor (TerminalInput) -> Void) {
        self.send = send
        self.tap = tap
    }
}
