// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package ntaudio

import (
	"sync/atomic"
	"time"
)

// ClockSnapshot captures a consistent point-in-time reading of an Output sample clock.
type ClockSnapshot struct {
	// PlayedFrames is the total frames consumed by the platform audio callback.
	PlayedFrames uint64
	// NowFrames is the monotonic consumer frame interpolated between callbacks.
	NowFrames uint64
	// RenderAheadFrames is the active SPSC ring depth upstream of PlayedFrames
	// (0 in direct/offline modes). Live events target NowFrames + RenderAheadFrames.
	RenderAheadFrames uint64
	// OutputLatencyFrames is the OS/hardware pipeline latency downstream of PlayedFrames.
	OutputLatencyFrames uint64
	// LatencyFrames is the total live-to-ear latency (RenderAheadFrames + OutputLatencyFrames).
	LatencyFrames uint64
	// AudibleFrame is the engine render frame currently reaching the listener's ears
	// (max(0, NowFrames - OutputLatencyFrames)).
	AudibleFrame uint64
	// SampleRate is the clock's frame rate in Hz (canonical engine rate: 48000).
	SampleRate int
	// Underruns is the cumulative ring underrun count reported by the consumer.
	Underruns uint64
	// SessionEpoch increments each time the Output resets its sample clock for a new session.
	SessionEpoch uint64
}

// AudibleTime returns AudibleFrame converted to a time.Duration.
func (s ClockSnapshot) AudibleTime() time.Duration {
	return FramesToDuration(s.AudibleFrame, s.SampleRate)
}

// NowTime returns NowFrames converted to a time.Duration.
func (s ClockSnapshot) NowTime() time.Duration {
	return FramesToDuration(s.NowFrames, s.SampleRate)
}

// LatencyDuration returns LatencyFrames converted to a time.Duration.
func (s ClockSnapshot) LatencyDuration() time.Duration {
	return FramesToDuration(s.LatencyFrames, s.SampleRate)
}

// Clock is the master sample clock exposed by an Output backend.
// Visuals (NT3D) and timed video presentation (ntvideo) read AudibleNow / AudibleFrame
// so visual state updates on the exact frame the corresponding audio reaches the speakers.
type Clock interface {
	SampleRate() int
	PlayedFrames() uint64
	Latency() time.Duration
	Now() time.Duration
	AudibleNow() time.Duration
	AudibleFrame() uint64
	Snapshot() ClockSnapshot
}

// VirtualClock is a deterministic lock-free sample clock that advances explicitly
// by rendered blocks. Used by output/offline and headless Layer-1/2/3 tests.
type VirtualClock struct {
	sampleRate    atomic.Int32
	frames        atomic.Uint64
	latencyFrames atomic.Uint64
	sessionEpoch  atomic.Uint64
}

// NewVirtualClock returns a VirtualClock at sampleRate Hz (defaulting to 48000 if <= 0).
func NewVirtualClock(sampleRate int) *VirtualClock {
	if sampleRate <= 0 {
		sampleRate = SampleRate
	}
	c := &VirtualClock{}
	c.sampleRate.Store(int32(sampleRate))
	return c
}

// Reset zeroes frame and latency counters in place, updates sampleRate, and
// advances SessionEpoch so callers holding a Clock reference across Output.Start
// observe the new session boundary deterministically.
func (c *VirtualClock) Reset(sampleRate int) {
	if sampleRate <= 0 {
		sampleRate = SampleRate
	}
	c.sampleRate.Store(int32(sampleRate))
	c.frames.Store(0)
	c.latencyFrames.Store(0)
	c.sessionEpoch.Add(1)
}

// SessionEpoch returns the monotonic session counter incremented on each Reset.
func (c *VirtualClock) SessionEpoch() uint64 { return c.sessionEpoch.Load() }

// Advance increments the virtual clock by deltaFrames and returns the new frame count.
func (c *VirtualClock) Advance(deltaFrames uint64) uint64 {
	return c.frames.Add(deltaFrames)
}

// SetFrames sets the virtual clock's absolute frame position.
func (c *VirtualClock) SetFrames(frame uint64) {
	c.frames.Store(frame)
}

// SetLatencyFrames configures simulated pipeline latency in frames (0 by default).
func (c *VirtualClock) SetLatencyFrames(frames uint64) {
	c.latencyFrames.Store(frames)
}

func (c *VirtualClock) SampleRate() int { return int(c.sampleRate.Load()) }

func (c *VirtualClock) PlayedFrames() uint64 { return c.frames.Load() }

func (c *VirtualClock) Latency() time.Duration {
	return FramesToDuration(c.latencyFrames.Load(), c.SampleRate())
}

func (c *VirtualClock) Now() time.Duration {
	return FramesToDuration(c.frames.Load(), c.SampleRate())
}

func (c *VirtualClock) AudibleFrame() uint64 {
	f := c.frames.Load()
	lat := c.latencyFrames.Load()
	if f <= lat {
		return 0
	}
	return f - lat
}

func (c *VirtualClock) AudibleNow() time.Duration {
	return FramesToDuration(c.AudibleFrame(), c.SampleRate())
}

func (c *VirtualClock) Snapshot() ClockSnapshot {
	sr := c.SampleRate()
	f := c.frames.Load()
	lat := c.latencyFrames.Load()
	audible := uint64(0)
	if f > lat {
		audible = f - lat
	}
	return ClockSnapshot{
		PlayedFrames:        f,
		NowFrames:           f,
		OutputLatencyFrames: lat,
		LatencyFrames:       lat,
		AudibleFrame:        audible,
		SampleRate:          sr,
		SessionEpoch:        c.sessionEpoch.Load(),
	}
}
