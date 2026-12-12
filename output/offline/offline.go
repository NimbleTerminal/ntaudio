// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

// Package offline implements a deterministic virtual-clock Output backend,
// zero-allocation SongRenderer, and bounded RIFF WAVE reader/writer for
// headless rendering and cross-surface parity tests.
package offline

import (
	"errors"
	"fmt"
	"sync"

	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/inst"
	"nimbleterminal.dev/ntaudio/internal/ring"
	"nimbleterminal.dev/ntaudio/midi"
	"nimbleterminal.dev/ntaudio/output"
	"nimbleterminal.dev/ntaudio/seq"
)

var (
	ErrAlreadyStarted     = errors.New("offline: output already started")
	ErrNotStarted         = errors.New("offline: output not started")
	ErrNilRenderer        = errors.New("offline: nil Renderer")
	ErrSampleRateMismatch = errors.New("offline: sample rate mismatch between instrument/renderer and output")
)

// Output drives a Renderer deterministically on a VirtualClock without opening
// any OS audio device.
type Output struct {
	mu       sync.Mutex
	started  bool
	cfg      output.Config
	renderer output.Renderer
	clock    *ntaudio.VirtualClock
	left     []float32
	right    []float32
}

// New creates an unstarted offline Output.
func New() *Output {
	return &Output{
		clock: ntaudio.NewVirtualClock(ntaudio.SampleRate),
	}
}

func (o *Output) Start(r output.Renderer, cfg output.Config) error {
	if r == nil {
		return ErrNilRenderer
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.started {
		return ErrAlreadyStarted
	}
	cfg = cfg.WithDefaults()
	if srp, ok := r.(output.SampleRateProvider); ok {
		if rRate := srp.SampleRate(); rRate > 0 && rRate != cfg.SampleRate {
			return fmt.Errorf("%w: renderer=%d output=%d", ErrSampleRateMismatch, rRate, cfg.SampleRate)
		}
	}
	if sr, ok := r.(*SongRenderer); ok && sr.inst != nil {
		if iRate := sr.inst.SampleRate(); iRate > 0 && iRate != cfg.SampleRate {
			return fmt.Errorf("%w: instrument=%d output=%d", ErrSampleRateMismatch, iRate, cfg.SampleRate)
		}
	}
	if ss, ok := r.(output.SessionStarter); ok {
		ss.ResetSession()
	}
	o.cfg = cfg
	o.renderer = r
	o.clock.Reset(cfg.SampleRate)
	o.left = make([]float32, cfg.PeriodFrames)
	o.right = make([]float32, cfg.PeriodFrames)
	o.started = true
	return nil
}

func (o *Output) Stop() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.started = false
	o.renderer = nil
	return nil
}

func (o *Output) Clock() ntaudio.Clock {
	return o.clock
}

func (o *Output) SampleRate() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.cfg.SampleRate <= 0 {
		return ntaudio.SampleRate
	}
	return o.cfg.SampleRate
}

// Step renders into caller-supplied stereo buffers left and right and advances
// the VirtualClock by len(left) frames with zero allocations.
func (o *Output) Step(left, right []float32) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if !o.started || o.renderer == nil {
		return ErrNotStarted
	}
	n := len(left)
	if len(right) < n {
		n = len(right)
	}
	if n == 0 {
		return nil
	}
	start := o.clock.PlayedFrames()
	o.renderer.Render(start, left[:n], right[:n])
	o.clock.Advance(uint64(n))
	return nil
}

// SongRenderer connects a *seq.Sequencer, optional live SPSC Event producers
// (OSC routers, live MIDI ports), and an inst.Instrument into an output.Renderer
// with zero heap allocations on Render.
type SongRenderer struct {
	seq    *seq.Sequencer
	inst   inst.Instrument
	events *ring.SPSC[ntaudio.Event]
	live   *ring.EventMerger
}

// DefaultEventRingCapacity is the default SPSC Event capacity inside SongRenderer.
const DefaultEventRingCapacity = 8192

// NewSongRenderer constructs a SongRenderer for song and instrument.
func NewSongRenderer(song *midi.File, instrument inst.Instrument, seqCfg seq.Config) *SongRenderer {
	if seqCfg.SampleRate <= 0 && instrument != nil && instrument.SampleRate() > 0 {
		seqCfg.SampleRate = instrument.SampleRate()
	}
	s := seq.New(song, seqCfg)
	return &SongRenderer{
		seq:    s,
		inst:   instrument,
		events: ring.New[ntaudio.Event](DefaultEventRingCapacity),
		live:   ring.NewEventMerger(ring.DefaultMergerHeapCap),
	}
}

// AddProducer allocates and attaches a dedicated single-producer SPSC Event ring
// for live MIDI or OSC events. Safe to call concurrently with active playback.
func (r *SongRenderer) AddProducer(capacity int) *ring.SPSC[ntaudio.Event] {
	return r.live.AddProducer(capacity)
}

// AttachProducer registers an existing SPSC Event ring with the SongRenderer.
func (r *SongRenderer) AttachProducer(p *ring.SPSC[ntaudio.Event]) {
	r.live.AttachProducer(p)
}

// RemoveProducer detaches p from the SongRenderer.
func (r *SongRenderer) RemoveProducer(p *ring.SPSC[ntaudio.Event]) {
	r.live.RemoveProducer(p)
}

// SampleRate returns the SongRenderer's configured sample rate in Hz.
func (r *SongRenderer) SampleRate() int {
	return r.seq.SampleRate()
}

// ResetSession drains stale pre-scheduled events, resets the instrument to
// power-on state, and rebases the sequencer's frame timeline to 0 when an
// Output starts a fresh sample-clock session.
func (r *SongRenderer) ResetSession() {
	r.events.Drain()
	if r.live != nil {
		r.live.Reset()
	}
	if r.inst != nil {
		r.inst.Reset()
	}
	r.seq.ResetSession()
}

// Sequencer returns the underlying *seq.Sequencer for transport control.
func (r *SongRenderer) Sequencer() *seq.Sequencer {
	return r.seq
}

// Render advances the sequencer lookahead window and renders frames
// [start, start+len(left)) with zero heap allocations.
func (r *SongRenderer) Render(start uint64, left, right []float32) {
	n := len(left)
	if len(right) < n {
		n = len(right)
	}
	if n == 0 {
		return
	}
	end := start + uint64(n)
	// Ensure sequencer schedules through the end of the global 64-frame quantum
	// containing end-1 so RenderBlockFromRing stays bit-identical across block sizes.
	gridEnd := ((end + ntaudio.SynthBlockFrames - 1) / ntaudio.SynthBlockFrames) * ntaudio.SynthBlockFrames
	r.seq.AdvanceToRing(start, gridEnd, r.events)
	inst.RenderBlockFromRingAndMerger(r.inst, start, r.events, r.live, left[:n], right[:n])
}

// RenderStream clears mono in standalone SongRenderer mode (spatial emitters
// are provided by engine.Engine in Phase 4).
func (r *SongRenderer) RenderStream(_ ntaudio.StreamID, _ uint64, mono []float32) {
	clear(mono)
}
