// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

//go:build !js || !wasm

package webaudio

import (
	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/output"
)

// Output is a stub on non-WASM targets.
type Output struct {
	clk *ntaudio.VirtualClock
}

func New() *Output {
	return &Output{clk: ntaudio.NewVirtualClock(ntaudio.SampleRate)}
}

func (o *Output) Start(_ output.Renderer, _ output.Config) error { return ErrBrowserOnly }
func (o *Output) Stop() error                                    { return nil }
func (o *Output) Clock() ntaudio.Clock                           { return o.clk }
func (o *Output) SampleRate() int                                { return ntaudio.SampleRate }
func (o *Output) Mode() TransportKind                            { return "" }
func (o *Output) State() ContextState                            { return StateClosed }
