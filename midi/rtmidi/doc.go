// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

// Package rtmidi implements desktop hardware MIDI input and output ports using
// gitlab.com/gomidi/midi/v2/drivers/rtmididrv behind the opt-in build tag
// "ntaudio_rtmidi" (so default desktop builds need cgo only for miniaudio).
//
// Linux note: compiling with -tags ntaudio_rtmidi requires ALSA headers
// (e.g. libasound2-dev on Debian/Ubuntu) and a C++ compiler.
package rtmidi

import "time"

// Options configures the desktop rtmidi Driver.
type Options struct {
	// PollInterval controls background port hot-plug scanning when OnPortChange
	// handlers are registered (defaults to 750ms).
	PollInterval time.Duration
	// Clock stamps incoming live MIDI channel events via midi.LiveFrameForClock
	// when non-nil.
	DirectPeriodFrames uint64
}
