// swift-tools-version: 6.2
import PackageDescription

// The parts of the app that need no app: everything here builds and is
// tested with `swift test` on a Mac too. ios/README.md says which module
// holds what and what they give each other.
let package = Package(
    name: "DevtoolsKit",
    platforms: [.iOS(.v26), .macOS(.v26)],
    products: [
        .library(name: "Wire", targets: ["Wire"]),
        .library(name: "Link", targets: ["Link"]),
        .library(name: "Store", targets: ["Store"]),
        .library(name: "Transcript", targets: ["Transcript"]),
        .library(name: "Terminal", targets: ["Terminal"]),
    ],
    dependencies: [
        // A 0.x library: pinned to one release, used by Link and its tests alone.
        .package(url: "https://github.com/apple/swift-nio-ssh.git", exact: "0.15.5"),
        // The sockets of Link are Network.framework's, since the plain ones
        // wake neither a VPN on demand nor the cellular modem.
        .package(url: "https://github.com/apple/swift-nio-transport-services.git", from: "1.28.0"),
        .package(url: "https://github.com/apple/swift-nio.git", from: "2.106.1"),
    ],
    targets: [
        // Wire has no dependency, so that the notification extension,
        // which gets 24 MB, can use it.
        .target(name: "Wire"),
        .target(name: "Link", dependencies: [
            "Wire", .product(name: "NIOSSH", package: "swift-nio-ssh"), .product(name: "NIOCore", package: "swift-nio"),
            .product(name: "NIOTransportServices", package: "swift-nio-transport-services"),
        ]),
        .target(name: "Store", dependencies: ["Wire"]),
        .target(name: "Transcript", dependencies: ["Wire"]),
        .target(name: "Terminal", dependencies: ["Wire"]),
        .testTarget(name: "WireTests", dependencies: ["Wire"]),
        // The fixtures are programs for the test machine, not resources.
        .testTarget(name: "LinkTests", dependencies: [
            "Link", "Store", "Terminal", .product(name: "NIOSSH", package: "swift-nio-ssh"), .product(name: "NIOCore", package: "swift-nio"),
            .product(name: "NIOTransportServices", package: "swift-nio-transport-services"),
        ], exclude: ["Fixtures"]),
        .testTarget(name: "StoreTests", dependencies: ["Store"]),
        .testTarget(name: "TranscriptTests", dependencies: ["Transcript"]),
        .testTarget(name: "TerminalTests", dependencies: ["Terminal"]),
    ],
    swiftLanguageModes: [.v6]
)
