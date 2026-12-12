// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

// Package pcm implements a bounded, untrusted-feeder-safe SPSC PCM ring audio
// source with channel/rate conversion, jitter buffering, generation-based seek
// flushing, discontinuity recovery, and unity-capped smoothed gain.
package pcm

import (
	"errors"
	"time"
)

const (
	DefaultMinSampleRate  = 8000
	DefaultMaxSampleRate  = 192000
	DefaultMaxChannels    = 8
	DefaultMaxChunkFrames = 16384
	DefaultJitterBuffer   = 150 * time.Millisecond
	DefaultBufferCapacity = 1500 * time.Millisecond
	MaxAllowedCapacity    = 10 * time.Second
	DefaultMaxDriftPPM    = 2500.0
	MaxAllowedDriftPPM    = 20000.0
)

var (
	ErrInvalidConfig = errors.New("pcm: invalid source configuration")
	ErrViolation     = errors.New("pcm: feeder violated configured limits; source closed")
	ErrSourceClosed  = errors.New("pcm: source is closed")
)

// Limits bounds untrusted feeder parameters and chunk sizes. Any runtime
// violation closes the Source permanently and silences its output.
type Limits struct {
	MinSampleRate  int
	MaxSampleRate  int
	MaxChannels    int
	MaxChunkFrames int
	MaxBuffer      time.Duration
}

// DefaultLimits returns standard untrusted-feeder bounds suitable for ntmediabox workers.
func DefaultLimits() Limits {
	return Limits{
		MinSampleRate:  DefaultMinSampleRate,
		MaxSampleRate:  DefaultMaxSampleRate,
		MaxChannels:    DefaultMaxChannels,
		MaxChunkFrames: DefaultMaxChunkFrames,
		MaxBuffer:      MaxAllowedCapacity,
	}
}

func (l Limits) withDefaults() Limits {
	def := DefaultLimits()
	if l.MinSampleRate <= 0 {
		l.MinSampleRate = def.MinSampleRate
	}
	if l.MaxSampleRate <= 0 {
		l.MaxSampleRate = def.MaxSampleRate
	}
	if l.MaxChannels <= 0 {
		l.MaxChannels = def.MaxChannels
	}
	if l.MaxChunkFrames <= 0 {
		l.MaxChunkFrames = def.MaxChunkFrames
	}
	if l.MaxBuffer <= 0 {
		l.MaxBuffer = def.MaxBuffer
	}
	return l
}
