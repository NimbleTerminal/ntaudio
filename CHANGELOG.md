# `ntaudio` CHANGELOG

All notable changes to `nimbleterminal.dev/ntaudio` are documented in this file.

## [0.3.0] - 2027-01-01

### Added

- **`output/miniaudio` `Output.HasDevice()`**: Reports whether playback reaches an audio device. With no audio library to load, as in most containers, `Start` returns `nil` after miniaudio falls back to its null backend and plays nothing, so programs could not tell that sound was off without comparing `Stats().Backend` with `"Null"`. The new guide section "No audio device" covers it.

### Changed

- **Go 1.27**: Requires Go 1.27 or later, up from 1.26.
- **Signed macOS CLI**: The `ntaudio` program for macOS in the release archives is now signed and notarized. A release stops if signing fails.
- **Dependencies**: Requires `nimbleterminal.dev/ntmediabox/pkg/mediabox` v0.8.0, up from v0.3.0. `examples/demos` uses Bubble Tea v2.4.2, Lip Gloss v2.1.2, Booba v0.16.1, `ntpicture` v0.4.0, and `ntnodegraph` v0.3.0.

### Fixed

- **`examples/demos` backend label**: The native demos no longer show `miniaudio (ring)` when there is no audio device.

## [0.2.0] - 2026-12-14

### Added

- **`engine` composite & wrapper node support**: Added `BlockCtx.Slice(start, frames)`, `CompositeSource` (`WrappedSources() []SourceNode`), and `GraphBuilder.RegisterSource(src)` so composite and wrapper `SourceNode`s preserve enclosing `Engine` render-step identity, multi-sub-chunk block caching, and `SwapGraph` attach/detach lifecycle tracking.
- **`examples/demos` (`mixer`) visual node-graph views**: Added live engine topology rendering powered by `nimbleterminal.dev/ntnodegraph` (`v0.2.1`) and `nimbleterminal.dev/ntpicture` (`v0.3.1`), supporting both vector raster rendering (`editor.RenderVector` via Kitty, Sixel, and iTerm2 inline terminal graphics with Unicode half-block fallback) and Unicode box-drawing grid views (`editor.RenderGrid`), toggled interactively with `r` and `g`.

### Changed

- **`engine` reusable `GraphBuilder` & shared strip state**: `GraphBuilder.Build()` now shares caller `*ChannelStrip`, `*EmitterStrip`, `*BusStrip`, and `*StereoStage` pointers across rebuilt graphs while copying topology slices, preserving live `GainRamp` and `PanRamp` state across `SwapGraph` without clicks and allowing a `GraphBuilder` to be reused safely after `Build()`.
- **Documentation & contracts**: Expanded `engine` package docs and the `Live graph swaps` Hugo guide page to specify `Render`-before-`RenderStream` ordering, mid-block `SwapGraph` stream cache continuity, wrapper `BlockCtx` contracts, and detach/reattach event semantics.
- **Studio SoundFont & song fixtures (`examples/demos`)**: Upgraded `examples/demos` dependencies (`ntnodegraph` `v0.2.1`, `ntpicture` `v0.3.1`), tuned Studio SF2 presets (`+5` cents to 12-TET `A4 = 440 Hz` with natural struck-string/tine `DecayVolEnv` and `SustainVolEnv` decay), and spaced half-bar and barline damper pedal (`CC64`) lifts across multiple 64-frame synth blocks so passing tones clear cleanly.

### Fixed

- **`SwapGraph` detach & fan-out reattach cleanup (`engine`)**: Silenced orphaned voices and sustain/sostenuto pedals (`CC64`, `CC66`) when an `InstrumentSource` leaves a `SequencerDriver` fan-out or detaches from the active graph across one or more rendered blocks and later reattaches (including across `SwapGraph(nil)` periods and `SetSequencer` replacements while detached), while dropping past-due pre-detach `NoteOn`s and preserving queued control/program updates, `NoteOff`s, same-tick `AudibleNow` live events, future-scheduled `NoteOn`s, and held voices across zero-chunk swap bounces.
- **Mid-block stream cache & multi-chunk master ramps (`engine`)**: Moved preallocated per-emitter mono stream caches (`streamBank`) and dynamically sized, run-length-coalesced per-chunk master gain/mute ramp records onto `Engine`, preserving stream continuity and exact master gain timing across mid-block `SwapGraph` calls, `SetExternalSpatial` toggles, and `Render` calls spanning more than 64 chunks with zero render-path allocations and zero duplicate `SourceNode.RenderStereo` calls.
- **Block cache & fan-out hardening (`engine`)**: Coalesced duplicate targets in `GraphBuilder.AddSequencerFanout`, prevented panics in `SwapGraph` on non-comparable value-type `SourceNode` wrappers, and tightened `sourceBlockCache` promotion and invalidation across `RenderStream`-first fallbacks, hand-built `BlockCtx` literals, and session rewinds.
- **Live mixer PCM feeder & browser responsiveness (`examples/demos`)**: Anchored the simulated PCM bed feeder (`44.1 kHz` / `48 kHz`) across pauses, startup bursts, and partial writes so buffer fill tracks the `100 ms` jitter target without post-pause over-buffering or clock-drift pinning, and coalesced `ntnodegraph` rasterization asynchronously off synchronous key updates.

## [0.1.0] - 2026-12-12

### Added

- **Core zero-allocation audio packages (`CGO_ENABLED=0`)**:
  - `ntaudio`: Master sample `Clock` (`AudibleNow`, `RenderAheadFrames`), lock-free `Transport` (`TransportSnapshot`), rate helpers, and fixed 24-byte pointer-free little-endian `Event` wire codec.
  - `midi` & `osc`: Hostile-input-bounded Standard MIDI File parser, tempo map, leading-silence trim, live MIDI port adapters (`midi/rtmidi`, `midi/webmidi`), and pure-Go OSC 1.0/1.1 codec + linear-time router over UDP (`osc/udp`) and RFC 6455 WebSocket (`osc/ws`).
  - `seq`: Sample-accurate lookahead sequencer (`100 ms` default horizon), controller/program/RPN chase, cached loop wraps, and multi-producer scheduling.
  - `inst/sf2` & `source/pcm`: Validated SoundFont 2 synthesizer wrapping `go-meltysynth` (`CC64` Sustain, `CC66` Sostenuto chord latching, `CC67` Soft / Una Corda, RPN/NRPN isolation), lock-free SPSC PCM stream resampler (4-point Hermite interpolation, bounded PI clock-drift micro-resampling, unity gain cap, `AudibleMediaTimeGen`), and `source/mediabox` confined-worker wire adapter.
  - `engine`, `engine/spatial`, & `scene`: Zero-allocation preallocated mix graph (`GraphBuilder`, `Engine.SwapGraph`, `SequencerDriver` multi-synth fan-out, per-emitter `RenderStream`, soft limiter, `AtomicMeter`), right-handed ENU equal-power spatial panner, `CityToMetal` snapshots, and `SongTap` / `LiveTapQueue` visual synchronization at `Clock.AudibleNow()`.
  - `input`: Cross-surface microphone `Stream` interface, `PipeToPCM` bridge, zero-prompt `OpenSynthetic` fallback, and immediate privacy-indicator release on `Pause()`.
- **Cross-surface backends & SDK packages**:
  - Desktop: `output/miniaudio` and `input/miniaudio` (vendored `miniaudio.h` `v0.11.26` for CoreAudio, PipeWire, PulseAudio, ALSA, and WASAPI) plus deterministic `output/offline` WAV rendering and the `ntaudio` CLI (`render`, `play`, `inspect`, `osc`).
  - Browser (`@nimbleterminal/ntaudio`): Web Worker WASM runtime (`cmd/ntaudio-wasm`) + `AudioWorklet` (`output/webaudio`, `input/webaudio`) with lock-free `SharedArrayBuffer` transport and automatic `MessagePort` fallback, OPFS SoundFont caching, Web MIDI, and strict TypeScript declarations.
  - Apple (`NTAudio` SwiftPM & 5-slice `NTAudioBridge.xcframework`): C ABI playback and opt-in capture bridges (`output/apple`, `input/apple`) for `visionOS`, `iOS`, and `macOS` (`AVAudioEngine` / `AVAudioEnvironmentNode`, `.playback`-by-default `AVAudioSession` coordinator), plus `examples/ios-sample`.
- **Demos, documentation & attested CI/CD**: Added standalone `examples/demos` Bubble Tea v2 / `booba` terminal & browser gallery (`sequencer`, `spatial`, `mixer`, `synth`, `mic`, browser `player`, and `examples/piano-scene`), Hugo user guide (`docs/hugo`), 9 fuzz targets (`task fuzz-smoke`), and GitHub Actions CI, GitHub Pages, and Sigstore-attested GitHub Release / npmjs OIDC Trusted Publishing workflows.
