// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

// Package miniaudio implements opt-in desktop microphone capture (macOS, Linux,
// and Windows) on top of vendored miniaudio v0.11.26.
//
// Threading & Privacy Invariants:
//   - Zero Go on the OS capture thread: the miniaudio C callback clamps finite
//     float32 samples in [-1, +1], updates atomic peak/RMS meters, and writes
//     directly into a C-allocated SPSC ntaudio_ring without entering Go.
//   - Playback-only isolation: applications that import output/miniaudio without
//     importing input/miniaudio never initialize capture contexts or trigger OS
//     microphone permission prompts.
//   - Immediate privacy indicator release: Stream.Pause() uninitializes the
//     underlying OS capture device handle so macOS menu-bar, Windows taskbar,
//     and Linux desktop microphone indicators turn off immediately; Resume(ctx)
//     re-acquires the configured device cleanly.
package miniaudio

import "time"

// Options configures desktop miniaudio capture enumeration and device opening.
type Options struct {
	// NullBackend forces miniaudio's timer-driven null backend (no hardware
	// microphone required and zero OS permission prompts), used by headless CI
	// and automated integration tests.
	NullBackend bool

	// NullSynthHz, when > 0 alongside NullBackend, synthesizes a deterministic
	// sine tone inside the C null-capture callback so automated tests can verify
	// end-to-end ring flow, level metering, and PipeToPCM integration.
	NullSynthHz float64
}

// Stats reports runtime telemetry for a desktop capture Stream.
type Stats struct {
	Backend        string
	DeviceName     string
	SampleRate     int
	Channels       int
	PeriodFrames   int
	Callbacks      uint64
	CapturedFrames uint64
	DroppedFrames  uint64
	DeviceRestarts uint64
	Uptime         time.Duration
}
