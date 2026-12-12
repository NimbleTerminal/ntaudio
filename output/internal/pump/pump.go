// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package pump

import (
	"math"
	"math/bits"
	"sync"
	"sync/atomic"
	"time"

	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/output"
)

// StreamSink is an optional per-emitter mono ring updated in lockstep with the
// master stereo ring (used by system-spatialized Apple mode).
type StreamSink struct {
	ID        ntaudio.StreamID
	Ring      MonoRingSink
	WritePos  uint64
	stalled   bool
	resampler MonoResampler
}

// MonoRingSink is implemented by mono emitter rings.
type MonoRingSink interface {
	Cap() uint64
	ReadPos() uint64
	Underruns() uint64
	WriteMono(writePos uint64, mono []float32) uint64
}

// StagedRingSink may be implemented by RingSink backends that support staging
// stereo sample data prior to atomically committing master + stream write cursors.
type StagedRingSink interface {
	RingSink
	StageStereo(writePos uint64, left, right []float32) uint64
	CommitWrite(next uint64)
}

// StagedMonoRingSink may be implemented by MonoRingSink backends that support
// staging mono sample data prior to atomically committing master + stream write cursors.
type StagedMonoRingSink interface {
	MonoRingSink
	StageMono(writePos uint64, mono []float32) uint64
	CommitWrite(next uint64)
}

// Config configures a render-ahead Pump instance.
type Config struct {
	EngineRate    int           // internal Renderer & Clock rate (default 48000)
	DeviceRate    int           // consumer ring rate (default EngineRate)
	PeriodFrames  int           // consumer callback period in device frames (default 256)
	ChunkFrames   int           // engine render block size (default 256)
	InitialAhead  time.Duration // initial render-ahead depth
	MinAhead      time.Duration // adaptive floor
	MaxAhead      time.Duration // adaptive ceiling
	OutputLatency time.Duration // downstream hardware/OS latency
	PollInterval  time.Duration // pump wakeup interval (default 2 ms)
	ExternalClock bool          // when true, consumer calls ReportPlayedAt directly (e.g. Apple host_time)
	// CommitWrites optionally commits staged master + stream write cursors under
	// a platform seqlock (used by Apple's pure-C first-pull alignment).
	CommitWrites func(master RingSink, masterNext uint64, streams []StreamSink, streamMask uint64)
}

func (c Config) withDefaults() Config {
	if c.EngineRate <= 0 {
		c.EngineRate = ntaudio.SampleRate
	}
	if c.DeviceRate <= 0 {
		c.DeviceRate = c.EngineRate
	}
	if c.PeriodFrames <= 0 {
		c.PeriodFrames = 256
	}
	if c.ChunkFrames <= 0 {
		c.ChunkFrames = 256
	}
	if c.InitialAhead <= 0 {
		c.InitialAhead = 20 * time.Millisecond
	}
	if c.MinAhead <= 0 {
		c.MinAhead = 15 * time.Millisecond
	}
	if c.MaxAhead <= 0 {
		c.MaxAhead = 80 * time.Millisecond
	}
	if c.PollInterval <= 0 {
		c.PollInterval = 2 * time.Millisecond
	}
	return c
}

// Pump drives a Renderer ahead of a RingSink on a dedicated Go goroutine,
// adapting depth on underruns and updating a LiveClock in EngineRate frames
// with zero steady-state heap allocations.
//
// Frame-domain contract:
//   - Ring cursors (writePos, ReadPos, AdaptiveDepth) count DeviceRate frames.
//   - Renderer (engineCursor) and LiveClock (PlayedFrames, NowFrames,
//     RenderAheadFrames, OutputLatencyFrames, AudibleFrame, SampleRate) always
//     count EngineRate frames, so sequencer segments, event timestamps, taps,
//     and PCM media anchors always share one monotonic timeline regardless of
//     hardware sample rate or route/device restarts.
type Pump struct {
	stepMu   sync.Mutex
	cfg      Config
	renderer output.Renderer
	ring     RingSink
	clock    *LiveClock
	depth    AdaptiveDepth

	engineCursor           uint64
	playedEngineFloor      uint64
	writePos               uint64
	lastReadPos            uint64
	hasReadSample          bool
	lastReportFrames       uint64
	lastReportElapsed      time.Duration
	lastClockAnchorElapsed time.Duration
	hasReportElapsed       bool

	baseUnderruns     uint64
	lastRingUnderruns uint64
	pausedUnderruns   uint64

	outputLatDur  atomic.Int64  // time.Duration nanoseconds
	outputLatEngF atomic.Uint64 // OutputLatency in EngineRate frames
	periodF       atomic.Uint64 // PeriodFrames in DeviceRate frames

	needResample bool
	resampler    StereoResampler

	engL    []float32
	engR    []float32
	devL    []float32
	devR    []float32
	mono    []float32
	devMono []float32

	streamsPtr     atomic.Pointer[[]StreamSink]
	pendingStreams atomic.Pointer[[]StreamSink]

	paused  atomic.Bool
	stopCh  chan struct{}
	stopped atomic.Bool
	wg      sync.WaitGroup
}

func resampledBufferCap(chunkFrames, engineRate, deviceRate int) int {
	if deviceRate <= 0 || engineRate <= 0 || deviceRate == engineRate {
		return chunkFrames
	}
	ratio := float64(deviceRate) / float64(engineRate)
	return int(math.Ceil(float64(chunkFrames)*ratio)) + 16
}

func depthConfigForRate(cfg Config, ringCap uint64) DepthConfig {
	return DepthConfig{
		SampleRate:         cfg.DeviceRate,
		InitialAhead:       cfg.InitialAhead,
		MinAhead:           cfg.MinAhead,
		MaxAhead:           cfg.MaxAhead,
		HealthyWindow:      30 * time.Second,
		PeriodFrames:       uint64(cfg.PeriodFrames),
		RingCapacityFrames: ringCap,
	}
}

// New constructs a Pump for renderer and ring using clock (creating one if nil).
func New(renderer output.Renderer, ring RingSink, clock *LiveClock, cfg Config) *Pump {
	cfg = cfg.withDefaults()
	if clock == nil {
		clock = NewLiveClock(cfg.EngineRate)
	} else {
		clock.Reset(cfg.EngineRate)
	}

	depth := NewAdaptiveDepth(depthConfigForRate(cfg, ring.Cap()))
	needResample := cfg.DeviceRate != cfg.EngineRate
	devCap := resampledBufferCap(cfg.ChunkFrames, cfg.EngineRate, cfg.DeviceRate)

	p := &Pump{
		cfg:          cfg,
		renderer:     renderer,
		ring:         ring,
		clock:        clock,
		depth:        depth,
		needResample: needResample,
		resampler:    NewStereoResampler(cfg.EngineRate, cfg.DeviceRate),
		engL:         make([]float32, cfg.ChunkFrames),
		engR:         make([]float32, cfg.ChunkFrames),
		devL:         make([]float32, devCap),
		devR:         make([]float32, devCap),
		mono:         make([]float32, cfg.ChunkFrames),
		devMono:      make([]float32, devCap),
		stopCh:       make(chan struct{}),
	}
	outLatEng := ntaudio.DurationToFrames(cfg.OutputLatency, cfg.EngineRate)
	p.outputLatDur.Store(int64(cfg.OutputLatency))
	p.outputLatEngF.Store(outLatEng)
	p.periodF.Store(uint64(cfg.PeriodFrames))

	aheadEng := p.devToEngFrames(depth.TargetFrames())
	maxInterpEng := p.devToEngFrames(uint64(cfg.PeriodFrames) * 2)
	p.clock.Update(0, aheadEng, outLatEng, 0, maxInterpEng, cfg.EngineRate, false)
	return p
}

// devToEngFrames converts a DeviceRate frame count to EngineRate frames with
// 128-bit intermediate precision (never overflows uint64).
func (p *Pump) devToEngFrames(devF uint64) uint64 {
	if devF == 0 || p.cfg.DeviceRate <= 0 || p.cfg.DeviceRate == p.cfg.EngineRate {
		return devF
	}
	eng := uint64(p.cfg.EngineRate)
	dev := uint64(p.cfg.DeviceRate)
	hi, lo := bits.Mul64(devF, eng)
	half := dev / 2
	var carry uint64
	lo, carry = bits.Add64(lo, half, 0)
	hi += carry
	q, _ := bits.Div64(hi, lo, dev)
	return q
}

// enginePlayedAtLocked maps a consumer DeviceRate ring read cursor rd onto the
// continuous EngineRate timeline anchored at p.engineCursor. Caller must hold stepMu.
func (p *Pump) enginePlayedAtLocked(rd uint64) uint64 {
	var played uint64
	if p.writePos >= rd {
		bufferedDev := p.writePos - rd
		bufferedEng := p.devToEngFrames(bufferedDev)
		if p.engineCursor > bufferedEng {
			played = p.engineCursor - bufferedEng
		}
	} else {
		// A consumer ring read cursor cannot exceed writePos within the current
		// ring epoch; clamp at engineCursor so a stale pre-reset read never jumps
		// the clock ahead of rendered audio.
		played = p.engineCursor
	}
	if played < p.playedEngineFloor {
		return p.playedEngineFloor
	}
	p.playedEngineFloor = played
	return played
}

// totalUnderrunsLocked accumulates monotonic session underruns even if the
// underlying hardware ring was reset on a route change or interruption, while
// discounting consumer underruns accrued while the pump was intentionally paused.
// Caller must hold stepMu.
func (p *Pump) totalUnderrunsLocked(rawRingUnderruns uint64) uint64 {
	if rawRingUnderruns < p.lastRingUnderruns {
		rawRingUnderruns = p.lastRingUnderruns
	} else if p.paused.Load() && rawRingUnderruns > p.lastRingUnderruns {
		p.pausedUnderruns += rawRingUnderruns - p.lastRingUnderruns
	}
	p.lastRingUnderruns = rawRingUnderruns
	total := p.baseUnderruns + rawRingUnderruns
	if total <= p.pausedUnderruns {
		return 0
	}
	return total - p.pausedUnderruns
}

// Clock returns the LiveClock maintained by p.
func (p *Pump) Clock() *LiveClock {
	return p.clock
}

// TargetDepthFrames returns the current adaptive render-ahead target in device frames.
func (p *Pump) TargetDepthFrames() uint64 {
	p.stepMu.Lock()
	defer p.stepMu.Unlock()
	return p.depth.TargetFrames()
}

// SetOutputLatency updates the downstream platform latency reported through Clock.
func (p *Pump) SetOutputLatency(d time.Duration) {
	p.stepMu.Lock()
	engRate := p.cfg.EngineRate
	p.stepMu.Unlock()
	p.outputLatDur.Store(int64(d))
	p.outputLatEngF.Store(ntaudio.DurationToFrames(d, engRate))
}

// SetPeriodFrames updates the consumer callback period floor dynamically.
func (p *Pump) SetPeriodFrames(periodFrames int) {
	if periodFrames > 0 {
		p.periodF.Store(uint64(periodFrames))
	}
}

// SetDeviceFormat updates the consumer device sample rate and callback slice
// quantum in-place without resetting or freeing active SPSC rings. Safe to call
// on live route changes when rings remain attached.
func (p *Pump) SetDeviceFormat(deviceRate, periodFrames int) {
	p.stepMu.Lock()
	defer p.stepMu.Unlock()
	if p.stopped.Load() {
		return
	}
	p.reconfigureDeviceLocked(deviceRate, periodFrames, false)
}

func (p *Pump) reconfigureDeviceLocked(deviceRate, periodFrames int, rebased bool) {
	if deviceRate <= 0 {
		deviceRate = p.cfg.DeviceRate
	}
	if periodFrames <= 0 {
		periodFrames = int(p.periodF.Load())
		if periodFrames <= 0 {
			periodFrames = p.cfg.PeriodFrames
		}
	}
	rateChanged := deviceRate != p.cfg.DeviceRate
	if rateChanged && !rebased {
		// Pin current engine played floor before changing buffered ratio math.
		refFrames := p.ring.ReadPos()
		if p.cfg.ExternalClock && p.hasReportElapsed {
			refFrames = p.lastReportFrames
		}
		_ = p.enginePlayedAtLocked(refFrames)
	}
	p.cfg.DeviceRate = deviceRate
	p.cfg.PeriodFrames = periodFrames
	p.periodF.Store(uint64(periodFrames))

	devCap := resampledBufferCap(p.cfg.ChunkFrames, p.cfg.EngineRate, deviceRate)
	if len(p.devL) < devCap {
		p.devL = make([]float32, devCap)
		p.devR = make([]float32, devCap)
		p.devMono = make([]float32, devCap)
	}

	needResample := deviceRate != p.cfg.EngineRate
	if rateChanged || rebased || needResample != p.needResample {
		p.needResample = needResample
		p.resampler.Reset(p.cfg.EngineRate, deviceRate)
		p.drainPendingStreamsLocked()
		if sp := p.streamsPtr.Load(); sp != nil {
			streams := *sp
			for i := range streams {
				streams[i].resampler.Reset(p.cfg.EngineRate, deviceRate)
			}
		}
	}

	if rateChanged {
		p.depth.ReconfigureRate(depthConfigForRate(p.cfg, p.ring.Cap()))
	} else {
		p.depth.ReconfigurePeriod(uint64(periodFrames), p.ring.Cap())
	}
}

// SetPaused suspends or resumes pumping (e.g. during OS audio interruptions or
// background tabs). Acquires stepMu so any in-flight Step() finishes before
// SetPaused(true) returns.
func (p *Pump) SetPaused(paused bool) {
	p.stepMu.Lock()
	if p.stopped.Load() {
		p.stepMu.Unlock()
		return
	}
	wasPaused := p.paused.Load()
	if paused && !wasPaused {
		// Record any genuine pre-pause underruns before marking paused=true.
		_ = p.totalUnderrunsLocked(p.ring.Underruns())
	} else if !paused && wasPaused {
		// Discount underruns accrued while intentionally paused and rebase
		// AdaptiveDepth so resuming a hidden browser tab never inflates latency!
		rd := p.ring.ReadPos()
		underruns := p.totalUnderrunsLocked(p.ring.Underruns())
		p.paused.Store(false)
		p.depth.Rebase(rd, underruns)
		p.stepMu.Unlock()
		return
	}
	p.paused.Store(paused)
	if paused && !p.cfg.ExternalClock {
		rd := p.ring.ReadPos()
		played := p.enginePlayedAtLocked(rd)
		ahead := p.devToEngFrames(p.depth.TargetFrames())
		underruns := p.totalUnderrunsLocked(p.ring.Underruns())
		maxInterp := p.devToEngFrames(p.periodF.Load() * 2)
		p.clock.Update(played, ahead, p.outputLatEngF.Load(), underruns, maxInterp, p.cfg.EngineRate, false)
	}
	p.stepMu.Unlock()
}

// SetStreams atomically updates the set of auxiliary mono emitter rings pumped
// alongside master, preserving WritePos and resampler state for existing streams
// and pre-aligning newly added stream rings to the current target render-ahead depth.
// Must only be called from control/lifecycle threads, never from inside
// Renderer.Render or StreamRenderer.RenderStream.
func (p *Pump) SetStreams(streams []StreamSink) {
	if p.stopped.Load() {
		return
	}
	cp := make([]StreamSink, len(streams))
	copy(cp, streams)
	p.pendingStreams.Store(&cp)
	p.stepMu.Lock()
	defer p.stepMu.Unlock()
	if !p.stopped.Load() {
		p.drainPendingStreamsLocked()
	}
}

func (p *Pump) drainPendingStreamsLocked() {
	pend := p.pendingStreams.Swap(nil)
	if pend == nil || p.stopped.Load() {
		return
	}
	streams := *pend
	var prev []StreamSink
	if oldPtr := p.streamsPtr.Load(); oldPtr != nil {
		prev = *oldPtr
	}
	masterRd := p.ring.ReadPos()
	targetAhead := uint64(0)
	if p.writePos > masterRd {
		targetAhead = p.writePos - masterRd
	}
	zeros := p.mono[:min(len(p.mono), 256)]
	clear(zeros)

	cp := make([]StreamSink, len(streams))
	for i, s := range streams {
		cp[i] = StreamSink{
			ID:        s.ID,
			Ring:      s.Ring,
			WritePos:  s.WritePos,
			resampler: NewMonoResampler(p.cfg.EngineRate, p.cfg.DeviceRate),
		}
		found := false
		for _, old := range prev {
			if old.ID == s.ID && old.Ring == s.Ring {
				cp[i].WritePos = old.WritePos
				cp[i].stalled = old.stalled
				cp[i].resampler = old.resampler
				found = true
				break
			}
		}
		if !found {
			if p.needResample {
				cp[i].resampler.SyncPhaseFrom(p.resampler)
			}
			if s.Ring != nil && p.writePos > 0 {
				// Pre-fill initial silence to match Master's buffered depth so a newly
				// attached AVAudioSourceNode plays in lockstep without underrunning.
				rd := s.Ring.ReadPos()
				wp := rd
				rem := targetAhead
				for rem > 0 {
					step := min(uint64(len(zeros)), rem)
					wp = s.Ring.WriteMono(wp, zeros[:step])
					rem -= step
				}
				cp[i].WritePos = wp
			}
		}
	}
	p.streamsPtr.Store(&cp)
}

// TrimStreamForAttach trims surplus unconsumed frames on an unpulled stream ring
// (without resetting or zero-filling valid rendered audio) or resets a stream
// that stalled while unattached for hundreds of milliseconds.
func (p *Pump) TrimStreamForAttach(streamID ntaudio.StreamID, trimRead func(newRead uint64), resetStalled func()) {
	p.stepMu.Lock()
	defer p.stepMu.Unlock()
	if p.stopped.Load() {
		return
	}

	p.drainPendingStreamsLocked()
	sp := p.streamsPtr.Load()
	if sp == nil {
		return
	}
	streams := *sp
	for i := range streams {
		if streams[i].ID != streamID || streams[i].Ring == nil {
			continue
		}
		rd := p.ring.ReadPos()
		want := uint64(0)
		if p.writePos > rd {
			want = p.writePos - rd
		}
		stRd := streams[i].Ring.ReadPos()
		stBuf := uint64(0)
		if streams[i].WritePos > stRd {
			stBuf = streams[i].WritePos - stRd
		}
		if !streams[i].stalled {
			if stRd == 0 && stBuf > want && trimRead != nil {
				trimRead(streams[i].WritePos - want)
			}
			return
		}
		if resetStalled != nil {
			resetStalled()
		}
		streams[i].stalled = false
		streams[i].resampler.Reset(p.cfg.EngineRate, p.cfg.DeviceRate)
		if p.needResample {
			streams[i].resampler.SyncPhaseFrom(p.resampler)
		}
		rdAfter := p.ring.ReadPos()
		wantAfter := uint64(0)
		if p.writePos > rdAfter {
			wantAfter = p.writePos - rdAfter
		}
		zeros := p.mono[:min(len(p.mono), 256)]
		clear(zeros)
		wp := uint64(0)
		rem := wantAfter
		for rem > 0 {
			step := min(uint64(len(zeros)), rem)
			wp = streams[i].Ring.WriteMono(wp, zeros[:step])
			rem -= step
		}
		streams[i].WritePos = wp
		return
	}
}

// ReportPlayedAt updates the LiveClock from an explicit consumer ring read-frame
// count and monotonic elapsed timestamp (used by Apple host_time telemetry).
// Serialized under stepMu so LiveClock never sees concurrent writers.
func (p *Pump) ReportPlayedAt(ringReadFrames uint64, elapsed time.Duration) {
	p.stepMu.Lock()
	defer p.stepMu.Unlock()
	if p.stopped.Load() {
		return
	}

	if ringReadFrames > p.writePos {
		// Stale telemetry sampled before a concurrent ring reset / rebase; discard.
		return
	}
	if p.hasReportElapsed && ringReadFrames < p.lastReportFrames {
		// Out-of-order telemetry delivery from an earlier ring read; discard.
		return
	}

	nowElapsed := p.clock.ElapsedSinceEpoch()
	devRate := max(1, p.cfg.DeviceRate)
	maxLead := max(6*ntaudio.FramesToDuration(p.periodF.Load(), devRate), 80*time.Millisecond)
	clampedLead := false
	if elapsed > nowElapsed+maxLead {
		elapsed = nowElapsed + maxLead
		clampedLead = true
	}
	if p.hasReportElapsed && !clampedLead && elapsed < p.lastReportElapsed {
		// Out-of-order telemetry delivery from a concurrent poller; discard.
		return
	}
	p.lastReportFrames = ringReadFrames
	if clampedLead {
		if nowElapsed > p.lastReportElapsed {
			p.lastReportElapsed = nowElapsed
		}
	} else {
		p.lastReportElapsed = elapsed
	}
	p.lastClockAnchorElapsed = elapsed
	p.hasReportElapsed = true

	underruns := p.totalUnderrunsLocked(p.ring.Underruns())
	playedEng := p.enginePlayedAtLocked(ringReadFrames)
	aheadEng := p.devToEngFrames(p.depth.TargetFrames())
	maxInterpEng := p.devToEngFrames(p.periodF.Load() * 2)
	running := !p.paused.Load() && !p.stopped.Load()
	p.clock.UpdateAt(
		playedEng,
		elapsed,
		aheadEng,
		p.outputLatEngF.Load(),
		underruns,
		maxInterpEng,
		p.cfg.EngineRate,
		running,
	)
}

// Prefill synchronously renders initial render-ahead frames into the ring before
// starting the platform audio thread so callback #1 never underruns.
func (p *Pump) Prefill() {
	p.Step()
}

// ResetAndRebase atomically resets the consumer ring(s) via resetRings (while
// neither producer nor consumer is active), updates device rate & period,
// rebases AdaptiveDepth and LiveClock without losing cumulative underruns or
// stalling NowFrames, unpauses the pump, and prefills render-ahead audio from
// the current engineCursor.
// PrepareResetAndRebase performs the ring-reset, resampler reconfiguration,
// clock rebase, and unpausing phase of ResetAndRebase without invoking
// Renderer.Render, allowing callers to release outer ring locks before calling
// FinishPrefill.
func (p *Pump) PrepareResetAndRebase(resetRings func(), deviceRate, periodFrames int) {
	p.stepMu.Lock()
	defer p.stepMu.Unlock()
	if p.stopped.Load() {
		return
	}

	rdBefore := p.ring.ReadPos()
	_ = p.enginePlayedAtLocked(rdBefore)
	totalUnder := p.totalUnderrunsLocked(p.ring.Underruns())

	if resetRings != nil {
		resetRings()
	}
	p.baseUnderruns = totalUnder
	p.lastRingUnderruns = 0
	p.pausedUnderruns = 0
	p.writePos = 0
	p.lastReadPos = 0
	p.hasReadSample = false
	p.lastReportFrames = 0
	p.lastReportElapsed = 0
	p.lastClockAnchorElapsed = 0
	p.hasReportElapsed = false
	p.drainPendingStreamsLocked()
	if sp := p.streamsPtr.Load(); sp != nil {
		streams := *sp
		for i := range streams {
			streams[i].WritePos = 0
			streams[i].stalled = false
		}
	}

	p.reconfigureDeviceLocked(deviceRate, periodFrames, true)
	p.depth.Rebase(0, totalUnder)

	if p.engineCursor > p.playedEngineFloor {
		p.playedEngineFloor = p.engineCursor
	}
	p.clock.ReanchorEpochAndFloor(p.playedEngineFloor)
	p.paused.Store(false)
}

// PrepareFlushForRateChange performs the ring-reset, resampler reconfiguration,
// and clock rebase phase of FlushForRateChange without invoking Renderer.Render,
// allowing callers to release outer ring locks before calling FinishPrefill.
func (p *Pump) PrepareFlushForRateChange(resetRings func(), deviceRate, periodFrames int) {
	p.stepMu.Lock()
	defer p.stepMu.Unlock()
	if p.stopped.Load() {
		return
	}

	rdBefore := p.ring.ReadPos()
	_ = p.enginePlayedAtLocked(rdBefore)
	totalUnder := p.totalUnderrunsLocked(p.ring.Underruns())

	if resetRings != nil {
		resetRings()
	}
	p.baseUnderruns = totalUnder
	p.lastRingUnderruns = 0
	p.pausedUnderruns = 0
	p.writePos = 0
	p.lastReadPos = 0
	p.hasReadSample = false
	p.lastReportFrames = 0
	p.lastReportElapsed = 0
	p.lastClockAnchorElapsed = 0
	p.hasReportElapsed = false
	p.drainPendingStreamsLocked()
	if sp := p.streamsPtr.Load(); sp != nil {
		streams := *sp
		for i := range streams {
			streams[i].WritePos = 0
			streams[i].stalled = false
		}
	}

	p.reconfigureDeviceLocked(deviceRate, periodFrames, true)
	p.depth.Rebase(0, totalUnder)

	if p.engineCursor > p.playedEngineFloor {
		p.playedEngineFloor = p.engineCursor
	}
	p.clock.ReanchorEpochAndFloor(p.playedEngineFloor)
}

// FinishPrefill renders the initial/rebased target depth when not paused and
// publishes the updated external-clock snapshot.
func (p *Pump) FinishPrefill() {
	p.stepMu.Lock()
	defer p.stepMu.Unlock()
	if p.stopped.Load() {
		return
	}

	isPaused := p.paused.Load()
	if !isPaused {
		p.stepLocked()
	}
	if p.cfg.ExternalClock {
		totalUnder := p.totalUnderrunsLocked(p.ring.Underruns())
		aheadEng := p.devToEngFrames(p.depth.TargetFrames())
		maxInterpEng := p.devToEngFrames(p.periodF.Load() * 2)
		if p.hasReportElapsed {
			playedEng := p.enginePlayedAtLocked(p.lastReportFrames)
			p.clock.UpdateAt(
				playedEng,
				p.lastClockAnchorElapsed,
				aheadEng,
				p.outputLatEngF.Load(),
				totalUnder,
				maxInterpEng,
				p.cfg.EngineRate,
				!isPaused && !p.stopped.Load(),
			)
		} else {
			p.clock.Update(p.playedEngineFloor, aheadEng, p.outputLatEngF.Load(), totalUnder, maxInterpEng, p.cfg.EngineRate, false)
		}
	}
}

func (p *Pump) ResetAndRebase(resetRings func(), deviceRate, periodFrames int) {
	p.PrepareResetAndRebase(resetRings, deviceRate, periodFrames)
	p.FinishPrefill()
}

// FlushForRateChange atomically flushes old-rate samples from the consumer
// ring(s) via resetRings (while neither producer nor consumer is active),
// reconfigures resamplers and AdaptiveDepth for deviceRate & periodFrames,
// rebases LiveClock's floor without altering paused state, and prefills fresh
// audio at deviceRate when the pump is not paused.
func (p *Pump) FlushForRateChange(resetRings func(), deviceRate, periodFrames int) {
	p.PrepareFlushForRateChange(resetRings, deviceRate, periodFrames)
	p.FinishPrefill()
}

// RebaseRing resets the pump's ring write cursor to 0 and rebases AdaptiveDepth
// and LiveClock after an external ring reset. Prefer ResetAndRebase when device
// rate or period may also have changed.
func (p *Pump) RebaseRing() {
	p.stepMu.Lock()
	if p.stopped.Load() {
		p.stepMu.Unlock()
		return
	}
	totalUnder := p.totalUnderrunsLocked(p.ring.Underruns())
	p.baseUnderruns = totalUnder
	p.lastRingUnderruns = 0
	p.pausedUnderruns = 0
	p.writePos = 0
	p.lastReadPos = 0
	p.hasReadSample = false
	p.lastReportFrames = 0
	p.lastReportElapsed = 0
	p.lastClockAnchorElapsed = 0
	p.hasReportElapsed = false
	p.drainPendingStreamsLocked()
	if sp := p.streamsPtr.Load(); sp != nil {
		streams := *sp
		for i := range streams {
			streams[i].WritePos = 0
			streams[i].resampler.Reset(p.cfg.EngineRate, p.cfg.DeviceRate)
		}
	}
	p.resampler.Reset(p.cfg.EngineRate, p.cfg.DeviceRate)
	p.depth.Rebase(0, totalUnder)
	if p.engineCursor > p.playedEngineFloor {
		p.playedEngineFloor = p.engineCursor
	}
	p.clock.ReanchorEpochAndFloor(p.playedEngineFloor)
	p.stepMu.Unlock()
}

// FlushControlChunk renders one 64-frame quantum into the ring (if free space
// permits) even when buffered >= targetAhead so queued transport Stop/Seek/Play
// commands take effect immediately before a suspend or right on resume.
func (p *Pump) FlushControlChunk() {
	p.stepMu.Lock()
	defer p.stepMu.Unlock()
	if p.stopped.Load() {
		return
	}
	rd := p.ring.ReadPos()
	if p.writePos < rd {
		p.writePos = rd
	}
	buffered := p.writePos - rd
	freeSpace := uint64(0)
	if p.ring.Cap() > buffered {
		freeSpace = p.ring.Cap() - buffered
	}
	const q = ntaudio.SynthBlockFrames
	if !p.needResample {
		if freeSpace < q {
			return
		}
		l := p.engL[:q]
		r := p.engR[:q]
		clear(l)
		clear(r)
		p.renderer.Render(p.engineCursor, l, r)
		sanitizeStereoInPlace(l, r)
		streams, streamMask := p.stageStreamsLocked(p.engineCursor, q)
		p.engineCursor += q
		p.writeAndCommitChunkLocked(l, r, streams, streamMask)
	} else {
		if freeSpace < uint64(len(p.devL)) {
			return
		}
		l := p.engL[:q]
		r := p.engR[:q]
		clear(l)
		clear(r)
		p.renderer.Render(p.engineCursor, l, r)
		sanitizeStereoInPlace(l, r)
		streams, streamMask := p.stageStreamsLocked(p.engineCursor, q)
		p.engineCursor += q
		outN := p.resampler.Process(l, r, p.devL, p.devR)
		if outN > 0 {
			p.writeAndCommitChunkLocked(p.devL[:outN], p.devR[:outN], streams, streamMask)
		} else if streamMask != 0 {
			p.commitStagedStreamsOnlyLocked(streams, streamMask)
		}
	}
}

// FlushLiveChunk performs a synchronous fill up to targetAhead and, when the
// ring is already full to targetAhead, renders one immediate 64-frame quantum
// (capped at targetAhead + 2*PeriodFrames) so interactive NoteOn/CC events enter
// the ring without waiting for the next timer or worklet clock report. No-op
// when paused or stopped; performs zero heap allocations.
func (p *Pump) FlushLiveChunk() {
	p.stepMu.Lock()
	defer p.stepMu.Unlock()
	if p.stopped.Load() || p.paused.Load() {
		return
	}
	if p.stepLocked() > 0 {
		return
	}
	rd := p.ring.ReadPos()
	if p.writePos < rd {
		p.writePos = rd
	}
	buffered := p.writePos - rd
	maxLiveAhead := p.depth.TargetFrames() + p.periodF.Load()*2
	if buffered >= maxLiveAhead {
		return
	}
	freeSpace := uint64(0)
	if p.ring.Cap() > buffered {
		freeSpace = p.ring.Cap() - buffered
	}
	const q = ntaudio.SynthBlockFrames
	if !p.needResample {
		if freeSpace < q {
			return
		}
		l := p.engL[:q]
		r := p.engR[:q]
		clear(l)
		clear(r)
		p.renderer.Render(p.engineCursor, l, r)
		sanitizeStereoInPlace(l, r)
		streams, streamMask := p.stageStreamsLocked(p.engineCursor, q)
		p.engineCursor += q
		p.writeAndCommitChunkLocked(l, r, streams, streamMask)
	} else {
		if freeSpace < uint64(len(p.devL)) {
			return
		}
		l := p.engL[:q]
		r := p.engR[:q]
		clear(l)
		clear(r)
		p.renderer.Render(p.engineCursor, l, r)
		sanitizeStereoInPlace(l, r)
		streams, streamMask := p.stageStreamsLocked(p.engineCursor, q)
		p.engineCursor += q
		outN := p.resampler.Process(l, r, p.devL, p.devR)
		if outN > 0 {
			p.writeAndCommitChunkLocked(p.devL[:outN], p.devR[:outN], streams, streamMask)
		} else if streamMask != 0 {
			p.commitStagedStreamsOnlyLocked(streams, streamMask)
		}
	}
}

// Step performs one non-blocking render-ahead fill pass and clock update with
// zero heap allocations. Safe to call manually in deterministic pump tests or
// from a custom JS/WASM Worker timer loop.
func (p *Pump) Step() int {
	p.stepMu.Lock()
	defer p.stepMu.Unlock()
	return p.stepLocked()
}

func (p *Pump) stepLocked() int {
	if p.stopped.Load() {
		return 0
	}
	if p.paused.Load() {
		if !p.cfg.ExternalClock {
			rd := p.ring.ReadPos()
			played := p.enginePlayedAtLocked(rd)
			ahead := p.devToEngFrames(p.depth.TargetFrames())
			underruns := p.totalUnderrunsLocked(p.ring.Underruns())
			maxInterp := p.devToEngFrames(p.periodF.Load() * 2)
			p.clock.Update(played, ahead, p.outputLatEngF.Load(), underruns, maxInterp, p.cfg.EngineRate, false)
		}
		return 0
	}

	per := p.periodF.Load()
	if per != p.depth.periodFrames {
		p.depth.ReconfigurePeriod(per, p.ring.Cap())
	}

	rd := p.ring.ReadPos()
	underruns := p.totalUnderrunsLocked(p.ring.Underruns())
	targetAhead := p.depth.Observe(rd, underruns)

	if p.writePos < rd {
		p.writePos = rd
	}

	capFrames := p.ring.Cap()
	totalWritten := 0

	for {
		buffered := p.writePos - rd
		if buffered >= targetAhead {
			break
		}
		needDev := targetAhead - buffered
		freeSpace := uint64(0)
		if capFrames > buffered {
			freeSpace = capFrames - buffered
		}

		if !p.needResample {
			chunk := uint64(p.cfg.ChunkFrames)
			if chunk > needDev {
				aligned := ((needDev + ntaudio.SynthBlockFrames - 1) / ntaudio.SynthBlockFrames) * ntaudio.SynthBlockFrames
				if aligned < chunk {
					chunk = aligned
				}
			}
			if chunk > freeSpace {
				chunk = freeSpace
			}
			if chunk == 0 {
				break
			}
			n := int(chunk)
			l := p.engL[:n]
			r := p.engR[:n]
			for i := range l {
				l[i] = 0
				r[i] = 0
			}
			p.renderer.Render(p.engineCursor, l, r)
			sanitizeStereoInPlace(l, r)
			streams, streamMask := p.stageStreamsLocked(p.engineCursor, n)
			p.engineCursor += chunk
			p.writeAndCommitChunkLocked(l, r, streams, streamMask)
			totalWritten += n
		} else {
			maxOut := uint64(len(p.devL))
			if freeSpace < maxOut {
				break
			}
			nEng := p.cfg.ChunkFrames
			l := p.engL[:nEng]
			r := p.engR[:nEng]
			for i := range l {
				l[i] = 0
				r[i] = 0
			}
			p.renderer.Render(p.engineCursor, l, r)
			sanitizeStereoInPlace(l, r)
			streams, streamMask := p.stageStreamsLocked(p.engineCursor, nEng)
			p.engineCursor += uint64(nEng)

			outN := p.resampler.Process(l, r, p.devL, p.devR)
			if outN > 0 {
				p.writeAndCommitChunkLocked(p.devL[:outN], p.devR[:outN], streams, streamMask)
				totalWritten += outN
			} else if streamMask != 0 {
				p.commitStagedStreamsOnlyLocked(streams, streamMask)
			}
		}

		rd = p.ring.ReadPos()
		if p.writePos < rd {
			p.writePos = rd
		}
	}

	if !p.cfg.ExternalClock {
		rdNow := p.ring.ReadPos()
		if !p.hasReadSample || rdNow != p.lastReadPos || totalWritten > 0 {
			p.hasReadSample = true
			p.lastReadPos = rdNow
			played := p.enginePlayedAtLocked(rdNow)
			ahead := p.devToEngFrames(p.depth.TargetFrames())
			underNow := p.totalUnderrunsLocked(p.ring.Underruns())
			maxInterp := p.devToEngFrames(per * 2)
			p.clock.Update(played, ahead, p.outputLatEngF.Load(), underNow, maxInterp, p.cfg.EngineRate, true)
		}
	}
	return totalWritten
}

func (p *Pump) writeAndCommitChunkLocked(left, right []float32, streams []StreamSink, streamMask uint64) {
	if stagedMaster, ok := p.ring.(StagedRingSink); ok {
		nextMaster := stagedMaster.StageStereo(p.writePos, left, right)
		p.writePos = nextMaster
		if p.cfg.CommitWrites != nil {
			p.cfg.CommitWrites(p.ring, nextMaster, streams, streamMask)
			return
		}
		stagedMaster.CommitWrite(nextMaster)
	} else {
		p.writePos = p.ring.WriteStereo(p.writePos, left, right)
		if p.cfg.CommitWrites != nil {
			p.cfg.CommitWrites(nil, p.writePos, streams, streamMask)
			return
		}
	}
	p.commitStagedStreamsOnlyLocked(streams, streamMask)
}

func (p *Pump) commitStagedStreamsOnlyLocked(streams []StreamSink, streamMask uint64) {
	if streamMask == 0 {
		return
	}
	if p.cfg.CommitWrites != nil {
		p.cfg.CommitWrites(nil, p.writePos, streams, streamMask)
		return
	}
	for streamMask != 0 {
		tz := bits.TrailingZeros64(streamMask)
		if sm, ok := streams[tz].Ring.(StagedMonoRingSink); ok {
			sm.CommitWrite(streams[tz].WritePos)
		}
		streamMask &^= uint64(1) << tz
	}
}

func (p *Pump) stageStreamsLocked(start uint64, frames int) ([]StreamSink, uint64) {
	p.drainPendingStreamsLocked()
	sp := p.streamsPtr.Load()
	if sp == nil {
		return nil, 0
	}
	streams := *sp
	buf := p.mono[:frames]

	// Keep ~500 ms of rendered headroom (capped safely below ring capacity at high
	// device sample rates such as 192/384 kHz) for unattached emitter streams while
	// Swift constructs and connects AVAudioSourceNodes.
	masterRd := p.ring.ReadPos()
	masterBuf := uint64(0)
	if p.writePos > masterRd {
		masterBuf = p.writePos - masterRd
	}
	halfSec := uint64(max(p.cfg.DeviceRate, 48000)) / 2
	maxStreamBuf := max(p.depth.TargetFrames(), masterBuf) + max(halfSec, p.periodF.Load()*4)
	minWriteRoom := uint64(frames)
	if p.needResample {
		minWriteRoom = uint64(len(p.devMono))
	}

	var stagedMask uint64
	for i := range streams {
		st := &streams[i]
		rd := st.Ring.ReadPos()
		if st.stalled && rd == 0 {
			continue
		}
		if st.stalled && rd > 0 {
			// Consumer resumed pulling without re-acquiring/resetting its SPSC ring
			// (only the consumer may advance ReadPos, so pre-stall buffered samples drain first):
			st.stalled = false
			st.resampler.Reset(p.cfg.EngineRate, p.cfg.DeviceRate)
			if p.needResample {
				st.resampler.SyncPhaseFrom(p.resampler)
			}
		}
		if st.WritePos < rd {
			st.WritePos = rd
		}
		buffered := st.WritePos - rd
		ringCap := st.Ring.Cap()
		streamLimit := maxStreamBuf
		if ringCap > minWriteRoom {
			capThreeQuarters := (ringCap * 3) / 4
			minFloor := max(p.depth.TargetFrames(), masterBuf) + p.periodF.Load()*2
			if capThreeQuarters < minFloor {
				capThreeQuarters = ringCap - minWriteRoom
			} else if capThreeQuarters > ringCap-minWriteRoom {
				capThreeQuarters = ringCap - minWriteRoom
			}
			if capThreeQuarters < streamLimit {
				streamLimit = capThreeQuarters
			}
		}
		if buffered >= streamLimit {
			st.stalled = true
			continue
		}
		freeSpace := uint64(0)
		if ringCap > buffered {
			freeSpace = ringCap - buffered
		}
		if !p.needResample {
			if freeSpace < uint64(frames) {
				st.stalled = true
				continue
			}
			clear(buf)
			p.renderer.RenderStream(st.ID, start, buf)
			sanitizeMonoInPlace(buf)
			if sm, ok := st.Ring.(StagedMonoRingSink); ok {
				st.WritePos = sm.StageMono(st.WritePos, buf)
				if i < 64 {
					stagedMask |= uint64(1) << i
				} else {
					sm.CommitWrite(st.WritePos)
				}
			} else {
				st.WritePos = st.Ring.WriteMono(st.WritePos, buf)
			}
		} else {
			if freeSpace < uint64(len(p.devMono)) {
				st.stalled = true
				continue
			}
			clear(buf)
			p.renderer.RenderStream(st.ID, start, buf)
			sanitizeMonoInPlace(buf)
			outN := st.resampler.Process(buf, p.devMono)
			if outN > 0 {
				if sm, ok := st.Ring.(StagedMonoRingSink); ok {
					st.WritePos = sm.StageMono(st.WritePos, p.devMono[:outN])
					if i < 64 {
						stagedMask |= uint64(1) << i
					} else {
						sm.CommitWrite(st.WritePos)
					}
				} else {
					st.WritePos = st.Ring.WriteMono(st.WritePos, p.devMono[:outN])
				}
			}
		}
	}
	return streams, stagedMask
}

// Start Prefills the ring and launches the background pump goroutine.
func (p *Pump) Start() {
	p.Prefill()
	p.stepMu.Lock()
	if p.stopped.Load() {
		p.stepMu.Unlock()
		return
	}
	p.wg.Add(1)
	p.stepMu.Unlock()
	go p.loop()
}

func (p *Pump) loop() {
	defer p.wg.Done()
	ticker := time.NewTicker(p.cfg.PollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-p.stopCh:
			return
		case <-ticker.C:
			p.Step()
		}
	}
}

// Stop halts the background pump goroutine and waits for it to exit.
func (p *Pump) Stop() {
	p.stepMu.Lock()
	firstStop := p.stopped.CompareAndSwap(false, true)
	if firstStop {
		close(p.stopCh)
	}
	p.stepMu.Unlock()
	p.wg.Wait()
	if firstStop {
		p.stepMu.Lock()
		played := p.enginePlayedAtLocked(p.ring.ReadPos())
		ahead := p.devToEngFrames(p.depth.TargetFrames())
		underruns := p.totalUnderrunsLocked(p.ring.Underruns())
		maxInterp := p.devToEngFrames(p.periodF.Load() * 2)
		p.clock.Update(played, ahead, p.outputLatEngF.Load(), underruns, maxInterp, p.cfg.EngineRate, false)
		p.stepMu.Unlock()
	}
}

func sanitizeStereoInPlace(l, r []float32) {
	for i := range l {
		lv := l[i]
		if math.IsNaN(float64(lv)) || math.IsInf(float64(lv), 0) {
			l[i] = 0
		} else if lv > 4.0 {
			l[i] = 4.0
		} else if lv < -4.0 {
			l[i] = -4.0
		}
		rv := r[i]
		if math.IsNaN(float64(rv)) || math.IsInf(float64(rv), 0) {
			r[i] = 0
		} else if rv > 4.0 {
			r[i] = 4.0
		} else if rv < -4.0 {
			r[i] = -4.0
		}
	}
}

func sanitizeMonoInPlace(m []float32) {
	for i, v := range m {
		if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
			m[i] = 0
		} else if v > 4.0 {
			m[i] = 4.0
		} else if v < -4.0 {
			m[i] = -4.0
		}
	}
}
