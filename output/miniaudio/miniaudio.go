// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

//go:build (darwin || linux || windows) && !ios && cgo

package miniaudio

import (
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/internal/cring"
	"nimbleterminal.dev/ntaudio/internal/miniaudioc"
	"nimbleterminal.dev/ntaudio/output"
	"nimbleterminal.dev/ntaudio/output/internal/pump"
)

// Output owns a desktop miniaudio playback session and its master sample Clock.
type Output struct {
	opts  Options
	clock *pump.LiveClock

	mu             sync.Mutex
	started        bool
	cfg            output.Config
	renderer       output.Renderer
	engineRate     int
	devRate        int
	periodFrames   int
	backendName    string
	handle         *miniaudioc.PlaybackHandle
	cring          *cring.Ring
	pump           *pump.Pump
	directSlot     uint32
	hasDirectSlot  bool
	deviceRestarts atomic.Uint64
	baseCallbacks  uint64
	basePlayed     uint64
	reopenGateForT func() bool // optional test hook for transient reopen failures

	supStop chan struct{}
	supWG   sync.WaitGroup

	// Preallocated direct-mode render state (callback-thread exclusive):
	directCursor    uint64
	outLatEngFrames uint64
	directL         []float32
	directR         []float32
}

// New creates an unstarted desktop Output using the default platform audio backend.
func New() *Output {
	return NewWithOptions(Options{})
}

// NewWithOptions creates an unstarted desktop Output with custom Options.
func NewWithOptions(opts Options) *Output {
	return &Output{
		opts:  opts,
		clock: pump.NewLiveClock(ntaudio.SampleRate),
	}
}

func (o *Output) Clock() ntaudio.Clock {
	return o.clock
}

func (o *Output) SampleRate() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.devRate <= 0 {
		return ntaudio.SampleRate
	}
	return o.devRate
}

// HasDevice reports whether the output is playing through an audio device.
//
// Start can return nil on a machine with no audio device: with no audio library
// to load, miniaudio falls back to its null backend, which runs the sample Clock
// from a timer and plays nothing. Call HasDevice after Start before telling the
// user that sound is on.
//
// It is false on the null backend, whether fallen back to or asked for with
// Options.NullBackend, before Start, after Stop, and while a lost device is
// being reopened.
func (o *Output) HasDevice() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.started && !o.handle.IsNull()
}

// Start opens the miniaudio playback device, pre-fills the render-ahead ring
// (unless Config.Direct is set), and starts playback. It can succeed without an
// audio device, playing nothing: see HasDevice.
func (o *Output) Start(r output.Renderer, cfg output.Config) error {
	if r == nil {
		return ErrNilRenderer
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.started {
		return ErrAlreadyStarted
	}

	cfg = cfg.WithDefaults()
	engineRate := ntaudio.SampleRate
	if srp, ok := r.(output.SampleRateProvider); ok && srp.SampleRate() > 0 {
		engineRate = srp.SampleRate()
	}
	if cfg.Direct && cfg.SampleRate != engineRate {
		// In direct mode we ask miniaudio to convert/resample to engineRate so the
		// callback matches the renderer's native block size 1:1.
		cfg.SampleRate = engineRate
	}
	if ss, ok := r.(output.SessionStarter); ok {
		ss.ResetSession()
	}

	initAhead := cfg.RenderAhead
	if initAhead <= 0 {
		if o.opts.NullBackend {
			initAhead = DefaultNullInitialAhead
		} else {
			initAhead = DefaultInitialAhead
		}
	}
	minAhead := cfg.MinRenderAhead
	if minAhead <= 0 {
		minAhead = DefaultMinAhead
	}
	maxAhead := cfg.MaxRenderAhead
	if maxAhead <= 0 {
		maxAhead = DefaultMaxAhead
	}
	if maxAhead < initAhead {
		maxAhead = initAhead * 2
	}

	var cr *cring.Ring
	var slot uint32
	hasSlot := false
	if cfg.Direct {
		maxBuf := max(cfg.PeriodFrames*8, 8192)
		o.directCursor = 0
		o.directL = make([]float32, maxBuf)
		o.directR = make([]float32, maxBuf)
	} else {
		if maxAhead > time.Hour {
			return cring.ErrAllocFailed
		}
		rawCap := ntaudio.DurationToFrames(maxAhead*4, max(cfg.SampleRate, 96000))
		if rawCap > cring.MaxCapacityFrames {
			return cring.ErrAllocFailed
		}
		minRingCap := max(65536, int(rawCap))
		var err error
		cr, err = cring.New(minRingCap, 2)
		if err != nil {
			return err
		}
	}

	// Assign all Output fields BEFORE publishing the direct callback slot or starting
	// the C audio callback thread so ntaudioGoDirectCallback observes them with
	// happens-before release/acquire ordering.
	o.cfg = cfg
	o.renderer = r
	o.engineRate = engineRate
	o.devRate = cfg.SampleRate
	o.periodFrames = cfg.PeriodFrames
	if cfg.Direct {
		var ok bool
		slot, ok = miniaudioc.RegisterDirectCallback(o.renderDirect)
		if !ok {
			o.renderer = nil
			return ErrTooManyDirectSlots
		}
		hasSlot = true
	}

	h, err := miniaudioc.OpenPlayback(
		o.opts.NullBackend,
		cfg.Direct,
		slot,
		cr,
		cfg.SampleRate,
		cfg.PeriodFrames,
	)
	if err != nil {
		if cr != nil {
			cr.Free()
		}
		if hasSlot {
			miniaudioc.ReleaseDirectCallback(slot)
		}
		o.renderer = nil
		return ErrDeviceInitFailed
	}

	devRate := h.SampleRate()
	if devRate <= 0 {
		devRate = cfg.SampleRate
	}
	if cfg.Direct && devRate != engineRate {
		h.Close()
		if hasSlot {
			miniaudioc.ReleaseDirectCallback(slot)
		}
		o.renderer = nil
		return fmt.Errorf("%w: direct mode requires device rate %d, got %d", ErrDeviceInitFailed, engineRate, devRate)
	}
	period := h.PeriodFrames()
	if period <= 0 {
		period = cfg.PeriodFrames
	}
	backendName := h.BackendName()

	latFrames := h.OutputLatencyFrames()
	if latFrames < period {
		latFrames = period
	}
	outLat := ntaudio.FramesToDuration(uint64(latFrames), devRate)
	o.outLatEngFrames = ntaudio.DurationToFrames(outLat, engineRate)

	var p *pump.Pump
	if !cfg.Direct {
		p = pump.New(r, cr, o.clock, pump.Config{
			EngineRate:    engineRate,
			DeviceRate:    devRate,
			PeriodFrames:  period,
			ChunkFrames:   256,
			InitialAhead:  initAhead,
			MinAhead:      minAhead,
			MaxAhead:      maxAhead,
			OutputLatency: outLat,
			PollInterval:  1 * time.Millisecond,
		})
		p.Prefill()
	} else {
		o.clock.Reset(engineRate)
		o.clock.Update(0, 0, o.outLatEngFrames, 0, uint64(period)*2, engineRate, true)
	}

	o.devRate = devRate
	o.periodFrames = period
	o.backendName = backendName
	o.handle = h
	o.cring = cr
	o.pump = p
	o.directSlot = slot
	o.hasDirectSlot = hasSlot
	o.deviceRestarts.Store(0)
	o.baseCallbacks = 0
	o.basePlayed = 0
	o.supStop = make(chan struct{})
	o.started = true
	if hasSlot {
		// Refresh release barrier after devRate/periodFrames are finalized, prior to ma_device_start.
		miniaudioc.RefreshDirectBarrier(slot)
	}

	if err := h.Start(); err != nil {
		o.started = false
		o.handle = nil
		o.cring = nil
		o.pump = nil
		o.renderer = nil
		h.Close()
		if cr != nil {
			cr.Free()
		}
		if hasSlot {
			miniaudioc.ReleaseDirectCallback(slot)
		}
		return ErrDeviceStartFailed
	}

	if p != nil {
		// Launch pump goroutine (Prefill already ran before ma_device_start).
		p.Start()
	}

	o.supWG.Add(1)
	go o.superviseDevice(o.supStop)
	return nil
}

func (o *Output) superviseDevice(stopCh chan struct{}) {
	defer o.supWG.Done()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	retryCooldown := 0
	for {
		select {
		case <-stopCh:
			return
		case <-ticker.C:
			o.mu.Lock()
			if !o.started || o.supStop != stopCh {
				o.mu.Unlock()
				return
			}
			needRestart := false
			if o.handle == nil {
				if retryCooldown > 0 {
					retryCooldown--
				} else {
					needRestart = true
				}
			} else if o.handle.TakeRouteDirty() {
				needRestart = true
			}
			if needRestart {
				if err := o.restartDeviceLocked(); err != nil {
					// Keep supervising while disconnected; retry after ~150 ms (3 ticks).
					retryCooldown = 2
				} else {
					retryCooldown = 0
				}
			}
			o.mu.Unlock()
		}
	}
}

// restartDeviceLocked handles default-device changes and device loss by closing
// the old ma_device, opening the replacement device, resetting & rebasing the
// ring/clock/depth at the new device rate from the current engine position
// (never fast-forwarding a backlog), and starting the new ma_device.
func (o *Output) restartDeviceLocked() error {
	if o.pump != nil {
		o.pump.SetPaused(true)
	}
	if oldH := o.handle; oldH != nil {
		o.baseCallbacks += oldH.Callbacks()
		o.basePlayed += oldH.PlayedFrames()
		o.handle = nil
		oldH.Close()
	}

	if o.reopenGateForT != nil && !o.reopenGateForT() {
		return fmt.Errorf("%w on route recovery", ErrDeviceInitFailed)
	}

	reqRate := o.cfg.SampleRate
	if o.cfg.Direct && o.engineRate > 0 {
		reqRate = o.engineRate
	} else if reqRate <= 0 {
		reqRate = o.devRate
	}
	reqPeriod := o.cfg.PeriodFrames
	if reqPeriod <= 0 {
		reqPeriod = o.periodFrames
	}
	newH, err := miniaudioc.OpenPlayback(
		o.opts.NullBackend,
		o.cfg.Direct,
		o.directSlot,
		o.cring,
		reqRate,
		reqPeriod,
	)
	if err != nil {
		return fmt.Errorf("%w on route recovery", ErrDeviceInitFailed)
	}

	newDevRate := newH.SampleRate()
	if newDevRate <= 0 {
		newDevRate = reqRate
	}
	if o.cfg.Direct && newDevRate != o.engineRate {
		newH.Close()
		o.clock.ReanchorEpochAndFloor(o.directCursor)
		return fmt.Errorf("%w on route recovery: direct mode device rate %d != engine rate %d",
			ErrDeviceInitFailed, newDevRate, o.engineRate)
	}
	newPeriod := newH.PeriodFrames()
	if newPeriod <= 0 {
		newPeriod = reqPeriod
	}
	newLatFrames := newH.OutputLatencyFrames()
	if newLatFrames < newPeriod {
		newLatFrames = newPeriod
	}
	newOutLat := ntaudio.FramesToDuration(uint64(newLatFrames), newDevRate)
	o.devRate = newDevRate
	o.periodFrames = newPeriod
	o.outLatEngFrames = ntaudio.DurationToFrames(newOutLat, o.engineRate)
	o.backendName = newH.BackendName()

	if o.pump != nil && o.cring != nil {
		o.pump.SetOutputLatency(newOutLat)
		o.pump.ResetAndRebase(func() {
			o.cring.Reset()
		}, newDevRate, newPeriod)
	} else if o.cfg.Direct {
		if o.hasDirectSlot {
			miniaudioc.RefreshDirectBarrier(o.directSlot)
		}
		o.clock.ReanchorEpochAndFloor(o.directCursor)
	}

	if err := newH.Start(); err != nil {
		newH.Close()
		if o.pump != nil {
			o.pump.SetPaused(true)
		}
		return fmt.Errorf("%w on route recovery", ErrDeviceStartFailed)
	}
	o.handle = newH
	o.deviceRestarts.Add(1)
	return nil
}

// SimulateRouteChange triggers the route-change / device-loss recovery path
// deterministically (used in integration tests).
func (o *Output) SimulateRouteChange() {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.handle != nil {
		o.handle.TriggerRouteDirty()
	}
}

// Stop halts playback, stops the pump goroutine, and releases C device & ring memory.
// Safe for concurrent callers (e.g. a signal handler racing with a deferred Stop()).
func (o *Output) Stop() error {
	o.mu.Lock()
	if !o.started {
		o.mu.Unlock()
		return nil
	}
	stopCh := o.supStop
	o.supStop = nil
	o.mu.Unlock()

	if stopCh != nil {
		close(stopCh)
	}
	o.supWG.Wait()

	o.mu.Lock()
	defer o.mu.Unlock()
	if !o.started {
		return nil
	}
	if o.pump != nil {
		o.pump.Stop()
		o.pump = nil
	}
	if o.handle != nil {
		o.handle.Close()
		o.handle = nil
	}
	if o.hasDirectSlot {
		miniaudioc.ReleaseDirectCallback(o.directSlot)
		o.hasDirectSlot = false
	}
	if o.cring != nil {
		o.cring.Free()
		o.cring = nil
	}
	o.renderer = nil
	o.started = false
	return nil
}

// Stats returns live telemetry for the active or most recent session.
func (o *Output) Stats() Stats {
	o.mu.Lock()
	defer o.mu.Unlock()
	st := Stats{
		Backend:          o.backendName,
		DeviceSampleRate: o.devRate,
		EngineSampleRate: o.engineRate,
		PeriodFrames:     o.periodFrames,
		Direct:           o.cfg.Direct,
		DeviceRestarts:   o.deviceRestarts.Load(),
		Callbacks:        o.baseCallbacks,
		PlayedFrames:     o.basePlayed,
	}
	if o.handle != nil {
		st.Callbacks += o.handle.Callbacks()
		st.PlayedFrames += o.handle.PlayedFrames()
		st.MaxCallbackDuration = o.handle.MaxCallbackDuration()
	}
	if o.pump != nil {
		st.Underruns = o.clock.Snapshot().Underruns
		st.RenderAheadFrames = o.pump.TargetDepthFrames()
	} else if o.cring != nil {
		st.Underruns = o.cring.Underruns()
	}
	return st
}

// renderDirect runs on the miniaudio C callback thread in Config.Direct mode.
// Zero allocations, zero locks.
func (o *Output) renderDirect(dstInterleaved []float32, frames int) {
	off := 0
	capChunk := len(o.directL)
	for off < frames {
		chunk := frames - off
		if chunk > capChunk {
			chunk = capChunk
		}
		l := o.directL[:chunk]
		r := o.directR[:chunk]
		clear(l)
		clear(r)
		o.renderer.Render(o.directCursor, l, r)
		for i := 0; i < chunk; i++ {
			lv := l[i]
			if math.IsNaN(float64(lv)) || math.IsInf(float64(lv), 0) {
				lv = 0
			}
			rv := r[i]
			if math.IsNaN(float64(rv)) || math.IsInf(float64(rv), 0) {
				rv = 0
			}
			base := (off + i) * 2
			dstInterleaved[base] = lv
			dstInterleaved[base+1] = rv
		}
		o.directCursor += uint64(chunk)
		off += chunk
	}
	per := uint64(o.periodFrames)
	o.clock.Update(o.directCursor, 0, o.outLatEngFrames, 0, per*2, o.engineRate, true)
}
