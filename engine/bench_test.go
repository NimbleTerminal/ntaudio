// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package engine_test

import (
	"fmt"
	"math"
	"testing"

	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/engine"
	"nimbleterminal.dev/ntaudio/engine/spatial"
	"nimbleterminal.dev/ntaudio/inst/sf2"
	"nimbleterminal.dev/ntaudio/internal/testutil"
)

const maxBenchVoices = 2048

func buildActiveVoiceEngine(tb testing.TB, voices int) *engine.Engine {
	tb.Helper()
	if voices < 1 || voices > maxBenchVoices {
		tb.Fatalf("voices %d outside supported benchmark range [1, %d]", voices, maxBenchVoices)
	}
	font, err := sf2.ParseSoundFont(testutil.MinimalPianoSF2())
	if err != nil {
		tb.Fatal(err)
	}

	gb := engine.NewGraphBuilder(engine.DefaultMaxBlockFrames)
	channels := [...]uint8{0, 1, 2, 3, 4, 5, 6, 7, 8, 10, 11, 12, 13, 14, 15}

	remaining := voices
	synthIdx := 0
	for remaining > 0 {
		batch := min(remaining, sf2.DefaultMaxPolyphony)
		cfg := sf2.DefaultSynthConfig()
		cfg.SampleRate = ntaudio.SampleRate
		cfg.MaxPolyphony = sf2.DefaultMaxPolyphony
		cfg.EnableReverbAndChorus = true
		sy, err := sf2.NewSynth(font, cfg)
		if err != nil {
			tb.Fatal(err)
		}

		started := 0
		for k := uint8(12); k < 108 && started < batch; k++ {
			for _, ch := range channels {
				if started >= batch {
					break
				}
				sy.Handle(ntaudio.Event{
					Kind: ntaudio.EventNoteOn,
					Chan: ch,
					A:    k,
					B:    96,
				})
				started++
			}
		}
		if started != batch {
			tb.Fatalf("started %d voices in synth %d, want %d", started, synthIdx, batch)
		}

		srcID := ntaudio.TargetID(synthIdx*2 + 1)
		emID := ntaudio.TargetID(synthIdx*2 + 2)
		streamID := ntaudio.StreamID(synthIdx + 1)
		instNode := engine.NewInstrumentSource(srcID, sy, nil)
		gb.AddEmitter(emID, streamID, instNode, 0, spatial.EmitterParams{
			Pos:     [3]float32{1.5, 3.0, 0.0},
			Gain:    0.85,
			RefDist: 1.0,
			MaxDist: 50.0,
			Rolloff: 1.0,
		}, nil)

		remaining -= batch
		synthIdx++
	}

	eng := engine.New(engine.Config{SampleRate: ntaudio.SampleRate})
	eng.SwapGraph(gb.Build())

	// Warm up 4 blocks so envelopes reach steady sustain and verify non-silent output:
	warmL := make([]float32, 256)
	warmR := make([]float32, 256)
	var peak float32
	for i := 0; i < 4; i++ {
		eng.Render(uint64(i*256), warmL, warmR)
		for j := range warmL {
			al := float32(math.Abs(float64(warmL[j])))
			ar := float32(math.Abs(float64(warmR[j])))
			if al > peak {
				peak = al
			}
			if ar > peak {
				peak = ar
			}
		}
	}
	if peak <= 0.01 {
		tb.Fatalf("expected non-silent warmup output for %d voices, got peak=%g", voices, peak)
	}
	return eng
}

func TestBuildActiveVoiceEngineHighVoiceCountAndCap(t *testing.T) {
	// Verify 1024 voices (4 x 256-voice synths) starts and renders non-silently without under-counting:
	eng := buildActiveVoiceEngine(t, 1024)
	outL := make([]float32, 256)
	outR := make([]float32, 256)
	eng.Render(1024, outL, outR)
}

func BenchmarkEngineRenderVoices(b *testing.B) {
	const (
		blockFrames   = 256
		blockBudgetNs = (float64(blockFrames) * 1e9) / float64(ntaudio.SampleRate) // 5,333,333.33 ns = 5.333 ms
	)

	for _, voices := range []int{64, 128, 256} {
		b.Run(fmt.Sprintf("Voices_%d", voices), func(b *testing.B) {
			eng := buildActiveVoiceEngine(b, voices)
			outL := make([]float32, blockFrames)
			outR := make([]float32, blockFrames)

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				eng.Render(uint64((i+4)*blockFrames), outL, outR)
			}
			b.StopTimer()

			nsPerOp := float64(b.Elapsed().Nanoseconds()) / float64(b.N)
			usPerBlock := nsPerOp / 1000.0
			pctBudget := (nsPerOp / blockBudgetNs) * 100.0
			b.ReportMetric(usPerBlock, "us/block")
			b.ReportMetric(pctBudget, "%_rt_budget")
		})
	}
}
