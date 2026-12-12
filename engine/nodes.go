// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

// Package engine implements the pure-Go, zero-allocation mix graph, smoothed
// DSP nodes, per-emitter spatial streams, buses, master soft limiter, and
// atomic peak/RMS meters shared across desktop, WebAssembly, Apple devices, and
// offline rendering.
//
// Signal flow:
//
//	Source -> (Effects) -> Emitter mono stream -> Spatialize -> Bus -> Master
//
// Backends that perform hardware/OS HRTF spatialization (output/apple in
// systemSpatialized mode) read per-emitter mono streams before spatialization
// via RenderStream while non-emitter stereo channels remain on the Master bus.
package engine

import (
	"math"
	"sync/atomic"

	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/inst"
	"nimbleterminal.dev/ntaudio/internal/ring"
	"nimbleterminal.dev/ntaudio/seq"
	"nimbleterminal.dev/ntaudio/source/pcm"
)

// DefaultMaxBlockFrames is the maximum block slice size preallocated per graph node.
const DefaultMaxBlockFrames = 4096

// BlockCtx carries frame timing for a single DSP block evaluation.
//
// Composite or wrapper SourceNodes inside an Engine Graph should forward ctx
// or derive sub-blocks via BlockCtx.Slice (and implement CompositeSource or
// register inner nodes via GraphBuilder.RegisterSource) so enclosing Engine
// render-step tracking, multi-sub-chunk block caching, SequencerDriver fan-out
// tracking, and SwapGraph detach/reattach cleanup apply seamlessly. Hand-built
// BlockCtx{Start, Frames} literals carry no Engine step identity and cache
// only the single most recently rendered exact (Start, Frames) block; inner
// sources rendered with literal contexts receive SwapGraph detach/reattach
// cleanup only when exposed to the Graph via CompositeSource or
// GraphBuilder.RegisterSource (unexposed inner sources called with literal
// contexts receive no Engine detach or fan-out tracking).
type BlockCtx struct {
	Start  uint64
	Frames int

	eng            *Engine
	sessEpoch      uint64
	renderStep     uint64
	streamFallback bool
}

// Slice returns a sub-block BlockCtx for [start, start+frames) while preserving
// the enclosing Engine render-step identity for composite SourceNodes that sub-chunk.
func (c BlockCtx) Slice(start uint64, frames int) BlockCtx {
	c.Start = start
	c.Frames = frames
	return c
}

// MeterSnapshot holds instantaneous block peak and RMS levels in linear amplitude.
type MeterSnapshot struct {
	PeakL float32
	PeakR float32
	RMSL  float32
	RMSR  float32
}

// AtomicMeter publishes lock-free Peak and RMS levels from the render path to
// UI, NT3D, Nebula, and OSC threads without allocations or locks.
type AtomicMeter struct {
	peakL atomic.Uint32
	peakR atomic.Uint32
	rmsL  atomic.Uint32
	rmsR  atomic.Uint32
}

// ObserveStereo computes Peak and RMS over left[:n] and right[:n] and publishes them atomically.
func (m *AtomicMeter) ObserveStereo(left, right []float32) {
	n := len(left)
	if len(right) < n {
		n = len(right)
	}
	if n == 0 {
		m.peakL.Store(0)
		m.peakR.Store(0)
		m.rmsL.Store(0)
		m.rmsR.Store(0)
		return
	}
	var pL, pR float32
	var sL, sR float64
	for i := 0; i < n; i++ {
		lv := left[i]
		rv := right[i]
		al := lv
		if al < 0 {
			al = -al
		}
		ar := rv
		if ar < 0 {
			ar = -ar
		}
		if al > pL {
			pL = al
		}
		if ar > pR {
			pR = ar
		}
		sL += float64(lv) * float64(lv)
		sR += float64(rv) * float64(rv)
	}
	invN := 1.0 / float64(n)
	m.peakL.Store(math.Float32bits(pL))
	m.peakR.Store(math.Float32bits(pR))
	m.rmsL.Store(math.Float32bits(float32(math.Sqrt(sL * invN))))
	m.rmsR.Store(math.Float32bits(float32(math.Sqrt(sR * invN))))
}

// ObserveMono computes Peak and RMS over mono[:n] and publishes equal L/R values atomically.
func (m *AtomicMeter) ObserveMono(mono []float32) {
	m.ObserveMonoScaled(mono, 1.0)
}

// ObserveMonoScaled computes Peak and RMS over mono[:n] scaled by scale without
// mutating mono[:n] and publishes equal L/R values atomically.
func (m *AtomicMeter) ObserveMonoScaled(mono []float32, scale float32) {
	n := len(mono)
	if n == 0 || scale <= 0 || math.IsNaN(float64(scale)) {
		m.peakL.Store(0)
		m.peakR.Store(0)
		m.rmsL.Store(0)
		m.rmsR.Store(0)
		return
	}
	var pk float32
	var sum float64
	for i := 0; i < n; i++ {
		v := mono[i] * scale
		av := v
		if av < 0 {
			av = -av
		}
		if av > pk {
			pk = av
		}
		sum += float64(v) * float64(v)
	}
	rms := float32(math.Sqrt(sum / float64(n)))
	pkBits := math.Float32bits(pk)
	rmsBits := math.Float32bits(rms)
	m.peakL.Store(pkBits)
	m.peakR.Store(pkBits)
	m.rmsL.Store(rmsBits)
	m.rmsR.Store(rmsBits)
}

// Snapshot reads the latest published Peak and RMS levels lock-free.
func (m *AtomicMeter) Snapshot() MeterSnapshot {
	return MeterSnapshot{
		PeakL: math.Float32frombits(m.peakL.Load()),
		PeakR: math.Float32frombits(m.peakR.Load()),
		RMSL:  math.Float32frombits(m.rmsL.Load()),
		RMSR:  math.Float32frombits(m.rmsR.Load()),
	}
}

// GainRamp applies block-ramped linear gain without zipper noise.
type GainRamp struct {
	initialized bool
	cur         float32
	target      float32
	muted       bool
}

func NewGainRamp(initial float32) GainRamp {
	return GainRamp{cur: initial, target: initial, initialized: true}
}

func (g *GainRamp) SetTarget(v float32) {
	if math.IsNaN(float64(v)) || v < 0 {
		v = 0
	} else if v > 4.0 {
		v = 4.0
	}
	g.target = v
	if !g.initialized {
		g.cur = v
		g.initialized = true
	}
}

func (g *GainRamp) Target() float32 { return g.target }
func (g *GainRamp) Current() float32 {
	if !g.initialized {
		return g.target
	}
	return g.cur
}
func (g *GainRamp) Muted() bool     { return g.muted }
func (g *GainRamp) SetMuted(m bool) { g.muted = m }

func sanitizeGainValue(v float32) float32 {
	if math.IsNaN(float64(v)) || v < 0 {
		return 0
	}
	if v > 4.0 {
		return 4.0
	}
	return v
}

func NewGainRampFrom(cur, target float32, muted bool) GainRamp {
	r := GainRamp{cur: sanitizeGainValue(cur), initialized: true, muted: muted}
	r.SetTarget(target)
	return r
}

// Snap resets ramp smoothing so the next block begins immediately at the configured target/mute state.
func (g *GainRamp) Snap() {
	g.initialized = false
}

func (g *GainRamp) ProcessMono(buf []float32) {
	n := len(buf)
	if n == 0 {
		return
	}
	tgt := g.target
	if g.muted {
		tgt = 0
	}
	if !g.initialized {
		g.cur = tgt
		g.initialized = true
	}
	if g.cur == tgt {
		if tgt == 1.0 {
			return
		}
		if tgt == 0 {
			clear(buf)
			return
		}
		for i := range buf {
			buf[i] *= tgt
		}
		return
	}
	step := (tgt - g.cur) / float32(n)
	cur := g.cur
	for i := range buf {
		cur += step
		buf[i] *= cur
	}
	g.cur = tgt
}

// ApplyMonoNonAdvancing applies g's current->target ramp across buf without
// mutating g.cur (used when multiple per-emitter mono streams share Master gain
// before the Master stereo pass advances g.cur once per block).
func (g *GainRamp) ApplyMonoNonAdvancing(buf []float32) {
	n := len(buf)
	if n == 0 {
		return
	}
	tgt := g.target
	if g.muted {
		tgt = 0
	}
	cur := g.cur
	if !g.initialized {
		cur = tgt
	}
	if cur == tgt {
		if tgt == 1.0 {
			return
		}
		if tgt == 0 {
			clear(buf)
			return
		}
		for i := range buf {
			buf[i] *= tgt
		}
		return
	}
	step := (tgt - cur) / float32(n)
	for i := range buf {
		cur += step
		buf[i] *= cur
	}
}

// AdvanceFrames steps g's block-smoothing state as if a non-empty block had been processed.
func (g *GainRamp) AdvanceFrames(n int) {
	if n <= 0 {
		return
	}
	tgt := g.target
	if g.muted {
		tgt = 0
	}
	g.cur = tgt
	g.initialized = true
}

func (g *GainRamp) ProcessStereo(left, right []float32) {
	n := min(len(left), len(right))
	if n == 0 {
		return
	}
	tgt := g.target
	if g.muted {
		tgt = 0
	}
	if !g.initialized {
		g.cur = tgt
		g.initialized = true
	}
	if g.cur == tgt {
		if tgt == 1.0 {
			return
		}
		if tgt == 0 {
			clear(left[:n])
			clear(right[:n])
			return
		}
		for i := 0; i < n; i++ {
			left[i] *= tgt
			right[i] *= tgt
		}
		return
	}
	step := (tgt - g.cur) / float32(n)
	cur := g.cur
	for i := 0; i < n; i++ {
		cur += step
		left[i] *= cur
		right[i] *= cur
	}
	g.cur = tgt
}

// PanRamp applies block-ramped equal-power stereo panning [-1..+1].
type PanRamp struct {
	initialized bool
	curL        float32
	curR        float32
	targetPan   float32
}

func NewPanRamp(pan float32) PanRamp {
	p := PanRamp{}
	p.SetPan(pan)
	p.curL, p.curR = panGains(p.targetPan)
	p.initialized = true
	return p
}

func (p *PanRamp) TargetPan() float32 { return p.targetPan }

func NewPanRampFrom(prev PanRamp, targetPan float32) PanRamp {
	next := prev
	if !next.initialized {
		next.curL, next.curR = panGains(next.targetPan)
		next.initialized = true
	}
	next.SetPan(targetPan)
	return next
}

func (p *PanRamp) SetPan(pan float32) {
	if math.IsNaN(float64(pan)) {
		pan = 0
	} else if pan < -1 {
		pan = -1
	} else if pan > 1 {
		pan = 1
	}
	p.targetPan = pan
}

// Snap resets pan ramp smoothing so the next block begins immediately at targetPan.
func (p *PanRamp) Snap() {
	p.initialized = false
}

func panGains(pan float32) (float32, float32) {
	// Normalize so pan == 0 leaves a stereo signal at unity (1.0, 1.0) or equal-power mono:
	// Using sin/cos scaled by sqrt(2) gives (1.0, 1.0) at center, (sqrt(2), 0) hard-left!
	// For safe unity headroom on stereo sources, standard stereo balance/equal-power:
	theta := float64(pan+1.0) * (math.Pi * 0.25)
	return float32(math.Cos(theta) * math.Sqrt2), float32(math.Sin(theta) * math.Sqrt2)
}

func (p *PanRamp) ProcessStereo(left, right []float32) {
	n := min(len(left), len(right))
	if n == 0 {
		return
	}
	tgtL, tgtR := panGains(p.targetPan)
	if !p.initialized {
		p.curL = tgtL
		p.curR = tgtR
		p.initialized = true
	}
	if p.curL == tgtL && p.curR == tgtR {
		if p.targetPan == 0 {
			return
		}
		for i := 0; i < n; i++ {
			left[i] *= tgtL
			right[i] *= tgtR
		}
		return
	}
	invN := 1.0 / float32(n)
	stepL := (tgtL - p.curL) * invN
	stepR := (tgtR - p.curR) * invN
	cL, cR := p.curL, p.curR
	for i := 0; i < n; i++ {
		cL += stepL
		cR += stepR
		left[i] *= cL
		right[i] *= cR
	}
	p.curL = tgtL
	p.curR = tgtR
}

// SoftLimitInPlace applies a C1-continuous rational soft-knee master limiter
// in-place over left[:n] and right[:n]:
//   - Linear (exact identity) up to Threshold = 0.85 (-1.41 dBFS).
//   - Smoothly asymptotic to Ceiling = 0.999 above Threshold so even hostile
//     full-scale input never clips [-1.0, +1.0].
func SoftLimitInPlace(left, right []float32) {
	const (
		threshold = float32(0.85)
		ceiling   = float32(0.999)
		headroom  = ceiling - threshold
	)
	n := min(len(left), len(right))
	for i := 0; i < n; i++ {
		left[i] = softLimitSample(left[i], threshold, headroom)
		right[i] = softLimitSample(right[i], threshold, headroom)
	}
}

func softLimitSample(x, threshold, headroom float32) float32 {
	if math.IsNaN(float64(x)) || math.IsInf(float64(x), 0) {
		return 0
	}
	if x >= -threshold && x <= threshold {
		return x
	}
	if x > threshold {
		ex := x - threshold
		return threshold + (headroom*ex)/(headroom+ex)
	}
	ex := -x - threshold
	return -(threshold + (headroom*ex)/(headroom+ex))
}

// SourceNode produces stereo (and downmixed mono) audio blocks on the render path
// with zero allocations. Surviving SourceNode pointers may be shared across atomic
// Graph swaps (e.g. during live Nebula edits) so sounding voices never drop.
type SourceNode interface {
	TargetID() ntaudio.TargetID
	HandleEvent(ev ntaudio.Event)
	RenderStereo(ctx BlockCtx, left, right []float32)
	ResetSession()
}

// CompositeSource may be implemented by wrapper or composite SourceNodes
// (such as Nebula stage chains) to expose inner SourceNodes for SwapGraph
// attach/detach lifecycle tracking without separate GraphBuilder.RegisterSource calls.
type CompositeSource interface {
	WrappedSources() []SourceNode
}

// TargetMatcher may be implemented by composite SourceNodes (such as Nebula
// stage chains) that handle EventParam messages for multiple node TargetIDs.
type TargetMatcher interface {
	MatchesTarget(id ntaudio.TargetID) bool
}

// StageKind identifies an inline stereo DSP stage (Gain, Pan, or Meter).
type StageKind uint8

const (
	StageGain StageKind = iota + 1
	StagePan
	StageMeter
)

// StereoStage is a preallocated inline stereo Gain, Pan, or Meter stage
// addressable by TargetID. Surviving *StereoStage pointers can be shared across
// atomic Graph swaps so GainRamp/PanRamp state never clicks on live reloads.
type StereoStage struct {
	Target ntaudio.TargetID
	Kind   StageKind
	Gain   GainRamp
	Pan    PanRamp
	Meter  *AtomicMeter
}

// ApplyParam applies a live EventParam targeting s with zero allocations.
func (s *StereoStage) ApplyParam(ev ntaudio.Event) {
	if s.Target == 0 || s.Target != ev.Target {
		return
	}
	switch s.Kind {
	case StageGain:
		if ev.Aux == ntaudio.ParamGain {
			s.Gain.SetTarget(ev.Value)
		} else if ev.Aux == ntaudio.ParamMute {
			s.Gain.SetMuted(ev.Value >= 0.5)
		}
	case StagePan:
		if ev.Aux == ntaudio.ParamPan {
			s.Pan.SetPan(ev.Value)
		}
	}
}

// Snap resets Gain/Pan ramp smoothing so a fresh session starts directly at the target values.
func (s *StereoStage) Snap() {
	s.Gain.Snap()
	s.Pan.Snap()
}

// ProcessStereo evaluates s in-place over left[:n] and right[:n] with zero allocations.
func (s *StereoStage) ProcessStereo(left, right []float32) {
	switch s.Kind {
	case StageGain:
		s.Gain.ProcessStereo(left, right)
	case StagePan:
		s.Pan.ProcessStereo(left, right)
	case StageMeter:
		if s.Meter != nil {
			s.Meter.ObserveStereo(left, right)
		}
	}
}

// SequencerDriver advances a single *seq.Sequencer once per render chunk and
// fans its timestamped MIDI events out in lockstep to one or more
// InstrumentSources, eliminating multi-sequencer drift when a song drives
// multiple synths.
type SequencerDriver struct {
	sq            *seq.Sequencer
	lookahead     *ring.SPSC[ntaudio.Event]
	hasDelivered  bool
	lastEngine    *Engine
	lastSessEpoch uint64
	lastStep      uint64
	hasStep       bool
}

// NewSequencerDriver wraps sq in a reusable fan-out driver for GraphBuilder.
func NewSequencerDriver(sq *seq.Sequencer) *SequencerDriver {
	return &SequencerDriver{
		sq:        sq,
		lookahead: ring.New[ntaudio.Event](16384),
	}
}

// Sequencer returns the underlying *seq.Sequencer.
func (d *SequencerDriver) Sequencer() *seq.Sequencer { return d.sq }

// ResetSession resets buffered lookahead events and rebases the underlying
// Sequencer back to frame 0 for a new output session.
func (d *SequencerDriver) ResetSession() {
	d.ResetSessionAt(0)
}

// ResetSessionAt resets buffered lookahead events and rebases the underlying
// Sequencer from at least sessionEndFrame (when already initialized in this session)
// back to frame 0 for a new output session.
func (d *SequencerDriver) ResetSessionAt(sessionEndFrame uint64) {
	d.lookahead.Reset()
	d.hasDelivered = false
	d.lastEngine = nil
	d.lastSessEpoch = 0
	d.lastStep = 0
	d.hasStep = false
	if d.sq != nil {
		d.sq.ResetSessionAt(sessionEndFrame)
	}
}

func isSameOrNextStep(prevEng *Engine, prevSess, prevStep uint64, curEng *Engine, curSess, curStep uint64) bool {
	return prevEng == curEng && prevSess == curSess && (prevStep == curStep || prevStep+1 == curStep)
}

func drainRingBefore(r *ring.SPSC[ntaudio.Event], minFrame uint64) {
	for {
		ev, ok := r.Peek()
		if !ok || ev.Frame >= minFrame {
			break
		}
		r.ConsumeOne()
	}
}

func (d *SequencerDriver) stepChunk(eng *Engine, sessEpoch, renderStep, subStart, subEnd uint64, targets []*InstrumentSource) {
	if d.hasStep && !isSameOrNextStep(d.lastEngine, d.lastSessEpoch, d.lastStep, eng, sessEpoch, renderStep) {
		drainRingBefore(d.lookahead, subStart)
	}
	d.lastEngine = eng
	d.lastSessEpoch = sessEpoch
	d.lastStep = renderStep
	d.hasStep = true

	for i := 0; i < len(targets); i++ {
		tgt := targets[i]
		if tgt == nil {
			continue
		}
		if tgt.lastDriver == d && tgt.lastEngine == eng && tgt.hasDriverStep &&
			tgt.lastSessionEpoch == sessEpoch && tgt.lastDriverStep == renderStep {
			continue
		}
		wasAttached := tgt.lastDriver == d && tgt.hasDriverStep &&
			isSameOrNextStep(tgt.lastEngine, tgt.lastSessionEpoch, tgt.lastDriverStep, eng, sessEpoch, renderStep)
		reattachReset := tgt.pendingReattachReset.Swap(false)
		hadStepGap := (!wasAttached && reattachReset) || (tgt.hasRenderStep &&
			!isSameOrNextStep(tgt.lastRenderEngine, tgt.lastRenderSess, tgt.lastRenderStep, eng, sessEpoch, renderStep))
		if !wasAttached {
			cutoff := max(tgt.detachWriteSeq.Swap(0), tgt.lastActiveWriteSeq)
			if hadStepGap && cutoff > 0 {
				tgt.liveQueue.DropNoteOnsBeforeUpToSeq(subStart, cutoff)
			}
			tgt.seqEvents.Reset()
			if hadStepGap || tgt.lastDriver != nil || tgt.lastSeq != nil {
				_ = tgt.seqEvents.TryPush(ntaudio.AllSoundOffEvent(subStart, tgt.target, 0, true))
				_ = tgt.seqEvents.TryPush(ntaudio.SystemResetEvent(subStart, tgt.target))
				_ = tgt.seqEvents.TryPush(ntaudio.AllNotesOffEvent(subStart, tgt.target, 0, true))
				if dp := tgt.defaultProg.Load(); (dp & 0x100) != 0 {
					_ = tgt.seqEvents.TryPush(ntaudio.ProgramEvent(subStart, tgt.target, 0, uint8(dp&0x7F)))
				}
				tgt.lastSeq = nil
			}
			if d.hasDelivered && d.sq != nil {
				d.sq.EmitChaseAtFrame(subStart, tgt.target, tgt.seqEvents)
			}
			tgt.liveQueue.RebaseBefore(subStart)
			tgt.lastDriver = d
			tgt.lastEngine = eng
		} else {
			tgt.detachWriteSeq.Store(0)
			// If a fanout target was not routed to any active strip in the previous chunk
			// (or if Engine.Render jumped ahead across a skipped block), apply any queued
			// sequenced events strictly before subStart so its ring cannot stall siblings.
			curInst := tgt.slot.Load()
			for {
				oldEv, ok := tgt.seqEvents.Peek()
				if !ok || oldEv.Frame >= subStart {
					break
				}
				tgt.seqEvents.ConsumeOne()
				if curInst != nil {
					curInst.Handle(oldEv)
				}
			}
		}
		tgt.lastSessionEpoch = sessEpoch
		tgt.lastDriverStep = renderStep
		tgt.hasDriverStep = true
		tgt.lastRenderEngine = eng
		tgt.lastRenderSess = sessEpoch
		tgt.lastRenderStep = renderStep
		tgt.hasRenderStep = true
		tgt.lastActiveWriteSeq = tgt.inRing.WriteCount()
	}

	hasTargetSpace := func() bool {
		for i := 0; i < len(targets); i++ {
			if tgt := targets[i]; tgt != nil && tgt.seqEvents.AvailableWrite() == 0 {
				return false
			}
		}
		return true
	}

	for hasTargetSpace() {
		if d.sq != nil {
			d.sq.AdvanceToRing(subStart, subEnd, d.lookahead)
			d.hasDelivered = true
		}
		progressed := false
		for hasTargetSpace() {
			ev, ok := d.lookahead.Peek()
			if !ok || ev.Frame >= subEnd {
				break
			}
			d.lookahead.ConsumeOne()
			progressed = true
			for i := 0; i < len(targets); i++ {
				tgt := targets[i]
				if tgt == nil {
					continue
				}
				dup := false
				for j := 0; j < i; j++ {
					if targets[j] == tgt {
						dup = true
						break
					}
				}
				if dup {
					continue
				}
				outEv := ev
				outEv.Target = tgt.target
				_ = tgt.seqEvents.TryPush(outEv)
			}
		}
		if _, ok := d.lookahead.Peek(); ok || !progressed || d.sq == nil {
			break
		}
	}
}

type graphDetachRecorder interface {
	graphDetachTarget() any
	recordGraphAttach(eng *Engine)
	recordGraphDetach(eng *Engine)
}

type sourceBlockCache struct {
	eng          *Engine
	sess         uint64
	step         uint64
	promotedStep uint64
	detachEpoch  uint64
	inWriteSeq   uint64
	start        uint64
	frames       int
	fromFallback bool
	valid        bool
}

func (c *sourceBlockCache) reset() {
	*c = sourceBlockCache{}
}

func (c *sourceBlockCache) lookup(ctx BlockCtx, total int, curDetachEpoch uint64, allowPromote, allowNilReuse bool) (off int, hit bool) {
	if !c.valid || ctx.Start < c.start {
		return 0, false
	}
	rel := ctx.Start - c.start
	if rel >= uint64(c.frames) || uint64(total) > uint64(c.frames)-rel {
		return 0, false
	}
	if ctx.eng == nil {
		if c.eng == nil {
			if !allowNilReuse || c.detachEpoch != curDetachEpoch || ctx.Start != c.start || total != c.frames {
				return 0, false
			}
			return 0, true
		}
		if c.eng.sessionEpoch.Load() != c.sess {
			return 0, false
		}
		curStep := c.eng.renderStep.Load()
		if !c.fromFallback {
			if curStep != c.step {
				return 0, false
			}
			return int(rel), true
		}
		if c.detachEpoch != curDetachEpoch {
			return 0, false
		}
		wantStep := c.step
		if c.promotedStep != 0 {
			wantStep = c.promotedStep
		}
		if curStep != wantStep {
			return 0, false
		}
		return int(rel), true
	}
	if c.eng == nil {
		if c.detachEpoch != curDetachEpoch || !allowPromote || ctx.Start != c.start || total != c.frames {
			return 0, false
		}
		if !ctx.streamFallback {
			c.eng = ctx.eng
			c.sess = ctx.sessEpoch
			c.step = ctx.renderStep
			c.fromFallback = false
			c.promotedStep = 0
		}
		return 0, true
	}
	if c.eng != ctx.eng || c.sess != ctx.sessEpoch {
		return 0, false
	}
	if !c.fromFallback {
		if c.step != ctx.renderStep {
			return 0, false
		}
		return int(rel), true
	}
	if c.detachEpoch != curDetachEpoch {
		return 0, false
	}
	if ctx.streamFallback {
		if c.promotedStep == 0 {
			if ctx.renderStep != c.step {
				return 0, false
			}
		} else if ctx.renderStep != c.promotedStep {
			return 0, false
		}
		return int(rel), true
	}
	if !allowPromote {
		return 0, false
	}
	if c.promotedStep == 0 {
		if ctx.renderStep != c.step+1 {
			return 0, false
		}
	} else if ctx.renderStep != c.promotedStep && ctx.renderStep != c.promotedStep+1 {
		return 0, false
	}
	off = int(rel)
	if off+total == c.frames {
		c.fromFallback = false
		c.step = ctx.renderStep
		c.promotedStep = 0
	} else {
		c.promotedStep = ctx.renderStep
	}
	return off, true
}

func (c *sourceBlockCache) canAppend(ctx BlockCtx, start uint64, frames, capFrames int, curDetachEpoch uint64) bool {
	if ctx.eng == nil || !c.valid || c.start+uint64(c.frames) != start || c.frames+frames > capFrames || c.detachEpoch != curDetachEpoch {
		return false
	}
	return c.eng == ctx.eng &&
		c.sess == ctx.sessEpoch &&
		c.step == ctx.renderStep &&
		c.fromFallback == ctx.streamFallback
}

func (c *sourceBlockCache) store(ctx BlockCtx, start uint64, frames int, curDetachEpoch, inWriteSeq uint64) {
	c.eng = ctx.eng
	c.sess = ctx.sessEpoch
	c.step = ctx.renderStep
	c.promotedStep = 0
	c.detachEpoch = curDetachEpoch
	c.inWriteSeq = inWriteSeq
	c.start = start
	c.frames = frames
	c.fromFallback = ctx.eng != nil && ctx.streamFallback
	c.valid = true
}

func (c *sourceBlockCache) appendSubChunk(n int, inWriteSeq uint64) {
	c.frames += n
	c.inWriteSeq = inWriteSeq
}

// InstrumentSource adapts an inst.Instrument (via AtomicSlot) + optional
// *seq.Sequencer into a reusable engine SourceNode.
type InstrumentSource struct {
	target               ntaudio.TargetID
	slot                 *inst.AtomicSlot
	seqPtr               atomic.Pointer[seq.Sequencer]
	defaultProg          atomic.Uint32
	detachEpoch          atomic.Uint64
	detachWriteSeq       atomic.Uint64
	detachEng            atomic.Pointer[Engine]
	detachSess           atomic.Uint64
	detachStep           atomic.Uint64
	hasDetachMark        atomic.Bool
	pendingReattachReset atomic.Bool
	seqLookahead         *ring.SPSC[ntaudio.Event]
	seqEvents            *ring.SPSC[ntaudio.Event]
	liveQueue            *ring.EventMerger
	inRing               *ring.SPSC[ntaudio.Event]

	lastInst           inst.Instrument
	lastSeq            *seq.Sequencer
	lastDriver         *SequencerDriver
	lastEngine         *Engine
	lastSessionEpoch   uint64
	lastDriverStep     uint64
	hasDriverStep      bool
	lastRenderEngine   *Engine
	lastRenderSess     uint64
	lastRenderStep     uint64
	hasRenderStep      bool
	lastActiveWriteSeq uint64
	cache              sourceBlockCache
	cacheL             []float32
	cacheR             []float32
}

// NewInstrumentSource constructs a reusable InstrumentSource.
func NewInstrumentSource(target ntaudio.TargetID, instrument inst.Instrument, sequencer *seq.Sequencer) *InstrumentSource {
	lm := ring.NewEventMerger(2048)
	s := &InstrumentSource{
		target:       target,
		slot:         inst.NewAtomicSlot(instrument),
		seqLookahead: ring.New[ntaudio.Event](16384),
		seqEvents:    ring.New[ntaudio.Event](32768),
		liveQueue:    lm,
		inRing:       lm.AddProducer(2048),
		lastInst:     instrument,
		cacheL:       make([]float32, DefaultMaxBlockFrames),
		cacheR:       make([]float32, DefaultMaxBlockFrames),
	}
	if sequencer != nil {
		s.seqPtr.Store(sequencer)
		s.lastSeq = sequencer
	}
	return s
}

// SetMaxBlockFrames preallocates the node's internal stereo block cache to at least
// maxBlockFrames. Must only be called off the render thread when RenderStereo is not active.
func (s *InstrumentSource) SetMaxBlockFrames(maxBlockFrames int) {
	if maxBlockFrames > len(s.cacheL) {
		s.cacheL = make([]float32, maxBlockFrames)
		s.cacheR = make([]float32, maxBlockFrames)
		s.cache.reset()
	}
}

func (s *InstrumentSource) TargetID() ntaudio.TargetID { return s.target }
func (s *InstrumentSource) Slot() *inst.AtomicSlot     { return s.slot }
func (s *InstrumentSource) Sequencer() *seq.Sequencer  { return s.seqPtr.Load() }
func (s *InstrumentSource) SetSequencer(sq *seq.Sequencer) {
	s.seqPtr.Store(sq)
}

// SetDefaultProgram configures the channel-0 GM program restored automatically
// after a sequencer replacement/detach SystemReset or session reset.
func (s *InstrumentSource) SetDefaultProgram(prog uint8, enabled bool) {
	if enabled {
		s.defaultProg.Store(0x100 | uint32(prog&0x7F))
	} else {
		s.defaultProg.Store(0)
	}
}

func (s *InstrumentSource) HandleEvent(ev ntaudio.Event) {
	s.inRing.TryPush(ev)
}

func (s *InstrumentSource) graphDetachTarget() any {
	if s == nil {
		return nil
	}
	return s
}

func (s *InstrumentSource) recordGraphAttach(eng *Engine) {
	if s == nil {
		return
	}
	s.detachEpoch.Add(1)
	if s.hasDetachMark.Swap(false) {
		dEng := s.detachEng.Swap(nil)
		dSess := s.detachSess.Load()
		dStep := s.detachStep.Load()
		if eng != nil && dEng == eng && dSess == eng.sessionEpoch.Load() && dStep == eng.renderStep.Load() {
			if !s.pendingReattachReset.Load() {
				s.detachWriteSeq.Store(0)
			}
		} else {
			s.pendingReattachReset.Store(true)
		}
	}
}

func (s *InstrumentSource) recordGraphDetach(eng *Engine) {
	if s == nil {
		return
	}
	s.detachEpoch.Add(1)
	s.detachWriteSeq.Store(s.inRing.WriteCount())
	if eng != nil {
		s.detachEng.Store(eng)
		s.detachSess.Store(eng.sessionEpoch.Load())
		s.detachStep.Store(eng.renderStep.Load())
		s.hasDetachMark.Store(true)
	}
}

func (s *InstrumentSource) ResetSession() {
	s.ResetSessionAt(0)
}

func (s *InstrumentSource) ResetSessionAt(sessionEndFrame uint64) {
	if s == nil {
		return
	}
	s.seqLookahead.Reset()
	s.seqEvents.Reset()
	s.liveQueue.Reset()
	s.detachWriteSeq.Store(0)
	s.hasDetachMark.Store(false)
	s.detachEng.Store(nil)
	s.detachSess.Store(0)
	s.detachStep.Store(0)
	s.pendingReattachReset.Store(false)
	s.cache.reset()
	s.lastDriver = nil
	s.lastEngine = nil
	s.lastSessionEpoch = 0
	s.lastDriverStep = 0
	s.hasDriverStep = false
	s.lastRenderEngine = nil
	s.lastRenderSess = 0
	s.lastRenderStep = 0
	s.hasRenderStep = false
	s.lastActiveWriteSeq = 0
	ins := s.slot.Load()
	s.lastInst = ins
	if ins != nil {
		ins.Reset()
		if dp := s.defaultProg.Load(); (dp & 0x100) != 0 {
			ins.Handle(ntaudio.ProgramEvent(0, s.target, 0, uint8(dp&0x7F)))
		}
	}
	sq := s.seqPtr.Load()
	s.lastSeq = sq
	if sq != nil {
		sq.ResetSessionAt(sessionEndFrame)
	}
}

func (s *InstrumentSource) RenderStereo(ctx BlockCtx, left, right []float32) {
	total := min(ctx.Frames, min(len(left), len(right)))
	if total <= 0 {
		return
	}
	if !ctx.streamFallback && s.hasDetachMark.Load() {
		dEng := s.detachEng.Load()
		if dEng != nil && dEng.inMasterRender.Load() > 0 &&
			dEng.sessionEpoch.Load() == s.detachSess.Load() &&
			dEng.renderStep.Load() == s.detachStep.Load()+1 {
			s.hasDetachMark.Store(false)
			s.detachEng.Store(nil)
			if !s.pendingReattachReset.Load() {
				s.detachWriteSeq.Store(0)
			}
		}
	}
	inEngineStep := ctx.eng != nil && !ctx.streamFallback
	curDetachEpoch := s.detachEpoch.Load()
	pendingReset := s.pendingReattachReset.Load()
	_, hasPendingSeq := s.seqEvents.Peek()
	allowPromote := !pendingReset && (!inEngineStep ||
		((!s.hasRenderStep || isSameOrNextStep(s.lastRenderEngine, s.lastRenderSess, s.lastRenderStep, ctx.eng, ctx.sessEpoch, ctx.renderStep)) &&
			s.detachWriteSeq.Load() == 0 &&
			!hasPendingSeq))
	allowNilReuse := !pendingReset &&
		s.slot.Load() == s.lastInst &&
		s.seqPtr.Load() == s.lastSeq &&
		s.inRing.WriteCount() == s.cache.inWriteSeq &&
		!hasPendingSeq
	if off, hit := s.cache.lookup(ctx, total, curDetachEpoch, allowPromote, allowNilReuse); hit {
		if inEngineStep {
			s.lastRenderEngine = ctx.eng
			s.lastRenderSess = ctx.sessEpoch
			s.lastRenderStep = ctx.renderStep
			s.hasRenderStep = true
			s.lastActiveWriteSeq = s.inRing.WriteCount()
		}
		copy(left[:total], s.cacheL[off:off+total])
		copy(right[:total], s.cacheR[off:off+total])
		return
	}
	wasDriven := false
	if inEngineStep {
		wasDriven = s.hasDriverStep &&
			s.lastEngine == ctx.eng &&
			s.lastSessionEpoch == ctx.sessEpoch &&
			s.lastDriverStep == ctx.renderStep
	} else if !ctx.streamFallback && s.hasDriverStep && s.lastEngine != nil {
		wasDriven = s.lastEngine.sessionEpoch.Load() == s.lastSessionEpoch &&
			s.lastEngine.renderStep.Load() == s.lastDriverStep &&
			s.lastEngine.inMasterRender.Load() > 0
	}
	curInst := s.slot.Load()
	if curInst != s.lastInst {
		if s.lastInst != nil && curInst != nil {
			if xfer, ok := s.lastInst.(inst.ChannelStateTransfer); ok {
				xfer.TransferChannelStateTo(curInst)
			}
		}
		s.lastInst = curInst
	}
	var sq *seq.Sequencer
	if !wasDriven {
		reattachReset := !ctx.streamFallback && s.pendingReattachReset.Swap(false)
		hadStepGap := reattachReset || (inEngineStep && s.hasRenderStep &&
			!isSameOrNextStep(s.lastRenderEngine, s.lastRenderSess, s.lastRenderStep, ctx.eng, ctx.sessEpoch, ctx.renderStep))
		var cutoff uint64
		if inEngineStep || reattachReset {
			cutoff = s.detachWriteSeq.Swap(0)
			if hadStepGap && s.lastActiveWriteSeq > cutoff {
				cutoff = s.lastActiveWriteSeq
			}
		}
		if hadStepGap && cutoff > 0 {
			s.liveQueue.DropNoteOnsBeforeUpToSeq(ctx.Start, cutoff)
		}
		hadDriver := !ctx.streamFallback && s.lastDriver != nil
		if hadDriver {
			s.seqLookahead.Reset()
			s.seqEvents.Reset()
			_ = s.seqEvents.TryPush(ntaudio.AllSoundOffEvent(ctx.Start, s.target, 0, true))
			_ = s.seqEvents.TryPush(ntaudio.SystemResetEvent(ctx.Start, s.target))
			_ = s.seqEvents.TryPush(ntaudio.AllNotesOffEvent(ctx.Start, s.target, 0, true))
			if dp := s.defaultProg.Load(); (dp & 0x100) != 0 {
				_ = s.seqEvents.TryPush(ntaudio.ProgramEvent(ctx.Start, s.target, 0, uint8(dp&0x7F)))
			}
			s.liveQueue.RebaseBefore(ctx.Start)
			s.lastDriver = nil
			s.lastEngine = nil
			s.lastSessionEpoch = 0
			s.lastDriverStep = 0
			s.hasDriverStep = false
		}
		sq = s.seqPtr.Load()
		if sq != s.lastSeq {
			s.seqLookahead.Reset()
			if s.lastSeq != nil {
				s.seqEvents.Reset()
				if hadStepGap || hadDriver {
					for ch := uint8(0); ch < 16; ch++ {
						_ = s.seqEvents.TryPush(ntaudio.CCEvent(ctx.Start, s.target, ch, ntaudio.CCSustainPedal, 0))
						_ = s.seqEvents.TryPush(ntaudio.CCEvent(ctx.Start, s.target, ch, ntaudio.CCSostenuto, 0))
					}
					_ = s.seqEvents.TryPush(ntaudio.AllSoundOffEvent(ctx.Start, s.target, 0, true))
				}
				_ = s.seqEvents.TryPush(ntaudio.SystemResetEvent(ctx.Start, s.target))
				_ = s.seqEvents.TryPush(ntaudio.AllNotesOffEvent(ctx.Start, s.target, 0, true))
				if dp := s.defaultProg.Load(); (dp & 0x100) != 0 {
					_ = s.seqEvents.TryPush(ntaudio.ProgramEvent(ctx.Start, s.target, 0, uint8(dp&0x7F)))
				}
				s.liveQueue.RebaseBefore(ctx.Start)
			} else if hadStepGap && !hadDriver {
				s.seqEvents.Reset()
				for ch := uint8(0); ch < 16; ch++ {
					_ = s.seqEvents.TryPush(ntaudio.CCEvent(ctx.Start, s.target, ch, ntaudio.CCSustainPedal, 0))
					_ = s.seqEvents.TryPush(ntaudio.CCEvent(ctx.Start, s.target, ch, ntaudio.CCSostenuto, 0))
				}
				_ = s.seqEvents.TryPush(ntaudio.AllSoundOffEvent(ctx.Start, s.target, 0, true))
				_ = s.seqEvents.TryPush(ntaudio.AllNotesOffEvent(ctx.Start, s.target, 0, true))
				s.liveQueue.RebaseBefore(ctx.Start)
			}
			s.lastSeq = sq
		} else if hadStepGap && !hadDriver {
			drainRingBefore(s.seqLookahead, ctx.Start)
			s.seqEvents.Reset()
			for ch := uint8(0); ch < 16; ch++ {
				_ = s.seqEvents.TryPush(ntaudio.CCEvent(ctx.Start, s.target, ch, ntaudio.CCSustainPedal, 0))
				_ = s.seqEvents.TryPush(ntaudio.CCEvent(ctx.Start, s.target, ch, ntaudio.CCSostenuto, 0))
			}
			_ = s.seqEvents.TryPush(ntaudio.AllSoundOffEvent(ctx.Start, s.target, 0, true))
			_ = s.seqEvents.TryPush(ntaudio.AllNotesOffEvent(ctx.Start, s.target, 0, true))
			if sq != nil {
				sq.EmitChaseAtFrame(ctx.Start, s.target, s.seqEvents)
			}
			s.liveQueue.RebaseBefore(ctx.Start)
		}
	}
	if inEngineStep {
		s.lastRenderEngine = ctx.eng
		s.lastRenderSess = ctx.sessEpoch
		s.lastRenderStep = ctx.renderStep
		s.hasRenderStep = true
	} else if !ctx.streamFallback && !wasDriven {
		s.lastRenderEngine = nil
		s.lastRenderSess = 0
		s.lastRenderStep = 0
		s.hasRenderStep = false
	}
	for off := 0; off < total; {
		n := min(total-off, len(s.cacheL))
		subStart := ctx.Start + uint64(off)
		end := subStart + uint64(n)
		if !wasDriven && sq != nil {
			for s.seqEvents.AvailableWrite() > 0 {
				sq.AdvanceToRing(subStart, end, s.seqLookahead)
				progressed := false
				for s.seqEvents.AvailableWrite() > 0 {
					ev, ok := s.seqLookahead.Peek()
					if !ok || ev.Frame >= end {
						break
					}
					s.seqLookahead.ConsumeOne()
					progressed = true
					_ = s.seqEvents.TryPush(ev)
				}
				if _, ok := s.seqLookahead.Peek(); ok || !progressed {
					break
				}
			}
		}
		cacheOff := 0
		appending := total <= len(s.cacheL) && s.cache.canAppend(ctx, subStart, n, len(s.cacheL), curDetachEpoch)
		if appending {
			cacheOff = s.cache.frames
		}
		cL := s.cacheL[cacheOff : cacheOff+n]
		cR := s.cacheR[cacheOff : cacheOff+n]
		clear(cL)
		clear(cR)
		inst.RenderBlockFromRingAndMerger(curInst, subStart, s.seqEvents, s.liveQueue, cL, cR)
		copy(left[off:off+n], cL)
		copy(right[off:off+n], cR)
		if total <= len(s.cacheL) {
			inSeq := s.inRing.WriteCount()
			if appending {
				s.cache.appendSubChunk(n, inSeq)
			} else {
				s.cache.store(ctx, subStart, n, curDetachEpoch, inSeq)
			}
		} else {
			s.cache.reset()
		}
		off += n
	}
	if !ctx.streamFallback {
		s.lastActiveWriteSeq = s.inRing.WriteCount()
	}
}

// PCMSourceNode adapts a *pcm.Source into an engine SourceNode.
type PCMSourceNode struct {
	target      ntaudio.TargetID
	src         *pcm.Source
	detachEpoch atomic.Uint64

	lastRenderEngine *Engine
	lastRenderSess   uint64
	lastRenderStep   uint64
	hasRenderStep    bool
	cache            sourceBlockCache
	cacheL           []float32
	cacheR           []float32
}

// NewPCMSourceNode wraps src as an engine SourceNode.
func NewPCMSourceNode(target ntaudio.TargetID, src *pcm.Source) *PCMSourceNode {
	return &PCMSourceNode{
		target: target,
		src:    src,
		cacheL: make([]float32, DefaultMaxBlockFrames),
		cacheR: make([]float32, DefaultMaxBlockFrames),
	}
}

// SetMaxBlockFrames preallocates the node's internal stereo block cache to at least
// maxBlockFrames. Must only be called off the render thread when RenderStereo is not active.
func (p *PCMSourceNode) SetMaxBlockFrames(maxBlockFrames int) {
	if maxBlockFrames > len(p.cacheL) {
		p.cacheL = make([]float32, maxBlockFrames)
		p.cacheR = make([]float32, maxBlockFrames)
		p.cache.reset()
	}
}

func (p *PCMSourceNode) TargetID() ntaudio.TargetID { return p.target }
func (p *PCMSourceNode) Source() *pcm.Source        { return p.src }

func (p *PCMSourceNode) graphDetachTarget() any {
	if p == nil {
		return nil
	}
	return p
}

func (p *PCMSourceNode) recordGraphAttach(_ *Engine) {
	if p == nil {
		return
	}
	p.detachEpoch.Add(1)
}

func (p *PCMSourceNode) recordGraphDetach(_ *Engine) {
	if p == nil {
		return
	}
	p.detachEpoch.Add(1)
}

func (p *PCMSourceNode) HandleEvent(ev ntaudio.Event) {
	if p == nil || p.src == nil || ev.Kind != ntaudio.EventParam {
		return
	}
	if ev.Aux == ntaudio.ParamGain {
		// PCM source caps gain at unity internally per Trust Boundaries.
		p.src.SetGain(ev.Value)
	} else if ev.Aux == ntaudio.ParamMute {
		p.src.SetMuted(ev.Value >= 0.5)
	}
}

func (p *PCMSourceNode) ResetSession() {
	if p == nil {
		return
	}
	p.lastRenderEngine = nil
	p.lastRenderSess = 0
	p.lastRenderStep = 0
	p.hasRenderStep = false
	p.cache.reset()
}

func (p *PCMSourceNode) RenderStereo(ctx BlockCtx, left, right []float32) {
	total := min(ctx.Frames, min(len(left), len(right)))
	if total <= 0 || p.src == nil {
		clear(left[:max(0, total)])
		clear(right[:max(0, total)])
		return
	}
	inEngineStep := ctx.eng != nil && !ctx.streamFallback
	curDetachEpoch := p.detachEpoch.Load()
	allowPromote := !inEngineStep ||
		!p.hasRenderStep ||
		isSameOrNextStep(p.lastRenderEngine, p.lastRenderSess, p.lastRenderStep, ctx.eng, ctx.sessEpoch, ctx.renderStep)
	if off, hit := p.cache.lookup(ctx, total, curDetachEpoch, allowPromote, true); hit {
		if inEngineStep {
			p.lastRenderEngine = ctx.eng
			p.lastRenderSess = ctx.sessEpoch
			p.lastRenderStep = ctx.renderStep
			p.hasRenderStep = true
		}
		copy(left[:total], p.cacheL[off:off+total])
		copy(right[:total], p.cacheR[off:off+total])
		return
	}
	if inEngineStep {
		p.lastRenderEngine = ctx.eng
		p.lastRenderSess = ctx.sessEpoch
		p.lastRenderStep = ctx.renderStep
		p.hasRenderStep = true
	}
	for off := 0; off < total; {
		n := min(total-off, len(p.cacheL))
		subStart := ctx.Start + uint64(off)
		cacheOff := 0
		appending := total <= len(p.cacheL) && p.cache.canAppend(ctx, subStart, n, len(p.cacheL), curDetachEpoch)
		if appending {
			cacheOff = p.cache.frames
		}
		cL := p.cacheL[cacheOff : cacheOff+n]
		cR := p.cacheR[cacheOff : cacheOff+n]
		p.src.Render(subStart, cL, cR)
		copy(left[off:off+n], cL)
		copy(right[off:off+n], cR)
		if total <= len(p.cacheL) {
			if appending {
				p.cache.appendSubChunk(n, 0)
			} else {
				p.cache.store(ctx, subStart, n, curDetachEpoch, 0)
			}
		} else {
			p.cache.reset()
		}
		off += n
	}
}
