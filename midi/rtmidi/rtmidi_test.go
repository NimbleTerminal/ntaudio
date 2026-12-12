// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package rtmidi

import (
	"errors"
	"testing"

	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/midi"
)

func TestDriverBuildTagBehavior(t *testing.T) {
	clk := ntaudio.NewVirtualClock(48000)
	drv, err := New(clk, Options{})
	if !Enabled {
		if !errors.Is(err, midi.ErrPortsUnavailable) {
			t.Fatalf("expected ErrPortsUnavailable without ntaudio_rtmidi tag, got %v", err)
		}
		return
	}
	if err != nil {
		t.Skipf("rtmididrv unavailable in current test environment: %v", err)
	}
	defer drv.Close()

	ins, err := drv.Inputs()
	if err != nil {
		t.Fatalf("Inputs: %v", err)
	}
	outs, err := drv.Outputs()
	if err != nil {
		t.Fatalf("Outputs: %v", err)
	}
	t.Logf("rtmidi enumerated %d inputs and %d outputs", len(ins), len(outs))
}
