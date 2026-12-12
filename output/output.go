// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

// Package output defines the surface-neutral Renderer and Output contracts.
// The engine never opens a hardware device directly; an application selects an
// Output backend for its surface (miniaudio, webaudio, apple, or offline).
package output

import (
	"time"

	"nimbleterminal.dev/ntaudio"
)

// Renderer is implemented by the audio engine (or a standalone SongRenderer) to
// produce stereo master blocks or per-emitter mono blocks.
//
// Implementations MUST obey all render-path rules: never block, never allocate,
// never lock, and never perform syscalls or logging.
type Renderer interface {
	// Render fills left and right for frames [start, start+len(left)).
	Render(start uint64, left, right []float32)

	// RenderStream fills mono for frames [start, start+len(mono)) for a single
	// pre-spatialization emitter stream (used by system-spatialized backends).
	RenderStream(id ntaudio.StreamID, start uint64, mono []float32)
}

// Config configures an Output backend session.
type Config struct {
	// SampleRate is the preferred output sample rate in Hz (defaults to 48000).
	SampleRate int
	// PeriodFrames is the preferred callback block size in frames (defaults to 256).
	PeriodFrames int
	// RenderAhead is the initial render-ahead ring depth (0 uses the surface default:
	// 20 ms desktop, 40 ms Apple, 60 ms browser SAB / 100 ms MessagePort).
	RenderAhead time.Duration
	// MinRenderAhead and MaxRenderAhead bound adaptive ring depth adjustments.
	MinRenderAhead time.Duration
	MaxRenderAhead time.Duration
	// Direct opts into low-latency direct Go callback mode on desktop (output/miniaudio),
	// trading GC pause immunity for lower live-keyboard latency. Ignored elsewhere.
	Direct bool
	// SystemSpatialized selects per-emitter AVAudioEnvironmentNode output on Apple devices.
	SystemSpatialized bool
}

// WithDefaults fills unset Config fields with canonical defaults.
func (c Config) WithDefaults() Config {
	if c.SampleRate <= 0 {
		c.SampleRate = ntaudio.SampleRate
	}
	if c.PeriodFrames <= 0 {
		c.PeriodFrames = 256
	}
	return c
}

// SessionStarter may be implemented by a Renderer that needs to drain
// frame-stamped lookahead queues and rebase frame timelines when an Output
// starts a fresh sample-clock session at frame 0.
type SessionStarter interface {
	ResetSession()
}

// SampleRateProvider may be implemented by a Renderer to advertise the fixed
// sample rate it was configured for so Output.Start can reject mismatches.
type SampleRateProvider interface {
	SampleRate() int
}

// Output owns an audio output lifecycle and exposes its master sample Clock.
type Output interface {
	Start(r Renderer, cfg Config) error
	Stop() error
	Clock() ntaudio.Clock
	SampleRate() int
}
