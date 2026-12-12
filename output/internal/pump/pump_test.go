// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package pump

import (
	"math"
	"math/rand"
	"sync"
	"testing"
	"time"

	"nimbleterminal.dev/ntaudio"
)

type rampRenderer struct{}

func (rampRenderer) Render(start uint64, left, right []float32) {
	for i := range left {
		f := start + uint64(i)
		left[i] = float32(f%32768) * 0.00001
		right[i] = -float32(f%32768) * 0.00001
	}
}

func (rampRenderer) RenderStream(_ ntaudio.StreamID, _ uint64, mono []float32) {
	clear(mono)
}

type sineRenderer struct {
	freq float64
	sr   float64
}

func (s sineRenderer) Render(start uint64, left, right []float32) {
	for i := range left {
		ph := 2.0 * math.Pi * s.freq * float64(start+uint64(i)) / s.sr
		v := float32(math.Sin(ph) * 0.5)
		left[i] = v
		right[i] = -v
	}
}

func (sineRenderer) RenderStream(_ ntaudio.StreamID, _ uint64, mono []float32) {
	clear(mono)
}

func TestPumpSPSCPropertyNoLostOrDuplicatedFramesAndZeroAllocs(t *testing.T) {
	ring := NewFloatRing(16384)
	clk := NewLiveClock(ntaudio.SampleRate)
	p := New(rampRenderer{}, ring, clk, Config{
		EngineRate:    48000,
		DeviceRate:    48000,
		PeriodFrames:  256,
		ChunkFrames:   256,
		InitialAhead:  20 * time.Millisecond, // 960 frames
		MinAhead:      15 * time.Millisecond,
		MaxAhead:      80 * time.Millisecond,
		OutputLatency: 5 * time.Millisecond, // 240 frames
	})
	p.Prefill()

	// Verify Pump.Step + FloatRing.ReadPlanar + Clock.Snapshot performs ZERO heap allocations!
	outL := make([]float32, 512)
	outR := make([]float32, 512)
	allocs := testing.AllocsPerRun(200, func() {
		_ = ring.ReadPlanar(outL[:128], outR[:128])
		p.Step()
		_ = clk.Snapshot()
	})
	if allocs != 0 {
		t.Fatalf("Pump.Step + FloatRing.ReadPlanar + LiveClock.Snapshot allocs = %v, want 0", allocs)
	}

	// Reset and run 1,000,000-frame random-pacing property test:
	ring.Reset()
	p = New(rampRenderer{}, ring, clk, Config{
		EngineRate:    48000,
		DeviceRate:    48000,
		PeriodFrames:  256,
		ChunkFrames:   256,
		InitialAhead:  30 * time.Millisecond,
		MinAhead:      20 * time.Millisecond,
		MaxAhead:      100 * time.Millisecond,
		OutputLatency: 256 * time.Second / 48000, // exact 256 frames
	})
	p.Prefill()

	rng := rand.New(rand.NewSource(20261130))
	const totalFrames = 1_000_000
	var consumed uint64
	for consumed < totalFrames {
		// Random consumer pull size [1..512] bounded by target ahead so no artificial underrun occurs:
		ask := 1 + rng.Intn(512)
		if uint64(ask) > totalFrames-consumed {
			ask = int(totalFrames - consumed)
		}
		got := ring.ReadPlanar(outL[:ask], outR[:ask])
		if got != ask {
			t.Fatalf("unexpected underrun at frame %d: got %d, want %d", consumed, got, ask)
		}
		for i := 0; i < got; i++ {
			f := consumed + uint64(i)
			wantL := float32(f%32768) * 0.00001
			wantR := -float32(f%32768) * 0.00001
			if math.Float32bits(outL[i]) != math.Float32bits(wantL) ||
				math.Float32bits(outR[i]) != math.Float32bits(wantR) {
				t.Fatalf("frame %d sample mismatch: got (%g,%g), want (%g,%g)",
					f, outL[i], outR[i], wantL, wantR)
			}
		}
		consumed += uint64(got)
		p.Step()
	}
	if ring.Underruns() != 0 {
		t.Fatalf("underruns = %d, want 0", ring.Underruns())
	}

	snap := clk.Snapshot()
	if snap.PlayedFrames != totalFrames {
		t.Fatalf("PlayedFrames = %d, want %d", snap.PlayedFrames, totalFrames)
	}
	// AudibleFrame = NowFrames - OutputLatencyFrames (256), never double-subtracting RenderAheadFrames!
	if snap.AudibleFrame < totalFrames-256 {
		t.Fatalf("AudibleFrame = %d, expected >= %d", snap.AudibleFrame, totalFrames-256)
	}
	if snap.LatencyFrames != snap.RenderAheadFrames+snap.OutputLatencyFrames {
		t.Fatalf("LatencyFrames %d != RenderAhead %d + OutputLatency %d",
			snap.LatencyFrames, snap.RenderAheadFrames, snap.OutputLatencyFrames)
	}
}

func TestAdaptiveDepthGrowOnUnderrunAndSlowShrink(t *testing.T) {
	d := NewAdaptiveDepth(DepthConfig{
		InitialFrames:       960,  // 20 ms
		MinFrames:           720,  // 15 ms
		MaxFrames:           3840, // 80 ms
		PeriodFrames:        256,
		RingCapacityFrames:  8192,
		HealthyWindowFrames: 48000, // 1 s for fast test
	})

	if d.TargetFrames() != 960 {
		t.Fatalf("initial target = %d, want 960", d.TargetFrames())
	}

	// Simulate an underrun at frame 1000 -> depth must immediately grow!
	grown := d.Observe(1000, 1)
	if grown <= 960 {
		t.Fatalf("expected depth > 960 after underrun, got %d", grown)
	}

	// Simulate repeated underruns -> depth caps cleanly at MaxFrames (3840).
	for i := uint64(2); i <= 20; i++ {
		d.Observe(1000+i*256, i)
	}
	if d.TargetFrames() != 3840 {
		t.Fatalf("capped target = %d, want 3840", d.TargetFrames())
	}

	// Sustained underrun-free playback shrinks slowly back down to MinFrames (720).
	frame := uint64(10000)
	prev := d.TargetFrames()
	d.Observe(frame, 20)
	frame += 48000
	afterOneWindow := d.Observe(frame, 20)
	if afterOneWindow >= prev {
		t.Fatalf("expected gradual shrink after healthy window: before=%d after=%d", prev, afterOneWindow)
	}

	for step := 0; step < 200; step++ {
		frame += 48000
		d.Observe(frame, 20)
	}
	if d.TargetFrames() != 720 {
		t.Fatalf("expected convergence to MinFrames 720, got %d", d.TargetFrames())
	}
}

func TestEdgeResampler48kTo44k1And96k(t *testing.T) {
	for _, dstRate := range []int{44100, 96000} {
		ring := NewFloatRing(32768)
		p := New(sineRenderer{freq: 440.0, sr: 48000.0}, ring, nil, Config{
			EngineRate:   48000,
			DeviceRate:   dstRate,
			PeriodFrames: 256,
			ChunkFrames:  256,
			InitialAhead: 40 * time.Millisecond,
			MinAhead:     30 * time.Millisecond,
			MaxAhead:     100 * time.Millisecond,
		})
		p.Prefill()

		outL := make([]float32, dstRate/4) // 250 ms at dstRate
		outR := make([]float32, dstRate/4)
		done := 0
		for done < len(outL) {
			ask := 256
			if len(outL)-done < ask {
				ask = len(outL) - done
			}
			got := ring.ReadPlanar(outL[done:done+ask], outR[done:done+ask])
			if got != ask {
				t.Fatalf("dstRate=%d: underrun at %d", dstRate, done)
			}
			done += got
			p.Step()
		}

		// Estimate zero-crossing frequency after initial 64-sample settle -> ~440 Hz!
		crossings := 0
		firstCross := -1
		lastCross := -1
		for i := 65; i < len(outL); i++ {
			if outL[i-1] <= 0 && outL[i] > 0 {
				if firstCross < 0 {
					firstCross = i
				} else {
					lastCross = i
					crossings++
				}
			}
		}
		if crossings < 50 {
			t.Fatalf("dstRate=%d: too few crossings (%d)", dstRate, crossings)
		}
		measuredHz := float64(crossings) * float64(dstRate) / float64(lastCross-firstCross)
		if math.Abs(measuredHz-440.0) > 1.5 {
			t.Fatalf("dstRate=%d: resampled frequency = %.2f Hz, want ~440.0 Hz", dstRate, measuredHz)
		}
	}
}

func TestLiveClockConcurrentPublishAndSnapshotRaceFree(t *testing.T) {
	clk := NewLiveClock(48000)
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		for i := uint64(0); i < 5000; i++ {
			clk.Update(i*128, 960, 256, i/500, 512, 48000, true)
		}
	}()
	for r := 0; r < 2; r++ {
		go func() {
			defer wg.Done()
			var prev uint64
			for i := 0; i < 5000; i++ {
				snap := clk.Snapshot()
				if snap.NowFrames < prev {
					t.Errorf("non-monotonic NowFrames: %d < %d", snap.NowFrames, prev)
					return
				}
				prev = snap.NowFrames
			}
		}()
	}
	wg.Wait()
}

type monoTestRing struct {
	buf       []float32
	cap       uint64
	mask      uint64
	write     uint64
	read      uint64
	underruns uint64
}

func newMonoTestRing(capPow2 uint64) *monoTestRing {
	return &monoTestRing{
		buf:  make([]float32, capPow2),
		cap:  capPow2,
		mask: capPow2 - 1,
	}
}

func (m *monoTestRing) Cap() uint64       { return m.cap }
func (m *monoTestRing) ReadPos() uint64   { return m.read }
func (m *monoTestRing) Underruns() uint64 { return m.underruns }
func (m *monoTestRing) WriteMono(wp uint64, src []float32) uint64 {
	for i, v := range src {
		m.buf[(wp+uint64(i))&m.mask] = v
	}
	m.write = wp + uint64(len(src))
	return m.write
}
func (m *monoTestRing) ReadMono(dst []float32) int {
	avail := uint64(0)
	if m.write >= m.read {
		avail = m.write - m.read
	}
	take := min(len(dst), int(avail))
	for i := 0; i < take; i++ {
		dst[i] = m.buf[(m.read+uint64(i))&m.mask]
	}
	m.read += uint64(take)
	if take < len(dst) {
		clear(dst[take:])
		m.underruns++
	}
	return take
}

type dualSineRenderer struct {
	masterFreq float64
	streamFreq float64
	sr         float64
}

func (d dualSineRenderer) Render(start uint64, left, right []float32) {
	for i := range left {
		ph := 2.0 * math.Pi * d.masterFreq * float64(start+uint64(i)) / d.sr
		v := float32(math.Sin(ph) * 0.5)
		left[i] = v
		right[i] = -v
	}
}

func (d dualSineRenderer) RenderStream(id ntaudio.StreamID, start uint64, mono []float32) {
	if id != 1 {
		clear(mono)
		return
	}
	for i := range mono {
		ph := 2.0 * math.Pi * d.streamFreq * float64(start+uint64(i)) / d.sr
		mono[i] = float32(math.Sin(ph) * 0.5)
	}
}

func TestPumpResetAndRebaseAfterFiveMinutesNeverFreezesClockOrDepth(t *testing.T) {
	ring := NewFloatRing(65536)
	clk := NewLiveClock(48000)
	p := New(rampRenderer{}, ring, clk, Config{
		EngineRate:    48000,
		DeviceRate:    48000,
		PeriodFrames:  256,
		ChunkFrames:   256,
		InitialAhead:  20 * time.Millisecond, // 960 frames
		MinAhead:      15 * time.Millisecond,
		MaxAhead:      80 * time.Millisecond,
		OutputLatency: 256 * time.Second / 48000,
	})
	p.Prefill()

	// Advance 5 full minutes (14,400,000 frames @ 48 kHz) plus 2 pre-restart underruns:
	outL := make([]float32, 512)
	outR := make([]float32, 512)
	const fiveMinFrames = 5 * 60 * 48000
	var consumed uint64
	for consumed < fiveMinFrames {
		got := ring.ReadPlanar(outL[:512], outR[:512])
		consumed += uint64(got)
		if consumed == 512*100 || consumed == 512*200 {
			ring.SimulateUnderrun()
		}
		p.Step()
	}

	beforeRestart := clk.Snapshot()
	if beforeRestart.PlayedFrames < fiveMinFrames || beforeRestart.Underruns != 2 {
		t.Fatalf("unexpected pre-restart snapshot: %+v", beforeRestart)
	}

	// Simulate plugging in headphones after 5 minutes: ring resets to 0!
	p.ResetAndRebase(func() {
		ring.Reset()
	}, 48000, 256)

	// Pull just ONE 256-frame callback on the new device and verify clock advances
	// immediately past 5 minutes instead of freezing for 5 minutes!
	got := ring.ReadPlanar(outL[:256], outR[:256])
	if got != 256 {
		t.Fatalf("post-restart callback #1 got %d frames, want 256", got)
	}
	p.Step()
	afterOneCb := clk.Snapshot()
	if afterOneCb.PlayedFrames <= beforeRestart.PlayedFrames {
		t.Fatalf("PlayedFrames froze or went backward after route change: before=%d after=%d",
			beforeRestart.PlayedFrames, afterOneCb.PlayedFrames)
	}

	// Pull a second callback and verify NowFrames / AudibleFrame continue advancing monotonically:
	_ = ring.ReadPlanar(outL[:256], outR[:256])
	p.Step()
	afterTwoCb := clk.Snapshot()
	if afterTwoCb.AudibleFrame <= afterOneCb.AudibleFrame {
		t.Fatalf("AudibleFrame froze after route change: cb1=%d cb2=%d",
			afterOneCb.AudibleFrame, afterTwoCb.AudibleFrame)
	}

	// Simulate 1 new underrun after restart: AdaptiveDepth must react immediately (not wait for 3)!
	depthBeforeUnder := p.TargetDepthFrames()
	ring.SimulateUnderrun()
	p.Step()
	depthAfterUnder := p.TargetDepthFrames()
	if depthAfterUnder <= depthBeforeUnder {
		t.Fatalf("AdaptiveDepth ignored post-restart underrun: before=%d after=%d", depthBeforeUnder, depthAfterUnder)
	}
	if gotUnder := clk.Snapshot().Underruns; gotUnder != 3 {
		t.Fatalf("cumulative underruns across restart = %d, want 3", gotUnder)
	}
}

func TestPumpMonoStreamResamplingAndTenMinuteClockDomainAt44k1(t *testing.T) {
	ring := NewFloatRing(65536)
	monoRing := newMonoTestRing(65536)
	clk := NewLiveClock(48000)
	p := New(dualSineRenderer{masterFreq: 440.0, streamFreq: 660.0, sr: 48000.0}, ring, clk, Config{
		EngineRate:   48000,
		DeviceRate:   44100,
		PeriodFrames: 256,
		ChunkFrames:  256,
		InitialAhead: 30 * time.Millisecond,
		MinAhead:     20 * time.Millisecond,
		MaxAhead:     80 * time.Millisecond,
	})
	p.SetStreams([]StreamSink{{ID: 1, Ring: monoRing}})
	p.Prefill()

	// 1. Capture 500 ms (22,050 device frames @ 44.1 kHz) of mono emitter stream 1
	// and verify pitch is 660 Hz (not 660 * 44100 / 48000 = 606.375 Hz!):
	outL := make([]float32, 512)
	outR := make([]float32, 512)
	monoCapture := make([]float32, 22050)
	done := 0
	for done < len(monoCapture) {
		ask := min(256, len(monoCapture)-done)
		if got := ring.ReadPlanar(outL[:ask], outR[:ask]); got != ask {
			t.Fatalf("master underrun at %d", done)
		}
		if gotM := monoRing.ReadMono(monoCapture[done : done+ask]); gotM != ask {
			t.Fatalf("mono stream underrun at %d: got %d, want %d", done, gotM, ask)
		}
		done += ask
		p.Step()
	}

	crossings := 0
	firstCross, lastCross := -1, -1
	for i := 64; i < len(monoCapture); i++ {
		if monoCapture[i-1] <= 0 && monoCapture[i] > 0 {
			if firstCross < 0 {
				firstCross = i
			} else {
				lastCross = i
				crossings++
			}
		}
	}
	measuredMonoHz := float64(crossings) * 44100.0 / float64(lastCross-firstCross)
	if math.Abs(measuredMonoHz-660.0) > 2.0 {
		t.Fatalf("mono emitter stream frequency at 44.1 kHz = %.2f Hz, want ~660.0 Hz", measuredMonoHz)
	}

	// 2. Continue advancing to 10 minutes (26,460,000 device frames @ 44.1 kHz) and
	// verify Clock stays in 48 kHz EngineRate frames so 10:00 reads 10:00 (not 9:11!):
	const tenMinDevFrames = 10 * 60 * 44100
	devConsumed := uint64(done)
	monoDiscard := make([]float32, 512)
	for devConsumed < tenMinDevFrames {
		ask := int(min(uint64(512), tenMinDevFrames-devConsumed))
		_ = ring.ReadPlanar(outL[:ask], outR[:ask])
		_ = monoRing.ReadMono(monoDiscard[:ask])
		devConsumed += uint64(ask)
		p.Step()
	}

	snap := clk.Snapshot()
	if snap.SampleRate != 48000 {
		t.Fatalf("Clock.SampleRate = %d, want 48000", snap.SampleRate)
	}
	const wantEngFrames = 10 * 60 * 48000 // 28,800,000
	diff := int64(snap.PlayedFrames) - int64(wantEngFrames)
	if diff < -8 || diff > 8 {
		t.Fatalf("10-minute 44.1 kHz PlayedFrames = %d (%.3fs), want ~%d (600.000s, not 551.25s / 9:11!)",
			snap.PlayedFrames, float64(snap.PlayedFrames)/48000.0, wantEngFrames)
	}
}

func TestPumpPauseDiscountsConsumerUnderrunsOnResume(t *testing.T) {
	ring := NewFloatRing(32768)
	clk := NewLiveClock(48000)
	p := New(sineRenderer{freq: 440.0, sr: 48000.0}, ring, clk, Config{
		EngineRate:   48000,
		DeviceRate:   48000,
		PeriodFrames: 128,
		ChunkFrames:  128,
		InitialAhead: 20 * time.Millisecond,  // 960 frames
		MinAhead:     15 * time.Millisecond,  // 720 frames
		MaxAhead:     120 * time.Millisecond, // 5760 frames
	})
	p.Prefill()
	initialTarget := p.TargetDepthFrames()
	if initialTarget != 960 {
		t.Fatalf("initial TargetDepthFrames = %d, want 960", initialTarget)
	}

	// Simulate hiding a browser tab: pump pauses while Worklet drains and accrues underruns:
	p.SetPaused(true)
	outL := make([]float32, 256)
	outR := make([]float32, 256)
	for i := 0; i < 40; i++ {
		_ = ring.ReadPlanar(outL, outR)
	}
	if ring.Underruns() == 0 {
		t.Fatal("expected consumer underruns while paused")
	}

	// Tab becomes visible again: SetPaused(false) + Step() must NOT slam depth to MaxAhead
	// and must discount consumer underruns accrued while paused in LiveClock:
	p.SetPaused(false)
	p.Step()
	if got := p.TargetDepthFrames(); got != initialTarget {
		t.Fatalf("TargetDepthFrames after resume from pause = %d, want %d (must discount paused underruns)", got, initialTarget)
	}
	if gotU := clk.Snapshot().Underruns; gotU != 0 {
		t.Fatalf("Clock.Underruns after resume from pause = %d, want 0 (must discount paused underruns)", gotU)
	}

	// Verify genuine underruns AFTER resume still grow adaptive depth and Clock.Underruns normally:
	ring.SimulateUnderrun()
	p.Step()
	if got := p.TargetDepthFrames(); got <= initialTarget {
		t.Fatalf("TargetDepthFrames did not grow on genuine post-resume underrun: got %d <= %d", got, initialTarget)
	}
	if gotU := clk.Snapshot().Underruns; gotU != 1 {
		t.Fatalf("Clock.Underruns on genuine post-resume underrun = %d, want 1", gotU)
	}
}

func TestStaleRingCursorAfterResetNeverJumpsClockForward(t *testing.T) {
	ring := NewFloatRing(65536)
	clk := NewLiveClock(48000)
	p := New(rampRenderer{}, ring, clk, Config{
		EngineRate:    48000,
		DeviceRate:    48000,
		PeriodFrames:  256,
		ChunkFrames:   256,
		InitialAhead:  20 * time.Millisecond,
		MinAhead:      15 * time.Millisecond,
		MaxAhead:      80 * time.Millisecond,
		ExternalClock: true,
	})
	p.Prefill()

	// Simulate 100 seconds of playback (4,800,000 frames):
	outL := make([]float32, 512)
	outR := make([]float32, 512)
	const sessionFrames = 100 * 48000
	var consumed uint64
	for consumed < sessionFrames {
		got := ring.ReadPlanar(outL, outR)
		consumed += uint64(got)
		p.Step()
	}
	p.ReportPlayedAt(consumed, 100*time.Second)
	beforeReset := clk.Snapshot()
	if beforeReset.PlayedFrames < sessionFrames {
		t.Fatalf("pre-reset PlayedFrames = %d, want >= %d", beforeReset.PlayedFrames, sessionFrames)
	}

	// Reset ring and rebase pump (e.g. interruption ended), resetting writePos to small prefill (~960 frames):
	p.ResetAndRebase(func() {
		ring.Reset()
	}, 48000, 256)

	// Finding 5: an in-flight external telemetry timer arrives late with the STALE pre-reset
	// ringReadFrames = 4,800,000 (> post-reset writePos). Clock MUST NOT jump to ~9,600,000,
	// and lastReportFrames MUST NOT be poisoned to 4,800,000!
	p.ReportPlayedAt(consumed, 100*time.Second+8*time.Millisecond)
	afterStale := clk.Snapshot()
	if afterStale.PlayedFrames > beforeReset.PlayedFrames+4800 {
		t.Fatalf("Finding 5: stale ringReadFrames=%d after ResetAndRebase jumped PlayedFrames from %d to %d!",
			consumed, beforeReset.PlayedFrames, afterStale.PlayedFrames)
	}

	gotPost := ring.ReadPlanar(outL, outR)
	if gotPost != 512 {
		t.Fatalf("post-reset ReadPlanar = %d, want 512", gotPost)
	}
	p.ReportPlayedAt(uint64(gotPost), 100*time.Second+16*time.Millisecond)
	afterValid := clk.Snapshot()
	if afterValid.PlayedFrames != afterStale.PlayedFrames+uint64(gotPost) {
		t.Fatalf("post-reset valid ReportPlayedAt(%d) frozen at PlayedFrames=%d, want %d (stale cursor poisoned lastReportFrames)",
			gotPost, afterValid.PlayedFrames, afterStale.PlayedFrames+uint64(gotPost))
	}
}

func TestPumpRound13ResamplerSyncDepthAndUnderruns(t *testing.T) {
	// 1. Apple #1 & Pump Nit (pump.go:451, 460, 503, 513, 1031):
	// Identical 440 Hz sine on Master and Stream 1 at 48k -> 44.1k resampling MUST stay
	// phase-locked on (a) mid-session SetStreams attach, (b) un-stall via stageStreamsLocked
	// when consumer resumes reading rd > 0, and (c) TrimStreamForAttach!
	{
		ring := NewFloatRing(65536)
		monoRing := newMonoTestRing(8192)
		clk := NewLiveClock(48000)
		p := New(dualSineRenderer{masterFreq: 440.0, streamFreq: 440.0, sr: 48000.0}, ring, clk, Config{
			EngineRate:   48000,
			DeviceRate:   44100,
			PeriodFrames: 256,
			ChunkFrames:  256,
			InitialAhead: 20 * time.Millisecond,
			MinAhead:     15 * time.Millisecond,
			MaxAhead:     80 * time.Millisecond,
		})
		p.Prefill()
		outL := make([]float32, 256)
		outR := make([]float32, 256)
		outM := make([]float32, 256)

		// Advance Master by 7 periods @ 44.1 kHz so Master's resampler has non-zero fractional phase:
		for range 7 {
			_ = ring.ReadPlanar(outL, outR)
			p.Step()
		}

		// (a) Attach Stream 1 mid-playback via SetStreams (exercises pump.go:451 & 460):
		p.SetStreams([]StreamSink{{ID: 1, Ring: monoRing}})
		p.Step()
		// Drain prefill + resampler history settle (12 periods), then assert lockstep sine match:
		for range 12 {
			gotM := ring.ReadPlanar(outL, outR)
			gotS := monoRing.ReadMono(outM)
			if gotM != 256 || gotS != 256 {
				t.Fatalf("mid-session SetStreams attach underran: gotM=%d gotS=%d, want 256", gotM, gotS)
			}
			p.Step()
		}
		for i := 0; i < 256; i++ {
			if diff := math.Abs(float64(outM[i] - outL[i])); diff > 1e-4 {
				t.Fatalf("Pump Nit (pump.go:451 SetStreams SyncPhaseFrom): sample[%d] stream=%v vs master=%v (diff=%v)!",
					i, outM[i], outL[i], diff)
			}
		}

		// (b) Stop reading Stream 1 (resetting rd=0 while stepping Master) until Stream 1 stalls,
		// then resume reading WITHOUT TrimStreamForAttach so stageStreamsLocked (pump.go:1031) un-stalls it!
		monoRing.read = 0
		monoRing.write = 0
		p.SetStreams([]StreamSink{{ID: 1, Ring: monoRing}})
		for range 60 {
			_ = ring.ReadPlanar(outL, outR)
			p.Step()
		}
		// Read 1 frame so rd > 0 triggers un-stall in stageStreamsLocked on the next Step(),
		// then align Stream 1's read cursor with its freshly written tail and verify 0 clicks / 0 phase error!
		_ = monoRing.ReadMono(outM[:1])
		_ = ring.ReadPlanar(outL, outR)
		p.Step()
		masterBuf := p.writePos - ring.ReadPos()
		if monoRing.write > masterBuf {
			monoRing.read = monoRing.write - masterBuf
		}
		for c := range 16 {
			gotM := ring.ReadPlanar(outL, outR)
			gotS := monoRing.ReadMono(outM)
			if gotM != 256 || gotS != 256 {
				t.Fatalf("Apple #1 (un-stall cycle %d): underrun gotM=%d gotS=%d!", c, gotM, gotS)
			}
			p.Step()
			if c >= 6 {
				for i := 0; i < 256; i++ {
					if diff := math.Abs(float64(outM[i] - outL[i])); diff > 1e-4 {
						t.Fatalf("Apple #1 (pump.go:1031 un-stall SyncPhaseFrom, cycle %d sample %d): stream=%v vs master=%v (diff=%v)!",
							c, i, outM[i], outL[i], diff)
					}
				}
			}
		}

		// (c) Exercise TrimStreamForAttach on both unstalled surplus (stRd == 0 && stBuf > want) and stalled reset:
		monoRing2 := newMonoTestRing(8192)
		p.SetStreams([]StreamSink{{ID: 2, Ring: monoRing2}})
		for range 6 {
			_ = ring.ReadPlanar(outL, outR)
			p.Step()
		}
		trimmed := false
		p.TrimStreamForAttach(2, func(newRead uint64) {
			trimmed = true
			monoRing2.read = newRead
		}, nil)
		if !trimmed {
			t.Fatal("expected TrimStreamForAttach to trim surplus frames on unpulled stream 2")
		}
		monoRing3 := newMonoTestRing(8192)
		p.SetStreams([]StreamSink{{ID: 1, Ring: monoRing3}})
		for range 60 {
			_ = ring.ReadPlanar(outL, outR)
			p.Step()
		}
		wasReset := false
		p.TrimStreamForAttach(1, nil, func() {
			wasReset = true
			monoRing3.read = 0
			monoRing3.write = 0
		})
		if !wasReset {
			t.Fatal("expected TrimStreamForAttach to reset stalled stream 3")
		}
		for range 16 {
			_ = ring.ReadPlanar(outL, outR)
			_ = monoRing3.ReadMono(outM)
			p.Step()
		}
		for i := 0; i < 256; i++ {
			if diff := math.Abs(float64(outM[i] - outL[i])); diff > 1e-4 {
				t.Fatalf("TrimStreamForAttach stalled SyncPhaseFrom mismatch at %d: stream=%v master=%v!", i, outM[i], outL[i])
			}
		}
	}

	// 2. Apple #2 & ReportPlayedAt ordering guards (pump.go:256, 548, 561):
	{
		ring := NewFloatRing(16384)
		clk := NewLiveClock(48000)
		p := New(rampRenderer{}, ring, clk, Config{
			EngineRate:    48000,
			DeviceRate:    48000,
			PeriodFrames:  256,
			ChunkFrames:   256,
			InitialAhead:  20 * time.Millisecond,
			MinAhead:      15 * time.Millisecond,
			MaxAhead:      80 * time.Millisecond,
			ExternalClock: true,
		})
		p.Prefill()
		outL := make([]float32, 256)
		outR := make([]float32, 256)
		for range 8 {
			_ = ring.ReadPlanar(outL, outR)
			p.Step()
		}
		ring.SimulateUnderrun()
		ring.SimulateUnderrun()
		p.Step()
		// Even if a stale smaller underrun count (1 < 2) were ever observed, totalUnderrunsLocked MUST NOT double to 3:
		p.stepMu.Lock()
		gotU := p.totalUnderrunsLocked(1)
		p.stepMu.Unlock()
		if gotU != 2 {
			t.Fatalf("Apple #2: backwards raw underrun reading inflated totalUnderrunsLocked to %d, want 2!", gotU)
		}

		p.ReportPlayedAt(1024, 2*time.Millisecond)
		if clk.PlayedFrames() != 1024 {
			t.Fatalf("expected PlayedFrames=1024, got %d", clk.PlayedFrames())
		}
		// Smaller ringReadFrames (512 < 1024) with later elapsed (20ms) MUST be rejected without poisoning lastReportElapsed:
		p.ReportPlayedAt(512, 20*time.Millisecond)
		p.ReportPlayedAt(1280, 5*time.Millisecond)
		if clk.PlayedFrames() != 1280 {
			t.Fatalf("out-of-order frames guard failed: PlayedFrames=%d, want 1280", clk.PlayedFrames())
		}
		// Smaller elapsed (3ms < 5ms) with larger frames (1536 > 1280) MUST be rejected:
		p.ReportPlayedAt(1536, 3*time.Millisecond)
		if clk.PlayedFrames() != 1280 {
			t.Fatalf("out-of-order elapsed guard failed: PlayedFrames=%d, want 1280", clk.PlayedFrames())
		}
	}

	// 3. Apple #3 (depth.go:223):
	// One underrun DURING a temporarily large IO period (2,400 -> 4,800 floor) MUST NOT pin
	// render-ahead at maxFrames (9,600) after the IO period returns to 256!
	{
		d := NewAdaptiveDepth(DepthConfig{
			InitialFrames:       960,
			MinFrames:           720,
			MaxFrames:           9600,
			PeriodFrames:        256,
			RingCapacityFrames:  65536,
			HealthyWindowFrames: 48000 * 30,
		})
		d.ReconfigurePeriod(2400, 65536)
		if d.TargetFrames() != 4800 {
			t.Fatalf("expected temporary period=2400 floor 4800, got %d", d.TargetFrames())
		}
		if gotDuring := d.Observe(2400, 1); gotDuring != 9600 {
			t.Fatalf("expected depth=9600 during large-period underrun, got %d", gotDuring)
		}
		d.ReconfigurePeriod(256, 65536)
		if gotAfter := d.TargetFrames(); gotAfter > 1920 || gotAfter <= 960 {
			t.Fatalf("Apple #3: underrun during temporary 2400-frame period pinned depth at %d after returning to 256 (want 1472 in (960..1920])!", gotAfter)
		}
	}
}

func TestAdaptiveDepthRound14SamePeriodAndRateFloorPreservation(t *testing.T) {
	// 1. Apple #1 (depth.go:146):
	// Underrun-earned headroom MUST NOT be discarded by a format report whose period is unchanged!
	// At 48 kHz, InitialAhead=40ms (1920), period=1024 (floor=2048):
	// 2048 -> 1 underrun -> 4096 -> ReconfigurePeriod(1024) MUST stay 4096 (not clamp to 2880!).
	{
		d := NewAdaptiveDepth(DepthConfig{
			SampleRate:         48000,
			InitialAhead:       40 * time.Millisecond,
			MinAhead:           20 * time.Millisecond,
			MaxAhead:           250 * time.Millisecond,
			HealthyWindow:      30 * time.Second,
			PeriodFrames:       1024,
			RingCapacityFrames: 65536,
		})
		if got := d.TargetFrames(); got != 2048 {
			t.Fatalf("initial period=1024 TargetFrames = %d, want 2048", got)
		}
		if got := d.Observe(1024, 1); got != 4096 {
			t.Fatalf("after 1 underrun at period=1024 TargetFrames = %d, want 4096", got)
		}
		d.ReconfigurePeriod(1024, 65536)
		if got := d.TargetFrames(); got != 4096 {
			t.Fatalf("Apple #1: same-period ReconfigurePeriod(1024) discarded underrun headroom: got %d, want 4096", got)
		}
		if got := d.Observe(1024, 2); got != 6144 {
			t.Fatalf("after 2nd underrun at period=1024 TargetFrames = %d, want 6144", got)
		}
		d.ReconfigurePeriod(1024, 65536)
		if got := d.TargetFrames(); got != 6144 {
			t.Fatalf("Apple #1: same-period ReconfigurePeriod(1024) after 2nd underrun got %d, want 6144", got)
		}

		// End-to-end via Pump.SetDeviceFormat(48000, 1024):
		ring := NewFloatRing(65536)
		clk := NewLiveClock(48000)
		p := New(sineRenderer{freq: 440, sr: 48000}, ring, clk, Config{
			EngineRate:   48000,
			DeviceRate:   48000,
			PeriodFrames: 1024,
			ChunkFrames:  256,
			InitialAhead: 40 * time.Millisecond,
			MinAhead:     20 * time.Millisecond,
			MaxAhead:     250 * time.Millisecond,
		})
		p.Prefill()
		if got := p.TargetDepthFrames(); got != 2048 {
			t.Fatalf("Pump initial period=1024 TargetDepthFrames = %d, want 2048", got)
		}
		ring.SimulateUnderrun()
		p.Step()
		if got := p.TargetDepthFrames(); got != 4096 {
			t.Fatalf("Pump post-underrun period=1024 TargetDepthFrames = %d, want 4096", got)
		}
		p.SetDeviceFormat(48000, 1024)
		if got := p.TargetDepthFrames(); got != 4096 {
			t.Fatalf("Apple #1 (Pump.SetDeviceFormat): same-format report discarded headroom: got %d, want 4096", got)
		}
	}

	// 2. Apple #2 (depth.go:183):
	// Sample-rate change MUST NOT zero or under-scale persisted underrun headroom when the IO period
	// inflates the 2x-period floor!
	{
		// (2a) Underrun directly at period=4096, then switch 48 kHz -> 44.1 kHz at period=4096:
		d := NewAdaptiveDepth(DepthConfig{
			SampleRate:         48000,
			InitialAhead:       40 * time.Millisecond,
			MinAhead:           20 * time.Millisecond,
			MaxAhead:           450 * time.Millisecond,
			HealthyWindow:      30 * time.Second,
			PeriodFrames:       4096,
			RingCapacityFrames: 65536,
		})
		if got := d.TargetFrames(); got != 8192 {
			t.Fatalf("initial period=4096 TargetFrames = %d, want 8192", got)
		}
		if got := d.Observe(4096, 1); got != 16384 {
			t.Fatalf("post-underrun period=4096 TargetFrames = %d, want 16384", got)
		}
		d.ReconfigureRate(DepthConfig{
			SampleRate:         44100,
			InitialAhead:       40 * time.Millisecond,
			MinAhead:           20 * time.Millisecond,
			MaxAhead:           450 * time.Millisecond,
			HealthyWindow:      30 * time.Second,
			PeriodFrames:       4096,
			RingCapacityFrames: 65536,
		})
		if got := d.TargetFrames(); got != 16384 {
			t.Fatalf("Apple #2a: ReconfigureRate(44100, period=4096) lost underrun headroom: got %d, want 16384", got)
		}
		// Dropping period to 256 at 44.1 kHz still retains duration-earned headroom (60ms @ 44.1k = 2646 > initial 1764):
		d.ReconfigurePeriod(256, 65536)
		if got := d.TargetFrames(); got <= 1764 {
			t.Fatalf("Apple #2a: ReconfigureRate zeroed duration headroom once period dropped to 256: got %d <= 1764", got)
		}

		// (2b) Earn 90ms (2 underruns: 40ms -> 60ms -> 90ms = 4320 frames) at period=256,
		// temporarily move to period=4096 (floor=8192 > 4320), switch rate to 44.1 kHz,
		// then return to period=256 -> MUST preserve exact 90ms @ 44.1 kHz = 3969 frames!
		d2 := NewAdaptiveDepth(DepthConfig{
			SampleRate:         48000,
			InitialAhead:       40 * time.Millisecond,
			MinAhead:           20 * time.Millisecond,
			MaxAhead:           450 * time.Millisecond,
			HealthyWindow:      30 * time.Second,
			PeriodFrames:       256,
			RingCapacityFrames: 65536,
		})
		_ = d2.Observe(256, 1) // 60ms = 2880
		if got := d2.Observe(256, 2); got != 4320 {
			t.Fatalf("2 underruns at 48k/256 = %d, want 4320 (90ms)", got)
		}
		d2.ReconfigurePeriod(4096, 65536) // floor=8192 dominates 4320 without inflating past 8192
		if got := d2.TargetFrames(); got != 8192 {
			t.Fatalf("Apple #2b: ReconfigurePeriod(4096) after duration-dominated underruns inflated target to %d, want 8192", got)
		}
		d2.ReconfigureRate(DepthConfig{
			SampleRate:         44100,
			InitialAhead:       40 * time.Millisecond,
			MinAhead:           20 * time.Millisecond,
			MaxAhead:           450 * time.Millisecond,
			HealthyWindow:      30 * time.Second,
			PeriodFrames:       4096,
			RingCapacityFrames: 65536,
		})
		d2.ReconfigurePeriod(256, 65536)
		if got := d2.TargetFrames(); got != 3969 {
			t.Fatalf("Apple #2b: persisted 90ms underrun target lost across period=4096 rate change: got %d, want 3969", got)
		}
	}
}

func TestLiveClockOldSnapshotCompletesAfterReset(t *testing.T) {
	c := NewLiveClock(48000)
	c.Update(96000, 0, 0, 0, 0, 48000, false)
	// Pause a reader between its coherent state read and its floor update.
	old := c.readState()
	c.Reset(48000)
	if got := old.snapshotAt(0); got.NowFrames != 96000 || got.SessionEpoch != 0 {
		t.Fatalf("in-flight snapshot = %+v", got)
	}
	if got := c.Snapshot(); got.NowFrames != 0 || got.SessionEpoch != 1 {
		t.Fatalf("reset snapshot after old reader completed = %+v", got)
	}
}

func TestAdaptiveDepthHealthyShrinkAcrossPeriodDrop(t *testing.T) {
	d := NewAdaptiveDepth(DepthConfig{
		SampleRate: 48000, InitialAhead: 40 * time.Millisecond, MinAhead: 20 * time.Millisecond,
		MaxAhead: 100 * time.Millisecond, PeriodFrames: 4096, RingCapacityFrames: 65536,
		HealthyWindowFrames: 48000,
	})
	d.Observe(4096, 1)
	d.Observe(4096+48000, 1)
	atLargePeriod := d
	d.ReconfigurePeriod(256, 65536)
	// 40ms grew to 60ms (2880 frames), then shrank by a quarter of
	// the old period. The old 8192-frame floor must fall away.
	if got := d.TargetFrames(); got != 2880-1024 {
		t.Fatalf("target after period drop = %d, want %d", got, 2880-1024)
	}
	// Exhaust the period-based growth, then drop the period at the floor.
	for window := uint64(2); window <= 8; window++ {
		atLargePeriod.Observe(4096+window*48000, 1)
	}
	atLargePeriod.ReconfigurePeriod(256, 65536)
	if got := atLargePeriod.TargetFrames(); got != 960 {
		t.Fatalf("target after full recovery = %d, want 960", got)
	}
}

func TestAdaptiveDepthShrinksFirstWindowAfterBurst(t *testing.T) {
	d := NewAdaptiveDepth(DepthConfig{
		SampleRate: 48000, InitialAhead: 40 * time.Millisecond, MinAhead: 30 * time.Millisecond,
		MaxAhead: 100 * time.Millisecond, PeriodFrames: 256, RingCapacityFrames: 65536,
		HealthyWindowFrames: 48000,
	})
	if got := d.Observe(256, 100); got != 4800 {
		t.Fatalf("saturated target = %d, want 4800", got)
	}
	if got := d.Observe(256+48000, 100); got != 4800-64 {
		t.Fatalf("first healthy window target = %d, want %d", got, 4800-64)
	}

	// Period-dominated growth capped by a smaller ring must also shrink in the first window.
	dp := NewAdaptiveDepth(DepthConfig{
		SampleRate: 48000, InitialAhead: 10 * time.Millisecond, MinAhead: 10 * time.Millisecond,
		MaxAhead: 40 * time.Millisecond, PeriodFrames: 1024, RingCapacityFrames: 65536,
		HealthyWindowFrames: 48000,
	})
	if got := dp.Observe(1024, 10); got != 8192 {
		t.Fatalf("period-saturated target = %d, want 8192", got)
	}
	dp.ReconfigurePeriod(1024, 5120) // maxFrames = 4096 (maxPeriods = 2)
	if got := dp.TargetFrames(); got != 4096 {
		t.Fatalf("ring-capped target = %d, want 4096", got)
	}
	if got := dp.Observe(1024+48000, 10); got != 4096-256 {
		t.Fatalf("first healthy window period-capped target = %d, want %d", got, 4096-256)
	}
}

func TestPumpFlushLiveChunkImmediateBoundedAndZeroAllocs(t *testing.T) {
	ring := NewFloatRing(16384)
	clk := NewLiveClock(48000)
	p := New(rampRenderer{}, ring, clk, Config{
		EngineRate:   48000,
		DeviceRate:   48000,
		PeriodFrames: 128,
		ChunkFrames:  256,
		InitialAhead: 20 * time.Millisecond, // 960 frames
		MinAhead:     16 * time.Millisecond,
		MaxAhead:     80 * time.Millisecond,
	})
	p.Prefill()
	baseBuf := p.writePos - ring.ReadPos()
	if baseBuf != 960 {
		t.Fatalf("initial buffered = %d, want 960", baseBuf)
	}

	// While paused, FlushLiveChunk must be a no-op so suspended browser contexts
	// never accumulate buffered audio before AudioContext.resume() completes.
	p.SetPaused(true)
	p.FlushLiveChunk()
	if got := p.writePos - ring.ReadPos(); got != 960 {
		t.Fatalf("FlushLiveChunk wrote while paused: buffered=%d, want 960", got)
	}
	p.SetPaused(false)

	// Even when already at targetAhead (960 frames, e.g. between MessagePort clk
	// reports), FlushLiveChunk immediately renders one 64-frame live quantum, and
	// repeated burst calls cap cleanly at targetAhead + 2*PeriodFrames (1216).
	p.FlushLiveChunk()
	if got := p.writePos - ring.ReadPos(); got != 960+ntaudio.SynthBlockFrames {
		t.Fatalf("buffered after single FlushLiveChunk = %d, want %d", got, 960+ntaudio.SynthBlockFrames)
	}
	for range 20 {
		p.FlushLiveChunk()
	}
	if got := p.writePos - ring.ReadPos(); got != 960+2*128 {
		t.Fatalf("buffered after burst FlushLiveChunk = %d, want capped %d", got, 960+2*128)
	}

	outL := make([]float32, 128)
	outR := make([]float32, 128)
	allocs := testing.AllocsPerRun(200, func() {
		_ = ring.ReadPlanar(outL, outR)
		p.FlushLiveChunk()
	})
	if allocs != 0 {
		t.Fatalf("Pump.FlushLiveChunk allocs = %v, want 0", allocs)
	}
}
