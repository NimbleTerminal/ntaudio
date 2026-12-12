---
title: "Clocks, events, and transport"
weight: 20
---

# Clocks, events, and transport

Every layer in `ntaudio` speaks in two zero-allocation, pointer-free value types defined in the root package: **`ntaudio.Event`** and **`ntaudio.ClockSnapshot`** / **`ntaudio.TransportSnapshot`**.

## Fixed 24-byte `Event`

`ntaudio.Event` is a flat 24-byte struct with zero pointers (`reflect.TypeFor[Event]().Size() == 24`), allowing large SPSC ring buffers to hold thousands of scheduled events invisible to Go's garbage collector and wire-encodable in little-endian via `PutWire` / `DecodeEvent`:

| Field | Type | Meaning |
| --- | --- | --- |
| `Frame` | `uint64` | Sample-accurate engine frame timestamp (`48,000 Hz` default) |
| `Value` | `float32` | Continuous parameter payload (gain, pan, emitter XYZ, rolloff) |
| `Target` | `TargetID` (`uint16`) | Destination instrument, channel strip, bus, or spatial emitter |
| `Aux` | `uint16` | 14-bit pitch bend or bank-select flags |
| `Kind` | `EventKind` (`uint8`) | NoteOn, NoteOff, CC, Program, PitchBend, Param, Discontinuity, etc. |
| `Chan` | `uint8` | MIDI channel `0..15` |
| `A`, `B` | `uint8` | Note key / velocity, CC number / value, or parameter ID |

## The master sample `Clock`

The hardware output backend's sample counter is always the single master clock:

- **`NowFrames` (`PlayedFrames`):** Frames consumed at the output ring read head, with smooth monotonic sub-block wall-time interpolation on `LiveClock`.
- **`AudibleFrame` / `AudibleNow()`:** Subtracts both the render-ahead ring depth and the hardware `OutputLatencyFrames` from `NowFrames`. Use `AudibleFrame` whenever driving visual highlights (`scene.SongTap`) or transport UI readouts so visuals align with sound reaching the listener's ears.
- **`SessionEpoch`:** Incremented atomically every time an output session restarts (`Clock.Reset`). Because `Engine.ResetSession()` and `Clock.Reset()` can execute across separate locks during device route changes, `LiveClock` binds each snapshot's monotonic floor and start timestamp to an immutable per-session record, and host runtimes can compare `Engine.SessionEpoch()` against `ClockSnapshot.SessionEpoch` so stale pre-reset frames never delay post-reset notes or parameter changes.

## Lock-free `Transport` and rate resolution

`ntaudio.Transport` publishes musical timeline segments (`TransportSegment`) across threads using a two-slot atomic seqlock (`0 allocs/op` on both `Publish` and `Snapshot`). Evaluating `snap.PositionAtFrame(clk.AudibleFrame())` selects the segment active at `AudibleFrame`, so lookahead segments already scheduled ahead of the ear never jump the reported position early.

`ntaudio` distinguishes live user rate inputs from stored segment state:

- **`ntaudio.ClampRate(rate)`** clamps user-facing faders, CLI flags, and OSC commands to `[MinTransportRate, MaxTransportRate]` (`[0.125, 8.0]`): `0` or negative fader values clamp to `0.125x`, while `NaN` resolves to `1.0x`.
- **`ntaudio.StoredTransportRate(rate)`** resolves zero-initialized or non-positive `Rate` fields inside stored `TransportSnapshot` and `TransportSegment` structs to `1.0x` (and clamps positive values via `ClampRate`), ensuring sequencer event timing, `PositionAtFrame`, and `scene.SongTap` always agree.
