// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

//go:build (darwin || linux || windows) && !ios && cgo

package miniaudio

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/input"
	"nimbleterminal.dev/ntaudio/internal/miniaudioc"
	"nimbleterminal.dev/ntaudio/output"
	outma "nimbleterminal.dev/ntaudio/output/miniaudio"
	"nimbleterminal.dev/ntaudio/source/pcm"
)

func TestNullBackendListOpenReadPauseResumeAndRouteRecovery(t *testing.T) {
	opts := Options{NullBackend: true, NullSynthHz: 440.0}
	devs, err := ListDevicesWithOptions(opts)
	if err != nil {
		t.Fatalf("ListDevicesWithOptions: %v", err)
	}
	if len(devs) == 0 {
		t.Fatal("expected >= 1 null capture device")
	}

	// Non-existent DeviceID must return ErrDeviceUnavailable (and NOT ErrNoDevice):
	if _, err := OpenWithOptions(context.Background(), input.Config{
		DeviceID: "deadbeefdeadbeef99999999",
	}, opts); !errors.Is(err, input.ErrDeviceUnavailable) || errors.Is(err, input.ErrNoDevice) {
		t.Fatalf("expected ErrDeviceUnavailable (not ErrNoDevice) for bogus DeviceID, got %v", err)
	}

	// Sentinel mapping check:
	if !errors.Is(mapMiniaudioError(miniaudioc.ErrAccessDenied, ""), input.ErrPermissionDenied) {
		t.Fatal("ErrAccessDenied must map to input.ErrPermissionDenied")
	}
	if !errors.Is(mapMiniaudioError(miniaudioc.ErrNoDevice, ""), input.ErrNoDevice) {
		t.Fatal("ErrNoDevice must map to input.ErrNoDevice")
	}
	if !errors.Is(mapMiniaudioError(miniaudioc.ErrDeviceInUse, ""), input.ErrDeviceInUse) {
		t.Fatal("ErrDeviceInUse must map to input.ErrDeviceInUse")
	}
	if !errors.Is(mapMiniaudioError(miniaudioc.ErrUnsupported, ""), input.ErrUnsupported) {
		t.Fatal("ErrUnsupported must map to input.ErrUnsupported")
	}

	// Permission denied from OS TCC check must fail Open with ErrPermissionDenied and open 0 handles:
	baseHandles := miniaudioc.ActiveCaptureHandles()
	permissionHookForT = func(context.Context) error { return input.ErrPermissionDenied }
	_, permErr := OpenWithOptions(context.Background(), input.Config{}, Options{})
	permissionHookForT = nil
	if !errors.Is(permErr, input.ErrPermissionDenied) {
		t.Fatalf("expected ErrPermissionDenied when OS permission denied, got %v", permErr)
	}
	if got := miniaudioc.ActiveCaptureHandles(); got != baseHandles {
		t.Fatalf("handle leaked on permission error: active=%d, want %d", got, baseHandles)
	}

	st, err := OpenWithOptions(context.Background(), input.Config{
		DeviceID:     devs[0].ID,
		SampleRate:   48000,
		Channels:     1,
		PeriodFrames: 256,
	}, opts)
	if err != nil {
		t.Fatalf("OpenWithOptions: %v", err)
	}
	defer st.Close()
	if got := miniaudioc.ActiveCaptureHandles(); got != baseHandles+1 {
		t.Fatalf("expected ActiveCaptureHandles=%d while open, got %d", baseHandles+1, got)
	}

	time.Sleep(100 * time.Millisecond)
	buf := make([]float32, 4096)
	n, err := st.ReadFloat32(buf)
	if err != nil {
		t.Fatalf("ReadFloat32: %v", err)
	}
	if n < 512 {
		t.Fatalf("expected >= 512 captured frames, got %d", n)
	}
	lv := st.Levels()
	if lv.PeakL < 0.2 || lv.RMSL < 0.1 || lv.CapturedFrames == 0 {
		t.Fatalf("expected active 440 Hz levels from null synth, got %+v", lv)
	}

	// Pause must actually close the underlying OS capture handle (ActiveCaptureHandles drops to baseHandles!):
	if err := st.Pause(); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if st.State() != input.StatePaused {
		t.Fatalf("State after Pause = %v, want StatePaused", st.State())
	}
	if got := miniaudioc.ActiveCaptureHandles(); got != baseHandles {
		t.Fatalf("Pause() did not release underlying OS capture device! active=%d, want %d", got, baseHandles)
	}
	time.Sleep(40 * time.Millisecond)
	if np, err := st.ReadFloat32(buf); err != nil || np != 0 {
		t.Fatalf("expected (0, nil) while paused, got (%d, %v)", np, err)
	}

	// Resume must reopen (ActiveCaptureHandles == baseHandles+1) and produce frames again:
	if err := st.Resume(context.Background()); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if st.State() != input.StateLive {
		t.Fatalf("State after Resume = %v, want StateLive", st.State())
	}
	if got := miniaudioc.ActiveCaptureHandles(); got != baseHandles+1 {
		t.Fatalf("Resume() did not re-acquire capture device: active=%d, want %d", got, baseHandles+1)
	}
	time.Sleep(80 * time.Millisecond)
	nr, err := st.ReadFloat32(buf)
	if err != nil || nr == 0 {
		t.Fatalf("expected frames after Resume, got (%d, %v)", nr, err)
	}

	// Transient route loss & recovery:
	var attempts atomic.Int32
	st.mu.Lock()
	st.reopenGateForT = func() bool {
		return attempts.Add(1) >= 2
	}
	st.mu.Unlock()

	st.SimulateRouteChange()
	deadline := time.Now().Add(1500 * time.Millisecond)
	recovered := false
	for time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
		if st.Stats().DeviceRestarts >= 1 && st.State() == input.StateLive {
			recovered = true
			break
		}
	}
	if !recovered {
		t.Fatalf("stream failed to recover from route change: state=%v stats=%+v attempts=%d",
			st.State(), st.Stats(), attempts.Load())
	}

	// Close must permanently release the underlying OS capture handle:
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := miniaudioc.ActiveCaptureHandles(); got != baseHandles {
		t.Fatalf("Close() leaked OS capture handle! active=%d, want %d", got, baseHandles)
	}
}

func TestSimultaneousCaptureAndPlaybackLinkCleanly(t *testing.T) {
	capSt, err := OpenWithOptions(context.Background(), input.Config{
		SampleRate:   48000,
		Channels:     1,
		PeriodFrames: 256,
	}, Options{NullBackend: true, NullSynthHz: 440.0})
	if err != nil {
		t.Fatal(err)
	}
	defer capSt.Close()

	pcmSrc, err := pcm.New(pcm.Config{
		SampleRate:     48000,
		Channels:       1,
		EngineRate:     48000,
		JitterBuffer:   20 * time.Millisecond,
		BufferCapacity: 500 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pcmSrc.Close()

	pipe, err := input.PipeToPCM(capSt, pcmSrc)
	if err != nil {
		t.Fatal(err)
	}
	defer pipe.Close()

	out := outma.NewWithOptions(outma.Options{NullBackend: true})
	if err := out.Start(&pcmPassthroughRenderer{src: pcmSrc}, output.Config{
		SampleRate:   48000,
		PeriodFrames: 256,
	}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(160 * time.Millisecond)
	st := out.Stats()
	if err := out.Stop(); err != nil {
		t.Fatal(err)
	}
	if st.PlayedFrames == 0 || pipe.FramesForwarded() == 0 {
		t.Fatalf("expected full-duplex capture->playback flow, played=%d forwarded=%d",
			st.PlayedFrames, pipe.FramesForwarded())
	}
}

type pcmPassthroughRenderer struct {
	src *pcm.Source
}

func (p *pcmPassthroughRenderer) Render(start uint64, left, right []float32) {
	p.src.Render(start, left, right)
}

func (p *pcmPassthroughRenderer) RenderStream(_ ntaudio.StreamID, _ uint64, mono []float32) {
	clear(mono)
}
