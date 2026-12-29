// swift-tools-version: 5.9
import PackageDescription

let package = Package(
    name: "LandRemoteCore",
    platforms: [.iOS(.v16), .macOS(.v13)],
    products: [.library(name: "LandRemoteCore", targets: ["LandRemoteCore"])],
    targets: [
        .target(name: "LandRemoteCore", path: "Sources/LandRemoteCore"),
        .testTarget(name: "LandRemoteCoreTests", dependencies: ["LandRemoteCore"],
                    path: "Tests/LandRemoteCoreTests")
    ]
)
