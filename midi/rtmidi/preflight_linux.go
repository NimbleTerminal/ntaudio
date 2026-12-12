// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

//go:build ntaudio_rtmidi && cgo && linux

package rtmidi

import (
	"fmt"
	"os"

	"nimbleterminal.dev/ntaudio/midi"
)

func preflightOSMIDI() error {
	f, err := os.Open("/dev/snd/seq")
	if err != nil {
		return fmt.Errorf("%w: ALSA sequencer unavailable: %v", midi.ErrPortsUnavailable, err)
	}
	_ = f.Close()
	return nil
}
