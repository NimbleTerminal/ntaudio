#!/usr/bin/env bash
# Copyright (c) 2026 Neomantra Corp.
# SPDX-License-Identifier: MIT
#
# Packages dist/NTAudioBridge.xcframework into dist/NTAudioBridge.xcframework.zip,
# verifies all 5 platform slices (macOS, iOS device + simulator, visionOS device + simulator),
# computes the SwiftPM SHA-256 checksum, and (unless --package-only is passed) stamps
# releaseTag + releaseChecksum into Package.swift and apple/NTAudio/Package.swift.
#
# Usage:
#   ./tools/prepare-apple-release.sh --package-only
#   ./tools/prepare-apple-release.sh v0.1.0

set -euo pipefail

if [[ $# -ne 1 ]]; then
    echo "usage: $0 <vMAJOR.MINOR.PATCH | --package-only>" >&2
    exit 1
fi

ARG="$1"
PACKAGE_ONLY=0
VERSION=""
if [[ "$ARG" == "--package-only" ]]; then
    PACKAGE_ONLY=1
else
    if [[ ! "$ARG" =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]]; then
        echo "error: version '$ARG' must match vMAJOR.MINOR.PATCH (e.g. v0.1.0)" >&2
        exit 1
    fi
    VERSION="$ARG"
fi

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
XCF_DIR="$ROOT_DIR/dist/NTAudioBridge.xcframework"
ZIP_PATH="$ROOT_DIR/dist/NTAudioBridge.xcframework.zip"

if [[ ! -f "$XCF_DIR/Info.plist" ]]; then
    echo "error: missing $XCF_DIR/Info.plist (run 'task build-apple-xcframework' first)" >&2
    exit 1
fi

# 1. Verify all 5 Apple platform slices exist in Info.plist and on disk:
python3 - "$XCF_DIR" <<'PY'
import plistlib
import sys
from pathlib import Path

xcf = Path(sys.argv[1])
with (xcf / "Info.plist").open("rb") as f:
    info = plistlib.load(f)

libs = {entry["LibraryIdentifier"]: entry for entry in info.get("AvailableLibraries", [])}
required = [
    "macos-arm64",
    "ios-arm64",
    "ios-arm64-simulator",
    "xros-arm64",
    "xros-arm64-simulator",
]
missing = [k for k in required if k not in libs]
if missing:
    raise SystemExit(f"error: NTAudioBridge.xcframework missing required slices: {missing}")

for ident in required:
    bin_rel = libs[ident]["BinaryPath"]
    bin_path = xcf / ident / bin_rel
    if not bin_path.is_file() or bin_path.stat().st_size == 0:
        raise SystemExit(f"error: missing or empty archive slice {bin_path}")
print(f"Verified all {len(required)} Apple slices in {xcf.name}: {', '.join(required)}")
PY

# 2. Verify -trimpath stripped local checkout path strings from static archives:
if strings "$XCF_DIR"/*/*.a | grep -Fq "$ROOT_DIR"; then
    echo "error: local checkout path '$ROOT_DIR' found inside $XCF_DIR/*.a; rebuild with -trimpath ('task build-apple-xcframework')" >&2
    exit 1
fi

# 3. Create zip using Apple's ditto archiver and compute SwiftPM SHA-256 checksum:
rm -f "$ZIP_PATH"
ditto -c -k --sequesterRsrc --keepParent "$XCF_DIR" "$ZIP_PATH"
CHECKSUM="$(swift package --package-path "$ROOT_DIR" compute-checksum "$ZIP_PATH")"
ZIP_BYTES="$(wc -c < "$ZIP_PATH" | tr -d ' ')"

echo "Packaged $ZIP_PATH (${ZIP_BYTES} bytes)"
echo "SwiftPM SHA-256 checksum: $CHECKSUM"

# 4. Verify the unzipped artifact links cleanly in an isolated downstream SwiftPM executable:
TMP_UNZIP="$(mktemp -d "${TMPDIR:-/tmp}/ntaudio-xcf-unzip.XXXXXX")"
cleanup() {
    rm -rf "$TMP_UNZIP"
}
trap cleanup EXIT
ditto -x -k "$ZIP_PATH" "$TMP_UNZIP"

if [[ "$PACKAGE_ONLY" -eq 1 ]]; then
    NTAUDIO_XCFRAMEWORK_PATH="$TMP_UNZIP/NTAudioBridge.xcframework" \
        "$ROOT_DIR/tools/verify-swiftpm-consumer.sh"
    exit 0
fi

# 5. Stamp releaseTag and releaseChecksum into root Package.swift and apple/NTAudio/Package.swift:
python3 - "$ROOT_DIR" "$VERSION" "$CHECKSUM" <<'PY'
import re
import sys
from pathlib import Path

root = Path(sys.argv[1])
version = sys.argv[2]
checksum = sys.argv[3]

for rel in ["Package.swift", "apple/NTAudio/Package.swift"]:
    p = root / rel
    txt = p.read_text(encoding="utf-8")
    txt, n1 = re.subn(r'(?m)^let\s+releaseTag\s*=\s*"[^"]*"$', f'let releaseTag = "{version}"', txt)
    txt, n2 = re.subn(r'(?m)^let\s+releaseChecksum\s*=\s*"[^"]*"$', f'let releaseChecksum = "{checksum}"', txt)
    if n1 != 1 or n2 != 1:
        raise SystemExit(f"error: failed stamping releaseTag/releaseChecksum in {p}")
    p.write_text(txt, encoding="utf-8")
    print(f"Stamped {rel} -> tag={version}, checksum={checksum}")
PY

# 6. Verify both unzipped local linkage and remote binaryTarget manifest emission:
NTAUDIO_XCFRAMEWORK_PATH="$TMP_UNZIP/NTAudioBridge.xcframework" \
EXPECTED_RELEASE_TAG="$VERSION" \
EXPECTED_REMOTE_CHECKSUM="$CHECKSUM" \
    "$ROOT_DIR/tools/verify-swiftpm-consumer.sh"

cat <<EOF

Stamped Package.swift and apple/NTAudio/Package.swift for $VERSION (sha256: $CHECKSUM).
(For official releases, prefer dispatching '.github/workflows/prepare-release.yml' so CI builds and attests NTAudioBridge.xcframework.zip.)
EOF
