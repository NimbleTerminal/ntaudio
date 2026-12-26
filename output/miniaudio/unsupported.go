// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

//go:build !(darwin || linux || windows) || ios || !cgo

package miniaudio

import (
	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/output"
)

// Output is a stub when built without desktop cgo support.
type Output struct {
	clk *ntaudio.VirtualClock
}

func New() *Output {
	return NewWithOptions(Options{})
}

func NewWithOptions(_ Options) *Output {
	return &Output{clk: ntaudio.NewVirtualClock(ntaudio.SampleRate)}
}

func (o *Output) Start(_ output.Renderer, _ output.Config) error {
	return ErrUnsupportedPlatform
}

// HasDevice reports whether the output is playing through an audio device,
// which a build without a desktop backend never does.
func (o *Output) HasDevice() bool { return false }

func (o *Output) Stop() error          { return nil }
func (o *Output) Clock() ntaudio.Clock { return o.clk }
func (o *Output) SampleRate() int      { return ntaudio.SampleRate }
func (o *Output) Stats() Stats         { return Stats{} }
func (o *Output) SimulateRouteChange() {}
