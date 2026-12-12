// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

// Package osc implements a bounded, pure-Go Open Sound Control (OSC 1.0) packet
// codec, NTP timetag converter, linear-time non-panicking address pattern
// matcher, control-side scene/engine router, and discovery responder.
//
// Codec and transport are strictly separated: this package has zero network or
// platform dependencies and compiles identically on desktop, WebAssembly, and
// Apple devices.
package osc

import (
	"errors"
	"time"
)

const (
	DefaultMaxPacketBytes    = 64 * 1024
	DefaultMaxBundleDepth    = 8
	DefaultMaxBundleElements = 1024
	DefaultMaxArgs           = 128
	DefaultMaxAddressBytes   = 256
	DefaultMaxBlobBytes      = 64 * 1024
	DefaultMaxFutureSchedule = 60 * time.Second
)

var (
	ErrEmptyPacket           = errors.New("osc: empty packet")
	ErrPacketTooLarge        = errors.New("osc: packet exceeds MaxPacketBytes")
	ErrInvalidPadding        = errors.New("osc: packet or field violates 4-byte OSC alignment/padding")
	ErrInvalidAddress        = errors.New("osc: invalid or overlong OSC address")
	ErrInvalidPattern        = errors.New("osc: invalid OSC address pattern")
	ErrInvalidTypeTag        = errors.New("osc: invalid or unterminated OSC type tag string")
	ErrUnsupportedTypeTag    = errors.New("osc: unsupported OSC type tag")
	ErrTooManyArgs           = errors.New("osc: argument count exceeds MaxArgs")
	ErrBlobTooLarge          = errors.New("osc: blob argument exceeds MaxBlobBytes")
	ErrBundleTooDeep         = errors.New("osc: nested bundle exceeds MaxBundleDepth")
	ErrTooManyBundleElements = errors.New("osc: bundle element count exceeds MaxBundleElements")
	ErrInvalidBundleElement  = errors.New("osc: invalid bundle header or element framing")
	ErrCorruptPacket         = errors.New("osc: corrupt packet")
)

// Limits bounds untrusted incoming OSC packets before allocating slices.
type Limits struct {
	MaxPacketBytes    int
	MaxBundleDepth    int
	MaxBundleElements int
	MaxArgs           int
	MaxAddressBytes   int
	MaxBlobBytes      int
	MaxFutureSchedule time.Duration
}

// DefaultLimits returns conservative defensive bounds for untrusted network OSC traffic.
func DefaultLimits() Limits {
	return Limits{
		MaxPacketBytes:    DefaultMaxPacketBytes,
		MaxBundleDepth:    DefaultMaxBundleDepth,
		MaxBundleElements: DefaultMaxBundleElements,
		MaxArgs:           DefaultMaxArgs,
		MaxAddressBytes:   DefaultMaxAddressBytes,
		MaxBlobBytes:      DefaultMaxBlobBytes,
		MaxFutureSchedule: DefaultMaxFutureSchedule,
	}
}

// WithDefaults returns a copy of l with zero/non-positive fields filled from DefaultLimits().
func (l Limits) WithDefaults() Limits {
	return l.withDefaults()
}

func (l Limits) withDefaults() Limits {
	d := DefaultLimits()
	if l.MaxPacketBytes <= 0 {
		l.MaxPacketBytes = d.MaxPacketBytes
	}
	if l.MaxBundleDepth <= 0 {
		l.MaxBundleDepth = d.MaxBundleDepth
	}
	if l.MaxBundleElements <= 0 {
		l.MaxBundleElements = d.MaxBundleElements
	}
	if l.MaxArgs <= 0 {
		l.MaxArgs = d.MaxArgs
	}
	if l.MaxAddressBytes <= 0 {
		l.MaxAddressBytes = d.MaxAddressBytes
	}
	if l.MaxBlobBytes <= 0 {
		l.MaxBlobBytes = d.MaxBlobBytes
	}
	if l.MaxFutureSchedule <= 0 {
		l.MaxFutureSchedule = d.MaxFutureSchedule
	}
	return l
}
