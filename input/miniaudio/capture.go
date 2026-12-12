// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

//go:build (darwin || linux || windows) && !ios && cgo

package miniaudio

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/input"
	"nimbleterminal.dev/ntaudio/internal/cring"
	"nimbleterminal.dev/ntaudio/internal/miniaudioc"
)

var permissionHookForT func(context.Context) error

func checkCapturePermission(ctx context.Context, useNull bool) error {
	if permissionHookForT != nil {
		return permissionHookForT(ctx)
	}
	if useNull {
		return nil
	}
	return platformCheckMicPermission(ctx)
}

func mapMiniaudioError(err error, deviceID string) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, miniaudioc.ErrAccessDenied):
		return fmt.Errorf("%w: %v", input.ErrPermissionDenied, err)
	case errors.Is(err, miniaudioc.ErrNoDevice):
		return input.ErrNoDevice
	case errors.Is(err, miniaudioc.ErrDeviceInUse):
		return input.ErrDeviceInUse
	case errors.Is(err, miniaudioc.ErrUnsupported):
		return fmt.Errorf("%w: %v", input.ErrUnsupported, err)
	case errors.Is(err, miniaudioc.ErrDeviceNotFound):
		if deviceID == "" {
			return input.ErrNoDevice
		}
		return fmt.Errorf("%w: device %q not found", input.ErrDeviceUnavailable, deviceID)
	default:
		return fmt.Errorf("%w: %v", input.ErrDeviceUnavailable, err)
	}
}

// ListDevices enumerates available desktop audio capture devices without
// opening hardware streams or triggering OS microphone permission prompts.
func ListDevices() ([]input.DeviceInfo, error) {
	return ListDevicesWithOptions(Options{})
}

// ListDevicesWithOptions enumerates desktop capture devices using custom Options.
func ListDevicesWithOptions(opts Options) ([]input.DeviceInfo, error) {
	raw, err := miniaudioc.ListCaptureDevices(opts.NullBackend)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", input.ErrDeviceUnavailable, err)
	}
	out := make([]input.DeviceInfo, len(raw))
	for i, d := range raw {
		out[i] = input.DeviceInfo{
			ID:          d.ID,
			Name:        d.Name,
			IsDefault:   d.IsDefault,
			MinChannels: d.MinChannels,
			MaxChannels: d.MaxChannels,
		}
	}
	return out, nil
}

// Stream is a desktop miniaudio capture session implementing input.Stream.
type Stream struct {
	opts      Options
	startedAt time.Time

	mu             sync.Mutex
	cfg            input.Config
	backendName    string
	deviceName     string
	handle         *miniaudioc.CaptureHandle
	cring          *cring.Ring
	state          atomic.Uint32
	baseCallbacks  uint64
	baseCaptured   uint64
	baseDropped    uint64
	deviceRestarts atomic.Uint64
	reopenGateForT func() bool

	supStop chan struct{}
	supWG   sync.WaitGroup
}

// Open opens and starts a desktop microphone capture Stream with default Options.
func Open(ctx context.Context, cfg input.Config) (*Stream, error) {
	return OpenWithOptions(ctx, cfg, Options{})
}

// OpenWithOptions opens and starts a desktop microphone capture Stream with custom Options.
func OpenWithOptions(ctx context.Context, cfg input.Config, opts Options) (*Stream, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	cfg = cfg.WithDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if err := checkCapturePermission(ctx, opts.NullBackend); err != nil {
		return nil, err
	}

	rawCap := ntaudio.DurationToFrames(cfg.RingDuration*2, max(cfg.SampleRate, 96000))
	if rawCap > cring.MaxCapacityFrames {
		return nil, input.ErrInvalidConfig
	}
	ringCap := max(8192, int(rawCap))
	cr, err := cring.New(ringCap, cfg.Channels)
	if err != nil {
		return nil, err
	}

	h, err := miniaudioc.OpenCapture(
		opts.NullBackend,
		cfg.DeviceID,
		cr,
		cfg.SampleRate,
		cfg.Channels,
		cfg.PeriodFrames,
		opts.NullSynthHz,
	)
	if err != nil {
		cr.Free()
		return nil, mapMiniaudioError(err, cfg.DeviceID)
	}

	if err := h.Start(); err != nil {
		h.Close()
		cr.Free()
		return nil, mapMiniaudioError(err, cfg.DeviceID)
	}

	if sr := h.SampleRate(); sr > 0 {
		cfg.SampleRate = sr
	}
	// Note: cfg.Channels remains fixed to match cr's allocation.
	if pf := h.PeriodFrames(); pf > 0 {
		cfg.PeriodFrames = pf
	}

	s := &Stream{
		opts:        opts,
		startedAt:   time.Now(),
		cfg:         cfg,
		backendName: h.BackendName(),
		deviceName:  h.DeviceName(),
		handle:      h,
		cring:       cr,
		supStop:     make(chan struct{}),
	}
	s.state.Store(uint32(input.StateLive))
	s.supWG.Add(1)
	go s.superviseDevice(s.supStop)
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
		CapturedFrames: s.baseCaptured,
		DroppedFrames:  s.baseDropped,
	}
	if s.cring != nil {
		snap.DroppedFrames += s.cring.Overruns()
	}
	if s.handle != nil {
		pkL, pkR, rmL, rmR := s.handle.Levels()
		snap.PeakL = pkL
		snap.PeakR = pkR
		snap.RMSL = rmL
		snap.RMSR = rmR
		snap.CapturedFrames += s.handle.CapturedFrames()
	}
	return snap
}

func (s *Stream) Stats() Stats {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := Stats{
		Backend:        s.backendName,
		DeviceName:     s.deviceName,
		SampleRate:     s.cfg.SampleRate,
		Channels:       s.cfg.Channels,
		PeriodFrames:   s.cfg.PeriodFrames,
		Callbacks:      s.baseCallbacks,
		CapturedFrames: s.baseCaptured,
		DroppedFrames:  s.baseDropped,
		DeviceRestarts: s.deviceRestarts.Load(),
		Uptime:         time.Since(s.startedAt),
	}
	if s.cring != nil {
		st.DroppedFrames += s.cring.Overruns()
	}
	if s.handle != nil {
		st.Callbacks += s.handle.Callbacks()
		st.CapturedFrames += s.handle.CapturedFrames()
	}
	return st
}

// ReadFloat32 drains available interleaved float32 frames from the C SPSC ring
// without blocking. Safe for concurrent callers.
func (s *Stream) ReadFloat32(dst []float32) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := input.State(s.state.Load())
	if st == input.StateClosed {
		return 0, input.ErrStreamClosed
	}
	if st != input.StateLive || s.cring == nil || len(dst) == 0 {
		return 0, nil
	}
	return s.cring.ReadAvailable(dst), nil
}

// Pause closes the underlying OS capture device handle immediately so the
// platform microphone privacy indicator turns off.
func (s *Stream) Pause() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := input.State(s.state.Load())
	if st == input.StateClosed {
		return input.ErrStreamClosed
	}
	if st == input.StatePaused {
		return nil
	}
	if s.handle != nil {
		s.baseCallbacks += s.handle.Callbacks()
		s.baseCaptured += s.handle.CapturedFrames()
		s.handle.Close()
		s.handle = nil
	}
	if s.cring != nil {
		s.baseDropped += s.cring.Overruns()
		s.cring.Reset()
	}
	s.state.Store(uint32(input.StatePaused))
	return nil
}

// Resume re-opens and starts the configured capture device after Pause.
func (s *Stream) Resume(ctx context.Context) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	st := input.State(s.state.Load())
	if st == input.StateClosed {
		return input.ErrStreamClosed
	}
	if st == input.StateLive && s.handle != nil {
		return nil
	}
	return s.reopenLocked()
}

func (s *Stream) reopenLocked() error {
	if s.cring == nil {
		return input.ErrStreamClosed
	}
	if s.reopenGateForT != nil && !s.reopenGateForT() {
		return fmt.Errorf("%w: reopen gate blocked", input.ErrDeviceUnavailable)
	}
	s.baseDropped += s.cring.Overruns()
	s.cring.Reset()

	h, err := miniaudioc.OpenCapture(
		s.opts.NullBackend,
		s.cfg.DeviceID,
		s.cring,
		s.cfg.SampleRate,
		s.cfg.Channels,
		s.cfg.PeriodFrames,
		s.opts.NullSynthHz,
	)
	if err != nil {
		return mapMiniaudioError(err, s.cfg.DeviceID)
	}
	if err := h.Start(); err != nil {
		h.Close()
		return mapMiniaudioError(err, s.cfg.DeviceID)
	}
	if sr := h.SampleRate(); sr > 0 {
		s.cfg.SampleRate = sr
	}
	if pf := h.PeriodFrames(); pf > 0 {
		s.cfg.PeriodFrames = pf
	}
	s.backendName = h.BackendName()
	s.deviceName = h.DeviceName()
	s.handle = h
	s.state.Store(uint32(input.StateLive))
	return nil
}

func (s *Stream) superviseDevice(stopCh chan struct{}) {
	defer s.supWG.Done()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	retryCooldown := 0

	for {
		select {
		case <-stopCh:
			return
		case <-ticker.C:
			s.mu.Lock()
			st := input.State(s.state.Load())
			if st == input.StateClosed || s.supStop != stopCh {
				s.mu.Unlock()
				return
			}
			if st == input.StatePaused {
				s.mu.Unlock()
				continue
			}

			needRestart := false
			if s.handle == nil {
				if retryCooldown > 0 {
					retryCooldown--
				} else {
					needRestart = true
				}
			} else if s.handle.TakeRouteDirty() {
				s.baseCallbacks += s.handle.Callbacks()
				s.baseCaptured += s.handle.CapturedFrames()
				s.handle.Close()
				s.handle = nil
				needRestart = true
			}

			if needRestart {
				if err := s.reopenLocked(); err != nil {
					s.state.Store(uint32(input.StateLost))
					retryCooldown = 2
				} else {
					s.deviceRestarts.Add(1)
					retryCooldown = 0
				}
			}
			s.mu.Unlock()
		}
	}
}

// SimulateRouteChange triggers the capture route-change / device-loss recovery
// path deterministically for integration tests.
func (s *Stream) SimulateRouteChange() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.handle != nil {
		s.handle.TriggerRouteDirty()
	}
}

// Close permanently stops capture and frees C device and ring memory. Idempotent.
func (s *Stream) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	if input.State(s.state.Load()) == input.StateClosed {
		s.mu.Unlock()
		return nil
	}
	stopCh := s.supStop
	s.supStop = nil
	s.mu.Unlock()

	if stopCh != nil {
		close(stopCh)
	}
	s.supWG.Wait()

	s.mu.Lock()
	defer s.mu.Unlock()
	if input.State(s.state.Load()) == input.StateClosed {
		return nil
	}
	if s.handle != nil {
		s.baseCallbacks += s.handle.Callbacks()
		s.baseCaptured += s.handle.CapturedFrames()
		s.handle.Close()
		s.handle = nil
	}
	if s.cring != nil {
		s.baseDropped += s.cring.Overruns()
		s.cring.Free()
		s.cring = nil
	}
	s.state.Store(uint32(input.StateClosed))
	return nil
}
