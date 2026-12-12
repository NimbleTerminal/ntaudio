---
title: "Live graph swaps"
weight: 60
---

# Live graph swaps

`ntaudio/engine` separates **off-thread topology compilation** (`engine.GraphBuilder`) from **real-time block evaluation** (`Engine.Render` and `Engine.RenderStream`). Because every scratch buffer is preallocated inside `*engine.Graph` at `Build()` time, you can hot-swap arbitrarily rewired routing graphs on a live engine with a single atomic pointer store and zero audio dropouts.

<img class="poster" src="../../posters/mixer.svg" alt="Live engine graph connecting SequencerDriver multi-synth fan-out and a 44.1 kHz to 48 kHz Hermite-resampled PCM bed into submix and master buses">

## Preserving live sources across `Engine.SwapGraph`

Hold stateful source and meter instances in your host controller (or higher-level graph runtime such as `nimbleterminal.dev/nebula`) and pass the surviving pointers into each `GraphBuilder`:

| Reusable Component | Preserved State Across `SwapGraph` |
| --- | --- |
| `*engine.InstrumentSource` | Active `sf2.Synth` voices, 16-channel MIDI controllers, sustain/sostenuto pedals, and queued live events |
| `*engine.SequencerDriver` | Single `*seq.Sequencer` cursor + lookahead ring fanned out in lockstep to multiple `InstrumentSource`s |
| `*engine.PCMSourceNode` | Lock-free `*pcm.Source` ring buffer, Hermite resampler history, PI clock-drift state, and `AudibleMediaTime` PTS ring |
| `*engine.StereoStage` | Continuous `GainRamp` and `PanRamp` state across bus inserts |
| `*engine.AtomicMeter` | Lock-free Peak and RMS telemetry readouts for UI and OSC |

## Example: hot-swapping single-synth to dual-synth stereo split

```go
gb := engine.NewGraphBuilder(engine.DefaultMaxBlockFrames)
gb.SetMasterRamp(masterID, prevGain, targetGain, masterMeter)

synthBus := gb.AddBus(synthBusID, "synths", 0.90, synthMeter)
pcmBus := gb.AddBus(pcmBusID, "pcm-bed", 0.55, pcmMeter)

// Lockstep MIDI fan-out from one SequencerDriver to two InstrumentSources:
gb.AddSequencerFanout(driver, []*engine.InstrumentSource{syGrand, syTine})
gb.AddChannel(101, syGrand, synthBus, 0.85, -0.65, nil)
gb.AddChannel(102, syTine, synthBus, 0.80, +0.65, nil)
gb.AddChannel(201, pcmNode, pcmBus, 1.0, 0.0, nil)

// Installed in one atomic store — takes effect on the next render block:
eng.SwapGraph(gb.Build())
```

When `syTine` joins `driver`'s fan-out list mid-song, `SequencerDriver` automatically calls `sq.EmitChaseAtFrame` so the newly added synth inherits the current program, bank, pitch bend, and controller state before its first note sounds.

## Parameter automation without rebuilding the graph

Scalar parameter changes (`ParamGain`, `ParamPan`, `ParamMute`, emitter XYZ/attenuation, and listener pose) never require a `SwapGraph` call: push a 24-byte `ntaudio.ParamEvent` onto an attached SPSC producer ring (`eng.AttachProducer(ring)`), and `Engine` ramps the parameter smoothly across the block with zero zipper noise.
