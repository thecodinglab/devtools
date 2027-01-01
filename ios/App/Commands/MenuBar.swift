import UIKit

/// The part of the menu bar that is UIKit's.
@MainActor
enum MenuBar {
    /// Finding within a text makes way for finding in the app, with the same
    /// key. SwiftUI cannot do that: UIKit has put its own Find there before,
    /// and leaves out a whole menu of which one shortcut is taken already.
    static func arrange(_ b: any UIMenuBuilder) {
        guard b.system == .main else { return }
        b.remove(menu: .find)
        let find = UIKeyCommand(title: "Find", image: UIImage(systemName: "magnifyingglass"), action: #selector(AppDelegate.findInApp), input: "f", modifierFlags: .command)
        b.insertChild(UIMenu(options: .displayInline, children: [find]), atEndOfMenu: .edit)
    }
}

extension AppDelegate {
    @objc func findInApp() { Windows.shared.find() }
    override func canPerformAction(_ action: Selector, withSender sender: Any?) -> Bool {
        action == #selector(findInApp) ? Windows.shared.canFind : super.canPerformAction(action, withSender: sender)
    }
}
