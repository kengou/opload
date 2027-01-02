// swift-tools-version: 6.2
import PackageDescription

let package = Package(
    name: "opload",
    platforms: [.macOS(.v26)],
    dependencies: [
        .package(url: "https://github.com/sparkle-project/Sparkle", exact: "2.11.2")
    ],
    targets: [
        .target(name: "OploadKit"),
        .executableTarget(
            name: "OploadApp", dependencies: ["OploadKit", "Sparkle"],
            // Where the Makefile puts Sparkle in the bundle.
            linkerSettings: [.unsafeFlags(["-Xlinker", "-rpath", "-Xlinker", "@executable_path/../Frameworks"])]),
        .testTarget(name: "OploadKitTests", dependencies: ["OploadKit"]),
        .testTarget(name: "OploadAppTests", dependencies: ["OploadApp"]),
    ]
)
