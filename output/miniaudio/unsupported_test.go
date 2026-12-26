// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

//go:build !(darwin || linux || windows) || ios || !cgo

package miniaudio

import (
	"errors"
	"testing"

	"nimbleterminal.dev/ntaudio/output"
)

func TestHasDeviceIsFalseWithoutADesktopBackend(t *testing.T) {
	out := New()
	if err := out.Start(nil, output.Config{}); !errors.Is(err, ErrUnsupportedPlatform) {
		t.Fatalf("Start returned %v, want ErrUnsupportedPlatform", err)
	}
	if out.HasDevice() {
		t.Error("HasDevice on a build with no desktop backend")
	}
}
