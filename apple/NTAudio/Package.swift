// swift-tools-version: 5.9
// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

import Foundation
import PackageDescription

// Updated before tagging a release via `task prepare-apple-release VERSION=vX.Y.Z`:
let releaseTag = "v0.2.0"
let releaseChecksum = "61e4711896b64fe0702faf818ae645ac544fe58efb740bad70aea292af046717"

let packageRoot = URL(fileURLWithPath: #filePath).deletingLastPathComponent().path
let env = ProcessInfo.processInfo.environment
let overrideXCFrameworkPath = env["NTAUDIO_XCFRAMEWORK_PATH"] ?? ""
let forceRemoteXCFramework = env["NTAUDIO_FORCE_REMOTE_XCFRAMEWORK"] == "1"
let defaultLocalRelativePath = "../../dist/NTAudioBridge.xcframework"
let hasLocalXCFramework = FileManager.default.fileExists(
    atPath: URL(fileURLWithPath: defaultLocalRelativePath, relativeTo: URL(fileURLWithPath: "\(packageRoot)/")).standardizedFileURL.path
)

func relativeToPackageRoot(_ rawPath: String, root: String) -> String {
    guard rawPath.hasPrefix("/") else { return rawPath }
    let rootParts = URL(fileURLWithPath: root).standardizedFileURL.pathComponents
    let destParts = URL(fileURLWithPath: rawPath).standardizedFileURL.pathComponents
    var common = 0
    while common < min(rootParts.count, destParts.count) && rootParts[common] == destParts[common] {
        common += 1
    }
    let ups = Array(repeating: "..", count: rootParts.count - common)
    let downs = Array(destParts.dropFirst(common))
    let rel = (ups + downs).joined(separator: "/")
    return rel.isEmpty ? "." : rel
}

let bridgeTarget: Target
if !overrideXCFrameworkPath.isEmpty && !forceRemoteXCFramework {
    bridgeTarget = .binaryTarget(
        name: "NTAudioBridge",
        path: relativeToPackageRoot(overrideXCFrameworkPath, root: packageRoot)
    )
} else if (hasLocalXCFramework && !forceRemoteXCFramework) || releaseChecksum.isEmpty {
    bridgeTarget = .binaryTarget(
        name: "NTAudioBridge",
        path: defaultLocalRelativePath
    )
} else {
    bridgeTarget = .binaryTarget(
        name: "NTAudioBridge",
        url: "https://github.com/NimbleTerminal/ntaudio/releases/download/\(releaseTag)/NTAudioBridge.xcframework.zip",
        checksum: releaseChecksum
    )
}

let package = Package(
    name: "NTAudio",
    platforms: [
        .macOS(.v14),
        .iOS(.v17),
        .visionOS(.v1),
    ],
    products: [
        .library(
            name: "NTAudio",
            targets: ["NTAudio"]
        ),
    ],
    targets: [
        bridgeTarget,
        .target(
            name: "CNTAudio",
            dependencies: ["NTAudioBridge"],
            path: "Sources/CNTAudio",
            publicHeadersPath: "include"
        ),
        .target(
            name: "NTAudio",
            dependencies: ["CNTAudio", "NTAudioBridge"],
            path: "Sources/NTAudio",
            linkerSettings: [
                .linkedFramework("AVFAudio"),
                .linkedFramework("AVFoundation", .when(platforms: [.macOS])),
                .linkedFramework("CoreFoundation"),
                .linkedFramework("Foundation"),
                .linkedFramework("Security"),
            ]
        ),
        .testTarget(
            name: "NTAudioTests",
            dependencies: ["NTAudio", "CNTAudio", "NTAudioBridge"],
            path: "Tests/NTAudioTests",
            linkerSettings: [
                .linkedFramework("AVFAudio"),
                .linkedFramework("CoreFoundation"),
                .linkedFramework("Security"),
            ]
        ),
    ]
)
