// swift-tools-version: 5.9
import PackageDescription

let package = Package(
    name: "LetterRoostCore",
    platforms: [.macOS(.v14), .iOS(.v17)],
    targets: [
        .target(name: "LetterRoostCore", path: "Core"),
        .testTarget(name: "LetterRoostCoreTests", dependencies: ["LetterRoostCore"], path: "Tests")
    ]
)
