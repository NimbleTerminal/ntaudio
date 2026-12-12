// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

//go:build (darwin || ios) && cgo

package apple

import (
	"errors"
	"math"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/engine"
	"nimbleterminal.dev/ntaudio/engine/spatial"
	"nimbleterminal.dev/ntaudio/inst/sf2"
	"nimbleterminal.dev/ntaudio/internal/testutil"
	"nimbleterminal.dev/ntaudio/midi"
	"nimbleterminal.dev/ntaudio/output"
	"nimbleterminal.dev/ntaudio/output/offline"
	"nimbleterminal.dev/ntaudio/seq"
)

type appleTestToneRenderer struct {
	masterHz float64
	streamHz float64
	sr       float64
}

func (a appleTestToneRenderer) Render(start uint64, left, right []float32) {
	for i := range left {
		ph := 2.0 * math.Pi * a.masterHz * float64(start+uint64(i)) / a.sr
		v := float32(math.Sin(ph) * 0.4)
		left[i] = v
		right[i] = -v
	}
}

func (a appleTestToneRenderer) RenderStream(id ntaudio.StreamID, start uint64, mono []float32) {
	if id != 1 {
		clear(mono)
		return
	}
	for i := range mono {
		ph := 2.0 * math.Pi * a.streamHz * float64(start+uint64(i)) / a.sr
		mono[i] = float32(math.Sin(ph) * 0.4)
	}
}

func TestAppleOutputCABIInterruptionAndEmitterTable(t *testing.T) {
	song, err := midi.Parse(testutil.MinimalFixtureSMF())
	if err != nil {
		t.Fatal(err)
	}
	font, err := sf2.ParseSoundFont(testutil.MinimalPianoSF2())
	if err != nil {
		t.Fatal(err)
	}
	sy, err := sf2.NewSynth(font, sf2.DefaultSynthConfig())
	if err != nil {
		t.Fatal(err)
	}
	sr := offline.NewSongRenderer(song, sy, seq.Config{SampleRate: ntaudio.SampleRate})
	sr.Sequencer().Play()

	out := New()
	defer out.Close()

	// Configure 512-frame slice quantum via C ABI style SetOutputFormat before Start:
	out.SetOutputFormat(48000, 512)
	if err := out.Start(sr, output.Config{SampleRate: 48000}); err != nil {
		t.Fatal(err)
	}

	mr := out.MasterRingForTest()
	if mr == nil {
		t.Fatal("expected non-nil master ring")
	}

	// Pull 10 slices of 512 planar stereo frames via C ntaudio_ring_read_planar_stereo:
	left := make([]float32, 512)
	right := make([]float32, 512)
	nonZero := false
	for s := 0; s < 10; s++ {
		got := mr.ReadPlanarStereoForTest(left, right)
		if got != 512 {
			t.Fatalf("slice %d: got %d frames, want 512", s, got)
		}
		for i := range left {
			if left[i] != 0 || right[i] != 0 {
				nonZero = true
			}
		}
		time.Sleep(8 * time.Millisecond)
	}
	if !nonZero {
		t.Fatal("expected non-silent audio from Apple master ring")
	}
	if mr.Underruns() != 0 {
		t.Fatalf("underruns = %d, want 0", mr.Underruns())
	}

	// Simulate audio session interruption begin -> end -> clean refill with 0 underruns:
	out.HandleInterruption(true)
	out.HandleInterruption(false)
	gotAfterResume := mr.ReadPlanarStereoForTest(left, right)
	if gotAfterResume != 512 || mr.Underruns() != 0 {
		t.Fatalf("after interruption resume: got=%d underruns=%d", gotAfterResume, mr.Underruns())
	}

	// Verify coordinate conversion & seqlock emitter table publish:
	pos := ConvertCityToAudioPos(3.0, 5.0, 1.5)
	if pos != [3]float32{3.0, 1.5, -5.0} {
		t.Fatalf("unexpected ConvertCityToAudioPos: %v", pos)
	}
	out.PublishEmitters([]EmitterState{{Pos: pos, Gain: 0.8, RefDist: 1.0, MaxDist: 50.0, Rolloff: 1.0, StreamID: 1}})
	if srMono := out.EnsureStreamRing(1); srMono == nil {
		t.Fatal("expected mono stream ring allocation")
	}
}

func TestAppleConcurrentReportPlayedRouteRateChangeAndEmitterStreamSafety(t *testing.T) {
	out := New()
	defer out.Close()

	rend := appleTestToneRenderer{masterHz: 440.0, streamHz: 660.0, sr: 48000.0}
	out.SetOutputFormat(48000, 512)
	if err := out.Start(rend, output.Config{SampleRate: 48000}); err != nil {
		t.Fatal(err)
	}
	out.PublishEmitters([]EmitterState{{Pos: [3]float32{0, 0, -3}, Gain: 1.0, RefDist: 1.0, MaxDist: 50.0, Rolloff: 1.0, StreamID: 1}})

	mr := out.MasterRingForTest()
	if mr == nil {
		t.Fatal("expected master ring")
	}

	// 1. Switch live to 44.1 kHz without stopping Output or freeing emitter stream 1,
	// and verify the mono emitter stream resamples 660 Hz accurately (not ~8% flat)!
	out.SetOutputFormat(44100, 512)
	// Drain pre-switch 48 kHz buffered frames (~40 ms), then capture 250 ms at 44.1 kHz:
	drainL := make([]float32, 512)
	drainR := make([]float32, 512)
	drainM := make([]float32, 512)
	for i := 0; i < 8; i++ {
		tok := uint64(1000 + i)
		_ = PullMasterStereoTimedCABIForTest(drainL, drainR, tok)
		_ = PullStreamMonoTimedCABIForTest(1, drainM, tok)
		time.Sleep(8 * time.Millisecond)
	}

	capturedMono := make([]float32, 0, 12000)
	var capTok uint64 = 2000
	for len(capturedMono) < 11025 {
		capTok++
		_ = PullMasterStereoTimedCABIForTest(drainL[:256], drainR[:256], capTok)
		got := PullStreamMonoTimedCABIForTest(1, drainM[:256], capTok)
		if got > 0 {
			capturedMono = append(capturedMono, drainM[:got]...)
		}
		time.Sleep(5 * time.Millisecond)
	}
	crossings := 0
	firstCross, lastCross := -1, -1
	for i := 32; i < len(capturedMono); i++ {
		if capturedMono[i-1] <= 0 && capturedMono[i] > 0 {
			if firstCross < 0 {
				firstCross = i
			} else {
				lastCross = i
				crossings++
			}
		}
	}
	if crossings < 80 {
		t.Fatalf("expected active 660 Hz mono emitter crossings after 44.1 kHz switch, got %d", crossings)
	}
	measuredHz := float64(crossings) * 44100.0 / float64(lastCross-firstCross)
	if math.Abs(measuredHz-660.0) > 4.0 {
		t.Fatalf("mono emitter pitch at 44.1 kHz = %.2f Hz, want ~660.0 Hz (unresampled would be ~606.4 Hz)", measuredHz)
	}

	// 2. Hammer ReportPlayed + SetOutputFormat + Snapshot + pure-C stream pulls concurrently
	// (including after inducing an underrun, and continuing to pull during/after out.Stop()):
	var stopAudio atomic.Bool
	var wg sync.WaitGroup

	// Force one underrun so old dual-writer clock bug would disagree and flip PlayedFrames:
	bigL := make([]float32, 8192)
	bigR := make([]float32, 8192)
	for i := 0; i < 12; i++ {
		_ = mr.ReadPlanarStereoForTest(bigL, bigR)
	}

	wg.Add(3)
	// Simulated CoreAudio IO consumer thread:
	go func() {
		defer wg.Done()
		l := make([]float32, 256)
		r := make([]float32, 256)
		m := make([]float32, 256)
		var ioTok uint64 = 50000
		for !stopAudio.Load() {
			ioTok++
			_ = PullMasterStereoTimedCABIForTest(l, r, ioTok)
			_ = PullStreamMonoTimedCABIForTest(1, m, ioTok)
			time.Sleep(2 * time.Millisecond)
		}
	}()
	// Simulated 8 ms Swift clock telemetry timer + monotonic PlayedFrames reader:
	go func() {
		defer wg.Done()
		var prevPlayed uint64
		for !stopAudio.Load() {
			rd := mr.ReadPos()
			out.ReportPlayed(rd, 0)
			snap := out.Clock().Snapshot()
			if snap.SampleRate != 48000 {
				t.Errorf("Clock.SampleRate = %d, want 48000 EngineRate", snap.SampleRate)
				return
			}
			if snap.PlayedFrames < prevPlayed {
				t.Errorf("PlayedFrames flipped backward: %d < %d", snap.PlayedFrames, prevPlayed)
				return
			}
			prevPlayed = snap.PlayedFrames
			time.Sleep(2 * time.Millisecond)
		}
	}()
	// Simulated rapid hardware route/rate flaps:
	go func() {
		defer wg.Done()
		rates := []float64{44100, 48000, 96000, 44100}
		for i := 0; i < 16 && !stopAudio.Load(); i++ {
			out.SetOutputFormat(rates[i%len(rates)], 512)
			time.Sleep(6 * time.Millisecond)
		}
	}()

	time.Sleep(110 * time.Millisecond)
	// Stop Go output while simulated audio thread is still calling PullStreamMonoCABIForTest:
	if err := out.Stop(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(15 * time.Millisecond)
	stopAudio.Store(true)
	wg.Wait()
}

func TestAppleDelayedStartReanchorsClockEpochWithoutAheadSkew(t *testing.T) {
	out := New()
	defer out.Close()

	// Wait 120 ms between New() and Start(): previously LiveClock.epoch stayed at
	// New() while o.epochMach reset at Start(), pushing NowFrames to maxInterpFrames (1024)!
	time.Sleep(120 * time.Millisecond)

	if err := out.Start(appleTestToneRenderer{masterHz: 440, streamHz: 660, sr: 48000}, output.Config{SampleRate: 48000}); err != nil {
		t.Fatal(err)
	}
	mr := out.MasterRingForTest()
	out.ReportPlayed(mr.ReadPos(), 0)
	snap := out.Clock().Snapshot()
	if snap.PlayedFrames != 0 {
		t.Fatalf("expected PlayedFrames=0 before consumer pulls, got %d", snap.PlayedFrames)
	}
	// Sub-block interpolation right after Start() + ReportPlayed must be tiny (< 192 frames = 4 ms),
	// NOT clamped at maxInterpFrames (1024 frames = 21.3 ms)!
	if snap.NowFrames > 192 {
		t.Fatalf("delayed Start() skewed Clock.NowFrames = %d (expected <= 192)", snap.NowFrames)
	}
}

type multiStreamToneRenderer struct {
	sr float64
}

func (m multiStreamToneRenderer) Render(start uint64, left, right []float32) {
	for i := range left {
		ph := 2.0 * math.Pi * 440.0 * float64(start+uint64(i)) / m.sr
		v := float32(math.Sin(ph) * 0.3)
		left[i] = v
		right[i] = -v
	}
}

func (m multiStreamToneRenderer) RenderStream(id ntaudio.StreamID, start uint64, mono []float32) {
	if id == 0 {
		clear(mono)
		return
	}
	freq := 330.0 + float64(id%12)*55.0
	for i := range mono {
		ph := 2.0 * math.Pi * freq * float64(start+uint64(i)) / m.sr
		mono[i] = float32(math.Sin(ph) * 0.4)
	}
}

func TestAppleCopyEmittersSeqlockNoTornSnapshots(t *testing.T) {
	out := New()
	defer out.Close()

	if err := out.Start(multiStreamToneRenderer{sr: 48000}, output.Config{SampleRate: 48000}); err != nil {
		t.Fatal(err)
	}

	var stopReaders atomic.Bool
	var wg sync.WaitGroup
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stopReaders.Load() {
				ems, _ := CopyEmittersCABIForTest()
				for idx, em := range ems {
					k := em.Pos[0]
					if em.Pos[1] != k*2 || em.Pos[2] != k*3 || em.RefDist != k || em.MaxDist != k*10 ||
						em.Flags != uint32(k) || em.StreamID != uint32(idx+1) {
						t.Errorf("torn emitter slot[%d]: %+v", idx, em)
						return
					}
				}
			}
		}()
	}

	for iter := 1; iter <= 2000; iter++ {
		k := float32(iter)
		batch := make([]EmitterState, 8)
		for i := range batch {
			batch[i] = EmitterState{
				Pos:      [3]float32{k, k * 2, k * 3},
				Gain:     0.5,
				RefDist:  k,
				MaxDist:  k * 10,
				Rolloff:  1.0,
				StreamID: uint32(i + 1),
				Flags:    uint32(iter),
			}
		}
		out.PublishEmitters(batch)
	}
	stopReaders.Store(true)
	wg.Wait()
}

func TestAppleEmitterLifecycleOver64DistinctStreamIDsAndDelayedAttach(t *testing.T) {
	out := New()
	defer out.Close()

	out.SetOutputFormat(48000, 256)
	if err := out.Start(multiStreamToneRenderer{sr: 48000}, output.Config{
		SampleRate:   48000,
		PeriodFrames: 256,
		RenderAhead:  25 * time.Millisecond,
	}); err != nil {
		t.Fatal(err)
	}

	mr := out.MasterRingForTest()
	masterL := make([]float32, 256)
	masterR := make([]float32, 256)
	mono := make([]float32, 256)

	// 1. Cycle through 100 distinct emitter stream IDs (> maxEmitterStreams=64):
	for sid := uint32(1); sid <= 100; sid++ {
		out.PublishEmitters([]EmitterState{{
			Pos:      [3]float32{0, 0, -2},
			Gain:     1.0,
			RefDist:  1.0,
			MaxDist:  50.0,
			Rolloff:  1.0,
			StreamID: sid,
		}})
		sr := out.ActivateStreamRing(ntaudio.StreamID(sid))
		if sr == nil {
			t.Fatalf("ActivateStreamRing(%d) returned nil after pruning prior emitters", sid)
		}
		if sid == 1 || sid == 65 || sid == 100 {
			nonZero := false
			for slice := 0; slice < 10; slice++ {
				time.Sleep(3 * time.Millisecond)
				tok := uint64(80000 + int(sid)*100 + slice)
				_ = PullMasterStereoTimedCABIForTest(masterL, masterR, tok)
				got := PullStreamMonoTimedCABIForTest(ntaudio.StreamID(sid), mono, tok)
				for _, v := range mono[:got] {
					if v != 0 {
						nonZero = true
						break
					}
				}
				if nonZero {
					break
				}
			}
			if !nonZero {
				t.Fatalf("stream %d produced silence (expected active tone past 64th distinct stream ID)", sid)
			}
		}
	}

	// 2. Publish StreamID=250, keep consuming ONLY Master for 300 ms while Swift has not yet
	// attached a source node, then call ActivateStreamRing(250): buffered depth must stay
	// aligned with Master (< 4096 frames), NOT fill the 65,536-frame C ring (~1.36 s lag)!
	out.PublishEmitters([]EmitterState{{
		Pos:      [3]float32{1, 0, -2},
		Gain:     1.0,
		RefDist:  1.0,
		MaxDist:  50.0,
		Rolloff:  1.0,
		StreamID: 250,
	}})
	deadline := time.Now().Add(300 * time.Millisecond)
	for time.Now().Before(deadline) {
		_ = mr.ReadPlanarStereoForTest(masterL, masterR)
		time.Sleep(5 * time.Millisecond)
	}
	sr250 := out.ActivateStreamRing(250)
	if sr250 == nil {
		t.Fatal("ActivateStreamRing(250) returned nil")
	}
	w250 := sr250.WritePos()
	r250 := sr250.ReadPos()
	var avail uint64
	if w250 > r250 {
		avail = w250 - r250
	}
	if avail > 4096 {
		t.Fatalf("delayed emitter attach accumulated %d buffered frames (%.2fs lag), want <= 4096",
			avail, float64(avail)/48000.0)
	}
}

type constStreamIDRenderer struct{}

func (constStreamIDRenderer) Render(_ uint64, left, right []float32) {
	clear(left)
	clear(right)
}

func (constStreamIDRenderer) RenderStream(id ntaudio.StreamID, _ uint64, mono []float32) {
	v := float32(id) * 0.001
	for i := range mono {
		mono[i] = v
	}
}

func TestAppleTryCopyEmittersContentionSlotReuseStopStartRaceAndAheadCap(t *testing.T) {
	out := New()
	defer out.Close()

	// 1. Core Nit 4: --ahead 1h must return ErrAllocFailed immediately without hanging:
	t0 := time.Now()
	if err := out.Start(constStreamIDRenderer{}, output.Config{SampleRate: 48000, RenderAhead: time.Hour}); err == nil {
		_ = out.Stop()
		t.Fatal("expected Start(RenderAhead: 1h) to fail with ErrAllocFailed, got nil")
	}
	if dt := time.Since(t0); dt > 500*time.Millisecond {
		t.Fatalf("Start(RenderAhead: 1h) took %v; expected fast rejection", dt)
	}

	// 2. Finding 1 C ABI failure path: ntaudio_try_copy_emitters returns -1 while writer holds odd seq,
	// 1 when stable, and 0 when Output is stopped!
	if err := out.Start(constStreamIDRenderer{}, output.Config{SampleRate: 48000}); err != nil {
		t.Fatal(err)
	}
	out.PublishEmitters([]EmitterState{{Pos: [3]float32{1, 2, -3}, Gain: 1.0, RefDist: 1, MaxDist: 50, Rolloff: 1, StreamID: 7}})
	st, ems, gen := TryCopyEmittersCABIForTest()
	if st != 1 || len(ems) != 1 || ems[0].StreamID != 7 || gen == 0 {
		t.Fatalf("expected status=1 len=1 stream=7, got st=%d len=%d gen=%d", st, len(ems), gen)
	}

	out.SetEmitterContentionForTest(true) // hold odd seqlock -> simulate mid-publish contention!
	stOdd, _, _ := TryCopyEmittersCABIForTest()
	out.SetEmitterContentionForTest(false) // release back to even on same slot
	if stOdd != -1 {
		t.Fatalf("Finding 1: expected TryCopyEmittersCABIForTest status=-1 under contention, got %d", stOdd)
	}
	stAfter, emsAfter, _ := TryCopyEmittersCABIForTest()
	if stAfter != 1 || len(emsAfter) != 1 || emsAfter[0].StreamID != 7 {
		t.Fatalf("expected recovery after contention: st=%d len=%d", stAfter, len(emsAfter))
	}

	// 3. Core Nit 1: Rapidly reuse stream slot 0 across stream IDs 10..210 while 4 audio threads
	// pull stream 10 — stream 10 readers must ONLY ever see 0.0 or 0.010 (10 * 0.001), NEVER another stream's value!
	var stopSlotTest atomic.Bool
	var slotWG sync.WaitGroup
	for g := 0; g < 4; g++ {
		slotWG.Add(1)
		go func() {
			defer slotWG.Done()
			buf := make([]float32, 64)
			var slotTok uint64 = 90000
			for !stopSlotTest.Load() {
				slotTok++
				got := PullStreamMonoTimedCABIForTest(10, buf, slotTok)
				for _, s := range buf[:got] {
					if s != 0 && math.Abs(float64(s-0.010)) > 1e-6 {
						t.Errorf("Core Nit 1: stream 10 reader observed foreign stream sample %f during slot reuse!", s)
						return
					}
				}
			}
		}()
	}
	for sid := uint32(10); sid <= 130; sid++ {
		out.PublishEmitters([]EmitterState{{Pos: [3]float32{0, 0, -2}, Gain: 1, RefDist: 1, MaxDist: 50, Rolloff: 1, StreamID: sid}})
		_ = out.ActivateStreamRing(ntaudio.StreamID(sid))
		time.Sleep(300 * time.Microsecond)
	}
	stopSlotTest.Store(true)
	slotWG.Wait()

	// 4. Core Nit 3: Overlapping Stop() and Start() must never leak the old session's PlayedFrames into the new session!
	mr := out.MasterRingForTest()
	l := make([]float32, 1024)
	r := make([]float32, 1024)
	for i := 0; i < 30; i++ {
		_ = mr.ReadPlanarStereoForTest(l, r)
		out.ReportPlayed(mr.ReadPos(), 0)
		time.Sleep(2 * time.Millisecond)
	}
	if out.Clock().Snapshot().PlayedFrames < 10000 {
		t.Fatalf("expected >10000 pre-stop PlayedFrames, got %d", out.Clock().Snapshot().PlayedFrames)
	}

	for round := 0; round < 20; round++ {
		var stopDone sync.WaitGroup
		stopDone.Add(1)
		go func() {
			defer stopDone.Done()
			_ = out.Stop()
		}()
		time.Sleep(100 * time.Microsecond)
		for {
			err := out.Start(constStreamIDRenderer{}, output.Config{SampleRate: 48000})
			if err == nil {
				break
			}
			time.Sleep(100 * time.Microsecond)
		}
		stopDone.Wait()
		snap := out.Clock().Snapshot()
		if snap.PlayedFrames > 1024 {
			t.Fatalf("Core Nit 3 (round %d): overlapping Stop/Start leaked stale PlayedFrames=%d into fresh session!", round, snap.PlayedFrames)
		}
	}

	if err := out.Stop(); err != nil {
		t.Fatal(err)
	}
	stStopped, _, _ := TryCopyEmittersCABIForTest()
	if stStopped != 0 {
		t.Fatalf("expected status=0 after Stop(), got %d", stStopped)
	}
}

type silentSourceNode struct{}

func (silentSourceNode) TargetID() ntaudio.TargetID  { return 1 }
func (silentSourceNode) HandleEvent(_ ntaudio.Event) {}
func (silentSourceNode) ResetSession()               {}
func (silentSourceNode) RenderStereo(_ engine.BlockCtx, l, r []float32) {
	clear(l)
	clear(r)
}

func TestAppleCloseReaderSafetyClosedStartPendingRateAndGlobalEmitterGen(t *testing.T) {
	defer ResetPendingOutputFormatForTest()

	// 1. Apple Finding 3: Hardware sample rate reported via ntaudio_set_output_format BEFORE
	// a Go Output exists must be adopted when Output is created and started!
	SetGlobalOutput(nil)
	ReportOutputFormatCABIForTest(44100, 1024)
	outPending := New()
	defer outPending.Close()
	if err := outPending.Start(appleTestToneRenderer{masterHz: 440, streamHz: 660, sr: 48000}, output.Config{SampleRate: ntaudio.SampleRate}); err != nil {
		t.Fatal(err)
	}
	if outPending.SampleRate() != 44100 {
		t.Fatalf("Apple Finding 3: pre-Output ntaudio_set_output_format(44100) was lost! got SampleRate()=%d", outPending.SampleRate())
	}
	_ = outPending.Close()
	ResetPendingOutputFormatForTest()

	// Also verify when Output is constructed first, ntaudio_set_output_format runs while globalOutput==nil,
	// and SetGlobalOutput/Start runs afterwards:
	outPre := New()
	defer outPre.Close()
	ReportOutputFormatCABIForTest(96000, 512)
	SetGlobalOutput(outPre)
	if err := outPre.Start(constStreamIDRenderer{}, output.Config{}); err != nil {
		t.Fatal(err)
	}
	if outPre.SampleRate() != 96000 {
		t.Fatalf("Apple Finding 3: pending format before SetGlobalOutput lost! got SampleRate()=%d", outPre.SampleRate())
	}
	_ = outPre.Close()
	ResetPendingOutputFormatForTest()

	// 2. Apple Finding 10: Replacing Go Output must advance globalEmitterGen monotonically
	// so Swift's NTAudioEngine.lastEmitterGeneration never skips the replacement Output's emitters!
	outGen1 := New()
	if err := outGen1.Start(constStreamIDRenderer{}, output.Config{SampleRate: 48000}); err != nil {
		t.Fatal(err)
	}
	outGen1.PublishEmitters([]EmitterState{{Pos: [3]float32{0, 0, -2}, Gain: 1.0, RefDist: 1, MaxDist: 50, Rolloff: 1, StreamID: 1}})
	st1, _, gen1 := TryCopyEmittersCABIForTest()
	if st1 != 1 || gen1 == 0 {
		t.Fatalf("expected status=1 gen>0 on first Output, got st=%d gen=%d", st1, gen1)
	}
	_ = outGen1.Close()

	outGen2 := New()
	defer outGen2.Close()
	if err := outGen2.Start(constStreamIDRenderer{}, output.Config{SampleRate: 48000}); err != nil {
		t.Fatal(err)
	}
	outGen2.PublishEmitters([]EmitterState{{Pos: [3]float32{2, 0, -3}, Gain: 0.5, RefDist: 1, MaxDist: 50, Rolloff: 1, StreamID: 1}})
	st2, _, gen2 := TryCopyEmittersCABIForTest()
	if st2 != 1 || gen2 <= gen1 {
		t.Fatalf("Apple Finding 10: emitter generation restarted on new Output! gen1=%d gen2=%d (st=%d)", gen1, gen2, st2)
	}
	_ = outGen2.Close()

	// 3. Apple Finding 6: Concurrent C ABI readers during Close() must never UAF/crash,
	// and calling Start() on a closed Output must return ErrClosed!
	for iter := 0; iter < 15; iter++ {
		o := New()
		if err := o.Start(appleTestToneRenderer{masterHz: 440, streamHz: 660, sr: 48000}, output.Config{SampleRate: 48000}); err != nil {
			t.Fatal(err)
		}
		o.PublishEmitters([]EmitterState{{Pos: [3]float32{0, 0, -2}, Gain: 1.0, RefDist: 1, MaxDist: 50, Rolloff: 1, StreamID: 1}})
		_ = o.ActivateStreamRing(1)

		var stopReaders atomic.Bool
		var rwg sync.WaitGroup
		for r := 0; r < 4; r++ {
			rwg.Add(1)
			go func() {
				defer rwg.Done()
				l := make([]float32, 128)
				rt := make([]float32, 128)
				m := make([]float32, 128)
				var rdTok uint64 = 120000
				for !stopReaders.Load() {
					rdTok++
					_ = PullMasterStereoTimedCABIForTest(l, rt, rdTok)
					_ = PullStreamMonoTimedCABIForTest(1, m, rdTok)
					_, _, _ = TryCopyEmittersCABIForTest()
				}
			}()
		}
		time.Sleep(2 * time.Millisecond)
		if err := o.Close(); err != nil {
			t.Fatal(err)
		}
		stopReaders.Store(true)
		rwg.Wait()

		if err := o.Start(constStreamIDRenderer{}, output.Config{SampleRate: 48000}); !errors.Is(err, ErrClosed) {
			t.Fatalf("Apple Finding 6: Start() after Close() returned %v, want ErrClosed", err)
		}
	}

	// 4. Nebula/Apple Finding 4: SystemSpatialized mode rejects Engine graphs with post-emitter stages!
	eng := engine.New(engine.Config{SampleRate: 48000})
	gb := engine.NewGraphBuilder(512)
	emBus := gb.AddBus(10, "em_bus", 1.0, nil)
	gb.AddEmitter(11, 1, silentSourceNode{}, emBus, spatial.DefaultEmitterParams(), nil)
	gb.AddBusStages(emBus, &engine.StereoStage{
		Target: 12,
		Kind:   engine.StageGain,
		Gain:   engine.NewGainRamp(0.5),
	})
	eng.SwapGraph(gb.Build())

	outSpatial := New()
	defer outSpatial.Close()
	if err := outSpatial.Start(eng, output.Config{SampleRate: 48000, SystemSpatialized: true}); !errors.Is(err, ErrUnsupportedSpatialGraph) {
		t.Fatalf("expected ErrUnsupportedSpatialGraph when starting post-emitter graph with SystemSpatialized=true, got %v", err)
	}
}

type trackingFailStartRenderer struct {
	extSpatialCalled bool
	resetCalled      bool
}

func (r *trackingFailStartRenderer) Render(_ uint64, l, rt []float32) {
	clear(l)
	clear(rt)
}
func (r *trackingFailStartRenderer) RenderStream(_ ntaudio.StreamID, _ uint64, mono []float32) {
	clear(mono)
}
func (r *trackingFailStartRenderer) SetExternalSpatial(_ bool) { r.extSpatialCalled = true }
func (r *trackingFailStartRenderer) ResetSession()             { r.resetCalled = true }

func TestAppleRound3LifecycleConcurrencyInterruptionAndGlobalPublication(t *testing.T) {
	defer ResetPendingOutputFormatForTest()

	// 1. Apple Nit 2: Failed Start() must NOT mutate renderer ExternalSpatial or ResetSession!
	tr := &trackingFailStartRenderer{}
	outFail := New()
	defer outFail.Close()
	if err := outFail.Start(tr, output.Config{SampleRate: 48000, SystemSpatialized: true, RenderAhead: 2 * time.Hour}); err == nil {
		_ = outFail.Stop()
		t.Fatal("expected Start(RenderAhead: 2h) to fail")
	}
	if tr.extSpatialCalled || tr.resetCalled {
		t.Fatalf("Apple Nit 2: failed Start mutated renderer! extSpatial=%v reset=%v", tr.extSpatialCalled, tr.resetCalled)
	}

	// 2. Apple Finding 5: SetGlobalOutput adopting a pending hardware rate on an already-running
	// Output must reconfigure its pump/resampler so audio is not pitch-shifted!
	ResetPendingOutputFormatForTest()
	out5 := New()
	defer out5.Close()
	if err := out5.Start(appleTestToneRenderer{masterHz: 440, streamHz: 660, sr: 48000}, output.Config{}); err != nil {
		t.Fatal(err)
	}
	out5.PublishEmitters([]EmitterState{{Pos: [3]float32{0, 0, -3}, Gain: 1, RefDist: 1, MaxDist: 50, Rolloff: 1, StreamID: 1}})
	// Clear globalOutput, report 44.1 kHz hardware format while globalOutput == nil, then re-bind out5:
	SetGlobalOutput(nil)
	ReportOutputFormatCABIForTest(44100, 512)
	SetGlobalOutput(out5)
	if out5.SampleRate() != 44100 {
		t.Fatalf("Apple Finding 5: expected SampleRate()=44100 after SetGlobalOutput, got %d", out5.SampleRate())
	}
	drainL := make([]float32, 256)
	drainR := make([]float32, 256)
	drainM := make([]float32, 256)
	for i := 0; i < 10; i++ {
		tok := uint64(200000 + i)
		_ = PullMasterStereoTimedCABIForTest(drainL, drainR, tok)
		_ = PullStreamMonoTimedCABIForTest(1, drainM, tok)
		time.Sleep(6 * time.Millisecond)
	}
	captured := make([]float32, 0, 12000)
	var cap5Tok uint64 = 210000
	for len(captured) < 11025 {
		cap5Tok++
		_ = PullMasterStereoTimedCABIForTest(drainL, drainR, cap5Tok)
		got := PullStreamMonoTimedCABIForTest(1, drainM, cap5Tok)
		if got > 0 {
			captured = append(captured, drainM[:got]...)
		}
		time.Sleep(4 * time.Millisecond)
	}
	crossings, firstCross, lastCross := 0, -1, -1
	for i := 32; i < len(captured); i++ {
		if captured[i-1] <= 0 && captured[i] > 0 {
			if firstCross < 0 {
				firstCross = i
			} else {
				lastCross = i
				crossings++
			}
		}
	}
	if crossings < 80 {
		t.Fatalf("expected active 660 Hz crossings after SetGlobalOutput rate adoption, got %d", crossings)
	}
	measuredHz := float64(crossings) * 44100.0 / float64(lastCross-firstCross)
	if math.Abs(measuredHz-660.0) > 4.5 {
		t.Fatalf("Apple Finding 5: SetGlobalOutput left pump unconfigured! measured %.2f Hz at 44.1 kHz, want ~660 Hz", measuredHz)
	}
	_ = out5.Close()
	ResetPendingOutputFormatForTest()

	// 3. Apple Finding 6: Starting a Go Output during an active interruption must keep its pump
	// paused and reset/rebase rings when the interruption ends!
	ReportInterruptionCABIForTest(true)
	out6 := New()
	defer out6.Close()
	if err := out6.Start(appleTestToneRenderer{masterHz: 440, streamHz: 660, sr: 48000}, output.Config{
		SampleRate:  48000,
		RenderAhead: 20 * time.Millisecond,
	}); err != nil {
		t.Fatal(err)
	}
	// Drain initial prefill while interrupted: pump MUST stay paused and NOT refill!
	for i := 0; i < 20; i++ {
		_ = PullMasterStereoCABIForTest(drainL, drainR)
		time.Sleep(3 * time.Millisecond)
	}
	var gotWhilePaused uint32
	for i := 0; i < 4; i++ {
		gotWhilePaused += PullMasterStereoCABIForTest(drainL, drainR)
	}
	if gotWhilePaused != 0 {
		t.Fatalf("Apple Finding 6: Output started during interruption ran unpaused! got %d frames after draining prefill", gotWhilePaused)
	}
	// End interruption -> ResetAndRebase refills rings cleanly and resumes pumping:
	ReportInterruptionCABIForTest(false)
	var gotAfterEnd uint32
	for i := 0; i < 10; i++ {
		gotAfterEnd += PullMasterStereoCABIForTest(drainL, drainR)
		time.Sleep(3 * time.Millisecond)
	}
	if gotAfterEnd == 0 {
		t.Fatal("Apple Finding 6: Output did not resume pumping after interruption ended")
	}
	_ = out6.Close()
	ResetPendingOutputFormatForTest()

	// 4. Apple Nit 3: Stopping a superseded Output must NEVER wipe a newly started Output's published C rings!
	for iter := 0; iter < 20; iter++ {
		outOld := New()
		if err := outOld.Start(constStreamIDRenderer{}, output.Config{SampleRate: 48000}); err != nil {
			t.Fatal(err)
		}
		outNew := New()
		if err := outNew.Start(appleTestToneRenderer{masterHz: 440, streamHz: 660, sr: 48000}, output.Config{SampleRate: 48000}); err != nil {
			t.Fatal(err)
		}
		var stopWG sync.WaitGroup
		stopWG.Add(1)
		go func() {
			defer stopWG.Done()
			_ = outOld.Stop()
		}()
		stopWG.Wait()
		if GetGlobalOutput() != outNew {
			t.Fatalf("Apple Nit 3: stopping outOld clobbered globalOutput=%v (want outNew)", GetGlobalOutput())
		}
		gotNew := PullMasterStereoCABIForTest(drainL, drainR)
		if gotNew == 0 {
			t.Fatal("Apple Nit 3: stopping outOld wiped outNew's C master ring!")
		}
		_ = outOld.Close()
		_ = outNew.Close()
	}

	// 5. Apple Findings 1 & 7: Concurrent ReportPlayed / SetOutputFormat / ActivateStreamRing /
	// HandleInterruption / pure-C readers across rapid Stop()/Start() and Close()!
	for iter := 0; iter < 15; iter++ {
		o := New()
		if err := o.Start(appleTestToneRenderer{masterHz: 440, streamHz: 660, sr: 48000}, output.Config{SampleRate: 48000}); err != nil {
			t.Fatal(err)
		}
		var stopWorkers atomic.Bool
		var wwg sync.WaitGroup
		for w := 0; w < 4; w++ {
			wwg.Add(1)
			go func(id int) {
				defer wwg.Done()
				l := make([]float32, 128)
				rt := make([]float32, 128)
				m := make([]float32, 128)
				var step uint64
				for !stopWorkers.Load() {
					step++
					tok := uint64(id+1)*1_000_000 + step
					_ = PullMasterStereoTimedCABIForTest(l, rt, tok)
					_ = PullStreamMonoTimedCABIForTest(1, m, tok)
					o.ReportPlayed(step*64, 0)
					if step%4 == 0 {
						o.SetOutputFormat(48000, 512)
						_ = o.ActivateStreamRing(1)
					}
					if id == 0 && step%8 == 0 {
						o.PublishEmitters([]EmitterState{{Pos: [3]float32{0, 0, -2}, Gain: 1, RefDist: 1, MaxDist: 50, Rolloff: 1, StreamID: 1}})
						o.HandleInterruption(true)
						o.HandleInterruption(false)
					}
				}
			}(w)
		}
		// Fast Stop -> Start while workers hammer C and Go ring entrypoints (Finding 7):
		time.Sleep(2 * time.Millisecond)
		if err := o.Stop(); err != nil {
			t.Fatal(err)
		}
		if err := o.Start(appleTestToneRenderer{masterHz: 440, streamHz: 660, sr: 48000}, output.Config{SampleRate: 48000}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond)
		// Close while workers are still calling ReportPlayed / ActivateStreamRing / SetOutputFormat (Finding 1):
		if err := o.Close(); err != nil {
			t.Fatal(err)
		}
		stopWorkers.Store(true)
		wwg.Wait()
	}
}

func TestAppleRound4StopStartStateGlobalFormatAndStreamSeqlock(t *testing.T) {
	defer ResetPendingOutputFormatForTest()

	drainL := make([]float32, 256)
	drainR := make([]float32, 256)

	// 1. Apple Finding 1: An Output stopped during an interruption must NOT stay permanently
	// paused when the interruption ends while it is unregistered and Start() is called later!
	ResetPendingOutputFormatForTest()
	out1 := New()
	defer out1.Close()
	if err := out1.Start(appleTestToneRenderer{masterHz: 440, streamHz: 660, sr: 48000}, output.Config{
		SampleRate:  48000,
		RenderAhead: 20 * time.Millisecond,
	}); err != nil {
		t.Fatal(err)
	}
	ReportInterruptionCABIForTest(true) // interrupts out1
	if err := out1.Stop(); err != nil {
		t.Fatal(err)
	}
	// Interruption ends while out1 is stopped/unregistered:
	ReportInterruptionCABIForTest(false)
	if err := out1.Start(appleTestToneRenderer{masterHz: 440, streamHz: 660, sr: 48000}, output.Config{
		SampleRate:  48000,
		RenderAhead: 20 * time.Millisecond,
	}); err != nil {
		t.Fatal(err)
	}
	// Drain initial prefill and confirm pump actively refills (NOT stuck paused from stale o.interrupted!):
	for i := 0; i < 16; i++ {
		_ = PullMasterStereoCABIForTest(drainL, drainR)
		time.Sleep(4 * time.Millisecond)
	}
	var postDrainFrames uint32
	for i := 0; i < 8; i++ {
		postDrainFrames += PullMasterStereoCABIForTest(drainL, drainR)
		time.Sleep(4 * time.Millisecond)
	}
	if postDrainFrames == 0 {
		t.Fatal("Apple Finding 1: Output stopped during interruption stayed permanently paused on subsequent Start()!")
	}
	_ = out1.Close()

	// 2. Apple Finding 2 & Finding 3 & Nit 1:
	// - Finding 2: Sample-rate change reported while an already-formatted Output is unregistered is adopted on Start/SetGlobalOutput!
	// - Finding 3: Explicit cfg.SampleRate (e.g. 96000) does NOT override the hardware rate Swift reported!
	// - Nit 1: NaN / Inf / non-positive sample rates are ignored!
	ResetPendingOutputFormatForTest()
	ReportOutputFormatCABIForTest(48000, 512)
	out2 := New()
	defer out2.Close()
	if err := out2.Start(constStreamIDRenderer{}, output.Config{SampleRate: 48000}); err != nil {
		t.Fatal(err)
	}
	if out2.SampleRate() != 48000 {
		t.Fatalf("expected 48000, got %d", out2.SampleRate())
	}
	if err := out2.Stop(); err != nil {
		t.Fatal(err)
	}
	// Route changes to 44.1 kHz while out2 is stopped (out2.formatSet is ALREADY true!):
	ReportOutputFormatCABIForTest(44100, 512)
	// Also pass explicit cfg.SampleRate: 96000 (Finding 3): hardware rate 44100 MUST win!
	if err := out2.Start(constStreamIDRenderer{}, output.Config{SampleRate: 96000}); err != nil {
		t.Fatal(err)
	}
	if out2.SampleRate() != 44100 {
		t.Fatalf("Apple Findings 2 & 3: expected hardware rate 44100 to win on restart, got %d", out2.SampleRate())
	}
	// Nit 1: NaN, +Inf, -Inf, and <= 0 sample rates must be ignored:
	ReportOutputFormatCABIForTest(math.NaN(), 512)
	ReportOutputFormatCABIForTest(math.Inf(1), 512)
	ReportOutputFormatCABIForTest(math.Inf(-1), 512)
	ReportOutputFormatCABIForTest(0, 512)
	ReportOutputFormatCABIForTest(-48000, 512)
	out2.SetOutputFormat(math.NaN(), 512)
	out2.SetOutputFormat(math.Inf(1), 512)
	if out2.SampleRate() != 44100 {
		t.Fatalf("Apple Nit 1: non-finite/non-positive rate corrupted SampleRate() to %d", out2.SampleRate())
	}
	// Also test SetGlobalOutput when out2 already had formatSet=true:
	SetGlobalOutput(nil)
	ReportOutputFormatCABIForTest(96000, 512)
	SetGlobalOutput(out2)
	if out2.SampleRate() != 96000 {
		t.Fatalf("Apple Finding 2 (SetGlobalOutput): expected 96000, got %d", out2.SampleRate())
	}
	_ = out2.Close()
	ResetPendingOutputFormatForTest()

	// 3. Apple Finding 6: Frequent PublishEmitters must NOT bump unchanged stream-slot seqlocks
	// or cause ntaudio_read_stream_mono to return NULL / zeroed buffers!
	out6 := New()
	defer out6.Close()
	if err := out6.Start(constStreamIDRenderer{}, output.Config{
		SampleRate:  48000,
		RenderAhead: 60 * time.Millisecond,
	}); err != nil {
		t.Fatal(err)
	}
	out6.PublishEmitters([]EmitterState{{Pos: [3]float32{0, 0, -2}, Gain: 1, RefDist: 1, MaxDist: 50, Rolloff: 1, StreamID: 1}})
	_ = out6.ActivateStreamRing(1)
	// Drain initial master-alignment prefill silence on the newly attached stream ring
	// until live 0.001 samples arrive:
	mono := make([]float32, 64)
	reachedTone := false
	for warm := 0; warm < 80; warm++ {
		tok := uint64(300000 + warm)
		_ = PullMasterStereoTimedCABIForTest(drainL[:64], drainR[:64], tok)
		got := PullStreamMonoTimedCABIForTest(1, mono, tok)
		if got == 64 && math.Abs(float64(mono[63]-0.001)) < 1e-6 {
			reachedTone = true
			break
		}
		time.Sleep(1500 * time.Microsecond)
	}
	if !reachedTone {
		t.Fatal("stream 1 failed to reach steady 0.001 signal before contention loop")
	}

	var stopPub atomic.Bool
	var pubWG sync.WaitGroup
	for p := 0; p < 2; p++ {
		pubWG.Add(1)
		go func() {
			defer pubWG.Done()
			var step float32
			for !stopPub.Load() {
				step += 0.01
				out6.PublishEmitters([]EmitterState{{
					Pos:      [3]float32{step, 0, -2},
					Gain:     1.0,
					RefDist:  1.0,
					MaxDist:  50.0,
					Rolloff:  1.0,
					StreamID: 1,
				}})
			}
		}()
	}

	for slice := 0; slice < 80; slice++ {
		tok := uint64(310000 + slice)
		_ = PullMasterStereoTimedCABIForTest(drainL[:64], drainR[:64], tok)
		got := PullStreamMonoTimedCABIForTest(1, mono, tok)
		if got != 64 {
			stopPub.Store(true)
			pubWG.Wait()
			t.Fatalf("Apple Finding 6: slice %d dropped emitter buffer under PublishEmitters contention (got=%d, want 64)!", slice, got)
		}
		for i, v := range mono {
			if math.Abs(float64(v-0.001)) > 1e-6 {
				stopPub.Store(true)
				pubWG.Wait()
				t.Fatalf("Apple Finding 6: slice %d sample %d zeroed to %g (want 0.001)!", slice, i, v)
			}
		}
		time.Sleep(1500 * time.Microsecond)
	}
	stopPub.Store(true)
	pubWG.Wait()
}

type sine48kRenderer struct{}

func (sine48kRenderer) SampleRate() int { return 48000 }

func (sine48kRenderer) RenderStream(_ ntaudio.StreamID, _ uint64, mono []float32) {
	clear(mono)
}

func (sine48kRenderer) Render(start uint64, left, right []float32) {
	for i := range left {
		phase := 2.0 * math.Pi * 1000.0 * float64(start+uint64(i)) / 48000.0
		s := float32(0.5 * math.Sin(phase))
		left[i] = s
		right[i] = s
	}
}

type reentrantInterruptionRenderer struct {
	sine48kRenderer
	out          *Output
	resumeCount  atomic.Int32
	beganCount   atomic.Int32
	publishedGen atomic.Uint64
}

func (r *reentrantInterruptionRenderer) OnAudioInterruption(began bool) {
	if began {
		r.beganCount.Add(1)
	} else {
		r.resumeCount.Add(1)
	}
	// Apple Finding 8 regression: calling PublishEmitters (which acquires pkgLifecycleMu)
	// inside OnAudioInterruption triggered from SetGlobalOutput previously self-deadlocked!
	if r.out != nil {
		r.out.PublishEmitters([]EmitterState{{
			Pos:      [3]float32{1, 0, -2},
			Gain:     0.8,
			RefDist:  1,
			MaxDist:  50,
			Rolloff:  1,
			StreamID: 1,
		}})
		_, _, gen := TryCopyEmittersCABIForTest()
		r.publishedGen.Store(gen)
	}
}

func countZeroCrossings(samples []float32) int {
	crossings := 0
	for i := 1; i < len(samples); i++ {
		if (samples[i-1] <= 0 && samples[i] > 0) || (samples[i-1] >= 0 && samples[i] < 0) {
			crossings++
		}
	}
	return crossings
}

func TestAppleRateFlushObserverDeadlockRingOrderAndLatency(t *testing.T) {
	ResetPendingOutputFormatForTest()
	defer ResetPendingOutputFormatForTest()
	defer SetGlobalOutput(nil)

	// 1. Apple Finding 4: SetOutputFormat rate change flushes old-rate samples from rings
	// immediately so the very first buffer pulled at the new rate has zero pitch shift!
	out := New()
	defer out.Close()
	if err := out.Start(sine48kRenderer{}, output.Config{
		SampleRate:  48000,
		RenderAhead: 80 * time.Millisecond,
	}); err != nil {
		t.Fatal(err)
	}
	bufL := make([]float32, 480)
	bufR := make([]float32, 480)
	if got := PullMasterStereoCABIForTest(bufL, bufR); got != 480 {
		t.Fatalf("expected 480 frames at 48 kHz, got %d", got)
	}
	// 1000 Hz over 480 samples at 48 kHz = 10 cycles = ~20 zero crossings:
	zc48 := countZeroCrossings(bufL)
	if zc48 < 18 || zc48 > 22 {
		t.Fatalf("expected ~20 zero crossings for 1 kHz @ 48 kHz in 480 samples, got %d", zc48)
	}

	// Switch hardware rate from 48 kHz -> 24 kHz while ~70 ms of 48 kHz audio is buffered:
	out.SetOutputFormat(24000, 256)
	if got := PullMasterStereoCABIForTest(bufL, bufR); got != 480 {
		t.Fatalf("expected 480 prefilled frames immediately after 24 kHz flush, got %d", got)
	}
	// 1000 Hz over 480 samples at 24 kHz = 20 cycles = ~40 zero crossings (old 48 kHz buffer would be ~20!):
	zc24 := countZeroCrossings(bufL)
	if zc24 < 36 || zc24 > 44 {
		t.Fatalf("Apple Finding 4: expected ~40 zero crossings for 1 kHz @ 24 kHz on first post-switch buffer (no pitch blip), got %d", zc24)
	}
	_ = out.Stop()

	// 2. Apple Findings 7 & 8: SetGlobalOutput resets rings BEFORE publishing C pointers
	// and invokes InterruptionObserver OUTSIDE pkgLifecycleMu (no self-deadlock under -race):
	outRe := New()
	defer outRe.Close()
	rr := &reentrantInterruptionRenderer{out: outRe}
	if err := outRe.Start(rr, output.Config{
		SampleRate:  48000,
		RenderAhead: 40 * time.Millisecond,
	}); err != nil {
		t.Fatal(err)
	}
	ReportInterruptionCABIForTest(true)
	if rr.beganCount.Load() != 1 {
		t.Fatalf("expected beganCount=1, got %d", rr.beganCount.Load())
	}
	// Unregister outRe while interrupted, end global interruption, and spin a C reader
	// while re-registering outRe via SetGlobalOutput:
	SetGlobalOutput(nil)
	ReportInterruptionCABIForTest(false)

	var stopRead atomic.Bool
	var readWG sync.WaitGroup
	readWG.Add(1)
	go func() {
		defer readWG.Done()
		l := make([]float32, 128)
		r := make([]float32, 128)
		for !stopRead.Load() {
			_ = PullMasterStereoCABIForTest(l, r)
		}
	}()

	doneCh := make(chan struct{})
	go func() {
		SetGlobalOutput(outRe)
		close(doneCh)
	}()
	select {
	case <-doneCh:
	case <-time.After(2 * time.Second):
		stopRead.Store(true)
		t.Fatal("Apple Finding 8: SetGlobalOutput deadlocked when InterruptionObserver called PublishEmitters!")
	}
	stopRead.Store(true)
	readWG.Wait()
	if rr.resumeCount.Load() != 1 || rr.publishedGen.Load() == 0 {
		t.Fatalf("expected observer resumeCount=1 and non-zero published emitter gen, got resume=%d gen=%d",
			rr.resumeCount.Load(), rr.publishedGen.Load())
	}

	// 3. Apple Finding 6: ReportOutputLatencyCABIForTest sets hardware output latency on Clock:
	ReportOutputLatencyCABIForTest(15 * time.Millisecond) // 720 frames @ 48 kHz
	outRe.ReportPlayed(0, 0)
	if gotLat := outRe.Clock().Snapshot().OutputLatencyFrames; gotLat != 720 {
		t.Fatalf("Apple Finding 6: expected OutputLatencyFrames=720 from hardware latency report, got %d", gotLat)
	}
	outRe.SetOutputLatency(25 * time.Millisecond) // explicit override = 1200 frames @ 48 kHz
	outRe.ReportPlayed(0, 0)
	if gotLat := outRe.Clock().Snapshot().OutputLatencyFrames; gotLat != 1200 {
		t.Fatalf("expected explicit SetOutputLatency=1200 frames to take precedence, got %d", gotLat)
	}
}

func TestAppleClosedSetGlobalSpuriousInterruptionAndMonotonicTelemetry(t *testing.T) {
	ResetPendingOutputFormatForTest()
	defer ResetPendingOutputFormatForTest()
	defer SetGlobalOutput(nil)

	// 1. Apple Finding 3: SetGlobalOutput(closedOut) must NOT unregister the active playing Output!
	liveOut := New()
	defer liveOut.Close()
	rr := &reentrantInterruptionRenderer{out: liveOut}
	if err := liveOut.Start(rr, output.Config{
		SampleRate:  48000,
		RenderAhead: 60 * time.Millisecond,
	}); err != nil {
		t.Fatal(err)
	}

	closedOut := New()
	_ = closedOut.Close()
	SetGlobalOutput(closedOut)
	if GetGlobalOutput() != liveOut {
		t.Fatalf("Apple Finding 3: SetGlobalOutput(closedOut) unregistered active liveOut (got %v)!", GetGlobalOutput())
	}
	bufL := make([]float32, 256)
	bufR := make([]float32, 256)
	if got := PullMasterStereoCABIForTest(bufL, bufR); got != 256 {
		t.Fatalf("Apple Finding 3: active C master ring stopped delivering frames after SetGlobalOutput(closedOut) (got %d)!", got)
	}

	// 2. Apple Finding 5: HandleInterruption(false) / ntaudio_interruption(0) when NOT interrupted
	// must NOT fire OnAudioInterruption(false), and duplicate began must not double-fire!
	liveOut.HandleInterruption(false)
	ReportInterruptionCABIForTest(false)
	if rr.resumeCount.Load() != 0 {
		t.Fatalf("Apple Finding 5: spurious interruption-ended callback fired (%d) when not interrupted!", rr.resumeCount.Load())
	}
	ReportInterruptionCABIForTest(true)
	ReportInterruptionCABIForTest(true)
	if rr.beganCount.Load() != 1 {
		t.Fatalf("expected single OnAudioInterruption(true) callback, got %d", rr.beganCount.Load())
	}
	ReportInterruptionCABIForTest(false)
	ReportInterruptionCABIForTest(false)
	if rr.resumeCount.Load() != 1 {
		t.Fatalf("expected single OnAudioInterruption(false) callback after active interruption, got %d", rr.resumeCount.Load())
	}

	// 3. Apple Finding 4: Out-of-order ReportPlayed host timestamps are discarded cleanly:
	liveOut.SetOutputLatency(0)
	baseMach := liveOut.epochMach + 100_000_000
	laterMach := baseMach + 50_000_000
	// Drain 1024 frames so writePos >= 1024:
	for i := 0; i < 4; i++ {
		_ = PullMasterStereoCABIForTest(bufL, bufR)
	}
	liveOut.ReportPlayed(1024, laterMach)
	snapAfterNewer := liveOut.Clock().Snapshot()
	// Deliver an older snapshot out of order:
	liveOut.ReportPlayed(512, baseMach)
	snapAfterOlder := liveOut.Clock().Snapshot()
	if snapAfterOlder.PlayedFrames < snapAfterNewer.PlayedFrames {
		t.Fatalf("Apple Finding 4: out-of-order ReportPlayed regressed PlayedFrames from %d to %d",
			snapAfterNewer.PlayedFrames, snapAfterOlder.PlayedFrames)
	}
}

func TestAppleStartDuringInterruptionSuppressesUnpairedEndedCallback(t *testing.T) {
	ResetPendingOutputFormatForTest()
	defer ResetPendingOutputFormatForTest()
	defer SetGlobalOutput(nil)

	// Begin a global interruption BEFORE starting Output:
	ReportInterruptionCABIForTest(true)

	out := New()
	defer out.Close()
	rr := &reentrantInterruptionRenderer{out: out}
	if err := out.Start(rr, output.Config{
		SampleRate:  48000,
		RenderAhead: 60 * time.Millisecond,
	}); err != nil {
		t.Fatal(err)
	}
	if rr.beganCount.Load() != 0 || rr.resumeCount.Load() != 0 {
		t.Fatalf("expected 0 callbacks on Start during interruption, got began=%d resume=%d",
			rr.beganCount.Load(), rr.resumeCount.Load())
	}

	// End interruption: pump must unpause and deliver frames, WITHOUT firing an unpaired
	// OnAudioInterruption(false) on a renderer that never received OnAudioInterruption(true)!
	ReportInterruptionCABIForTest(false)
	if rr.resumeCount.Load() != 0 {
		t.Fatalf("Apple Nit 2: Output started during interruption fired unpaired OnAudioInterruption(false) (%d)!",
			rr.resumeCount.Load())
	}
	bufL := make([]float32, 256)
	bufR := make([]float32, 256)
	if got := PullMasterStereoCABIForTest(bufL, bufR); got != 256 {
		t.Fatalf("expected unpaused Output to deliver 256 frames after interruption ended, got %d", got)
	}

	// A subsequent full interruption cycle while running MUST deliver both began and ended:
	ReportInterruptionCABIForTest(true)
	ReportInterruptionCABIForTest(false)
	if rr.beganCount.Load() != 1 || rr.resumeCount.Load() != 1 {
		t.Fatalf("expected paired began=1 resume=1 on full interruption cycle, got began=%d resume=%d",
			rr.beganCount.Load(), rr.resumeCount.Load())
	}
}

type callbackInRenderRenderer struct {
	out            *Output
	renderedFrames atomic.Uint64
}

func (r *callbackInRenderRenderer) ResetSession() {
	if r.out != nil {
		_ = r.out.SampleRate()
		r.out.PublishEmitters([]EmitterState{{StreamID: 1, Gain: 1.0}})
	}
}

func (r *callbackInRenderRenderer) Render(_ uint64, left, right []float32) {
	n := min(len(left), len(right))
	r.renderedFrames.Add(uint64(n))
	for i := 0; i < n; i++ {
		left[i] = 0.25
		right[i] = 0.25
	}
	if r.out != nil {
		_ = r.out.SampleRate()
		_ = r.out.Clock().Snapshot()
	}
}

func (r *callbackInRenderRenderer) RenderStream(_ ntaudio.StreamID, _ uint64, mono []float32) {
	clear(mono)
}

func TestAppleInterruptionFormatLatencyOrderAndRendererCallbacksNoDeadlock(t *testing.T) {
	ResetPendingOutputFormatForTest()
	defer ResetPendingOutputFormatForTest()
	defer SetGlobalOutput(nil)

	out := New()
	defer out.Close()
	cr := &callbackInRenderRenderer{out: out}

	// 1. Pre-existing #3: Renderer calling back into Output during Start (ResetSession + prefill Render),
	// SetOutputFormat prefill, HandleInterruption(false) prefill, and Stop must NEVER deadlock!
	if err := out.Start(cr, output.Config{
		SampleRate:  48000,
		RenderAhead: 40 * time.Millisecond,
	}); err != nil {
		t.Fatal(err)
	}

	// 2. Apple Important #1 & #2: When an interruption occurs and hardware latency + sample rate
	// are reported BEFORE interruption ends, ZERO wasted render frames occur during SetOutputFormat
	// while paused, and post-interruption resume prefills once at the new rate and new latency!
	ReportInterruptionCABIForTest(true)
	renderedAtPause := cr.renderedFrames.Load()

	ReportOutputLatencyCABIForTest(150 * time.Millisecond) // 6,615 device frames -> 7,200 engine frames @ 48 kHz
	ReportOutputFormatCABIForTest(44100, 1024)
	if gotAfterRate := cr.renderedFrames.Load(); gotAfterRate != renderedAtPause {
		t.Fatalf("Apple Finding 2: SetOutputFormat while interrupted rendered %d wasted frames!", gotAfterRate-renderedAtPause)
	}

	ReportInterruptionCABIForTest(false)
	renderedAfterResume := cr.renderedFrames.Load()
	if renderedAfterResume <= renderedAtPause {
		t.Fatalf("expected single prefill after interruption ended, rendered=%d (was %d)", renderedAfterResume, renderedAtPause)
	}
	if gotLat := out.Clock().Snapshot().OutputLatencyFrames; gotLat != 7200 {
		t.Fatalf("Apple Finding 1: expected post-interruption OutputLatencyFrames=7200 (150ms @ 48kHz engine domain), got %d", gotLat)
	}

	if err := out.Stop(); err != nil {
		t.Fatal(err)
	}
}

type prefillGateToken struct {
	minCursor uint64
	entered   chan struct{}
	release   chan struct{}
}

type gatedPrefillRenderer struct {
	resetCount       atomic.Int32
	renderBeforeInit atomic.Bool
	lastCursor       atomic.Uint64
	gates            chan prefillGateToken
}

func (r *gatedPrefillRenderer) ResetSession() {
	r.resetCount.Add(1)
}

func (r *gatedPrefillRenderer) Render(start uint64, left, right []float32) {
	if r.resetCount.Load() == 0 {
		r.renderBeforeInit.Store(true)
	}
	r.lastCursor.Store(start)
	select {
	case tok := <-r.gates:
		if start >= tok.minCursor {
			close(tok.entered)
			<-tok.release
		} else {
			r.gates <- tok
		}
	default:
	}
	n := min(len(left), len(right))
	for i := 0; i < n; i++ {
		left[i] = 0.2
		right[i] = 0.2
	}
}

func (r *gatedPrefillRenderer) RenderStream(_ ntaudio.StreamID, _ uint64, mono []float32) {
	for i := range mono {
		mono[i] = 0.15
	}
}

func TestApplePrefillCloseConcurrentRebuildsStreamAlignAndResize(t *testing.T) {
	ResetPendingOutputFormatForTest()
	defer ResetPendingOutputFormatForTest()
	defer SetGlobalOutput(nil)

	// 1. Apple Important #1: Close() during an in-flight unlocked FinishPrefill must wait
	// for FinishPrefill to complete BEFORE freeing C ring memory (zero UAF / crash).
	outCloseRace := New()
	gr := &gatedPrefillRenderer{gates: make(chan prefillGateToken, 4)}
	if err := outCloseRace.Start(gr, output.Config{
		SampleRate:  48000,
		RenderAhead: 20 * time.Millisecond,
	}); err != nil {
		t.Fatal(err)
	}
	tok1 := prefillGateToken{entered: make(chan struct{}), release: make(chan struct{})}
	gr.gates <- tok1

	prefillDone := make(chan struct{})
	go func() {
		defer close(prefillDone)
		outCloseRace.SetOutputFormat(44100, 512)
	}()
	<-tok1.entered

	closeDone := make(chan struct{})
	go func() {
		defer close(closeDone)
		_ = outCloseRace.Close()
	}()
	select {
	case <-closeDone:
		t.Fatal("Apple Finding 1: Close() returned and freed C rings while FinishPrefill was still in flight!")
	case <-time.After(15 * time.Millisecond):
	}
	close(tok1.release)
	<-prefillDone
	<-closeDone

	// 2. Apple Important #2:
	// (a) ResetSession always runs strictly before Render even when SetOutputFormat races Start();
	// (b) Concurrent rebuilds keep C rings unpublished until ALL overlapping rebuilds complete.
	outRebuild := New()
	defer outRebuild.Close()
	gr2 := &gatedPrefillRenderer{gates: make(chan prefillGateToken, 4)}
	var startRaceWG sync.WaitGroup
	startRaceWG.Add(1)
	go func() {
		defer startRaceWG.Done()
		for i := 0; i < 40; i++ {
			outRebuild.SetOutputFormat(48000, 512)
		}
	}()
	if err := outRebuild.Start(gr2, output.Config{
		SampleRate:  48000,
		RenderAhead: 20 * time.Millisecond,
	}); err != nil {
		t.Fatal(err)
	}
	startRaceWG.Wait()
	if gr2.renderBeforeInit.Load() {
		t.Fatal("Apple Finding 2: Render was invoked before ResetSession completed!")
	}

	// Arm two gate tokens: rebuild #1 (44100) enters tokRB1 while rebuild #2 (48000)
	// increments activeRebuilds and waits; releasing tokRB1 finishes rebuild #1 while
	// rebuild #2 enters tokRB2 — C rings MUST stay NULL until tokRB2 is released!
	// Stop background 2ms ticker interference by using minCursor above rb1's prefill range:
	curBeforeRB1 := gr2.lastCursor.Load()
	tokRB1 := prefillGateToken{minCursor: curBeforeRB1, entered: make(chan struct{}), release: make(chan struct{})}
	// rb1 renders ~20ms (~1024 engine frames); set tokRB2.minCursor past rb1's prefill window:
	tokRB2 := prefillGateToken{minCursor: curBeforeRB1 + 1536, entered: make(chan struct{}), release: make(chan struct{})}
	gr2.gates <- tokRB1
	rb1Done := make(chan struct{})
	go func() {
		defer close(rb1Done)
		outRebuild.SetOutputFormat(44100, 512)
	}()
	<-tokRB1.entered

	rb2Done := make(chan struct{})
	go func() {
		defer close(rb2Done)
		outRebuild.SetOutputFormat(48000, 512)
	}()
	// Give rebuild #2 time to increment activeRebuilds and block on stepMu:
	time.Sleep(10 * time.Millisecond)
	gr2.gates <- tokRB2
	close(tokRB1.release)
	<-tokRB2.entered
	<-rb1Done

	// Rebuild #1 has finished, while rebuild #2 is still inside FinishPrefill:
	// C master ring MUST remain unpublished (got == 0)!
	probeL := make([]float32, 128)
	probeR := make([]float32, 128)
	if got := PullMasterStereoCABIForTest(probeL, probeR); got != 0 {
		close(tokRB2.release)
		t.Fatalf("Apple Finding 2: C master ring was published (%d frames) while overlapping rebuild #2 was still resetting/prefilling!", got)
	}
	close(tokRB2.release)
	<-rb2Done
	if got := PullMasterStereoCABIForTest(probeL, probeR); got != 128 {
		t.Fatalf("expected 128 frames published after both overlapping rebuilds completed, got %d", got)
	}

	// 3. Apple Important #3: ActivateStreamRing unpublishes and drains C readers before Reset()
	// so concurrent audio-thread reads never leave read_pos > write_pos (silent emitter).
	outRebuild.PublishEmitters([]EmitterState{{StreamID: 1, Gain: 1.0}})
	var stopPull atomic.Bool
	var pullWG sync.WaitGroup
	pullWG.Add(1)
	go func() {
		defer pullWG.Done()
		mono := make([]float32, 128)
		var pTok uint64 = 400000
		for !stopPull.Load() {
			pTok++
			_ = PullStreamMonoTimedCABIForTest(1, mono, pTok)
		}
	}()
	for iter := 0; iter < 15; iter++ {
		// Drain master ahead so stream 1 stalls/diverges and triggers resetRing inside AlignStreamForAttach:
		for k := 0; k < 16; k++ {
			_ = PullMasterStereoCABIForTest(probeL, probeR)
		}
		time.Sleep(3 * time.Millisecond)
		if sr := outRebuild.ActivateStreamRing(1); sr == nil {
			stopPull.Store(true)
			pullWG.Wait()
			t.Fatal("expected non-nil stream ring from ActivateStreamRing")
		}
	}
	stopPull.Store(true)
	pullWG.Wait()
	// Advance master by two blocks so Pump renders fresh lockstep audio into both master and stream 1;
	// if Reset() ever raced an in-flight C reader (leaving ReadPos > WritePos), stream 1 would remain
	// stuck silent at 0 until WritePos caught up across tens of thousands of frames:
	_ = PullMasterStereoTimedCABIForTest(probeL, probeR, 450001)
	_ = PullMasterStereoTimedCABIForTest(probeL, probeR, 450002)
	time.Sleep(8 * time.Millisecond)
	monoCheck := make([]float32, 128)
	if got := PullStreamMonoTimedCABIForTest(1, monoCheck, 450003); got != 128 {
		t.Fatalf("Apple Finding 3: stream 1 silent/underrun after concurrent ActivateStreamRing (got=%d, want 128)!", got)
	}

	// 4. Apple Pre-existing #1: Stream rings grow when a subsequent Start requires a larger masterRing:
	smallCap := outRebuild.EnsureStreamRing(1).Cap()
	if err := outRebuild.Stop(); err != nil {
		t.Fatal(err)
	}
	if err := outRebuild.Start(gr2, output.Config{
		SampleRate:     48000,
		RenderAhead:    100 * time.Millisecond,
		MaxRenderAhead: 500 * time.Millisecond, // rawCap = 4 * 500ms @ 96kHz = 192,000 => 262,144
	}); err != nil {
		t.Fatal(err)
	}
	masterCap := outRebuild.MasterRingForTest().Cap()
	grownStreamCap := outRebuild.EnsureStreamRing(1).Cap()
	if grownStreamCap < masterCap || grownStreamCap <= smallCap {
		t.Fatalf("Apple Pre-existing 1: stream ring capacity stayed %d (was %d), want >= masterCap %d!",
			grownStreamCap, smallCap, masterCap)
	}
}

type sampleRateCallbackRenderer struct {
	out        *Output
	renders    atomic.Int64
	resetEnter chan struct{}
	resetGate  chan struct{}
	inReset    atomic.Bool
	badPrefill atomic.Bool
}

func (r *sampleRateCallbackRenderer) ResetSession() {
	r.inReset.Store(true)
	if r.resetEnter != nil {
		select {
		case r.resetEnter <- struct{}{}:
		default:
		}
	}
	if r.resetGate != nil {
		<-r.resetGate
	}
	r.inReset.Store(false)
}

func (r *sampleRateCallbackRenderer) Render(_ uint64, left, right []float32) {
	if r.inReset.Load() {
		r.badPrefill.Store(true)
	}
	if r.out != nil {
		_ = r.out.SampleRate()
	}
	r.renders.Add(1)
	for i := range left {
		left[i] = 0.125
		right[i] = -0.125
	}
}

func (r *sampleRateCallbackRenderer) RenderStream(_ ntaudio.StreamID, _ uint64, mono []float32) {
	if r.out != nil {
		_ = r.out.SampleRate()
	}
	for i := range mono {
		mono[i] = 0.25
	}
}

func TestAppleLockHierarchyStopOverlapSupersededStartAndGlobalOutputIdempotent(t *testing.T) {
	ResetPendingOutputFormatForTest()
	defer ResetPendingOutputFormatForTest()
	defer SetGlobalOutput(nil)

	// 1. Apple Nit #1: PCM write with no registered Output returns 0 (transient backpressure)
	// for valid args, and < 0 for caller violations:
	SetGlobalOutput(nil)
	validPCM := []float32{0.1, -0.1, 0.2, -0.2}
	if rc := PCMWriteCABIForTest(1, validPCM, 2, 2, 1, 0, 1); rc != 0 {
		t.Fatalf("Apple Nit 1: expected 0 when no Output is registered, got %d", rc)
	}
	if rc := PCMWriteCABIForTest(1, validPCM, 2, 2, 1, -1, 1); rc >= 0 {
		t.Fatalf("Apple Nit 1: expected < 0 on negative PTS, got %d", rc)
	}
	if rc := PCMWriteCABIForTest(1, nil, 2, 2, 1, 0, 1); rc >= 0 {
		t.Fatalf("Apple Nit 1: expected < 0 on nil buffer with frames > 0, got %d", rc)
	}

	// 2. Apple Important #1: Renderer calling out.SampleRate() inside Render/RenderStream
	// must NEVER deadlock against concurrent emitter churn or HandleInterruption(true/false):
	outDeadlock := New()
	defer outDeadlock.Close()
	cbR := &sampleRateCallbackRenderer{out: outDeadlock}
	if err := outDeadlock.Start(cbR, output.Config{
		SampleRate:        48000,
		RenderAhead:       20 * time.Millisecond,
		SystemSpatialized: true,
	}); err != nil {
		t.Fatal(err)
	}

	var stopChurn atomic.Bool
	var churnWG sync.WaitGroup
	churnWG.Add(3)
	go func() {
		defer churnWG.Done()
		bufL := make([]float32, 256)
		bufR := make([]float32, 256)
		mono := make([]float32, 256)
		var played uint64
		var cTok uint64 = 500000
		for !stopChurn.Load() {
			cTok++
			n := PullMasterStereoTimedCABIForTest(bufL, bufR, cTok)
			_ = PullStreamMonoTimedCABIForTest(1, mono, cTok)
			if n > 0 {
				played += uint64(n)
				outDeadlock.ReportPlayed(played, 0)
			}
			time.Sleep(500 * time.Microsecond)
		}
	}()
	go func() {
		defer churnWG.Done()
		for i := 0; i < 40 && !stopChurn.Load(); i++ {
			outDeadlock.PublishEmitters([]EmitterState{{StreamID: 1, Gain: 1.0}, {StreamID: 2, Gain: 0.8}})
			outDeadlock.ReleaseStreamRing(2)
			_ = outDeadlock.EnsureStreamRing(3)
			outDeadlock.PublishEmitters([]EmitterState{{StreamID: 1, Gain: 1.0}})
		}
	}()
	go func() {
		defer churnWG.Done()
		for i := 0; i < 25 && !stopChurn.Load(); i++ {
			outDeadlock.HandleInterruption(true)
			outDeadlock.HandleInterruption(false)
		}
	}()

	doneCh := make(chan struct{})
	go func() {
		// Wait for the finiteemitter/interruption loops to complete without hanging:
		time.Sleep(5 * time.Millisecond)
		for cbR.renders.Load() < 20 {
			time.Sleep(time.Millisecond)
		}
		stopChurn.Store(true)
		churnWG.Wait()
		close(doneCh)
	}()
	select {
	case <-doneCh:
	case <-time.After(5 * time.Second):
		t.Fatal("Apple Finding 1: deadlock between o.mu and pump stepMu!")
	}

	// 3. Apple Nit #3: SetGlobalOutput on the already-registered Output causes zero dropout:
	var zeroReads atomic.Int32
	var stopRead atomic.Bool
	var readWG sync.WaitGroup
	readWG.Add(1)
	go func() {
		defer readWG.Done()
		bufL := make([]float32, 64)
		bufR := make([]float32, 64)
		var played uint64
		for !stopRead.Load() {
			got := PullMasterStereoCABIForTest(bufL, bufR)
			if got == 0 {
				zeroReads.Add(1)
			} else {
				played += uint64(got)
				outDeadlock.ReportPlayed(played, 0)
			}
			time.Sleep(300 * time.Microsecond)
		}
	}()
	for i := 0; i < 40; i++ {
		SetGlobalOutput(outDeadlock)
	}
	stopRead.Store(true)
	readWG.Wait()
	if z := zeroReads.Load(); z != 0 {
		t.Fatalf("Apple Nit 3: SetGlobalOutput on already-registered Output caused %d zero-frame dropouts!", z)
	}
	_ = outDeadlock.Stop()

	// 4. Apple Important #2: Start() overlapping Stop() never panics with reused WaitGroup
	// and never leaves the new session's clock stuck (Running == false):
	outOverlap := New()
	defer outOverlap.Close()
	rFast := &sampleRateCallbackRenderer{out: outOverlap}
	for round := 0; round < 60; round++ {
		if err := outOverlap.Start(rFast, output.Config{SampleRate: 48000, RenderAhead: 15 * time.Millisecond}); err != nil {
			t.Fatalf("round %d initial Start: %v", round, err)
		}
		var wg sync.WaitGroup
		var startErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			_ = outOverlap.Stop()
		}()
		go func() {
			defer wg.Done()
			for attempt := 0; attempt < 20; attempt++ {
				err := outOverlap.Start(rFast, output.Config{SampleRate: 48000, RenderAhead: 15 * time.Millisecond})
				if err == nil {
					startErr = nil
					return
				}
				startErr = err
				time.Sleep(100 * time.Microsecond)
			}
		}()
		wg.Wait()
		if startErr == nil {
			bufL := make([]float32, 256)
			bufR := make([]float32, 256)
			got := PullMasterStereoCABIForTest(bufL, bufR)
			if got == 0 {
				t.Fatalf("round %d: expected prefilled master frames after overlapping Start()", round)
			}
			outOverlap.ReportPlayed(uint64(got), 0)
			snap1 := outOverlap.Clock().Snapshot()
			time.Sleep(4 * time.Millisecond)
			snap2 := outOverlap.Clock().Snapshot()
			if snap2.NowFrames <= snap1.PlayedFrames {
				t.Fatalf("Apple Finding 2 (round %d): new session's Clock left stuck after overlapping Stop()/Start() (now=%d played=%d)!",
					round, snap2.NowFrames, snap1.PlayedFrames)
			}
			_ = outOverlap.Stop()
		}
	}

	// 5. Apple Important #4 + Round 5 Important #1: Stop() waits for an in-flight Start()'s
	// ResetSession/SetExternalSpatial hooks before allowing a new Start() on the Output, and
	// the superseded Start() never clears the newer Start()'s starting flag:
	outSuper := New()
	defer outSuper.Close()
	rOld := &sampleRateCallbackRenderer{
		out:        outSuper,
		resetEnter: make(chan struct{}, 1),
		resetGate:  make(chan struct{}),
	}
	rNew := &sampleRateCallbackRenderer{
		out:        outSuper,
		resetEnter: make(chan struct{}, 1),
		resetGate:  make(chan struct{}),
	}
	doneOld := make(chan error, 1)
	go func() {
		doneOld <- outSuper.Start(rOld, output.Config{SampleRate: 48000, RenderAhead: 20 * time.Millisecond})
	}()
	<-rOld.resetEnter

	// Stop supersedes rOld while rOld is still inside ResetSession; Stop must wait until
	// rOld's ResetSession returns before completing or allowing rNew to enter ResetSession:
	stopDone := make(chan error, 1)
	go func() {
		stopDone <- outSuper.Stop()
	}()
	doneNew := make(chan error, 1)
	go func() {
		// Wait briefly so Stop() has marked o.stopping before Start(rNew) enters:
		time.Sleep(5 * time.Millisecond)
		doneNew <- outSuper.Start(rNew, output.Config{SampleRate: 48000, RenderAhead: 20 * time.Millisecond})
	}()
	select {
	case <-rNew.resetEnter:
		t.Fatal("rNew entered ResetSession while superseded rOld was still inside ResetSession!")
	case err := <-stopDone:
		t.Fatalf("Stop() returned (%v) while rOld was still inside ResetSession!", err)
	case <-time.After(15 * time.Millisecond):
	}

	// Release superseded rOld so Stop() completes and rNew enters ResetSession:
	close(rOld.resetGate)
	if err := <-stopDone; err != nil {
		t.Fatal(err)
	}
	if err := <-doneOld; err != nil {
		t.Fatalf("superseded Start returned unexpected error: %v", err)
	}
	<-rNew.resetEnter

	// Trigger a rate change while rNew is still inside ResetSession: rNew.Render must NOT run!
	outSuper.SetOutputFormat(44100, 512)
	if rNew.badPrefill.Load() {
		close(rNew.resetGate)
		<-doneNew
		t.Fatal("Apple Finding 4: superseded Start cleared newer Start's starting flag, allowing Render during ResetSession!")
	}
	close(rNew.resetGate)
	if err := <-doneNew; err != nil {
		t.Fatalf("newer Start failed: %v", err)
	}
	if rNew.badPrefill.Load() {
		t.Fatal("Apple Finding 4: Render ran concurrently with ResetSession!")
	}
}

type round5HookRenderer struct {
	mu               sync.Mutex
	out              *Output
	extSpatialEnter  chan struct{}
	extSpatialGate   chan struct{}
	extSpatialMode   atomic.Int32 // 1 = true, 0 = false
	resetCalls       atomic.Int32
	renderCalls      atomic.Int64
	interruptionLogs []bool
	intMu            sync.Mutex
	fillValue        atomic.Uint32
}

func (r *round5HookRenderer) SampleRate() int {
	// Pre-existing #2: Hold renderer's own mutex while SampleRate() runs during Start():
	r.mu.Lock()
	defer r.mu.Unlock()
	return 48000
}

func (r *round5HookRenderer) SetExternalSpatial(enabled bool) {
	if r.extSpatialEnter != nil {
		select {
		case r.extSpatialEnter <- struct{}{}:
		default:
		}
	}
	if r.extSpatialGate != nil {
		<-r.extSpatialGate
	}
	if enabled {
		r.extSpatialMode.Store(1)
	} else {
		r.extSpatialMode.Store(0)
	}
}

func (r *round5HookRenderer) ResetSession() {
	r.resetCalls.Add(1)
}

func (r *round5HookRenderer) OnAudioInterruption(began bool) {
	r.intMu.Lock()
	r.interruptionLogs = append(r.interruptionLogs, began)
	r.intMu.Unlock()
}

func (r *round5HookRenderer) Render(_ uint64, left, right []float32) {
	r.renderCalls.Add(1)
	v := math.Float32frombits(r.fillValue.Load())
	for i := range left {
		left[i] = v
		right[i] = v
	}
}

func (r *round5HookRenderer) RenderStream(_ ntaudio.StreamID, _ uint64, mono []float32) {
	clear(mono)
}

func TestAppleSupersededStartHooksPhase2InterruptionAndRingEpochTelemetry(t *testing.T) {
	SetGlobalOutput(nil)
	DirectCInterruptionForTest(false)
	DirectCSetOutputFormatForTest(48000, 512)
	defer func() {
		DirectCInterruptionForTest(false)
		SetGlobalOutput(nil)
	}()

	// 1. Apple Important #1: When Stop() arrives while Start() is inside SetExternalSpatial(true),
	// the superseded Start() skips ResetSession(), and a subsequent stereo Start() on the SAME
	// renderer waits until SetExternalSpatial(true) finishes so stereo mode (false) always wins:
	out1 := New()
	defer out1.Close()
	sharedR := &round5HookRenderer{
		out:             out1,
		extSpatialEnter: make(chan struct{}, 1),
		extSpatialGate:  make(chan struct{}),
	}
	sharedR.fillValue.Store(math.Float32bits(0.25))

	errCh1 := make(chan error, 1)
	go func() {
		errCh1 <- out1.Start(sharedR, output.Config{
			SampleRate:        48000,
			RenderAhead:       20 * time.Millisecond,
			SystemSpatialized: true,
		})
	}()
	<-sharedR.extSpatialEnter

	stopCh := make(chan error, 1)
	go func() {
		stopCh <- out1.Stop()
	}()
	time.Sleep(3 * time.Millisecond)
	close(sharedR.extSpatialGate)
	if err := <-stopCh; err != nil {
		t.Fatal(err)
	}
	if err := <-errCh1; err != nil {
		t.Fatalf("superseded Start returned unexpected error: %v", err)
	}
	if got := sharedR.resetCalls.Load(); got != 0 {
		t.Fatalf("Apple Important #1: superseded Start still ran ResetSession() (%d calls, want 0)!", got)
	}

	// Now start a stereo session on the SAME renderer: SetExternalSpatial(false) must stick!
	sharedR.extSpatialEnter = nil
	sharedR.extSpatialGate = nil
	if err := out1.Start(sharedR, output.Config{
		SampleRate:        48000,
		RenderAhead:       20 * time.Millisecond,
		SystemSpatialized: false,
	}); err != nil {
		t.Fatal(err)
	}
	if sharedR.extSpatialMode.Load() != 0 {
		t.Fatal("Apple Important #1: stereo session left in external-spatial mode!")
	}
	_ = out1.Stop()

	// 2. Apple Pre-existing #2: A renderer holding its own mutex across Output.SampleRate()
	// never deadlocks against a concurrent Start(r, cfg) calling r.SampleRate():
	outMu := New()
	defer outMu.Close()
	rLock := &round5HookRenderer{out: outMu}
	var lockWG sync.WaitGroup
	lockWG.Add(2)
	go func() {
		defer lockWG.Done()
		for i := 0; i < 40; i++ {
			rLock.mu.Lock()
			_ = outMu.SampleRate()
			rLock.mu.Unlock()
		}
	}()
	go func() {
		defer lockWG.Done()
		for i := 0; i < 15; i++ {
			_ = outMu.Start(rLock, output.Config{SampleRate: 48000, RenderAhead: 15 * time.Millisecond})
			_ = outMu.Stop()
		}
	}()
	lockWG.Wait()

	// 3. Apple Important #2: HandleInterruption(true) racing Start()'s post-ResetSession phase
	// never gets overwritten by a stale SetPaused(false):
	for round := 0; round < 25; round++ {
		DirectCInterruptionForTest(false)
		outInt := New()
		gateR := &sampleRateCallbackRenderer{
			out:        outInt,
			resetEnter: make(chan struct{}, 1),
			resetGate:  make(chan struct{}),
		}
		stDone := make(chan error, 1)
		go func() {
			stDone <- outInt.Start(gateR, output.Config{SampleRate: 48000, RenderAhead: 15 * time.Millisecond})
		}()
		<-gateR.resetEnter
		go func() {
			outInt.HandleInterruption(true)
		}()
		close(gateR.resetGate)
		if err := <-stDone; err != nil {
			outInt.Close()
			t.Fatal(err)
		}
		outInt.HandleInterruption(true)
		// Drain the ring completely; because the pump MUST be paused while interrupted,
		// background polling must NOT refill the ring after we drain it!
		_, _, _, _ = ReadMasterPlanarForTest(4096)
		_, _, _, _ = ReadMasterPlanarForTest(4096)
		time.Sleep(8 * time.Millisecond)
		lPost, _, _, _ := ReadMasterPlanarForTest(256)
		for idx, s := range lPost {
			if s != 0 {
				outInt.Close()
				t.Fatalf("Apple Important #2 (round %d, sample %d): pump kept running while Output was interrupted (got %f)!", round, idx, s)
			}
		}
		_ = outInt.Close()
	}
	DirectCInterruptionForTest(false)

	// 4. Apple Pre-existing #1 & #4: Re-registering a running Output via SetGlobalOutput(out)
	// flushes stale prefill audio AND delivers OnAudioInterruption when global interruption began:
	outRe := New()
	defer outRe.Close()
	reR := &round5HookRenderer{out: outRe}
	reR.fillValue.Store(math.Float32bits(0.125))
	if err := outRe.Start(reR, output.Config{SampleRate: 48000, RenderAhead: 25 * time.Millisecond}); err != nil {
		t.Fatal(err)
	}
	// Detach global output while outRe stays running, then change renderer sample value to 0.75:
	SetGlobalOutput(nil)
	reR.fillValue.Store(math.Float32bits(0.75))
	SetGlobalOutput(outRe)
	lFresh, _, posBefore, oldEpoch := ReadMasterPlanarForTest(128)
	if len(lFresh) != 128 || math.Abs(float64(lFresh[0]-0.75)) > 1e-4 {
		t.Fatalf("Apple Pre-existing #4: re-registered Output played stale audio (%v, want 0.75)!", lFresh[0])
	}

	// Pre-existing #3: Capture oldEpoch before a rate-change ring reset, then report a huge
	// pre-reset sample_pos with oldEpoch; Clock.NowFrames() must NOT jump ahead!
	outRe.SetOutputFormat(44100, 512)
	newEpoch := RingEpochForTest()
	if newEpoch == oldEpoch {
		t.Fatalf("expected C ring epoch to advance across SetOutputFormat reset (%d == %d)", newEpoch, oldEpoch)
	}
	nowBefore := outRe.Clock().Snapshot().NowFrames
	ReportPlayedEpochForTest(posBefore+480_000, 0, oldEpoch)
	nowAfter := outRe.Clock().Snapshot().NowFrames
	if nowAfter > nowBefore+4800 {
		t.Fatalf("Apple Pre-existing #3: stale ringEpoch telemetry jumped Clock ahead (%d -> %d)!", nowBefore, nowAfter)
	}

	// Pre-existing #1: Detach global output, trigger global interruption(true), then re-attach
	// while interrupted (needPrefill == false early exit); OnAudioInterruption(true) MUST fire!
	SetGlobalOutput(nil)
	DirectCInterruptionForTest(true)
	SetGlobalOutput(outRe)
	reR.intMu.Lock()
	gotIntCount := len(reR.interruptionLogs)
	gotFirst := gotIntCount > 0 && reR.interruptionLogs[0]
	reR.intMu.Unlock()
	if gotIntCount == 0 || !gotFirst {
		t.Fatalf("Apple Pre-existing #1: SetGlobalOutput dropped OnAudioInterruption(true) on early exit (logs=%v)!", reR.interruptionLogs)
	}
	DirectCInterruptionForTest(false)

	// 5. Apple Pre-existing #5: Concurrent direct C ntaudio_interruption and ntaudio_set_output_format
	// calls serialize cleanly so the final Output state always matches the last-applied global state:
	var cWG sync.WaitGroup
	for g := 0; g < 6; g++ {
		began := g%2 == 0
		sr := 44100.0
		if g%2 == 1 {
			sr = 48000.0
		}
		cWG.Add(2)
		go func(b bool) {
			defer cWG.Done()
			for k := 0; k < 10; k++ {
				DirectCInterruptionForTest(b)
			}
		}(began)
		go func(rate float64) {
			defer cWG.Done()
			for k := 0; k < 10; k++ {
				DirectCSetOutputFormatForTest(rate, 512)
			}
		}(sr)
	}
	cWG.Wait()
	DirectCInterruptionForTest(false)
	DirectCSetOutputFormatForTest(48000, 512)
	if outRe.SampleRate() != 48000 {
		t.Fatalf("Apple Pre-existing #5: expected final SampleRate 48000, got %d", outRe.SampleRate())
	}
}

type appleCallbackHookRenderer struct {
	renderFn       func(start uint64, left, right []float32)
	streamFn       func(id ntaudio.StreamID, start uint64, mono []float32)
	interruptionFn func(began bool)
}

func (r *appleCallbackHookRenderer) Render(start uint64, left, right []float32) {
	if r.renderFn != nil {
		r.renderFn(start, left, right)
		return
	}
	clear(left)
	clear(right)
}

func (r *appleCallbackHookRenderer) RenderStream(id ntaudio.StreamID, start uint64, mono []float32) {
	if r.streamFn != nil {
		r.streamFn(id, start, mono)
		return
	}
	clear(mono)
}

func (r *appleCallbackHookRenderer) OnAudioInterruption(began bool) {
	if r.interruptionFn != nil {
		r.interruptionFn(began)
	}
}

func TestAppleRound6ClockEpochInterruptionAndNits(t *testing.T) {
	ResetPendingOutputFormatForTest()
	SetGlobalOutput(nil)
	defer func() {
		ResetPendingOutputFormatForTest()
		SetGlobalOutput(nil)
	}()

	// 1. Apple Important #1: After interruption recovery, sample-rate route change, or re-attach,
	// LiveClock's epoch MUST stay synchronized with o.epochMach so NowFrames does NOT stair-step
	// +21.3 ms ahead at maxInterpFrames, and a hostTime == 0 callback does NOT freeze subsequent
	// real hostTime callbacks!
	outClk := New()
	defer outClk.Close()
	if err := outClk.Start(sine48kRenderer{}, output.Config{
		SampleRate:   48000,
		PeriodFrames: 512,
		RenderAhead:  25 * time.Millisecond,
	}); err != nil {
		t.Fatal(err)
	}

	// Wait 35 ms (> maxInterpFrames = 1024 frames = 21.33 ms @ 48 kHz) so Start()'s epoch is in the past:
	time.Sleep(35 * time.Millisecond)

	// Trigger an interruption cycle (which re-anchors o.epochMach):
	outClk.HandleInterruption(true)
	outClk.HandleInterruption(false)
	time.Sleep(2 * time.Millisecond)

	// Pull 512 frames and report real mach_absolute_time() right now:
	_, _, posBefore, ep1 := ReadMasterPlanarForTest(512)
	ht1 := MachNowForTest()
	ReportPlayedEpochForTest(posBefore+512, ht1, ep1)

	// Immediately after reporting at ht1 = now, NowFrames - PlayedFrames MUST be ~0..150 frames
	// (NOT clamped at +1024 frames = 21.33 ms ahead!):
	snap1 := outClk.Clock().Snapshot()
	skew1 := int64(snap1.NowFrames) - int64(snap1.PlayedFrames)
	if skew1 > 200 {
		t.Fatalf("Apple Finding #1 (interruption): NowFrames jumped %d frames (+%.2f ms) ahead of PlayedFrames due to epochMach/LiveClock divergence!",
			skew1, float64(skew1)*1000.0/48000.0)
	}

	// Also verify smooth sub-block interpolation over 5 ms (+~240 frames):
	time.Sleep(5 * time.Millisecond)
	snap1Interp := outClk.Clock().Snapshot()
	if snap1Interp.NowFrames <= snap1.NowFrames+50 {
		t.Fatalf("Apple Finding #1 (interruption): master clock stopped interpolating (before=%d after=%d)!",
			snap1.NowFrames, snap1Interp.NowFrames)
	}

	// Verify a hostTime == 0 callback after re-anchor does NOT freeze subsequent real hostTime callbacks:
	_, _, pos2, ep2 := ReadMasterPlanarForTest(256)
	ReportPlayedEpochForTest(pos2+256, 0, ep2)
	time.Sleep(3 * time.Millisecond)
	_, _, pos3, ep3 := ReadMasterPlanarForTest(256)
	ReportPlayedEpochForTest(pos3+256, MachNowForTest(), ep3)
	snapAfterZeroHT := outClk.Clock().Snapshot()
	if snapAfterZeroHT.PlayedFrames < snap1.PlayedFrames+512 {
		t.Fatalf("Apple Finding #1 (hostTime=0 freeze): subsequent real hostTime callback was rejected (played=%d, want >=%d)!",
			snapAfterZeroHT.PlayedFrames, snap1.PlayedFrames+512)
	}

	// Verify Finding #1 across sample-rate route change AND SetGlobalOutput re-attach too:
	time.Sleep(30 * time.Millisecond)
	outClk.SetOutputFormat(44100, 512)
	time.Sleep(2 * time.Millisecond)
	_, _, pos4, ep4 := ReadMasterPlanarForTest(256)
	ReportPlayedEpochForTest(pos4+256, MachNowForTest(), ep4)
	snapRate := outClk.Clock().Snapshot()
	if skewRate := int64(snapRate.NowFrames) - int64(snapRate.PlayedFrames); skewRate > 200 {
		t.Fatalf("Apple Finding #1 (SetOutputFormat): NowFrames jumped %d frames ahead of PlayedFrames!", skewRate)
	}

	time.Sleep(30 * time.Millisecond)
	SetGlobalOutput(nil)
	SetGlobalOutput(outClk)
	time.Sleep(2 * time.Millisecond)
	_, _, pos5, ep5 := ReadMasterPlanarForTest(256)
	ReportPlayedEpochForTest(pos5+256, MachNowForTest(), ep5)
	snapReattach := outClk.Clock().Snapshot()
	if skewRe := int64(snapReattach.NowFrames) - int64(snapReattach.PlayedFrames); skewRe > 200 {
		t.Fatalf("Apple Finding #1 (re-attach): NowFrames jumped %d frames ahead of PlayedFrames!", skewRe)
	}
	_ = outClk.Stop()

	// 2. Apple Important #2 & #4:
	// - Calling public out.HandleInterruption(true) BEFORE Start() or BEFORE SetGlobalOutput(out)
	//   MUST preserve the interrupted state (Finding #4) and keep the pump paused across re-attach (Finding #2)!
	outInt := New()
	defer outInt.Close()
	outInt.HandleInterruption(true)
	if err := outInt.Start(sine48kRenderer{}, output.Config{SampleRate: 48000, PeriodFrames: 256}); err != nil {
		t.Fatal(err)
	}
	drainL := make([]float32, 512)
	drainR := make([]float32, 512)
	for i := 0; i < 20; i++ {
		_ = PullMasterStereoCABIForTest(drainL, drainR)
	}
	time.Sleep(12 * time.Millisecond)
	if got := PullMasterStereoCABIForTest(drainL, drainR); got != 0 {
		t.Fatalf("Apple Finding #4 (pre-Start HandleInterruption): pump ran while interrupted (%d frames)!", got)
	}

	// Detach and re-attach outInt while STILL interrupted (Finding #2 + #4):
	SetGlobalOutput(nil)
	SetGlobalOutput(outInt)
	for i := 0; i < 20; i++ {
		_ = PullMasterStereoCABIForTest(drainL, drainR)
	}
	time.Sleep(12 * time.Millisecond)
	if got := PullMasterStereoCABIForTest(drainL, drainR); got != 0 {
		t.Fatalf("Apple Finding #2 (SetGlobalOutput re-attach during interruption): pump unpaused while interrupted (%d frames)!", got)
	}
	outInt.HandleInterruption(false)
	time.Sleep(8 * time.Millisecond)
	if got := PullMasterStereoCABIForTest(drainL[:128], drainR[:128]); got != 128 {
		t.Fatalf("expected resumed audio after HandleInterruption(false), got %d frames", got)
	}
	_ = outInt.Stop()

	// 3. Apple Important #3: OnAudioInterruption notifications MUST stay strictly alternating/ordered
	// and MUST NEVER hit a newer session's renderer when HandleInterruption(false) overlaps HandleInterruption(true)
	// or Stop()+Start(r2)!
	outOrd := New()
	defer outOrd.Close()
	var ordMu sync.Mutex
	var r1Events, r2Events []bool
	prefillEntered := make(chan struct{})
	prefillRelease := make(chan struct{})
	var gateOnce sync.Once

	r1 := &appleCallbackHookRenderer{
		renderFn: func(_ uint64, l, r []float32) {
			clear(l)
			clear(r)
			gateOnce.Do(func() {
				// Skip initial Start() prefill; arm on the post-interruption FinishPrefill!
			})
		},
		interruptionFn: func(began bool) {
			ordMu.Lock()
			r1Events = append(r1Events, began)
			ordMu.Unlock()
		},
	}
	// Use a dedicated gated renderer whose Render blocks ONLY once armed:
	var armGate atomic.Bool
	r1.renderFn = func(_ uint64, l, r []float32) {
		clear(l)
		clear(r)
		if armGate.CompareAndSwap(true, false) {
			close(prefillEntered)
			<-prefillRelease
		}
	}
	r2 := &appleCallbackHookRenderer{
		renderFn: func(_ uint64, l, r []float32) { clear(l); clear(r) },
		interruptionFn: func(began bool) {
			ordMu.Lock()
			r2Events = append(r2Events, began)
			ordMu.Unlock()
		},
	}

	if err := outOrd.Start(r1, output.Config{SampleRate: 48000, PeriodFrames: 256}); err != nil {
		t.Fatal(err)
	}
	outOrd.HandleInterruption(true)
	armGate.Store(true)

	doneEnd := make(chan struct{})
	go func() {
		defer close(doneEnd)
		outOrd.HandleInterruption(false)
	}()
	<-prefillEntered

	// While HandleInterruption(false) is paused inside FinishPrefill, stop session 1 and start session 2 on r2:
	stopDone := make(chan struct{})
	go func() {
		defer close(stopDone)
		_ = outOrd.Stop()
	}()
	close(prefillRelease)
	<-doneEnd
	<-stopDone

	if err := outOrd.Start(r2, output.Config{SampleRate: 48000, PeriodFrames: 256}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	ordMu.Lock()
	gotR2 := append([]bool(nil), r2Events...)
	ordMu.Unlock()
	if len(gotR2) != 0 {
		t.Fatalf("Apple Finding #3: stale session 1 OnAudioInterruption leaked onto session 2 renderer r2: %v", gotR2)
	}
	_ = outOrd.Stop()

	// 4. Apple Nits #2 & #3 (emitter/stream lifecycle calls are control-thread only):
	// - Nit #2: MasterUnderruns and StreamUnderruns MUST NOT reset to 0 across SetOutputFormat or interruption ring rebuilds!
	// - Nit #3: EnsureStreamRingCABIForTest MUST return 0 for a stream ID pruned by PublishEmitters(nil)!
	outNits := New()
	defer outNits.Close()
	nitRend := &appleCallbackHookRenderer{
		renderFn: func(_ uint64, l, r []float32) {
			for i := range l {
				l[i] = 0.25
				r[i] = -0.25
			}
		},
		streamFn: func(_ ntaudio.StreamID, _ uint64, mono []float32) {
			for i := range mono {
				mono[i] = 0.25
			}
		},
	}
	if err := outNits.Start(nitRend, output.Config{SampleRate: 48000, PeriodFrames: 256}); err != nil {
		t.Fatal(err)
	}
	outNits.PublishEmitters([]EmitterState{{Pos: [3]float32{1, 0, -2}, Gain: 1.0, RefDist: 1, MaxDist: 50, Rolloff: 1, StreamID: 1}})
	_ = outNits.EnsureStreamRing(2)
	outNits.ReleaseStreamRing(2)

	// Force at least 1 master underrun and 1 stream-1 underrun by draining more than ring capacity:
	bigL := make([]float32, 4096)
	bigR := make([]float32, 4096)
	bigM := make([]float32, 4096)
	for i := 0; i < 16; i++ {
		tok := uint64(600000 + i)
		_ = PullMasterStereoTimedCABIForTest(bigL, bigR, tok)
		_ = PullStreamMonoTimedCABIForTest(1, bigM, tok)
	}
	mUnderBefore := MasterUnderrunsCABIForTest()
	sUnderBefore := StreamUnderrunsCABIForTest(1)
	if mUnderBefore == 0 || sUnderBefore == 0 {
		t.Fatalf("expected non-zero underruns before rebuild, got master=%d stream=%d", mUnderBefore, sUnderBefore)
	}

	// Rebuild rings via SetOutputFormat AND via interruption cycle, checking underruns stay >= before:
	outNits.SetOutputFormat(44100, 512)
	outNits.HandleInterruption(true)
	outNits.HandleInterruption(false)
	if gotM := MasterUnderrunsCABIForTest(); gotM < mUnderBefore {
		t.Fatalf("Apple Nit #2: master underruns dropped from %d to %d across ring rebuild!", mUnderBefore, gotM)
	}
	if gotS := StreamUnderrunsCABIForTest(1); gotS < sUnderBefore {
		t.Fatalf("Apple Nit #2: stream 1 underruns dropped from %d to %d across ring rebuild!", sUnderBefore, gotS)
	}

	// Prune stream 1 via PublishEmitters(nil) and verify ntaudio_ensure_stream_ring rejects resurrecting it:
	outNits.PublishEmitters(nil)
	if gotEnsure := EnsureStreamRingCABIForTest(1); gotEnsure != 0 {
		t.Fatalf("Apple Nit #3: ntaudio_ensure_stream_ring resurrected pruned stream 1 (got %d, want 0)!", gotEnsure)
	}
}

func TestAppleRound7StreamAttachAndReattachEmitters(t *testing.T) {
	ResetPendingOutputFormatForTest()
	SetGlobalOutput(nil)
	defer func() {
		ResetPendingOutputFormatForTest()
		SetGlobalOutput(nil)
	}()

	// 1. Apple Important #1: Attaching an emitter stream while Master ring is empty
	// (either during an underrun or between ring reset and prefill) MUST match Master's
	// zero buffered depth instead of prefilling ~21 ms of silence!
	outSync := New()
	defer outSync.Close()

	var impulseFrame atomic.Uint64
	impulseFrame.Store(1_000_000_000) // disarmed initially
	impRend := &appleCallbackHookRenderer{
		renderFn: func(start uint64, l, r []float32) {
			clear(l)
			clear(r)
			imp := impulseFrame.Load()
			if imp >= start && imp < start+uint64(len(l)) {
				idx := int(imp - start)
				l[idx] = 0.9
				r[idx] = 0.9
			}
		},
		streamFn: func(id ntaudio.StreamID, start uint64, mono []float32) {
			clear(mono)
			if id != 1 {
				return
			}
			imp := impulseFrame.Load()
			if imp >= start && imp < start+uint64(len(mono)) {
				mono[int(imp-start)] = 0.9
			}
		},
	}

	if err := outSync.Start(impRend, output.Config{
		SampleRate:   48000,
		PeriodFrames: 512,
		RenderAhead:  25 * time.Millisecond,
	}); err != nil {
		t.Fatal(err)
	}

	// Pause pump briefly so we can deterministically drain Master to 0 buffered frames (underrun state):
	outSync.HandleInterruption(true)
	mr := outSync.MasterRingForTest()
	drainL := make([]float32, 4096)
	drainR := make([]float32, 4096)
	for mr.ReadPlanarStereoForTest(drainL, drainR) > 0 {
	}

	// Attach emitter stream 1 while Master ring is completely empty (0 buffered frames!):
	outSync.PublishEmitters([]EmitterState{{
		Pos:      [3]float32{0, 0, -2},
		Gain:     1.0,
		RefDist:  1,
		MaxDist:  50,
		Rolloff:  1,
		StreamID: 1,
	}})
	if got := EnsureStreamRingCABIForTest(1); got != 1 {
		t.Fatalf("expected EnsureStreamRingCABIForTest(1) == 1, got %d", got)
	}

	// Resume from interruption (which resets rings and prefills both Master and Stream 1 from empty),
	// scheduling an impulse 512 frames after resume:
	var firstPostResumeStart atomic.Uint64
	impRend.renderFn = func(start uint64, l, r []float32) {
		clear(l)
		clear(r)
		if firstPostResumeStart.CompareAndSwap(0, start) {
			impulseFrame.Store(start + 256)
		}
		imp := impulseFrame.Load()
		if imp >= start && imp < start+uint64(len(l)) {
			idx := int(imp - start)
			l[idx] = 0.9
			r[idx] = 0.9
		}
	}
	outSync.HandleInterruption(false)
	time.Sleep(10 * time.Millisecond)

	// Pull 2048 frames from Master and Stream 1 simultaneously and verify the impulse lands at the EXACT same offset!
	capL := make([]float32, 2048)
	capR := make([]float32, 2048)
	capM := make([]float32, 2048)
	gotM := PullMasterStereoTimedCABIForTest(capL, capR, 700001)
	gotS := PullStreamMonoTimedCABIForTest(1, capM, 700001)
	masterIdx, streamIdx := -1, -1
	for i := 0; i < int(gotM); i++ {
		if capL[i] > 0.5 {
			masterIdx = i
			break
		}
	}
	for i := 0; i < int(gotS); i++ {
		if capM[i] > 0.5 {
			streamIdx = i
			break
		}
	}
	if masterIdx < 0 || streamIdx < 0 {
		t.Fatalf("Apple Finding #1: impulse missing (masterIdx=%d streamIdx=%d gotM=%d gotS=%d)", masterIdx, streamIdx, gotM, gotS)
	}
	if masterIdx != streamIdx {
		t.Fatalf("Apple Finding #1: stream 1 lagged Master by %d frames (masterIdx=%d streamIdx=%d)!",
			streamIdx-masterIdx, masterIdx, streamIdx)
	}
	_ = outSync.Stop()

	// 2. Apple Important #6: Re-attaching a running Output via SetGlobalOutput(out) MUST keep
	// the emitter table published throughout FinishPrefill so Swift head-pose updates never
	// read status==0 ("stopped") and detach active spatial emitters!
	outEmit := New()
	defer outEmit.Close()
	prefillGate := make(chan struct{})
	prefillRelease := make(chan struct{})
	var armEmitGate atomic.Bool

	emitRend := &appleCallbackHookRenderer{
		renderFn: func(_ uint64, l, r []float32) {
			clear(l)
			clear(r)
			if armEmitGate.CompareAndSwap(true, false) {
				close(prefillGate)
				<-prefillRelease
			}
		},
	}
	if err := outEmit.Start(emitRend, output.Config{SampleRate: 48000, PeriodFrames: 256}); err != nil {
		t.Fatal(err)
	}
	outEmit.PublishEmitters([]EmitterState{{
		Pos:      [3]float32{2, 1, -3},
		Gain:     1.0,
		RefDist:  1,
		MaxDist:  50,
		Rolloff:  1,
		StreamID: 1,
	}})

	SetGlobalOutput(nil)
	armEmitGate.Store(true)
	reattachDone := make(chan struct{})
	go func() {
		defer close(reattachDone)
		SetGlobalOutput(outEmit)
	}()
	<-prefillGate

	// While SetGlobalOutput(outEmit) is blocked mid-FinishPrefill, C emitter table MUST already be live!
	stMid, emsMid, _ := TryCopyEmittersCABIForTest()
	close(prefillRelease)
	<-reattachDone
	if stMid != 1 || len(emsMid) != 1 || emsMid[0].StreamID != 1 {
		t.Fatalf("Apple Finding #6: emitter table was NULL during re-attach prefill (status=%d ems=%v)!", stMid, emsMid)
	}
	_ = outEmit.Stop()

	// 3. Apple Nit #1 & Nit #2:
	// - Explicit Go out.SetOutputFormat(44100, 512) MUST NOT revert to an older pending C ABI 48000 rate!
	// - Stop() MUST preserve monotonic sessSeq across sessions!
	ReportOutputFormatCABIForTest(48000, 512)
	outFmt := New()
	defer outFmt.Close()
	outFmt.SetOutputFormat(44100, 512)
	if err := outFmt.Start(sine48kRenderer{}, output.Config{SampleRate: 44100, PeriodFrames: 512}); err != nil {
		t.Fatal(err)
	}
	if gotSR := outFmt.SampleRate(); gotSR != 44100 {
		t.Fatalf("Apple Nit #1 (Start): Go SetOutputFormat(44100) reverted to stale C ABI rate %d!", gotSR)
	}
	SetGlobalOutput(nil)
	SetGlobalOutput(outFmt)
	if gotSR := outFmt.SampleRate(); gotSR != 44100 {
		t.Fatalf("Apple Nit #1 (SetGlobalOutput): Go SetOutputFormat(44100) reverted to stale C ABI rate %d!", gotSR)
	}
	_ = outFmt.Stop()
	if err := outFmt.Start(sine48kRenderer{}, output.Config{SampleRate: 44100, PeriodFrames: 512}); err != nil {
		t.Fatal(err)
	}
	outFmt.mu.Lock()
	seqAfterRestart := outFmt.sessSeq
	outFmt.mu.Unlock()
	if seqAfterRestart < 2 {
		t.Fatalf("Apple Nit #2: sessSeq reset across Stop()/Start() (got %d, want >= 2)!", seqAfterRestart)
	}
}

func TestAppleRound8ClockLeadFreezeStreamDelayAndFailedStartFormat(t *testing.T) {
	ResetPendingOutputFormatForTest()
	defer ResetPendingOutputFormatForTest()
	defer SetGlobalOutput(nil)

	// 1. Apple Important #1 & #5:
	// - Future hostTime (e.g. +20 ms presentation timestamp) MUST back-project NowFrames to now
	//   instead of reading 20 ms early and stair-stepping!
	// - A garbage far-future hostTime (e.g. +5 s) MUST be clamped so subsequent real reports
	//   are NOT dropped for 5 seconds!
	outClk := New()
	defer outClk.Close()
	if err := outClk.Start(sine48kRenderer{}, output.Config{SampleRate: 48000, PeriodFrames: 512}); err != nil {
		t.Fatal(err)
	}
	outClk.SetOutputLatency(0)
	time.Sleep(15 * time.Millisecond)

	bufL := make([]float32, 512)
	bufR := make([]float32, 512)
	var pulled uint64
	for i := 0; i < 6; i++ {
		pulled += uint64(PullMasterStereoCABIForTest(bufL, bufR))
		time.Sleep(3 * time.Millisecond)
	}
	if pulled < 2048 {
		t.Fatalf("expected >= 2048 pulled frames, got %d", pulled)
	}

	durToMach := func(o *Output, d time.Duration) uint64 {
		o.mu.Lock()
		num, den := uint64(o.tbNumer), uint64(o.tbDenom)
		o.mu.Unlock()
		if num == 0 {
			return uint64(d)
		}
		return (uint64(d) * den) / num
	}

	// Report sample_pos = 2048 anchored 20 ms (960 frames at 48 kHz) in the FUTURE:
	futHost := MachNowForTest() + durToMach(outClk, 20*time.Millisecond)
	outClk.ReportPlayed(2048, futHost)
	snapImmediate := outClk.Clock().Snapshot()
	// Back-projected NowFrames should be ~1088 (strictly well below 2048, not early at 2048!):
	if snapImmediate.NowFrames >= 1600 {
		t.Fatalf("Apple Finding #1: future hostTime read early (NowFrames=%d, want back-projected < 1600 for played=2048 @ +20ms)!",
			snapImmediate.NowFrames)
	}
	time.Sleep(10 * time.Millisecond)
	snapMid := outClk.Clock().Snapshot()
	if snapMid.NowFrames <= snapImmediate.NowFrames {
		t.Fatalf("Apple Finding #1: NowFrames stair-stepped/froze over 10ms (%d -> %d)!",
			snapImmediate.NowFrames, snapMid.NowFrames)
	}

	// Now inject a garbage +5 second future hostTime at frame 2304, then 10 ms later a normal MachNow report at 2560:
	garbageHost := MachNowForTest() + durToMach(outClk, 5*time.Second)
	outClk.ReportPlayed(2304, garbageHost)
	time.Sleep(10 * time.Millisecond)
	outClk.ReportPlayed(2560, MachNowForTest())
	snapAfterGarbage := outClk.Clock().Snapshot()
	if snapAfterGarbage.PlayedFrames != 2560 {
		t.Fatalf("Apple Finding #5: +5s hostTime froze clock and dropped subsequent real report (PlayedFrames=%d, want 2560)!",
			snapAfterGarbage.PlayedFrames)
	}
	_ = outClk.Stop()

	// 2. Apple Important #4: Attaching an emitter stream 2 IO periods after PublishEmitters
	// (simulating Swift's 90 Hz spatial poll) MUST play with 0-frame lag against Master!
	var impFrame atomic.Uint64
	impFrame.Store(math.MaxUint64)
	impRend := &appleCallbackHookRenderer{
		renderFn: func(start uint64, l, r []float32) {
			clear(l)
			clear(r)
			imp := impFrame.Load()
			if imp >= start && imp < start+uint64(len(l)) {
				idx := int(imp - start)
				l[idx] = 0.9
				r[idx] = 0.9
			}
		},
		streamFn: func(_ ntaudio.StreamID, start uint64, mono []float32) {
			clear(mono)
			imp := impFrame.Load()
			if imp >= start && imp < start+uint64(len(mono)) {
				mono[int(imp-start)] = 0.9
			}
		},
	}
	outAttach := New()
	defer outAttach.Close()
	if err := outAttach.Start(impRend, output.Config{SampleRate: 48000, PeriodFrames: 512}); err != nil {
		t.Fatal(err)
	}
	outAttach.PublishEmitters([]EmitterState{{
		Pos:      [3]float32{1, 0, -2},
		Gain:     1.0,
		RefDist:  1,
		MaxDist:  50,
		Rolloff:  1,
		StreamID: 1,
	}})

	// Pull 2 IO periods (2 * 512 = 1024 frames) from Master ONLY while pump steps, BEFORE Swift acquires stream 1:
	for i := 0; i < 2; i++ {
		_ = PullMasterStereoCABIForTest(bufL, bufR)
		time.Sleep(8 * time.Millisecond)
	}

	// Now Swift's 90 Hz poll acquires stream ring 1:
	if rc := EnsureStreamRingCABIForTest(1); rc != 1 {
		t.Fatalf("EnsureStreamRingCABIForTest(1) = %d, want 1", rc)
	}

	// Arm an impulse on the next rendered chunk and pull Master + Stream 1 in lockstep:
	var armedImp atomic.Bool
	impRend.renderFn = func(start uint64, l, r []float32) {
		clear(l)
		clear(r)
		if armedImp.CompareAndSwap(false, true) {
			impFrame.Store(start + 128)
		}
		imp := impFrame.Load()
		if imp >= start && imp < start+uint64(len(l)) {
			idx := int(imp - start)
			l[idx] = 0.9
			r[idx] = 0.9
		}
	}
	capL := make([]float32, 512)
	capR := make([]float32, 512)
	capM := make([]float32, 512)
	masterHit, streamHit := -1, -1
	totalPulled := 0
	for step := 0; step < 24 && (masterHit < 0 || streamHit < 0); step++ {
		tok := uint64(710000 + step)
		gotM := int(PullMasterStereoTimedCABIForTest(capL, capR, tok))
		gotS := int(PullStreamMonoTimedCABIForTest(1, capM, tok))
		n := min(gotM, gotS)
		for i := 0; i < n; i++ {
			if masterHit < 0 && capL[i] > 0.5 {
				masterHit = totalPulled + i
			}
			if streamHit < 0 && capM[i] > 0.5 {
				streamHit = totalPulled + i
			}
		}
		totalPulled += n
		time.Sleep(6 * time.Millisecond)
	}
	if masterHit < 0 || streamHit < 0 {
		t.Fatalf("Apple Finding #4: impulse not observed (masterHit=%d streamHit=%d)", masterHit, streamHit)
	}
	if masterHit != streamHit {
		t.Fatalf("Apple Finding #4: delayed emitter attach lagged Master by %d frames (masterHit=%d streamHit=%d)!",
			streamHit-masterHit, masterHit, streamHit)
	}
	_ = outAttach.Stop()

	// 3. Apple Important #6: Failed Start() MUST NOT consume pending hardware sample rate!
	ReportOutputFormatCABIForTest(44100, 512)
	outRetry := New()
	defer outRetry.Close()
	// Trigger ErrAllocFailed after loadPendingOutputFormat() via MaxRenderAhead=30m (4*30m @ 384kHz > MaxCapacityFrames):
	errFail := outRetry.Start(sine48kRenderer{}, output.Config{
		SampleRate:     48000,
		PeriodFrames:   512,
		RenderAhead:    20 * time.Millisecond,
		MinRenderAhead: 10 * time.Millisecond,
		MaxRenderAhead: 30 * time.Minute,
	})
	if errFail == nil {
		t.Fatalf("expected Start with 2h MaxRenderAhead to fail")
	}
	if err := outRetry.Start(sine48kRenderer{}, output.Config{SampleRate: 48000, PeriodFrames: 512}); err != nil {
		t.Fatalf("retry Start failed: %v", err)
	}
	if gotSR := outRetry.SampleRate(); gotSR != 44100 {
		t.Fatalf("Apple Finding #6: failed Start lost reported 44100 Hz hardware rate (got %d Hz)!", gotSR)
	}
	_ = outRetry.Stop()

	// 4. Apple Nit (apple.go:408): SetGlobalOutput on a stopped Output MUST NOT publish its emitter table!
	outStopped := New()
	defer outStopped.Close()
	outStopped.PublishEmitters([]EmitterState{{
		Pos:      [3]float32{0, 0, -1},
		Gain:     1.0,
		RefDist:  1,
		MaxDist:  10,
		Rolloff:  1,
		StreamID: 1,
	}})
	SetGlobalOutput(outStopped)
	if stStopped, _, _ := TryCopyEmittersCABIForTest(); stStopped != 0 {
		t.Fatalf("Apple Nit (apple.go:408): SetGlobalOutput on stopped Output published emitter table (status=%d, want 0)!", stStopped)
	}
}

func TestAppleRound9FirstPullAlignInterruptionClearPrefillClockAndFormatBounds(t *testing.T) {
	ResetPendingOutputFormatForTest()
	defer ResetPendingOutputFormatForTest()

	// 1. Apple Findings #2 & #3: Pure-C / pump alignment drops surplus frames across
	// BOTH pre-ensure AND post-ensure AVAudioSourceNode attach cycles with 0-frame phase
	// offset against Master AND 0 zero-filled silent frames!
	// Stamp samples inside (0, 2.0] with exact 2^-14 step so pump's [-4, 4] sanitizer
	// never clamps them and every frame index mod 32768 is bit-distinct.
	stampSample := func(idx uint64) float32 {
		return float32(int(idx&0x7FFF)+1) * (1.0 / 16384.0)
	}
	for _, streamFirst := range []bool{false, true} {
		out := New()
		stampedRend := &appleCallbackHookRenderer{
			renderFn: func(start uint64, l, r []float32) {
				for i := range l {
					v := stampSample(start + uint64(i))
					l[i] = v
					r[i] = v
				}
			},
			streamFn: func(_ ntaudio.StreamID, start uint64, mono []float32) {
				for i := range mono {
					mono[i] = stampSample(start + uint64(i))
				}
			},
		}
		out.PublishEmitters([]EmitterState{{
			Pos:      [3]float32{1, 0, -2},
			Gain:     1.0,
			RefDist:  1,
			MaxDist:  50,
			Rolloff:  1,
			StreamID: 1,
		}})
		if err := out.Start(stampedRend, output.Config{
			SampleRate:     48000,
			PeriodFrames:   256,
			RenderAhead:    40 * time.Millisecond,
			MinRenderAhead: 30 * time.Millisecond,
			MaxRenderAhead: 120 * time.Millisecond,
		}); err != nil {
			out.Close()
			t.Fatal(err)
		}

		bufL := make([]float32, 256)
		bufR := make([]float32, 256)
		bufM := make([]float32, 256)

		// Pull 2 IO cycles on Master before Swift calls ntaudio_ensure_stream_ring:
		_ = PullMasterStereoTimedCABIForTest(bufL, bufR, 1000)
		time.Sleep(5 * time.Millisecond)
		_ = PullMasterStereoTimedCABIForTest(bufL, bufR, 2000)
		time.Sleep(5 * time.Millisecond)

		if EnsureStreamRingCABIForTest(1) != 1 {
			out.Close()
			t.Fatal("EnsureStreamRingCABIForTest(1) returned 0")
		}

		// Simulate 2 MORE IO cycles (10.7 ms) elapsed while Swift constructs and attaches AVAudioSourceNode:
		_ = PullMasterStereoTimedCABIForTest(bufL, bufR, 3000)
		time.Sleep(5 * time.Millisecond)
		_ = PullMasterStereoTimedCABIForTest(bufL, bufR, 4000)
		time.Sleep(8 * time.Millisecond)

		// Cycle 5 (token=5000): first pull on Stream 1 must match Master sample-for-sample with ZERO silence!
		var gotM, gotS uint32
		if streamFirst {
			gotS = PullStreamMonoTimedCABIForTest(1, bufM, 5000)
			gotM = PullMasterStereoTimedCABIForTest(bufL, bufR, 5000)
		} else {
			gotM = PullMasterStereoTimedCABIForTest(bufL, bufR, 5000)
			gotS = PullStreamMonoTimedCABIForTest(1, bufM, 5000)
		}
		if gotM != 256 || gotS != 256 {
			out.Close()
			t.Fatalf("streamFirst=%v: expected 256 frames on Master & Stream, got master=%d stream=%d", streamFirst, gotM, gotS)
		}
		for i := 0; i < 256; i++ {
			if bufM[i] == 0 {
				out.Close()
				t.Fatalf("Apple Finding #3 (streamFirst=%v): sample %d was zero-filled instead of preserving rendered audio!", streamFirst, i)
			}
			if bufM[i] != bufL[i] {
				out.Close()
				t.Fatalf("Apple Finding #2 (streamFirst=%v): sample %d phase mismatch stream=%.1f vs master=%.1f!", streamFirst, i, bufM[i], bufL[i])
			}
		}
		_ = out.Close()
	}

	// 2. Apple Finding #5: HandleInterruption(false) after Stop() MUST clear globalInterrupted
	// so a subsequent Output.Start() does not start permanently paused!
	outInt1 := New()
	if err := outInt1.Start(sine48kRenderer{}, output.Config{SampleRate: 48000, PeriodFrames: 256}); err != nil {
		outInt1.Close()
		t.Fatal(err)
	}
	outInt1.HandleInterruption(true)
	if err := outInt1.Stop(); err != nil {
		outInt1.Close()
		t.Fatal(err)
	}
	outInt1.HandleInterruption(false)
	_ = outInt1.Close()

	outInt2 := New()
	defer outInt2.Close()
	if err := outInt2.Start(sine48kRenderer{}, output.Config{SampleRate: 48000, PeriodFrames: 256}); err != nil {
		t.Fatal(err)
	}
	probeL := make([]float32, 256)
	probeR := make([]float32, 256)
	if got := PullMasterStereoCABIForTest(probeL, probeR); got != 256 {
		t.Fatalf("Apple Finding #5: next Output.Start() stayed paused after Stop()+HandleInterruption(false) (got=%d, want 256)!", got)
	}

	// 3. Apple Finding #6: FinishPrefill MUST NOT publish ExternalClock running=true before any pull!
	outInt2.HandleInterruption(true)
	outInt2.HandleInterruption(false)
	snap0 := outInt2.Clock().Snapshot()
	time.Sleep(25 * time.Millisecond)
	snap1 := outInt2.Clock().Snapshot()
	if snap1.NowFrames != snap0.NowFrames {
		t.Fatalf("Apple Finding #6: NowFrames crept forward before any pull (%d -> %d)!", snap0.NowFrames, snap1.NowFrames)
	}
	_ = outInt2.Stop()

	// 4. Apple Nit: ntaudio_set_output_format / SetOutputFormat MUST ignore absurd sample rates!
	ResetPendingOutputFormatForTest()
	ReportOutputFormatCABIForTest(1e18, 512)
	ReportOutputFormatCABIForTest(50, 512)
	outBounds := New()
	defer outBounds.Close()
	outBounds.SetOutputFormat(1e15, 512)
	if err := outBounds.Start(sine48kRenderer{}, output.Config{SampleRate: 48000, PeriodFrames: 256}); err != nil {
		t.Fatalf("Apple Nit: absurd reported rate poisoned subsequent Start: %v", err)
	}
	if outBounds.SampleRate() != 48000 {
		t.Fatalf("expected 48000 Hz after ignoring absurd rates, got %d Hz", outBounds.SampleRate())
	}
}

func TestAppleFindingsRound10(t *testing.T) {
	ResetPendingOutputFormatForTest()
	defer ResetPendingOutputFormatForTest()

	// Non-clamped, bit-exact float32 sample stamp in (0, 2.0] (never clamped to 4.0!):
	stampVal := func(idx uint64) float32 {
		return float32(int(idx&0x7FFF)+1) * (1.0 / 16384.0)
	}
	stampedRend := &appleCallbackHookRenderer{
		renderFn: func(start uint64, left, right []float32) {
			for i := range left {
				v := stampVal(start + uint64(i))
				left[i] = v
				right[i] = v
			}
		},
		streamFn: func(_ ntaudio.StreamID, start uint64, mono []float32) {
			for i := range mono {
				mono[i] = stampVal(start + uint64(i))
			}
		},
	}

	// 1. Apple #1: Attaching an emitter after its ring stalled (> 600 ms unpulled) MUST
	// prefill Master's depth on reset (0 callback #1 underrun) and play in exact phase with Master!
	out1 := New()
	if err := out1.Start(stampedRend, output.Config{SampleRate: 48000, PeriodFrames: 256, SystemSpatialized: true}); err != nil {
		out1.Close()
		t.Fatal(err)
	}
	out1.PublishEmitters([]EmitterState{{Pos: [3]float32{1, 0, -2}, Gain: 1, RefDist: 1, MaxDist: 50, Rolloff: 1, StreamID: 1}})
	bufL := make([]float32, 256)
	bufR := make([]float32, 256)
	bufM := make([]float32, 256)

	// Pump and pull Master past the 500 ms unattached stream stall threshold (~140 * 256 = 35,840 frames = 746 ms):
	var tok uint64 = 100
	for c := 0; c < 140; c++ {
		tok++
		_ = PullMasterStereoTimedCABIForTest(bufL, bufR, tok)
		out1.pump.Step()
	}
	// Now attach Stream 1 via EnsureStreamRing (triggers TrimStreamForAttach stalled reset + prefill):
	if EnsureStreamRingCABIForTest(1) != 1 {
		out1.Close()
		t.Fatal("EnsureStreamRingCABIForTest(1) failed after stall")
	}
	underBefore := StreamUnderrunsCABIForTest(1)
	// First pull on Stream 1 MUST NOT underrun:
	tok++
	gotM := PullMasterStereoTimedCABIForTest(bufL, bufR, tok)
	gotS := PullStreamMonoTimedCABIForTest(1, bufM, tok)
	if gotM != 256 || gotS != 256 {
		out1.Close()
		t.Fatalf("Apple #1: first pull after stalled attach returned master=%d stream=%d, want 256", gotM, gotS)
	}
	if underAfter := StreamUnderrunsCABIForTest(1); underAfter != underBefore {
		out1.Close()
		t.Fatalf("Apple #1: stalled attach underran on callback #1 (%d -> %d)!", underBefore, underAfter)
	}
	// Drain initial prefilled depth (~1920 frames = 8 callbacks) while pumping new stamped chunks,
	// then verify Stream 1 matches Master sample-for-sample (0-frame lead/lag, vs old 35 ms lead!):
	for c := 0; c < 12; c++ {
		out1.pump.Step()
		tok++
		_ = PullMasterStereoTimedCABIForTest(bufL, bufR, tok)
		_ = PullStreamMonoTimedCABIForTest(1, bufM, tok)
	}
	for i := 0; i < 256; i++ {
		if bufM[i] == 0 || bufM[i] != bufL[i] {
			out1.Close()
			t.Fatalf("Apple #1: post-stall attach sample %d mismatch: stream=%v master=%v!", i, bufM[i], bufL[i])
		}
	}
	_ = out1.Close()

	// 2. Apple #2: Concurrent pumping during first-pull alignment MUST NEVER leave a stream
	// one chunk (256 frames = 5.3 ms) ahead of Master!
	out2 := New()
	if err := out2.Start(stampedRend, output.Config{SampleRate: 48000, PeriodFrames: 256, SystemSpatialized: true}); err != nil {
		out2.Close()
		t.Fatal(err)
	}
	var stopPump2 atomic.Bool
	var pwg2 sync.WaitGroup
	pwg2.Add(1)
	go func() {
		defer pwg2.Done()
		for !stopPump2.Load() {
			out2.pump.Step()
		}
	}()
	for iter := 0; iter < 60; iter++ {
		sid := uint32((iter % 16) + 1)
		out2.PublishEmitters([]EmitterState{{Pos: [3]float32{0, 0, -2}, Gain: 1, RefDist: 1, MaxDist: 50, Rolloff: 1, StreamID: sid}})
		// Drain well past the 1,920-frame initial zero prefill (10 * 256 = 2,560 frames)
		// so every single sample in bufM and bufL is a non-zero stamped frame!
		for range 10 {
			tok++
			_ = PullMasterStereoTimedCABIForTest(bufL, bufR, tok)
			out2.pump.Step()
		}
		tok++
		if iter%2 == 0 {
			_ = PullStreamMonoTimedCABIForTest(ntaudio.StreamID(sid), bufM, tok)
			_ = PullMasterStereoTimedCABIForTest(bufL, bufR, tok)
		} else {
			_ = PullMasterStereoTimedCABIForTest(bufL, bufR, tok)
			_ = PullStreamMonoTimedCABIForTest(ntaudio.StreamID(sid), bufM, tok)
		}
		nonZeroCompared := 0
		for i := 0; i < 256; i++ {
			if bufL[i] == 0 || bufM[i] == 0 {
				stopPump2.Store(true)
				pwg2.Wait()
				out2.Close()
				t.Fatalf("Apple #2 (iter=%d): zero sample at %d (stream=%v master=%v) — prefill was not drained!", iter, i, bufM[i], bufL[i])
			}
			if bufM[i] != bufL[i] {
				stopPump2.Store(true)
				pwg2.Wait()
				out2.Close()
				t.Fatalf("Apple #2 (iter=%d): concurrent pump/pull misaligned sample %d: stream=%v master=%v!", iter, i, bufM[i], bufL[i])
			}
			nonZeroCompared++
		}
		if nonZeroCompared != 256 {
			stopPump2.Store(true)
			pwg2.Wait()
			out2.Close()
			t.Fatalf("expected 256 non-zero sample comparisons, got %d", nonZeroCompared)
		}
		out2.PublishEmitters(nil)
	}
	stopPump2.Store(true)
	pwg2.Wait()
	_ = out2.Close()

	// 3. Apple #3: At 192 kHz (> 110 kHz), an unattached emitter ring with a 65,536-frame
	// capacity (capThreeQuarters = 49,152 < maxStreamBuf = 103,680) MUST hit the capacity-cap
	// stall threshold before wrapping around its ring buffer and MUST reset cleanly on attach!
	stepRampRend := &appleCallbackHookRenderer{
		renderFn: func(start uint64, left, right []float32) {
			v := float32(int((start/256)&0x3FF)+1) * (1.0 / 1024.0)
			for i := range left {
				left[i] = v
				right[i] = v
			}
		},
		streamFn: func(_ ntaudio.StreamID, start uint64, mono []float32) {
			v := float32(int((start/256)&0x3FF)+1) * (1.0 / 1024.0)
			for i := range mono {
				mono[i] = v
			}
		},
	}
	out3 := New()
	if err := out3.Start(stepRampRend, output.Config{
		SampleRate:        48000,
		PeriodFrames:      512,
		MaxRenderAhead:    60 * time.Millisecond, // ringCap = defaultRingFrames = 65,536
		SystemSpatialized: true,
	}); err != nil {
		out3.Close()
		t.Fatal(err)
	}
	// Switch live to 192 kHz while preserving the 65,536-frame ring capacity
	// so capThreeQuarters (49,152) < maxStreamBuf (7,680 + 96,000 = 103,680):
	out3.SetOutputFormat(192000, 512)
	if gotSR := out3.SampleRate(); gotSR != 192000 {
		out3.Close()
		t.Fatalf("expected SampleRate()=192000, got %d", gotSR)
	}
	out3.PublishEmitters([]EmitterState{{Pos: [3]float32{0, 0, -2}, Gain: 1, RefDist: 1, MaxDist: 50, Rolloff: 1, StreamID: 1}})
	out3.mu.Lock()
	sr3 := out3.streamRings[1]
	out3.mu.Unlock()
	if sr3 == nil || sr3.Cap() != 65536 {
		out3.Close()
		t.Fatalf("expected 65,536-frame stream ring for capacity-cap test, got %v", sr3)
	}
	l192 := make([]float32, 512)
	r192 := make([]float32, 512)
	m192 := make([]float32, 512)
	// Advance 180 * 512 = 92,160 frames at 192 kHz (> 65,536 ring capacity and > 49,152 capThreeQuarters!)
	// while Stream 1 remains unpulled (ReadPos == 0):
	for c := 0; c < 180; c++ {
		tok++
		_ = PullMasterStereoTimedCABIForTest(l192, r192, tok)
		out3.pump.Step()
	}
	// Capacity cap (capThreeQuarters = 49,152) MUST have stalled Stream 1 right past 49,152
	// frames (<= 51,200), well before filling ringCap - len(devMono) (~61,440)!
	wpBeforeAttach := sr3.WritePos()
	if wpBeforeAttach < 49152 || wpBeforeAttach > 51200 {
		out3.Close()
		t.Fatalf("Apple #3: unpulled 192 kHz stream WritePos=%d did not cap at 3/4 capacity [49152, 51200]!", wpBeforeAttach)
	}
	if EnsureStreamRingCABIForTest(1) != 1 {
		out3.Close()
		t.Fatal("Apple #3: EnsureStreamRingCABIForTest(1) at 192 kHz failed")
	}
	// Stalled reset path MUST have reset sr3 (WritePos dropped back to current target depth ~7,680):
	if wpAfterAttach := sr3.WritePos(); wpAfterAttach >= wpBeforeAttach {
		out3.Close()
		t.Fatalf("Apple #3: EnsureStreamRing did not execute stalled-stream reset (WritePos %d -> %d)!", wpBeforeAttach, wpAfterAttach)
	}
	for c := 0; c < 24; c++ {
		out3.pump.Step()
		tok++
		_ = PullMasterStereoTimedCABIForTest(l192, r192, tok)
		_ = PullStreamMonoTimedCABIForTest(1, m192, tok)
	}
	if l192[256] == 0 || m192[256] == 0 || math.Abs(float64(m192[256]-l192[256])) > 2e-3 {
		out3.Close()
		t.Fatalf("Apple #3: 192 kHz attach played stale/zero audio: stream=%v vs master=%v!", m192[256], l192[256])
	}
	_ = out3.Close()

	// 4. Apple #4: Render-ahead depth MUST shrink back to configured 40 ms (1,920 frames @ 48 kHz)
	// after a temporarily large IO period (4,096 frames -> 8,192 depth = 170.7 ms)!
	out4 := New()
	if err := out4.Start(sine48kRenderer{}, output.Config{SampleRate: 48000, PeriodFrames: 256}); err != nil {
		out4.Close()
		t.Fatal(err)
	}
	out4.SetOutputFormat(48000, 4096)
	if gotInflated := out4.pump.TargetDepthFrames(); gotInflated != 8192 {
		out4.Close()
		t.Fatalf("expected temporary period=4096 depth 8192, got %d", gotInflated)
	}
	out4.SetOutputFormat(48000, 256)
	if gotRestored := out4.pump.TargetDepthFrames(); gotRestored != 1920 {
		out4.Close()
		t.Fatalf("Apple #4: TargetDepthFrames stayed inflated at %d after period shrank back to 256 (want 1920)!", gotRestored)
	}
	_ = out4.Close()

	// 5. Apple #5: Same-rate period increase (512 -> 1024) MUST preserve the host_time clock
	// anchor without jumping NowFrames forward or stalling!
	out5 := New()
	if err := out5.Start(sine48kRenderer{}, output.Config{SampleRate: 48000, PeriodFrames: 512}); err != nil {
		out5.Close()
		t.Fatal(err)
	}
	out5.SetOutputLatency(0)
	l512 := make([]float32, 512)
	r512 := make([]float32, 512)
	for range 6 {
		out5.pump.Step()
		_ = PullMasterStereoCABIForTest(l512, r512)
	}
	out5.mu.Lock()
	num5, den5 := uint64(out5.tbNumer), uint64(out5.tbDenom)
	out5.mu.Unlock()
	plus12msMach := (uint64(12*time.Millisecond) * den5) / max(num5, 1)
	out5.ReportPlayed(2560, MachNowForTest()+plus12msMach)
	snapBefore5 := out5.Clock().Snapshot()
	out5.SetOutputFormat(48000, 1024) // same-rate period increase -> FinishPrefill
	snapAfter5 := out5.Clock().Snapshot()
	var jump5 uint64
	if snapAfter5.NowFrames > snapBefore5.NowFrames {
		jump5 = snapAfter5.NowFrames - snapBefore5.NowFrames
	} else {
		jump5 = snapBefore5.NowFrames - snapAfter5.NowFrames
	}
	if jump5 > 96 { // < 2 ms wall elapsed during SetOutputFormat (vs old 9.3 ms = 448-frame jump!)
		out5.Close()
		t.Fatalf("Apple #5: same-rate period increase jumped NowFrames by %d frames (%d -> %d)!",
			jump5, snapBefore5.NowFrames, snapAfter5.NowFrames)
	}
	time.Sleep(8 * time.Millisecond)
	snapLater5 := out5.Clock().Snapshot()
	if snapLater5.NowFrames <= snapAfter5.NowFrames {
		out5.Close()
		t.Fatalf("Apple #5: clock stalled after same-rate period increase (%d -> %d)!",
			snapAfter5.NowFrames, snapLater5.NowFrames)
	}
	_ = out5.Close()

	// 6. Apple #6: Epoch-less ReportPlayed MUST reject stale pre-reset hostTime and frames > mr.ReadPos()!
	out6 := New()
	if err := out6.Start(sine48kRenderer{}, output.Config{SampleRate: 48000, PeriodFrames: 512}); err != nil {
		out6.Close()
		t.Fatal(err)
	}
	for range 4 {
		_ = PullMasterStereoCABIForTest(l512, r512)
	}
	staleMach := MachNowForTest()
	time.Sleep(2 * time.Millisecond)
	// Trigger ring reset via interruption cycle:
	out6.HandleInterruption(true)
	out6.HandleInterruption(false)
	floorAfterReset := out6.Clock().Snapshot().PlayedFrames
	// Pull 1 post-reset period (mr.ReadPos() == 512, while p.writePos == 1920):
	_ = PullMasterStereoCABIForTest(l512, r512)
	// First check frames=512 <= mr.ReadPos() (512) with staleMach < epochMach so ONLY
	// the stale-hostTime guard can reject it:
	out6.ReportPlayed(512, staleMach)
	if got := out6.Clock().Snapshot().PlayedFrames; got != floorAfterReset {
		out6.Close()
		t.Fatalf("Apple #6: stale hostTime (< epochMach) with frames <= ReadPos jumped PlayedFrames from %d to %d!", floorAfterReset, got)
	}
	// Next check frames=1536 > mr.ReadPos() (512) with hostTime=0 so ONLY the ReadPos guard rejects it:
	out6.ReportPlayed(1536, 0)
	if got := out6.Clock().Snapshot().PlayedFrames; got != floorAfterReset {
		out6.Close()
		t.Fatalf("Apple #6: frames > ReadPos epoch-less ReportPlayed jumped PlayedFrames from %d to %d!", floorAfterReset, got)
	}
	// Next genuine report at frames=512 MUST be accepted:
	out6.ReportPlayed(512, MachNowForTest())
	if got := out6.Clock().Snapshot().PlayedFrames; got != floorAfterReset+512 {
		out6.Close()
		t.Fatalf("Apple #6: genuine post-reset ReportPlayed(512) was discarded (got %d, want %d)!", got, floorAfterReset+512)
	}
	_ = out6.Close()

	// 7. Apple Nit: Output.Start MUST reject sample rates outside [8000, 384000] Hz!
	out7 := New()
	defer out7.Close()
	for _, badRate := range []int{-48000, -1, 100, 7999, 384001, 1_000_000} {
		if err := out7.Start(sine48kRenderer{}, output.Config{SampleRate: badRate}); !errors.Is(err, ErrInvalidSampleRate) {
			t.Fatalf("Apple Nit: Start(%d Hz) returned %v, want ErrInvalidSampleRate", badRate, err)
		}
	}
}

func clearPendingOutputFormatForTest() {
	globalFormatSeq.Store(0)
	pendingSampleRateBits.Store(0)
	pendingMaxFrames.Store(0)
}

func TestAppleFindingsRound11(t *testing.T) {
	stampedRend := &appleCallbackHookRenderer{
		renderFn: func(start uint64, left, right []float32) {
			for i := range left {
				v := float32(int(((start+uint64(i))/32)&0x3FF)+1) * (1.0 / 1024.0)
				left[i] = v
				right[i] = v
			}
		},
		streamFn: func(_ ntaudio.StreamID, start uint64, mono []float32) {
			for i := range mono {
				mono[i] = float32(int(((start+uint64(i))/32)&0x3FF)+1) * (1.0 / 1024.0)
			}
		},
	}

	bufL := make([]float32, 256)
	bufR := make([]float32, 256)
	bufM := make([]float32, 256)
	var tok uint64 = 50000

	// 1. Apple #1: After a Master underrun (partial or empty pull where Stream still had
	// buffered frames, or pump steps mid-cycle), Stream MUST realign with Master on the
	// very next cycle instead of staying one IO period ahead permanently!
	clearPendingOutputFormatForTest()
	out1 := New()
	if err := out1.Start(stampedRend, output.Config{SampleRate: 48000, PeriodFrames: 256, SystemSpatialized: true}); err != nil {
		out1.Close()
		t.Fatal(err)
	}
	out1.PublishEmitters([]EmitterState{{Pos: [3]float32{0, 0, -2}, Gain: 1, RefDist: 1, MaxDist: 50, Rolloff: 1, StreamID: 1}})
	for range 12 {
		tok++
		_ = PullMasterStereoTimedCABIForTest(bufL, bufR, tok)
		_ = PullStreamMonoTimedCABIForTest(1, bufM, tok)
		out1.pump.Step()
	}
	// Subcase 1A: Drain Master completely until Master underruns (takes 0 frames) while
	// Stream 1 was NOT pulled on the preceding drain cycles, AND test Stream pulling when
	// Master got 0 frames + pump recovers:
	mr1 := out1.MasterRingForTest()
	out1.mu.Lock()
	sr1 := out1.streamRings[1]
	out1.mu.Unlock()
	for mr1.WritePos() > mr1.ReadPos() {
		tok++
		_ = PullMasterStereoTimedCABIForTest(bufL, bufR, tok)
	}
	// Now Master has 0 frames available while Stream 1 still has frames; pull an underrun cycle:
	tok++
	gotUnderM := PullMasterStereoTimedCABIForTest(bufL, bufR, tok)
	_ = PullStreamMonoTimedCABIForTest(1, bufM, tok)
	if gotUnderM != 0 {
		out1.Close()
		t.Fatalf("expected Master underrun (got 0), got %d", gotUnderM)
	}
	// Also test the opposite disturbance: advance Stream 1's read cursor 256 frames ahead of Master
	// (simulating Stream having consumed an extra period during a Master underrun before our fix!):
	out1.pump.Step()
	sr1.SetReadPos(sr1.ReadPos() + 256)
	// Pull recovery cycles and verify exact non-zero sample lockstep!
	for range 4 {
		tok++
		_ = PullMasterStereoTimedCABIForTest(bufL, bufR, tok)
		_ = PullStreamMonoTimedCABIForTest(1, bufM, tok)
		out1.pump.Step()
	}
	for i := 0; i < 256; i++ {
		if bufL[i] == 0 || bufM[i] == 0 || bufM[i] != bufL[i] {
			out1.Close()
			t.Fatalf("Apple #1: post-underrun stream stayed offset at sample %d: stream=%v master=%v!", i, bufM[i], bufL[i])
		}
	}
	_ = out1.Close()

	// 2. Apple #2: A stream ring created via PublishEmitters MID-CYCLE (after Master already
	// pulled that cycle's 256 frames, while the consumer is actively pulling) MUST NOT stay
	// one period short / ahead of Master!
	clearPendingOutputFormatForTest()
	out2 := New()
	if err := out2.Start(stampedRend, output.Config{SampleRate: 48000, PeriodFrames: 256, SystemSpatialized: true}); err != nil {
		out2.Close()
		t.Fatal(err)
	}
	for range 12 {
		tok++
		_ = PullMasterStereoTimedCABIForTest(bufL, bufR, tok)
		out2.pump.Step()
	}
	// Begin IO cycle `tok`: Master pulls FIRST (advancing mr.ReadPos by 256):
	tok++
	_ = PullMasterStereoTimedCABIForTest(bufL, bufR, tok)
	// Mid-cycle: control thread creates Stream 2 via PublishEmitters while consumer is mid-cycle!
	out2.PublishEmitters([]EmitterState{{Pos: [3]float32{1, 0, -2}, Gain: 1, RefDist: 1, MaxDist: 50, Rolloff: 1, StreamID: 2}})
	// Consumer immediately pulls Stream 2 in the SAME IO cycle `tok`:
	_ = PullStreamMonoTimedCABIForTest(2, bufM, tok)
	// Advance 12 cycles past Stream 2's initial zero prefill so both Master and Stream 2 read live stamped audio:
	for range 12 {
		out2.pump.Step()
		tok++
		_ = PullMasterStereoTimedCABIForTest(bufL, bufR, tok)
		_ = PullStreamMonoTimedCABIForTest(2, bufM, tok)
	}
	for i := 0; i < 256; i++ {
		if bufL[i] == 0 || bufM[i] == 0 || bufM[i] != bufL[i] {
			out2.Close()
			t.Fatalf("Apple #2: stream created mid-cycle stayed offset at sample %d: stream=%v master=%v!", i, bufM[i], bufL[i])
		}
	}
	_ = out2.Close()

	// 3. Apple #3: Underrun-earned render-ahead headroom MUST survive a sample-rate change
	// followed by Swift's routine second same-rate SetOutputFormat call!
	clearPendingOutputFormatForTest()
	out3 := New()
	if err := out3.Start(sine48kRenderer{}, output.Config{SampleRate: 48000, PeriodFrames: 256}); err != nil {
		out3.Close()
		t.Fatal(err)
	}
	mr3 := out3.MasterRingForTest()
	bigL := make([]float32, 4096)
	bigR := make([]float32, 4096)
	// Force underruns at 48 kHz so AdaptiveDepth grows well above initial 1,920 frames (to >= 4,320):
	for range 3 {
		_ = mr3.ReadPlanarStereoForTest(bigL, bigR)
		out3.pump.Step()
	}
	grown48k := out3.pump.TargetDepthFrames()
	if grown48k < 4000 {
		out3.Close()
		t.Fatalf("expected underrun growth >= 4000 frames at 48 kHz, got %d", grown48k)
	}
	// First report: switch to 44.1 kHz (~4,410 frames):
	out3.SetOutputFormat(44100, 256)
	afterRateSwitch := out3.pump.TargetDepthFrames()
	if afterRateSwitch < 3600 {
		out3.Close()
		t.Fatalf("expected scaled headroom >= 3600 at 44.1 kHz, got %d", afterRateSwitch)
	}
	// Routine second report at the SAME 44.1 kHz rate (triggers ReconfigurePeriod):
	out3.SetOutputFormat(44100, 256)
	afterSecondReport := out3.pump.TargetDepthFrames()
	if afterSecondReport != afterRateSwitch {
		out3.Close()
		t.Fatalf("Apple #3: routine second 44.1 kHz format report discarded underrun headroom (%d -> %d)!",
			afterRateSwitch, afterSecondReport)
	}
	_ = out3.Close()

	// 4. Apple #4: Output.Start MUST honor Config.PeriodFrames (both 2048 without underrunning
	// and 256 without inflating to 512) when no hardware format has been reported!
	clearPendingOutputFormatForTest()
	out4 := New()
	if err := out4.Start(sine48kRenderer{}, output.Config{SampleRate: 48000, PeriodFrames: 2048}); err != nil {
		out4.Close()
		t.Fatal(err)
	}
	if depth2048 := out4.pump.TargetDepthFrames(); depth2048 < 4096 {
		out4.Close()
		t.Fatalf("Apple #4: Start(PeriodFrames: 2048) prefilled only %d frames (want >= 4096 = 2*2048)!", depth2048)
	}
	l2048 := make([]float32, 2048)
	r2048 := make([]float32, 2048)
	if got := PullMasterStereoCABIForTest(l2048, r2048); got != 2048 || MasterUnderrunsCABIForTest() != 0 {
		out4.Close()
		t.Fatalf("Apple #4: 2,048-frame host underran on first pull (got=%d underruns=%d)!", got, MasterUnderrunsCABIForTest())
	}
	if err := out4.Stop(); err != nil {
		out4.Close()
		t.Fatal(err)
	}
	// Re-start the SAME Output with PeriodFrames: 256 and RenderAhead: 20 ms (960 frames;
	// if maxSlice stayed stuck at 512 or 2048, depth would be >= 1024 or 4096 instead of 960!):
	if err := out4.Start(sine48kRenderer{}, output.Config{
		SampleRate:     48000,
		PeriodFrames:   256,
		RenderAhead:    20 * time.Millisecond,
		MinRenderAhead: 15 * time.Millisecond,
	}); err != nil {
		out4.Close()
		t.Fatal(err)
	}
	if depth256 := out4.pump.TargetDepthFrames(); depth256 != 960 {
		out4.Close()
		t.Fatalf("Apple #4: Start(PeriodFrames: 256, RenderAhead: 20ms) gave depth=%d, want 960!", depth256)
	}
	_ = out4.Close()

	// 5. Apple Stream ABI: Stream reader pulled BEFORE Master with timed cycle tokens
	// MUST stay sample-aligned with Master on both initial and late-attached streams,
	// while untimed (cycleToken == 0) is rejected with 0 frames and zeroed output!
	clearPendingOutputFormatForTest()
	out5 := New()
	if err := out5.Start(stampedRend, output.Config{SampleRate: 48000, PeriodFrames: 256, SystemSpatialized: true}); err != nil {
		out5.Close()
		t.Fatal(err)
	}
	out5.PublishEmitters([]EmitterState{{Pos: [3]float32{0, 0, -2}, Gain: 1, RefDist: 1, MaxDist: 50, Rolloff: 1, StreamID: 1}})
	for i := range bufM {
		bufM[i] = 1.0
	}
	if gotZero := PullStreamMonoTimedCABIForTest(1, bufM, 0); gotZero != 0 || bufM[0] != 0 || bufM[255] != 0 {
		out5.Close()
		t.Fatalf("expected cycleToken=0 to return 0 and silence, got %d (m[0]=%v)", gotZero, bufM[0])
	}
	var out5Tok uint64 = 800000
	for range 12 {
		out5Tok++
		_ = PullStreamMonoTimedCABIForTest(1, bufM, out5Tok)
		_ = PullMasterStereoTimedCABIForTest(bufL, bufR, out5Tok)
		out5.pump.Step()
	}
	// Attach Stream 2 after Cycle 12 and ALSO pull Stream 2 BEFORE Master!
	out5.PublishEmitters([]EmitterState{
		{Pos: [3]float32{0, 0, -2}, Gain: 1, RefDist: 1, MaxDist: 50, Rolloff: 1, StreamID: 1},
		{Pos: [3]float32{1, 0, -2}, Gain: 1, RefDist: 1, MaxDist: 50, Rolloff: 1, StreamID: 2},
	})
	bufM2 := make([]float32, 256)
	for range 12 {
		out5Tok++
		_ = PullStreamMonoTimedCABIForTest(1, bufM, out5Tok)
		_ = PullStreamMonoTimedCABIForTest(2, bufM2, out5Tok)
		_ = PullMasterStereoTimedCABIForTest(bufL, bufR, out5Tok)
		out5.pump.Step()
	}
	for i := 0; i < 256; i++ {
		if bufL[i] == 0 || bufM[i] != bufL[i] || bufM2[i] != bufL[i] {
			out5.Close()
			t.Fatalf("Apple Timed S->M pull offset at %d: s1=%v s2=%v master=%v!",
				i, bufM[i], bufM2[i], bufL[i])
		}
	}
	_ = out5.Close()

	// 6. Pump Nit 4 (pump.go:706): FinishPrefill after a clamped far-future ReportPlayed
	// MUST republish the exact clamped clock anchor without jumping NowFrames!
	clearPendingOutputFormatForTest()
	out6 := New()
	if err := out6.Start(sine48kRenderer{}, output.Config{SampleRate: 48000, PeriodFrames: 512}); err != nil {
		out6.Close()
		t.Fatal(err)
	}
	out6.SetOutputLatency(0)
	l512 := make([]float32, 512)
	r512 := make([]float32, 512)
	for range 5 {
		out6.pump.Step()
		_ = PullMasterStereoCABIForTest(l512, r512)
	}
	out6.mu.Lock()
	num6, den6 := uint64(out6.tbNumer), uint64(out6.tbDenom)
	out6.mu.Unlock()
	plus500msMach := (uint64(500*time.Millisecond) * den6) / max(num6, 1) // > 80ms maxLead => clampedLead = true!
	out6.ReportPlayed(2048, MachNowForTest()+plus500msMach)
	before6 := out6.Clock().Snapshot().NowFrames
	// Trigger FinishPrefill via same-rate period change:
	out6.SetOutputFormat(48000, 1024)
	after6 := out6.Clock().Snapshot().NowFrames
	var diff6 uint64
	if after6 > before6 {
		diff6 = after6 - before6
	} else {
		diff6 = before6 - after6
	}
	if diff6 > 96 { // < 2 ms elapsed vs 80 ms = 3,840-frame jump if un-clamped anchor was republished!
		out6.Close()
		t.Fatalf("Pump Nit 4: FinishPrefill after clamped report jumped NowFrames by %d (%d -> %d)!",
			diff6, before6, after6)
	}
	_ = out6.Close()
}

func TestAppleFindingsRound12(t *testing.T) {
	// 1. Apple #1 (pump.go:437, 506; apple_cabi.c:528):
	// 48 kHz engine -> 44.1 kHz device: a stream added after Master has rendered (and after a
	// stalled-stream reset) MUST phase-lock its MonoResampler to Master's StereoResampler with
	// ZERO 1-sample crackles/discontinuities across 3.0 seconds of continuous sine audio!
	clearPendingOutputFormatForTest()
	const sineFreq = 440.0
	sineStreamRend := &appleCallbackHookRenderer{
		renderFn: func(start uint64, left, right []float32) {
			for i := range left {
				ph := 2.0 * math.Pi * sineFreq * float64(start+uint64(i)) / 48000.0
				v := float32(0.5 * math.Sin(ph))
				left[i] = v
				right[i] = v
			}
		},
		streamFn: func(_ ntaudio.StreamID, start uint64, mono []float32) {
			for i := range mono {
				ph := 2.0 * math.Pi * sineFreq * float64(start+uint64(i)) / 48000.0
				mono[i] = float32(0.5 * math.Sin(ph))
			}
		},
	}

	out1 := New()
	out1.SetOutputFormat(44100, 256)
	if err := out1.Start(sineStreamRend, output.Config{SampleRate: 44100, PeriodFrames: 256, SystemSpatialized: true}); err != nil {
		out1.Close()
		t.Fatal(err)
	}
	l256 := make([]float32, 256)
	r256 := make([]float32, 256)
	m256 := make([]float32, 256)
	var tok uint64 = 90000

	// Advance Master alone for 16 cycles at 44.1 kHz so Master's StereoResampler is primed with non-zero fractional pos:
	for range 16 {
		tok++
		_ = PullMasterStereoTimedCABIForTest(l256, r256, tok)
		out1.pump.Step()
	}

	// Attach Stream 1 dynamically (exercises pump.go:437 SyncPhaseFrom):
	out1.PublishEmitters([]EmitterState{{Pos: [3]float32{0, 0, -2}, Gain: 1, RefDist: 1, MaxDist: 50, Rolloff: 1, StreamID: 1}})
	_ = out1.ActivateStreamRing(1)

	// Max adjacent-sample slope of 0.5 * sin(2*pi*440*t) at 44.1 kHz is 0.5 * 2*pi*440/44100 = 0.03134;
	// allow 0.040 margin (any dropped sample or inserted zero mid-sine causes up to 0.062..0.500 jump!).
	const maxAllowedStep = 0.042
	checkSmoothSine := func(label string, cycles int) {
		t.Helper()
		seenSignal := false
		var prev float32
		discontinuities := 0
		var worstStep float64
		for c := 0; c < cycles; c++ {
			out1.pump.Step()
			tok++
			_ = PullMasterStereoTimedCABIForTest(l256, r256, tok)
			_ = PullStreamMonoTimedCABIForTest(1, m256, tok)
			for i := 0; i < 256; i++ {
				s := m256[i]
				if !seenSignal {
					if math.Abs(float64(s)) > 1e-4 {
						seenSignal = true
						prev = s
					}
					continue
				}
				step := math.Abs(float64(s - prev))
				if step > maxAllowedStep {
					discontinuities++
					if step > worstStep {
						worstStep = step
					}
				}
				prev = s
			}
		}
		if !seenSignal {
			out1.Close()
			t.Fatalf("Apple #1 (%s): stream remained silent!", label)
		}
		if discontinuities != 0 {
			out1.Close()
			t.Fatalf("Apple #1 (%s): detected %d crackle discontinuities across %d cycles (worst step=%.5f > %.5f)!",
				label, discontinuities, cycles, worstStep, maxAllowedStep)
		}
	}

	// 520 cycles * 256 / 44100 = 3.02 seconds (~200 discontinuities before fix!):
	checkSmoothSine("dynamic attach 48k->44.1k", 520)

	// Now detach/stop pulling Stream 1 until it stalls (> 3/4 ring capacity), then re-activate
	// to exercise pump.go:506 stalled-stream resampler Reset + SyncPhaseFrom!
	sr1 := out1.EnsureStreamRing(1)
	sr1.Reset() // ReadPos=0 while pump renders >50,000 frames -> triggers st.stalled = true
	for range 260 {
		tok++
		_ = PullMasterStereoTimedCABIForTest(l256, r256, tok)
		out1.pump.Step()
	}
	_ = out1.ActivateStreamRing(1)
	checkSmoothSine("stalled reset attach 48k->44.1k", 260)
	_ = out1.Close()

	// 2. Apple #2 (apple_cabi.c:105, 233, 244, 483):
	// Untimed readers (cycle_token == 0): newly attached streams (mid-cycle, between-cycles, and
	// delayed first pull) in BOTH Master->Stream and Stream->Master orders MUST have 0 period offset!
	stampedRend := &appleCallbackHookRenderer{
		renderFn: func(start uint64, left, right []float32) {
			for i := range left {
				v := float32(int(((start+uint64(i))/32)&0x3FF)+1) * (1.0 / 1024.0)
				left[i] = v
				right[i] = v
			}
		},
		streamFn: func(_ ntaudio.StreamID, start uint64, mono []float32) {
			for i := range mono {
				mono[i] = float32(int(((start+uint64(i))/32)&0x3FF)+1) * (1.0 / 1024.0)
			}
		},
	}

	// (2a) Master->Stream timed with mid-cycle attach:
	clearPendingOutputFormatForTest()
	out2a := New()
	if err := out2a.Start(stampedRend, output.Config{SampleRate: 48000, PeriodFrames: 256, SystemSpatialized: true}); err != nil {
		out2a.Close()
		t.Fatal(err)
	}
	m2Buf := make([]float32, 256)
	var tok2a uint64 = 900000
	for range 6 {
		tok2a++
		_ = PullMasterStereoTimedCABIForTest(l256, r256, tok2a)
		out2a.pump.Step()
	}
	// Mid-cycle 7: Master pulls first, then Stream 1 is attached via ActivateStreamRing and pulls in Cycle 7!
	tok2a++
	_ = PullMasterStereoTimedCABIForTest(l256, r256, tok2a)
	_ = out2a.ActivateStreamRing(1)
	_ = PullStreamMonoTimedCABIForTest(1, m256, tok2a)
	out2a.pump.Step()
	// Mid-cycle 8: Master pulls first, then Stream 2 is attached via PublishEmitters and pulls in Cycle 8!
	tok2a++
	_ = PullMasterStereoTimedCABIForTest(l256, r256, tok2a)
	out2a.PublishEmitters([]EmitterState{
		{Pos: [3]float32{0, 0, -2}, Gain: 1, RefDist: 1, MaxDist: 50, Rolloff: 1, StreamID: 1},
		{Pos: [3]float32{1, 0, -2}, Gain: 1, RefDist: 1, MaxDist: 50, Rolloff: 1, StreamID: 2},
	})
	_ = PullStreamMonoTimedCABIForTest(1, m256, tok2a)
	_ = PullStreamMonoTimedCABIForTest(2, m2Buf, tok2a)
	out2a.pump.Step()
	for range 12 {
		tok2a++
		_ = PullMasterStereoTimedCABIForTest(l256, r256, tok2a)
		_ = PullStreamMonoTimedCABIForTest(1, m256, tok2a)
		_ = PullStreamMonoTimedCABIForTest(2, m2Buf, tok2a)
		out2a.pump.Step()
	}
	for i := 0; i < 256; i++ {
		if l256[i] == 0 || m256[i] != l256[i] || m2Buf[i] != l256[i] {
			out2a.Close()
			t.Fatalf("Apple #2a (timed M->S mid-cycle attach): offset at %d: s1=%v s2=%v master=%v!",
				i, m256[i], m2Buf[i], l256[i])
		}
	}
	_ = out2a.Close()

	// (2b) Stream->Master timed with mid-cycle attach AND delayed first pull:
	clearPendingOutputFormatForTest()
	out2b := New()
	if err := out2b.Start(stampedRend, output.Config{SampleRate: 48000, PeriodFrames: 256, SystemSpatialized: true}); err != nil {
		out2b.Close()
		t.Fatal(err)
	}
	_ = out2b.EnsureStreamRing(1)
	_ = out2b.EnsureStreamRing(3) // Stream 3 registered at cycle 0, NOT pulled until cycle 7!
	var tok2b uint64 = 910000
	for range 6 {
		tok2b++
		_ = PullStreamMonoTimedCABIForTest(1, m256, tok2b)
		_ = PullMasterStereoTimedCABIForTest(l256, r256, tok2b)
		out2b.pump.Step()
	}
	// Mid-cycle 7: Stream 1 pulls, then Stream 2 is attached BEFORE Master pulls Cycle 7!
	tok2b++
	_ = PullStreamMonoTimedCABIForTest(1, m256, tok2b)
	_ = out2b.ActivateStreamRing(2)
	_ = PullMasterStereoTimedCABIForTest(l256, r256, tok2b)
	out2b.pump.Step()
	m3Buf := make([]float32, 256)
	for range 12 {
		tok2b++
		_ = PullStreamMonoTimedCABIForTest(1, m256, tok2b)
		_ = PullStreamMonoTimedCABIForTest(2, m2Buf, tok2b)
		_ = PullStreamMonoTimedCABIForTest(3, m3Buf, tok2b)
		_ = PullMasterStereoTimedCABIForTest(l256, r256, tok2b)
		out2b.pump.Step()
	}
	for i := 0; i < 256; i++ {
		if l256[i] == 0 || m256[i] != l256[i] || m2Buf[i] != l256[i] || m3Buf[i] != l256[i] {
			out2b.Close()
			t.Fatalf("Apple #2b (timed S->M mid-cycle & delayed attach): offset at %d: s1=%v s2=%v s3=%v master=%v!",
				i, m256[i], m2Buf[i], m3Buf[i], l256[i])
		}
	}
	_ = out2b.Close()

	// 3. Apple #3 (pump/depth.go:146):
	// After underrun growth to 2,880 frames, a temporary large IO period (2,400 -> 4,800 depth)
	// MUST return immediately to 2,880 (not stay inflated at 4,800!) when period returns to 256!
	clearPendingOutputFormatForTest()
	out3 := New()
	if err := out3.Start(sine48kRenderer{}, output.Config{SampleRate: 48000, PeriodFrames: 256}); err != nil {
		out3.Close()
		t.Fatal(err)
	}
	// Trigger exactly 1 underrun so 1,920 grows by +50% to 2,880:
	drain4kL := make([]float32, 4096)
	drain4kR := make([]float32, 4096)
	_ = PullMasterStereoCABIForTest(drain4kL, drain4kR)
	out3.pump.Step()
	if got := out3.pump.TargetDepthFrames(); got != 2880 {
		out3.Close()
		t.Fatalf("Apple #3: expected 2880 depth after 1 underrun, got %d", got)
	}
	out3.SetOutputFormat(48000, 2400)
	if got := out3.pump.TargetDepthFrames(); got != 4800 {
		out3.Close()
		t.Fatalf("Apple #3: expected 4800 depth at temporary period=2400, got %d", got)
	}
	out3.SetOutputFormat(48000, 256)
	if got := out3.pump.TargetDepthFrames(); got != 2880 {
		out3.Close()
		t.Fatalf("Apple #3: depth stayed inflated at %d after temporary period shrank back to 256 (want 2880)!", got)
	}
	_ = out3.Close()

	// 4. Surviving Mutant Guards (6 gaps):

	// (4a) Master-take cap (apple_cabi.c:521): when Master underruns mid-cycle (taking 100 < 256 frames)
	// and Pump.Step() refills both rings BEFORE Stream pulls with the same cycleToken, Stream MUST cap
	// its take to 100 frames so both stay aligned on the very next cycle without a jump!
	clearPendingOutputFormatForTest()
	outM1 := New()
	if err := outM1.Start(stampedRend, output.Config{SampleRate: 48000, PeriodFrames: 256, SystemSpatialized: true}); err != nil {
		outM1.Close()
		t.Fatal(err)
	}
	srM1 := outM1.EnsureStreamRing(1)
	mrM1 := outM1.MasterRingForTest()
	// Leave exactly 100 frames buffered in both Master and Stream:
	wpM1 := mrM1.WritePos()
	mrM1.SetReadPos(wpM1 - 100)
	srM1.SetReadPos(srM1.WritePos() - 100)
	tok++
	gotMasterM1 := PullMasterStereoTimedCABIForTest(l256, r256, tok)
	if gotMasterM1 != 100 {
		outM1.Close()
		t.Fatalf("Mutant 4a setup: expected partial Master take 100, got %d", gotMasterM1)
	}
	// Pump steps right between Master and Stream in the SAME cycle tok:
	outM1.pump.Step()
	srReadBefore := srM1.ReadPos()
	gotStreamM1 := PullStreamMonoTimedCABIForTest(1, m256, tok)
	srAdvanced := srM1.ReadPos() - srReadBefore
	if gotStreamM1 != 100 || srAdvanced != 100 {
		outM1.Close()
		t.Fatalf("Mutant 4a (master-take cap): Stream delivered=%d advanced=%d, want 100 to match Master!",
			gotStreamM1, srAdvanced)
	}
	_ = outM1.Close()

	// (4b) Atomic write commit (apple.go:906): under concurrent Pump.Step() and steady-state timed pulls
	// with 8 streams, Stream 8 MUST NEVER suffer a 256-frame zero glitch from seeing mr_w ahead of sr_w!
	clearPendingOutputFormatForTest()
	constNonZeroRend := &appleCallbackHookRenderer{
		renderFn: func(_ uint64, left, right []float32) {
			for i := range left {
				left[i] = 0.25
				right[i] = 0.25
			}
		},
		streamFn: func(_ ntaudio.StreamID, _ uint64, mono []float32) {
			for i := range mono {
				mono[i] = 0.25
			}
		},
	}
	outM2 := New()
	if err := outM2.Start(constNonZeroRend, output.Config{
		SampleRate:        48000,
		PeriodFrames:      256,
		RenderAhead:       80 * time.Millisecond,
		MinRenderAhead:    80 * time.Millisecond,
		MaxRenderAhead:    160 * time.Millisecond,
		SystemSpatialized: true,
	}); err != nil {
		outM2.Close()
		t.Fatal(err)
	}
	var ems8 []EmitterState
	for id := uint32(1); id <= 8; id++ {
		ems8 = append(ems8, EmitterState{Pos: [3]float32{0, 0, -2}, Gain: 1, RefDist: 1, MaxDist: 50, Rolloff: 1, StreamID: id})
	}
	outM2.PublishEmitters(ems8)
	// Drain initial prefill silence on all 8 streams so steady-state 0.25 samples fill the rings:
	for range 24 {
		outM2.pump.Step()
		tok++
		_ = PullMasterStereoTimedCABIForTest(l256, r256, tok)
		for id := ntaudio.StreamID(1); id <= 8; id++ {
			_ = PullStreamMonoTimedCABIForTest(id, m256, tok)
		}
	}
	var stopPumpM2 atomic.Bool
	pumpDoneM2 := make(chan struct{})
	go func() {
		defer close(pumpDoneM2)
		for !stopPumpM2.Load() {
			outM2.pump.Step()
			runtime.Gosched()
		}
	}()
	glitchZeros := 0
	for range 600 {
		tok++
		_ = PullMasterStereoTimedCABIForTest(l256, r256, tok)
		_ = PullStreamMonoTimedCABIForTest(8, m256, tok)
		for i := 0; i < 256; i++ {
			if m256[i] == 0 {
				glitchZeros++
			}
		}
		// Keep ring well above empty by letting pump refill whenever depth dips below 1,024:
		for outM2.MasterRingForTest().WritePos()-outM2.MasterRingForTest().ReadPos() < 1024 {
			outM2.pump.Step()
		}
	}
	stopPumpM2.Store(true)
	<-pumpDoneM2
	if glitchZeros != 0 {
		outM2.Close()
		t.Fatalf("Mutant 4b (atomic write commit): Stream 8 suffered %d zero-glitch samples under concurrent pumping!", glitchZeros)
	}
	_ = outM2.Close()

	// (4c) Ring-epoch switch between Master->Stream and Stream->Master timed orders:
	clearPendingOutputFormatForTest()
	outM3 := New()
	if err := outM3.Start(stampedRend, output.Config{SampleRate: 48000, PeriodFrames: 256, SystemSpatialized: true}); err != nil {
		outM3.Close()
		t.Fatal(err)
	}
	_ = outM3.EnsureStreamRing(1)
	var tokM3 uint64 = 920000
	for range 6 {
		tokM3++
		_ = PullMasterStereoTimedCABIForTest(l256, r256, tokM3)
		_ = PullStreamMonoTimedCABIForTest(1, m256, tokM3)
		outM3.pump.Step()
	}
	for range 8 {
		tokM3++
		_ = PullStreamMonoTimedCABIForTest(1, m256, tokM3)
		_ = PullMasterStereoTimedCABIForTest(l256, r256, tokM3)
		outM3.pump.Step()
	}
	for i := 0; i < 256; i++ {
		if l256[i] == 0 || m256[i] != l256[i] {
			outM3.Close()
			t.Fatalf("Mutant 4c (timed order switch): S->M offset at %d: stream=%v master=%v!",
				i, m256[i], l256[i])
		}
	}
	_ = outM3.Close()

	// (4d) ReportPlayedAt ordering guards (pump.go:540 & 553): out-of-order smaller ringReadFrames
	// and out-of-order smaller elapsed timestamps MUST be discarded!
	clearPendingOutputFormatForTest()
	outM4 := New()
	if err := outM4.Start(sine48kRenderer{}, output.Config{SampleRate: 48000, PeriodFrames: 256}); err != nil {
		outM4.Close()
		t.Fatal(err)
	}
	outM4.SetOutputLatency(0)
	for range 10 {
		outM4.pump.Step()
		_ = PullMasterStereoCABIForTest(l256, r256)
	}
	outM4.mu.Lock()
	num4, den4 := uint64(outM4.tbNumer), uint64(outM4.tbDenom)
	outM4.mu.Unlock()
	nowMach4 := MachNowForTest()
	relMach := func(ms int) uint64 {
		return nowMach4 + (uint64(time.Duration(ms)*time.Millisecond)*den4)/max(num4, 1)
	}
	// Report 2048 frames at now+2ms:
	outM4.ReportPlayed(2048, relMach(2))
	if got := outM4.Clock().PlayedFrames(); got != 2048 {
		outM4.Close()
		t.Fatalf("Mutant 4d setup: expected PlayedFrames=2048, got %d", got)
	}
	// Out-of-order smaller frames (1024 < 2048) with future hostTime (now+40ms) MUST be rejected
	// (pump.go:540) without poisoning lastReportElapsed:
	outM4.ReportPlayed(1024, relMach(40))
	// Genuine subsequent report (2304 frames at now+10ms) MUST be accepted:
	outM4.ReportPlayed(2304, relMach(10))
	if got := outM4.Clock().PlayedFrames(); got != 2304 {
		outM4.Close()
		t.Fatalf("Mutant 4d (frames ordering guard): stale frames=1024 poisoned lastReportElapsed; PlayedFrames=%d, want 2304!", got)
	}
	// Out-of-order earlier hostTime (now+4ms < now+10ms) with larger frames (2560 > 2304) MUST be rejected (pump.go:553):
	outM4.ReportPlayed(2560, relMach(4))
	if got := outM4.Clock().PlayedFrames(); got != 2304 {
		outM4.Close()
		t.Fatalf("Mutant 4d (elapsed ordering guard): out-of-order earlier hostTime updated PlayedFrames to %d!", got)
	}
	_ = outM4.Close()

	// (4e) Stream silence prefill (pump.go:449): attaching a new stream ring while Master is buffered
	// MUST immediately prefill silence to Master's buffered depth BEFORE the next Pump.Step()!
	clearPendingOutputFormatForTest()
	outM5 := New()
	if err := outM5.Start(sine48kRenderer{}, output.Config{SampleRate: 48000, PeriodFrames: 256, SystemSpatialized: true}); err != nil {
		outM5.Close()
		t.Fatal(err)
	}
	srM5 := outM5.EnsureStreamRing(1)
	if srM5.WritePos() == 0 {
		outM5.Close()
		t.Fatal("Mutant 4e (stream silence prefill): newly attached stream ring had WritePos==0 before Pump.Step()!")
	}
	tok++
	_ = PullMasterStereoTimedCABIForTest(l256, r256, tok)
	_ = PullStreamMonoTimedCABIForTest(1, m256, tok)
	if u := StreamUnderrunsCABIForTest(1); u != 0 {
		outM5.Close()
		t.Fatalf("Mutant 4e (stream silence prefill): immediate pull underran (%d)!", u)
	}
	_ = outM5.Close()

	// (4f) C reader guard (apple_cabi.c:266): Output.Stop() MUST wait until all active C readers exit
	// before returning and allowing Close() to free C ring memory!
	clearPendingOutputFormatForTest()
	outM6 := New()
	if err := outM6.Start(sine48kRenderer{}, output.Config{SampleRate: 48000, PeriodFrames: 256}); err != nil {
		outM6.Close()
		t.Fatal(err)
	}
	EnterCReaderForTest()
	stopFinished := make(chan error, 1)
	go func() {
		stopFinished <- outM6.Stop()
	}()
	select {
	case err := <-stopFinished:
		ExitCReaderForTest()
		outM6.Close()
		t.Fatalf("Mutant 4f (C reader guard): Output.Stop() returned (%v) while an active C reader was still inside CABI!", err)
	case <-time.After(15 * time.Millisecond):
		// Expected: blocked in ntaudio_internal_wait_readers!
	}
	ExitCReaderForTest()
	select {
	case err := <-stopFinished:
		if err != nil {
			outM6.Close()
			t.Fatalf("Mutant 4f: Stop returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		outM6.Close()
		t.Fatal("Mutant 4f: Stop did not unblock after ExitCReaderForTest!")
	}
	_ = outM6.Close()
}

type hookCallbackRenderer struct {
	onReset func()
}

func (r hookCallbackRenderer) Render(_ uint64, dstL, dstR []float32) {
	for i := range dstL {
		dstL[i] = 0.25
		dstR[i] = 0.25
	}
}

func (r hookCallbackRenderer) RenderStream(_ ntaudio.StreamID, _ uint64, dstMono []float32) {
	clear(dstMono)
}

func (r hookCallbackRenderer) ResetSession() {
	if r.onReset != nil {
		r.onReset()
	}
}

func TestAppleRound14InterruptionScopingStartRaceAndFormatDepth(t *testing.T) {
	defer ResetPendingOutputFormatForTest()
	ResetPendingOutputFormatForTest()

	drainL := make([]float32, 256)
	drainR := make([]float32, 256)

	// 1. Interruption scoping on non-global Output (apple.go:1790, 1802):
	// Calling HandleInterruption(true) on a superseded non-global Output MUST NOT pause the
	// active globalOutput or poison globalInterrupted for a subsequent Output; and calling
	// HandleInterruption(false) on that non-global Output MUST NOT clear globalInterrupted!
	outOld := New()
	defer outOld.Close()
	if err := outOld.Start(sine48kRenderer{}, output.Config{SampleRate: 48000, RenderAhead: 20 * time.Millisecond}); err != nil {
		t.Fatal(err)
	}
	outCur := New()
	defer outCur.Close()
	if err := outCur.Start(sine48kRenderer{}, output.Config{SampleRate: 48000, RenderAhead: 20 * time.Millisecond}); err != nil {
		t.Fatal(err)
	}
	if GetGlobalOutput() != outCur {
		t.Fatal("expected outCur to be globalOutput")
	}

	outOld.HandleInterruption(true)
	// outCur MUST continue pumping unpaused:
	for range 12 {
		_ = PullMasterStereoCABIForTest(drainL, drainR)
		time.Sleep(3 * time.Millisecond)
	}
	if got := PullMasterStereoCABIForTest(drainL, drainR); got == 0 {
		t.Fatal("non-global outOld.HandleInterruption(true) paused active globalOutput!")
	}
	// Closing outCur and starting outNext MUST NOT inherit globalInterrupted from outOld:
	_ = outCur.Close()
	outNext := New()
	defer outNext.Close()
	if err := outNext.Start(sine48kRenderer{}, output.Config{SampleRate: 48000, RenderAhead: 20 * time.Millisecond}); err != nil {
		t.Fatal(err)
	}
	for range 12 {
		_ = PullMasterStereoCABIForTest(drainL, drainR)
		time.Sleep(3 * time.Millisecond)
	}
	if got := PullMasterStereoCABIForTest(drainL, drainR); got == 0 {
		t.Fatal("non-global outOld.HandleInterruption(true) poisoned globalInterrupted for next Output!")
	}

	// Now interrupt global outNext, then call outOld.HandleInterruption(false):
	// globalInterrupted MUST remain true!
	ReportInterruptionCABIForTest(true)
	outOld.HandleInterruption(false)
	_ = outNext.Close()
	outAfter := New()
	defer outAfter.Close()
	if err := outAfter.Start(sine48kRenderer{}, output.Config{SampleRate: 48000, RenderAhead: 20 * time.Millisecond}); err != nil {
		t.Fatal(err)
	}
	for range 16 {
		_ = PullMasterStereoCABIForTest(drainL, drainR)
		time.Sleep(3 * time.Millisecond)
	}
	if got := PullMasterStereoCABIForTest(drainL, drainR); got != 0 {
		t.Fatalf("non-global outOld.HandleInterruption(false) cleared globalInterrupted! got %d frames while interrupted", got)
	}
	ReportInterruptionCABIForTest(false)
	_ = outAfter.Close()
	_ = outOld.Close()
	ResetPendingOutputFormatForTest()

	// 2. Re-pause check after prefill / session hooks (apple.go:1001 & 1819):
	// (2a) An interruption arriving DURING Renderer.ResetSession() inside Start() (while o.starting == true)
	// MUST leave the newly started pump paused via p.SetPaused(curInt)!
	outRace := New()
	defer outRace.Close()
	if err := outRace.Start(hookCallbackRenderer{
		onReset: func() {
			ReportInterruptionCABIForTest(true)
		},
	}, output.Config{SampleRate: 48000, RenderAhead: 20 * time.Millisecond}); err != nil {
		t.Fatal(err)
	}
	for range 16 {
		_ = PullMasterStereoCABIForTest(drainL, drainR)
		time.Sleep(3 * time.Millisecond)
	}
	if got := PullMasterStereoCABIForTest(drainL, drainR); got != 0 {
		t.Fatalf("interruption arriving during Start ResetSession left pump unpaused! got %d frames", got)
	}
	ReportInterruptionCABIForTest(false)
	_ = outRace.Close()

	// (2b) Conversely, an active interruption ENDING during Renderer.ResetSession() inside Start()
	// MUST unpause the newly started pump via p.SetPaused(curInt == false)!
	ReportInterruptionCABIForTest(true)
	outUnpause := New()
	defer outUnpause.Close()
	if err := outUnpause.Start(hookCallbackRenderer{
		onReset: func() {
			ReportInterruptionCABIForTest(false)
		},
	}, output.Config{SampleRate: 48000, RenderAhead: 20 * time.Millisecond}); err != nil {
		t.Fatal(err)
	}
	for range 16 {
		_ = PullMasterStereoCABIForTest(drainL, drainR)
		time.Sleep(3 * time.Millisecond)
	}
	var resumedFrames uint32
	for range 8 {
		resumedFrames += PullMasterStereoCABIForTest(drainL, drainR)
		time.Sleep(3 * time.Millisecond)
	}
	if resumedFrames == 0 {
		t.Fatal("interruption ending during Start ResetSession left pump stuck paused!")
	}
	_ = outUnpause.Close()
	ResetPendingOutputFormatForTest()

	// 3. End-to-end Apple #1 (apple.go:1578 + depth.go:146):
	// Same-rate/same-period ReportOutputFormatCABIForTest(48000, 1024) after an underrun at period 1024
	// MUST preserve TargetDepthFrames == 4096!
	ReportOutputFormatCABIForTest(48000, 1024)
	outDepth := New()
	defer outDepth.Close()
	if err := outDepth.Start(sine48kRenderer{}, output.Config{
		SampleRate:   48000,
		PeriodFrames: 1024,
		RenderAhead:  40 * time.Millisecond,
	}); err != nil {
		t.Fatal(err)
	}
	outDepth.mu.Lock()
	pDepth := outDepth.pump
	mrDepth := outDepth.masterRing
	outDepth.mu.Unlock()
	if got := pDepth.TargetDepthFrames(); got != 2048 {
		t.Fatalf("initial Apple TargetDepthFrames at period=1024 = %d, want 2048", got)
	}
	// Drain ring completely + 1 extra pull to record 1 real C ring underrun:
	bigL := make([]float32, 1024)
	bigR := make([]float32, 1024)
	outDepth.HandleInterruption(true) // pause producer briefly to force clean consumer underrun? No, pause discounts underruns!
	_ = mrDepth
	// Pull faster than 2ms ticker to trigger >= 1 consumer underrun while unpaused:
	ReportInterruptionCABIForTest(false)
	for range 20 {
		_ = PullMasterStereoCABIForTest(bigL, bigR)
	}
	pDepth.Step()
	afterUnderrun := pDepth.TargetDepthFrames()
	if afterUnderrun < 4096 {
		t.Fatalf("expected TargetDepthFrames >= 4096 after underrun at period=1024, got %d", afterUnderrun)
	}
	// Same-rate, same-period route change format report from Swift:
	ReportOutputFormatCABIForTest(48000, 1024)
	if got := pDepth.TargetDepthFrames(); got != afterUnderrun {
		t.Fatalf("Apple #1: same-format ReportOutputFormatCABIForTest(48000, 1024) clamped TargetDepthFrames from %d down to %d!",
			afterUnderrun, got)
	}
	_ = outDepth.Close()
}

func TestCloseWaitsForCReaderBeforeFreeingMasterRing(t *testing.T) {
	o := New()
	if err := o.Start(sine48kRenderer{}, output.Config{SampleRate: 48000, PeriodFrames: 256}); err != nil {
		t.Fatal(err)
	}
	EnterCReaderForTest()
	done := make(chan error, 1)
	go func() { done <- o.Close() }()
	// Observe Close after it has unpublished the rings. Holding a C reader
	// across this transition must keep their backing memory alive.
	deadline := time.Now().Add(2 * time.Second)
	for {
		o.mu.Lock()
		closing, allocated := o.closed, o.masterRing != nil
		o.mu.Unlock()
		if closing {
			if !allocated {
				ExitCReaderForTest()
				t.Fatal("Close freed the master ring with an active C reader")
			}
			break
		}
		if time.Now().After(deadline) {
			ExitCReaderForTest()
			t.Fatal("Close did not unpublish the rings")
		}
		runtime.Gosched()
	}
	select {
	case err := <-done:
		ExitCReaderForTest()
		t.Fatalf("Close returned with an active C reader: %v", err)
	case <-time.After(15 * time.Millisecond):
	}
	ExitCReaderForTest()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not finish after the reader exited")
	}
}
