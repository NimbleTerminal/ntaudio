// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package mediabox_test

import (
	"math"
	"testing"
	"time"

	"nimbleterminal.dev/ntaudio/source/mediabox"
)

func FuzzParseAndWriteWireAudio(f *testing.F) {
	validStereo := encodeWireAudioPayload(1, 1, 0, 2, 0, []int16{1000, -1000, 2000, -2000})
	validMono := encodeWireAudioPayload(1, 1, 0, 4, mediabox.AudioFlagDiscontinuity, []int16{500, -500, 1500, -1500})
	hugeFramesLie := encodeWireAudioPayload(1, 1, 0, 0xffffffff, 0, []int16{1, 2})

	f.Add(validStereo, validStereo, uint64(4), true)
	f.Add(validMono, hugeFramesLie, uint64(4), false)
	f.Add([]byte("short"), []byte{}, uint64(0), true)

	f.Fuzz(func(t *testing.T, p1, p2 []byte, maxGen uint64, stereo bool) {
		if len(p1) > 16384 {
			p1 = p1[:16384]
		}
		if len(p2) > 16384 {
			p2 = p2[:16384]
		}
		ad, err := mediabox.New(mediabox.Config{
			JitterBuffer:   2 * time.Millisecond,
			BufferCapacity: 50 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ad.Close() }()

		ch := 1
		if stereo {
			ch = 2
		}
		if err := ad.Configure(mediabox.AudioConfig{
			Rate:           mediabox.AudioSampleRate,
			Channels:       ch,
			MaxChunkFrames: 256,
		}); err != nil {
			t.Fatal(err)
		}
		ad.SetGain(2.5) // must clamp at unity <= 1.0

		for _, payload := range [][]byte{p1, p2} {
			_, wErr := ad.ParseAndWriteWireAudio(payload, maxGen)
			if wErr != nil && (!ad.Closed() || !ad.Violated()) {
				t.Fatalf("ParseAndWriteWireAudio error %v did not close+violate adapter", wErr)
			}
		}

		var outL, outR [128]float32
		ad.Source().Render(0, outL[:], outR[:])
		for i := range outL {
			lv := float64(outL[i])
			rv := float64(outR[i])
			if math.IsNaN(lv) || math.IsInf(lv, 0) || math.Abs(lv) > 1.0 {
				t.Fatalf("outL[%d] out of finite unity bounds: %v", i, outL[i])
			}
			if math.IsNaN(rv) || math.IsInf(rv, 0) || math.Abs(rv) > 1.0 {
				t.Fatalf("outR[%d] out of finite unity bounds: %v", i, outR[i])
			}
		}
	})
}
