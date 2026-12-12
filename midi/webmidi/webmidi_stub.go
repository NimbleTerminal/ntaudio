// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

//go:build !(js && wasm)

package webmidi

import (
	"context"

	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/midi"
)

type Driver struct{}

func RequestAccess(ctx context.Context, _ ntaudio.Clock, _ Options) (*Driver, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	return nil, midi.ErrPortsUnavailable
}

func RequestAccessAsync(ctx context.Context, _ ntaudio.Clock, _ Options, cb func(*Driver, error)) {
	if cb == nil {
		return
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			go cb(nil, err)
			return
		}
	}
	go cb(nil, midi.ErrPortsUnavailable)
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
