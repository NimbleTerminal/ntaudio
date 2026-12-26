// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

//go:build (darwin || linux || windows) && !ios && cgo

package miniaudio

import (
	"math"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/inst/sf2"
	"nimbleterminal.dev/ntaudio/internal/testutil"
	"nimbleterminal.dev/ntaudio/midi"
	"nimbleterminal.dev/ntaudio/output"
	"nimbleterminal.dev/ntaudio/output/offline"
	"nimbleterminal.dev/ntaudio/seq"
)

type continuityCaptureRenderer struct {
	freq       float64
	sr         float64
	calls      atomic.Uint64
	lastStart  atomic.Uint64
	hasStarted atomic.Bool
	gapErrors  atomic.Uint64
}

func (c *continuityCaptureRenderer) Render(start uint64, left, right []float32) {
	if c.hasStarted.Swap(true) {
		want := c.lastStart.Load()
		if start != want {
			c.gapErrors.Add(1)
		}
	}
	c.lastStart.Store(start + uint64(len(left)))
	c.calls.Add(1)

	for i := range left {
		ph := 2.0 * math.Pi * c.freq * float64(start+uint64(i)) / c.sr
		v := float32(math.Sin(ph) * 0.1)
		left[i] = v
		right[i] = v
	}
}

func (c *continuityCaptureRenderer) RenderStream(_ ntaudio.StreamID, _ uint64, mono []float32) {
	clear(mono)
}

func TestNullBackendRingAndDirectContinuityAndRouteRecovery(t *testing.T) {
	for _, direct := range []bool{false, true} {
		name := "ring"
		if direct {
			name = "direct"
		}
		t.Run(name, func(t *testing.T) {
			out := NewWithOptions(Options{NullBackend: true})
			clkBefore := out.Clock()

			cr := &continuityCaptureRenderer{freq: 440.0, sr: 48000.0}
			if err := out.Start(cr, output.Config{
				SampleRate:   48000,
				PeriodFrames: 256,
				RenderAhead:  250 * time.Millisecond,
				Direct:       direct,
			}); err != nil {
				t.Fatalf("Start(%s): %v", name, err)
			}

			time.Sleep(220 * time.Millisecond)

			// Exercise simulated route change / device loss recovery:
			out.SimulateRouteChange()
			time.Sleep(220 * time.Millisecond)

			st := out.Stats()
			snap := clkBefore.Snapshot()
			if err := out.Stop(); err != nil {
				t.Fatalf("Stop(%s): %v", name, err)
			}

			if st.Callbacks == 0 || st.PlayedFrames < 4800 {
				t.Fatalf("%s: expected active playback, got callbacks=%d played=%d", name, st.Callbacks, st.PlayedFrames)
			}
			if cr.gapErrors.Load() != 0 {
				t.Fatalf("%s: renderer saw %d frame-continuity gaps (route recovery must never fast-forward or skip)", name, cr.gapErrors.Load())
			}
			if !direct && st.Underruns != 0 {
				t.Fatalf("%s: unexpected ring underruns = %d", name, st.Underruns)
			}
			if st.DeviceRestarts == 0 {
				t.Fatalf("%s: expected DeviceRestarts >= 1 after SimulateRouteChange", name)
			}
			if snap.PlayedFrames == 0 && snap.NowFrames == 0 {
				t.Fatalf("%s: Clock taken before Start() did not advance", name)
			}
			if snap.SampleRate != ntaudio.SampleRate {
				t.Fatalf("%s: expected LiveClock SampleRate=%d, got %d", name, ntaudio.SampleRate, snap.SampleRate)
			}
			if snap.OutputLatencyFrames < 256 {
				t.Fatalf("%s: expected OutputLatencyFrames >= period (256), got %d", name, snap.OutputLatencyFrames)
			}
		})
	}
}

func TestNullBackendSongPlaybackSeekLoopAndGCStress(t *testing.T) {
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
	sr.Sequencer().SetLoop(0, 500*time.Millisecond, true)
	sr.Sequencer().Play()

	out := NewWithOptions(Options{NullBackend: true})
	if err := out.Start(sr, output.Config{
		SampleRate:   ntaudio.SampleRate,
		PeriodFrames: 256,
		RenderAhead:  250 * time.Millisecond,
	}); err != nil {
		t.Fatal(err)
	}

	// Run background GC stress while seeking and looping:
	var stopGC atomic.Bool
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		type heapObj struct{ buf [128]*byte }
		var sink []*heapObj
		for !stopGC.Load() {
			sink = make([]*heapObj, 1024)
			for i := range sink {
				sink[i] = &heapObj{}
			}
			runtime.GC()
			time.Sleep(15 * time.Millisecond)
		}
		runtime.KeepAlive(sink)
	}()

	time.Sleep(150 * time.Millisecond)
	sr.Sequencer().Seek(100 * time.Millisecond)
	time.Sleep(250 * time.Millisecond)
	sr.Sequencer().Stop()
	time.Sleep(60 * time.Millisecond)

	stopGC.Store(true)
	wg.Wait()

	st := out.Stats()
	if err := out.Stop(); err != nil {
		t.Fatal(err)
	}
	if st.Underruns != 0 {
		t.Fatalf("underruns under GC stress = %d, want 0", st.Underruns)
	}
}

func TestNullBackendTransientReopenFailureKeepsSupervisingAndRecovers(t *testing.T) {
	out := NewWithOptions(Options{NullBackend: true})
	var reopenAttempts atomic.Int32
	out.reopenGateForT = func() bool {
		// Fail the first 2 reopen attempts, then succeed on attempt 3+:
		return reopenAttempts.Add(1) >= 3
	}

	cr := &continuityCaptureRenderer{freq: 440.0, sr: 48000.0}
	if err := out.Start(cr, output.Config{
		SampleRate:   48000,
		PeriodFrames: 256,
	}); err != nil {
		t.Fatalf("Start: %v", err)
	}

	time.Sleep(120 * time.Millisecond)
	beforeSnap := out.Clock().Snapshot()
	if beforeSnap.PlayedFrames == 0 {
		t.Fatalf("expected active playback before route loss, got %+v", beforeSnap)
	}

	// Trigger device loss; attempts 1 & 2 fail (~300 ms backoff), attempt 3 succeeds:
	out.SimulateRouteChange()
	deadline := time.Now().Add(2 * time.Second)
	recovered := false
	for time.Now().Before(deadline) {
		time.Sleep(60 * time.Millisecond)
		st := out.Stats()
		snap := out.Clock().Snapshot()
		if st.DeviceRestarts >= 1 && snap.PlayedFrames > beforeSnap.PlayedFrames+2400 {
			recovered = true
			break
		}
	}
	st := out.Stats()
	afterSnap := out.Clock().Snapshot()
	if err := out.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if !recovered {
		t.Fatalf("output remained silent after transient reopen failures: attempts=%d restarts=%d before=%d after=%d",
			reopenAttempts.Load(), st.DeviceRestarts, beforeSnap.PlayedFrames, afterSnap.PlayedFrames)
	}
	if reopenAttempts.Load() < 3 {
		t.Fatalf("expected >= 3 reopen attempts, got %d", reopenAttempts.Load())
	}
	if cr.gapErrors.Load() != 0 {
		t.Fatalf("renderer saw %d continuity gaps across transient reopen recovery", cr.gapErrors.Load())
	}
}

func TestNullBackendConcurrentStopNeverPanics(t *testing.T) {
	for iter := 0; iter < 16; iter++ {
		out := NewWithOptions(Options{NullBackend: true})
		if err := out.Start(&continuityCaptureRenderer{freq: 440.0, sr: 48000.0}, output.Config{
			SampleRate:   48000,
			PeriodFrames: 256,
		}); err != nil {
			t.Fatalf("iter %d Start: %v", iter, err)
		}
		startBarrier := make(chan struct{})
		var wg sync.WaitGroup
		const callers = 16
		wg.Add(callers)
		for g := 0; g < callers; g++ {
			go func() {
				defer wg.Done()
				<-startBarrier
				if err := out.Stop(); err != nil {
					t.Errorf("concurrent Stop error: %v", err)
				}
			}()
		}
		close(startBarrier)
		wg.Wait()
	}
}

type silentRenderer struct{}

func (silentRenderer) Render(_ uint64, left, right []float32) {
	clear(left)
	clear(right)
}

func (silentRenderer) RenderStream(_ ntaudio.StreamID, _ uint64, mono []float32) { clear(mono) }

func TestHasDeviceIsFalseOnTheNullBackend(t *testing.T) {
	out := NewWithOptions(Options{NullBackend: true})
	if out.HasDevice() {
		t.Error("HasDevice before Start")
	}
	if err := out.Start(silentRenderer{}, output.Config{}); err != nil {
		t.Fatal(err)
	}
	if out.HasDevice() {
		t.Error("HasDevice on the null backend")
	}
	if err := out.Stop(); err != nil {
		t.Fatal(err)
	}
	if out.HasDevice() {
		t.Error("HasDevice after Stop")
	}
}

// With no audio library to load, as in most containers, Start succeeds on
// miniaudio's null backend without having been asked to. HasDevice must tell that
// apart from a device that plays, whichever this machine has.
func TestHasDeviceMatchesTheBackendThatOpened(t *testing.T) {
	out := New()
	if err := out.Start(silentRenderer{}, output.Config{}); err != nil {
		t.Skipf("no backend opens here: %v", err)
	}
	backend, has := out.Stats().Backend, out.HasDevice()
	if err := out.Stop(); err != nil {
		t.Fatal(err)
	}
	t.Logf("backend %q, HasDevice %v", backend, has)
	if want := backend != "Null"; has != want {
		t.Errorf("HasDevice = %v on backend %q, want %v", has, backend, want)
	}
	if out.HasDevice() {
		t.Error("HasDevice after Stop")
	}
}
