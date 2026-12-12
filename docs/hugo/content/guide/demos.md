---
title: "Demos"
weight: 90
---

# Demos

Every `BoobaTerminal` demo in `examples/demos` (nested module `nimbleterminal.dev/ntaudio/examples/demos`) runs **natively** in your terminal via `output/miniaudio` and **in the browser** (`GOOS=js GOARCH=wasm`) via `BoobaTerminal` + `output/webaudio` with OSC 7501 touch action bars.

Build and serve the complete browser gallery (including this guide at `/docs/` when built with `task build-site`) via:

```sh
task serve-wasm
```

---

## 01 · Lookahead sequencer (`sequencer`)

<img class="poster" src="../../posters/sequencer.svg" alt="Lookahead sequencer demo">

Visualizes `seq.Sequencer`'s `100 ms` (`4,800`-frame) lookahead horizon ahead of `Clock.AudibleNow()`, `scene.SongTap` keyboard/pedal state, rate clamping (`0.125x..8.0x`), tight loop regions, and seamless `ResetSession()` rebasing.

- **Browser:** [Open sequencer demo ↗](../../../sequencer/) · **Native:** `task sequencer`
- **Keys:** `space` play/stop · `[` `]` rate ±0.25x · `1` 1.0x · `,` `.` seek ±2s · `0` rewind · `l` loop region · `p` preset · `r` session reset

## 02 · 3D spatial mixer (`spatial`)

<img class="poster" src="../../posters/spatial.svg" alt="3D spatial mixer demo">

Places three looping stems (Bass Pulse, Rhodes Arp, Choir Pad) on orbiting emitters in right-handed ENU world coordinates (`scene.Coordinator` + `engine/spatial`).

- **Browser:** [Open spatial mixer demo ↗](../../../spatial/) · **Native:** `task spatial`
- **Keys:** `space` toggle orbit · `j` `k` turn head ±15° · `w` `s` walk forward/back · `1` `2` `3` mute stem · `c` center listener

## 03 · Live graph & PCM mixer (`mixer`)

<img class="poster" src="../../posters/mixer.svg" alt="Live graph and PCM mixer demo">

Hot-swaps three `engine.Graph` topologies (`Engine.SwapGraph`) across surviving `InstrumentSource`s driven in lockstep by `engine.SequencerDriver`, mixed alongside a 44.1 kHz → 48 kHz Hermite-resampled `pcm.Source` bed with live `AudibleMediaTimeGen`, PI drift hold, and seek-generation `Flush`.

- **Browser:** [Open live mixer demo ↗](../../../mixer/) · **Native:** `task mixer`
- **Keys:** `p` SwapGraph · `space` play/pause · `m` chord stab · `f` PCM seek flush · `[` `]` sequencer rate · `-` `=` master gain

## 04 · Polyphonic synth lab (`synth`)

<img class="poster" src="../../posters/synth.svg" alt="Polyphonic synth lab demo">

Playable SoundFont 2 instrument lab demonstrating Sustain (`CC64`), Sostenuto chord latching (`CC66`), Soft / Una Corda (`CC67`), 14-bit pitch bend, and sample-accurate 16-note arpeggio bursts.

- **Browser:** [Open synth lab demo ↗](../../../synth/) · **Native:** `task synth`
- **Keys:** `a..k` & `w e t y u` play `C4..C5` · `z x v n m` bass · `c` jazz chord · `b` arp burst · `1` `2` `3` pedals · `[` `]` `0` bend · `p` preset · `esc` panic

## 05 · Microphone & input lab (`mic`)

<img class="poster" src="../../posters/mic.svg" alt="Microphone and input lab demo">

Starts safely on `input.OpenSynthetic(..., input.SynthVoiceFormant)` with zero permission prompts, and switches live to hardware microphone capture (`input/miniaudio` natively or `input/webaudio` in the browser) bridged via `input.PipeToPCM` into a live-swappable 3D spatial emitter with real-time oscilloscope and immediate OS/browser indicator release on `Pause()`.

- **Browser:** [Open mic lab demo ↗](../../../mic/) · **Native:** `task mic`
- **Keys:** `c` toggle live mic / synthetic · `p` pause/resume (indicator off) · `m` monitor mute/unmute · `o` 3D ENU spatial orbit · `s` synthetic wave · `e` echo-cancel hint · `-` `=` monitor gain

## 06 · Web Worker player (`/player`) & 07 · 3D spatial piano (`/piano`)

<img class="poster" src="../../posters/piano.svg" alt="3D spatial piano scene">

Standalone HTML/Canvas demos powered by the `@nimbleterminal/ntaudio` TypeScript ESM package (`createNtAudio`) running `cmd/ntaudio-wasm` in a dedicated Web Worker:

- **[Web Worker player ↗](../../../player/):** Upload any local `.sf2` or `.mid`, inspect `SharedArrayBuffer` vs `MessagePort` latency telemetry, scrub, loop, and play the 88-key canvas.
- **[3D spatial piano ↗](../../../piano/):** Orbit and turn your head (`Shift`+drag) around a 3D 88-key piano with `< 1` frame visual key sync and optional `ntaudio osc-bridge` WebSocket OSC control.
