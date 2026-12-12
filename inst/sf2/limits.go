// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

// Package sf2 wraps go-meltysynth behind ntaudio's Instrument contract with
// pre-parse RIFF validation, sample/loop bounds checks, CC64/CC66/CC67 pedal
// handling, and configurable voice-stealing polyphony caps.
package sf2

import "errors"

const (
	// DefaultMaxFileBytes accommodates large multi-velocity desktop grand pianos
	// such as Salamander Grand Piano V3 (~1.27 GB uncompressed) while fitting
	// safely inside signed 32-bit int on GOOS=js GOARCH=wasm.
	DefaultMaxFileBytes     = 1536 << 20 // 1.5 GiB (desktop default)
	CompactMaxFileBytes     = 128 << 20  // 128 MiB (recommended for browser/headset)
	DefaultMaxSampleBytes   = 1536 << 20 // 1.5 GiB raw PCM sample pool
	DefaultMaxPresets       = 4096
	DefaultMaxInstruments   = 4096
	DefaultMaxZones         = 65536
	DefaultMaxSampleHeaders = 65536
)

var (
	ErrMalformedSF2       = errors.New("sf2: malformed SoundFont 2 container")
	ErrFileTooLarge       = errors.New("sf2: SoundFont exceeds MaxFileBytes")
	ErrSamplesTooLarge    = errors.New("sf2: sample data exceeds MaxSampleBytes")
	ErrTooManyPresets     = errors.New("sf2: preset count exceeds MaxPresets")
	ErrTooManyInstruments = errors.New("sf2: instrument count exceeds MaxInstruments")
	ErrTooManyZones       = errors.New("sf2: zone/bag count exceeds MaxZones")
	ErrTooManySamples     = errors.New("sf2: sample header count exceeds MaxSampleHeaders")
	ErrSampleOutOfRange   = errors.New("sf2: region sample or loop index out of bounds")
)

// Limits bounds memory allocation and structural complexity when parsing untrusted SF2 data.
type Limits struct {
	MaxFileBytes     int
	MaxSampleBytes   int
	MaxPresets       int
	MaxInstruments   int
	MaxZones         int
	MaxSampleHeaders int
}

// DefaultLimits returns default SF2 parsing limits suitable for desktop rendering.
func DefaultLimits() Limits {
	return Limits{
		MaxFileBytes:     DefaultMaxFileBytes,
		MaxSampleBytes:   DefaultMaxSampleBytes,
		MaxPresets:       DefaultMaxPresets,
		MaxInstruments:   DefaultMaxInstruments,
		MaxZones:         DefaultMaxZones,
		MaxSampleHeaders: DefaultMaxSampleHeaders,
	}
}

// CompactLimits returns tighter SF2 limits suited for browser Workers and headsets.
func CompactLimits() Limits {
	l := DefaultLimits()
	l.MaxFileBytes = CompactMaxFileBytes
	l.MaxSampleBytes = CompactMaxFileBytes
	return l
}

func (l Limits) withDefaults() Limits {
	def := DefaultLimits()
	if l.MaxFileBytes <= 0 {
		l.MaxFileBytes = def.MaxFileBytes
	}
	if l.MaxSampleBytes <= 0 {
		l.MaxSampleBytes = def.MaxSampleBytes
	}
	if l.MaxPresets <= 0 {
		l.MaxPresets = def.MaxPresets
	}
	if l.MaxInstruments <= 0 {
		l.MaxInstruments = def.MaxInstruments
	}
	if l.MaxZones <= 0 {
		l.MaxZones = def.MaxZones
	}
	if l.MaxSampleHeaders <= 0 {
		l.MaxSampleHeaders = def.MaxSampleHeaders
	}
	return l
}
