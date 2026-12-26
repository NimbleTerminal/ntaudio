// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

// Package miniaudio implements the desktop Output backend (macOS, Linux, and
// Windows) on top of vendored miniaudio v0.11.26 (device I/O only — never
// malgo, never ma_engine or miniaudio's node graph).
//
// Threading & Latency Modes:
//   - Default (Ring mode): A Go render-ahead Pump fills a C-allocated SPSC
//     ntaudio_ring (starting at 20 ms, adaptive [15 ms, 80 ms]), and a tiny C
//     audio callback consumes samples via ntaudio_ring_read without ever
//     entering the Go runtime. Immune to Go stop-the-world GC pauses and
//     scheduler contention.
//   - Opt-in Low-Latency (Config.Direct = true): The miniaudio C callback calls
//     directly into Go to invoke Renderer.Render for one device period. Lower
//     live-keyboard latency, at the cost of audio dropouts if Go GC mark-assist
//     or STW stalls all runtime Ps longer than one callback period.
//
// No Audio Device:
//   - With no audio library to load, as in most containers, Start succeeds on
//     miniaudio's null backend: the Clock advances, Render is called, and nothing
//     is heard. Output.HasDevice tells this apart from a device that plays.
//   - On Linux with the ALSA library but no device, Start returns
//     ErrDeviceInitFailed.
//   - A build without cgo has no backend at all, and Start returns
//     ErrUnsupportedPlatform.
//
// Windows C Toolchain Setup:
//   - Requires CGO_ENABLED=1 and a C11 compiler supporting <stdatomic.h>:
//     1. Zig CC (recommended cross/native): CC="zig cc -target x86_64-windows-gnu"
//     2. MSYS2 UCRT64 Clang (`pacman -S mingw-w64-ucrt-x86_64-clang`)
//     Links system libraries ole32, winmm, and avrt automatically via cgo LDFLAGS.
package miniaudio

import (
	"errors"
	"time"
)

const (
	DefaultInitialAhead     = 25 * time.Millisecond
	DefaultNullInitialAhead = 120 * time.Millisecond
	DefaultMinAhead         = 20 * time.Millisecond
	DefaultMaxAhead         = 80 * time.Millisecond
)

var (
	ErrAlreadyStarted      = errors.New("miniaudio: output already started")
	ErrNilRenderer         = errors.New("miniaudio: nil Renderer")
	ErrDeviceInitFailed    = errors.New("miniaudio: failed to initialize audio device")
	ErrDeviceStartFailed   = errors.New("miniaudio: failed to start audio device")
	ErrTooManyDirectSlots  = errors.New("miniaudio: maximum concurrent Config.Direct outputs exceeded")
	ErrUnsupportedPlatform = errors.New("miniaudio: desktop cgo backend unavailable on this build target")
)

// Options configures desktop miniaudio backend construction.
type Options struct {
	// NullBackend forces miniaudio's timer-driven null backend (no hardware speakers
	// required), used by automated CI and headless integration tests.
	NullBackend bool
}

// Stats reports runtime telemetry for a desktop Output session.
type Stats struct {
	// Backend is miniaudio's name for the backend that opened, such as
	// "Core Audio" or "ALSA". "Null" plays nothing: see Output.HasDevice.
	Backend             string
	DeviceSampleRate    int
	EngineSampleRate    int
	PeriodFrames        int
	Direct              bool
	Callbacks           uint64
	PlayedFrames        uint64
	Underruns           uint64
	RenderAheadFrames   uint64
	MaxCallbackDuration time.Duration
	DeviceRestarts      uint64
}
