// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

// Package input defines cross-surface audio capture types, sentinel errors, a
// deterministic synthetic microphone source, and a lock-free bridge into
// source/pcm.
//
// Like the rest of ntaudio's core packages, package input is pure Go
// (CGO_ENABLED=0 across native targets and GOOS=js GOARCH=wasm) and never
// imports platform capture or playback backends. Concrete capture backends live
// in opt-in leaf subpackages (input/miniaudio, input/webaudio, and input/apple)
// so Go output/* packages never import input/* and playback-only applications
// never open capture hardware, trigger OS or browser microphone permission
// prompts, or switch Apple AVAudioSession away from .playback unless capture starts.
package input

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"nimbleterminal.dev/ntaudio"
)

const (
	// DefaultSampleRate is the default capture sample rate in Hz.
	DefaultSampleRate = ntaudio.SampleRate // 48000

	// DefaultChannels is the default capture channel count (mono).
	DefaultChannels = 1

	// DefaultPeriodFrames is the default hardware callback period in frames.
	DefaultPeriodFrames = 256

	// DefaultRingDuration is the default capture SPSC ring buffer capacity.
	DefaultRingDuration = 500 * time.Millisecond

	// MinSampleRate is the minimum supported capture sample rate in Hz.
	MinSampleRate = 8000

	// MaxSampleRate is the maximum supported capture sample rate in Hz.
	MaxSampleRate = 192000

	// MaxChannels is the maximum supported capture channel count (mono or stereo).
	MaxChannels = 2
)

// Typed sentinel errors matching NimbleTerminal peripheral conventions (errors.Is).
var (
	// ErrPermissionDenied indicates the user or OS policy denied microphone access.
	ErrPermissionDenied = errors.New("input: microphone permission denied")

	// ErrInsecureContext indicates browser capture was attempted outside HTTPS or localhost.
	ErrInsecureContext = errors.New("input: microphone capture requires HTTPS or localhost")

	// ErrDeviceUnavailable indicates the requested microphone could not be opened.
	ErrDeviceUnavailable = errors.New("input: capture device unavailable")

	// ErrNoDevice indicates no microphone hardware is present. Wraps ErrDeviceUnavailable.
	ErrNoDevice = fmt.Errorf("%w: no microphone found", ErrDeviceUnavailable)

	// ErrDeviceInUse indicates exclusive access prevented opening the microphone. Wraps ErrDeviceUnavailable.
	ErrDeviceInUse = fmt.Errorf("%w: microphone in use", ErrDeviceUnavailable)

	// ErrUnsupported indicates microphone capture is unavailable on the current platform or build configuration.
	ErrUnsupported = errors.New("input: microphone capture unsupported on this platform")

	// ErrInvalidConfig indicates Config failed validation.
	ErrInvalidConfig = errors.New("input: invalid capture config")

	// ErrStreamClosed indicates an operation was attempted on a closed Stream.
	ErrStreamClosed = errors.New("input: capture stream closed")
)

// DeviceInfo describes an enumerable audio capture device.
// Backends return DeviceInfo from ListDevices without opening hardware or
// triggering OS/browser permission prompts; in browsers prior to permission
// grant, Name may be empty or generic until Open or RequestPermission succeeds.
type DeviceInfo struct {
	ID          string
	Name        string
	IsDefault   bool
	MinChannels int
	MaxChannels int
}

// State represents the lifecycle state of a capture Stream.
type State uint32

const (
	StateIdle State = iota
	StateStarting
	StateLive
	StatePaused
	StateInterrupted
	StateLost
	StateClosed
)

// String returns a human-readable label for s.
func (s State) String() string {
	switch s {
	case StateIdle:
		return "idle"
	case StateStarting:
		return "starting"
	case StateLive:
		return "live"
	case StatePaused:
		return "paused"
	case StateInterrupted:
		return "interrupted"
	case StateLost:
		return "lost"
	case StateClosed:
		return "closed"
	default:
		return "unknown"
	}
}

// Config configures an audio capture Stream.
type Config struct {
	// DeviceID selects a specific capture device from ListDevices.
	// Leave empty to open the system default microphone.
	DeviceID string

	// SampleRate is the requested capture sample rate in Hz (defaults to 48000).
	SampleRate int

	// Channels is the requested channel count: 1 (mono, default) or 2 (stereo).
	Channels int

	// PeriodFrames is the preferred callback quantum in frames (defaults to 256).
	PeriodFrames int

	// RingDuration is the lock-free capture ring capacity (defaults to 500 ms).
	RingDuration time.Duration

	// EchoCancellation requests acoustic echo cancellation on backends that
	// expose DSP constraints (WebAudio / Apple voice processing). Disabled by
	// default for clean musical and spatial audio capture.
	EchoCancellation bool

	// NoiseSuppression requests platform noise suppression where supported.
	NoiseSuppression bool

	// AutoGainControl requests platform automatic gain control where supported.
	AutoGainControl bool
}

// WithDefaults returns a copy of c with zero fields populated using standard defaults.
func (c Config) WithDefaults() Config {
	if c.SampleRate == 0 {
		c.SampleRate = DefaultSampleRate
	}
	if c.Channels == 0 {
		c.Channels = DefaultChannels
	}
	if c.PeriodFrames == 0 {
		c.PeriodFrames = DefaultPeriodFrames
	}
	if c.RingDuration == 0 {
		c.RingDuration = DefaultRingDuration
	}
	return c
}

// Validate checks that c (after applying defaults via WithDefaults if desired)
// lies within supported bounds.
func (c Config) Validate() error {
	if c.SampleRate < MinSampleRate || c.SampleRate > MaxSampleRate {
		return fmt.Errorf("%w: sample rate %d outside [%d, %d]",
			ErrInvalidConfig, c.SampleRate, MinSampleRate, MaxSampleRate)
	}
	if c.Channels < 1 || c.Channels > MaxChannels {
		return fmt.Errorf("%w: channels %d outside [1, %d]",
			ErrInvalidConfig, c.Channels, MaxChannels)
	}
	if c.PeriodFrames < 16 || c.PeriodFrames > 16384 {
		return fmt.Errorf("%w: period frames %d outside [16, 16384]",
			ErrInvalidConfig, c.PeriodFrames)
	}
	if c.RingDuration < 20*time.Millisecond || c.RingDuration > 10*time.Second {
		return fmt.Errorf("%w: ring duration %v outside [20ms, 10s]",
			ErrInvalidConfig, c.RingDuration)
	}
	return nil
}

// LevelSnapshot reports instantaneous block peak/RMS levels in linear [0, 1]
// alongside cumulative captured and overrun-dropped frame counters.
type LevelSnapshot struct {
	PeakL          float32
	PeakR          float32
	RMSL           float32
	RMSR           float32
	CapturedFrames uint64
	DroppedFrames  uint64
}

// LinearToDBFS converts a linear amplitude in [0, 1] to decibels relative to
// full scale, floored at -96 dBFS for silence.
func LinearToDBFS(amp float32) float64 {
	if amp <= 1.584893e-5 || math.IsNaN(float64(amp)) {
		return -96.0
	}
	db := 20.0 * math.Log10(float64(amp))
	if db < -96.0 {
		return -96.0
	}
	if db > 0.0 {
		return 0.0
	}
	return db
}

// Stream is a live or synthetic audio capture session.
//
// Implementations keep Go off the platform real-time capture thread: OS/Worklet
// callbacks push clamped float32 frames into a lock-free ring, and callers pull
// buffered frames via ReadFloat32 (or bridge directly into an ntaudio Engine
// graph via PipeToPCM).
type Stream interface {
	// Config returns the active configuration (reflecting negotiated rate/channels).
	Config() Config

	// DeviceName returns the human-readable name of the active capture device.
	DeviceName() string

	// SampleRate returns the active capture sample rate in Hz.
	SampleRate() int

	// Channels returns the active channel count (1 or 2).
	Channels() int

	// State returns the current lifecycle state of the stream.
	State() State

	// Levels returns the latest linear peak/RMS levels and frame counters.
	Levels() LevelSnapshot

	// ReadFloat32 pulls up to len(dst)/Channels() available interleaved frames
	// without blocking. Samples are guaranteed finite in [-1.0, +1.0].
	// Returns (0, nil) when no new frames are currently buffered or while paused,
	// and (0, ErrStreamClosed) after Close.
	ReadFloat32(dst []float32) (frames int, err error)

	// Pause stops underlying hardware acquisition / browser MediaStreamTracks so
	// OS and browser microphone privacy indicators turn off immediately.
	Pause() error

	// Resume re-acquires the capture device after Pause using the stream's Config.
	Resume(ctx context.Context) error

	// Close permanently stops capture and releases all resources. Idempotent.
	Close() error
}

func clampSample(v float32) float32 {
	if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
		return 0
	}
	if v > 1.0 {
		return 1.0
	}
	if v < -1.0 {
		return -1.0
	}
	return v
}
