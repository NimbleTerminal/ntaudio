// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package ntaudio

import (
	"math"
	"runtime"
	"sync/atomic"
	"time"
)

const (
	// MinTransportRate is the lowest supported playback rate multiplier.
	MinTransportRate = 0.125
	// MaxTransportRate is the highest supported playback rate multiplier.
	MaxTransportRate = 8.0
	// MinLoopDuration is the shortest valid loop span [LoopStart, LoopEnd).
	MinLoopDuration = time.Millisecond
	// MaxTransportSegments is the number of timeline segments retained across
	// lookahead + render-ahead latency. When full under rapid automation, interior
	// segments are coalesced so Segments[0] (covering AudibleFrame) is never evicted.
	MaxTransportSegments = 32
)

// TransportCmd is a fixed-size, pointer-free command passed from control callers
// to the sequencer/engine without locks or allocations.
type TransportCmd struct {
	Action      TransportAction
	PositionNs  int64
	LoopStartNs int64
	LoopEndNs   int64
	LoopEnabled bool
	Rate        float64
}

// TransportSegment describes a contiguous musical timeline anchor starting at StartFrame.
type TransportSegment struct {
	Playing        bool
	LoopEnabled    bool
	ExplicitSeek   bool
	Finished       bool
	AutoHalted     bool
	HasBoundaryIdx bool
	BoundaryIdx    int
	CmdID          uint64
	StartFrame     uint64
	StartPos       time.Duration
	EndPos         time.Duration // > 0 clamps non-looping song playback at song Duration
	LoopStart      time.Duration
	LoopEnd        time.Duration
	Rate           float64
	SeekEpoch      uint64        // monotonic counter incremented only on explicit Seek or replay-from-end rewind
	EpochStartPos  time.Duration // initial media position where SeekEpoch began
	EpochProgress  time.Duration // cumulative musical duration elapsed in SeekEpoch prior to StartFrame
	EpochLoopPass  uint64        // cumulative loop wraps completed in SeekEpoch prior to StartFrame
}

// TransportFrameState holds the evaluated musical position, cumulative progress
// within SeekEpoch, and completed loop-pass count at a given engine frame.
type TransportFrameState struct {
	Segment       TransportSegment
	Position      time.Duration
	EpochProgress time.Duration
	LoopPass      uint64
}

// TransportSnapshot represents the published musical transport state across
// recent and lookahead-scheduled segments, allowing control/UI threads to
// evaluate audible media position lock-free against Clock.AudibleFrame() without
// snapping early when a loop wrap or rate change is scheduled ahead of the speakers.
type TransportSnapshot struct {
	Playing      bool
	Finished     bool
	AnchorFrame  uint64
	AnchorPos    time.Duration
	LoopStart    time.Duration
	LoopEnd      time.Duration
	LoopEnabled  bool
	Rate         float64
	SampleRate   int
	SegmentCount int
	Segments     [MaxTransportSegments]TransportSegment
}

// ActiveSegmentAtFrame returns the TransportSegment active at engineFrame.
func (s TransportSnapshot) ActiveSegmentAtFrame(engineFrame uint64) TransportSegment {
	if s.SegmentCount > 0 {
		n := s.SegmentCount
		if n > MaxTransportSegments {
			n = MaxTransportSegments
		}
		seg := s.Segments[0]
		if engineFrame < seg.StartFrame {
			return seg
		}
		for i := 1; i < n; i++ {
			if s.Segments[i].StartFrame <= engineFrame {
				seg = s.Segments[i]
			} else {
				break
			}
		}
		return seg
	}
	return TransportSegment{
		Playing:     s.Playing,
		LoopEnabled: s.LoopEnabled,
		StartFrame:  s.AnchorFrame,
		StartPos:    s.AnchorPos,
		LoopStart:   s.LoopStart,
		LoopEnd:     s.LoopEnd,
		Rate:        s.Rate,
		SeekEpoch:   1,
	}
}

// StateAtFrame computes the active segment, musical media position, cumulative
// SeekEpoch progress, and loop-pass count at engineFrame.
func (s TransportSnapshot) StateAtFrame(engineFrame uint64) TransportFrameState {
	seg := s.ActiveSegmentAtFrame(engineFrame)
	if seg.SeekEpoch == 0 {
		seg.SeekEpoch = 1
	}
	if s.SegmentCount > 0 && engineFrame < seg.StartFrame {
		preSeg := seg
		preSeg.Playing = false
		return TransportFrameState{
			Segment:       preSeg,
			Position:      seg.StartPos,
			EpochProgress: seg.EpochProgress,
			LoopPass:      seg.EpochLoopPass,
		}
	}
	pos, prog, pass := evalSegmentState(seg, s.SampleRate, engineFrame)
	return TransportFrameState{
		Segment:       seg,
		Position:      pos,
		EpochProgress: prog,
		LoopPass:      pass,
	}
}

// PositionAtFrame computes the musical media position at engineFrame.
// When SegmentCount > 0, it selects the segment active at engineFrame so lookahead
// anchors scheduled at future frames do not affect earlier audible frames.
// Loop wrapping applies only when the active segment started strictly before LoopEnd.
func (s TransportSnapshot) PositionAtFrame(engineFrame uint64) time.Duration {
	return s.StateAtFrame(engineFrame).Position
}

func evalSegmentState(seg TransportSegment, sampleRate int, engineFrame uint64) (time.Duration, time.Duration, uint64) {
	if !seg.Playing || sampleRate <= 0 || engineFrame <= seg.StartFrame {
		return seg.StartPos, seg.EpochProgress, seg.EpochLoopPass
	}
	df := engineFrame - seg.StartFrame
	rate := StoredTransportRate(seg.Rate)
	deltaNs := int64(math.Round(float64(df) * 1e9 * rate / float64(sampleRate)))
	if deltaNs < 0 {
		deltaNs = 0
	}
	pos := seg.StartPos + time.Duration(deltaNs)
	if seg.LoopEnabled && seg.LoopEnd-seg.LoopStart >= MinLoopDuration && seg.StartPos < seg.LoopEnd {
		if pos >= seg.LoopEnd {
			span := seg.LoopEnd - seg.LoopStart
			wraps := uint64((pos - seg.LoopStart) / span)
			pos = seg.LoopStart + (pos-seg.LoopStart)%span
			return pos, seg.EpochProgress + time.Duration(deltaNs), seg.EpochLoopPass + wraps
		}
		return pos, seg.EpochProgress + time.Duration(deltaNs), seg.EpochLoopPass
	}
	if seg.EndPos > 0 && seg.StartPos <= seg.EndPos && pos > seg.EndPos {
		clampedDelta := seg.EndPos - seg.StartPos
		return seg.EndPos, seg.EpochProgress + clampedDelta, seg.EpochLoopPass
	}
	return pos, seg.EpochProgress + time.Duration(deltaNs), seg.EpochLoopPass
}

type atomicTransportSegment struct {
	flags           atomic.Uint32 // bit 0: Playing, bit 1: LoopEnabled, bit 2: ExplicitSeek, bit 3: Finished, bit 4: HasBoundaryIdx, bit 5: AutoHalted
	cmdID           atomic.Uint64
	startFrame      atomic.Uint64
	startPosNs      atomic.Int64
	endPosNs        atomic.Int64
	loopStartNs     atomic.Int64
	loopEndNs       atomic.Int64
	rateBits        atomic.Uint64
	seekEpoch       atomic.Uint64
	epochStartPosNs atomic.Int64
	epochProgressNs atomic.Int64
	epochLoopPass   atomic.Uint64
	boundaryIdx     atomic.Int64
}

func (a *atomicTransportSegment) store(seg TransportSegment) {
	var flags uint32
	if seg.Playing {
		flags |= 1
	}
	if seg.LoopEnabled {
		flags |= 2
	}
	if seg.ExplicitSeek {
		flags |= 4
	}
	if seg.Finished {
		flags |= 8
	}
	if seg.HasBoundaryIdx {
		flags |= 16
	}
	if seg.AutoHalted {
		flags |= 32
	}
	a.flags.Store(flags)
	a.cmdID.Store(seg.CmdID)
	a.startFrame.Store(seg.StartFrame)
	a.startPosNs.Store(int64(seg.StartPos))
	a.endPosNs.Store(int64(seg.EndPos))
	a.loopStartNs.Store(int64(seg.LoopStart))
	a.loopEndNs.Store(int64(seg.LoopEnd))
	a.rateBits.Store(math.Float64bits(seg.Rate))
	a.seekEpoch.Store(seg.SeekEpoch)
	a.epochStartPosNs.Store(int64(seg.EpochStartPos))
	a.epochProgressNs.Store(int64(seg.EpochProgress))
	a.epochLoopPass.Store(seg.EpochLoopPass)
	a.boundaryIdx.Store(int64(seg.BoundaryIdx))
}

func (a *atomicTransportSegment) load() TransportSegment {
	flags := a.flags.Load()
	return TransportSegment{
		Playing:        (flags & 1) != 0,
		LoopEnabled:    (flags & 2) != 0,
		ExplicitSeek:   (flags & 4) != 0,
		Finished:       (flags & 8) != 0,
		HasBoundaryIdx: (flags & 16) != 0,
		AutoHalted:     (flags & 32) != 0,
		BoundaryIdx:    int(a.boundaryIdx.Load()),
		CmdID:          a.cmdID.Load(),
		StartFrame:     a.startFrame.Load(),
		StartPos:       time.Duration(a.startPosNs.Load()),
		EndPos:         time.Duration(a.endPosNs.Load()),
		LoopStart:      time.Duration(a.loopStartNs.Load()),
		LoopEnd:        time.Duration(a.loopEndNs.Load()),
		Rate:           math.Float64frombits(a.rateBits.Load()),
		SeekEpoch:      a.seekEpoch.Load(),
		EpochStartPos:  time.Duration(a.epochStartPosNs.Load()),
		EpochProgress:  time.Duration(a.epochProgressNs.Load()),
		EpochLoopPass:  a.epochLoopPass.Load(),
	}
}

type transportSlot struct {
	sampleRate atomic.Int32
	segCount   atomic.Int32
	finished   atomic.Uint32
	latest     atomicTransportSegment
	segs       [MaxTransportSegments]atomicTransportSegment
}

func (s *transportSlot) store(v TransportSnapshot) {
	s.sampleRate.Store(int32(v.SampleRate))
	if v.Finished {
		s.finished.Store(1)
	} else {
		s.finished.Store(0)
	}
	n := v.SegmentCount
	if n < 0 {
		n = 0
	} else if n > MaxTransportSegments {
		n = MaxTransportSegments
	}
	s.segCount.Store(int32(n))
	s.latest.store(TransportSegment{
		Playing:     v.Playing,
		LoopEnabled: v.LoopEnabled,
		StartFrame:  v.AnchorFrame,
		StartPos:    v.AnchorPos,
		LoopStart:   v.LoopStart,
		LoopEnd:     v.LoopEnd,
		Rate:        v.Rate,
	})
	for i := 0; i < n; i++ {
		s.segs[i].store(v.Segments[i])
	}
}

func (s *transportSlot) load() TransportSnapshot {
	lat := s.latest.load()
	n := int(s.segCount.Load())
	if n < 0 {
		n = 0
	} else if n > MaxTransportSegments {
		n = MaxTransportSegments
	}
	out := TransportSnapshot{
		Playing:      lat.Playing,
		Finished:     s.finished.Load() != 0,
		AnchorFrame:  lat.StartFrame,
		AnchorPos:    lat.StartPos,
		LoopStart:    lat.LoopStart,
		LoopEnd:      lat.LoopEnd,
		LoopEnabled:  lat.LoopEnabled,
		Rate:         lat.Rate,
		SampleRate:   int(s.sampleRate.Load()),
		SegmentCount: n,
	}
	for i := 0; i < n; i++ {
		out.Segments[i] = s.segs[i].load()
	}
	return out
}

// Transport publishes lock-free, pointer-free musical transport state across
// threads with zero allocations on both Publish and Snapshot.
type Transport struct {
	gen   atomic.Uint64
	slots [2]transportSlot
}

// NewTransport creates a stopped Transport at position 0 with Rate = 1.0.
func NewTransport(sampleRate int) *Transport {
	if sampleRate <= 0 {
		sampleRate = SampleRate
	}
	t := &Transport{}
	seg := TransportSegment{
		Playing:   false,
		Rate:      1.0,
		SeekEpoch: 1,
	}
	initial := TransportSnapshot{
		Playing:      false,
		Rate:         1.0,
		SampleRate:   sampleRate,
		SegmentCount: 1,
	}
	initial.Segments[0] = seg
	t.slots[0].store(initial)
	t.slots[1].store(initial)
	return t
}

// Publish atomically publishes next from the single render/sequencer owner with
// zero heap allocations.
func (t *Transport) Publish(next TransportSnapshot) {
	cur := t.gen.Load()
	dst := &t.slots[(cur+1)&1]
	dst.store(next)
	t.gen.Store(cur + 1)
}

// Snapshot reads a consistent TransportSnapshot lock-free with zero allocations.
func (t *Transport) Snapshot() TransportSnapshot {
	for {
		g1 := t.gen.Load()
		snap := t.slots[g1&1].load()
		g2 := t.gen.Load()
		if g1 == g2 {
			return snap
		}
		runtime.Gosched()
	}
}

// TrySnapshot performs a bounded, wait-free TransportSnapshot read suitable for
// real-time audio render callbacks (returning ok == false instead of spinning
// if a control-thread Publish is concurrently flipping slots).
func (t *Transport) TrySnapshot() (TransportSnapshot, bool) {
	for attempt := 0; attempt < 2; attempt++ {
		g1 := t.gen.Load()
		snap := t.slots[g1&1].load()
		if t.gen.Load() == g1 {
			return snap, true
		}
	}
	return TransportSnapshot{}, false
}

// AudiblePosition returns the musical position currently reaching the speakers
// according to clk.AudibleFrame().
func (t *Transport) AudiblePosition(clk Clock) time.Duration {
	if clk == nil {
		return t.Snapshot().AnchorPos
	}
	return t.Snapshot().PositionAtFrame(clk.AudibleFrame())
}

// StoredTransportRate resolves a segment or snapshot rate. Nonpositive rates
// in stored state represent the default playback speed.
func StoredTransportRate(rate float64) float64 {
	if rate <= 0 {
		return 1
	}
	return ClampRate(rate)
}

// ClampRate clamps a requested playback rate to [MinTransportRate, MaxTransportRate].
func ClampRate(rate float64) float64 {
	if math.IsNaN(rate) {
		return 1.0
	}
	if rate < MinTransportRate {
		return MinTransportRate
	}
	if rate > MaxTransportRate {
		return MaxTransportRate
	}
	return rate
}
