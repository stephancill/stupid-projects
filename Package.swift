// swift-tools-version: 6.0

import PackageDescription

let package = Package(
    name: "StupidProjects",
    platforms: [
        .macOS(.v14)
    ],
    targets: [
        .executableTarget(
            name: "StupidProjects",
            // Shared with the Windows app, which embeds the same files.
            resources: [
                .embedInCode("Web/app.html"),
                .embedInCode("Web/login.html"),
            ],
            linkerSettings: [
                .linkedFramework("AppKit"),
            ]
        )
    ]
)
