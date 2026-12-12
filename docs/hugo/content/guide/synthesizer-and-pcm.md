---
title: "SoundFont synth and PCM sources"
weight: 40
---

# SoundFont synth and PCM sources

Layer 2 (`inst/` and `source/`) turns scheduled `Event`s and decoded media streams into `48,000 Hz` floating-point audio with zero render-path allocations.

## SoundFont 2 synthesizer (`inst/sf2`)

`sf2.Synth` adapts `go-meltysynth` behind `inst.Instrument` with strict input validation and piano-accurate controller semantics:

- **Bounded SF2 parser (`sf2.ParseSoundFont` / `sf2.ReadSoundFontAt`):** Validates RIFF `sfbk` headers, generator/modulator zone indices, sample loop bounds, and RPN pitch-shift headroom before instantiating voices (verified continuously via `FuzzParseAndRenderSF2`).
- **Three piano pedals:**
  - **Sustain (`CC64`):** Holds released keys until pedal lift.
  - **Sostenuto (`CC66`):** Latches only the keys physically held at the instant `CC66` crosses `>= 64`, allowing subsequent staccato melody notes above a sustained bass chord.
  - **Soft / Una Corda (`CC67`):** Scales incoming `NoteOn` velocity for gentler hammer strike and timbre.
- **MIDI 1.0 bank & RPN isolation:** Latches `CC0`/`CC32` bank select until a `ProgramChange` arrives, deselects active RPNs when `CC98`/`CC99` NRPNs are addressed, and implements RP-015 `Reset All Controllers` (`CC121`).
- **64-frame synthesis grid (`SynthBlockFrames = 64`):** `inst.RenderBlockFromRing` drains events aligned to global 64-sample cells (`0, 64, 128, ...`) so offline renders and grid-aligned live callbacks produce bit-identical waveforms regardless of whether the outer callback block is `128`, `256`, or `512` frames.

## Confined-media PCM & drift recovery (`source/pcm` & `source/mediabox`)

Core `ntaudio` never links compressed container/codec libraries (`ffmpeg`, `libmpv`, `libopus`) in-process. External or sandboxed decoders (`ntmediabox` / `ntconfine`, `AVFoundation`, or WebCodecs) feed raw PCM chunks over a bounded boundary into `pcm.Source`:

- **Hostile-feeder safety:** Validates sample rate, channel count, finite float/PCM16 bounds, and generation tokens (`Flush` / seek epochs) before writing into a preallocated SPSC ring.
- **4-point Hermite resampling:** Converts arbitrary source sample rates (`44.1 kHz`, `96 kHz`, etc.) to the engine's `48 kHz` rate with zero allocations.
- **PI clock-drift micro-resampling:** Continuously steers resampling ratio within a bounded `±0.2%` (`±2000 ppm`) window when live network or cross-crystal streams drift relative to the output DAC clock, maintaining target jitter depth without audible pitch steps or clicks.
- **`AudibleMediaTime(clk)`:** Maps the output backend's `AudibleFrame` back to exact media presentation timestamps (`PTS`) so video players (`ntvideo` / `gloss`) lock video frames to audible sound.
