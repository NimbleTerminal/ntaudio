// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

//go:build !js || !wasm

package webaudio

import (
	"context"

	"nimbleterminal.dev/ntaudio/input"
)

func ListDevices(_ context.Context) ([]input.DeviceInfo, error) {
	return nil, input.ErrUnsupported
}

func RequestPermission(_ context.Context) error {
	return input.ErrUnsupported
}

// Stream is a stub on non-wasm targets.
type Stream struct{}

func Open(_ context.Context, _ input.Config) (*Stream, error) {
	return nil, input.ErrUnsupported
}

func (s *Stream) Config() input.Config               { return input.Config{} }
func (s *Stream) DeviceName() string                 { return "" }
func (s *Stream) SampleRate() int                    { return input.DefaultSampleRate }
func (s *Stream) Channels() int                      { return input.DefaultChannels }
func (s *Stream) State() input.State                 { return input.StateClosed }
func (s *Stream) Levels() input.LevelSnapshot        { return input.LevelSnapshot{} }
func (s *Stream) ReadFloat32([]float32) (int, error) { return 0, input.ErrUnsupported }
func (s *Stream) Pause() error                       { return input.ErrUnsupported }
func (s *Stream) Resume(context.Context) error       { return input.ErrUnsupported }
func (s *Stream) Close() error                       { return nil }
