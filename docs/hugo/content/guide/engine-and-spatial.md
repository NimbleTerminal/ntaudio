---
title: "Engine, spatial mixer, and scene"
weight: 50
---

# Engine, spatial mixer, and scene

Layer 3 (`engine/`, `engine/spatial/`, and `scene/`) mixes stereo channels and 3D world-space emitters through buses and a soft master limiter.

## Atomic mix graphs (`engine`)

Build a `*engine.Graph` off the render thread with `engine.NewGraphBuilder` and swap it atomically into a running `*engine.Engine` via `eng.SwapGraph(next)`:

```go
eng := engine.New(engine.Config{SampleRate: ntaudio.SampleRate})

gb := engine.NewGraphBuilder(engine.DefaultMaxBlockFrames)
synthSrc := engine.NewInstrumentSource(1, synth, sq)
gb.AddEmitter(10, 1, synthSrc, 0, spatial.EmitterParams{
	Pos:     [3]float32{0, 2.8, 0},
	Gain:    1.0,
	RefDist: 1.5,
	MaxDist: 40.0,
	Rolloff: 1.0,
}, &engine.AtomicMeter{})

eng.SwapGraph(gb.Build())
```

- **Zero-click parameter ramps:** Gain (`GainRamp`), stereo pan (`PanRamp`), and spatial azimuth gains interpolate linearly across blocks so parameter jumps never zipper or click.
- **Dual stereo + per-emitter stream rendering:** `Render` mixes the full stereo master (with soft limiting and `AtomicMeter` telemetry), while `RenderStream(streamID, start, mono)` serves pre-spatialized mono emitter streams from `Engine`'s preallocated stream cache with zero duplicate synthesis — used on `visionOS` and `iOS` when Apple's `.systemSpatialized` `AVAudioEnvironmentNode` spatializes each emitter in hardware HRTF. Call `Render(start, left, right)` before `RenderStream(id, start, mono)` each callback cycle (see [Live graph swaps](../live-graphs/#block-evaluation-and-swap-contracts)).

## Scene coordination & visual taps (`scene`)

`scene.Coordinator` synchronizes 3D scenes (including `NT3D` via `NodePositioner` duck typing and `visionOS` apps via Metal/ARKit) and 2D UIs to `engine.Engine` without coupling to any renderer or output backend:

- **Geographic `float64` precision:** Subtracts the listener's `WorldEye` (`[3]float64` ENU/UTM meters) from each emitter's `WorldPos` in `float64` **before** casting relative offsets to `float32` `EventParam` updates, eliminating floating-point jitter at city or planetary coordinates.
- **`CityToMetal` coordinate conversion:** Converts right-handed Z-up ENU `(X east, Y north, Z up)` into Metal / ARKit / `AVAudioEnvironmentNode` right-handed Y-up `(X, Z, -Y)` via `MetalEmitterSnapshot`.
- **Audible-time visual taps (`SongTap` & `LiveTapQueue`):** Evaluates sequenced SMF events and live MIDI note/pedal events against `Clock.AudibleFrame()`, driving 88-key + 3-pedal visual state (`KeyboardVisualState`) within `< 1` display frame of sound reaching the listener's ears — surviving seeks, stops, rate changes, and loop wraps without stuck keys.
