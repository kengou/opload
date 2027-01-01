// swift-tools-version: 6.2
import PackageDescription

let package = Package(
    name: "opload",
    platforms: [.macOS(.v26)],
    targets: [
        .target(name: "OploadKit"),
        .executableTarget(name: "OploadApp", dependencies: ["OploadKit"]),
        .testTarget(name: "OploadKitTests", dependencies: ["OploadKit"]),
        .testTarget(name: "OploadAppTests", dependencies: ["OploadApp"]),
    ]
)
