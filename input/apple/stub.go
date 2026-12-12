// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

//go:build !(darwin || ios) || !cgo

package apple

import (
	"context"

	"nimbleterminal.dev/ntaudio/input"
)

type PlatformHooks struct {
	OnStart func(sampleRate, channels int, echoCancellation bool) error
	OnPause func()
	OnClose func()
}

func SetPlatformHooks(_ PlatformHooks) {}

type Stream struct{}

func GetGlobalStream() *Stream { return nil }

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
