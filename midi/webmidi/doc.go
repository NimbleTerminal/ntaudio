// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

// Package webmidi implements browser MIDI input and output ports via the W3C
// Web MIDI API (navigator.requestMIDIAccess) using syscall/js on js/wasm,
// handling user permission prompts, browsers without Web MIDI support, and
// hot-plug port state transitions.
package webmidi

import "errors"

// ErrSyncJSCallback is returned when RequestAccess is called synchronously
// inside a js.FuncOf callback without spawning a goroutine, which would
// otherwise deadlock Go's single-threaded WASM event loop.
var ErrSyncJSCallback = errors.New("webmidi: RequestAccess cannot block inside a synchronous js.FuncOf callback; spawn a goroutine or use RequestAccessAsync")

// Options configures browser Web MIDI access.
type Options struct {
	// SysEx requests system-exclusive message permission in requestMIDIAccess({sysex: true}).
	SysEx bool
}
