---
title: "Output surfaces and adaptive depth"
weight: 70
---

# Output surfaces and adaptive depth

By default, Go never executes inside a platform audio callback. Every live backend shares `output/internal/pump` (`Pump`, `LiveClock`, and `AdaptiveDepth`), feeding a lock-free SPSC sample ring consumed by a tiny C or `AudioWorklet` callback.

## Surface backends

| Backend | Surface | Default Quantum | Initial Render-Ahead | Notes |
| --- | --- | --- | --- | --- |
| `output/miniaudio` | macOS, Linux, Windows | `256f` (`5.33 ms`) | `20 ms` (`20–80 ms`) | Vendored `miniaudio.h`; optional `Config.Direct` (`5.3 ms` callback mode) |
| `output/webaudio` (`SAB`) | Browser (`COOP`/`COEP`) | `128f` (`2.67 ms`) | `60 ms` (`40–200 ms`) | Lock-free `SharedArrayBuffer` + `Atomics` between Worker and `AudioWorklet` |
| `output/webaudio` (`Port`) | Browser (static / Pages) | `128f` (`2.67 ms`) | `100 ms` (`80–240 ms`) | Automatic transferred `MessagePort` fallback when `crossOriginIsolated` is `false` |
| `output/apple` + `NTAudio` | `visionOS`, `iOS`, `macOS` | `480f` (`10.0 ms`) | `40 ms` (`30–120 ms`) | `c-archive` C ABI + Swift `AVAudioEngine` (`.stereo` or `.systemSpatialized` HRTF) |
| `output/offline` | Any (`CGO_ENABLED=0`) | Configurable | `0 ms` (`VirtualClock`) | Deterministic 16-bit PCM / 32-bit float RIFF WAVE renderer |

## No audio device

A `nil` from `Start` does not mean that anything can be heard. With no audio library to load, as in most containers, `output/miniaudio` falls back to miniaudio's null backend and starts all the same:

| Machine | `Start` returns | `HasDevice()` | `Stats().Backend` |
| --- | --- | --- | --- |
| Has an audio device | `nil` | `true` | its name, such as `Core Audio` or `ALSA` |
| Linux with no audio library installed | `nil` | `false` | `Null` |
| Linux with the ALSA library but no device | `ErrDeviceInitFailed` | `false` | empty |
| Any, with `Options{NullBackend: true}` | `nil` | `false` | `Null` |
| Built without cgo | `ErrUnsupportedPlatform` | `false` | empty |

On the null backend a timer drives the clock and calls `Render`, so meters and visuals keep moving while nothing is heard. Show the difference: a status line that says audio is on because `Start` returned `nil` is wrong there.

```go
status := "audio: on"
if err := out.Start(r, output.Config{}); err != nil {
	status = "audio: unavailable (" + err.Error() + ")"
} else if !out.HasDevice() {
	status = "audio: no device, running silently"
}
```

After an error the clock does not run. To keep it running on a machine with no device, start `miniaudio.NewWithOptions(miniaudio.Options{NullBackend: true})` instead. `output/offline` is a device-free output that you step yourself, and needs no cgo.

## Browser TypeScript ESM (`web/` · `npm install @nimbleterminal/ntaudio`)

For standalone web apps, `@nimbleterminal/ntaudio` (`web/src/index.ts`, published to npmjs.com and mirrored on GitHub Packages) hosts `cmd/ntaudio-wasm` in a dedicated Web Worker with bundled WASM/worklet runtime files, OPFS/Cache-API asset caching, and automatic `SharedArrayBuffer` / `MessagePort` negotiation:

```sh
npm install @nimbleterminal/ntaudio
```

```ts
import { createNtAudio } from "@nimbleterminal/ntaudio";

const audio = await createNtAudio();
await audio.loadBuiltinDemo();
await audio.resume(); // call inside a user gesture
await audio.play();
```

To install from the GitHub Packages mirror instead of npmjs.com, configure `.npmrc` with a token carrying `read:packages`:

```ini
@nimbleterminal:registry=https://npm.pkg.github.com
//npm.pkg.github.com/:_authToken=${GITHUB_TOKEN}
```

For `BoobaTerminal` Bubble Tea apps compiled directly to `GOOS=js GOARCH=wasm`, `output/webaudio` also binds directly to an `AudioWorkletNode` on the page (see `examples/demos/internal/audiokit/host_js.go` and `web/gallery/demo.js`).

## Apple `visionOS` & `iOS` (`output/apple` + `NTAudio` SwiftPM)

External Xcode and SwiftPM projects (`macOS 14+`, `iOS 17+`, `visionOS 1+`) can depend on `NTAudio` directly via the root `Package.swift` on tagged releases (which fetches the SHA-256-verified 5-slice `NTAudioBridge.xcframework.zip` release artifact automatically):

```swift
dependencies: [
    .package(url: "https://github.com/NimbleTerminal/ntaudio.git", from: "0.1.0"),
]
```

From a local checkout, build universal Apple static archives (`macos`, `iphoneos`, `iphonesimulator`, `xros`, and `xrsimulator`) into `dist/NTAudioBridge.xcframework` — when `dist/NTAudioBridge.xcframework` is present on disk, `Package.swift` uses it automatically instead of fetching a remote archive (and `NTAUDIO_XCFRAMEWORK_PATH` overrides the local `.xcframework` path for custom Go host archives):

```sh
task build-apple-xcframework
task verify-swiftpm
```

Before tagging a new release (`vX.Y.Z`), `.github/workflows/prepare-release.yml` builds and attests the 5-slice `NTAudioBridge.xcframework.zip` in GitHub Actions and commits the stamped `releaseTag` and `releaseChecksum` to `main`:

```sh
gh workflow run prepare-release.yml -f version=v0.1.0
```

The Swift `NTAudio` package wraps `ntaudio.h` and `ntaudio_ring.h`, driving `AVAudioSourceNode` pull callbacks with per-cycle `cycle_token` coupling across emitter streams so cross-rate resampling (`48 kHz` engine → `44.1` / `48` / `96 kHz` device) stays phase-locked across `AVAudioEnvironmentNode` spatialization, route changes, and `AVAudioSession` interruptions.

## Idempotent `AdaptiveDepth`

`pump.AdaptiveDepth` stores render-ahead bounds and underrun-earned growth in duration and period units, recomputing frame targets idempotently on every format or sample-rate transition:

- **Immediate growth on underrun:** Any increase in hardware consumer underruns steps target depth up immediately (bounded by `MaxFrames()`).
- **First-window healthy shrink:** After each clean `HealthyWindow` (30s default) without underruns, depth shrinks gently (`max(period/4, 1 ms)`) toward `MinFrames()`. Excess duration or period growth above `MaxFrames()` is capped at the shrink step so recovery begins in the very first healthy window without pinning to temporary large I/O periods.
