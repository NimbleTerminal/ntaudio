// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

//go:build (darwin || ios) && cgo

package apple

/*
#cgo CFLAGS: -O2
#include "../../internal/cring/ntaudio_ring.h"
#include "ntaudio_capture.h"

void     ntaudio_internal_set_capture_ring(ntaudio_ring *r);
void     ntaudio_internal_wait_capture_writers(void);
void     ntaudio_internal_reset_capture_meters(void);
void     ntaudio_internal_clear_capture_levels(void);
uint64_t ntaudio_internal_capture_frames(void);
void     ntaudio_internal_capture_levels(uint32_t *out_peak_l, uint32_t *out_peak_r, uint32_t *out_rms_l, uint32_t *out_rms_r);
int      ntaudio_internal_invoke_host_start(double sample_rate, uint32_t channels, int echo_cancellation, int *out_has_host);
void     ntaudio_internal_invoke_host_pause(void);
void     ntaudio_internal_invoke_host_close(void);
*/
import "C"

import (
	"context"
	"math"
	"sync"
	"sync/atomic"
	"unsafe"

	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/input"
	"nimbleterminal.dev/ntaudio/internal/cring"
)

// PlatformHooks allows Go callers or tests to observe or override lifecycle
// transitions alongside C host callbacks registered by Swift NTAudioMicrophone.
type PlatformHooks struct {
	OnStart func(sampleRate, channels int, echoCancellation bool) error
	OnPause func()
	OnClose func()
}

var (
	capLifecycleMu    sync.Mutex
	capStartGen       uint64
	globalStream      atomic.Pointer[Stream]
	platformHooks     PlatformHooks
	pendingFormatRate atomic.Int64
)

// SetPlatformHooks registers optional Go-side callbacks invoked alongside any
// C host callbacks registered via ntaudio_capture_set_host_callbacks.
func SetPlatformHooks(hooks PlatformHooks) {
	capLifecycleMu.Lock()
	defer capLifecycleMu.Unlock()
	platformHooks = hooks
}

// GetGlobalStream returns the active *Stream bound to the C ABI capture ring.
func GetGlobalStream() *Stream {
	return globalStream.Load()
}

func mapHostStartRC(rc C.int) error {
	switch int(rc) {
	case 0:
		return nil
	case -4:
		return input.ErrNoDevice
	case -5:
		return input.ErrPermissionDenied
	case -6:
		return input.ErrDeviceInUse
	default:
		return input.ErrDeviceUnavailable
	}
}

func invokeStartHooks(cfg input.Config, hooks PlatformHooks) error {
	cEcho := C.int(0)
	if cfg.EchoCancellation {
		cEcho = 1
	}
	var hasHost C.int
	if rc := C.ntaudio_internal_invoke_host_start(C.double(cfg.SampleRate), C.uint32_t(cfg.Channels), cEcho, &hasHost); rc != 0 {
		return mapHostStartRC(rc)
	}
	if hooks.OnStart != nil {
		if err := hooks.OnStart(cfg.SampleRate, cfg.Channels, cfg.EchoCancellation); err != nil {
			if hasHost != 0 {
				C.ntaudio_internal_invoke_host_pause()
			}
			return err
		}
	}
	return nil
}

// Stream is an Apple C-ABI-backed capture stream fed by Swift's NTAudioMicrophone.
type Stream struct {
	mu                     sync.Mutex
	cfg                    input.Config
	deviceName             string
	cring                  *cring.Ring
	state                  atomic.Uint32
	baseCap                uint64
	baseDropped            uint64
	pausedByGo             bool
	pauseInFlight          bool
	hostStartedDuringPause bool
}

// Open allocates the lock-free C capture ring, registers it with the Apple
// capture C ABI, and invokes registered C / Go start callbacks.
func Open(ctx context.Context, cfg input.Config) (*Stream, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	cfg = cfg.WithDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	effectiveRate := cfg.SampleRate
	if preSR := int(pendingFormatRate.Load()); preSR >= input.MinSampleRate && preSR <= input.MaxSampleRate {
		effectiveRate = preSR
	}
	rawCap := ntaudio.DurationToFrames(cfg.RingDuration*2, max(effectiveRate, 96000))
	if rawCap > cring.MaxCapacityFrames {
		return nil, input.ErrInvalidConfig
	}
	ringCap := max(8192, int(rawCap))
	cr, err := cring.New(ringCap, cfg.Channels)
	if err != nil {
		return nil, err
	}

	capLifecycleMu.Lock()
	capStartGen++
	myStartGen := capStartGen
	// Detach and close any prior global stream cleanly before publishing the new ring:
	prev := globalStream.Swap(nil)
	C.ntaudio_internal_set_capture_ring(nil)
	C.ntaudio_internal_wait_capture_writers()
	if prev != nil {
		prev.mu.Lock()
		prev.baseCap += uint64(C.ntaudio_internal_capture_frames())
		if prev.cring != nil {
			prev.baseDropped += prev.cring.Overruns()
			prev.cring.Free()
			prev.cring = nil
		}
		prev.pausedByGo = false
		prev.pauseInFlight = false
		prev.state.Store(uint32(input.StateClosed))
		prev.mu.Unlock()
	}
	C.ntaudio_internal_reset_capture_meters()

	if pendingSR := int(pendingFormatRate.Swap(0)); pendingSR >= input.MinSampleRate && pendingSR <= input.MaxSampleRate {
		cfg.SampleRate = pendingSR
	}

	s := &Stream{
		cfg:        cfg,
		deviceName: "Apple AVAudioEngine Input",
		cring:      cr,
	}
	s.state.Store(uint32(input.StateLive))
	globalStream.Store(s)
	C.ntaudio_internal_set_capture_ring((*C.ntaudio_ring)(cr.Ptr()))
	hooks := platformHooks
	capLifecycleMu.Unlock()

	if err := invokeStartHooks(cfg, hooks); err != nil {
		capLifecycleMu.Lock()
		if globalStream.CompareAndSwap(s, nil) {
			C.ntaudio_internal_set_capture_ring(nil)
			C.ntaudio_internal_wait_capture_writers()
		}
		capLifecycleMu.Unlock()

		s.mu.Lock()
		if s.cring != nil {
			s.cring.Free()
			s.cring = nil
		}
		s.state.Store(uint32(input.StateClosed))
		s.mu.Unlock()
		return nil, err
	}

	if postErr := s.revalidateAfterHostStart(myStartGen, hooks); postErr != nil {
		return nil, postErr
	}
	return s, nil
}

func (s *Stream) Config() input.Config {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg
}

func (s *Stream) DeviceName() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.deviceName
}

func (s *Stream) SampleRate() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg.SampleRate
}

func (s *Stream) Channels() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg.Channels
}

func (s *Stream) State() input.State {
	return input.State(s.state.Load())
}

func (s *Stream) Levels() input.LevelSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	snap := input.LevelSnapshot{
		CapturedFrames: s.baseCap,
		DroppedFrames:  s.baseDropped,
	}
	if globalStream.Load() == s {
		var pkL, pkR, rmL, rmR C.uint32_t
		C.ntaudio_internal_capture_levels(&pkL, &pkR, &rmL, &rmR)
		snap.PeakL = math.Float32frombits(uint32(pkL))
		snap.PeakR = math.Float32frombits(uint32(pkR))
		snap.RMSL = math.Float32frombits(uint32(rmL))
		snap.RMSR = math.Float32frombits(uint32(rmR))
		snap.CapturedFrames += uint64(C.ntaudio_internal_capture_frames())
	}
	if s.cring != nil {
		snap.DroppedFrames += s.cring.Overruns()
	}
	return snap
}

func (s *Stream) ReadFloat32(dst []float32) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := input.State(s.state.Load())
	if st == input.StateClosed {
		return 0, input.ErrStreamClosed
	}
	if (st != input.StateLive && st != input.StateInterrupted) || s.cring == nil || len(dst) == 0 {
		return 0, nil
	}
	return s.cring.ReadAvailable(dst), nil
}

// Pause unpublishes the C capture ring, drains any in-flight tap writers,
// resets buffered frames, and stops the Swift NTAudioMicrophone host so the OS
// microphone privacy indicator turns off immediately.
func (s *Stream) Pause() error {
	capLifecycleMu.Lock()
	s.mu.Lock()
	st := input.State(s.state.Load())
	if st == input.StateClosed {
		s.mu.Unlock()
		capLifecycleMu.Unlock()
		return input.ErrStreamClosed
	}
	if st == input.StatePaused && s.pausedByGo {
		s.mu.Unlock()
		capLifecycleMu.Unlock()
		return nil
	}
	s.pausedByGo = true
	s.pauseInFlight = true
	s.hostStartedDuringPause = false
	capStartGen++
	isGlobal := globalStream.Load() == s
	s.mu.Unlock()

	if isGlobal {
		C.ntaudio_internal_set_capture_ring(nil)
		C.ntaudio_internal_wait_capture_writers()
		C.ntaudio_internal_clear_capture_levels()
	}

	s.mu.Lock()
	if isGlobal {
		s.baseCap += uint64(C.ntaudio_internal_capture_frames())
		C.ntaudio_internal_reset_capture_meters()
	}
	if s.cring != nil {
		s.baseDropped += s.cring.Overruns()
		s.cring.Reset()
	}
	s.state.Store(uint32(input.StatePaused))
	hooks := platformHooks
	s.mu.Unlock()
	capLifecycleMu.Unlock()

	// Invoke Swift / Go host callbacks outside locks so re-entrant
	// ntaudio_capture_set_state calls never deadlock:
	if isGlobal {
		C.ntaudio_internal_invoke_host_pause()
		if hooks.OnPause != nil {
			hooks.OnPause()
		}
	}

	capLifecycleMu.Lock()
	s.mu.Lock()
	needSecondPause := isGlobal && s.hostStartedDuringPause && s.pausedByGo && input.State(s.state.Load()) != input.StateClosed
	s.pauseInFlight = false
	s.hostStartedDuringPause = false
	if s.pausedByGo && input.State(s.state.Load()) != input.StateClosed {
		if globalStream.Load() == s {
			C.ntaudio_internal_set_capture_ring(nil)
			C.ntaudio_internal_wait_capture_writers()
			C.ntaudio_internal_clear_capture_levels()
		}
		if s.cring != nil {
			s.cring.Reset()
		}
		s.state.Store(uint32(input.StatePaused))
	}
	s.mu.Unlock()
	capLifecycleMu.Unlock()

	if needSecondPause {
		C.ntaudio_internal_invoke_host_pause()
	}
	return nil
}

// Resume unpublishes & drains writers before resetting the C capture ring,
// republishes it, and restarts the Swift NTAudioMicrophone host.
func (s *Stream) Resume(ctx context.Context) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	capLifecycleMu.Lock()
	s.mu.Lock()
	st := input.State(s.state.Load())
	if st == input.StateClosed || s.cring == nil {
		s.mu.Unlock()
		capLifecycleMu.Unlock()
		return input.ErrStreamClosed
	}
	if st == input.StateLive && !s.pausedByGo && globalStream.Load() == s {
		s.mu.Unlock()
		capLifecycleMu.Unlock()
		return nil
	}
	s.mu.Unlock()

	// Unpublish and drain any in-flight pure-C writers BEFORE resetting s.cring
	// so ntaudio_ring_reset never races a concurrent tap callback:
	C.ntaudio_internal_set_capture_ring(nil)
	C.ntaudio_internal_wait_capture_writers()

	s.mu.Lock()
	if input.State(s.state.Load()) == input.StateClosed || s.cring == nil {
		s.mu.Unlock()
		capLifecycleMu.Unlock()
		return input.ErrStreamClosed
	}
	if globalStream.Load() == s {
		s.baseCap += uint64(C.ntaudio_internal_capture_frames())
	}
	C.ntaudio_internal_reset_capture_meters()
	s.baseDropped += s.cring.Overruns()
	s.cring.Reset()
	s.pausedByGo = false
	cfg := s.cfg
	cr := s.cring
	hooks := platformHooks
	s.mu.Unlock()

	capStartGen++
	myStartGen := capStartGen
	globalStream.Store(s)
	C.ntaudio_internal_set_capture_ring((*C.ntaudio_ring)(cr.Ptr()))
	s.state.Store(uint32(input.StateLive))
	capLifecycleMu.Unlock()

	if err := invokeStartHooks(cfg, hooks); err != nil {
		capLifecycleMu.Lock()
		if globalStream.Load() == s {
			C.ntaudio_internal_set_capture_ring(nil)
			C.ntaudio_internal_wait_capture_writers()
		}
		s.mu.Lock()
		if input.State(s.state.Load()) != input.StateClosed {
			s.pausedByGo = true
			s.state.Store(uint32(input.StatePaused))
		}
		s.mu.Unlock()
		capLifecycleMu.Unlock()
		return err
	}
	return s.revalidateAfterHostStart(myStartGen, hooks)
}

// Close permanently unpublishes and frees the C capture ring and notifies the
// Swift NTAudioMicrophone host to stop hardware capture. Idempotent.
func (s *Stream) Close() error {
	if s == nil {
		return nil
	}
	capLifecycleMu.Lock()
	s.mu.Lock()
	if input.State(s.state.Load()) == input.StateClosed {
		s.mu.Unlock()
		capLifecycleMu.Unlock()
		return nil
	}
	capStartGen++
	isGlobal := globalStream.CompareAndSwap(s, nil)
	s.pausedByGo = false
	s.pauseInFlight = false
	s.mu.Unlock()

	if isGlobal {
		pendingFormatRate.Store(0)
		C.ntaudio_internal_set_capture_ring(nil)
		C.ntaudio_internal_wait_capture_writers()
	}

	s.mu.Lock()
	if isGlobal {
		s.baseCap += uint64(C.ntaudio_internal_capture_frames())
		C.ntaudio_internal_reset_capture_meters()
	}
	if s.cring != nil {
		s.baseDropped += s.cring.Overruns()
		s.cring.Free()
		s.cring = nil
	}
	s.state.Store(uint32(input.StateClosed))
	hooks := platformHooks
	s.mu.Unlock()
	capLifecycleMu.Unlock()

	if isGlobal {
		C.ntaudio_internal_invoke_host_close()
		if hooks.OnClose != nil {
			hooks.OnClose()
		}
	}
	return nil
}

// WriteCABIInterleavedForTest feeds interleaved float32 samples directly through
// ntaudio_capture_write_f32 for Go unit tests.
func WriteCABIInterleavedForTest(interleaved []float32, channels int) int {
	if len(interleaved) == 0 || channels < 1 || channels > 2 {
		return 0
	}
	frames := len(interleaved) / channels
	if frames <= 0 {
		return 0
	}
	return int(C.ntaudio_capture_write_f32(
		(*C.float)(unsafe.Pointer(&interleaved[0])),
		C.uint32_t(frames),
		C.uint32_t(channels),
	))
}

// WriteCABIPlanarForTest feeds planar stereo float32 samples directly through
// ntaudio_capture_write_planar_f32 for Go unit tests.
func WriteCABIPlanarForTest(ch0, ch1 []float32) int {
	n := min(len(ch0), len(ch1))
	if n <= 0 {
		return 0
	}
	return int(C.ntaudio_capture_write_planar_f32(
		(*C.float)(unsafe.Pointer(&ch0[0])),
		(*C.float)(unsafe.Pointer(&ch1[0])),
		C.uint32_t(n),
		2,
	))
}

// ReportCaptureFormatForTest invokes ntaudio_capture_set_format for unit tests.
func ReportCaptureFormatForTest(sampleRate float64, channels int) {
	ntaudio_capture_set_format(C.double(sampleRate), C.uint32_t(channels))
}

// ReportCaptureStateForTest invokes ntaudio_capture_set_state for unit tests.
func ReportCaptureStateForTest(stateCode uint32) {
	ntaudio_capture_set_state(C.uint32_t(stateCode))
}

// ResetPendingCaptureFormatForTest clears any cached pre-Open sample rate.
func ResetPendingCaptureFormatForTest() {
	pendingFormatRate.Store(0)
}

// revalidateAfterHostStart ensures a concurrent Pause(), Close(), or displacing
// Open() that ran while capLifecycleMu was unlocked during invokeStartHooks is
// never undone by the completing host start.
func (s *Stream) revalidateAfterHostStart(myStartGen uint64, hooks PlatformHooks) error {
	capLifecycleMu.Lock()
	s.mu.Lock()
	if capStartGen == myStartGen &&
		globalStream.Load() == s &&
		!s.pausedByGo &&
		input.State(s.state.Load()) == input.StateLive {
		s.mu.Unlock()
		capLifecycleMu.Unlock()
		return nil
	}

	curSt := input.State(s.state.Load())
	paused := s.pausedByGo || curSt == input.StatePaused
	curGlobal := globalStream.Load()
	noActiveOwner := curGlobal == nil || curGlobal == s

	if curGlobal == s && (curSt == input.StateClosed || paused) {
		C.ntaudio_internal_set_capture_ring(nil)
		C.ntaudio_internal_wait_capture_writers()
		C.ntaudio_internal_clear_capture_levels()
		if curSt == input.StateClosed {
			globalStream.CompareAndSwap(s, nil)
		} else if s.cring != nil {
			s.baseDropped += s.cring.Overruns()
			s.cring.Reset()
		}
	}

	if curSt != input.StateClosed && curGlobal != s {
		if s.cring != nil {
			s.baseDropped += s.cring.Overruns()
			s.cring.Free()
			s.cring = nil
		}
		s.state.Store(uint32(input.StateClosed))
		curSt = input.StateClosed
	}
	s.mu.Unlock()
	capLifecycleMu.Unlock()

	if curSt == input.StateClosed {
		if noActiveOwner {
			C.ntaudio_internal_invoke_host_close()
			if hooks.OnClose != nil {
				hooks.OnClose()
			}
		}
		return input.ErrStreamClosed
	}
	if paused && noActiveOwner {
		C.ntaudio_internal_invoke_host_pause()
		if hooks.OnPause != nil {
			hooks.OnPause()
		}
	}
	return nil
}

//export ntaudio_capture_set_format
func ntaudio_capture_set_format(sampleRate C.double, _ C.uint32_t) {
	sr := int(math.Round(float64(sampleRate)))
	if sr < input.MinSampleRate || sr > input.MaxSampleRate {
		return
	}
	capLifecycleMu.Lock()
	defer capLifecycleMu.Unlock()
	s := globalStream.Load()
	if s == nil {
		// Cache negotiated hardware sample rate when Swift start() precedes Go Open():
		pendingFormatRate.Store(int64(sr))
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// Note: s.cfg.Channels is fixed at Open time to match s.cring's allocation;
	// pure-C ntaudio_capture_write_f32 converts incoming 1ch/2ch frames into r->channels.
	if s.cfg.SampleRate == sr {
		return
	}
	s.cfg.SampleRate = sr
	if s.cring != nil && input.State(s.state.Load()) != input.StateClosed {
		// Drain and discard any pre-route-change frames buffered at the old sample rate
		// so PipeToPCM never resamples old-rate samples under the new rate label:
		C.ntaudio_internal_set_capture_ring(nil)
		C.ntaudio_internal_wait_capture_writers()
		s.baseDropped += s.cring.Overruns()
		s.cring.Reset()
		if !s.pausedByGo && input.State(s.state.Load()) == input.StateLive {
			C.ntaudio_internal_set_capture_ring((*C.ntaudio_ring)(s.cring.Ptr()))
		}
	}
}

//export ntaudio_capture_notify_host_started
func ntaudio_capture_notify_host_started() {
	s := globalStream.Load()
	if s == nil {
		return
	}
	capLifecycleMu.Lock()
	s.mu.Lock()
	if input.State(s.state.Load()) != input.StateClosed && s.cring != nil && globalStream.Load() == s {
		if s.pauseInFlight {
			s.hostStartedDuringPause = true
		} else {
			s.pausedByGo = false
			C.ntaudio_internal_set_capture_ring((*C.ntaudio_ring)(s.cring.Ptr()))
			s.state.Store(uint32(input.StateLive))
		}
	}
	s.mu.Unlock()
	capLifecycleMu.Unlock()
}

//export ntaudio_capture_set_state
func ntaudio_capture_set_state(stateCode C.uint32_t) {
	next := input.State(stateCode)
	s := globalStream.Load()
	if s == nil {
		if next == input.StatePaused {
			pendingFormatRate.Store(0)
		}
		return
	}
	cur := input.State(s.state.Load())
	if cur == input.StateClosed {
		return
	}
	switch next {
	case input.StateLive:
		capLifecycleMu.Lock()
		s.mu.Lock()
		// Never allow an asynchronous route-change or interruption recovery notification
		// to flip a Go-paused stream back to StateLive while hardware is being stopped:
		if !s.pausedByGo && input.State(s.state.Load()) != input.StateClosed && s.cring != nil && globalStream.Load() == s {
			C.ntaudio_internal_set_capture_ring((*C.ntaudio_ring)(s.cring.Ptr()))
			s.state.Store(uint32(input.StateLive))
		}
		s.mu.Unlock()
		capLifecycleMu.Unlock()
	case input.StatePaused, input.StateInterrupted, input.StateLost:
		capLifecycleMu.Lock()
		s.mu.Lock()
		if input.State(s.state.Load()) != input.StateClosed {
			if next == input.StatePaused && globalStream.Load() == s {
				C.ntaudio_internal_set_capture_ring(nil)
				C.ntaudio_internal_wait_capture_writers()
			}
			C.ntaudio_internal_clear_capture_levels()
			// Preserve explicit Go StatePaused across overlapping background route/interruption events:
			if !s.pausedByGo || next == input.StatePaused {
				s.state.Store(uint32(next))
			}
		}
		s.mu.Unlock()
		capLifecycleMu.Unlock()
	}
}
