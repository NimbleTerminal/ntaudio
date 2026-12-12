// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package midi

import (
	"bytes"
	"testing"
	"time"

	"nimbleterminal.dev/ntaudio"
)

func FuzzParseSMF(f *testing.F) {
	// Seed minimal Format 0 SMF
	minSMF := []byte{
		'M', 'T', 'h', 'd', 0, 0, 0, 6, 0, 0, 0, 1, 0x01, 0xE0,
		'M', 'T', 'r', 'k', 0, 0, 0, 12,
		0x00, 0x90, 60, 100,
		0x78, 0x90, 60, 0,
		0x00, 0xFF, 0x2F, 0x00,
	}
	f.Add(minSMF)
	// Repeated GM System On SysEx messages (each expanding to 2 TimedEvents):
	gmResetSMF := []byte{
		'M', 'T', 'h', 'd', 0, 0, 0, 6, 0, 0, 0, 1, 0x01, 0xE0,
		'M', 'T', 'r', 'k', 0, 0, 0, 20,
		0x00, 0xF0, 0x05, 0x7E, 0x7F, 0x09, 0x01, 0xF7,
		0x00, 0xF0, 0x05, 0x7E, 0x7F, 0x09, 0x01, 0xF7,
		0x00, 0xFF, 0x2F, 0x00,
	}
	f.Add(gmResetSMF)
	f.Add([]byte("MThd\x00\x00\x00\x06\x00\x01\xff\xff\x01\xe0"))
	f.Add([]byte("not midi"))

	lim := Limits{
		MaxFileBytes:       64 << 10,
		MaxTracks:          16,
		MaxEvents:          4096,
		MaxSysExBytes:      1024,
		MaxTotalSysExBytes: 4096,
		MaxDuration:        time.Hour,
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		parsed, err := Parse(data, WithLimits(lim))
		if err != nil {
			return
		}
		if parsed.TrackCount() > lim.MaxTracks {
			t.Fatalf("TrackCount %d > %d", parsed.TrackCount(), lim.MaxTracks)
		}
		if len(parsed.Events()) > lim.MaxEvents {
			t.Fatalf("Events %d > %d", len(parsed.Events()), lim.MaxEvents)
		}
		if parsed.Duration() > lim.MaxDuration {
			t.Fatalf("Duration %v > %v", parsed.Duration(), lim.MaxDuration)
		}
		// Verify events are in non-decreasing Time order
		evs := parsed.Events()
		for i := 1; i < len(evs); i++ {
			if evs[i].Time < evs[i-1].Time {
				t.Fatalf("non-monotonic event time at %d: %v < %v", i, evs[i].Time, evs[i-1].Time)
			}
		}
	})
}

func FuzzParseLiveMIDI(f *testing.F) {
	f.Add([]byte{0x90, 60, 100})
	f.Add([]byte{0x80, 60, 0})
	f.Add([]byte{0xB0, 121, 0})
	f.Add([]byte{0xC2, 12})
	f.Add([]byte{0xE3, 0x00, 0x40})
	f.Add([]byte{0xF0, 0x7E, 0x7F, 0x09, 0x01, 0xF7})
	f.Add([]byte{0xF0, 0x90, 0xF7})
	f.Add([]byte{0xFF})

	f.Fuzz(func(t *testing.T, raw []byte) {
		ev, sysex, ok := ParseLiveBytes(raw, 5, 777)
		if ok {
			if sysex != nil {
				if len(sysex) > DefaultMaxLiveSysExBytes {
					t.Fatalf("parsed SysEx len %d > %d", len(sysex), DefaultMaxLiveSysExBytes)
				}
				for i, b := range sysex {
					if b >= 0x80 {
						t.Fatalf("SysEx byte %d >= 0x80: 0x%02x", i, b)
					}
				}
				if len(sysex) > 0 {
					framed, err := FrameSysEx(sysex)
					if err != nil {
						t.Fatalf("FrameSysEx failed on parsed payload: %v", err)
					}
					_, sysex2, ok2 := ParseLiveBytes(framed, 5, 777)
					if !ok2 || !bytes.Equal(sysex2, sysex) {
						t.Fatalf("SysEx round-trip mismatch: ok=%v", ok2)
					}
				}
			}
			if ev.Kind != ntaudio.EventInvalid {
				var dst [3]byte
				n, encOk := EncodeLiveEvent(ev, dst[:])
				if !encOk || n < 1 || n > 3 {
					t.Fatalf("EncodeLiveEvent failed for parsed kind %v: ok=%v n=%d", ev.Kind, encOk, n)
				}
				if err := EncodeLiveEventMessages(ev, func(pkt []byte) error {
					if len(pkt) < 1 || len(pkt) > 3 {
						t.Fatalf("unexpected encoded packet len %d", len(pkt))
					}
					return nil
				}); err != nil {
					t.Fatalf("EncodeLiveEventMessages failed: %v", err)
				}
			}
		}

		if len(raw) <= 2048 {
			if framed, err := FrameSysEx(raw); err == nil {
				if len(framed) < 2 || framed[0] != 0xF0 || framed[len(framed)-1] != 0xF7 {
					t.Fatalf("invalid FrameSysEx framing: %x", framed)
				}
				for i, b := range framed[1 : len(framed)-1] {
					if b >= 0x80 {
						t.Fatalf("FrameSysEx leaked status byte at %d: 0x%02x", i, b)
					}
				}
			}
		}
	})
}
