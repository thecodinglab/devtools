import Store
import SwiftUI

/// The app. Debug builds started with `-demo` show the contents of the
/// mockups instead of the user's machines (Demo/).
@main
struct DevtoolsApp: App {
    @UIApplicationDelegateAdaptor private var delegate: AppDelegate
    @State private var app: AppModel

    init() {
        #if DEBUG
            if DemoStage.isAsked {
                _app = State(initialValue: DemoStage.model())
                return
            }
        #endif
        _app = State(initialValue: AppModel.live())
    }

    var body: some Scene {
        WindowGroup { WindowRoot().environment(app) }.commands { AppMenus(app: app) }
    }
}
