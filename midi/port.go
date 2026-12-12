// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package midi

import (
	"errors"

	"nimbleterminal.dev/ntaudio"
)

// ErrPortsUnavailable is returned on surfaces without a compiled MIDI port backend.
var ErrPortsUnavailable = errors.New("midi: hardware/system MIDI ports unavailable on this build or surface")

// PortInfo describes an enumerated MIDI input or output port.
type PortInfo struct {
	ID           string
	Name         string
	Manufacturer string
}

// InputHandler receives live MIDI messages from an InputPort.
// Live channel messages arrive as Event values (with Frame set by the caller or
// port timestamp mapper); variable-length SysEx arrives in sysex.
type InputHandler func(ev ntaudio.Event, sysex []byte)

// InputPort represents an opened live MIDI input port.
type InputPort interface {
	Info() PortInfo
	Close() error
}

// OutputPort represents an opened live MIDI output port (e.g., to drive a digital piano).
type OutputPort interface {
	Info() PortInfo
	Send(ev ntaudio.Event) error
	SendSysEx(payload []byte) error
	Close() error
}

// PortChangeHandler notifies applications of MIDI hot-plug connect/disconnect transitions.
type PortChangeHandler func(inputs []PortInfo, outputs []PortInfo)

// Driver enumerates and opens live MIDI ports on a surface (rtmidi on desktop
// with build tag ntaudio_rtmidi, Web MIDI on js/wasm).
type Driver interface {
	Inputs() ([]PortInfo, error)
	Outputs() ([]PortInfo, error)
	OpenInput(id string, target ntaudio.TargetID, fn InputHandler) (InputPort, error)
	OpenOutput(id string) (OutputPort, error)
	OnPortChange(fn PortChangeHandler)
	Close() error
}
