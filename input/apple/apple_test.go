// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

//go:build (darwin || ios) && cgo

package apple

import (
	"context"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"nimbleterminal.dev/ntaudio/input"
	"nimbleterminal.dev/ntaudio/source/pcm"
)

func TestAppleCaptureCABIRoundTripPauseResumeAndDownmix(t *testing.T) {
	var startCalls, pauseCalls, closeCalls int
	SetPlatformHooks(PlatformHooks{
		OnStart: func(_, _ int, _ bool) error {
			startCalls++
			return nil
		},
		OnPause: func() { pauseCalls++ },
		OnClose: func() { closeCalls++ },
	})
	defer SetPlatformHooks(PlatformHooks{})

	st, err := Open(context.Background(), input.Config{
		SampleRate: 48000,
		Channels:   1,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	if startCalls != 1 {
		t.Fatalf("startCalls = %d, want 1", startCalls)
	}

	// Write stereo samples into a mono capture ring via C ABI (verifies pure-C downmix + clamp):
	inStereo := make([]float32, 512*2)
	for i := 0; i < 512; i++ {
		v := float32(0.6 * math.Sin(2*math.Pi*440*float64(i)/48000.0))
		inStereo[i*2] = v
		inStereo[i*2+1] = v
	}
	wrote := WriteCABIInterleavedForTest(inStereo, 2)
	if wrote != 512 {
		t.Fatalf("wrote = %d, want 512", wrote)
	}

	out := make([]float32, 1024)
	got, err := st.ReadFloat32(out)
	if err != nil || got != 512 {
		t.Fatalf("ReadFloat32 = (%d, %v), want (512, nil)", got, err)
	}
	lv := st.Levels()
	if lv.PeakL < 0.55 || lv.CapturedFrames != 512 {
		t.Fatalf("unexpected levels: %+v", lv)
	}

	if err := st.Pause(); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if pauseCalls != 1 || st.State() != input.StatePaused {
		t.Fatalf("Pause state=%v pauseCalls=%d", st.State(), pauseCalls)
	}
	// Writes while paused are safely dropped by pure-C writer because ring is unpublished:
	if wPaused := WriteCABIInterleavedForTest(inStereo, 2); wPaused != 0 {
		t.Fatalf("expected 0 writes while paused, got %d", wPaused)
	}

	if err := st.Resume(context.Background()); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if startCalls != 2 || st.State() != input.StateLive {
		t.Fatalf("Resume state=%v startCalls=%d", st.State(), startCalls)
	}
	if wResumed := WriteCABIInterleavedForTest(inStereo[:256*2], 2); wResumed != 256 {
		t.Fatalf("expected 256 writes after Resume, got %d", wResumed)
	}

	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if closeCalls != 1 {
		t.Fatalf("closeCalls = %d, want 1", closeCalls)
	}
}

func TestAppleChannelMismatchOverrunCountAndConcurrentResume(t *testing.T) {
	// 1. Finding 7: mono Go Stream + stereo Swift set_format(48000, 2) + PipeToPCM must never panic,
	// and stereo Go Stream + mono Swift set_format(48000, 1) must preserve exact 440 Hz pitch!
	for _, tc := range []struct {
		streamCh int
		swiftCh  int
	}{
		{streamCh: 1, swiftCh: 2},
		{streamCh: 2, swiftCh: 1},
	} {
		st, err := Open(context.Background(), input.Config{
			SampleRate:   48000,
			Channels:     tc.streamCh,
			RingDuration: 200 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}
		// Simulate Swift NTAudioMicrophone reporting mismatched hardware channel count & 44.1kHz rate:
		ReportCaptureFormatForTest(44100, tc.swiftCh)
		if st.Channels() != tc.streamCh {
			t.Fatalf("Channels() mutated from %d to %d after set_format!", tc.streamCh, st.Channels())
		}
		if st.SampleRate() != 44100 {
			t.Fatalf("SampleRate() = %d, want 44100", st.SampleRate())
		}

		pcmSrc, err := pcm.New(pcm.Config{
			SampleRate:     48000,
			Channels:       2,
			EngineRate:     48000,
			JitterBuffer:   20 * time.Millisecond,
			BufferCapacity: 500 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}
		pipe, err := input.PipeToPCMWithOptions(st, pcmSrc, input.PipeOptions{
			PollInterval: time.Millisecond,
			ChunkFrames:  256,
		})
		if err != nil {
			t.Fatal(err)
		}

		const inFrames = 8820 // 200 ms @ 44.1 kHz
		inBuf := make([]float32, inFrames*tc.swiftCh)
		for i := 0; i < inFrames; i++ {
			v := float32(0.5 * math.Sin(2*math.Pi*440.0*float64(i)/44100.0))
			for c := 0; c < tc.swiftCh; c++ {
				inBuf[i*tc.swiftCh+c] = v
			}
		}
		WriteCABIInterleavedForTest(inBuf, tc.swiftCh)

		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) && pcmSrc.BufferedFrames() < 6000 {
			time.Sleep(2 * time.Millisecond)
		}
		outL := make([]float32, 4096)
		outR := make([]float32, 4096)
		pcmSrc.Render(0, outL, outR)

		// Verify zero-crossing frequency is ~440 Hz (not 220 Hz octave-down!):
		crossings := 0
		for i := 512; i < 4096; i++ {
			if outL[i-1] <= 0 && outL[i] > 0 {
				crossings++
			}
		}
		estHz := float64(crossings) * 48000.0 / float64(4096-512)
		if estHz < 420 || estHz > 460 {
			t.Fatalf("streamCh=%d swiftCh=%d: expected ~440 Hz, got %.1f Hz", tc.streamCh, tc.swiftCh, estHz)
		}

		_ = pipe.Close()
		_ = pcmSrc.Close()
		_ = st.Close()
	}

	// 2. Nit 1: exact overrun count when stereo->mono chunked write overflows full ring:
	stFull, err := Open(context.Background(), input.Config{
		SampleRate:   48000,
		Channels:     1,
		RingDuration: 20 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Fill ring completely:
	fill := make([]float32, 16384*2)
	firstWrote := WriteCABIInterleavedForTest(fill, 2)
	prevDrop := stFull.Levels().DroppedFrames
	// Now ring has 0 free frames; write 4,352 interleaved AND 4,352 planar stereo frames ->
	// BOTH must report exact 4,352 dropped frames (not 256!):
	extra := make([]float32, 4352*2)
	wrote2 := WriteCABIInterleavedForTest(extra, 2)
	afterDrop := stFull.Levels().DroppedFrames
	if firstWrote == 0 || wrote2 != 0 || afterDrop-prevDrop != 4352 {
		t.Fatalf("expected exact 4352 dropped frames on interleaved full ring, got delta=%d",
			afterDrop-prevDrop)
	}
	ch0 := make([]float32, 4352)
	ch1 := make([]float32, 4352)
	wrotePlanar := WriteCABIPlanarForTest(ch0, ch1)
	afterPlanarDrop := stFull.Levels().DroppedFrames
	if wrotePlanar != 0 || afterPlanarDrop-afterDrop != 4352 {
		t.Fatalf("Item 13: expected exact 4352 dropped frames on planar full ring, got delta=%d",
			afterPlanarDrop-afterDrop)
	}
	_ = stFull.Close()

	// 3. Finding 12: concurrent C writer racing against Resume() from Interrupted state:
	stRace, err := Open(context.Background(), input.Config{SampleRate: 48000, Channels: 1})
	if err != nil {
		t.Fatal(err)
	}
	var stopWriter atomic.Bool
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		ones := make([]float32, 128)
		for i := range ones {
			ones[i] = 0.75
		}
		for !stopWriter.Load() {
			WriteCABIInterleavedForTest(ones, 1)
		}
	}()
	for iter := 0; iter < 40; iter++ {
		ReportCaptureStateForTest(uint32(input.StateInterrupted))
		if err := stRace.Resume(context.Background()); err != nil {
			t.Fatal(err)
		}
		readOut := make([]float32, 256)
		n, err := stRace.ReadFloat32(readOut)
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < n; i++ {
			if readOut[i] != 0.75 {
				t.Fatalf("iter %d: Resume() raced C writer and produced zeroed/corrupt sample[%d]=%g", iter, i, readOut[i])
			}
		}
	}
	stopWriter.Store(true)
	wg.Wait()
	_ = stRace.Close()

	// 4. Item 8: Pre-Open format report (Swift start() at 44,100 Hz before Go Open(48,000 Hz)):
	ResetPendingCaptureFormatForTest()
	ReportCaptureFormatForTest(44100, 1)
	stPre, err := Open(context.Background(), input.Config{SampleRate: 48000, Channels: 1})
	if err != nil {
		t.Fatalf("Open after pre-Open format report: %v", err)
	}
	if stPre.SampleRate() != 44100 {
		t.Fatalf("Item 8: SampleRate() = %d, want 44100 from pre-Open format report", stPre.SampleRate())
	}
	_ = stPre.Close()

	// Subsequent Open without a new pre-Open format report must use its requested rate (48,000 Hz):
	stNext, err := Open(context.Background(), input.Config{SampleRate: 48000, Channels: 1})
	if err != nil {
		t.Fatal(err)
	}
	if stNext.SampleRate() != 48000 {
		t.Fatalf("subsequent Open SampleRate() = %d, want 48000", stNext.SampleRate())
	}
	_ = stNext.Close()

	// 5. Item 9: Go Pause() overlapping a concurrent route-change rebuild reporting StateLive
	// must finish in StatePaused (with ring unpublished) so subsequent Resume() restarts hardware!
	var startCount int
	SetPlatformHooks(PlatformHooks{
		OnStart: func(_, _ int, _ bool) error {
			startCount++
			return nil
		},
		OnPause: func() {
			// Force the exact Item 9 interleaving: background route-change rebuild reports
			// StateLive right before host pause acquires Swift's microphone lock:
			ReportCaptureStateForTest(uint32(input.StateLive))
		},
	})
	defer SetPlatformHooks(PlatformHooks{})

	stInterleave, err := Open(context.Background(), input.Config{SampleRate: 48000, Channels: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := stInterleave.Pause(); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if stInterleave.State() != input.StatePaused {
		t.Fatalf("Item 9: Pause() overlapped by route-change StateLive ended in state %v, want StatePaused", stInterleave.State())
	}
	if w := WriteCABIInterleavedForTest([]float32{0.5, 0.5}, 1); w != 0 {
		t.Fatalf("Item 9: expected 0 writes while paused after interleaved StateLive, got %d", w)
	}
	if err := stInterleave.Resume(context.Background()); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if startCount != 2 || stInterleave.State() != input.StateLive {
		t.Fatalf("Item 9: Resume() after interleaved Pause failed to restart host: startCount=%d state=%v", startCount, stInterleave.State())
	}
	_ = stInterleave.Close()

	// Nil-receiver Close safety:
	var nilStream *Stream
	if err := nilStream.Close(); err != nil {
		t.Fatalf("nil (*Stream).Close() = %v, want nil", err)
	}
}

func TestAppleStartRacesErrorsAndDynamicRateFlush(t *testing.T) {
	defer SetPlatformHooks(PlatformHooks{})

	// 1. Failing OnStart on Open() and Resume() propagates sentinel error and cleans up:
	failStart := true
	SetPlatformHooks(PlatformHooks{
		OnStart: func(_, _ int, _ bool) error {
			if failStart {
				return input.ErrPermissionDenied
			}
			return nil
		},
	})
	if st, err := Open(context.Background(), input.Config{SampleRate: 48000, Channels: 1}); err == nil || st != nil {
		t.Fatalf("expected Open to fail with ErrPermissionDenied, got st=%v err=%v", st, err)
	}
	failStart = false
	st, err := Open(context.Background(), input.Config{SampleRate: 48000, Channels: 1})
	if err != nil {
		t.Fatal(err)
	}
	_ = st.Pause()
	failStart = true
	if err := st.Resume(context.Background()); err == nil || st.State() != input.StatePaused {
		t.Fatalf("expected failed Resume to stay StatePaused, got state=%v err=%v", st.State(), err)
	}
	_ = st.Close()

	// 2. Resume() racing Pause() and Close() while OnStart is unlocked in flight MUST invoke
	// OnPause / OnClose after OnStart returns so hardware never stays live!
	var stRace *Stream
	var pauseCalls, closeCalls atomic.Int32
	mode := atomic.Int32{} // 1 = race Pause, 2 = race Close
	SetPlatformHooks(PlatformHooks{
		OnStart: func(_, _ int, _ bool) error {
			switch mode.Load() {
			case 1:
				_ = stRace.Pause()
			case 2:
				_ = stRace.Close()
			}
			return nil
		},
		OnPause: func() { pauseCalls.Add(1) },
		OnClose: func() { closeCalls.Add(1) },
	})
	stRace, err = Open(context.Background(), input.Config{SampleRate: 48000, Channels: 1})
	if err != nil {
		t.Fatal(err)
	}
	_ = stRace.Pause()
	pauseBefore := pauseCalls.Load()
	mode.Store(1)
	if err := stRace.Resume(context.Background()); err != nil {
		t.Fatalf("Resume raced by Pause returned err=%v, want nil", err)
	}
	if stRace.State() != input.StatePaused || pauseCalls.Load() <= pauseBefore {
		t.Fatalf("Resume raced by Pause leaked live hardware! state=%v pauseCalls=%d->%d",
			stRace.State(), pauseBefore, pauseCalls.Load())
	}

	mode.Store(2)
	if err := stRace.Resume(context.Background()); err != input.ErrStreamClosed {
		t.Fatalf("Resume raced by Close returned %v, want ErrStreamClosed", err)
	}
	if stRace.State() != input.StateClosed || closeCalls.Load() < 2 {
		t.Fatalf("Resume raced by Close failed to invoke post-start OnClose! state=%v closeCalls=%d",
			stRace.State(), closeCalls.Load())
	}

	// 3. Dynamic mid-stream sample-rate change (48 kHz -> 24 kHz) flushes stale 48 kHz frames
	// while preserving monotonic CapturedFrames across Pause -> Resume:
	mode.Store(0)
	SetPlatformHooks(PlatformHooks{})
	stFmt, err := Open(context.Background(), input.Config{SampleRate: 48000, Channels: 1})
	if err != nil {
		t.Fatal(err)
	}
	WriteCABIInterleavedForTest(make([]float32, 512), 1)
	capBefore := stFmt.Levels().CapturedFrames
	if capBefore != 512 {
		t.Fatalf("CapturedFrames = %d, want 512", capBefore)
	}
	ReportCaptureFormatForTest(24000, 1)
	if stFmt.SampleRate() != 24000 {
		t.Fatalf("SampleRate after format change = %d, want 24000", stFmt.SampleRate())
	}
	buf := make([]float32, 512)
	if n, _ := stFmt.ReadFloat32(buf); n != 0 {
		t.Fatalf("expected dynamic rate change to flush 512 stale 48 kHz frames, read %d", n)
	}
	_ = stFmt.Pause()
	_ = stFmt.Resume(context.Background())
	WriteCABIInterleavedForTest(make([]float32, 256), 1)
	if gotCap := stFmt.Levels().CapturedFrames; gotCap != 768 {
		t.Fatalf("monotonic CapturedFrames across Pause/Resume = %d, want 768", gotCap)
	}
	_ = stFmt.Close()
}
