<!-- Copyright (c) 2026 Neomantra Corp. -->
<!-- SPDX-License-Identifier: MIT -->

# Minimal iOS Sample App (`examples/ios-sample`)

Minimal iOS (`iOS 17+`, `arm64`) SwiftUI application verifying that the exact same `output/apple` static C archive (`GOOS=ios GOARCH=arm64 -buildmode=c-archive`) and `apple/NTAudio` Swift package (`NTAudioEngine`, `NTAudioPCMStream`, `CNTAudio`) used on `visionOS` build and play cleanly on `iOS` (`iphoneos` device and `iphonesimulator`).

## Build

```sh
# Rebuilds the Go iOS c-archives and NTAudioSample.app bundles for both simulator and device:
NTAUDIO_SAMPLE_MIDI="path/to/song.mid" \
NTAUDIO_SAMPLE_SF2="$PWD/testdata/soundfonts/UprightPianoKW-small-20190703.sf2" \
bash examples/ios-sample/build.sh all
```

No `.mid` or `.sf2` binaries are committed to the repository. If `NTAUDIO_SAMPLE_MIDI` (or `NTAUDIO_SAMPLE_SF2`) is set to a missing path, `build.sh` fails immediately; when omitted altogether, `NTAudioSample` plays the built-in deterministic piano fixture (`ntaudio_bridge_start_fixture`).

## Run on iOS Simulator

```sh
UDID="<booted-iphone-simulator-udid>"
xcrun simctl install "$UDID" dist/ios/NTAudioSample-iphonesimulator.app
xcrun simctl launch "$UDID" dev.nimbleterminal.ntaudio.iossample
```
