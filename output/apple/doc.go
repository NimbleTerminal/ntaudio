// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

// Package apple implements the Apple Output backend (visionOS, iOS, and macOS
// development/XCTest host) designed to compile into a Go c-archive
// (-buildmode=c-archive) linked by the Swift package in apple/NTAudio.
//
// How //export works in a non-main package inside an app's c-archive:
//   - Go's -buildmode=c-archive requires a `package main` root (for example an
//     app's `bridge.go`), and emits global C symbols for every
//     `//export` function across ALL imported packages.
//   - However, Go's auto-generated `<libname>.h` header only writes prototypes
//     for `//export` functions declared directly inside `package main`.
//   - Therefore, an embedding app simply imports `_ "nimbleterminal.dev/ntaudio/output/apple"`
//     (or calls `apple.SetGlobalOutput(out)`) in its `package main` bridge, and
//     Swift/Objective-C includes the hand-written `output/apple/ntaudio.h` header.
//
// Toolchain & App Store notes:
//   - `GOOS=ios GOARCH=arm64 CGO_ENABLED=1` compiled with Xcode's `xros` /
//     `xrsimulator` clang (`-target arm64-apple-xros26.0`) links cleanly into
//     visionOS apps.
//   - Ensure bitcode remains disabled (deprecated/removed in Xcode 14+), strip
//     local debug symbols only at archive export time (`STRIP_INSTALLED_PRODUCT`),
//     and declare `NSLocalNetworkUsageDescription` + Bonjour services in
//     `Info.plist` only if binding UDP OSC beyond loopback in Phase 3+.
package apple

import (
	"errors"
	"time"
)

const (
	DefaultInitialAhead = 40 * time.Millisecond
	DefaultMinAhead     = 30 * time.Millisecond
	DefaultMaxAhead     = 100 * time.Millisecond
)

var (
	ErrAppleOnly               = errors.New("apple: backend only available on darwin/ios with cgo enabled")
	ErrAlreadyStarted          = errors.New("apple: output already started")
	ErrClosed                  = errors.New("apple: output closed")
	ErrNilRenderer             = errors.New("apple: nil Renderer")
	ErrInvalidSampleRate       = errors.New("apple: sample rate out of supported range [8000, 384000] Hz")
	ErrUnsupportedSpatialGraph = errors.New("apple: post-emitter stereo stages are not supported in SystemSpatialized mode")
)

// EmitterState mirrors C ntaudio_emitter in Metal/AVFoundation right-handed
// coordinates (X east/right, Y up, Z south/back; converted from Z-up ENU
// X east, Y north, Z up via ConvertCityToAudioPos).
type EmitterState struct {
	Pos      [3]float32
	Gain     float32
	RefDist  float32
	MaxDist  float32
	Rolloff  float32
	StreamID uint32
	Flags    uint32
}

// ConvertCityToAudioPos converts Z-up ENU world coordinates
// (X east, Y north, Z up) to Metal / AVFoundation coordinates
// (X east, Y up, Z south = -north).
func ConvertCityToAudioPos(xEast, yNorth, zUp float32) [3]float32 {
	return [3]float32{xEast, zUp, -yNorth}
}
