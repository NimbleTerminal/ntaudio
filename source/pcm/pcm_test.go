// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package pcm

import (
	"errors"
	"math"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"nimbleterminal.dev/ntaudio"
)

func TestPCMSourceResamplingJitterFlushAndZeroAllocs(t *testing.T) {
	// 44.1 kHz mono int16 feeder -> 48 kHz stereo float32 engine render
	src, err := New(Config{
		SampleRate:     44100,
		Channels:       1,
		EngineRate:     48000,
		JitterBuffer:   50 * time.Millisecond,
		BufferCapacity: 500 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	chunk := make([]int16, 1024)
	for i := range chunk {
		ph := 2.0 * math.Pi * 440.0 * float64(i) / 44100.0
		chunk[i] = int16(math.Round(math.Sin(ph) * 16000.0))
	}

	left := make([]float32, 256)
	right := make([]float32, 256)

	// Before jitter buffer reaches 50 ms (~2205 frames), Render outputs silence with 0 underruns:
	ok, err := src.WriteInt16(chunk, ChunkMeta{Generation: 1, PTS: 0})
	if !ok || err != nil {
		t.Fatalf("WriteInt16 #1: ok=%v err=%v", ok, err)
	}
	src.Render(0, left, right)
	for i := range left {
		if left[i] != 0 || right[i] != 0 {
			t.Fatalf("expected pre-jitter silence at %d, got (%g,%g)", i, left[i], right[i])
		}
	}
	if src.Underruns() != 0 {
		t.Fatalf("expected 0 underruns during initial jitter priming, got %d", src.Underruns())
	}

	// Prime past 50 ms:
	for k := 1; k < 6; k++ {
		pts := time.Duration(int64(k*1024)*1_000_000_000/44100) * time.Nanosecond
		ok, err := src.WriteInt16(chunk, ChunkMeta{Generation: 1, PTS: pts})
		if !ok || err != nil {
			t.Fatalf("WriteInt16 #%d: ok=%v err=%v", k+1, ok, err)
		}
	}

	// Verify ZERO heap allocations on both WriteInt16 and Render!
	stepK := 6
	allocs := testing.AllocsPerRun(100, func() {
		src.Render(uint64(stepK*256), left, right)
		pts := time.Duration(int64(stepK*1024)*1_000_000_000/44100) * time.Nanosecond
		_, _ = src.WriteInt16(chunk[:256], ChunkMeta{Generation: 1, PTS: pts})
		stepK++
	})
	if allocs != 0 {
		t.Fatalf("PCM WriteInt16 + Render allocs = %v, want 0", allocs)
	}

	// Flush(2): stale generation 1 chunk is dropped benignly; buffered audio is cleared!
	src.Flush(2)
	ok, err = src.WriteInt16(chunk, ChunkMeta{Generation: 1, PTS: 10 * time.Second})
	if !ok || err != nil {
		t.Fatalf("stale generation write should return (true, nil), got (%v, %v)", ok, err)
	}
	if src.BufferedFrames() != 0 {
		t.Fatalf("expected 0 buffered frames after stale write post-Flush(2), got %d", src.BufferedFrames())
	}

	// Drain to underrun check on fresh generation 2:
	for k := 0; k < 4; k++ {
		pts := 30*time.Second + time.Duration(int64(k*1024)*1_000_000_000/44100)
		_, _ = src.WriteInt16(chunk, ChunkMeta{Generation: 2, PTS: pts})
	}
	clk := ntaudio.NewVirtualClock(48000)
	clk.SetLatencyFrames(256)
	for b := 0; b < 40; b++ {
		f := clk.PlayedFrames()
		src.Render(f, left, right)
		clk.Advance(256)
		if b == 2 {
			mt, valid := src.AudibleMediaTime(clk)
			if !valid || mt < 29*time.Second || mt > 31*time.Second {
				t.Fatalf("unexpected AudibleMediaTime around 30s seek: %v (valid=%v)", mt, valid)
			}
		}
	}
	if src.Underruns() == 0 {
		t.Fatal("expected underrun counter > 0 after feeder stall")
	}
}

func TestHostileFeederViolationsFloodsBackwardsPTSAndUnityLimiter(t *testing.T) {
	// 1. Invalid config rejected up front:
	if _, err := New(Config{SampleRate: 999999, Channels: 2}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for bad rate, got %v", err)
	}
	if _, err := New(Config{SampleRate: 48000, Channels: 99}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for bad channels, got %v", err)
	}

	// 2. Flood backpressure (WriteFloat32 returns false, nil without blocking)
	//    + backwards PTS triggers flush-and-resync
	//    + hostile full-scale / NaN / Inf + SetGain(10.0) held strictly <= 1.0!
	src, err := New(Config{
		SampleRate:     48000,
		Channels:       2,
		JitterBuffer:   20 * time.Millisecond,
		BufferCapacity: 100 * time.Millisecond,
		Limits: Limits{
			MaxChunkFrames: 1024,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	src.SetGain(50.0) // hostile gain attempt -> clamped to 1.0!
	if src.Gain() != 1.0 {
		t.Fatalf("Gain() = %g, want 1.0", src.Gain())
	}

	loud := make([]float32, 512*2)
	for i := 0; i < 512; i++ {
		loud[i*2] = 100.0 // +40 dBFS hostile overload
		loud[i*2+1] = float32(math.NaN())
	}
	loud[2] = float32(math.Inf(1))
	loud[3] = -100.0

	// Flood until full -> must return (false, nil) without blocking:
	sawFull := false
	for i := 0; i < 100; i++ {
		ok, err := src.WriteFloat32(loud, ChunkMeta{
			Generation: 1,
			PTS:        time.Duration(i) * 512 * time.Second / 48000,
		})
		if err != nil {
			t.Fatalf("unexpected flood error: %v", err)
		}
		if !ok {
			sawFull = true
			break
		}
	}
	if !sawFull {
		t.Fatal("expected non-blocking backpressure (false, nil) on flood")
	}

	// Render and verify every output sample is finite and within [-1.0, +1.0]:
	outL := make([]float32, 256)
	outR := make([]float32, 256)
	src.Render(0, outL, outR)
	for i := range outL {
		if math.IsNaN(float64(outL[i])) || math.IsInf(float64(outL[i]), 0) || math.Abs(float64(outL[i])) > 1.0 {
			t.Fatalf("hostile left sample escaped bounds at %d: %v", i, outL[i])
		}
		if math.IsNaN(float64(outR[i])) || math.IsInf(float64(outR[i]), 0) || math.Abs(float64(outR[i])) > 1.0 {
			t.Fatalf("hostile right sample escaped bounds at %d: %v", i, outR[i])
		}
	}

	// Backwards PTS triggers automatic flush-and-resync:
	flushesBefore := src.Flushes()
	ok, err := src.WriteFloat32(loud, ChunkMeta{Generation: 1, PTS: 0})
	if !ok || err != nil {
		t.Fatalf("backwards PTS write failed: ok=%v err=%v", ok, err)
	}
	if src.Flushes() <= flushesBefore {
		t.Fatal("expected backwards PTS to trigger flush-and-resync")
	}

	// Oversized chunk (> MaxChunkFrames = 1024) permanently closes source with ErrViolation
	// and silences Render!
	oversized := make([]float32, 1025*2)
	ok, err = src.WriteFloat32(oversized, ChunkMeta{Generation: 1, PTS: time.Second})
	if ok || !errors.Is(err, ErrViolation) || !src.Closed() || !src.Violated() {
		t.Fatalf("expected ErrViolation + Closed on oversized chunk: ok=%v err=%v closed=%v", ok, err, src.Closed())
	}
	src.Render(256, outL, outR)
	for i := range outL {
		if outL[i] != 0 || outR[i] != 0 {
			t.Fatalf("closed violated source must output silence, got (%g,%g)", outL[i], outR[i])
		}
	}

	// Unaligned channel frame count also triggers ErrViolation:
	src2, err := New(Config{SampleRate: 48000, Channels: 2})
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := src2.WriteFloat32([]float32{0.1, 0.2, 0.3}, ChunkMeta{}); ok || !errors.Is(err, ErrViolation) {
		t.Fatalf("expected ErrViolation on unaligned stereo slice, got ok=%v err=%v", ok, err)
	}
}

func TestPCMSourceConcurrentFlushWriteRenderRaceAndSameGenFlushMediaTime(t *testing.T) {
	src, err := New(Config{
		SampleRate:     48000,
		Channels:       2,
		EngineRate:     48000,
		JitterBuffer:   10 * time.Millisecond,
		BufferCapacity: 25 * time.Millisecond,
		Limits: Limits{
			MinSampleRate:  8000,
			MaxSampleRate:  96000,
			MaxChannels:    2,
			MaxChunkFrames: 4096,
			MaxBuffer:      2 * time.Second,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Ensure a max-sized 4096-frame chunk fits even with small BufferCapacity:
	maxChunk := make([]float32, 4096*2)
	for i := range maxChunk {
		maxChunk[i] = 0.25
	}
	if ok, err := src.WriteFloat32(maxChunk, ChunkMeta{Generation: 1, PTS: 10 * time.Second}); !ok || err != nil {
		t.Fatalf("4096-frame max chunk rejected on fresh source: ok=%v err=%v", ok, err)
	}
	outL := make([]float32, 256)
	outR := make([]float32, 256)
	src.Render(0, outL, outR)
	if _, _, ok := src.MediaTimeAtFrameGen(0); !ok {
		t.Fatal("expected valid MediaTimeAtFrameGen before same-gen Flush")
	}

	// Same-generation Flush(1) must immediately invalidate stale pre-flush media time!
	src.Flush(1)
	if pts, _, ok := src.MediaTimeAtFrameGen(256); ok {
		t.Fatalf("same-gen Flush(1) leaked stale pre-flush media time %v", pts)
	}

	// Concurrent Flush + WriteFloat32 + Render stress under -race:
	var stop atomic.Bool
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		var f uint64 = 512
		l := make([]float32, 256)
		r := make([]float32, 256)
		for !stop.Load() {
			src.Render(f, l, r)
			f += 256
			runtime.Gosched()
		}
	}()
	go func() {
		defer wg.Done()
		small := make([]float32, 512*2)
		for i := range small {
			small[i] = 0.2
		}
		for iter := 0; iter < 400; iter++ {
			if iter%7 == 0 {
				src.Flush(1)
			}
			_, _ = src.WriteFloat32(small, ChunkMeta{
				Generation:    1,
				PTS:           time.Duration(iter) * 10 * time.Millisecond,
				Discontinuity: iter%11 == 0,
			})
		}
		stop.Store(true)
	}()
	wg.Wait()
}

func TestSurround51DownmixCentersDialogAndExcludesLFE(t *testing.T) {
	src, err := New(Config{
		SampleRate:   48000,
		Channels:     6, // 5.1: FL(0), FR(1), FC(2), LFE(3), BL(4), BR(5)
		EngineRate:   48000,
		JitterBuffer: 2 * time.Millisecond, // 96 frames
	})
	if err != nil {
		t.Fatal(err)
	}

	c707 := float32(math.Sqrt2 * 0.5)
	outL := make([]float32, 128)
	outR := make([]float32, 128)

	// 1. Center dialog only (ch 2 = 0.6): must play equally in Left and Right at -3 dB!
	fcChunk := make([]float32, 256*6)
	for f := 0; f < 256; f++ {
		fcChunk[f*6+2] = 0.6
	}
	if ok, err := src.WriteFloat32(fcChunk, ChunkMeta{Generation: 1, PTS: 0}); !ok || err != nil {
		t.Fatalf("WriteFloat32 FC: ok=%v err=%v", ok, err)
	}
	src.Render(0, outL, outR)
	wantFC := 0.6 * c707
	for i := 16; i < len(outL); i++ {
		if math.Abs(float64(outL[i]-outR[i])) > 1e-6 {
			t.Fatalf("5.1 FC dialog unbalanced at sample %d: L=%f R=%f", i, outL[i], outR[i])
		}
		if math.Abs(float64(outL[i]-wantFC)) > 1e-4 {
			t.Fatalf("5.1 FC downmix level at sample %d: got %f, want %f", i, outL[i], wantFC)
		}
	}

	// 2. LFE only (ch 3 = 0.8 in float32, and 20000 in int16): must be excluded (0.0 in L and R)!
	lfeF32 := make([]float32, 256*6)
	for f := 0; f < 256; f++ {
		lfeF32[f*6+3] = 0.8
	}
	if ok, err := src.WriteFloat32(lfeF32, ChunkMeta{Generation: 2, PTS: time.Second}); !ok || err != nil {
		t.Fatalf("WriteFloat32 LFE: ok=%v err=%v", ok, err)
	}
	src.Render(128, outL, outR)
	for i := range outL {
		if outL[i] != 0 || outR[i] != 0 {
			t.Fatalf("5.1 float32 LFE leaked into stereo at %d: L=%f R=%f", i, outL[i], outR[i])
		}
	}

	lfeI16 := make([]int16, 256*6)
	for f := 0; f < 256; f++ {
		lfeI16[f*6+3] = 20000
	}
	if ok, err := src.WriteInt16(lfeI16, ChunkMeta{Generation: 3, PTS: 2 * time.Second}); !ok || err != nil {
		t.Fatalf("WriteInt16 LFE: ok=%v err=%v", ok, err)
	}
	src.Render(256, outL, outR)
	for i := range outL {
		if outL[i] != 0 || outR[i] != 0 {
			t.Fatalf("5.1 int16 LFE leaked into stereo at %d: L=%f R=%f", i, outL[i], outR[i])
		}
	}

	// 3. Surround Back Left (ch 4 = 0.5) & Back Right (ch 5 = 0.25):
	rear := make([]float32, 256*6)
	for f := 0; f < 256; f++ {
		rear[f*6+4] = 0.5
		rear[f*6+5] = 0.25
	}
	if ok, err := src.WriteFloat32(rear, ChunkMeta{Generation: 4, PTS: 3 * time.Second}); !ok || err != nil {
		t.Fatalf("WriteFloat32 BL/BR: ok=%v err=%v", ok, err)
	}
	src.Render(384, outL, outR)
	for i := 16; i < len(outL); i++ {
		if math.Abs(float64(outL[i]-0.5*c707)) > 1e-4 || math.Abs(float64(outR[i]-0.25*c707)) > 1e-4 {
			t.Fatalf("5.1 BL/BR downmix mismatch at %d: L=%f R=%f", i, outL[i], outR[i])
		}
	}
}

func TestGenerationChangeNeverRendersPreSeekAudioUnderNewGen(t *testing.T) {
	src, err := New(Config{
		SampleRate:   48000,
		Channels:     2,
		EngineRate:   48000,
		JitterBuffer: 2 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	preSeek := make([]float32, 512*2)
	for i := range preSeek {
		preSeek[i] = 0.75
	}
	postSeek := make([]float32, 512*2)
	for i := range postSeek {
		postSeek[i] = -0.35
	}

	outL := make([]float32, 128)
	outR := make([]float32, 128)
	var frame uint64

	for gen := uint64(1); gen <= 50; gen += 2 {
		_, _ = src.WriteFloat32(preSeek, ChunkMeta{Generation: gen, PTS: 0})
		src.Render(frame, outL, outR)
		frame += 128

		// Bump to gen+1 with negative samples; immediate Render must never output +0.75 pre-seek audio!
		_, _ = src.WriteFloat32(postSeek, ChunkMeta{Generation: gen + 1, PTS: 5 * time.Second})
		src.Render(frame, outL, outR)
		frame += 128
		for i, v := range outL {
			if v > 0.01 {
				t.Fatalf("gen %d leaked pre-seek sample +0.75 at index %d: got %f", gen+1, i, v)
			}
		}
	}
}

func TestShortClipUnderJitterBufferAndPostUnderrunTailPlayCompletely(t *testing.T) {
	// Finding 3 regression: a 100 ms clip written into a Source with default 150 ms
	// JitterBuffer (with NO explicit EOF signal!) must still play and make AudibleMediaTime
	// valid once the jitter wait elapses, and a short tail after an underrun must also drain!
	src, err := New(Config{
		SampleRate:   48000,
		Channels:     2,
		EngineRate:   48000,
		JitterBuffer: 150 * time.Millisecond, // 7,200 frames
	})
	if err != nil {
		t.Fatal(err)
	}

	// Write a 100 ms stereo clip (4,800 frames < 7,200 JitterBuffer) with NO EOF flag:
	clip100ms := make([]float32, 4800*2)
	for i := 0; i < 4800; i++ {
		s := float32(math.Sin(2.0*math.Pi*440.0*float64(i)/48000.0) * 0.5)
		clip100ms[i*2] = s
		clip100ms[i*2+1] = s
	}
	if ok, err := src.WriteFloat32(clip100ms, ChunkMeta{Generation: 1, PTS: 2 * time.Second}); !ok || err != nil {
		t.Fatalf("WriteFloat32 100ms clip: ok=%v err=%v", ok, err)
	}

	clk := ntaudio.NewVirtualClock(48000)
	outL := make([]float32, 256)
	outR := make([]float32, 256)
	nonSilentSamples := 0
	sawValidMediaTime := false
	var maxMediaTime time.Duration

	// Render 320 ms (60 * 256 = 15,360 frames): 150 ms jitter wait + 100 ms clip + 70 ms silence:
	for b := 0; b < 60; b++ {
		f := clk.PlayedFrames()
		src.Render(f, outL, outR)
		clk.Advance(256)
		for _, v := range outL {
			if math.Abs(float64(v)) > 0.01 {
				nonSilentSamples++
			}
		}
		if mt, ok := src.AudibleMediaTime(clk); ok {
			sawValidMediaTime = true
			if mt > maxMediaTime {
				maxMediaTime = mt
			}
		}
	}
	if nonSilentSamples < 4000 {
		t.Fatalf("Finding 3: 100ms clip (< 150ms JitterBuffer) produced only %d non-silent samples (expected ~4400)!", nonSilentSamples)
	}
	if !sawValidMediaTime || maxMediaTime < 2*time.Second+95*time.Millisecond {
		t.Fatalf("Finding 3: AudibleMediaTime for 100ms clip was never valid or stalled: valid=%v max=%v", sawValidMediaTime, maxMediaTime)
	}
	if src.BufferedFrames() != 0 {
		t.Fatalf("expected 0 remaining buffered frames after draining 100ms clip, got %d", src.BufferedFrames())
	}

	// Now push a 40 ms post-underrun tail (1,920 frames < 7,200 JitterBuffer) with NO EOF flag:
	tail40ms := clip100ms[:1920*2]
	if ok, err := src.WriteFloat32(tail40ms, ChunkMeta{Generation: 1, PTS: 2*time.Second + 100*time.Millisecond}); !ok || err != nil {
		t.Fatalf("WriteFloat32 40ms tail: ok=%v err=%v", ok, err)
	}
	tailNonSilent := 0
	for b := 0; b < 50; b++ {
		f := clk.PlayedFrames()
		src.Render(f, outL, outR)
		clk.Advance(256)
		for _, v := range outL {
			if math.Abs(float64(v)) > 0.01 {
				tailNonSilent++
			}
		}
	}
	if tailNonSilent < 1500 || src.BufferedFrames() != 0 {
		t.Fatalf("Finding 3: 40ms post-underrun tail was dropped! nonSilent=%d buffered=%d", tailNonSilent, src.BufferedFrames())
	}

	// Also verify explicit ChunkMeta{EOF: true} drains immediately on the first Render call with 0 new underruns:
	src.Flush(2)
	underrunsBefore := src.Underruns()
	if ok, err := src.WriteFloat32(tail40ms[:512*2], ChunkMeta{Generation: 2, PTS: 0, EOF: true}); !ok || err != nil {
		t.Fatalf("WriteFloat32 EOF chunk: ok=%v err=%v", ok, err)
	}
	src.Render(clk.PlayedFrames(), outL, outR)
	clk.Advance(256)
	eofPeak := float32(0)
	for _, v := range outL {
		if a := float32(math.Abs(float64(v))); a > eofPeak {
			eofPeak = a
		}
	}
	if eofPeak < 0.1 {
		t.Fatalf("expected immediate playback on first block when EOF=true, got peak=%f", eofPeak)
	}
	src.Render(clk.PlayedFrames(), outL, outR)
	clk.Advance(256)
	src.Render(clk.PlayedFrames(), outL, outR)
	if src.Underruns() != underrunsBefore {
		t.Fatalf("natural drain at EOF incremented underruns from %d to %d", underrunsBefore, src.Underruns())
	}
}

func TestRenderMonoEmptyScratchDoesNotHangAndClearsOutput(t *testing.T) {
	src, err := New(Config{
		SampleRate:   48000,
		Channels:     2,
		JitterBuffer: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	mono := []float32{0.5, -0.5, 0.25, -0.25}
	scratch := make([]float32, 2)

	for _, tc := range []struct {
		name string
		s    *Source
		sL   []float32
		sR   []float32
	}{
		{"nil scratchL", src, nil, scratch},
		{"nil scratchR", src, scratch, nil},
		{"empty both", src, []float32{}, []float32{}},
		{"nil receiver", nil, scratch, scratch},
	} {
		for i := range mono {
			mono[i] = 0.75
		}
		allocs := testing.AllocsPerRun(20, func() {
			tc.s.RenderMono(0, mono, tc.sL, tc.sR)
		})
		if allocs != 0 {
			t.Fatalf("%s: RenderMono allocated %.2f objects/op, want 0", tc.name, allocs)
		}
		for i, v := range mono {
			if v != 0 {
				t.Fatalf("%s: mono[%d] = %f, want 0", tc.name, i, v)
			}
		}
	}
}
