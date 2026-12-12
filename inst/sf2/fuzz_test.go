// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package sf2

import (
	"testing"

	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/internal/testutil"
)

func FuzzParseAndRenderSF2(f *testing.F) {
	f.Add(testutil.MinimalPianoSF2())
	f.Add([]byte("RIFF\x10\x00\x00\x00sfbkLIST"))
	f.Add([]byte("not an sf2"))

	lim := Limits{
		MaxFileBytes:     128 << 10,
		MaxSampleBytes:   64 << 10,
		MaxPresets:       32,
		MaxInstruments:   32,
		MaxZones:         256,
		MaxSampleHeaders: 64,
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		sf, err := ParseSoundFont(data, WithLimits(lim))
		if err != nil {
			return
		}
		// Any SoundFont that passes ParseSoundFont MUST also survive synthesis
		// across extreme MIDI keys and pitch bends without panicking!
		cfg := SynthConfig{
			SampleRate:            48000,
			MaxPolyphony:          16,
			EnableReverbAndChorus: false,
		}
		sy, err := NewSynth(sf, cfg)
		if err != nil {
			return
		}
		sy.Handle(ntaudio.NoteOnEvent(0, 0, 0, 0, 127))
		sy.Handle(ntaudio.NoteOnEvent(0, 0, 0, 60, 100))
		sy.Handle(ntaudio.NoteOnEvent(0, 0, 0, 127, 127))
		sy.Handle(ntaudio.PitchBendEvent(0, 0, 0, 16383))
		var left, right [128]float32
		sy.Render(left[:], right[:])
	})
}
