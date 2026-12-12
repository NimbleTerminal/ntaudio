// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

//go:build ntaudio_rtmidi && cgo && !darwin && !linux && !js && !ios

package rtmidi

func preflightOSMIDI() error { return nil }
