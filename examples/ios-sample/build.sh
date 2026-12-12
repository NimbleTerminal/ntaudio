#!/usr/bin/env bash
# Copyright (c) 2026 Neomantra Corp.
# SPDX-License-Identifier: MIT

set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
IOS_MIN="${IOS_DEPLOYMENT_TARGET:-17.0}"

RAW_MIDI="${NTAUDIO_SAMPLE_MIDI:-}"
RAW_SF2="${NTAUDIO_SAMPLE_SF2:-}"
DEFAULT_SF2="$ROOT_DIR/testdata/soundfonts/UprightPianoKW-small-20190703.sf2"

BUNDLE_ASSETS=0
MIDI_ASSET=""
SF2_ASSET=""
if [[ -n "$RAW_MIDI" || -n "$RAW_SF2" ]]; then
    if [[ -z "$RAW_MIDI" ]]; then
        echo "error: NTAUDIO_SAMPLE_SF2 was set without NTAUDIO_SAMPLE_MIDI" >&2
        exit 1
    fi
    if [[ ! -f "$RAW_MIDI" ]]; then
        echo "error: NTAUDIO_SAMPLE_MIDI file not found: $RAW_MIDI" >&2
        exit 1
    fi
    SF2_ASSET="${RAW_SF2:-$DEFAULT_SF2}"
    if [[ ! -f "$SF2_ASSET" ]]; then
        echo "error: SoundFont file not found: $SF2_ASSET (run 'task fetch-soundfont' or set NTAUDIO_SAMPLE_SF2)" >&2
        exit 1
    fi
    MIDI_ASSET="$RAW_MIDI"
    BUNDLE_ASSETS=1
fi

mkdir -p "$ROOT_DIR/dist/ios"

build_variant() {
    local sdk="$1"
    local triple="$2"
    local archive="$3"
    local app_dir="$4"

    local sdk_root clang_bin obj_dir mod_cache
    sdk_root="$(xcrun --sdk "$sdk" --show-sdk-path)"
    clang_bin="$(xcrun --sdk "$sdk" --find clang)"
    mod_cache="${TMPDIR:-/tmp}/ntaudio-swift-module-cache-${UID:-0}"

    obj_dir="$ROOT_DIR/dist/ios/obj-$sdk"
    rm -rf "$obj_dir" "$app_dir"
    mkdir -p "$obj_dir" "$app_dir"

    cat > "$obj_dir/cc-wrapper.sh" <<EOF
#!/usr/bin/env bash
exec "$clang_bin" -target "$triple" -isysroot "$sdk_root" "\$@"
EOF
    chmod +x "$obj_dir/cc-wrapper.sh"

    if [[ "${NTAUDIO_REUSE_CARCHIVE:-0}" == "1" && -f "$archive" ]]; then
        echo "Reusing prebuilt Go iOS c-archive ($archive)..."
    else
        echo "Building Go iOS c-archive ($sdk, target $triple)..."
        CC="$obj_dir/cc-wrapper.sh" \
            GOOS=ios GOARCH=arm64 CGO_ENABLED=1 GOWORK=off \
            go build -C "$ROOT_DIR" -mod=readonly -buildmode=c-archive -o "$archive" ./internal/carchivecheck
    fi

    xcrun --sdk "$sdk" clang \
        -O2 \
        -target "$triple" \
        -isysroot "$sdk_root" \
        -I"$ROOT_DIR/apple/NTAudio/Sources/CNTAudio/include" \
        -c "$ROOT_DIR/apple/NTAudio/Sources/CNTAudio/CNTAudio.c" \
        -o "$obj_dir/CNTAudio.o"

    xcrun --sdk "$sdk" swiftc \
        -O \
        -target "$triple" \
        -sdk "$sdk_root" \
        -module-cache-path "$mod_cache" \
        -import-objc-header "$ROOT_DIR/apple/NTAudio/Sources/CNTAudio/include/CNTAudio.h" \
        -parse-as-library \
        "$ROOT_DIR/apple/NTAudio/Sources/NTAudio/NTAudioSessionCoordinator.swift" \
        "$ROOT_DIR/apple/NTAudio/Sources/NTAudio/NTAudioEngine.swift" \
        "$ROOT_DIR/apple/NTAudio/Sources/NTAudio/NTAudioPCMStream.swift" \
        "$ROOT_DIR/examples/ios-sample/NTAudioSampleApp.swift" \
        "$obj_dir/CNTAudio.o" \
        "$archive" \
        -framework AVFAudio \
        -framework CoreFoundation \
        -framework Foundation \
        -framework Security \
        -framework SwiftUI \
        -framework UIKit \
        -o "$app_dir/NTAudioSample"

    cp "$ROOT_DIR/examples/ios-sample/Info.plist" "$app_dir/Info.plist"
    printf 'APPL????' > "$app_dir/PkgInfo"

    if [[ "$BUNDLE_ASSETS" -eq 1 ]]; then
        cp "$MIDI_ASSET" "$app_dir/recording.mid"
        cp "$SF2_ASSET" "$app_dir/piano.sf2"
    else
        echo "Note: building $sdk bundle with built-in piano fixture (NTAUDIO_SAMPLE_MIDI not set)"
    fi

    if [[ "$sdk" == "iphonesimulator" ]]; then
        codesign --force --sign - "$app_dir"
    fi
    echo "Built $app_dir"
}

TARGET_MODE="${1:-all}"
case "$TARGET_MODE" in
    simulator|iphonesimulator)
        build_variant "iphonesimulator" "arm64-apple-ios${IOS_MIN}-simulator" \
            "$ROOT_DIR/dist/ios/libntaudio-iphonesimulator.a" \
            "$ROOT_DIR/dist/ios/NTAudioSample-iphonesimulator.app"
        ;;
    device|iphoneos)
        build_variant "iphoneos" "arm64-apple-ios${IOS_MIN}" \
            "$ROOT_DIR/dist/ios/libntaudio-iphoneos.a" \
            "$ROOT_DIR/dist/ios/NTAudioSample-iphoneos.app"
        ;;
    all)
        build_variant "iphonesimulator" "arm64-apple-ios${IOS_MIN}-simulator" \
            "$ROOT_DIR/dist/ios/libntaudio-iphonesimulator.a" \
            "$ROOT_DIR/dist/ios/NTAudioSample-iphonesimulator.app"
        build_variant "iphoneos" "arm64-apple-ios${IOS_MIN}" \
            "$ROOT_DIR/dist/ios/libntaudio-iphoneos.a" \
            "$ROOT_DIR/dist/ios/NTAudioSample-iphoneos.app"
        ;;
    *)
        echo "Usage: $0 [all|simulator|device]" >&2
        exit 2
        ;;
esac
