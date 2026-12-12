---
title: "ntaudio"
type: docs
bookToC: false
---

# ntaudio

A real-time audio engine, SoundFont 2 synthesizer, sample-accurate MIDI/OSC sequencer, 3D spatial mixer, and confined-media PCM sink for Go — running identical zero-allocation synthesis across native desktop, browser WebAssembly, Apple devices (`visionOS` and `iOS`), and offline WAV rendering.

<img class="poster" src="posters/mixer.svg" alt="Live engine graph connecting SequencerDriver multi-synth fan-out and a 44.1 kHz to 48 kHz Hermite-resampled PCM bed into submix and master buses">

[**Try the demos in your browser →**](../) Every interactive TUI demo in the gallery is the same Go program you can run natively in a terminal, compiled to WebAssembly inside `BoobaTerminal` + `WebAudio`.

## A first look

```go
font, _ := sf2.ReadSoundFontFile("piano.sf2")
song, _ := midi.ReadFile("song.mid")

synth, _ := sf2.NewSynth(font, sf2.DefaultSynthConfig())
renderer := offline.NewSongRenderer(song.WithoutLeadingSilence(), synth, seq.Config{
    SampleRate: ntaudio.SampleRate,
})
renderer.Sequencer().Play()

out := miniaudio.New() // or webaudio.New(...), apple, or offline.New()
_ = out.Start(renderer, output.Config{SampleRate: ntaudio.SampleRate})
```

[Getting started](guide/getting-started/) turns that into complete offline and live programs.

## What it does

- **Zero-allocation render path:** Inside `Render` and `RenderStream`, Layers 1–3 perform zero heap allocations (`0 B/op`, `0 allocs/op`), zero mutex locks, zero channel ops, zero syscalls, and zero `unsafe`.
- **Go off the platform audio thread:** A dedicated Go render-ahead pump (`output/internal/pump`) fills a lock-free SPSC ring in C memory or `SharedArrayBuffer` (with automatic `MessagePort` fallback when `COOP`/`COEP` headers are absent), while a tiny non-Go callback copies frames, counts underruns, and advances the master sample clock.
- **Sample-accurate lookahead sequencing:** `seq.Sequencer` schedules SMF events across a configurable lookahead horizon (`4,800` frames = `100 ms` default), chases controllers/programs/pedals on seek and resume, caches loop-start chase snapshots, and coordinates lock-free `TransportSnapshot` timelines.
- **SoundFont 2 & confined PCM sources:** `inst/sf2` wraps `go-meltysynth` with true Sustain (`CC64`), Sostenuto (`CC66`), Soft / Una Corda (`CC67`), RPN/NRPN isolation, and 64-frame synthesis grid alignment; `source/pcm` and `source/mediabox` provide untrusted-feeder-safe Hermite resampling and PI clock-drift micro-resampling.
- **3D spatial mixing & scene coordination:** `engine/spatial` and `scene` compute `float64` camera-relative ENU emitter coordinates (plugging into `NT3D` via `NodePositioner`), equal-power azimuth panning, inverse-distance attenuation, `CityToMetal` snapshots for Apple `AVAudioEnvironmentNode`, and `SongTap` visual event taps synchronized to `Clock.AudibleNow()`.
- **Glitch-free live graph swaps:** `engine.GraphBuilder` preallocates mix topologies off-thread and swaps them into `Engine` with a single atomic pointer store (`Engine.SwapGraph`), preserving active synth voices, sequencer phase, PCM jitter buffers, and smoothed gain/pan ramps.

## Where to look

- **[Guide](guide/)**: from your first program through clocks, sequencing, synthesis, spatial mixing, live graph swaps, and platform backends.
- **[Demos](guide/demos/)**: what each interactive `BoobaTerminal` and web demo shows, and how to run it locally or in a browser.
- **API reference**: every exported type and function is documented in source; inspect with `go doc nimbleterminal.dev/ntaudio`.

## Source

Copyright Neomantra Corp. Source and documentation live in the [`ntaudio` repository](https://github.com/NimbleTerminal/ntaudio).
