---
title: "Lookahead sequencer"
weight: 30
---

# Lookahead sequencer

`seq.Sequencer` schedules immutable `*midi.File` timelines onto sample-accurate engine frames with zero heap allocations on `AdvanceToRing` / `AdvanceSlice`.

## Lookahead scheduling

By default, `Sequencer` schedules **`LookaheadFrames = 4,800`** (`100 ms` at `48 kHz`) ahead of the current render block:

```go
sq := seq.New(song, seq.Config{
	SampleRate:      ntaudio.SampleRate,
	LookaheadFrames: 4800,
	Target:          synthTarget,
})
sq.SetLoop(2*time.Second, 6*time.Second, true)
sq.Play()
```

In each audio block `[blockStart, blockEnd)`, the sequencer advances events up to `blockEnd + LookaheadFrames`, stamping exact sample frames across rate changes and loop wraps without block-size jitter.

## Controller, program, and pedal chase

Jumping into the middle of a MIDI recording via `Seek(pos)` or resuming after `Stop()` must never leave instruments on the wrong preset, pitch-bend range, or pedal state:

- **Seek chase:** Reconstructs per-channel Bank (`CC0`/`CC32`), `ProgramChange`, volume/pan/expression CCs, RPN pitch-bend sensitivity / fine / coarse tune, pitch bend, and pedal states (`CC64`, `CC66`, `CC67`) strictly prior to the target position, preceded by `EventDiscontinuity`.
- **Cached loop-start chase:** Precomputes and caches the controller state at `LoopStart` so tight loops (down to `MinLoopDuration = 2 ms`) wrap across iterations without rescanning the song on the audio thread.
- **Session rebase (`ResetSessionAt`):** When an output backend restarts its sample clock at frame `0`, `Sequencer` collapses unrendered lookahead segments back onto the rendered session end frame, preserves the exact boundary event cursor, and re-chases active channel state at frame `0` of the new session.

## Stop and seek boundary behaviour

Once lookahead has pushed a `NoteOn` into the downstream SPSC event ring, that event cannot be retracted:

- An immediate `Stop()` or `Seek()` takes effect at `atFrame = max(blockStart, lastEmittedFrame)` — up to one lookahead window (`100 ms` by default) after `blockStart`. Notes already queued in that window sound until `atFrame` (or produce a brief zero-length release blip when `atFrame` lands on their onset frame).
- Resuming after `Stop()` rewinds the event cursor to the stop boundary so every note at or after the stop position replays cleanly rather than being dropped.
- When a control-segment stop (`SetControlTransport`) arrives after lookahead has already passed its requested frame, the sequencer's own transport position advances to the release frame and then snaps back to the requested stop position, replaying those lookahead notes on resume.
