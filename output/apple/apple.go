// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

//go:build (darwin || ios) && cgo

package apple

/*
#cgo CFLAGS: -O2
#include <mach/mach_time.h>
#include <stdlib.h>
#include "../../internal/cring/ntaudio_ring.h"
#include "ntaudio.h"

typedef struct ntaudio_emitter_table ntaudio_emitter_table;

void                   ntaudio_internal_set_master_ring(ntaudio_ring *r);
void                   ntaudio_internal_commit_ring_writes(ntaudio_ring *mr, uint64_t mr_next, uint32_t stream_count, ntaudio_ring **srs, const uint64_t *sr_nexts);
uint64_t               ntaudio_internal_ring_epoch(void);
void                   ntaudio_internal_reset_saved_underruns(void);
void                   ntaudio_internal_save_master_underruns(uint64_t count);
void                   ntaudio_internal_save_stream_underruns(uint32_t stream_id, uint64_t count);
void                   ntaudio_internal_clear_saved_stream_underruns(uint32_t stream_id);
void                   ntaudio_internal_set_stream_ring(uint32_t stream_id, ntaudio_ring *r);
void                   ntaudio_internal_remove_stream_ring(uint32_t stream_id);
void                   ntaudio_internal_clear_stream_rings(void);
void                   ntaudio_internal_wait_readers(void);
void                   ntaudio_internal_enter_reader_for_test(void);
void                   ntaudio_internal_exit_reader_for_test(void);
ntaudio_emitter_table *ntaudio_internal_emitter_table_alloc(void);
void                   ntaudio_internal_set_emitter_table(ntaudio_emitter_table *t);
void                   ntaudio_internal_clear_emitter_table_if(ntaudio_emitter_table *expected);
void                   ntaudio_internal_emitter_table_add_seq(ntaudio_emitter_table *t, uint64_t delta);
void                   ntaudio_internal_emitter_table_publish(ntaudio_emitter_table *t, const ntaudio_emitter *src, uint32_t count, uint64_t gen);

static uint64_t ntaudio_mach_now(void) {
    return mach_absolute_time();
}

static void ntaudio_mach_timebase(uint32_t *numer, uint32_t *denom) {
    mach_timebase_info_data_t info;
    mach_timebase_info(&info);
    *numer = info.numer;
    *denom = info.denom ? info.denom : 1;
}
*/
import "C"

import (
	"math"
	"math/bits"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/internal/cring"
	"nimbleterminal.dev/ntaudio/output"
	"nimbleterminal.dev/ntaudio/output/internal/pump"
	"nimbleterminal.dev/ntaudio/source/pcm"
)

const (
	maxEmitterStreams  = 64
	defaultRingFrames  = 65536
	maxSupportedRateHz = 96000
	minOutputRateHz    = 8000
	maxOutputRateHz    = 384000
)

var (
	pkgLifecycleMu         sync.Mutex
	globalOutput           atomic.Pointer[Output]
	globalEmitterGen       atomic.Uint64
	globalInterrupted      bool   // protected by pkgLifecycleMu
	globalIntChangeSeq     uint64 // protected by pkgLifecycleMu
	intChangeCounter       uint64 // protected by pkgLifecycleMu
	globalFormatSeq        atomic.Uint64
	formatChangeCounter    atomic.Uint64
	pendingSampleRateBits  atomic.Uint64
	pendingMaxFrames       atomic.Uint32
	pendingOutputLatencyNs atomic.Int64
)

func nextIntChangeSeqLocked() uint64 {
	intChangeCounter++
	return intChangeCounter
}

func nextFormatChangeSeq() uint64 {
	return formatChangeCounter.Add(1)
}

func commitAppleRingWrites(master pump.RingSink, masterNext uint64, streams []pump.StreamSink, streamMask uint64) {
	var mrPtr *C.ntaudio_ring
	if cr, ok := master.(*cring.Ring); ok && cr != nil {
		mrPtr = (*C.ntaudio_ring)(cr.Ptr())
	}
	var srPtrs [maxEmitterStreams]*C.ntaudio_ring
	var srNexts [maxEmitterStreams]C.uint64_t
	var count uint32
	for streamMask != 0 {
		tz := bits.TrailingZeros64(streamMask)
		if tz < len(streams) && count < maxEmitterStreams {
			if sr, ok := streams[tz].Ring.(*cring.Ring); ok && sr != nil {
				srPtrs[count] = (*C.ntaudio_ring)(sr.Ptr())
				srNexts[count] = C.uint64_t(streams[tz].WritePos)
				count++
			}
		}
		streamMask &^= uint64(1) << tz
	}
	var srsArg **C.ntaudio_ring
	var nextsArg *C.uint64_t
	if count > 0 {
		srsArg = &srPtrs[0]
		nextsArg = &srNexts[0]
	}
	C.ntaudio_internal_commit_ring_writes(mrPtr, C.uint64_t(masterNext), C.uint32_t(count), srsArg, nextsArg)
}

func validOutputSampleRate(sr float64) bool {
	if math.IsNaN(sr) || math.IsInf(sr, 0) {
		return false
	}
	r := math.Round(sr)
	return r >= minOutputRateHz && r <= maxOutputRateHz
}

func loadPendingOutputFormat() (sr int, maxSlice int, seq uint64, ok bool) {
	seq = globalFormatSeq.Load()
	bits := pendingSampleRateBits.Load()
	if bits == 0 || seq == 0 {
		return 0, 0, 0, false
	}
	f := math.Float64frombits(bits)
	if !validOutputSampleRate(f) {
		return 0, 0, 0, false
	}
	mf := int(pendingMaxFrames.Load())
	if mf <= 0 {
		mf = 512
	} else if mf > defaultRingFrames/2 {
		mf = defaultRingFrames / 2
	}
	return int(math.Round(f)), mf, seq, true
}

// ResetPendingOutputFormatForTest clears any cached hardware sample-rate,
// output-latency, or interruption state recorded at package scope.
func ResetPendingOutputFormatForTest() {
	pkgLifecycleMu.Lock()
	defer pkgLifecycleMu.Unlock()
	pendingSampleRateBits.Store(0)
	pendingMaxFrames.Store(0)
	globalFormatSeq.Store(0)
	pendingOutputLatencyNs.Store(0)
	globalInterrupted = false
	globalIntChangeSeq = nextIntChangeSeqLocked()
}

// ReportOutputFormatCABIForTest invokes the exported ntaudio_set_output_format
// C ABI entrypoint directly for unit tests.
func ReportOutputFormatCABIForTest(sampleRate float64, maxFrames uint32) {
	ntaudio_set_output_format(C.double(sampleRate), C.uint32_t(maxFrames))
}

// ReportOutputLatencyCABIForTest invokes the exported ntaudio_set_output_latency_ns
// C ABI entrypoint directly for unit tests.
func ReportOutputLatencyCABIForTest(d time.Duration) {
	ntaudio_set_output_latency_ns(C.int64_t(d))
}

// ReportInterruptionCABIForTest invokes the exported ntaudio_interruption
// C ABI entrypoint directly for unit tests.
func ReportInterruptionCABIForTest(began bool) {
	v := C.int(0)
	if began {
		v = 1
	}
	ntaudio_interruption(v)
}

func runTrackedOp(wg *sync.WaitGroup, fn func()) {
	defer wg.Done()
	fn()
}

type idStreamRing struct {
	id   uint32
	ring *cring.Ring
}

type intNotifyItem struct {
	sessSeq uint64
	obs     InterruptionObserver
	began   bool
}

// SetGlobalOutput binds out to the exported C ABI entrypoints (ntaudio_set_output_format,
// ntaudio_report_played_epoch, ntaudio_interruption, etc.). Start() also registers the
// Output automatically.
func SetGlobalOutput(out *Output) {
	setGlobalOutput(out)
	if out != nil {
		out.drainInterruptionNotifications()
	}
}

func setGlobalOutput(out *Output) {
	var isStarted bool
	var tbl *C.ntaudio_emitter_table
	for {
		pkgLifecycleMu.Lock()

		if out == nil {
			globalOutput.Store(nil)
			C.ntaudio_internal_set_master_ring(nil)
			C.ntaudio_internal_clear_stream_rings()
			C.ntaudio_internal_set_emitter_table(nil)
			C.ntaudio_internal_reset_saved_underruns()
			pkgLifecycleMu.Unlock()
			return
		}

		// Verify out is not closed (and wait out any in-flight Stop/Close on out)
		// BEFORE unpublishing whatever live Output is currently registered globally
		// so SetGlobalOutput(closedOut) never mutes active playback!
		out.mu.Lock()
		if out.stopping {
			waitCh := out.stopDone
			out.mu.Unlock()
			pkgLifecycleMu.Unlock()
			<-waitCh
			continue
		}
		if out.closed {
			out.mu.Unlock()
			pkgLifecycleMu.Unlock()
			return
		}
		isStarted = out.started
		tbl = out.emitterTbl
		out.mu.Unlock()
		break
	}

	alreadyGlobal := globalOutput.Load() == out
	if !alreadyGlobal {
		// Unpublish active C rings and drain any in-flight pure-C readers BEFORE
		// inspecting, resetting, or switching rings on out. If out is already
		// running, publish out's emitter table immediately rather than NULL so
		// concurrent Swift head-pose polls never treat the re-attach window as stopped:
		globalOutput.Store(nil)
		C.ntaudio_internal_set_master_ring(nil)
		C.ntaudio_internal_clear_stream_rings()
		if isStarted && tbl != nil {
			C.ntaudio_internal_set_emitter_table(tbl)
		} else {
			C.ntaudio_internal_set_emitter_table(nil)
		}
		C.ntaudio_internal_reset_saved_underruns()
		C.ntaudio_internal_wait_readers()
		out.ringMu.Lock()
	} else {
		out.ringMu.RLock()
	}

	out.mu.Lock()
	if out.closed {
		out.mu.Unlock()
		if alreadyGlobal {
			out.ringMu.RUnlock()
		} else {
			out.ringMu.Unlock()
		}
		pkgLifecycleMu.Unlock()
		return
	}
	if hwNs := pendingOutputLatencyNs.Load(); hwNs > 0 {
		out.hwOutLatency = time.Duration(hwNs)
	}

	var reconfigPump *pump.Pump
	var rateChanged bool
	if sr, mf, fmtSeq, ok := loadPendingOutputFormat(); ok && fmtSeq > out.formatUpdatedSeq {
		out.formatUpdatedSeq = fmtSeq
		if !out.formatSet || out.devRate != sr || out.maxSlice != mf {
			rateChanged = out.devRate != sr
			out.formatSet = true
			out.devRate = sr
			out.maxSlice = mf
			out.cfg.SampleRate = sr
			reconfigPump = out.pump
		}
	}

	// Reconcile interruption state using causal sequence numbers so neither a
	// recent direct Output.HandleInterruption nor a recent C ntaudio_interruption
	// is lost across SetGlobalOutput:
	wantInt := out.interrupted
	if globalIntChangeSeq > out.intUpdatedSeq {
		wantInt = globalInterrupted
	}
	syncSeq := max(globalIntChangeSeq, out.intUpdatedSeq)
	globalInterrupted = wantInt
	globalIntChangeSeq = syncSeq
	out.intUpdatedSeq = syncSeq

	var pausePump *pump.Pump
	var resumeOut bool
	if wantInt && !out.interrupted {
		out.interrupted = true
		pausePump = out.pump
		out.enqueueInterruptionBeganLocked()
	} else if !wantInt && out.interrupted {
		out.interrupted = false
		resumeOut = true
	} else if wantInt {
		pausePump = out.pump
	}

	isReady := out.started && !out.starting && !out.stopping && out.pump != nil && out.masterRing != nil && out.sessWG != nil
	startSessSeq := out.sessSeq
	p := out.pump
	mr := out.masterRing
	sr := out.devRate
	mf := out.maxSlice
	effLat := out.effectiveOutputLatencyLocked()
	reattachOut := !alreadyGlobal
	needPrefill := isReady && (reattachOut || resumeOut || rateChanged)

	if alreadyGlobal && !needPrefill {
		if resumeOut {
			out.enqueueInterruptionEndedLocked(startSessSeq)
		}
		out.mu.Unlock()
		if isReady {
			if pausePump != nil {
				pausePump.SetPaused(true)
			}
			p.SetOutputLatency(effLat)
			if reconfigPump != nil {
				reconfigPump.SetDeviceFormat(sr, mf)
			}
		}
		out.ringMu.RUnlock()
		pkgLifecycleMu.Unlock()
		return
	}

	if alreadyGlobal {
		// Unpublish C rings and upgrade ringMu to exclusive Lock before resetting rings:
		out.activeRebuilds++
		C.ntaudio_internal_set_master_ring(nil)
		C.ntaudio_internal_clear_stream_rings()
		out.mu.Unlock()
		out.ringMu.RUnlock()

		C.ntaudio_internal_wait_readers()

		out.ringMu.Lock()
		out.mu.Lock()
		if out.closed || !out.started || out.starting || out.stopping || out.pump != p || out.sessSeq != startSessSeq || out.masterRing == nil || out.sessWG == nil {
			if out.pump == p && out.activeRebuilds > 0 {
				out.activeRebuilds--
			}
			if !out.closed && out.started && globalOutput.Load() == out {
				out.publishCRingsLocked()
			}
			if resumeOut && !out.closed && out.started && !out.stopping && out.sessSeq == startSessSeq && !out.interrupted {
				out.enqueueInterruptionEndedLocked(startSessSeq)
			}
			out.mu.Unlock()
			out.ringMu.Unlock()
			pkgLifecycleMu.Unlock()
			return
		}
		mr = out.masterRing
		sr = out.devRate
		mf = out.maxSlice
		effLat = out.effectiveOutputLatencyLocked()
		wantInt = out.interrupted
	}

	var srs []idStreamRing
	var wg *sync.WaitGroup
	if needPrefill {
		if len(out.streamRings) > 0 {
			srs = make([]idStreamRing, 0, len(out.streamRings))
			for id, streamRing := range out.streamRings {
				srs = append(srs, idStreamRing{id: id, ring: streamRing})
			}
		}
		if !alreadyGlobal {
			out.activeRebuilds++
		}
		wg = out.sessWG
		wg.Add(1)
	}
	globalOutput.Store(out)
	out.mu.Unlock()

	resetRingsFn := func() {
		if alreadyGlobal {
			C.ntaudio_internal_save_master_underruns(C.uint64_t(mr.Underruns()))
			for _, ir := range srs {
				C.ntaudio_internal_save_stream_underruns(C.uint32_t(ir.id), C.uint64_t(ir.ring.Underruns()))
			}
		}
		mr.Reset()
		for _, ir := range srs {
			ir.ring.Reset()
		}
		newMach := uint64(C.ntaudio_mach_now())
		out.mu.Lock()
		out.epochMach = newMach
		out.mu.Unlock()
	}

	if isReady {
		if pausePump != nil {
			pausePump.SetPaused(true)
		}
		p.SetOutputLatency(effLat)
		if wantInt {
			// Re-attaching or changing rate while interrupted: reset/rebase rings and
			// clock epoch WITHOUT unpausing the pump!
			p.SetPaused(true)
			if reattachOut || rateChanged {
				p.PrepareFlushForRateChange(resetRingsFn, sr, mf)
			} else if reconfigPump != nil {
				reconfigPump.SetDeviceFormat(sr, mf)
			}
		} else if resumeOut || reattachOut {
			p.PrepareResetAndRebase(resetRingsFn, sr, mf)
		} else if rateChanged {
			p.PrepareFlushForRateChange(resetRingsFn, sr, mf)
		} else if reconfigPump != nil {
			reconfigPump.SetDeviceFormat(sr, mf)
		}
	}

	if !needPrefill {
		out.mu.Lock()
		if resumeOut && !out.closed && out.started && !out.stopping && out.sessSeq == startSessSeq && !out.interrupted {
			out.enqueueInterruptionEndedLocked(startSessSeq)
		}
		if !out.closed && globalOutput.Load() == out {
			out.publishCRingsLocked()
			if out.started && !out.stopping && !out.starting && out.activeRebuilds == 0 {
				C.ntaudio_internal_set_emitter_table(out.emitterTbl)
			} else {
				C.ntaudio_internal_set_emitter_table(nil)
			}
		}
		out.mu.Unlock()
		out.ringMu.Unlock()
		pkgLifecycleMu.Unlock()
		return
	}

	out.ringMu.Unlock()
	pkgLifecycleMu.Unlock()

	runTrackedOp(wg, p.FinishPrefill)

	pkgLifecycleMu.Lock()
	out.ringMu.RLock()
	out.mu.Lock()
	if out.pump == p && out.activeRebuilds > 0 {
		out.activeRebuilds--
	}
	var pauseAfter *pump.Pump
	if !out.closed && out.started && !out.stopping && out.pump == p && out.sessSeq == startSessSeq {
		if out.interrupted {
			pauseAfter = p
		} else if resumeOut {
			out.enqueueInterruptionEndedLocked(startSessSeq)
		}
		if globalOutput.Load() == out {
			out.publishCRingsLocked()
			C.ntaudio_internal_set_emitter_table(out.emitterTbl)
		}
	}
	out.mu.Unlock()
	if pauseAfter != nil {
		pauseAfter.SetPaused(true)
	}
	out.ringMu.RUnlock()
	pkgLifecycleMu.Unlock()
}

// GetGlobalOutput returns the currently registered *Output.
func GetGlobalOutput() *Output {
	return globalOutput.Load()
}

// InterruptionObserver may be implemented by a Renderer (or app controller) to
// chase/recover state when an Apple audio session interruption begins or ends.
//
// Concurrency contract: OnAudioInterruption callbacks are delivered outside all
// Output locks in strict per-session causal order. Callbacks may arrive
// concurrently with Start's initial session hooks and until Stop or Close
// returns plus at most one already-dispatched in-flight delivery.
type InterruptionObserver interface {
	OnAudioInterruption(began bool)
}

// Output owns the C-allocated master stereo ring, optional per-emitter mono
// rings, seqlock emitter table, and dedicated Go render-ahead Pump for Apple
// AVAudioEngine surfaces (visionOS, iOS, macOS).
//
// Locking & memory-lifetime invariants:
//   - pkgLifecycleMu serializes Start, Stop, Close, SetGlobalOutput, stream/emitter
//     table C-pointer publication, and pending hardware format / interruption state.
//   - ringMu (RLock held across every Go/C-ABI use of masterRing, streamRings,
//     emitterTbl, or pump; Lock acquired in Start, Stop, and Close after pure-C
//     readers drain via ntaudio_internal_wait_readers) guarantees Close() never
//     frees a C ring in use and Stop()/Start() never resets a ring still being read.
//   - Lock hierarchy is strictly: pkgLifecycleMu -> o.ringMu -> pump.stepMu -> o.mu
//     (o.mu is strictly a leaf lock; Pump methods are never called with o.mu held,
//     so a Renderer calling Output.SampleRate() inside Render can never deadlock).
type Output struct {
	ringMu    sync.RWMutex
	mu        sync.Mutex
	clock     *pump.LiveClock
	epochMach uint64
	tbNumer   uint32
	tbDenom   uint32

	started               bool
	starting              bool
	stopping              bool
	closed                bool
	stopDone              chan struct{}
	sessWG                *sync.WaitGroup
	sessSeq               uint64
	formatSet             bool
	formatUpdatedSeq      uint64
	interrupted           bool
	intUpdatedSeq         uint64
	obsInInterruptedState bool
	deliveringNotify      bool
	notifyQueue           []intNotifyItem
	activeRebuilds        int
	cfg                   output.Config
	renderer              output.Renderer
	devRate               int
	maxSlice              int
	outLatency            time.Duration
	hwOutLatency          time.Duration

	masterRing           *cring.Ring
	streamRings          map[uint32]*cring.Ring
	activeEmitters       map[uint32]struct{}
	hasPublishedEmitters bool
	coolingRings         []coolingStreamRing
	retiredRings         []*cring.Ring
	emitterTbl           *C.ntaudio_emitter_table
	emitterGen           uint64
	pump                 *pump.Pump

	pcmMu      sync.RWMutex
	pcmSources map[uint32]*pcm.Source
}

type coolingStreamRing struct {
	ring    *cring.Ring
	readyAt time.Time
}

// New constructs an Apple Output instance.
func New() *Output {
	var num, den C.uint32_t
	C.ntaudio_mach_timebase(&num, &den)
	devRate := ntaudio.SampleRate
	maxSlice := 0
	formatSet := false
	var initFmtSeq uint64
	if sr, mf, fmtSeq, ok := loadPendingOutputFormat(); ok {
		devRate = sr
		maxSlice = mf
		formatSet = true
		initFmtSeq = fmtSeq
	}
	clk := pump.NewLiveClock(devRate)
	mach0 := uint64(C.ntaudio_mach_now())
	return &Output{
		clock:            clk,
		epochMach:        mach0,
		tbNumer:          uint32(num),
		tbDenom:          uint32(den),
		formatSet:        formatSet,
		formatUpdatedSeq: initFmtSeq,
		devRate:          devRate,
		maxSlice:         maxSlice,
		streamRings:      make(map[uint32]*cring.Ring),
		emitterTbl:       C.ntaudio_internal_emitter_table_alloc(),
		pcmSources:       make(map[uint32]*pcm.Source),
	}
}

func (o *Output) publishCRingsLocked() {
	if !o.started || o.closed || o.starting || o.activeRebuilds > 0 || o.masterRing == nil {
		C.ntaudio_internal_set_master_ring(nil)
		C.ntaudio_internal_clear_stream_rings()
		return
	}
	C.ntaudio_internal_set_master_ring((*C.ntaudio_ring)(o.masterRing.Ptr()))
	C.ntaudio_internal_clear_stream_rings()
	for id, sr := range o.streamRings {
		C.ntaudio_internal_set_stream_ring(C.uint32_t(id), (*C.ntaudio_ring)(sr.Ptr()))
	}
}

// RegisterPCMSource binds a *pcm.Source to sourceID so Swift AVFoundation
// decoders can feed it through ntaudio_pcm_write_f32 and query AudibleMediaTime.
func (o *Output) RegisterPCMSource(sourceID uint32, src *pcm.Source) {
	o.pcmMu.Lock()
	defer o.pcmMu.Unlock()
	if src == nil {
		delete(o.pcmSources, sourceID)
		return
	}
	o.pcmSources[sourceID] = src
}

// UnregisterPCMSource removes sourceID from the C ABI PCM source registry.
func (o *Output) UnregisterPCMSource(sourceID uint32) {
	o.pcmMu.Lock()
	defer o.pcmMu.Unlock()
	delete(o.pcmSources, sourceID)
}

func (o *Output) lookupPCMSource(sourceID uint32) *pcm.Source {
	o.pcmMu.RLock()
	src := o.pcmSources[sourceID]
	o.pcmMu.RUnlock()
	return src
}

func (o *Output) Clock() ntaudio.Clock { return o.clock }

func (o *Output) SampleRate() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.devRate <= 0 {
		return ntaudio.SampleRate
	}
	return o.devRate
}

func (o *Output) effectiveOutputLatencyLocked() time.Duration {
	if o.outLatency > 0 {
		return o.outLatency
	}
	if hwNs := pendingOutputLatencyNs.Load(); hwNs > 0 {
		return time.Duration(hwNs)
	}
	if o.hwOutLatency > 0 {
		return o.hwOutLatency
	}
	mf := o.maxSlice
	if mf <= 0 {
		mf = (output.Config{}).WithDefaults().PeriodFrames
	}
	sr := max(o.devRate, 1)
	return ntaudio.FramesToDuration(uint64(mf), sr)
}

// SetOutputLatency updates the downstream AVAudioSession.outputLatency duration.
func (o *Output) SetOutputLatency(d time.Duration) {
	o.ringMu.RLock()
	defer o.ringMu.RUnlock()

	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		return
	}
	o.outLatency = d
	eff := o.effectiveOutputLatencyLocked()
	var p *pump.Pump
	if !o.starting {
		p = o.pump
	}
	o.mu.Unlock()
	if p != nil {
		p.SetOutputLatency(eff)
	}
}

func (o *Output) setHardwareOutputLatency(d time.Duration) {
	if d <= 0 {
		return
	}
	o.ringMu.RLock()
	defer o.ringMu.RUnlock()

	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		return
	}
	o.hwOutLatency = d
	eff := o.effectiveOutputLatencyLocked()
	var p *pump.Pump
	if !o.starting {
		p = o.pump
	}
	o.mu.Unlock()
	if p != nil {
		p.SetOutputLatency(eff)
	}
}

// Start allocates (or resets & reuses) C ring memory, pre-fills initial
// render-ahead depth (default 40 ms, >= 2 * maxFramesPerSlice), registers
// global C ABI access, and starts the dedicated Go pump goroutine.
func (o *Output) Start(r output.Renderer, cfg output.Config) error {
	if r == nil {
		return ErrNilRenderer
	}
	if cfg.SystemSpatialized {
		if spChecker, ok := r.(interface{ HasPostEmitterStages() bool }); ok && spChecker.HasPostEmitterStages() {
			return ErrUnsupportedSpatialGraph
		}
	}
	// Query renderer's sample rate BEFORE acquiring any Output locks so a Renderer
	// with its own mutex can never deadlock against Output.SampleRate() / SetExternalSpatial:
	engineRate := ntaudio.SampleRate
	if srp, ok := r.(output.SampleRateProvider); ok && srp.SampleRate() > 0 {
		engineRate = srp.SampleRate()
	}

	initAhead := cfg.RenderAhead
	if initAhead <= 0 {
		initAhead = DefaultInitialAhead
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
	if maxAhead > time.Hour {
		return cring.ErrAllocFailed
	}

	for {
		pkgLifecycleMu.Lock()
		o.mu.Lock()
		if o.closed {
			o.mu.Unlock()
			pkgLifecycleMu.Unlock()
			return ErrClosed
		}
		if o.stopping {
			waitCh := o.stopDone
			o.mu.Unlock()
			pkgLifecycleMu.Unlock()
			<-waitCh
			continue
		}
		if o.started {
			o.mu.Unlock()
			pkgLifecycleMu.Unlock()
			return ErrAlreadyStarted
		}
		o.mu.Unlock()

		// Acquire ringMu.Lock() in strict order pkgLifecycleMu -> o.ringMu -> o.mu.
		// Because pkgLifecycleMu is held across this transition, closed/stopping/started
		// cannot be mutated by any concurrent Start, Stop, or Close.
		o.ringMu.Lock()
		o.mu.Lock()
		break
	}

	if cfg.SampleRate != 0 && !validOutputSampleRate(float64(cfg.SampleRate)) {
		o.mu.Unlock()
		o.ringMu.Unlock()
		pkgLifecycleMu.Unlock()
		return ErrInvalidSampleRate
	}
	effCfg := cfg.WithDefaults()
	devRate := effCfg.SampleRate
	maxSlice := o.maxSlice
	formatSet := o.formatSet
	nextFmtSeq := o.formatUpdatedSeq
	// Package-level hardware format reported by Swift takes precedence when newer
	// than o's last explicit format update; otherwise preserve o.SetOutputFormat
	// or fall back to cfg.SampleRate.
	if sr, mf, fmtSeq, ok := loadPendingOutputFormat(); ok && fmtSeq > o.formatUpdatedSeq {
		devRate = sr
		maxSlice = mf
		formatSet = true
		nextFmtSeq = fmtSeq
		effCfg.SampleRate = sr
	} else if formatSet && o.devRate > 0 {
		devRate = o.devRate
		effCfg.SampleRate = o.devRate
	}
	if !formatSet || maxSlice <= 0 {
		maxSlice = min(max(effCfg.PeriodFrames, 1), defaultRingFrames/2)
	}

	rawCap := ntaudio.DurationToFrames(maxAhead*4, max(devRate, maxSupportedRateHz))
	if rawCap > cring.MaxCapacityFrames {
		o.mu.Unlock()
		o.ringMu.Unlock()
		pkgLifecycleMu.Unlock()
		return cring.ErrAllocFailed
	}
	ringCap := max(defaultRingFrames, int(rawCap))
	mr := o.masterRing
	reusedMaster := false
	var newMR *cring.Ring
	if mr != nil && int(mr.Cap()) >= ringCap {
		reusedMaster = true
	} else {
		var err error
		newMR, err = cring.New(ringCap, 2)
		if err != nil {
			o.mu.Unlock()
			o.ringMu.Unlock()
			pkgLifecycleMu.Unlock()
			return err
		}
	}

	var resizedStreams map[uint32]*cring.Ring
	for id, sr := range o.streamRings {
		if sr == nil || int(sr.Cap()) < ringCap {
			if resizedStreams == nil {
				resizedStreams = make(map[uint32]*cring.Ring)
			}
			grown, err := cring.New(ringCap, 1)
			if err != nil {
				if newMR != nil {
					newMR.Free()
				}
				for _, g := range resizedStreams {
					g.Free()
				}
				o.mu.Unlock()
				o.ringMu.Unlock()
				pkgLifecycleMu.Unlock()
				return err
			}
			resizedStreams[id] = grown
		}
	}

	if newMR != nil {
		if mr != nil {
			o.retiredRings = append(o.retiredRings, mr)
		}
		mr = newMR
	}
	for id, grown := range resizedStreams {
		if old := o.streamRings[id]; old != nil {
			o.retiredRings = append(o.retiredRings, old)
		}
		o.streamRings[id] = grown
	}

	// All fallible validation and ring allocations succeeded; commit output state
	// with starting=true and activeRebuilds incremented so C ring pointers remain
	// NULL and concurrent format/interruption calls never invoke Render before
	// ResetSession() completes:
	o.formatSet = formatSet
	o.formatUpdatedSeq = nextFmtSeq
	o.devRate = devRate
	o.maxSlice = maxSlice
	if reusedMaster {
		mr.Reset()
	}
	for id, sr := range o.streamRings {
		if _, wasGrown := resizedStreams[id]; !wasGrown {
			sr.Reset()
		}
	}
	if hwNs := pendingOutputLatencyNs.Load(); hwNs > 0 {
		o.hwOutLatency = time.Duration(hwNs)
	}
	outLat := o.effectiveOutputLatencyLocked()

	p := pump.New(r, mr, o.clock, pump.Config{
		EngineRate:    engineRate,
		DeviceRate:    o.devRate,
		PeriodFrames:  o.maxSlice,
		ChunkFrames:   256,
		InitialAhead:  initAhead,
		MinAhead:      minAhead,
		MaxAhead:      maxAhead,
		OutputLatency: outLat,
		PollInterval:  2 * time.Millisecond,
		ExternalClock: true,
		CommitWrites:  commitAppleRingWrites,
	})
	isInt := o.interrupted
	if globalIntChangeSeq > o.intUpdatedSeq {
		isInt = globalInterrupted
	}
	syncSeq := max(globalIntChangeSeq, o.intUpdatedSeq)
	globalInterrupted = isInt
	globalIntChangeSeq = syncSeq
	o.interrupted = isInt
	o.intUpdatedSeq = syncSeq
	o.obsInInterruptedState = false
	o.notifyQueue = o.notifyQueue[:0]
	o.starting = true
	o.activeRebuilds++
	o.sessSeq++

	wg := &sync.WaitGroup{}
	wg.Add(1)
	o.epochMach = uint64(C.ntaudio_mach_now())
	o.pump = p
	o.sessWG = wg
	o.masterRing = mr
	o.cfg = effCfg
	o.renderer = r
	o.started = true
	_, sinks := o.snapshotStreamSinksLocked()
	globalOutput.Store(o)
	C.ntaudio_internal_set_master_ring(nil)
	C.ntaudio_internal_clear_stream_rings()
	C.ntaudio_internal_set_emitter_table(o.emitterTbl)
	C.ntaudio_internal_reset_saved_underruns()
	o.mu.Unlock()
	if isInt {
		p.SetPaused(true)
	}
	if len(sinks) > 0 {
		p.SetStreams(sinks)
	}
	o.ringMu.Unlock()
	pkgLifecycleMu.Unlock()

	// Run renderer session hooks and initial pump prefill WITHOUT holding pkgLifecycleMu,
	// o.ringMu, or o.mu so a Renderer calling back into Output never deadlocks. Because
	// wg.Add(1) tracks this hook window inside sessWG, Stop()/Close() (and any subsequent
	// Start() waiting on o.stopping) wait for SetExternalSpatial and ResetSession to finish
	// before a new session can touch the same Renderer:
	func() {
		defer wg.Done()
		stillCurrent := func() bool {
			o.mu.Lock()
			ok := !o.closed && o.started && !o.stopping && o.pump == p && o.sessWG == wg
			o.mu.Unlock()
			return ok
		}
		if es, ok := r.(interface{ SetExternalSpatial(bool) }); ok && stillCurrent() {
			es.SetExternalSpatial(effCfg.SystemSpatialized)
		}
		if ss, ok := r.(output.SessionStarter); ok && stillCurrent() {
			ss.ResetSession()
		}
	}()

	pkgLifecycleMu.Lock()
	o.ringMu.RLock()
	o.mu.Lock()
	if o.closed || !o.started || o.stopping || o.pump != p || o.sessWG != wg {
		if o.pump == p {
			o.starting = false
			if o.activeRebuilds > 0 {
				o.activeRebuilds--
			}
		}
		wasClosed := o.closed
		o.mu.Unlock()
		o.ringMu.RUnlock()
		pkgLifecycleMu.Unlock()
		if wasClosed {
			return ErrClosed
		}
		return nil
	}
	curSR := o.devRate
	curMF := o.maxSlice
	curLat := o.effectiveOutputLatencyLocked()
	curInt := o.interrupted
	o.starting = false
	wg.Add(1)
	o.mu.Unlock()

	// pkgLifecycleMu is still held here (serializing HandleInterruption), so curInt
	// cannot go stale before p.SetPaused(curInt) executes:
	p.SetOutputLatency(curLat)
	p.SetDeviceFormat(curSR, curMF)
	p.SetPaused(curInt)
	o.ringMu.RUnlock()
	pkgLifecycleMu.Unlock()

	runTrackedOp(wg, p.Start)

	pkgLifecycleMu.Lock()
	o.mu.Lock()
	if o.pump == p && o.activeRebuilds > 0 {
		o.activeRebuilds--
	}
	if o.pump == p && !o.closed && o.started {
		if globalOutput.Load() == o {
			o.publishCRingsLocked()
			C.ntaudio_internal_set_emitter_table(o.emitterTbl)
		}
	}
	o.mu.Unlock()
	pkgLifecycleMu.Unlock()
	return nil
}

// EnsureStreamRing allocates or returns the mono C ring for streamID (used in
// system-spatialized AVAudioEnvironmentNode mode).
// Must only be called from control/lifecycle threads, never from inside
// Renderer.Render or StreamRenderer.RenderStream.
func (o *Output) EnsureStreamRing(streamID ntaudio.StreamID) *cring.Ring {
	pkgLifecycleMu.Lock()
	defer pkgLifecycleMu.Unlock()
	o.ringMu.RLock()
	defer o.ringMu.RUnlock()

	o.mu.Lock()
	sr, created := o.ensureStreamRingLocked(streamID, false)
	var p *pump.Pump
	var sinks []pump.StreamSink
	if created {
		p, sinks = o.snapshotStreamSinksLocked()
	}
	o.mu.Unlock()
	if p != nil {
		p.SetStreams(sinks)
	}
	if sr != nil {
		o.mu.Lock()
		if !o.closed && o.started && !o.starting && o.activeRebuilds == 0 && globalOutput.Load() == o && o.streamRings[uint32(streamID)] == sr {
			C.ntaudio_internal_set_stream_ring(C.uint32_t(streamID), (*C.ntaudio_ring)(sr.Ptr()))
		}
		o.mu.Unlock()
	}
	return sr
}

// ActivateStreamRing ensures the mono C ring for streamID exists and marks its
// C slot for first-pull phase alignment against Master when attaching a new
// per-emitter AVAudioSourceNode.
// Must only be called from control/lifecycle threads, never from inside
// Renderer.Render or StreamRenderer.RenderStream.
func (o *Output) ActivateStreamRing(streamID ntaudio.StreamID) *cring.Ring {
	return o.activateStreamRing(streamID, false)
}

func (o *Output) activateStreamRing(streamID ntaudio.StreamID, fromCABI bool) *cring.Ring {
	pkgLifecycleMu.Lock()
	defer pkgLifecycleMu.Unlock()
	o.ringMu.RLock()
	defer o.ringMu.RUnlock()

	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		return nil
	}
	if fromCABI && o.hasPublishedEmitters {
		if _, active := o.activeEmitters[uint32(streamID)]; !active {
			o.mu.Unlock()
			return nil
		}
	}
	sr, created := o.ensureStreamRingLocked(streamID, false)
	var syncPump *pump.Pump
	var sinks []pump.StreamSink
	if created {
		syncPump, sinks = o.snapshotStreamSinksLocked()
	}
	p := o.pump
	starting := o.starting
	o.mu.Unlock()
	if sr == nil {
		return nil
	}
	if syncPump != nil {
		syncPump.SetStreams(sinks)
	}
	if p != nil && !starting {
		p.TrimStreamForAttach(
			streamID,
			func(newRead uint64) {
				if globalOutput.Load() == o {
					C.ntaudio_internal_remove_stream_ring(C.uint32_t(streamID))
					C.ntaudio_internal_wait_readers()
				}
				sr.SetReadPos(newRead)
			},
			func() {
				if globalOutput.Load() == o {
					C.ntaudio_internal_remove_stream_ring(C.uint32_t(streamID))
					C.ntaudio_internal_wait_readers()
					C.ntaudio_internal_save_stream_underruns(C.uint32_t(streamID), C.uint64_t(sr.Underruns()))
				}
				sr.Reset()
			},
		)
	}
	o.mu.Lock()
	if !o.closed && o.started && !o.starting && o.activeRebuilds == 0 && globalOutput.Load() == o && o.streamRings[uint32(streamID)] == sr {
		C.ntaudio_internal_set_stream_ring(C.uint32_t(streamID), (*C.ntaudio_ring)(sr.Ptr()))
	}
	o.mu.Unlock()
	return sr
}

// ReleaseStreamRing detaches streamID from the C stream table and pump, recycling
// its C ring memory after a 250 ms audio-callback grace window (or freeing it on Close).
// Must only be called from control/lifecycle threads, never from inside
// Renderer.Render or StreamRenderer.RenderStream.
func (o *Output) ReleaseStreamRing(streamID ntaudio.StreamID) {
	pkgLifecycleMu.Lock()
	defer pkgLifecycleMu.Unlock()
	o.ringMu.RLock()
	defer o.ringMu.RUnlock()

	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		return
	}
	if o.activeEmitters != nil {
		delete(o.activeEmitters, uint32(streamID))
	}
	var p *pump.Pump
	var sinks []pump.StreamSink
	if o.removeStreamRingLocked(uint32(streamID), time.Now()) {
		p, sinks = o.snapshotStreamSinksLocked()
	}
	o.mu.Unlock()
	if p != nil {
		p.SetStreams(sinks)
	}
}

func (o *Output) removeStreamRingLocked(id uint32, now time.Time) bool {
	sr, ok := o.streamRings[id]
	if !ok {
		return false
	}
	delete(o.streamRings, id)
	if globalOutput.Load() == o {
		C.ntaudio_internal_remove_stream_ring(C.uint32_t(id))
		C.ntaudio_internal_clear_saved_stream_underruns(C.uint32_t(id))
	}
	if sr != nil {
		o.coolingRings = append(o.coolingRings, coolingStreamRing{
			ring:    sr,
			readyAt: now.Add(250 * time.Millisecond),
		})
	}
	return true
}

func (o *Output) takeCooledRingLocked(minCap int, now time.Time) *cring.Ring {
	for i, c := range o.coolingRings {
		if !now.Before(c.readyAt) && int(c.ring.Cap()) >= minCap {
			c.ring.Reset()
			o.coolingRings = append(o.coolingRings[:i], o.coolingRings[i+1:]...)
			return c.ring
		}
	}
	return nil
}

func (o *Output) ensureStreamRingLocked(streamID ntaudio.StreamID, publishToC bool) (*cring.Ring, bool) {
	id := uint32(streamID)
	if id == 0 || o.closed {
		return nil, false
	}
	if existing, ok := o.streamRings[id]; ok {
		if publishToC && o.started && !o.starting && o.activeRebuilds == 0 && globalOutput.Load() == o {
			C.ntaudio_internal_set_stream_ring(C.uint32_t(id), (*C.ntaudio_ring)(existing.Ptr()))
		}
		return existing, false
	}
	if len(o.streamRings) >= maxEmitterStreams {
		return nil, false
	}
	capF := defaultRingFrames
	if o.masterRing != nil && int(o.masterRing.Cap()) > capF {
		capF = int(o.masterRing.Cap())
	}
	sr := o.takeCooledRingLocked(capF, time.Now())
	if sr == nil {
		var err error
		sr, err = cring.New(capF, 1)
		if err != nil {
			return nil, false
		}
	}
	o.streamRings[id] = sr
	if publishToC && o.started && !o.starting && o.activeRebuilds == 0 && globalOutput.Load() == o {
		C.ntaudio_internal_set_stream_ring(C.uint32_t(id), (*C.ntaudio_ring)(sr.Ptr()))
	}
	return sr, true
}

func (o *Output) snapshotStreamSinksLocked() (*pump.Pump, []pump.StreamSink) {
	if o.pump == nil {
		return nil, nil
	}
	sinks := make([]pump.StreamSink, 0, len(o.streamRings))
	for id, r := range o.streamRings {
		sinks = append(sinks, pump.StreamSink{
			ID:   ntaudio.StreamID(id),
			Ring: r,
		})
	}
	return o.pump, sinks
}

// PublishEmitters updates the lock-free C emitter table read by Swift in
// system-spatialized mode, pruning removed stream IDs and ensuring each active
// stream ring is allocated and published into the atomic C stream-ring table.
// Must only be called from control/lifecycle threads, never from inside
// Renderer.Render or StreamRenderer.RenderStream.
func (o *Output) PublishEmitters(emitters []EmitterState) {
	pkgLifecycleMu.Lock()
	defer pkgLifecycleMu.Unlock()
	o.ringMu.RLock()
	defer o.ringMu.RUnlock()

	o.mu.Lock()
	if o.closed || o.emitterTbl == nil {
		o.mu.Unlock()
		return
	}
	o.emitterGen = globalEmitterGen.Add(1)
	gen := o.emitterGen
	tbl := o.emitterTbl
	n := len(emitters)
	if n > maxEmitterStreams {
		n = maxEmitterStreams
	}
	activeIDs := make(map[uint32]struct{}, n)
	for i := 0; i < n; i++ {
		if emitters[i].StreamID != 0 {
			activeIDs[emitters[i].StreamID] = struct{}{}
		}
	}
	o.activeEmitters = activeIDs
	o.hasPublishedEmitters = true
	// Prune any previously registered stream IDs no longer in the active emitter set
	// BEFORE allocating new ones so >64 distinct stream IDs over time never exhaust slots!
	now := time.Now()
	streamsChanged := false
	for id := range o.streamRings {
		if _, keep := activeIDs[id]; !keep {
			if o.removeStreamRingLocked(id, now) {
				streamsChanged = true
			}
		}
	}

	var cArr [maxEmitterStreams]C.ntaudio_emitter
	for i := 0; i < n; i++ {
		e := emitters[i]
		if e.StreamID != 0 {
			if _, created := o.ensureStreamRingLocked(ntaudio.StreamID(e.StreamID), false); created {
				streamsChanged = true
			}
		}
		cArr[i].pos[0] = C.float(e.Pos[0])
		cArr[i].pos[1] = C.float(e.Pos[1])
		cArr[i].pos[2] = C.float(e.Pos[2])
		cArr[i].gain = C.float(e.Gain)
		cArr[i].ref_dist = C.float(e.RefDist)
		cArr[i].max_dist = C.float(e.MaxDist)
		cArr[i].rolloff = C.float(e.Rolloff)
		cArr[i].stream_id = C.uint32_t(e.StreamID)
		cArr[i].flags = C.uint32_t(e.Flags)
	}
	var p *pump.Pump
	var sinks []pump.StreamSink
	if streamsChanged {
		p, sinks = o.snapshotStreamSinksLocked()
	}
	o.mu.Unlock()

	if p != nil {
		p.SetStreams(sinks)
	}

	o.mu.Lock()
	if !o.closed && o.started && !o.starting && o.activeRebuilds == 0 && globalOutput.Load() == o {
		for id := range activeIDs {
			if sr, ok := o.streamRings[id]; ok && sr != nil {
				C.ntaudio_internal_set_stream_ring(C.uint32_t(id), (*C.ntaudio_ring)(sr.Ptr()))
			}
		}
	}
	o.mu.Unlock()

	var ptr *C.ntaudio_emitter
	if n > 0 {
		ptr = &cArr[0]
	}
	C.ntaudio_internal_emitter_table_publish(tbl, ptr, C.uint32_t(n), C.uint64_t(gen))
}

// MasterRingForTest exposes the underlying C master ring for Go/Swift integration tests.
func (o *Output) MasterRingForTest() *cring.Ring {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.masterRing
}

// PullStreamMonoTimedCABIForTest exercises ntaudio_read_stream_mono_timed with an explicit IO cycle token.
func PullStreamMonoTimedCABIForTest(streamID ntaudio.StreamID, dst []float32, cycleToken uint64) uint32 {
	if len(dst) == 0 {
		return 0
	}
	return uint32(C.ntaudio_read_stream_mono_timed(
		C.uint32_t(streamID),
		(*C.float)(unsafe.Pointer(&dst[0])),
		C.uint32_t(len(dst)),
		C.uint64_t(cycleToken),
	))
}

// PullMasterStereoCABIForTest exercises the exact pure-C reader-guarded
// ntaudio_read_master_planar_stereo path used by Swift's AVAudioSourceNode render block.
func PullMasterStereoCABIForTest(left, right []float32) uint32 {
	n := min(len(left), len(right))
	if n == 0 {
		return 0
	}
	return uint32(C.ntaudio_read_master_planar_stereo(
		(*C.float)(unsafe.Pointer(&left[0])),
		(*C.float)(unsafe.Pointer(&right[0])),
		C.uint32_t(n),
	))
}

// PullMasterStereoTimedCABIForTest exercises ntaudio_read_master_planar_stereo_pos_epoch_timed with an explicit IO cycle token.
func PullMasterStereoTimedCABIForTest(left, right []float32, cycleToken uint64) uint32 {
	n := min(len(left), len(right))
	if n == 0 {
		return 0
	}
	return uint32(C.ntaudio_read_master_planar_stereo_pos_epoch_timed(
		(*C.float)(unsafe.Pointer(&left[0])),
		(*C.float)(unsafe.Pointer(&right[0])),
		C.uint32_t(n),
		nil,
		nil,
		nil,
		C.uint64_t(cycleToken),
	))
}

// PCMWriteCABIForTest invokes the exported ntaudio_pcm_write_f32 C ABI entrypoint directly.
func PCMWriteCABIForTest(sourceID uint32, samples []float32, frames, channels uint32, gen uint64, ptsNs int64, disc uint32) int {
	var ptr *C.float
	if len(samples) > 0 {
		ptr = (*C.float)(unsafe.Pointer(&samples[0]))
	}
	return int(ntaudio_pcm_write_f32(
		C.uint32_t(sourceID),
		ptr,
		C.uint32_t(frames),
		C.uint32_t(channels),
		C.uint64_t(gen),
		C.int64_t(ptsNs),
		C.uint32_t(disc),
	))
}

// TryCopyEmittersCABIForTest invokes C ntaudio_try_copy_emitters directly,
// returning (status, emitters, generation).
func TryCopyEmittersCABIForTest() (int, []EmitterState, uint64) {
	var cBuf [maxEmitterStreams]C.ntaudio_emitter
	var cnt C.uint32_t
	var gen C.uint64_t
	st := int(C.ntaudio_try_copy_emitters(&cBuf[0], C.uint32_t(len(cBuf)), &cnt, &gen))
	if st != 1 {
		return st, nil, uint64(gen)
	}
	n := int(cnt)
	out := make([]EmitterState, n)
	for i := 0; i < n; i++ {
		out[i] = EmitterState{
			Pos:      [3]float32{float32(cBuf[i].pos[0]), float32(cBuf[i].pos[1]), float32(cBuf[i].pos[2])},
			Gain:     float32(cBuf[i].gain),
			RefDist:  float32(cBuf[i].ref_dist),
			MaxDist:  float32(cBuf[i].max_dist),
			Rolloff:  float32(cBuf[i].rolloff),
			StreamID: uint32(cBuf[i].stream_id),
			Flags:    uint32(cBuf[i].flags),
		}
	}
	return 1, out, uint64(gen)
}

// SetEmitterContentionForTest holds (true) or releases (false) o's C emitter
// seqlock in an odd state while preserving the active double-buffer slot index.
func (o *Output) SetEmitterContentionForTest(hold bool) {
	o.ringMu.RLock()
	defer o.ringMu.RUnlock()

	o.mu.Lock()
	if o.closed || o.emitterTbl == nil {
		o.mu.Unlock()
		return
	}
	tbl := o.emitterTbl
	o.mu.Unlock()
	if hold {
		C.ntaudio_internal_emitter_table_add_seq(tbl, 1)
	} else {
		C.ntaudio_internal_emitter_table_add_seq(tbl, 3)
	}
}

// CopyEmittersCABIForTest exercises the exact pure-C ntaudio_copy_emitters
// seqlock snapshot path.
func CopyEmittersCABIForTest() ([]EmitterState, uint64) {
	_, out, gen := TryCopyEmittersCABIForTest()
	return out, gen
}

// RingEpochForTest returns the current C master-ring publication epoch.
func RingEpochForTest() uint64 {
	return uint64(C.ntaudio_internal_ring_epoch())
}

// EnterCReaderForTest increments g_active_readers to test C reader grace synchronization.
func EnterCReaderForTest() {
	C.ntaudio_internal_enter_reader_for_test()
}

// ExitCReaderForTest decrements g_active_readers to release a test C reader hold.
func ExitCReaderForTest() {
	C.ntaudio_internal_exit_reader_for_test()
}

// MachNowForTest returns C.ntaudio_mach_now() for realistic host_time tests.
func MachNowForTest() uint64 {
	return uint64(C.ntaudio_mach_now())
}

// EnsureStreamRingCABIForTest invokes exported ntaudio_ensure_stream_ring directly.
func EnsureStreamRingCABIForTest(streamID uint32) int {
	return int(ntaudio_ensure_stream_ring(C.uint32_t(streamID)))
}

// MasterUnderrunsCABIForTest invokes C ntaudio_master_ring_underruns directly.
func MasterUnderrunsCABIForTest() uint64 {
	return uint64(C.ntaudio_master_ring_underruns())
}

// StreamUnderrunsCABIForTest invokes C ntaudio_stream_ring_underruns directly.
func StreamUnderrunsCABIForTest(streamID uint32) uint64 {
	return uint64(C.ntaudio_stream_ring_underruns(C.uint32_t(streamID)))
}

// ReportPlayedEpochForTest invokes ntaudio_report_played_epoch as CNTAudio.c does.
func ReportPlayedEpochForTest(frames, hostTime, ringEpoch uint64) {
	ntaudio_report_played_epoch(C.uint64_t(frames), C.uint64_t(hostTime), C.uint64_t(ringEpoch))
}

// DirectCInterruptionForTest invokes the exported C ntaudio_interruption entrypoint directly.
func DirectCInterruptionForTest(began bool) {
	v := C.int(0)
	if began {
		v = 1
	}
	ntaudio_interruption(v)
}

// DirectCSetOutputFormatForTest invokes the exported C ntaudio_set_output_format entrypoint directly.
func DirectCSetOutputFormatForTest(sr float64, mf uint32) {
	ntaudio_set_output_format(C.double(sr), C.uint32_t(mf))
}

// ReadMasterPlanarForTest reads stereo planar frames from the published C master ring.
func ReadMasterPlanarForTest(frames int) ([]float32, []float32, uint64, uint64) {
	if frames <= 0 {
		return nil, nil, 0, 0
	}
	l := make([]float32, frames)
	r := make([]float32, frames)
	var pos, epoch C.uint64_t
	var valid C.int
	got := int(C.ntaudio_read_master_planar_stereo_pos_epoch(
		(*C.float)(unsafe.Pointer(&l[0])),
		(*C.float)(unsafe.Pointer(&r[0])),
		C.uint32_t(frames),
		&pos,
		&valid,
		&epoch,
	))
	return l[:got], r[:got], uint64(pos), uint64(epoch)
}

// SetOutputFormat updates the hardware sample rate and IO callback period
// quantum in-place without freeing C rings or resetting renderer state. When the
// device sample rate changes on a running Output, stale old-rate samples in the
// C rings are atomically flushed and prefilled at the new rate so route changes
// never play a pitch-shifted blip. Non-finite or non-positive sample rates are ignored.
func (o *Output) SetOutputFormat(sampleRate float64, maxFrames uint32) {
	o.setOutputFormat(sampleRate, maxFrames, false)
}

func (o *Output) setOutputFormat(sampleRate float64, maxFrames uint32, lockAlreadyHeld bool) {
	if !validOutputSampleRate(sampleRate) {
		if lockAlreadyHeld {
			pkgLifecycleMu.Unlock()
		}
		return
	}
	sr := int(math.Round(sampleRate))
	mf := int(maxFrames)
	if mf <= 0 {
		mf = 512
	} else if mf > defaultRingFrames/2 {
		mf = defaultRingFrames / 2
	}

	if !lockAlreadyHeld {
		pkgLifecycleMu.Lock()
	}
	fmtSeq := nextFormatChangeSeq()
	if lockAlreadyHeld {
		pendingSampleRateBits.Store(math.Float64bits(sampleRate))
		pendingMaxFrames.Store(uint32(mf))
		globalFormatSeq.Store(fmtSeq)
	}

	o.ringMu.RLock()
	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		o.ringMu.RUnlock()
		pkgLifecycleMu.Unlock()
		return
	}
	rateChanged := o.devRate != sr
	if !o.started || o.starting || o.pump == nil || o.masterRing == nil || !rateChanged {
		prevSlice := o.maxSlice
		o.formatSet = true
		o.formatUpdatedSeq = fmtSeq
		o.devRate = sr
		o.maxSlice = mf
		o.cfg.SampleRate = sr
		var p *pump.Pump
		var wg *sync.WaitGroup
		needTopUp := false
		if o.started && !o.starting && !o.stopping && o.pump != nil && o.sessWG != nil {
			p = o.pump
			if mf > prevSlice {
				wg = o.sessWG
				wg.Add(1)
				needTopUp = true
			}
		}
		effLat := o.effectiveOutputLatencyLocked()
		o.mu.Unlock()
		if p != nil {
			p.SetOutputLatency(effLat)
			p.SetDeviceFormat(sr, mf)
		}
		o.ringMu.RUnlock()
		pkgLifecycleMu.Unlock()
		if needTopUp {
			runTrackedOp(wg, p.FinishPrefill)
		}
		return
	}

	// Device sample rate changed on a live Output: unpublish C rings and drain
	// pure-C audio readers before resetting and prefilling at the new rate.
	o.activeRebuilds++
	if globalOutput.Load() == o {
		C.ntaudio_internal_set_master_ring(nil)
		C.ntaudio_internal_clear_stream_rings()
	}
	o.mu.Unlock()
	o.ringMu.RUnlock()

	C.ntaudio_internal_wait_readers()

	o.ringMu.Lock()
	o.mu.Lock()
	if o.closed || !o.started || o.starting || o.stopping || o.pump == nil || o.masterRing == nil || o.sessWG == nil {
		if o.activeRebuilds > 0 {
			o.activeRebuilds--
		}
		if !o.closed && o.started && globalOutput.Load() == o {
			o.publishCRingsLocked()
		}
		o.mu.Unlock()
		o.ringMu.Unlock()
		pkgLifecycleMu.Unlock()
		return
	}
	o.formatSet = true
	o.formatUpdatedSeq = fmtSeq
	o.devRate = sr
	o.maxSlice = mf
	o.cfg.SampleRate = sr
	p := o.pump
	mr := o.masterRing
	effLat := o.effectiveOutputLatencyLocked()
	isGlobal := globalOutput.Load() == o
	var srs []idStreamRing
	if len(o.streamRings) > 0 {
		srs = make([]idStreamRing, 0, len(o.streamRings))
		for id, streamRing := range o.streamRings {
			srs = append(srs, idStreamRing{id: id, ring: streamRing})
		}
	}
	wg := o.sessWG
	wg.Add(1)
	o.mu.Unlock()

	p.SetOutputLatency(effLat)
	p.PrepareFlushForRateChange(func() {
		if isGlobal {
			C.ntaudio_internal_save_master_underruns(C.uint64_t(mr.Underruns()))
			for _, ir := range srs {
				C.ntaudio_internal_save_stream_underruns(C.uint32_t(ir.id), C.uint64_t(ir.ring.Underruns()))
			}
		}
		mr.Reset()
		for _, ir := range srs {
			ir.ring.Reset()
		}
		newMach := uint64(C.ntaudio_mach_now())
		o.mu.Lock()
		o.epochMach = newMach
		o.mu.Unlock()
	}, sr, mf)
	o.ringMu.Unlock()
	pkgLifecycleMu.Unlock()

	runTrackedOp(wg, p.FinishPrefill)

	pkgLifecycleMu.Lock()
	o.mu.Lock()
	if o.pump == p && o.activeRebuilds > 0 {
		o.activeRebuilds--
	}
	if !o.closed && o.started && o.pump == p && globalOutput.Load() == o {
		o.publishCRingsLocked()
	}
	o.mu.Unlock()
	pkgLifecycleMu.Unlock()
}

// ReportPlayed updates the master Clock from Swift's AVAudioEngine ring read
// cursor and mach_absolute_time() host timestamp so AudibleNow() aligns with
// CompositorServices' predicted display time.
func (o *Output) ReportPlayed(frames uint64, hostTime uint64) {
	o.reportPlayed(frames, hostTime, 0)
}

func machTicksToDuration(ticks uint64, num, den uint32) (time.Duration, bool) {
	if den == 0 || num == 0 {
		return 0, false
	}
	q := ticks / uint64(den)
	r := ticks % uint64(den)
	const maxDur = uint64(math.MaxInt64)
	un := uint64(num)
	if q > maxDur/un {
		return time.Duration(math.MaxInt64), true
	}
	hi := q * un
	lo := (r * un) / uint64(den)
	if hi > maxDur-lo {
		return time.Duration(math.MaxInt64), true
	}
	return time.Duration(hi + lo), true
}

func (o *Output) reportPlayed(frames uint64, hostTime uint64, ringEpoch uint64) {
	o.ringMu.RLock()
	defer o.ringMu.RUnlock()

	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		return
	}
	p := o.pump
	mr := o.masterRing
	epochMach := o.epochMach
	num := o.tbNumer
	den := o.tbDenom
	o.mu.Unlock()
	if p == nil || mr == nil {
		return
	}
	if ringEpoch != 0 && uint64(C.ntaudio_internal_ring_epoch()) != ringEpoch {
		// Reject telemetry captured before the most recent C ring reset/publication:
		return
	}
	if frames > mr.ReadPos() {
		return
	}
	if hostTime != 0 && hostTime < epochMach {
		return
	}
	var elapsed time.Duration
	if hostTime > epochMach && den > 0 {
		if d, ok := machTicksToDuration(hostTime-epochMach, num, den); ok {
			elapsed = d
		} else {
			elapsed = o.clock.ElapsedSinceEpoch()
		}
	} else {
		elapsed = o.clock.ElapsedSinceEpoch()
	}
	p.ReportPlayedAt(frames, elapsed)
}

func (o *Output) enqueueInterruptionBeganLocked() {
	if !o.closed && o.started && !o.stopping && !o.obsInInterruptedState && o.renderer != nil {
		o.obsInInterruptedState = true
		if obs, ok := o.renderer.(InterruptionObserver); ok {
			o.notifyQueue = append(o.notifyQueue, intNotifyItem{
				sessSeq: o.sessSeq,
				obs:     obs,
				began:   true,
			})
		}
	}
}

func (o *Output) enqueueInterruptionEndedLocked(sessSeq uint64) {
	if !o.closed && o.started && !o.stopping && o.sessSeq == sessSeq && o.obsInInterruptedState && o.renderer != nil {
		o.obsInInterruptedState = false
		if obs, ok := o.renderer.(InterruptionObserver); ok {
			o.notifyQueue = append(o.notifyQueue, intNotifyItem{
				sessSeq: sessSeq,
				obs:     obs,
				began:   false,
			})
		}
	}
}

func (o *Output) drainInterruptionNotifications() {
	o.mu.Lock()
	if o.deliveringNotify {
		o.mu.Unlock()
		return
	}
	o.deliveringNotify = true
	for len(o.notifyQueue) > 0 {
		item := o.notifyQueue[0]
		o.notifyQueue = o.notifyQueue[1:]
		valid := !o.closed && o.started && !o.stopping && o.sessSeq == item.sessSeq
		o.mu.Unlock()
		if valid && item.obs != nil {
			item.obs.OnAudioInterruption(item.began)
		}
		o.mu.Lock()
	}
	o.deliveringNotify = false
	o.mu.Unlock()
}

// HandleInterruption pauses pumping when an Apple audio session interruption
// begins and resets/rebases/refills all rings seamlessly when the interruption ends.
// Direct Go callers on the global Output must pair HandleInterruption(true) with
// HandleInterruption(false) (Swift callers use owner-scoped cntaudio_interruption_owned).
func (o *Output) HandleInterruption(began bool) {
	if began {
		pkgLifecycleMu.Lock()
		seq := nextIntChangeSeqLocked()
		if cur := globalOutput.Load(); cur == o || cur == nil {
			globalInterrupted = true
			globalIntChangeSeq = seq
		}
		o.beginInterruptionLocked(seq)
		pkgLifecycleMu.Unlock()
		o.drainInterruptionNotifications()
		return
	}

	pkgLifecycleMu.Lock()
	seq := nextIntChangeSeqLocked()
	if cur := globalOutput.Load(); cur == o || cur == nil {
		globalInterrupted = false
		globalIntChangeSeq = seq
	}
	o.finishInterruptionReset(seq)
	o.drainInterruptionNotifications()
}

func (o *Output) beginInterruptionLocked(changeSeq uint64) {
	o.ringMu.RLock()
	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		o.ringMu.RUnlock()
		return
	}
	var p *pump.Pump
	if !o.starting {
		p = o.pump
	}
	o.interrupted = true
	o.intUpdatedSeq = changeSeq
	o.enqueueInterruptionBeganLocked()
	o.mu.Unlock()
	if p != nil {
		p.SetPaused(true)
	}
	o.ringMu.RUnlock()
}

// finishInterruptionReset assumes pkgLifecycleMu is held and unlocks pkgLifecycleMu before returning.
func (o *Output) finishInterruptionReset(changeSeq uint64) {
	o.ringMu.RLock()
	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		o.ringMu.RUnlock()
		pkgLifecycleMu.Unlock()
		return
	}
	wasInt := o.interrupted
	o.interrupted = false
	o.intUpdatedSeq = changeSeq
	if !wasInt {
		o.mu.Unlock()
		o.ringMu.RUnlock()
		pkgLifecycleMu.Unlock()
		return
	}
	startSessSeq := o.sessSeq
	p := o.pump
	mr := o.masterRing
	if !o.started || o.starting || p == nil || mr == nil {
		o.enqueueInterruptionEndedLocked(startSessSeq)
		o.mu.Unlock()
		o.ringMu.RUnlock()
		pkgLifecycleMu.Unlock()
		return
	}
	o.activeRebuilds++
	if globalOutput.Load() == o {
		C.ntaudio_internal_set_master_ring(nil)
		C.ntaudio_internal_clear_stream_rings()
	}
	o.mu.Unlock()
	o.ringMu.RUnlock()

	C.ntaudio_internal_wait_readers()

	o.ringMu.Lock()
	o.mu.Lock()
	if o.closed || !o.started || o.starting || o.stopping || o.pump != p || o.sessSeq != startSessSeq || o.masterRing == nil || o.sessWG == nil {
		if o.pump == p && o.activeRebuilds > 0 {
			o.activeRebuilds--
		}
		if !o.closed && o.started && globalOutput.Load() == o {
			o.publishCRingsLocked()
		}
		o.mu.Unlock()
		o.ringMu.Unlock()
		pkgLifecycleMu.Unlock()
		return
	}
	p = o.pump
	mr = o.masterRing
	sr := o.devRate
	mf := o.maxSlice
	effLat := o.effectiveOutputLatencyLocked()
	isGlobal := globalOutput.Load() == o
	var srs []idStreamRing
	if len(o.streamRings) > 0 {
		srs = make([]idStreamRing, 0, len(o.streamRings))
		for id, streamRing := range o.streamRings {
			srs = append(srs, idStreamRing{id: id, ring: streamRing})
		}
	}
	wg := o.sessWG
	wg.Add(1)
	o.mu.Unlock()

	p.SetOutputLatency(effLat)
	p.PrepareResetAndRebase(func() {
		if isGlobal {
			C.ntaudio_internal_save_master_underruns(C.uint64_t(mr.Underruns()))
			for _, ir := range srs {
				C.ntaudio_internal_save_stream_underruns(C.uint32_t(ir.id), C.uint64_t(ir.ring.Underruns()))
			}
		}
		mr.Reset()
		for _, ir := range srs {
			ir.ring.Reset()
		}
		newMach := uint64(C.ntaudio_mach_now())
		o.mu.Lock()
		o.epochMach = newMach
		o.mu.Unlock()
	}, sr, mf)
	o.ringMu.Unlock()
	pkgLifecycleMu.Unlock()

	runTrackedOp(wg, p.FinishPrefill)

	pkgLifecycleMu.Lock()
	o.ringMu.RLock()
	o.mu.Lock()
	if o.pump == p && o.activeRebuilds > 0 {
		o.activeRebuilds--
	}
	var pauseAgain *pump.Pump
	if !o.closed && o.started && !o.stopping && o.pump == p && o.sessSeq == startSessSeq {
		if o.interrupted || (globalOutput.Load() == o && globalInterrupted) {
			o.interrupted = true
			pauseAgain = p
		} else {
			o.enqueueInterruptionEndedLocked(startSessSeq)
		}
		if globalOutput.Load() == o {
			o.publishCRingsLocked()
		}
	}
	o.mu.Unlock()
	if pauseAgain != nil {
		pauseAgain.SetPaused(true)
	}
	o.ringMu.RUnlock()
	pkgLifecycleMu.Unlock()
}

// Stop unpublishes active C ring pointers, stops the pump goroutine, and waits
// until all concurrent pure-C and Go ring readers and in-flight prefills exit
// while retaining C ring allocations until Close().
func (o *Output) Stop() error {
	for {
		pkgLifecycleMu.Lock()
		o.mu.Lock()
		if o.stopping {
			waitCh := o.stopDone
			o.mu.Unlock()
			pkgLifecycleMu.Unlock()
			<-waitCh
			continue
		}
		if !o.started {
			o.mu.Unlock()
			pkgLifecycleMu.Unlock()
			return nil
		}
		p := o.pump
		wg := o.sessWG
		stopCh := make(chan struct{})
		o.pump = nil
		o.sessWG = nil
		o.renderer = nil
		o.started = false
		o.starting = false
		o.stopping = true
		o.stopDone = stopCh
		o.activeRebuilds = 0
		o.obsInInterruptedState = false
		o.notifyQueue = o.notifyQueue[:0]
		o.interrupted = false
		o.intUpdatedSeq = 0
		if p != nil {
			if wg == nil {
				wg = &sync.WaitGroup{}
			}
			wg.Add(1)
		}
		if globalOutput.CompareAndSwap(o, nil) {
			C.ntaudio_internal_set_master_ring(nil)
			C.ntaudio_internal_clear_stream_rings()
			C.ntaudio_internal_set_emitter_table(nil)
			C.ntaudio_internal_reset_saved_underruns()
		}
		o.mu.Unlock()
		pkgLifecycleMu.Unlock()

		if p != nil {
			runTrackedOp(wg, p.Stop)
		}
		if wg != nil {
			wg.Wait()
		}
		// Drain any active pure-C realtime callbacks and Go ring readers before clearing
		// o.stopping so a subsequent Start() resetting C rings or clock cannot race an
		// in-flight read or the old pump's final clock update:
		C.ntaudio_internal_wait_readers()
		o.ringMu.Lock()
		o.mu.Lock()
		o.stopping = false
		o.stopDone = nil
		close(stopCh)
		o.mu.Unlock()
		o.ringMu.Unlock()
		return nil
	}
}

// Close unpublishes all C pointers, stops pumping, waits until all in-flight
// prefills, pure-C readers, and Go ring/telemetry readers exit, and frees all C
// ring and emitter-table allocations owned by Output. Once closed, Start returns ErrClosed.
func (o *Output) Close() error {
	for {
		pkgLifecycleMu.Lock()
		o.mu.Lock()
		if o.stopping {
			waitCh := o.stopDone
			o.mu.Unlock()
			pkgLifecycleMu.Unlock()
			<-waitCh
			continue
		}
		if o.closed {
			o.mu.Unlock()
			pkgLifecycleMu.Unlock()
			return nil
		}
		p := o.pump
		wg := o.sessWG
		stopCh := make(chan struct{})
		o.pump = nil
		o.sessWG = nil
		o.renderer = nil
		o.started = false
		o.starting = false
		o.closed = true
		o.stopping = true
		o.stopDone = stopCh
		o.activeRebuilds = 0
		o.obsInInterruptedState = false
		o.notifyQueue = o.notifyQueue[:0]
		o.interrupted = false
		o.intUpdatedSeq = 0
		if p != nil {
			if wg == nil {
				wg = &sync.WaitGroup{}
			}
			wg.Add(1)
		}
		if globalOutput.CompareAndSwap(o, nil) {
			C.ntaudio_internal_set_master_ring(nil)
			C.ntaudio_internal_clear_stream_rings()
			C.ntaudio_internal_set_emitter_table(nil)
			C.ntaudio_internal_reset_saved_underruns()
		} else if o.emitterTbl != nil {
			C.ntaudio_internal_clear_emitter_table_if(o.emitterTbl)
		}
		o.mu.Unlock()
		pkgLifecycleMu.Unlock()

		if p != nil {
			runTrackedOp(wg, p.Stop)
		}
		if wg != nil {
			wg.Wait()
		}

		// Ensure every concurrent pure-C reader that entered before NULL publication has exited
		// AND every Go ringMu.RLock holder (ReportPlayed, SetOutputFormat, ActivateStreamRing,
		// HandleInterruption, PublishEmitters) has completed before freeing C memory:
		C.ntaudio_internal_wait_readers()
		o.ringMu.Lock()
		o.mu.Lock()
		if o.emitterTbl != nil {
			C.free(unsafe.Pointer(o.emitterTbl))
			o.emitterTbl = nil
		}
		if o.masterRing != nil {
			o.masterRing.Free()
			o.masterRing = nil
		}
		for id, sr := range o.streamRings {
			sr.Free()
			delete(o.streamRings, id)
		}
		for _, c := range o.coolingRings {
			c.ring.Free()
		}
		o.coolingRings = nil
		for _, r := range o.retiredRings {
			r.Free()
		}
		o.retiredRings = nil
		o.stopping = false
		o.stopDone = nil
		close(stopCh)
		o.mu.Unlock()
		o.ringMu.Unlock()
		return nil
	}
}

// --- Exported Go C ABI entrypoints (control/timer threads only) ---

//export ntaudio_ensure_stream_ring
func ntaudio_ensure_stream_ring(streamID C.uint32_t) C.int {
	pkgLifecycleMu.Lock()
	o := globalOutput.Load()
	pkgLifecycleMu.Unlock()
	if o == nil {
		return 0
	}
	if o.activateStreamRing(ntaudio.StreamID(streamID), true) == nil {
		return 0
	}
	return 1
}

//export ntaudio_set_output_format
func ntaudio_set_output_format(sampleRate C.double, maxFrames C.uint32_t) {
	sr := float64(sampleRate)
	if !validOutputSampleRate(sr) {
		return
	}
	mf := uint32(maxFrames)
	if mf == 0 {
		mf = 512
	} else if mf > defaultRingFrames/2 {
		mf = defaultRingFrames / 2
	}
	pkgLifecycleMu.Lock()
	o := globalOutput.Load()
	if o == nil {
		fmtSeq := nextFormatChangeSeq()
		pendingSampleRateBits.Store(math.Float64bits(sr))
		pendingMaxFrames.Store(mf)
		globalFormatSeq.Store(fmtSeq)
		pkgLifecycleMu.Unlock()
		return
	}
	// setOutputFormat(..., true) updates pendingSampleRateBits/globalFormatSeq and unlocks pkgLifecycleMu:
	o.setOutputFormat(sr, mf, true)
}

//export ntaudio_set_output_latency_ns
func ntaudio_set_output_latency_ns(latencyNs C.int64_t) {
	ns := int64(latencyNs)
	if ns <= 0 {
		return
	}
	pkgLifecycleMu.Lock()
	pendingOutputLatencyNs.Store(ns)
	o := globalOutput.Load()
	if o != nil {
		o.setHardwareOutputLatency(time.Duration(ns))
	}
	pkgLifecycleMu.Unlock()
}

//export ntaudio_report_played
func ntaudio_report_played(frames C.uint64_t, hostTime C.uint64_t) {
	if o := globalOutput.Load(); o != nil {
		o.reportPlayed(uint64(frames), uint64(hostTime), 0)
	}
}

//export ntaudio_report_played_epoch
func ntaudio_report_played_epoch(frames C.uint64_t, hostTime C.uint64_t, ringEpoch C.uint64_t) {
	if o := globalOutput.Load(); o != nil {
		o.reportPlayed(uint64(frames), uint64(hostTime), uint64(ringEpoch))
	}
}

//export ntaudio_interruption
func ntaudio_interruption(began C.int) {
	isBegan := began != 0
	pkgLifecycleMu.Lock()
	seq := nextIntChangeSeqLocked()
	globalInterrupted = isBegan
	globalIntChangeSeq = seq
	o := globalOutput.Load()
	if o == nil {
		pkgLifecycleMu.Unlock()
		return
	}
	if isBegan {
		o.beginInterruptionLocked(seq)
		pkgLifecycleMu.Unlock()
		o.drainInterruptionNotifications()
		return
	}
	// finishInterruptionReset unlocks pkgLifecycleMu before returning:
	o.finishInterruptionReset(seq)
	o.drainInterruptionNotifications()
}

//export ntaudio_pcm_write_f32
func ntaudio_pcm_write_f32(
	sourceID C.uint32_t,
	interleaved *C.float,
	frames C.uint32_t,
	channels C.uint32_t,
	generation C.uint64_t,
	ptsNs C.int64_t,
	discontinuity C.uint32_t,
) C.int {
	if channels == 0 {
		return -3
	}
	if frames > 0 && interleaved == nil {
		return -4
	}
	total64 := uint64(frames) * uint64(channels)
	if total64 > 1<<20 {
		return -5
	}
	if ptsNs < 0 {
		return -6
	}
	o := globalOutput.Load()
	if o == nil {
		return 0
	}
	src := o.lookupPCMSource(uint32(sourceID))
	if src == nil {
		return -2
	}
	if int(channels) != src.Channels() {
		return -3
	}
	if frames == 0 {
		return 1
	}
	samples := unsafe.Slice((*float32)(unsafe.Pointer(interleaved)), int(total64))
	ok, err := src.WriteFloat32(samples, pcm.ChunkMeta{
		Generation:    uint64(generation),
		PTS:           time.Duration(int64(ptsNs)),
		Discontinuity: discontinuity != 0,
	})
	if err != nil {
		return -6
	}
	if !ok {
		return 0
	}
	return 1
}

//export ntaudio_pcm_flush
func ntaudio_pcm_flush(sourceID C.uint32_t, generation C.uint64_t) {
	o := globalOutput.Load()
	if o == nil {
		return
	}
	if src := o.lookupPCMSource(uint32(sourceID)); src != nil {
		src.Flush(uint64(generation))
	}
}

//export ntaudio_pcm_set_paused
func ntaudio_pcm_set_paused(sourceID C.uint32_t, paused C.int) {
	o := globalOutput.Load()
	if o == nil {
		return
	}
	if src := o.lookupPCMSource(uint32(sourceID)); src != nil {
		src.SetPaused(paused != 0)
	}
}

//export ntaudio_pcm_set_gain
func ntaudio_pcm_set_gain(sourceID C.uint32_t, gain C.float) {
	o := globalOutput.Load()
	if o == nil {
		return
	}
	if src := o.lookupPCMSource(uint32(sourceID)); src != nil {
		src.SetGain(float32(gain))
	}
}

//export ntaudio_pcm_audible_time_ns
func ntaudio_pcm_audible_time_ns(sourceID C.uint32_t, ptsNsOut *C.int64_t, genOut *C.uint64_t) C.int {
	o := globalOutput.Load()
	if o == nil {
		return 0
	}
	src := o.lookupPCMSource(uint32(sourceID))
	if src == nil {
		return 0
	}
	pts, gen, ok := src.AudibleMediaTimeGen(o.Clock())
	if !ok {
		return 0
	}
	if ptsNsOut != nil {
		*ptsNsOut = C.int64_t(int64(pts))
	}
	if genOut != nil {
		*genOut = C.uint64_t(gen)
	}
	return 1
}
