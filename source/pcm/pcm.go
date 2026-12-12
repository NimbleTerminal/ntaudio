// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package pcm

import (
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"nimbleterminal.dev/ntaudio"
)

const (
	ptsRingSize   = 256
	ptsRingMask   = ptsRingSize - 1
	mediaRingSize = 128
	mediaRingMask = mediaRingSize - 1
)

// Config configures a PCM ring Source.
type Config struct {
	SampleRate             int           // feeder sample rate in Hz (required, validated against Limits)
	Channels               int           // feeder channel count 1..Limits.MaxChannels (required)
	EngineRate             int           // output render sample rate in Hz (defaults to ntaudio.SampleRate = 48000)
	JitterBuffer           time.Duration // target prebuffer & fill hold target (defaults to 150 ms)
	BufferCapacity         time.Duration // ring capacity (defaults to 1.5 s)
	DisableDriftCorrection bool          // when false (default), holds fill near JitterBuffer via bounded micro-resampling
	MaxDriftPPM            float64       // maximum micro-resampling adjustment in ppm (defaults to DefaultMaxDriftPPM = 2500)
	Limits                 Limits
}

// ChunkMeta carries per-chunk stream metadata from an external feeder.
type ChunkMeta struct {
	Generation    uint64
	PTS           time.Duration
	Discontinuity bool
	EOF           bool // Optional end-of-stream hint: drains buffered frames immediately without waiting for full JitterBuffer
}

type ptsSlot struct {
	seq       atomic.Uint64
	ringFrame atomic.Uint64
	ptsNs     atomic.Int64
	gen       atomic.Uint64
	flushSeq  atomic.Uint64
}

type audibleMediaSlot struct {
	seq            atomic.Uint64
	engineFrame    atomic.Uint64
	mediaNs        atomic.Int64
	nsPerFrameBits atomic.Uint64
	gen            atomic.Uint64
	flushSeq       atomic.Uint64
	playing        atomic.Bool
}

// Source is a lock-free render-safe PCM stream source fed from outside the
// engine (such as a confined ntmediabox worker or system AVFoundation decoder).
//
// Concurrency:
//   - Feeder / control methods (WriteFloat32, WriteInt16, Flush, SetGain,
//     SetPaused, Close) never block on the audio thread.
//   - Render and RenderMono obey all render-path rules: zero allocations, zero
//     locks, zero syscalls, and zero blocking.
type Source struct {
	srcRate       int
	channels      int
	engineRate    int
	limits        Limits
	downmixL      []float32
	downmixR      []float32
	disableDrift  bool
	maxDriftRatio float64

	ringBuf       []float32 // interleaved stereo at srcRate, physical capacity = physFrames * 2
	capFrames     uint64    // logical post-flush ring capacity in frames
	physFrames    uint64    // physical ring capacity (2 * capFrames) so Flush never overwrites an in-flight Render block
	mask          uint64    // physFrames - 1
	defaultJitter time.Duration
	jitterMinF    atomic.Uint64
	jitterEngineF atomic.Uint64

	// Producer-owned mutex serializing Write* vs Flush/Close on the control/feeder side.
	// NEVER acquired by Render or RenderMono!
	prodMu        sync.Mutex
	hasPrevPTS    bool
	expectedEndNs int64

	// Cross-thread atomics:
	writePos     atomic.Uint64 // written by producer, read by consumer
	readPos      atomic.Uint64 // written ONLY by consumer (Render), read by producer
	flushTarget  atomic.Uint64 // monotonically non-decreasing ring frame floor set on Flush/Discontinuity
	activeGen    atomic.Uint64
	underruns    atomic.Uint64
	flushes      atomic.Uint64
	paused       atomic.Bool
	muted        atomic.Bool
	eof          atomic.Bool
	closed       atomic.Bool
	violated     atomic.Bool
	gainBits     atomic.Uint32 // float32 clamped to [0, 1]
	driftPPMBits atomic.Uint64 // float64 instantaneous drift ratio in ppm

	// PTS mapping from producer -> consumer -> audible clock:
	ptsWriteCount   atomic.Uint64
	ptsRing         [ptsRingSize]ptsSlot
	mediaWriteCount atomic.Uint64
	mediaRing       [mediaRingSize]audibleMediaSlot

	// Render-thread-exclusive state:
	renderGen       uint64
	renderFlushes   uint64
	primed          bool
	primeWaitFrames uint64
	currentGain     float32
	baseStep        float64 // srcRate / engineRate
	fracPos         float64
	histL           [4]float32
	histR           [4]float32
	histPrimed      int
	emaAvail        float64
	driftIntegral   float64
	driftRatio      float64
	hasMedia        bool
	lastMediaNs     int64
	lastMediaGen    uint64
}

// New creates a validated PCM ring Source.
func New(cfg Config) (*Source, error) {
	lim := cfg.Limits.withDefaults()
	if cfg.EngineRate <= 0 {
		cfg.EngineRate = ntaudio.SampleRate
	}
	if cfg.SampleRate < lim.MinSampleRate || cfg.SampleRate > lim.MaxSampleRate {
		return nil, fmt.Errorf("%w: sample rate %d outside [%d, %d]",
			ErrInvalidConfig, cfg.SampleRate, lim.MinSampleRate, lim.MaxSampleRate)
	}
	if cfg.Channels < 1 || cfg.Channels > lim.MaxChannels {
		return nil, fmt.Errorf("%w: channels %d outside [1, %d]",
			ErrInvalidConfig, cfg.Channels, lim.MaxChannels)
	}
	if cfg.JitterBuffer <= 0 {
		cfg.JitterBuffer = DefaultJitterBuffer
	}
	if cfg.BufferCapacity <= 0 {
		cfg.BufferCapacity = DefaultBufferCapacity
	}
	if cfg.BufferCapacity < cfg.JitterBuffer*2 {
		cfg.BufferCapacity = cfg.JitterBuffer * 2
	}
	if cfg.BufferCapacity > lim.MaxBuffer {
		return nil, fmt.Errorf("%w: buffer capacity %v exceeds MaxBuffer %v",
			ErrInvalidConfig, cfg.BufferCapacity, lim.MaxBuffer)
	}

	maxDriftPPM := cfg.MaxDriftPPM
	if maxDriftPPM <= 0 {
		maxDriftPPM = DefaultMaxDriftPPM
	}
	if maxDriftPPM > MaxAllowedDriftPPM {
		maxDriftPPM = MaxAllowedDriftPPM
	}

	wantCap := ntaudio.DurationToFrames(cfg.BufferCapacity, cfg.SampleRate)
	if minForChunk := uint64(lim.MaxChunkFrames) * 2; wantCap < minForChunk {
		wantCap = minForChunk
	}
	capPow2 := uint64(256)
	for capPow2 < wantCap {
		capPow2 <<= 1
	}
	physPow2 := capPow2 * 2

	jitterF := ntaudio.DurationToFrames(cfg.JitterBuffer, cfg.SampleRate)
	if jitterF < 64 {
		jitterF = 64
	}
	if jitterF > capPow2/2 {
		jitterF = capPow2 / 2
	}
	jitterEngF := ntaudio.DurationToFrames(cfg.JitterBuffer, cfg.EngineRate)
	if jitterEngF < 64 {
		jitterEngF = 64
	}

	var downmixL, downmixR []float32
	if cfg.Channels > 2 {
		downmixL, downmixR = surroundDownmixWeights(cfg.Channels)
	}

	s := &Source{
		srcRate:       cfg.SampleRate,
		channels:      cfg.Channels,
		engineRate:    cfg.EngineRate,
		limits:        lim,
		downmixL:      downmixL,
		downmixR:      downmixR,
		disableDrift:  cfg.DisableDriftCorrection,
		maxDriftRatio: maxDriftPPM * 1e-6,
		ringBuf:       make([]float32, physPow2*2),
		capFrames:     capPow2,
		physFrames:    physPow2,
		mask:          physPow2 - 1,
		defaultJitter: cfg.JitterBuffer,
		currentGain:   1.0,
		baseStep:      float64(cfg.SampleRate) / float64(cfg.EngineRate),
	}
	s.jitterMinF.Store(jitterF)
	s.jitterEngineF.Store(jitterEngF)
	s.gainBits.Store(math.Float32bits(1.0))
	return s, nil
}

// surroundDownmixWeights returns stereo downmix coefficients (wL, wR) following
// ITU-R BS.775 / W3C Web Audio API surround channel layouts:
//
//   - 3ch (3.0): FL, FR, FC
//   - 4ch (Quad): FL, FR, BL, BR
//   - 5ch (5.0): FL, FR, FC, BL, BR
//   - 6ch (5.1): FL, FR, FC, LFE, BL, BR (FC mixed equally at -3 dB; LFE excluded)
//   - 7ch (6.1): FL, FR, FC, LFE, BC, SL, SR
//   - 8ch (7.1): FL, FR, FC, LFE, BL, BR, SL, SR
func surroundDownmixWeights(channels int) ([]float32, []float32) {
	c707 := float32(math.Sqrt2 * 0.5)
	wL := make([]float32, channels)
	wR := make([]float32, channels)
	switch channels {
	case 3:
		wL[0], wR[1] = 1, 1
		wL[2], wR[2] = c707, c707
	case 4:
		wL[0], wR[1] = 1, 1
		wL[2], wR[3] = c707, c707
	case 5:
		wL[0], wR[1] = 1, 1
		wL[2], wR[2] = c707, c707
		wL[3], wR[4] = c707, c707
	case 6:
		wL[0], wR[1] = 1, 1
		wL[2], wR[2] = c707, c707
		// ch 3 is LFE (0.0 per ITU-R BS.775 / Web Audio stereo downmix)
		wL[4], wR[5] = c707, c707
	case 7:
		wL[0], wR[1] = 1, 1
		wL[2], wR[2] = c707, c707
		// ch 3 is LFE (0.0)
		wL[4], wR[4] = 0.5, 0.5 // Back Center
		wL[5], wR[6] = c707, c707
	default: // >= 8 (7.1 base + symmetric fallback for auxiliary channels)
		wL[0], wR[1] = 1, 1
		wL[2], wR[2] = c707, c707
		// ch 3 is LFE (0.0)
		wL[4], wR[5] = c707, c707
		wL[6], wR[7] = c707, c707
		for c := 8; c < channels; c++ {
			if c == channels-1 && (channels&1) != 0 {
				wL[c], wR[c] = 0.5, 0.5
			} else if (c & 1) == 0 {
				wL[c] = 0.5
			} else {
				wR[c] = 0.5
			}
		}
	}
	return wL, wR
}

// SampleRate returns the feeder sample rate in Hz.
func (s *Source) SampleRate() int { return s.srcRate }

// Channels returns the feeder channel count.
func (s *Source) Channels() int { return s.channels }

// EngineRate returns the target engine sample rate in Hz.
func (s *Source) EngineRate() int { return s.engineRate }

// CapacityFrames returns the stereo ring capacity in source-rate frames.
func (s *Source) CapacityFrames() uint64 { return s.capFrames }

// TargetFillFrames returns the target jitter-buffer fill level in source-rate frames.
func (s *Source) TargetFillFrames() uint64 { return s.jitterMinF.Load() }

// DefaultJitterDuration returns the initial JitterBuffer configured at Source creation.
func (s *Source) DefaultJitterDuration() time.Duration { return s.defaultJitter }

// ValidateJitterBuffer checks whether d is a valid jitter-buffer duration for s
// without mutating s's active jitter target.
func (s *Source) ValidateJitterBuffer(d time.Duration) error {
	if d <= 0 {
		return fmt.Errorf("%w: jitter buffer %v must be > 0", ErrInvalidConfig, d)
	}
	jf := ntaudio.DurationToFrames(d, s.srcRate)
	if jf < 64 {
		jf = 64
	}
	if jf > s.capFrames/2 {
		return fmt.Errorf("%w: jitter buffer %v (%d frames) exceeds half of ring capacity (%d frames)",
			ErrInvalidConfig, d, jf, s.capFrames/2)
	}
	return nil
}

// SetJitterBuffer updates the target jitter-buffer prefill and drift-hold target
// lock-free. Returns ErrInvalidConfig if d <= 0 or exceeds half of CapacityFrames().
func (s *Source) SetJitterBuffer(d time.Duration) error {
	if err := s.ValidateJitterBuffer(d); err != nil {
		return err
	}
	jf := ntaudio.DurationToFrames(d, s.srcRate)
	if jf < 64 {
		jf = 64
	}
	jef := ntaudio.DurationToFrames(d, s.engineRate)
	if jef < 64 {
		jef = 64
	}
	s.jitterMinF.Store(jf)
	s.jitterEngineF.Store(jef)
	return nil
}

// DriftPPM returns the active micro-resampling drift ratio adjustment in parts per million.
func (s *Source) DriftPPM() float64 {
	return math.Float64frombits(s.driftPPMBits.Load())
}

// BufferedFrames returns the approximate unread source-rate frames currently buffered.
func (s *Source) BufferedFrames() uint64 {
	w := s.writePos.Load()
	r := s.readPos.Load()
	ft := s.flushTarget.Load()
	if r < ft {
		r = ft
	}
	if w <= r {
		return 0
	}
	return w - r
}

// ActiveGeneration returns the active seek generation counter.
func (s *Source) ActiveGeneration() uint64 { return s.activeGen.Load() }

// Underruns returns the cumulative count of jitter-buffer underruns on Render.
func (s *Source) Underruns() uint64 { return s.underruns.Load() }

// Flushes returns the cumulative count of explicit or discontinuity flushes.
func (s *Source) Flushes() uint64 { return s.flushes.Load() }

// Closed reports whether the Source has been closed (explicitly or due to feeder violation).
func (s *Source) Closed() bool { return s.closed.Load() }

// Violated reports whether the Source was closed due to a feeder limit/protocol violation.
func (s *Source) Violated() bool { return s.violated.Load() }

// Close permanently closes the Source and flushes buffered audio.
func (s *Source) Close() error {
	s.prodMu.Lock()
	defer s.prodMu.Unlock()
	s.closed.Store(true)
	s.flushTarget.Store(s.writePos.Load())
	return nil
}

// SetPaused pauses or resumes draining in Render without dropping buffered samples.
func (s *Source) SetPaused(paused bool) {
	s.paused.Store(paused)
}

// Paused reports whether the Source is currently paused.
func (s *Source) Paused() bool {
	return s.paused.Load()
}

// SetMuted silences output smoothly while continuing to drain buffered samples
// and advance AudibleMediaTime (unlike SetPaused, which holds playback and media time).
func (s *Source) SetMuted(muted bool) {
	s.muted.Store(muted)
}

// Muted reports whether the Source is currently muted.
func (s *Source) Muted() bool {
	return s.muted.Load()
}

// SetGain sets the linear gain clamped strictly to [0.0, 1.0] (unity cap per trust rules).
func (s *Source) SetGain(gain float32) {
	if math.IsNaN(float64(gain)) || gain < 0 {
		gain = 0
	} else if gain > 1.0 {
		gain = 1.0
	}
	s.gainBits.Store(math.Float32bits(gain))
}

// Gain returns the target linear gain in [0.0, 1.0].
func (s *Source) Gain() float32 {
	return math.Float32frombits(s.gainBits.Load())
}

// Flush advances the active generation to at least generation and discards all
// buffered samples written prior to this call. Never blocks on Render.
func (s *Source) Flush(generation uint64) {
	s.prodMu.Lock()
	defer s.prodMu.Unlock()
	// Advance flushTarget + flushes BEFORE publishing activeGen so Render can
	// never observe the new generation before the pre-flush writePos floor.
	s.triggerFlushLocked()
	if generation > s.activeGen.Load() {
		s.activeGen.Store(generation)
	}
}

// MarkEOF signals that the current stream segment has reached end-of-stream so
// any buffered tail shorter than JitterBuffer drains immediately without waiting.
func (s *Source) MarkEOF() {
	s.eof.Store(true)
}

func (s *Source) triggerFlushLocked() {
	s.flushTarget.Store(s.writePos.Load())
	s.hasPrevPTS = false
	s.expectedEndNs = 0
	s.eof.Store(false)
	s.flushes.Add(1)
}

func (s *Source) failViolationLocked() error {
	s.violated.Store(true)
	s.closed.Store(true)
	s.flushTarget.Store(s.writePos.Load())
	return ErrViolation
}

// WriteFloat32 validates and enqueues an interleaved float32 chunk with zero
// heap allocations.
//
// Returns:
//   - (true, nil) if accepted (or benignly ignored because meta.Generation < ActiveGeneration).
//   - (false, nil) if the ring does not currently have space for the full chunk (non-blocking backpressure).
//   - (false, ErrSourceClosed) if closed cleanly.
//   - (false, ErrViolation) if chunk violates limits (source permanently closes and silences).
func (s *Source) WriteFloat32(interleaved []float32, meta ChunkMeta) (bool, error) {
	s.prodMu.Lock()
	defer s.prodMu.Unlock()

	if s.closed.Load() {
		if s.violated.Load() {
			return false, ErrViolation
		}
		return false, ErrSourceClosed
	}
	if meta.PTS < 0 {
		return false, s.failViolationLocked()
	}
	if len(interleaved)%s.channels != 0 {
		return false, s.failViolationLocked()
	}
	frames := len(interleaved) / s.channels
	if frames > s.limits.MaxChunkFrames {
		return false, s.failViolationLocked()
	}
	if frames == 0 {
		if meta.EOF && meta.Generation >= s.activeGen.Load() {
			s.eof.Store(true)
		}
		return true, nil
	}

	curGen := s.activeGen.Load()
	if meta.Generation < curGen {
		return true, nil
	}
	ptsNs := int64(meta.PTS)
	const backwardTolNs = int64(5 * time.Millisecond)
	if meta.Generation > curGen {
		s.triggerFlushLocked()
		s.activeGen.Store(meta.Generation)
		curGen = meta.Generation
	} else if meta.Discontinuity || (s.hasPrevPTS && ptsNs+backwardTolNs < s.expectedEndNs) {
		s.triggerFlushLocked()
	}

	w := s.writePos.Load()
	avail := s.availableWriteFrames(w)
	if uint64(frames) > avail {
		return false, nil
	}

	ch := s.channels
	mask := s.mask
	dst := s.ringBuf
	switch ch {
	case 1:
		for i := 0; i < frames; i++ {
			v := clampUnitSample(interleaved[i])
			base := int((w+uint64(i))&mask) * 2
			dst[base] = v
			dst[base+1] = v
		}
	case 2:
		for i := 0; i < frames; i++ {
			l := clampUnitSample(interleaved[i*2])
			ri := clampUnitSample(interleaved[i*2+1])
			base := int((w+uint64(i))&mask) * 2
			dst[base] = l
			dst[base+1] = ri
		}
	default:
		wL := s.downmixL
		wR := s.downmixR
		for i := 0; i < frames; i++ {
			srcBase := i * ch
			var sumL, sumR float32
			for c := 0; c < ch; c++ {
				v := clampUnitSample(interleaved[srcBase+c])
				sumL += v * wL[c]
				sumR += v * wR[c]
			}
			base := int((w+uint64(i))&mask) * 2
			dst[base] = clampUnitSample(sumL)
			dst[base+1] = clampUnitSample(sumR)
		}
	}

	s.publishPTSLocked(w, ptsNs, curGen)
	s.writePos.Store(w + uint64(frames))
	s.eof.Store(meta.EOF)
	chunkDurNs := (int64(frames) * 1_000_000_000) / int64(s.srcRate)
	s.expectedEndNs = ptsNs + chunkDurNs
	s.hasPrevPTS = true
	return true, nil
}

// WriteInt16 validates, converts interleaved signed 16-bit PCM to float32, and
// enqueues it with zero heap allocations.
func (s *Source) WriteInt16(interleaved []int16, meta ChunkMeta) (bool, error) {
	s.prodMu.Lock()
	defer s.prodMu.Unlock()

	if s.closed.Load() {
		if s.violated.Load() {
			return false, ErrViolation
		}
		return false, ErrSourceClosed
	}
	if meta.PTS < 0 {
		return false, s.failViolationLocked()
	}
	if len(interleaved)%s.channels != 0 {
		return false, s.failViolationLocked()
	}
	frames := len(interleaved) / s.channels
	if frames > s.limits.MaxChunkFrames {
		return false, s.failViolationLocked()
	}
	if frames == 0 {
		if meta.EOF && meta.Generation >= s.activeGen.Load() {
			s.eof.Store(true)
		}
		return true, nil
	}

	curGen := s.activeGen.Load()
	if meta.Generation < curGen {
		return true, nil
	}
	ptsNs := int64(meta.PTS)
	const backwardTolNs = int64(5 * time.Millisecond)
	if meta.Generation > curGen {
		s.triggerFlushLocked()
		s.activeGen.Store(meta.Generation)
		curGen = meta.Generation
	} else if meta.Discontinuity || (s.hasPrevPTS && ptsNs+backwardTolNs < s.expectedEndNs) {
		s.triggerFlushLocked()
	}

	w := s.writePos.Load()
	avail := s.availableWriteFrames(w)
	if uint64(frames) > avail {
		return false, nil
	}

	const invInt16 = float32(1.0 / 32768.0)
	ch := s.channels
	mask := s.mask
	dst := s.ringBuf
	switch ch {
	case 1:
		for i := 0; i < frames; i++ {
			v := clampUnitSample(float32(interleaved[i]) * invInt16)
			base := int((w+uint64(i))&mask) * 2
			dst[base] = v
			dst[base+1] = v
		}
	case 2:
		for i := 0; i < frames; i++ {
			l := clampUnitSample(float32(interleaved[i*2]) * invInt16)
			ri := clampUnitSample(float32(interleaved[i*2+1]) * invInt16)
			base := int((w+uint64(i))&mask) * 2
			dst[base] = l
			dst[base+1] = ri
		}
	default:
		wL := s.downmixL
		wR := s.downmixR
		for i := 0; i < frames; i++ {
			srcBase := i * ch
			var sumL, sumR float32
			for c := 0; c < ch; c++ {
				v := float32(interleaved[srcBase+c]) * invInt16
				sumL += v * wL[c]
				sumR += v * wR[c]
			}
			base := int((w+uint64(i))&mask) * 2
			dst[base] = clampUnitSample(sumL)
			dst[base+1] = clampUnitSample(sumR)
		}
	}

	s.publishPTSLocked(w, ptsNs, curGen)
	s.writePos.Store(w + uint64(frames))
	s.eof.Store(meta.EOF)
	chunkDurNs := (int64(frames) * 1_000_000_000) / int64(s.srcRate)
	s.expectedEndNs = ptsNs + chunkDurNs
	s.hasPrevPTS = true
	return true, nil
}

func (s *Source) availableWriteFrames(w uint64) uint64 {
	rawR := s.readPos.Load()
	physUsed := uint64(0)
	if w > rawR {
		physUsed = w - rawR
	}
	physAvail := uint64(0)
	if s.physFrames > physUsed {
		physAvail = s.physFrames - physUsed
	}
	logR := rawR
	if ft := s.flushTarget.Load(); logR < ft {
		logR = ft
	}
	logUsed := uint64(0)
	if w > logR {
		logUsed = w - logR
	}
	logAvail := uint64(0)
	if s.capFrames > logUsed {
		logAvail = s.capFrames - logUsed
	}
	if physAvail < logAvail {
		return physAvail
	}
	return logAvail
}

func (s *Source) publishPTSLocked(ringFrame uint64, ptsNs int64, gen uint64) {
	fl := s.flushes.Load()
	wc := s.ptsWriteCount.Load()
	slot := &s.ptsRing[wc&ptsRingMask]
	ver := (wc + 1) * 2
	slot.seq.Store(ver - 1) // odd -> write in progress
	slot.ringFrame.Store(ringFrame)
	slot.ptsNs.Store(ptsNs)
	slot.gen.Store(gen)
	slot.flushSeq.Store(fl)
	slot.seq.Store(ver) // even -> committed
	s.ptsWriteCount.Store(wc + 1)
}

func (s *Source) lookupMediaNs(exactRingFrame float64, curGen uint64, curFlush uint64) (int64, bool) {
	wc := s.ptsWriteCount.Load()
	if wc == 0 {
		return 0, false
	}
	limit := wc
	if limit > ptsRingSize {
		limit = ptsRingSize
	}

	var earliestRF uint64
	var earliestPTS int64
	hasEarliest := false

	for k := uint64(0); k < limit; k++ {
		idx := (wc - 1 - k) & ptsRingMask
		slot := &s.ptsRing[idx]
		s1 := slot.seq.Load()
		if s1 == 0 || s1&1 != 0 {
			continue
		}
		rf := slot.ringFrame.Load()
		pn := slot.ptsNs.Load()
		gn := slot.gen.Load()
		fl := slot.flushSeq.Load()
		s2 := slot.seq.Load()
		if s1 != s2 || gn != curGen || fl != curFlush {
			continue
		}
		if float64(rf) <= exactRingFrame {
			df := exactRingFrame - float64(rf)
			mediaNs := pn + int64(math.Round(df*1_000_000_000.0/float64(s.srcRate)))
			if mediaNs < 0 {
				mediaNs = 0
			}
			return mediaNs, true
		}
		earliestRF = rf
		earliestPTS = pn
		hasEarliest = true
	}

	if hasEarliest {
		back := float64(earliestRF) - exactRingFrame
		backNs := int64(math.Round(back * 1_000_000_000.0 / float64(s.srcRate)))
		if earliestPTS > backNs {
			return earliestPTS - backNs, true
		}
		return 0, true
	}
	return 0, false
}

func (s *Source) publishAudibleMedia(engineFrame uint64, mediaNs int64, nsPerFrame float64, gen uint64, flushSeq uint64, playing bool) {
	mc := s.mediaWriteCount.Load()
	slot := &s.mediaRing[mc&mediaRingMask]
	ver := (mc + 1) * 2
	slot.seq.Store(ver - 1)
	slot.engineFrame.Store(engineFrame)
	slot.mediaNs.Store(mediaNs)
	slot.nsPerFrameBits.Store(math.Float64bits(nsPerFrame))
	slot.gen.Store(gen)
	slot.flushSeq.Store(flushSeq)
	slot.playing.Store(playing)
	slot.seq.Store(ver)
	s.mediaWriteCount.Store(mc + 1)
}

// AudibleMediaTime returns the media timestamp currently reaching the speakers
// according to clk.AudibleFrame(), accounting for the jitter buffer, render-ahead
// depth, and platform output latency.
func (s *Source) AudibleMediaTime(clk ntaudio.Clock) (time.Duration, bool) {
	pts, _, ok := s.AudibleMediaTimeGen(clk)
	return pts, ok
}

// AudibleMediaTimeGen returns the media timestamp and active command generation
// currently reaching the speakers according to clk.AudibleFrame().
func (s *Source) AudibleMediaTimeGen(clk ntaudio.Clock) (time.Duration, uint64, bool) {
	if clk == nil {
		return 0, 0, false
	}
	return s.MediaTimeAtFrameGen(clk.AudibleFrame())
}

// MediaTimeAtFrame evaluates the media timestamp corresponding to engineFrame.
func (s *Source) MediaTimeAtFrame(engineFrame uint64) (time.Duration, bool) {
	pts, _, ok := s.MediaTimeAtFrameGen(engineFrame)
	return pts, ok
}

// MediaTimeAtFrameGen evaluates the media timestamp and generation corresponding
// to engineFrame. Returns ok=false before priming, after Close, or during a seek
// flush before the post-seek generation reaches engineFrame.
func (s *Source) MediaTimeAtFrameGen(engineFrame uint64) (time.Duration, uint64, bool) {
	if s.closed.Load() {
		return 0, 0, false
	}
	activeGen := s.activeGen.Load()
	curFlushes := s.flushes.Load()
	mc := s.mediaWriteCount.Load()
	if mc == 0 {
		return 0, 0, false
	}
	limit := mc
	if limit > mediaRingSize {
		limit = mediaRingSize
	}

	var oldestEF uint64
	var oldestMN int64
	var oldestNPF float64
	var oldestPl bool
	hasOldestActive := false

	for k := uint64(0); k < limit; k++ {
		idx := (mc - 1 - k) & mediaRingMask
		slot := &s.mediaRing[idx]
		s1 := slot.seq.Load()
		if s1 == 0 || s1&1 != 0 {
			continue
		}
		ef := slot.engineFrame.Load()
		mn := slot.mediaNs.Load()
		npf := math.Float64frombits(slot.nsPerFrameBits.Load())
		gn := slot.gen.Load()
		fl := slot.flushSeq.Load()
		pl := slot.playing.Load()
		s2 := slot.seq.Load()
		if s1 != s2 {
			continue
		}
		if ef <= engineFrame {
			if gn != activeGen || fl != curFlushes {
				return 0, 0, false
			}
			if !pl {
				return time.Duration(mn), gn, true
			}
			if npf <= 0 {
				npf = 1_000_000_000.0 / float64(s.engineRate)
			}
			deltaNs := int64(math.Round(float64(engineFrame-ef) * npf))
			res := mn + deltaNs
			if res < 0 {
				res = 0
			}
			return time.Duration(res), gn, true
		}
		if gn == activeGen && fl == curFlushes {
			oldestEF = ef
			oldestMN = mn
			oldestNPF = npf
			oldestPl = pl
			hasOldestActive = true
		}
	}

	// If engineFrame predates the oldest retained slot only because mediaRing
	// wrapped (>128 blocks = >680ms latency) within the same active generation:
	if hasOldestActive && mc > mediaRingSize {
		if !oldestPl {
			return time.Duration(oldestMN), activeGen, true
		}
		if oldestNPF <= 0 {
			oldestNPF = 1_000_000_000.0 / float64(s.engineRate)
		}
		backNs := int64(math.Round(float64(oldestEF-engineFrame) * oldestNPF))
		if oldestMN > backNs {
			return time.Duration(oldestMN - backNs), activeGen, true
		}
		return 0, activeGen, true
	}

	return 0, 0, false
}

// Render synthesizes/resamples n = min(len(left), len(right)) frames at EngineRate
// for [engineStart, engineStart+n) with zero allocations, zero locks, bounded
// fill-level drift micro-resampling, and smoothed unity-capped gain.
func (s *Source) Render(engineStart uint64, left, right []float32) {
	n := len(left)
	if len(right) < n {
		n = len(right)
	}
	if n == 0 {
		return
	}

	if s.closed.Load() {
		clear(left[:n])
		clear(right[:n])
		s.driftPPMBits.Store(0)
		return
	}

	curGen := s.activeGen.Load()
	fl := s.flushes.Load()
	rd := s.readPos.Load()
	ft := s.flushTarget.Load()
	if rd < ft || s.renderGen != curGen || s.renderFlushes != fl {
		if rd < ft {
			rd = ft
			s.readPos.Store(rd)
		}
		s.renderGen = curGen
		s.renderFlushes = fl
		s.primed = false
		s.primeWaitFrames = 0
		s.fracPos = 0
		s.histPrimed = 0
		s.histL = [4]float32{}
		s.histR = [4]float32{}
		s.emaAvail = 0
		s.driftIntegral = 0
		s.driftRatio = 0
		s.driftPPMBits.Store(0)
		s.hasMedia = false
	}

	if s.paused.Load() {
		clear(left[:n])
		clear(right[:n])
		if s.hasMedia && s.lastMediaGen == curGen {
			s.publishAudibleMedia(engineStart, s.lastMediaNs, 0, curGen, fl, false)
		}
		return
	}

	w := s.writePos.Load()
	ringAvail := uint64(0)
	if w >= rd {
		ringAvail = w - rd
	}
	inHist := 0.0
	if s.histPrimed >= 2 {
		inHist = float64(s.histPrimed-1) - s.fracPos
		if inHist < 0 {
			inHist = 0
		}
	}
	totalAvail := float64(ringAvail) + inHist

	if !s.primed {
		if ringAvail == 0 {
			s.primeWaitFrames = 0
			clear(left[:n])
			clear(right[:n])
			if s.hasMedia && s.lastMediaGen == curGen {
				s.publishAudibleMedia(engineStart, s.lastMediaNs, 0, curGen, fl, false)
			}
			return
		}
		jitterMinF := s.jitterMinF.Load()
		jitterEngineF := s.jitterEngineF.Load()
		if ringAvail < jitterMinF && !s.eof.Load() && s.primeWaitFrames < jitterEngineF {
			s.primeWaitFrames += uint64(n)
			clear(left[:n])
			clear(right[:n])
			if s.hasMedia && s.lastMediaGen == curGen {
				s.publishAudibleMedia(engineStart, s.lastMediaNs, 0, curGen, fl, false)
			}
			return
		}
		s.primed = true
		s.primeWaitFrames = 0
		s.emaAvail = float64(ringAvail)
	}

	// Bounded PI fill-level micro-resampling drift controller:
	driftAdj := 0.0
	if !s.disableDrift {
		blockDt := float64(n) / float64(s.engineRate)
		const (
			emaTauSec = 0.25
			kp        = 0.10   // 1,000 ppm per 10 ms smoothed fill error
			ki        = 0.0025 // critically damped with kp = 0.10 (wn = 0.05 rad/s)
		)
		alpha := blockDt / (emaTauSec + blockDt)
		s.emaAvail += alpha * (totalAvail - s.emaAvail)

		errSec := (s.emaAvail - float64(s.jitterMinF.Load())) / float64(s.srcRate)
		s.driftIntegral += ki * errSec * blockDt
		if s.driftIntegral > s.maxDriftRatio {
			s.driftIntegral = s.maxDriftRatio
		} else if s.driftIntegral < -s.maxDriftRatio {
			s.driftIntegral = -s.maxDriftRatio
		}

		targetAdj := kp*errSec + s.driftIntegral
		if targetAdj > s.maxDriftRatio {
			targetAdj = s.maxDriftRatio
		} else if targetAdj < -s.maxDriftRatio {
			targetAdj = -s.maxDriftRatio
		}
		stepAlpha := blockDt / (0.10 + blockDt)
		s.driftRatio += stepAlpha * (targetAdj - s.driftRatio)
		driftAdj = s.driftRatio
	}
	s.driftPPMBits.Store(math.Float64bits(driftAdj * 1e6))
	step := s.baseStep * (1.0 + driftAdj)

	targetGain := math.Float32frombits(s.gainBits.Load())
	if s.muted.Load() {
		targetGain = 0
	}
	curGain := s.currentGain
	gainStep := (targetGain - curGain) / float32(n)

	mask := s.mask
	buf := s.ringBuf

	// Prime / top-up 4-point Hermite history window [y_{-1}, y_0, y_1, y_2]:
	for s.histPrimed < 4 && rd < w {
		base := int(rd&mask) * 2
		l := buf[base]
		ri := buf[base+1]
		switch s.histPrimed {
		case 0:
			s.histL = [4]float32{l, l, l, l}
			s.histR = [4]float32{ri, ri, ri, ri}
			s.histPrimed = 2
		case 2:
			s.histL[2] = l
			s.histL[3] = l
			s.histR[2] = ri
			s.histR[3] = ri
			s.histPrimed = 3
		case 3:
			s.histL[3] = l
			s.histR[3] = ri
			s.histPrimed = 4
		}
		rd++
	}

	// Publish exact media timestamp anchor for engineStart:
	exactRingStart := float64(rd)
	if s.histPrimed >= 2 {
		exactRingStart = float64(rd) - float64(s.histPrimed-1) + s.fracPos
		if exactRingStart < 0 {
			exactRingStart = 0
		}
	}
	nsPerEngineFrame := ((1.0 + driftAdj) * 1_000_000_000.0) / float64(s.engineRate)
	blockMediaStartNs := int64(0)
	hasBlockMedia := false
	if mediaNs, ok := s.lookupMediaNs(exactRingStart, curGen, fl); ok {
		blockMediaStartNs = mediaNs
		hasBlockMedia = true
		s.publishAudibleMedia(engineStart, mediaNs, nsPerEngineFrame, curGen, fl, true)
	}

	g := curGain
	outIdx := 0
	underran := false

	if s.histPrimed >= 2 {
		for outIdx < n {
			needMore := false
			for s.fracPos >= 1.0 {
				for s.histPrimed < 4 && rd < w {
					base := int(rd&mask) * 2
					l := buf[base]
					ri := buf[base+1]
					if s.histPrimed == 2 {
						s.histL[2] = l
						s.histL[3] = l
						s.histR[2] = ri
						s.histR[3] = ri
						s.histPrimed = 3
					} else {
						s.histL[3] = l
						s.histR[3] = ri
						s.histPrimed = 4
					}
					rd++
				}
				if rd < w {
					base := int(rd&mask) * 2
					s.histL[0] = s.histL[1]
					s.histL[1] = s.histL[2]
					s.histL[2] = s.histL[3]
					s.histL[3] = buf[base]

					s.histR[0] = s.histR[1]
					s.histR[1] = s.histR[2]
					s.histR[2] = s.histR[3]
					s.histR[3] = buf[base+1]
					rd++
					s.fracPos -= 1.0
				} else if s.histPrimed > 2 {
					s.histL[0] = s.histL[1]
					s.histL[1] = s.histL[2]
					s.histL[2] = s.histL[3]

					s.histR[0] = s.histR[1]
					s.histR[1] = s.histR[2]
					s.histR[2] = s.histR[3]
					s.histPrimed--
					s.fracPos -= 1.0
				} else {
					needMore = true
					break
				}
			}
			if needMore {
				break
			}
			g += gainStep
			t := float32(s.fracPos)
			lv := pcmHermite4(s.histL[0], s.histL[1], s.histL[2], s.histL[3], t) * g
			rv := pcmHermite4(s.histR[0], s.histR[1], s.histR[2], s.histR[3], t) * g
			left[outIdx] = softClipUnit(lv)
			right[outIdx] = softClipUnit(rv)
			outIdx++
			s.fracPos += step
		}
	}

	s.readPos.Store(rd)
	if outIdx < n {
		clear(left[outIdx:n])
		clear(right[outIdx:n])
		underran = true
	}

	if hasBlockMedia {
		s.lastMediaNs = blockMediaStartNs + int64(math.Round(float64(outIdx)*nsPerEngineFrame))
		s.lastMediaGen = curGen
		s.hasMedia = true
	}

	s.currentGain = targetGain
	if underran {
		if !s.eof.Load() {
			s.underruns.Add(1)
		}
		s.primed = false
		s.primeWaitFrames = 0
		s.histPrimed = 0
		s.fracPos = 0
	}
}

// RenderMono downmixes Render's stereo output to mono for pre-spatialization
// emitter streams with zero heap allocations.
func (s *Source) RenderMono(engineStart uint64, mono []float32, scratchL, scratchR []float32) {
	n := len(mono)
	if n == 0 {
		return
	}
	if s == nil || len(scratchL) == 0 || len(scratchR) == 0 {
		clear(mono)
		return
	}
	for off := 0; off < n; {
		chunk := len(scratchL)
		if len(scratchR) < chunk {
			chunk = len(scratchR)
		}
		if n-off < chunk {
			chunk = n - off
		}
		s.Render(engineStart+uint64(off), scratchL[:chunk], scratchR[:chunk])
		for i := 0; i < chunk; i++ {
			mono[off+i] = 0.5 * (scratchL[i] + scratchR[i])
		}
		off += chunk
	}
}

func clampUnitSample(v float32) float32 {
	if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
		return 0
	}
	if v > 1.0 {
		return 1.0
	}
	if v < -1.0 {
		return -1.0
	}
	return v
}

func softClipUnit(v float32) float32 {
	if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
		return 0
	}
	if v > 1.0 {
		return 1.0
	}
	if v < -1.0 {
		return -1.0
	}
	return v
}

func pcmHermite4(y0, y1, y2, y3, t float32) float32 {
	c0 := y1
	c1 := 0.5 * (y2 - y0)
	c2 := y0 - 2.5*y1 + 2.0*y2 - 0.5*y3
	c3 := 0.5*(y3-y0) + 1.5*(y1-y2)
	return ((c3*t+c2)*t+c1)*t + c0
}
