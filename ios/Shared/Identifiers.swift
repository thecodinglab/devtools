import Foundation

/// The names the build gave this target, from its Info.plist (project.yml).
enum Identifiers {
    /// The app group: what the app and its extensions share in files.
    static let appGroup = name("DevtoolsAppGroup")
    /// The keychain group of the push key and the machines' signing keys. The
    /// ssh key is not in it.
    static let keychainGroup = name("DevtoolsKeychainGroup")
    /// The app's own keychain group, its application identifier, which every
    /// app has and no extension shares: that of the ssh key. The shared one
    /// is it and ".shared" (Config/Base.xcconfig).
    static let privateKeychainGroup = keychainGroup.hasSuffix(".shared") ? String(keychainGroup.dropLast(7)) : ""

    private static func name(_ key: String) -> String {
        Bundle.main.object(forInfoDictionaryKey: key) as? String ?? ""
    }
}
