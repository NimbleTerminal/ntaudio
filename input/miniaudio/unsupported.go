// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

//go:build !(darwin || linux || windows) || ios || !cgo

package miniaudio

import (
	"context"

	"nimbleterminal.dev/ntaudio/input"
)

func ListDevices() ([]input.DeviceInfo, error) {
	return nil, input.ErrUnsupported
}

func ListDevicesWithOptions(_ Options) ([]input.DeviceInfo, error) {
	return nil, input.ErrUnsupported
}

// Stream is a stub when built without desktop cgo support.
type Stream struct{}

func Open(_ context.Context, _ input.Config) (*Stream, error) {
	return nil, input.ErrUnsupported
}

func OpenWithOptions(_ context.Context, _ input.Config, _ Options) (*Stream, error) {
	return nil, input.ErrUnsupported
}

func (s *Stream) Config() input.Config               { return input.Config{} }
func (s *Stream) DeviceName() string                 { return "" }
func (s *Stream) SampleRate() int                    { return input.DefaultSampleRate }
func (s *Stream) Channels() int                      { return input.DefaultChannels }
func (s *Stream) State() input.State                 { return input.StateClosed }
func (s *Stream) Levels() input.LevelSnapshot        { return input.LevelSnapshot{} }
func (s *Stream) Stats() Stats                       { return Stats{} }
func (s *Stream) ReadFloat32([]float32) (int, error) { return 0, input.ErrUnsupported }
func (s *Stream) Pause() error                       { return input.ErrUnsupported }
func (s *Stream) Resume(context.Context) error       { return input.ErrUnsupported }
func (s *Stream) SimulateRouteChange()               {}
func (s *Stream) Close() error                       { return nil }
