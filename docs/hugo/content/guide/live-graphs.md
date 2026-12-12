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

## Block evaluation and swap contracts

- **`Render` then `RenderStream` ordering:** Hosts rendering both stereo master and per-emitter streams (such as `output/internal/pump`) should call `Engine.Render(start, left, right)` before `Engine.RenderStream(id, start, mono)` for each block `[start, start+n)`. `Render` dispatches queued events, steps `SequencerDriver` fan-outs, advances smoothed gain ramps, and populates `Engine`'s per-stream mono cache so every `SourceNode` (built-in or custom) is evaluated once per block. Calling `RenderStream` standalone or ahead of `Render` evaluates the emitter's `SourceNode` directly with current non-advancing gain snapshots and is not supported for `SequencerDriver` fan-out targets (whose sequenced events are delivered during `Engine.Render`); non-fanout `InstrumentSource` and `PCMSourceNode` emitters share that fallback block with an immediately following `Engine.Render` in the same session.
- **Mid-block `SwapGraph` stream continuity:** `Engine` retains the rendered per-stream mono cache across `SwapGraph(next)`. If a topology swap completes between `Render(start, ...)` and `RenderStream(id, start, ...)`, any emitter whose `(StreamID, SourceNode)` survives into `next` (and remains routed in `ExternalSpatial` mode) is served from the just-rendered mono cache with zero duplicate `SourceNode.RenderStereo` calls and with the exact `PreGain` ramp applied during `Render`. Emitters removed or unrouted in `next` immediately output silence.
- **Wrapper `SourceNode`s and `BlockCtx`:** Composite or wrapper `SourceNode`s inside an `Engine` graph should forward `ctx` or derive sub-blocks via `ctx.Slice(subStart, subFrames)` — and implement `engine.CompositeSource` (or register inner nodes with `GraphBuilder.RegisterSource`) — so enclosing `Engine` render-step tracking, multi-sub-chunk block caching, `SequencerDriver` fan-out tracking, and `SwapGraph` detach/reattach cleanup apply seamlessly. Hand-built `engine.BlockCtx{Start, Frames}` literals carry no `Engine` step identity and cache only the single most recently rendered exact `(Start, Frames)` block (sharing full-block evaluations with direct strips in the same chunk); inner sources rendered with literal contexts receive `SwapGraph` detach/reattach cleanup only when exposed to the graph via `CompositeSource` or `GraphBuilder.RegisterSource`, and unexposed inner sources called with literal contexts receive no `Engine` detach or fan-out tracking.
- **Detach and reattach event semantics:** When an `InstrumentSource` leaves the active graph across one or more rendered chunks and later reattaches, orphaned voices and sustain/sostenuto pedals are silenced and past-due pre-detach `NoteOn`s (`Frame < reattachStart`) are dropped rather than rebased late, while queued `ProgramEvent`s, controllers, `NoteOff`s, and future-scheduled notes (`Frame >= reattachStart`) remain queued and fire on schedule.
