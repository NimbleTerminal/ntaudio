# ntaudio — Real-time audio, SoundFont synthesis & spatial mixing for Nimble Terminal

<p>
    <a href="https://nimbleterminal.github.io/ntaudio/"><img src="https://img.shields.io/badge/Live%20Demos-E24F36" alt="Live Demos"></a>
    <a href="https://nimbleterminal.github.io/ntaudio/docs/"><img src="https://img.shields.io/badge/User%20Guide-6B2DAD" alt="User Guide"></a>
    <a href="https://github.com/NimbleTerminal/ntaudio/tags"><img src="https://img.shields.io/github/tag/NimbleTerminal/ntaudio.svg" alt="Latest Release"></a>
    <a href="https://pkg.go.dev/nimbleterminal.dev/ntaudio"><img src="https://pkg.go.dev/badge/nimbleterminal.dev/ntaudio.svg" alt="Go Reference"></a>
    <a href="./LICENSE"><img src="https://img.shields.io/badge/License-MIT-blue.svg" alt="MIT License"></a>
    <a href="./CODE_OF_CONDUCT.md"><img src="https://img.shields.io/badge/Contributor%20Covenant-2.1-4baaaa.svg" alt="Code Of Conduct"></a>
</p>

A zero-allocation real-time audio engine, SoundFont 2 synthesizer, sample-accurate MIDI/OSC sequencer, 3D spatial mixer, microphone capture layer, and confined-media PCM sink for Go programs in the terminal, the browser, and native headsets/devices.

Sequence Standard MIDI Files or live MIDI/OSC input, synthesize polyphonic SoundFont instruments or resampled PCM streams, spatialize emitters in right-handed ENU world coordinates, and stream audio lock-free across **native desktop** (`macOS`, `Linux`, `Windows`), **WebAssembly in the browser** (`Web Worker` + `AudioWorklet`), **Apple devices** (`visionOS` and `iOS` via `c-archive` + `AVAudioEngine`), and **offline WAV rendering**.

**[Try the live browser demos →](https://nimbleterminal.github.io/ntaudio/)** · **[Read the user guide →](https://nimbleterminal.github.io/ntaudio/docs/)** · **[Getting started](https://nimbleterminal.github.io/ntaudio/docs/guide/getting-started/)** · **[Go reference](https://pkg.go.dev/nimbleterminal.dev/ntaudio)**

<p>
  <a href="https://nimbleterminal.github.io/ntaudio/"><img src="web/gallery/assets/mixer.svg" alt="Live engine graph connecting SequencerDriver multi-synth fan-out and a 44.1 kHz to 48 kHz Hermite-resampled PCM bed — click to open the live demo gallery" width="640"></a>
</p>

## Quickstart

```sh
go get nimbleterminal.dev/ntaudio@latest
```

Requires Go 1.26 or later. Core synthesis, sequencing, spatial mixing, PCM resampling, scene coordination, and OSC build anywhere with `CGO_ENABLED=0`.

```go
font, _ := sf2.ParseSoundFont(rawSF2)
song, _ := midi.Parse(rawMID)

synth, _ := sf2.NewSynth(font, sf2.DefaultSynthConfig())
sr := offline.NewSongRenderer(song.WithoutLeadingSilence(), synth, seq.Config{
	SampleRate: ntaudio.SampleRate,
})
sr.Sequencer().Play()

out := miniaudio.New() // or webaudio.New(...), apple.New(), or offline.RenderWAV(...)
_ = out.Start(sr, output.Config{SampleRate: ntaudio.SampleRate})
defer out.Stop()
```

See [Getting started](https://nimbleterminal.github.io/ntaudio/docs/guide/getting-started/) for complete offline WAV and live playback programs, or fetch a SHA-256-verified open SoundFont and run the CLI from a local checkout:

```sh
task fetch-soundfont
task build
./dist/ntaudio render song.mid --sf2 testdata/soundfonts/UprightPianoKW-small-20190703.sf2 --trim-silence -o out.wav
./dist/ntaudio play song.mid --sf2 testdata/soundfonts/UprightPianoKW-small-20190703.sf2 --trim-silence --osc 127.0.0.1:9000
```

## What's inside

- **Zero-allocation render path** — Inside `Render` and `RenderStream`, Layers 1–3 perform **zero heap allocations** (`0 B/op`, `0 allocs/op` enforced by `testing.AllocsPerRun`), zero locks, zero channels, zero syscalls, and zero `unsafe`, exchanging fixed 24-byte pointer-free `Event` values over lock-free SPSC rings.
- **Go off the platform audio thread** — A dedicated Go pump goroutine (`output/internal/pump`) renders ahead into a lock-free SPSC float ring in C memory (`miniaudio`, `apple`) or `SharedArrayBuffer` (`webaudio`, with automatic `MessagePort` fallback when `COOP`/`COEP` headers are absent), while a tiny non-Go audio callback copies frames, counts underruns, and advances the master sample clock.
- **Sample-accurate lookahead sequencing** — `seq.Sequencer` schedules SMF events across a configurable lookahead horizon (`4,800` frames = `100 ms` default), chases controllers/programs/RPNs on seek and resume, caches loop-start chase state, and publishes lock-free `TransportSnapshot` segments.
- **SoundFont 2 synthesis & confined PCM streams** — `inst/sf2` wraps `go-meltysynth` with RIFF/zone bounds validation, Sustain (`CC64`), Sostenuto chord latching (`CC66`), Soft / Una Corda (`CC67`), and RPN/NRPN isolation; `source/pcm` and `source/mediabox` provide untrusted-feeder-safe 4-point Hermite resampling, bounded PI clock-drift micro-resampling, and `AudibleMediaTimeGen`.
- **Glitch-free live graphs & 3D spatial mixing** — `engine.GraphBuilder` preallocates buses, `SequencerDriver` multi-synth fan-out, and spatial emitters for single-pointer `Engine.SwapGraph` hot-swaps without dropping held voices; `engine/spatial` and `scene` provide `float64` camera-relative ENU coordinates (`NodePositioner`), equal-power azimuth panning, `CityToMetal` snapshots for Apple `AVAudioEnvironmentNode`, and `SongTap` visual sync at `Clock.AudibleNow()`.
- **Bounded MIDI, OSC & opt-in microphone capture** — Pure-Go OSC 1.0/1.1 codec with NTP timetags and linear-time pattern matching over UDP (`osc/udp`) and RFC 6455 WebSocket (`osc/ws`), optional desktop `rtmidi` (`-tags ntaudio_rtmidi`) and browser Web MIDI (`midi/webmidi`), plus opt-in cross-surface microphone capture (`input`, `input/miniaudio`, `input/webaudio`, `input/apple`) feeding `source/pcm` via `input.PipeToPCM` with immediate privacy-indicator release on `Pause()` and zero-prompt `input.OpenSynthetic` fallback.

### Packages

| Import path | Package | Purpose |
| :--- | :--- | :--- |
| [`nimbleterminal.dev/ntaudio`](https://pkg.go.dev/nimbleterminal.dev/ntaudio) | `ntaudio` | Core types, master sample `Clock`, lock-free `Transport`, and 24-byte little-endian `Event` wire codec |
| [`nimbleterminal.dev/ntaudio/midi`](https://pkg.go.dev/nimbleterminal.dev/ntaudio/midi) | `midi` | Bounded SMF parser, tempo map, leading-silence trim, and live MIDI port interface (`midi/rtmidi`, `midi/webmidi`) |
| [`nimbleterminal.dev/ntaudio/osc`](https://pkg.go.dev/nimbleterminal.dev/ntaudio/osc) | `osc` | Pure-Go OSC 1.0/1.1 codec, router/discovery, UDP (`osc/udp`), and WebSocket (`osc/ws`) transports |
| [`nimbleterminal.dev/ntaudio/seq`](https://pkg.go.dev/nimbleterminal.dev/ntaudio/seq) | `seq` | Sample-accurate lookahead sequencer, controller/pedal chase, cached loop wraps, and multi-producer scheduling |
| [`nimbleterminal.dev/ntaudio/inst/sf2`](https://pkg.go.dev/nimbleterminal.dev/ntaudio/inst/sf2) | `sf2` | `inst.Instrument` interface and bounded SoundFont 2 synthesizer (`CC64`, `CC66`, `CC67`, RPN/NRPN) |
| [`nimbleterminal.dev/ntaudio/source/pcm`](https://pkg.go.dev/nimbleterminal.dev/ntaudio/source/pcm) | `pcm` | Lock-free SPSC PCM ring source with Hermite resampling, PI clock-drift hold, `AudibleMediaTime`, and `source/mediabox` adapter |
| [`nimbleterminal.dev/ntaudio/input`](https://pkg.go.dev/nimbleterminal.dev/ntaudio/input) | `input` | Cross-surface microphone `Stream` interface, sentinel errors, `PipeToPCM` bridge, `OpenSynthetic`, and opt-in `input/miniaudio`, `input/webaudio`, and `input/apple` backends |
| [`nimbleterminal.dev/ntaudio/engine`](https://pkg.go.dev/nimbleterminal.dev/ntaudio/engine) | `engine` | Preallocated mix graph (`SwapGraph`), Gain/Pan ramps, per-emitter `RenderStream`, `engine/spatial` panner, soft limiter, and atomic meters |
| [`nimbleterminal.dev/ntaudio/scene`](https://pkg.go.dev/nimbleterminal.dev/ntaudio/scene) | `scene` | Renderer-agnostic `Coordinator`, `AudioListener`, `AudioEmitter` (`NodePositioner`), `CityToMetal` snapshots, and `SongTap` / `LiveTapQueue` visual taps |
| [`nimbleterminal.dev/ntaudio/output/miniaudio`](https://pkg.go.dev/nimbleterminal.dev/ntaudio/output/miniaudio) | `miniaudio` | Desktop CoreAudio, PipeWire, PulseAudio, ALSA, and WASAPI backend (vendored `miniaudio.h` `v0.11.26`) |
| [`nimbleterminal.dev/ntaudio/output/webaudio`](https://pkg.go.dev/nimbleterminal.dev/ntaudio/output/webaudio) | `webaudio` | Browser Web Worker WASM backend paired with the [`@nimbleterminal/ntaudio`](./web/) npm package (mirrored on GitHub Packages) |
| [`nimbleterminal.dev/ntaudio/output/apple`](https://pkg.go.dev/nimbleterminal.dev/ntaudio/output/apple) | `apple` | `visionOS`, `iOS`, and `macOS` C ABI (`ntaudio.h` + `ntaudio_ring.h`) paired with the root `Package.swift` / `apple/NTAudio` Swift package |
| [`nimbleterminal.dev/ntaudio/output/offline`](https://pkg.go.dev/nimbleterminal.dev/ntaudio/output/offline) | `offline` | Deterministic `VirtualClock` WAV renderer and `SongRenderer` |

### Architecture

```text
  SMF files   MIDI ports   OSC                      ntmediabox / AVFoundation
  (bytes)     (rtmidi |    (UDP | WebSocket)        (confined / system decode)
              Web MIDI)                                    │ PCM chunks + PTS
      \           |           /                            │
   ┌───────────────────────────────────┐                   │
   │ 1. Control layer                  │                   │
   │    seq, transport, midi, osc      │                   │
   └────────────────┬──────────────────┘                   │
                    │ fixed 24-byte timestamped Events     │
   ┌────────────────▼──────────────────┐                   │
   │ 2. Sources                        │◄──────────────────┘
   │    inst/sf2 synth, source/pcm     │
   ├───────────────────────────────────┤
   │ 3. Engine                         │
   │    mix graph, emitters, limiter   │
   └────────────────┬──────────────────┘
                    │ shared adaptive render-ahead pump writes SPSC ring
   ┌────────────────▼──────────────────┐
   │ Output backends (ring consumers)  │
   │ miniaudio │ webaudio │ apple      │   + offline (virtual clock, WAV)
   └───────────────────────────────────┘
        the backend's sample clock is the master clock
```

### Benchmarks & Measurements

Full engine + SF2 Reverb/Chorus + spatial panner + soft limiter cost per `256`-frame block at `48,000 Hz` (`5,333.3 µs` real-time budget):

| Surface | 64 Active Voices | 128 Active Voices | 256 Active Voices | Heap Allocations |
| :--- | ---: | ---: | ---: | ---: |
| **Desktop** (`darwin/arm64`) | `150.9 µs` (**`2.83%`**) | `278.8 µs` (**`5.23%`**) | `538.3 µs` (**`10.09%`**) | `0 B/op` (`0 allocs/op`) |
| **Browser WASM** (`GOOS=js GOARCH=wasm`, V8) | `238.0 µs` (**`4.46%`**) | `445.5 µs` (**`8.35%`**) | `817.7 µs` (**`15.33%`**) | `0 B/op` (`0 allocs/op`) |
| **visionOS** (`GOOS=ios GOARCH=arm64`, `xrsimulator`) | `148.4 µs` (**`2.78%`**) | `287.7 µs` (**`5.40%`**) | `577.8 µs` (**`10.83%`**) | `0 B/op` (`0 allocs/op`) |
| **iOS** (`GOOS=ios GOARCH=arm64`, `iphonesimulator`) | `143.4 µs` (**`2.69%`**) | `276.2 µs` (**`5.18%`**) | `540.4 µs` (**`10.13%`**) | `0 B/op` (`0 allocs/op`) |

Live output latency, time-to-first-sound (`9 MiB` SF2), and WASM binary footprint (`dist/wasm/ntaudio.wasm` built with `-ldflags="-s -w"` = **`4.66 MiB`** raw / **`1.27 MiB`** `gzip -9` / **`967 KiB`** `brotli -q 11`):

| Surface & Mode | Quantum / Period | Initial Render-Ahead | Live-to-Ear Latency | Time-to-First-Sound | Continuity Verification |
| :--- | ---: | ---: | ---: | ---: | :--- |
| **Desktop (`output/miniaudio` Ring, default)** | `256f` (`5.33 ms`) | `20 ms` (`960f`, adaptive `20–80 ms`) | **`25.3 ms`** | **`~14 ms`** | `10 min` CoreAudio soak under forced GC (`17,164` GCs): **`0` underruns**, `maxCallback = 25 µs` |
| **Desktop (`output/miniaudio` `Config.Direct`)** | `256f` (`5.33 ms`) | `0 ms` (opt-in direct Go callback) | **`5.33 ms`** | **`~11 ms`** | Verified on CoreAudio & Linux `miniaudio` (opt-in for live MIDI keyboards) |
| **Browser (`output/webaudio` `SharedArrayBuffer`)** | `128f` (`2.67 ms`) | `60 ms` (`2,880f`, adaptive `40–200 ms`) | **`~62.7 ms`** (+ `baseLatency`) | **`~62 ms`** (warm cache) | Verified in Chrome, Firefox, and Safari/WebKit: **`0` underruns** |
| **Browser (`output/webaudio` `MessagePort`)** | `128f` (`2.67 ms`) | `100 ms` (`4,800f`, adaptive `80–240 ms`) | **`~102.7 ms`** (+ `baseLatency`) | **`~68 ms`** (warm cache) | Verified without `COOP`/`COEP` in Chrome, Firefox, and Safari/WebKit: **`0` underruns** |
| **Apple (`output/apple` + `NTAudio`, `visionOS` & `iOS`)** | `480f` (`10.0 ms`) | `40 ms` (`1,920f`, adaptive `30–120 ms`) | **`~50.1 ms`** | **`~22 ms`** | Verified on `visionOS` (`.stereo` & `.systemSpatialized` while streaming 3D city meshes) & `iOS` sample: **`0` underruns** |

## Demos

Every TUI demo in the **[live browser gallery](https://nimbleterminal.github.io/ntaudio/)** is the exact same Go Bubble Tea program you can run natively in your terminal, compiled to WebAssembly with [Booba](https://github.com/NimbleTerminal/booba). The demos live in a separate Go module (`examples/demos`), so `booba` and Bubble Tea are not dependencies of `ntaudio`.

| Browser demo | Terminal | What it shows |
| :--- | :--- | :--- |
| **[Lookahead sequencer ↗](https://nimbleterminal.github.io/ntaudio/sequencer/)** | `task sequencer` | `100 ms` lookahead horizon vs `AudibleNow()`, controller/pedal chase on seek, cached loop wraps, rate clamping, and `scene.SongTap` key highlights |
| **[3D spatial mixer ↗](https://nimbleterminal.github.io/ntaudio/spatial/)** | `task spatial` | Three orbiting instrument stems in ENU world coordinates (`scene.Coordinator` + `engine/spatial`) around a steerable listener |
| **[Live graph & PCM mixer ↗](https://nimbleterminal.github.io/ntaudio/mixer/)** | `task mixer` | Atomic `Engine.SwapGraph` topology swaps (`SequencerDriver` multi-synth fan-out) alongside a 44.1 kHz → 48 kHz Hermite-resampled PCM stream with PTS & drift hold |
| **[Polyphonic synth lab ↗](https://nimbleterminal.github.io/ntaudio/synth/)** | `task synth` | Playable SoundFont 2 synthesizer with Sustain (`CC64`), Sostenuto latching (`CC66`), Soft / Una Corda (`CC67`), pitch bend, and arpeggio bursts |
| **[Microphone & input lab ↗](https://nimbleterminal.github.io/ntaudio/mic/)** | `task mic` | Zero-prompt synthetic formant voice and live microphone capture (`input/miniaudio` / `input/webaudio`) bridged via `PipeToPCM` into a 3D spatial emitter with immediate indicator release |
| **[Web Worker player ↗](https://nimbleterminal.github.io/ntaudio/player/)** | `task serve-wasm` | Standalone TypeScript ESM host (`@nimbleterminal/ntaudio` / `createNtAudio`) running `ntaudio.wasm` in a Web Worker with local `.sf2` / `.mid` upload and SAB / `MessagePort` telemetry |
| **[3D spatial piano ↗](https://nimbleterminal.github.io/ntaudio/piano/)** | `go run ./examples/piano-scene/cmd/piano-desktop` | Interactive 88-key + 3-pedal spatial piano scene with mouse orbit, head yaw, `< 1` frame visual key sync, and optional OSC bridge control |

To run any demo natively or serve the complete browser gallery + documentation site locally (using [Go Task](https://taskfile.dev)):

```sh
task mixer          # run sequencer, spatial, mixer, synth, or mic natively via miniaudio
task serve-wasm     # build and serve the browser gallery + /docs/ at http://127.0.0.1:8090
```

### Platform Toolchain Notes

- **macOS:** Xcode Command Line Tools (`clang` + CoreAudio frameworks; `Xcode 26+` with `visionOS` / `iOS` SDKs for `task build-apple-xcframework`, bundling `macos`, `iphoneos`, `iphonesimulator`, `xros`, and `xrsimulator` into `dist/NTAudioBridge.xcframework`; external Xcode / SwiftPM apps can add `https://github.com/NimbleTerminal/ntaudio` directly via the root [`Package.swift`](./Package.swift)).
- **Linux:** GCC or Clang (`-ldl -lm -lpthread`; `miniaudio` `dlopen`s PipeWire, PulseAudio, or ALSA at runtime with no `-dev` headers required unless building with `-tags ntaudio_rtmidi`, which requires `libasound2-dev`).
- **Windows:** C toolchain required only for `output/miniaudio` cgo builds (`MSYS2` `ucrt64` `gcc` / `mingw-w64` or `llvm-mingw` with `CGO_ENABLED=1`; pure-Go packages and offline WAV rendering build anywhere with `CGO_ENABLED=0`).
- **Apple LAN OSC (`visionOS` / `iOS`):** UDP OSC defaults to `127.0.0.1`; binding `0.0.0.0` (`AllowLAN: true`) requires `NSLocalNetworkUsageDescription` in the host app's `Info.plist`.

## User Guide

The **[ntaudio User Guide](https://nimbleterminal.github.io/ntaudio/docs/)** walks through every layer of the engine:

- **Core & sequencing**: [Getting started](https://nimbleterminal.github.io/ntaudio/docs/guide/getting-started/) · [Clocks, events, and transport](https://nimbleterminal.github.io/ntaudio/docs/guide/clocks-and-events/) · [Lookahead sequencer](https://nimbleterminal.github.io/ntaudio/docs/guide/sequencer/)
- **Synthesis, mixing & scene sync**: [SoundFont synth and PCM sources](https://nimbleterminal.github.io/ntaudio/docs/guide/synthesizer-and-pcm/) · [Engine, spatial mixer, and scene](https://nimbleterminal.github.io/ntaudio/docs/guide/engine-and-spatial/) · [Live graph swaps](https://nimbleterminal.github.io/ntaudio/docs/guide/live-graphs/)
- **Surfaces, I/O & reference**: [Output surfaces and adaptive depth](https://nimbleterminal.github.io/ntaudio/docs/guide/surfaces/) · [Microphone capture](https://nimbleterminal.github.io/ntaudio/docs/guide/microphone-input/) · [MIDI, OSC, and CLI tools](https://nimbleterminal.github.io/ntaudio/docs/guide/midi-and-osc/) · [Demos](https://nimbleterminal.github.io/ntaudio/docs/guide/demos/) · [Architecture and testing](https://nimbleterminal.github.io/ntaudio/docs/guide/architecture-and-testing/)

The guide's Markdown source lives in [`docs/hugo/content/guide/`](./docs/hugo/content/guide/). To preview it locally, initialize the theme submodule (`git submodule update --init`) and run `task docs:hugo:serve` (requires [Hugo](https://gohugo.io/) extended).

## Open Collaboration

Run `task ci` before submitting changes. [AGENTS.md](./AGENTS.md) states the repository's rules and invariants, and [Architecture and testing](./docs/hugo/content/guide/architecture-and-testing.md) covers render-path verification and fuzzing (`task fuzz-smoke`).

Contributions and feedback are welcome. Please adhere to our [Code of Conduct](./CODE_OF_CONDUCT.md).

- [Report an issue](https://github.com/NimbleTerminal/ntaudio/issues)
- [Submit a pull request](https://github.com/NimbleTerminal/ntaudio/pulls)

## Acknowledgements

`ntaudio` integrates with [`ntmediabox/pkg/mediabox`](https://github.com/NimbleTerminal/ntmediabox) for confined media streams and uses [Booba](https://github.com/NimbleTerminal/booba) and [Charm](https://charm.land)'s [Bubble Tea](https://github.com/charmbracelet/bubbletea) & Lip Gloss for the interactive terminal and browser demos.

Thanks to Nobuaki Tanaka for [`go-meltysynth`](https://github.com/sinshu/go-meltysynth), Marc Rene Arns for [`gomidi/midi`](https://gitlab.com/gomidi/midi), David Reid for [`miniaudio`](https://miniaud.io/), and Roberto Gordo Saez, Gonzalo ([FreePats](https://freepats.zenvoid.org/)), and Alexander Holm (Salamander Grand Piano) for open SoundFont piano recordings.

The user guide uses the [hugo-book](https://github.com/alex-shpak/hugo-book) theme (MIT) and [Open Sans](https://fonts.google.com/specimen/Open+Sans) fonts ([SIL Open Font License](./docs/hugo/static/fonts/OFL.txt)).

## License

Copyright (c) 2026 [Neomantra Corp](https://www.neomantra.com).

Released under the [MIT License](./LICENSE) (`SPDX-License-Identifier: MIT`). Third-party dependency, C header, and SoundFont sample notices are listed in [`THIRD_PARTY_NOTICES.md`](./THIRD_PARTY_NOTICES.md).

----
Made with :heart: and :fire: by the team behind [Nimble Terminal](https://nimbleterminal.dev).
