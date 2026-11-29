// swift-tools-version: 6.0

import PackageDescription

// The menu bar app. The web app and project discovery live in the Go server (`server/`), which
// `scripts/build-app.sh` builds into the app bundle.
let package = Package(
    name: "StupidProjects",
    platforms: [
        .macOS(.v14)
    ],
    targets: [
        .executableTarget(
            name: "StupidProjects",
            linkerSettings: [
                .linkedFramework("AppKit"),
            ]
        )
    ]
)
