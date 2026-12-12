// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package input_test

import (
	"context"
	"errors"
	"go/parser"
	"go/token"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"nimbleterminal.dev/ntaudio/engine"
	"nimbleterminal.dev/ntaudio/input"
	"nimbleterminal.dev/ntaudio/source/pcm"
)

func TestCoreInputPackageNeverImportsBackendsOrUI(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".go") || strings.HasSuffix(ent.Name(), "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(".", ent.Name()), nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range f.Imports {
			p := strings.Trim(imp.Path.Value, `"`)
			if strings.Contains(p, "/output/") ||
				strings.Contains(p, "/input/") ||
				strings.Contains(p, "booba") ||
				strings.Contains(p, "nt3d") ||
				strings.Contains(p, "nebula") ||
				p == "C" ||
				p == "unsafe" {
				t.Fatalf("%s imports forbidden package %q", ent.Name(), p)
			}
		}
	}
}

func TestConfigValidationAndSentinelWrapping(t *testing.T) {
	if !errors.Is(input.ErrNoDevice, input.ErrDeviceUnavailable) {
		t.Fatal("ErrNoDevice must wrap ErrDeviceUnavailable")
	}
	if !errors.Is(input.ErrDeviceInUse, input.ErrDeviceUnavailable) {
		t.Fatal("ErrDeviceInUse must wrap ErrDeviceUnavailable")
	}

	def := (input.Config{}).WithDefaults()
	if err := def.Validate(); err != nil {
		t.Fatalf("default config failed Validate: %v", err)
	}

	bad := []input.Config{
		{SampleRate: 4000, Channels: 1, PeriodFrames: 256, RingDuration: 100 * time.Millisecond},
		{SampleRate: 48000, Channels: 3, PeriodFrames: 256, RingDuration: 100 * time.Millisecond},
		{SampleRate: 48000, Channels: 1, PeriodFrames: 4, RingDuration: 100 * time.Millisecond},
		{SampleRate: 48000, Channels: 1, PeriodFrames: 256, RingDuration: 5 * time.Millisecond},
	}
	for i, c := range bad {
		if err := c.Validate(); !errors.Is(err, input.ErrInvalidConfig) {
			t.Fatalf("case %d: expected ErrInvalidConfig, got %v", i, err)
		}
	}
}

func TestSyntheticStreamPauseResumeLevelsAndClose(t *testing.T) {
	st, err := input.OpenSynthetic(input.Config{
		SampleRate:   48000,
		Channels:     2,
		PeriodFrames: 256,
		RingDuration: 200 * time.Millisecond,
	}, input.SynthSine440)
	if err != nil {
		t.Fatalf("OpenSynthetic: %v", err)
	}
	defer st.Close()

	if st.State() != input.StateLive {
		t.Fatalf("State = %v, want StateLive", st.State())
	}

	time.Sleep(45 * time.Millisecond)
	buf := make([]float32, 4096*2)
	n, err := st.ReadFloat32(buf)
	if err != nil {
		t.Fatalf("ReadFloat32: %v", err)
	}
	if n < 512 {
		t.Fatalf("expected >= 512 frames after 45ms, got %d", n)
	}
	lv := st.Levels()
	if lv.PeakL < 0.2 || lv.PeakR < 0.2 || lv.RMSL < 0.1 || lv.CapturedFrames < uint64(n) {
		t.Fatalf("unexpected levels: %+v", lv)
	}
	if db := input.LinearToDBFS(lv.PeakL); db > -10.0 || db < -14.0 {
		t.Fatalf("expected ~-12 dBFS for SynthSine440, got %.2f dBFS", db)
	}

	if err := st.Pause(); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if st.State() != input.StatePaused {
		t.Fatalf("State after Pause = %v, want StatePaused", st.State())
	}
	time.Sleep(25 * time.Millisecond)
	if nPaused, err := st.ReadFloat32(buf); err != nil || nPaused != 0 {
		t.Fatalf("expected (0, nil) while paused, got (%d, %v)", nPaused, err)
	}

	if err := st.Resume(context.Background()); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	time.Sleep(35 * time.Millisecond)
	nResumed, err := st.ReadFloat32(buf)
	if err != nil || nResumed == 0 {
		t.Fatalf("expected frames after Resume, got (%d, %v)", nResumed, err)
	}

	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := st.ReadFloat32(buf); !errors.Is(err, input.ErrStreamClosed) {
		t.Fatalf("expected ErrStreamClosed after Close, got %v", err)
	}
}

func TestPipeToPCMRendersIntoEngineZeroAlloc(t *testing.T) {
	mic, err := input.OpenSynthetic(input.Config{
		SampleRate: 48000,
		Channels:   1,
	}, input.SynthVoiceFormant)
	if err != nil {
		t.Fatal(err)
	}
	defer mic.Close()

	pcmSrc, err := pcm.New(pcm.Config{
		SampleRate:     48000,
		Channels:       2, // exercise mono -> stereo upmix in Pipe
		EngineRate:     48000,
		JitterBuffer:   20 * time.Millisecond,
		BufferCapacity: 500 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pcmSrc.Close()

	pipe, err := input.PipeToPCM(mic, pcmSrc)
	if err != nil {
		t.Fatal(err)
	}
	defer pipe.Close()

	eng := engine.New(engine.Config{SampleRate: 48000})
	gb := engine.NewGraphBuilder(512)
	gb.AddChannel(1, engine.NewPCMSourceNode(2, pcmSrc), 0, 0.9, 0, nil)
	eng.SwapGraph(gb.Build())

	// Wait for Pipe to prime pcmSrc's 20ms jitter buffer:
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if pcmSrc.BufferedFrames() >= pcmSrc.TargetFillFrames() {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if pipe.FramesForwarded() == 0 {
		t.Fatal("Pipe forwarded 0 frames")
	}

	scope := make([]float32, 256)
	if got := pipe.RecentSamples(scope); got == 0 {
		t.Fatal("expected RecentSamples > 0")
	}

	left := make([]float32, 256)
	right := make([]float32, 256)
	var cursor uint64
	var maxPeak float32

	allocs := testing.AllocsPerRun(20, func() {
		clear(left)
		clear(right)
		eng.Render(cursor, left, right)
		cursor += 256
		for i := range left {
			if left[i] > maxPeak {
				maxPeak = left[i]
			}
			if -left[i] > maxPeak {
				maxPeak = -left[i]
			}
		}
	})
	if allocs != 0 {
		t.Fatalf("Engine.Render with live PipeToPCM allocated %.2f allocs/op, want 0", allocs)
	}
	if maxPeak < 0.005 {
		t.Fatalf("expected audible formant output through Engine, maxPeak=%f", maxPeak)
	}
}

type fixedSineStream struct {
	mu     sync.Mutex
	sr     int
	ch     int
	state  input.State
	freqHz float64
	phase  uint64
	budget uint64
}

func (f *fixedSineStream) Config() input.Config {
	f.mu.Lock()
	defer f.mu.Unlock()
	return input.Config{SampleRate: f.sr, Channels: f.ch}
}
func (f *fixedSineStream) DeviceName() string { return "FixedSine" }
func (f *fixedSineStream) SampleRate() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sr
}
func (f *fixedSineStream) Channels() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ch
}
func (f *fixedSineStream) State() input.State {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.state == 0 {
		return input.StateLive
	}
	return f.state
}
func (f *fixedSineStream) Levels() input.LevelSnapshot { return input.LevelSnapshot{} }
func (f *fixedSineStream) Pause() error {
	f.mu.Lock()
	f.state = input.StatePaused
	f.mu.Unlock()
	return nil
}
func (f *fixedSineStream) Resume(context.Context) error {
	f.mu.Lock()
	f.state = input.StateLive
	f.mu.Unlock()
	return nil
}
func (f *fixedSineStream) Close() error {
	f.mu.Lock()
	f.state = input.StateClosed
	f.mu.Unlock()
	return nil
}

func (f *fixedSineStream) ReadFloat32(dst []float32) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	maxF := len(dst) / f.ch
	if f.budget == 0 || maxF <= 0 {
		return 0, nil
	}
	take := int(min(uint64(maxF), f.budget))
	for i := 0; i < take; i++ {
		idx := f.phase + uint64(i)
		v := float32(0.5 * math.Sin(2.0*math.Pi*f.freqHz*float64(idx)/float64(f.sr)))
		for c := 0; c < f.ch; c++ {
			dst[i*f.ch+c] = v
		}
	}
	f.phase += uint64(take)
	f.budget -= uint64(take)
	return take, nil
}

func goertzelMag(samples []float32, sampleRate int, targetHz float64) float64 {
	n := len(samples)
	if n == 0 {
		return 0
	}
	k := math.Round(float64(n) * targetHz / float64(sampleRate))
	w := 2.0 * math.Pi * k / float64(n)
	coeff := 2.0 * math.Cos(w)
	var s0, s1, s2 float64
	for _, x := range samples {
		s0 = float64(x) + coeff*s1 - s2
		s2 = s1
		s1 = s0
	}
	power := s1*s1 + s2*s2 - coeff*s1*s2
	return math.Sqrt(max(0, power)) / float64(n)
}

func TestPipeToPCMResamples44100And96000AndSurvivesExternalFlush(t *testing.T) {
	for _, srcRate := range []int{44100, 96000} {
		src := &fixedSineStream{
			sr:     srcRate,
			ch:     1,
			freqHz: 440.0,
			budget: uint64(srcRate / 2), // 500ms of source audio
		}
		pcmSrc, err := pcm.New(pcm.Config{
			SampleRate:     48000,
			Channels:       1,
			EngineRate:     48000,
			JitterBuffer:   20 * time.Millisecond,
			BufferCapacity: 800 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}
		pipe, err := input.PipeToPCMWithOptions(src, pcmSrc, input.PipeOptions{
			PollInterval: time.Millisecond,
			ChunkFrames:  512,
		})
		if err != nil {
			t.Fatal(err)
		}

		// Wait until >= 12,000 frames @ 48kHz (250ms) are buffered:
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) && pcmSrc.BufferedFrames() < 12000 {
			time.Sleep(2 * time.Millisecond)
		}
		if pcmSrc.BufferedFrames() < 12000 {
			t.Fatalf("srcRate=%d: expected >=12000 resampled frames, got %d", srcRate, pcmSrc.BufferedFrames())
		}

		// Render 8,192 frames @ 48 kHz and verify dominant frequency is 440 Hz (not 220 Hz or 404 Hz):
		outL := make([]float32, 8192)
		outR := make([]float32, 8192)
		pcmSrc.Render(0, outL, outR)
		if pcmSrc.Underruns() != 0 {
			t.Fatalf("srcRate=%d: unexpected underruns=%d", srcRate, pcmSrc.Underruns())
		}
		mag440 := goertzelMag(outL[1024:], 48000, 440.0)
		mag220 := goertzelMag(outL[1024:], 48000, 220.0)
		mag404 := goertzelMag(outL[1024:], 48000, 404.25)
		if mag440 < 0.15 || mag440 < mag220*5 || mag440 < mag404*4 {
			t.Fatalf("srcRate=%d: pitch shift! mag440=%.4f mag220=%.4f mag404=%.4f",
				srcRate, mag440, mag220, mag404)
		}

		// Exercise external pcmSrc.Flush(500) while Pipe is live: Pipe must adopt generation >= 500
		// and continue forwarding new chunks instead of having chunks discarded as stale!
		pcmSrc.Flush(500)
		src.mu.Lock()
		src.budget = uint64(srcRate / 4)
		src.mu.Unlock()
		beforeFwd := pipe.FramesForwarded()
		deadline = time.Now().Add(time.Second)
		for time.Now().Before(deadline) && pcmSrc.BufferedFrames() < 4096 {
			time.Sleep(2 * time.Millisecond)
		}
		if pcmSrc.BufferedFrames() < 4096 || pipe.FramesForwarded() <= beforeFwd {
			t.Fatalf("srcRate=%d: Pipe stalled or dropped chunks after external Flush(500): buffered=%d",
				srcRate, pcmSrc.BufferedFrames())
		}

		_ = pipe.Close()
		_ = pcmSrc.Close()
	}

	// Item 12 regression: >8x upsampling (8 kHz -> 96 kHz = 12x stereo) must never
	// overflow the resampler buffer or emit clipped full-scale noise!
	src8k := &fixedSineStream{
		sr:     8000,
		ch:     2,
		freqHz: 440.0,
		budget: 4000, // 500ms @ 8 kHz -> 48,000 frames @ 96 kHz
	}
	pcm96k, err := pcm.New(pcm.Config{
		SampleRate:     96000,
		Channels:       2,
		EngineRate:     96000,
		JitterBuffer:   20 * time.Millisecond,
		BufferCapacity: 800 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pcm96k.Close()
	pipe12x, err := input.PipeToPCMWithOptions(src8k, pcm96k, input.PipeOptions{
		PollInterval: time.Millisecond,
		ChunkFrames:  512,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pipe12x.Close()

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && pcm96k.BufferedFrames() < 24000 {
		time.Sleep(2 * time.Millisecond)
	}
	if pcm96k.BufferedFrames() < 24000 {
		t.Fatalf("8kHz->96kHz expected >=24000 buffered frames, got %d", pcm96k.BufferedFrames())
	}
	out96L := make([]float32, 16384)
	out96R := make([]float32, 16384)
	pcm96k.Render(0, out96L, out96R)
	var max96 float32
	clipped96 := 0
	for i := range out96L {
		al := float32(math.Abs(float64(out96L[i])))
		ar := float32(math.Abs(float64(out96R[i])))
		if al > max96 {
			max96 = al
		}
		if ar > max96 {
			max96 = ar
		}
		if al >= 0.99 || ar >= 0.99 {
			clipped96++
		}
	}
	if clipped96 != 0 || max96 > 0.60 || max96 < 0.40 {
		t.Fatalf("8kHz->96kHz 12x upsampling clipped=%d maxPeak=%.4f (want 0 clipped, peak ~0.50)", clipped96, max96)
	}
	if mag := goertzelMag(out96L[2048:], 96000, 440.0); mag < 0.15 {
		t.Fatalf("8kHz->96kHz expected 440 Hz tone, Goertzel mag=%.4f", mag)
	}
}

func TestPipeToPCMPauseResumeDynamicRateDownmixBackpressureAndSurround(t *testing.T) {
	// 1. Pause/Resume flush, dynamic mid-stream rate switch (48k -> 24k), 2ch->1ch downmix,
	// stereo RecentSamples >2048 wraparound, and post-backpressure discontinuity flush:
	src := &fixedSineStream{
		sr:     48000,
		ch:     2,
		freqHz: 440.0,
		budget: 12288, // > physFrames (2 * 4,096 = 8,192) + 2,048!
	}
	pcmMono, err := pcm.New(pcm.Config{
		SampleRate:     48000,
		Channels:       1,
		EngineRate:     48000,
		JitterBuffer:   10 * time.Millisecond,
		BufferCapacity: 80 * time.Millisecond,
		Limits:         pcm.Limits{MaxChunkFrames: 1024},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pcmMono.Close()

	pipe, err := input.PipeToPCMWithOptions(src, pcmMono, input.PipeOptions{
		PollInterval: time.Millisecond,
		ChunkFrames:  256,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pipe.Close()

	// Do not call Render -> pcmMono fills (4,096 frames) and accrues backpressure drops, while
	// stereo RecentSamples wraps past 2048 frames:
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && pipe.BackpressureDrops() < 2048 {
		time.Sleep(2 * time.Millisecond)
	}
	if pipe.BackpressureDrops() < 2048 {
		t.Fatalf("expected BackpressureDrops >= 2048 when pcm.Source consumer is stalled, got %d", pipe.BackpressureDrops())
	}
	scope := make([]float32, 512)
	if got := pipe.RecentSamples(scope); got != 512 {
		t.Fatalf("RecentSamples after >2048 stereo wrap = %d, want 512", got)
	}
	nonZeroScope := false
	for _, v := range scope {
		if v > 0.05 || v < -0.05 {
			nonZeroScope = true
			break
		}
	}
	if !nonZeroScope {
		t.Fatal("2ch->1ch stereo RecentSamples produced silence")
	}

	// Drain remaining budget to 0, then call Render once: post-backpressure Discontinuity
	// MUST discard the entire 4,096-frame stale backlog (BufferedFrames -> 0, not 3,584)!
	src.mu.Lock()
	src.budget = 0
	src.mu.Unlock()
	time.Sleep(4 * time.Millisecond)
	outL := make([]float32, 512)
	outR := make([]float32, 512)
	pcmMono.Render(0, outL, outR)
	if rem := pcmMono.BufferedFrames(); rem != 0 {
		t.Fatalf("expected post-backpressure discontinuity to flush stale backlog to 0 frames, got %d", rem)
	}
	flushesBefore := pcmMono.Flushes()
	src.mu.Lock()
	src.budget = 4096
	src.mu.Unlock()
	deadline = time.Now().Add(300 * time.Millisecond)
	for time.Now().Before(deadline) && pcmMono.Flushes() <= flushesBefore {
		time.Sleep(2 * time.Millisecond)
	}
	if pcmMono.Flushes() <= flushesBefore {
		t.Fatalf("expected first post-recovery write to carry Discontinuity=true (flushes=%d)", pcmMono.Flushes())
	}

	// Pause src -> Pipe must flush pcmMono immediately!
	flushesBeforePause := pcmMono.Flushes()
	_ = src.Pause()
	deadline = time.Now().Add(300 * time.Millisecond)
	for time.Now().Before(deadline) && pcmMono.Flushes() == flushesBeforePause {
		time.Sleep(2 * time.Millisecond)
	}
	if pcmMono.Flushes() == flushesBeforePause {
		t.Fatal("PipeToPCM did not flush pcm.Source when stream transitioned to StatePaused!")
	}

	// Drain pre-pause flush block before resuming at 24 kHz:
	pcmMono.Render(512, outL, outR)

	// Resume at dynamically changed 24,000 Hz -> 48,000 Hz (1,500 frames @ 24k -> ~3,000 frames <= 4,096 ring cap):
	src.mu.Lock()
	src.sr = 24000
	src.phase = 0
	src.budget = 1500
	src.mu.Unlock()
	_ = src.Resume(context.Background())

	deadline = time.Now().Add(time.Second)
	for time.Now().Before(deadline) && pcmMono.BufferedFrames() < 2500 {
		time.Sleep(2 * time.Millisecond)
	}
	chkL := make([]float32, 2048)
	chkR := make([]float32, 2048)
	pcmMono.Render(1024, chkL, chkR)
	if mag440 := goertzelMag(chkL[256:], 48000, 440.0); mag440 < 0.12 {
		t.Fatalf("dynamic mid-stream 48k->24k rate switch failed to resample to 440 Hz: mag=%.4f", mag440)
	}

	// 2. Surround 4-channel pcm.Source fed by mono capture must not bleed Left into surround channels:
	srcMono := &fixedSineStream{sr: 48000, ch: 1, freqHz: 440.0, budget: 12000}
	pcm4Ch, err := pcm.New(pcm.Config{
		SampleRate:     48000,
		Channels:       4,
		EngineRate:     48000,
		JitterBuffer:   10 * time.Millisecond,
		BufferCapacity: 400 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pcm4Ch.Close()
	pipe4, err := input.PipeToPCMWithOptions(srcMono, pcm4Ch, input.PipeOptions{PollInterval: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer pipe4.Close()
	deadline = time.Now().Add(time.Second)
	for time.Now().Before(deadline) && pcm4Ch.BufferedFrames() < 4096 {
		time.Sleep(2 * time.Millisecond)
	}
	surL := make([]float32, 2048)
	surR := make([]float32, 2048)
	pcm4Ch.Render(0, surL, surR)
	for i := range surL {
		if math.Abs(float64(surL[i]-surR[i])) > 1e-5 {
			t.Fatalf("mono->4ch surround balance imbalanced at %d: L=%f R=%f", i, surL[i], surR[i])
		}
		if math.Abs(float64(surL[i])) > 0.60 {
			t.Fatalf("mono->4ch surround bleed boosted amplitude to %f (want <= 0.50)", surL[i])
		}
	}

	// 3. Synthetic stream ring-overrun DroppedFrames accounting:
	synOver, err := input.OpenSynthetic(input.Config{
		SampleRate:   48000,
		Channels:     1,
		RingDuration: 20 * time.Millisecond,
	}, input.SynthSine440)
	if err != nil {
		t.Fatal(err)
	}
	defer synOver.Close()
	time.Sleep(80 * time.Millisecond)
	tmp := make([]float32, 256)
	_, _ = synOver.ReadFloat32(tmp)
	if synOver.Levels().DroppedFrames == 0 {
		t.Fatal("expected OpenSynthetic ring overrun to increment DroppedFrames")
	}
}

// White-box regression test via package-level OpenSynthetic: verify SynthVoiceFormant
// integrates instantaneous frequency properly and never develops high-frequency FM siren
// screech as elapsed time advances.
func TestSynthVoiceFormantNoRunawayFrequencyScreech(t *testing.T) {
	st, err := input.OpenSynthetic(input.Config{
		SampleRate: 48000,
		Channels:   1,
	}, input.SynthVoiceFormant)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Collect ~220 ms after running for >350 ms (where 2π*f0(t)*t already shifted high harmonics by >400 Hz):
	time.Sleep(380 * time.Millisecond)
	buf := make([]float32, 16384)
	n, err := st.ReadFloat32(buf)
	if err != nil || n < 4096 {
		t.Fatalf("ReadFloat32 got n=%d err=%v", n, err)
	}
	var maxDiff float64
	var maxAmp float64
	for i := 1; i < n; i++ {
		a := math.Abs(float64(buf[i]))
		if a > maxAmp {
			maxAmp = a
		}
		d := math.Abs(float64(buf[i] - buf[i-1]))
		if d > maxDiff {
			maxDiff = d
		}
	}
	if maxAmp < 0.02 || maxAmp > 0.50 {
		t.Fatalf("unexpected SynthVoiceFormant amplitude %f", maxAmp)
	}
	// For a <1.2 kHz band-limited vowel voice at <=0.35 peak @ 48 kHz, per-sample delta is <= 0.045.
	if maxDiff > 0.055 {
		t.Fatalf("SynthVoiceFormant slew rate %f too high (high-frequency screech!)", maxDiff)
	}
}
