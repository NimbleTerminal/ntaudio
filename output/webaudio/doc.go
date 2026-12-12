// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

// Package webaudio implements the browser Output backend (GOOS=js GOARCH=wasm),
// designed to run inside a dedicated Web Worker while a tiny hand-written JS
// AudioWorkletProcessor consumes audio on the browser's real-time audio thread.
//
// Transport selection (decided at runtime):
//   - Preferred ("sab"): SharedArrayBuffer + Atomics ring (starting depth 60 ms,
//     adaptive [45 ms, 200 ms]) when crossOriginIsolated is true.
//   - Fallback ("messageport"): Direct Worker <-> AudioWorklet MessagePort chunk
//     stream (starting depth 100 ms, adaptive [80 ms, 200 ms]) when COOP/COEP
//     headers are unavailable.
package webaudio

import (
	"errors"
	"time"
)

const (
	DefaultSABInitialAhead  = 60 * time.Millisecond
	DefaultSABMinAhead      = 45 * time.Millisecond
	DefaultSABMaxAhead      = 200 * time.Millisecond
	DefaultPortInitialAhead = 100 * time.Millisecond
	DefaultPortMinAhead     = 80 * time.Millisecond
	DefaultPortMaxAhead     = 200 * time.Millisecond
	WebAudioQuantumFrames   = 128
)

var (
	ErrBrowserOnly    = errors.New("webaudio: backend only available under GOOS=js GOARCH=wasm")
	ErrAlreadyStarted = errors.New("webaudio: output already started")
	ErrNilRenderer    = errors.New("webaudio: nil Renderer")
	ErrMissingBridge  = errors.New("webaudio: missing JS transport configuration")
)

// TransportKind identifies how samples cross from the Go Worker to the AudioWorkletProcessor.
type TransportKind string

const (
	TransportSAB         TransportKind = "sab"
	TransportMessagePort TransportKind = "messageport"
)

// ContextState mirrors WebAudio's AudioContextState for UI user-gesture prompts.
type ContextState string

const (
	StateSuspended ContextState = "suspended"
	StateRunning   ContextState = "running"
	StateClosed    ContextState = "closed"
)
