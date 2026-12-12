// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

// Package pump implements the shared render-ahead goroutine, adaptive ring
// depth controller, edge resampler, and lock-free master sample Clock used by
// all live Output backends (miniaudio, webaudio, and apple).
package pump

import (
	"runtime"
	"sync/atomic"
	"time"

	"nimbleterminal.dev/ntaudio"
)

// Readers keep the time reference and monotonic floor of the session they sampled.
type clockSession struct {
	epoch      uint64
	start      time.Time
	highestNow atomic.Uint64
}

type clockState struct {
	playedFrames        uint64
	anchorElapsedNs     int64
	renderAheadFrames   uint64
	outputLatencyFrames uint64
	underruns           uint64
	maxInterpFrames     uint64
	session             *clockSession
	sampleRate          int
	running             bool
}

type atomicClockSlot struct {
	playedFrames        atomic.Uint64
	anchorElapsedNs     atomic.Int64
	renderAheadFrames   atomic.Uint64
	outputLatencyFrames atomic.Uint64
	underruns           atomic.Uint64
	maxInterpFrames     atomic.Uint64
	session             atomic.Pointer[clockSession]
	sampleRate          atomic.Int32
	running             atomic.Bool
}

func (s *atomicClockSlot) store(st clockState) {
	s.playedFrames.Store(st.playedFrames)
	s.anchorElapsedNs.Store(st.anchorElapsedNs)
	s.renderAheadFrames.Store(st.renderAheadFrames)
	s.outputLatencyFrames.Store(st.outputLatencyFrames)
	s.underruns.Store(st.underruns)
	s.maxInterpFrames.Store(st.maxInterpFrames)
	s.session.Store(st.session)
	s.sampleRate.Store(int32(st.sampleRate))
	s.running.Store(st.running)
}

func (s *atomicClockSlot) load() clockState {
	return clockState{
		playedFrames:        s.playedFrames.Load(),
		anchorElapsedNs:     s.anchorElapsedNs.Load(),
		renderAheadFrames:   s.renderAheadFrames.Load(),
		outputLatencyFrames: s.outputLatencyFrames.Load(),
		underruns:           s.underruns.Load(),
		maxInterpFrames:     s.maxInterpFrames.Load(),
		session:             s.session.Load(),
		sampleRate:          int(s.sampleRate.Load()),
		running:             s.running.Load(),
	}
}

// LiveClock implements ntaudio.Clock with zero-allocation atomic seqlock updates
// and smooth monotonic sub-block interpolation between hardware audio callbacks.
type LiveClock struct {
	session atomic.Pointer[clockSession]
	seq     atomic.Uint64
	slots   [2]atomicClockSlot
}

// NewLiveClock constructs a LiveClock anchored to process monotonic time at sampleRate Hz.
func NewLiveClock(sampleRate int) *LiveClock {
	if sampleRate <= 0 {
		sampleRate = ntaudio.SampleRate
	}
	c := &LiveClock{}
	c.session.Store(&clockSession{start: time.Now()})
	c.publish(clockState{
		sampleRate:      sampleRate,
		maxInterpFrames: 512,
	})
	return c
}

// Reset clears counters, advances SessionEpoch, and re-anchors Epoch() to
// time.Now() for a fresh Output session while keeping the same *LiveClock
// pointer valid for callers who obtained Clock() prior to Output.Start().
func (c *LiveClock) Reset(sampleRate int) {
	if sampleRate <= 0 {
		sampleRate = ntaudio.SampleRate
	}
	c.session.Store(&clockSession{epoch: c.SessionEpoch() + 1, start: time.Now()})
	c.publish(clockState{
		sampleRate:      sampleRate,
		maxInterpFrames: 512,
	})
}

// SessionEpoch returns the monotonic session counter incremented on each Reset.
func (c *LiveClock) SessionEpoch() uint64 {
	return c.session.Load().epoch
}

func (c *LiveClock) elapsedSinceEpoch() time.Duration {
	return time.Since(c.Epoch())
}

// ElapsedSinceEpoch returns the current monotonic duration elapsed since Epoch().
func (c *LiveClock) ElapsedSinceEpoch() time.Duration {
	return c.elapsedSinceEpoch()
}

// RebaseFloor sets the monotonic NowFrames floor to floorFrames (used when a
// device restarts so sub-block interpolation before the restart cannot stall
// post-restart readings).
func (c *LiveClock) RebaseFloor(floorFrames uint64) {
	c.session.Load().highestNow.Store(floorFrames)
}

// ReanchorEpochAndFloor re-anchors Epoch() to time.Now(), sets the monotonic
// NowFrames floor to floorFrames, and clears any stale interpolation anchor in
// the published snapshot so external host_time clocks stay aligned with Epoch()
// across mid-session device restarts, interruptions, and sample-rate rebuilds.
func (c *LiveClock) ReanchorEpochAndFloor(floorFrames uint64) {
	st := c.readState()
	session := &clockSession{epoch: st.session.epoch, start: time.Now()}
	session.highestNow.Store(floorFrames)
	c.session.Store(session)
	st.playedFrames = floorFrames
	st.anchorElapsedNs = 0
	st.running = false
	c.publish(st)
}

// Update records a new consumer reading with zero heap allocations.
func (c *LiveClock) Update(playedFrames, renderAheadFrames, outputLatencyFrames, underruns, maxInterpFrames uint64, sampleRate int, running bool) {
	c.UpdateAt(playedFrames, c.elapsedSinceEpoch(), renderAheadFrames, outputLatencyFrames, underruns, maxInterpFrames, sampleRate, running)
}

// UpdateAt records a new consumer reading anchored at a caller-supplied monotonic
// offset since Epoch() (used when platform callbacks provide exact host timestamps).
func (c *LiveClock) UpdateAt(playedFrames uint64, anchorElapsed time.Duration, renderAheadFrames, outputLatencyFrames, underruns, maxInterpFrames uint64, sampleRate int, running bool) {
	if sampleRate <= 0 {
		sampleRate = ntaudio.SampleRate
	}
	c.publish(clockState{
		playedFrames:        playedFrames,
		anchorElapsedNs:     int64(anchorElapsed),
		renderAheadFrames:   renderAheadFrames,
		outputLatencyFrames: outputLatencyFrames,
		underruns:           underruns,
		maxInterpFrames:     maxInterpFrames,
		sampleRate:          sampleRate,
		running:             running,
	})
}

// Epoch returns the monotonic start reference of the active session used by UpdateAt.
func (c *LiveClock) Epoch() time.Time {
	return c.session.Load().start
}

func (c *LiveClock) publish(st clockState) {
	st.session = c.session.Load()
	nextIdx := ((c.seq.Load() >> 1) + 1) & 1
	c.seq.Add(1)
	c.slots[nextIdx].store(st)
	c.seq.Add(1)
}

func (c *LiveClock) readState() clockState {
	for i := 0; ; i++ {
		v1 := c.seq.Load()
		if v1&1 != 0 {
			if i >= 64 {
				runtime.Gosched()
			}
			continue
		}
		idx := (v1 >> 1) & 1
		st := c.slots[idx].load()
		v2 := c.seq.Load()
		if v1 == v2 {
			return st
		}
	}
}

func (c *LiveClock) SampleRate() int {
	st := c.readState()
	if st.sampleRate <= 0 {
		return ntaudio.SampleRate
	}
	return st.sampleRate
}

func (c *LiveClock) PlayedFrames() uint64 {
	return c.readState().playedFrames
}

func (c *LiveClock) Latency() time.Duration {
	snap := c.Snapshot()
	return ntaudio.FramesToDuration(snap.LatencyFrames, snap.SampleRate)
}

func (c *LiveClock) Now() time.Duration {
	snap := c.Snapshot()
	return ntaudio.FramesToDuration(snap.NowFrames, snap.SampleRate)
}

func (c *LiveClock) AudibleFrame() uint64 {
	return c.Snapshot().AudibleFrame
}

func (c *LiveClock) AudibleNow() time.Duration {
	snap := c.Snapshot()
	return ntaudio.FramesToDuration(snap.AudibleFrame, snap.SampleRate)
}

func (c *LiveClock) Snapshot() ntaudio.ClockSnapshot {
	st := c.readState()
	return st.snapshotAt(time.Since(st.session.start))
}

func (st clockState) snapshotAt(nowElapsed time.Duration) ntaudio.ClockSnapshot {
	sr := st.sampleRate
	if sr <= 0 {
		sr = ntaudio.SampleRate
	}

	nowFrames := st.playedFrames
	if st.running && st.anchorElapsedNs > 0 {
		dtNs := int64(nowElapsed) - st.anchorElapsedNs
		if dtNs > 0 {
			extra := uint64((dtNs * int64(sr)) / 1_000_000_000)
			if extra > st.maxInterpFrames {
				extra = st.maxInterpFrames
			}
			nowFrames += extra
		} else if dtNs < 0 {
			// Future presentation timestamp (e.g. CoreAudio mHostTime 1-4 IO periods ahead
			// of now): back-project smoothly to now so NowFrames never reads early or
			// stair-steps while wall time catches up to anchorElapsedNs.
			leadFrames := uint64(((-dtNs)*int64(sr) + 500_000_000) / 1_000_000_000)
			maxBack := max(st.maxInterpFrames*3, ntaudio.DurationToFrames(80*time.Millisecond, sr))
			if maxBack > 0 && leadFrames > maxBack {
				leadFrames = maxBack
			}
			if nowFrames > leadFrames {
				nowFrames -= leadFrames
			} else {
				nowFrames = 0
			}
		}
	}

	// Enforce strict monotonicity across concurrent readers within a session.
	for {
		prev := st.session.highestNow.Load()
		if nowFrames <= prev {
			nowFrames = prev
			break
		}
		if st.session.highestNow.CompareAndSwap(prev, nowFrames) {
			break
		}
	}

	audible := uint64(0)
	if nowFrames > st.outputLatencyFrames {
		audible = nowFrames - st.outputLatencyFrames
	}
	return ntaudio.ClockSnapshot{
		PlayedFrames:        st.playedFrames,
		NowFrames:           nowFrames,
		RenderAheadFrames:   st.renderAheadFrames,
		OutputLatencyFrames: st.outputLatencyFrames,
		LatencyFrames:       st.renderAheadFrames + st.outputLatencyFrames,
		AudibleFrame:        audible,
		SampleRate:          sr,
		Underruns:           st.underruns,
		SessionEpoch:        st.session.epoch,
	}
}
