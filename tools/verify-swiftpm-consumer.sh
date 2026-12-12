#!/usr/bin/env bash
# Copyright (c) 2026 Neomantra Corp.
# SPDX-License-Identifier: MIT
#
# Verifies external SwiftPM consumption of root Package.swift (and apple/NTAudio/Package.swift):
# 1. Compiles, links, and runs an isolated downstream macOS Swift executable outside the
#    repository that depends on root Package.swift's `NTAudio` product and constructs NTAudioEngine.
# 2. When EXPECTED_REMOTE_CHECKSUM (or a non-empty releaseChecksum in Package.swift) is present,
#    verifies `NTAUDIO_FORCE_REMOTE_XCFRAMEWORK=1 swift package dump-package` emits the expected
#    GitHub Releases URL and SHA-256 checksum on both manifests.

set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
XCFRAMEWORK_DIR="${NTAUDIO_XCFRAMEWORK_PATH:-$ROOT_DIR/dist/NTAudioBridge.xcframework}"

if [[ ! -f "$XCFRAMEWORK_DIR/Info.plist" ]]; then
    echo "error: missing $XCFRAMEWORK_DIR/Info.plist (run 'task build-apple-xcframework' first)" >&2
    exit 1
fi

TMP_DIR="$(mktemp -d "${TMPDIR:-/tmp}/ntaudio-swiftpm-check.XXXXXX")"
cleanup() {
    rm -rf "$TMP_DIR"
}
trap cleanup EXIT

CONSUMER_DIR="$TMP_DIR/DownstreamConsumer"
mkdir -p "$CONSUMER_DIR/Sources/DownstreamConsumer"

cat > "$CONSUMER_DIR/Package.swift" <<EOF
// swift-tools-version: 5.9
import PackageDescription

let package = Package(
    name: "DownstreamConsumer",
    platforms: [.macOS(.v14)],
    dependencies: [
        .package(path: "$ROOT_DIR"),
    ],
    targets: [
        .executableTarget(
            name: "DownstreamConsumer",
            dependencies: [
                .product(name: "NTAudio", package: "ntaudio"),
            ]
        ),
    ]
)
EOF

cat > "$CONSUMER_DIR/Sources/DownstreamConsumer/main.swift" <<'EOF'
import CNTAudio
import NTAudio

let engine = NTAudioEngine(mode: .stereo, preferredSampleRate: 48_000)
var count: UInt32 = 0
var gen: UInt64 = 0
_ = cntaudio_read_emitters(&count, &gen)
print("PASS downstream SwiftPM executable linked NTAudio (running=\(engine.isRunning), emitters=\(count))")
EOF

swift run --package-path "$CONSUMER_DIR" --scratch-path "$TMP_DIR/build"

# Check remote binaryTarget manifest mode when a release checksum is stamped (or expected):
python3 - "$ROOT_DIR" "${EXPECTED_RELEASE_TAG:-}" "${EXPECTED_REMOTE_CHECKSUM:-}" <<'PY'
import json
import os
import re
import subprocess
import sys
from pathlib import Path

root = Path(sys.argv[1])
expected_tag = sys.argv[2]
expected_sum = sys.argv[3]

manifests = [root / "Package.swift", root / "apple" / "NTAudio" / "Package.swift"]
tags = []
sums = []
for mf in manifests:
    txt = mf.read_text(encoding="utf-8")
    m_tag = re.search(r'^let\s+releaseTag\s*=\s*"([^"]*)"', txt, re.M)
    m_sum = re.search(r'^let\s+releaseChecksum\s*=\s*"([^"]*)"', txt, re.M)
    if not m_tag or not m_sum:
        raise SystemExit(f"error: {mf} missing releaseTag / releaseChecksum constants")
    tags.append(m_tag.group(1))
    sums.append(m_sum.group(1))

if tags[0] != tags[1] or sums[0] != sums[1]:
    raise SystemExit(
        f"error: Package.swift and apple/NTAudio/Package.swift out of sync: "
        f"tags={tags}, checksums={sums}"
    )

tag, checksum = tags[0], sums[0]
if expected_tag and tag != expected_tag:
    raise SystemExit(f"error: releaseTag={tag!r}, expected {expected_tag!r}")
if expected_sum and checksum != expected_sum:
    raise SystemExit(f"error: releaseChecksum={checksum!r}, expected {expected_sum!r}")

if checksum:
    if not re.fullmatch(r"[0-9a-f]{64}", checksum):
        raise SystemExit(f"error: releaseChecksum {checksum!r} is not a 64-hex SHA-256 digest")
    want_url = f"https://github.com/NimbleTerminal/ntaudio/releases/download/{tag}/NTAudioBridge.xcframework.zip"
    env = dict(os.environ, NTAUDIO_FORCE_REMOTE_XCFRAMEWORK="1")
    for mf in manifests:
        out = subprocess.check_output(
            ["swift", "package", "--package-path", str(mf.parent), "dump-package"],
            env=env,
            text=True,
        )
        pkg = json.loads(out)
        bt = next((t for t in pkg.get("targets", []) if t.get("name") == "NTAudioBridge"), None)
        if not bt:
            raise SystemExit(f"error: NTAudioBridge missing from {mf}")
        if bt.get("type") != "binary" or bt.get("url") != want_url or bt.get("checksum") != checksum:
            raise SystemExit(
                f"error: remote binaryTarget mismatch in {mf}: got {bt}, want url={want_url!r} checksum={checksum!r}"
            )
    print(f"PASS remote binaryTarget manifest check ({want_url}, sha256={checksum[:12]}...)")
else:
    print("PASS manifest sync check (local development mode; releaseChecksum unset)")
PY
