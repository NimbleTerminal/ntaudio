// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package pcm

import (
	"encoding/binary"
	"math"
	"testing"
	"time"
)

func FuzzPCMChunkFraming(f *testing.F) {
	seed := make([]byte, 32)
	for i := 0; i+4 <= len(seed); i += 4 {
		binary.LittleEndian.PutUint32(seed[i:i+4], math.Float32bits(0.5))
	}
	f.Add(seed, uint8(2), uint64(1), int64(0), uint8(0), float32(1.5))
	f.Add([]byte{1, 2, 3}, uint8(6), uint64(2), int64(-10), uint8(3), float32(math.NaN()))

	rates := [...]int{8000, 22050, 44100, 48000, 96000}

	f.Fuzz(func(t *testing.T, raw []byte, cfgByte uint8, gen uint64, ptsNs int64, flags uint8, gain float32) {
		if len(raw) > 4096 {
			raw = raw[:4096]
		}
		ch := int(cfgByte%8) + 1
		sr := rates[int(cfgByte/8)%len(rates)]

		src, err := New(Config{
			SampleRate:     sr,
			Channels:       ch,
			JitterBuffer:   2 * time.Millisecond,
			BufferCapacity: 40 * time.Millisecond,
			Limits: Limits{
				MinSampleRate:  8000,
				MaxSampleRate:  192000,
				MaxChannels:    8,
				MaxChunkFrames: 128,
				MaxBuffer:      time.Second,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = src.Close() }()

		src.SetGain(gain)
		if g := src.Gain(); math.IsNaN(float64(g)) || g < 0 || g > 1.0 {
			t.Fatalf("Gain() = %v escaped [0, 1] unity cap", g)
		}

		meta := ChunkMeta{
			Generation:    gen,
			PTS:           time.Duration(ptsNs),
			Discontinuity: (flags & 1) != 0,
			EOF:           (flags & 2) != 0,
		}

		if (flags & 4) == 0 {
			f32 := make([]float32, len(raw)/4)
			for i := range f32 {
				f32[i] = math.Float32frombits(binary.LittleEndian.Uint32(raw[i*4 : i*4+4]))
			}
			_, _ = src.WriteFloat32(f32, meta)
		} else {
			i16 := make([]int16, len(raw)/2)
			for i := range i16 {
				i16[i] = int16(binary.LittleEndian.Uint16(raw[i*2 : i*2+2]))
			}
			_, _ = src.WriteInt16(i16, meta)
		}

		var outL, outR, mono [128]float32
		src.Render(0, outL[:], outR[:])
		for i := range outL {
			if math.IsNaN(float64(outL[i])) || math.IsInf(float64(outL[i]), 0) || math.Abs(float64(outL[i])) > 1.0 {
				t.Fatalf("Render outL[%d] = %v escaped [-1, 1]", i, outL[i])
			}
			if math.IsNaN(float64(outR[i])) || math.IsInf(float64(outR[i]), 0) || math.Abs(float64(outR[i])) > 1.0 {
				t.Fatalf("Render outR[%d] = %v escaped [-1, 1]", i, outR[i])
			}
		}
		src.RenderMono(128, mono[:], outL[:64], outR[:64])
		for i := range mono {
			if math.IsNaN(float64(mono[i])) || math.IsInf(float64(mono[i]), 0) || math.Abs(float64(mono[i])) > 1.0 {
				t.Fatalf("RenderMono mono[%d] = %v escaped [-1, 1]", i, mono[i])
			}
		}
	})
}
