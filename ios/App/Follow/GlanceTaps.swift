import Store
import SwiftUI

/// Takes what a tap on a widget or on the Live Activity asks this window for.
struct GlanceTaps: ViewModifier {
    var nav: Navigator

    func body(content: Content) -> some View {
        content.onOpenURL { url in
            if GlanceTarget(url) == .agents {
                // The list, wherever this window was. The lock covers it.
                nav.sheet = nil
                nav.searching = false
                nav.tab = .agents
                nav.paths[.agents] = []
            } else {
                Pushes.shared.open(url)
            }
        }
    }
}

extension AppModel {
    /// The user sent a message to it: its turn is followed on the Lock
    /// Screen. `project` is for one that no list has yet.
    func sent(_ ref: ConversationRef, project: String = "") {
        Pushes.shared.follower.sent(ref, project: project)
    }
}
