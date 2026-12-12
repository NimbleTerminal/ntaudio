// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

//go:build !(darwin || ios) || !cgo

package apple

import (
	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/output"
)

type Output struct {
	clk *ntaudio.VirtualClock
}

func New() *Output                                               { return &Output{clk: ntaudio.NewVirtualClock(ntaudio.SampleRate)} }
func (o *Output) Start(_ output.Renderer, _ output.Config) error { return ErrAppleOnly }
func (o *Output) Stop() error                                    { return nil }
func (o *Output) Close() error                                   { return nil }
func (o *Output) Clock() ntaudio.Clock                           { return o.clk }
func (o *Output) SampleRate() int                                { return ntaudio.SampleRate }
func SetGlobalOutput(_ *Output)                                  {}
