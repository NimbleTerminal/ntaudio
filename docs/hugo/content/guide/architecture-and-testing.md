---
title: "Architecture and testing"
weight: 100
---

# Architecture and testing

## Real-time render-path rules

Inside `Render(start, left, right)` and `RenderStream(id, start, mono)`:

1. **Zero heap allocations (`0 B/op`, `0 allocs/op`):** Enforced by `testing.AllocsPerRun` tests across `ntaudio` (`Event` wire codec), `seq`, `inst/sf2`, `source/pcm`, `source/mediabox`, `engine`, `engine/spatial`, and `output/internal/pump`.
2. **No locks, channels, syscalls, or `unsafe`:** Layers 1–3 synchronize with control threads exclusively through preallocated lock-free SPSC rings (`internal/ring`), atomic parameter ramps, atomic graph pointers (`Engine.SwapGraph`), and two-slot seqlocks (`Transport`, `LiveClock`). Control-plane mutexes (`seq`, `engine`, `source/pcm`, `scene`) are never acquired on the render path.
3. **Go off the platform audio thread by default:** `output/internal/pump` renders ahead on a dedicated Go goroutine into lock-free SPSC rings (`internal/cring` in C memory for `miniaudio` and `apple`, `SharedArrayBuffer` with automatic `MessagePort` fallback for `webaudio`), while tiny non-Go callbacks copy frames, count underruns, and advance the master sample clock. `Config.Direct` on `output/miniaudio` remains an explicit desktop opt-in.

## Domain boundaries & module hygiene

- **Pure-Go core (`CGO_ENABLED=0`):** Core packages (`ntaudio`, `midi`, `osc`, `seq`, `inst`, `source`, `input`, `engine`, `scene`) build with `CGO_ENABLED=0` across native targets and `GOOS=js GOARCH=wasm`, and never import `"C"`, `"unsafe"`, any `output/*` or `input/*` platform backend, `midi/rtmidi`, `midi/webmidi`, `booba`, `nt3d`, or `nebula`.
- **Playback vs. capture isolation:** Go `output/*` packages never import `input` or `input/*`. Although `internal/miniaudioc` and `NTAudioBridge.xcframework` compile shared C bridges once to avoid duplicate symbols in full-duplex apps, playback-only sessions never open capture hardware, trigger OS/browser microphone permission prompts, or switch Apple's `AVAudioSession` away from `.playback`.
- **Structural 3D scene coupling:** `scene` connects to external 3D scene graphs through the structural `NodePositioner` interface rather than importing rendering engines.
- **Minimal three-dependency root `go.mod`:** The root `nimbleterminal.dev/ntaudio` module depends only on `github.com/sinshu/go-meltysynth`, `gitlab.com/gomidi/midi/v2`, and the pure-Go MIT wire package `nimbleterminal.dev/ntmediabox/pkg/mediabox` (never root `ntmediabox` or `ntconfine`).
- **Separate `examples/demos` module:** Interactive Bubble Tea / `BoobaTerminal` demos live in `examples/demos/go.mod` (using the same `go` toolchain directive as root `go.mod`) so TUI and browser terminal dependencies stay out of root `go.mod`.
- **Automated boundary enforcement:** `TestCorePackagesDomainIsolationAndModuleConsistency`, `TestScenePackageNeverImportsOutputBackends`, `TestCoreInputPackageNeverImportsBackendsOrUI`, and `source/mediabox` import checks verify these invariants automatically on every test run.

## Master clock & hostile-input defenses

- **Single master sample clock:** The active `output.Output` backend's sample counter is the sole master clock. Visual taps (`scene.SongTap`, `scene.LiveTapQueue`), UI transport readouts, and `pcm.Source.AudibleMediaTimeGen` always evaluate at `ClockSnapshot.AudibleFrame` / `Clock.AudibleNow()` (never raw `NowFrames`), while external rate inputs clamp through `ntaudio.ClampRate` and snapshot readers sanitize via `ntaudio.StoredTransportRate`.
- **Untrusted input bounds & fuzzing:** `midi` (SMF and live bytes), `inst/sf2`, `osc` (linear-time pattern matching, never `regexp`), `ntaudio` (`Event` wire streams), and `source/pcm` / `source/mediabox` validate sizes, RIFF chunks, sample loops, and wire framing before allocating or rendering, scrub `NaN`/`Inf` floats, and cap `source/pcm` gain at unity (`<= 1.0`). Every parser and wire codec has a fuzz target exercised by `task fuzz-smoke`.

## Performance summary (`48 kHz`, `256`-frame block = `5,333 µs` budget)

| Surface | 64 Voices | 128 Voices | 256 Voices | Allocations |
| --- | ---: | ---: | ---: | ---: |
| Desktop (`darwin/arm64`) | `151 µs` (`2.8%`) | `279 µs` (`5.2%`) | `538 µs` (`10.1%`) | `0 allocs/op` |
| Browser WASM (`js/wasm`, V8) | `238 µs` (`4.5%`) | `446 µs` (`8.4%`) | `818 µs` (`15.3%`) | `0 allocs/op` |
| `visionOS` (`arm64`) | `148 µs` (`2.8%`) | `288 µs` (`5.4%`) | `578 µs` (`10.8%`) | `0 allocs/op` |
| `iOS` (`arm64`) | `143 µs` (`2.7%`) | `276 µs` (`5.2%`) | `540 µs` (`10.1%`) | `0 allocs/op` |

## Verification & Taskfile workflows

```sh
# Format, vet (native + js/wasm), CGO=0 tests, -race tests, WASM + AudioWorklet tests, demos module, and Apple xcframework:
task ci

# Build the gallery + Hugo guide into dist/web (and dist/web/docs):
task build-site

# Serve the Hugo guide standalone with live reload while editing docs:
task docs:hugo:serve

# Run all 9 fuzz targets (Event & stream wire codecs, SMF, live MIDI, SF2, OSC codec & matcher, mediabox wire audio, PCM framing):
task fuzz-smoke
```
