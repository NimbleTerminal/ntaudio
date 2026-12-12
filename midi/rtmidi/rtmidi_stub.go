// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

//go:build !ntaudio_rtmidi || !cgo || js || ios

package rtmidi

import (
	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/midi"
)

// Enabled reports whether the ntaudio_rtmidi build tag and cgo are active.
const Enabled = false

type Driver struct{}

func New(_ ntaudio.Clock, _ Options) (*Driver, error) {
	return nil, midi.ErrPortsUnavailable
}

func (*Driver) Inputs() ([]midi.PortInfo, error)  { return nil, midi.ErrPortsUnavailable }
func (*Driver) Outputs() ([]midi.PortInfo, error) { return nil, midi.ErrPortsUnavailable }
func (*Driver) OpenInput(_ string, _ ntaudio.TargetID, _ midi.InputHandler) (midi.InputPort, error) {
	return nil, midi.ErrPortsUnavailable
}
func (*Driver) OpenOutput(_ string) (midi.OutputPort, error) {
	return nil, midi.ErrPortsUnavailable
}
func (*Driver) OnPortChange(_ midi.PortChangeHandler) {}
func (*Driver) Close() error                          { return nil }
