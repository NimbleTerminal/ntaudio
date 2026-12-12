---
title: "MIDI, OSC, and CLI tools"
weight: 80
---

# MIDI, OSC, and CLI tools

## Standard MIDI Files & live MIDI (`midi/`)

`midi.Parse` and `midi.Read` decode Format 0 and Format 1 SMF files within strict memory and event-count limits (fuzz-tested via `FuzzParseSMF`):

- **Tempo & DAW bar offsets:** Seeds `tick 0` at `120 BPM` (`500,000 µs/QN`) per MIDI 1.0 even when DAW exports place their first `MetaTempo` partway down an arrangement timeline, and normalizes `NoteOn(vel=0)` to `EventNoteOff`.
- **`WithoutLeadingSilence()`:** Strips empty leading bars prior to the first musical event while preserving exact inter-note timing.
- **Live MIDI ports:** `midi.Driver` provides a uniform interface across `midi/rtmidi` (optional `-tags ntaudio_rtmidi` desktop C backend), `midi/webmidi` (browser Web MIDI API), and `midi.LoopbackDriver` (deterministic testing and virtual ports).

## Pure-Go OSC 1.0 / 1.1 (`osc/`)

`osc` implements zero-dependency OSC encoding/decoding, NTP timetags, linear-time wildcard pattern matching (`*`, `?`, `[a-z]`, `{foo,bar}` — guaranteed `O(N)` with zero backtracking), `osc/udp` servers/clients, and `osc/ws` RFC 6455 WebSocket transport.

Loopback (`127.0.0.1`) is enforced by default on UDP and WebSocket listeners unless `AllowLAN: true` is explicitly configured.

## The `ntaudio` CLI (`cmd/ntaudio`)

Build the CLI with `task build` (`./dist/ntaudio`):

```sh
# 1. Deterministic offline MIDI -> WAV render:
./dist/ntaudio render song.mid --sf2 piano.sf2 --trim-silence -o out.wav

# 2. Interactive terminal player with live meters + UDP OSC listener:
./dist/ntaudio play song.mid --sf2 piano.sf2 --trim-silence --osc 127.0.0.1:9000

# 3. Bidirectional UDP <-> WebSocket OSC bridge (connects desktop OSC tools to browser scenes):
./dist/ntaudio osc-bridge --udp 127.0.0.1:9000 --ws 127.0.0.1:9080

# 4. Live OSC packet inspector:
./dist/ntaudio osc-monitor --udp 127.0.0.1:9000

# 5. Enumerate microphones or record/meter live audio capture:
./dist/ntaudio mic --list
./dist/ntaudio mic -o voice.wav --duration 5s
```
