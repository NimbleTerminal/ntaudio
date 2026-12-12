// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

//go:build ntaudio_rtmidi && cgo && darwin && !ios

package rtmidi

/*
#cgo LDFLAGS: -framework CoreMIDI -framework CoreFoundation
#include <CoreMIDI/CoreMIDI.h>
#include <CoreFoundation/CoreFoundation.h>

static int ntaudio_coremidi_preflight(void) {
    MIDIClientRef client = 0;
    CFStringRef name = CFSTR("ntaudio-preflight");
    OSStatus st = MIDIClientCreate(name, NULL, NULL, &client);
    if (st != noErr) {
        return (int)st;
    }
    MIDIClientDispose(client);
    return 0;
}
*/
import "C"

import (
	"fmt"

	"nimbleterminal.dev/ntaudio/midi"
)

func preflightOSMIDI() error {
	if st := int(C.ntaudio_coremidi_preflight()); st != 0 {
		return fmt.Errorf("%w: CoreMIDI client unavailable (OSStatus %d)", midi.ErrPortsUnavailable, st)
	}
	return nil
}
