// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

// Package midi implements bounded Standard MIDI File (SMF) loading, tempo-map
// conversion, and surface-neutral live MIDI port interfaces.
package midi

import (
	"errors"
	"time"
)

const (
	DefaultMaxFileBytes       = 16 << 20 // 16 MiB
	DefaultMaxTracks          = 256
	DefaultMaxEvents          = 1_000_000
	DefaultMaxSysExBytes      = 64 << 10 // 64 KiB per SysEx message
	DefaultMaxTotalSysExBytes = 4 << 20  // 4 MiB total SysEx bytes per file
	DefaultMaxDuration        = 24 * time.Hour
)

var (
	ErrMalformedSMF     = errors.New("midi: malformed SMF container")
	ErrFileTooLarge     = errors.New("midi: SMF exceeds MaxFileBytes")
	ErrTooManyTracks    = errors.New("midi: SMF exceeds MaxTracks")
	ErrTooManyEvents    = errors.New("midi: SMF exceeds MaxEvents")
	ErrSysExTooLarge    = errors.New("midi: SysEx exceeds configured byte limit")
	ErrDurationTooLarge = errors.New("midi: computed SMF duration exceeds MaxDuration")
)

// Limits configures resource caps enforced when parsing untrusted SMF inputs.
type Limits struct {
	MaxFileBytes       int
	MaxTracks          int
	MaxEvents          int
	MaxSysExBytes      int
	MaxTotalSysExBytes int
	MaxDuration        time.Duration
}

// DefaultLimits returns conservative SMF parsing limits suitable for all surfaces.
func DefaultLimits() Limits {
	return Limits{
		MaxFileBytes:       DefaultMaxFileBytes,
		MaxTracks:          DefaultMaxTracks,
		MaxEvents:          DefaultMaxEvents,
		MaxSysExBytes:      DefaultMaxSysExBytes,
		MaxTotalSysExBytes: DefaultMaxTotalSysExBytes,
		MaxDuration:        DefaultMaxDuration,
	}
}

func (l Limits) withDefaults() Limits {
	def := DefaultLimits()
	if l.MaxFileBytes <= 0 {
		l.MaxFileBytes = def.MaxFileBytes
	}
	if l.MaxTracks <= 0 {
		l.MaxTracks = def.MaxTracks
	}
	if l.MaxEvents <= 0 {
		l.MaxEvents = def.MaxEvents
	}
	if l.MaxSysExBytes <= 0 {
		l.MaxSysExBytes = def.MaxSysExBytes
	}
	if l.MaxTotalSysExBytes <= 0 {
		l.MaxTotalSysExBytes = def.MaxTotalSysExBytes
	}
	if l.MaxDuration <= 0 {
		l.MaxDuration = def.MaxDuration
	}
	return l
}
