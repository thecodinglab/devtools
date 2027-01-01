import SwiftUI
import WidgetKit

/// What is seen without opening the app (docs/mobile/screens.html, "At a
/// glance"): the Live Activity of one conversation, and the widgets.
@main
struct ActivityBundle: WidgetBundle {
    var body: some Widget {
        FollowActivity()
        WaitsWidget()
    }
}
