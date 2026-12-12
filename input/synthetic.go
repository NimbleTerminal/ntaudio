// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package input

import (
	"context"
	"math"
	"sync"
	"sync/atomic"
	"time"
)

// SynthSignal selects the waveform produced by OpenSynthetic.
type SynthSignal uint8

const (
	// SynthVoiceFormant synthesizes an expressive vowel-formant harmonic voice
	// with natural syllable envelopes, subtle vibrato, and short breath pauses.
	// Designed as a zero-permission default source for interactive demos, CI, and
	// simulator environments.
	SynthVoiceFormant SynthSignal = iota

	// SynthSine440 synthesizes a continuous 440 Hz reference sine wave at -12 dBFS (0.25).
	SynthSine440
)

type syntheticStream struct {
	cfg      Config
	sig      SynthSignal
	capFrame uint64

	mu            sync.Mutex
	state         atomic.Uint32
	anchorTime    time.Time
	emittedInSpan uint64
	totalFrames   atomic.Uint64
	droppedFrames atomic.Uint64
	phaseFrame    uint64

	peakLBits atomic.Uint32
	peakRBits atomic.Uint32
	rmsLBits  atomic.Uint32
	rmsRBits  atomic.Uint32
}

// OpenSynthetic opens a wall-clock-paced synthetic capture Stream that requires
// no hardware microphone and never triggers OS or browser permission prompts.
func OpenSynthetic(cfg Config, sig SynthSignal) (Stream, error) {
	cfg = cfg.WithDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	capF := uint64((int64(cfg.RingDuration) * int64(cfg.SampleRate)) / int64(time.Second))
	if capF < uint64(cfg.PeriodFrames)*2 {
		capF = uint64(cfg.PeriodFrames) * 2
	}
	s := &syntheticStream{
		cfg:        cfg,
		sig:        sig,
		capFrame:   capF,
		anchorTime: time.Now(),
	}
	s.state.Store(uint32(StateLive))
	return s, nil
}

func (s *syntheticStream) Config() Config  { return s.cfg }
func (s *syntheticStream) SampleRate() int { return s.cfg.SampleRate }
func (s *syntheticStream) Channels() int   { return s.cfg.Channels }

func (s *syntheticStream) DeviceName() string {
	switch s.sig {
	case SynthSine440:
		return "Synthetic 440 Hz Reference"
	default:
		return "Synthetic Voice Formant"
	}
}

func (s *syntheticStream) State() State {
	return State(s.state.Load())
}

func (s *syntheticStream) Levels() LevelSnapshot {
	return LevelSnapshot{
		PeakL:          math.Float32frombits(s.peakLBits.Load()),
		PeakR:          math.Float32frombits(s.peakRBits.Load()),
		RMSL:           math.Float32frombits(s.rmsLBits.Load()),
		RMSR:           math.Float32frombits(s.rmsRBits.Load()),
		CapturedFrames: s.totalFrames.Load(),
		DroppedFrames:  s.droppedFrames.Load(),
	}
}

func (s *syntheticStream) Pause() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := State(s.state.Load())
	if st == StateClosed {
		return ErrStreamClosed
	}
	if st == StatePaused {
		return nil
	}
	s.state.Store(uint32(StatePaused))
	s.peakLBits.Store(0)
	s.peakRBits.Store(0)
	s.rmsLBits.Store(0)
	s.rmsRBits.Store(0)
	return nil
}

func (s *syntheticStream) Resume(ctx context.Context) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	st := State(s.state.Load())
	if st == StateClosed {
		return ErrStreamClosed
	}
	if st == StateLive {
		return nil
	}
	s.anchorTime = time.Now()
	s.emittedInSpan = 0
	s.state.Store(uint32(StateLive))
	return nil
}

func (s *syntheticStream) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.Store(uint32(StateClosed))
	s.peakLBits.Store(0)
	s.peakRBits.Store(0)
	s.rmsLBits.Store(0)
	s.rmsRBits.Store(0)
	return nil
}

func (s *syntheticStream) ReadFloat32(dst []float32) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	st := State(s.state.Load())
	if st == StateClosed {
		return 0, ErrStreamClosed
	}
	ch := s.cfg.Channels
	maxDstFrames := len(dst) / ch
	if st != StateLive || maxDstFrames <= 0 {
		return 0, nil
	}

	elapsed := time.Since(s.anchorTime)
	if elapsed <= 0 {
		return 0, nil
	}
	dueTotal := uint64((float64(elapsed) / float64(time.Second)) * float64(s.cfg.SampleRate))
	if dueTotal <= s.emittedInSpan {
		return 0, nil
	}
	avail := dueTotal - s.emittedInSpan
	if avail > s.capFrame {
		drop := avail - s.capFrame
		s.emittedInSpan += drop
		s.phaseFrame += drop
		s.droppedFrames.Add(drop)
		avail = s.capFrame
	}
	take := int(min(avail, uint64(maxDstFrames)))
	if take <= 0 {
		return 0, nil
	}

	sr := float64(s.cfg.SampleRate)
	var pkL, pkR float32
	var sumSqL, sumSqR float64

	for i := 0; i < take; i++ {
		fIdx := s.phaseFrame + uint64(i)
		l, r := s.sampleAt(fIdx, sr)
		if ch == 1 {
			m := clampSample(0.5 * (l + r))
			dst[i] = m
			absM := float32(math.Abs(float64(m)))
			if absM > pkL {
				pkL = absM
			}
			pkR = pkL
			sumSqL += float64(m * m)
			sumSqR = sumSqL
		} else {
			l = clampSample(l)
			r = clampSample(r)
			dst[i*2] = l
			dst[i*2+1] = r
			absL := float32(math.Abs(float64(l)))
			absR := float32(math.Abs(float64(r)))
			if absL > pkL {
				pkL = absL
			}
			if absR > pkR {
				pkR = absR
			}
			sumSqL += float64(l * l)
			sumSqR += float64(r * r)
		}
	}

	s.emittedInSpan += uint64(take)
	s.phaseFrame += uint64(take)
	s.totalFrames.Add(uint64(take))

	rmsL := float32(math.Sqrt(sumSqL / float64(take)))
	rmsR := float32(math.Sqrt(sumSqR / float64(take)))
	s.peakLBits.Store(math.Float32bits(pkL))
	s.peakRBits.Store(math.Float32bits(pkR))
	s.rmsLBits.Store(math.Float32bits(rmsL))
	s.rmsRBits.Store(math.Float32bits(rmsR))
	return take, nil
}

func (s *syntheticStream) sampleAt(frame uint64, sr float64) (float32, float32) {
	t := float64(frame) / sr
	if s.sig == SynthSine440 {
		v := float32(0.25 * math.Sin(2.0*math.Pi*440.0*t))
		return v, v
	}

	// Warm mellow vowel-formant hum cycling every 2.4 seconds with smooth
	// raised-cosine syllable envelopes and a brief breath pause.
	phrasePos := math.Mod(t, 2.4)
	if phrasePos >= 2.05 {
		return 0, 0
	}
	sylPhase := math.Mod(phrasePos, 0.5125) / 0.5125
	env := math.Sin(math.Pi * sylPhase)

	// Instantaneous fundamental f0(t) glides gently around 138 Hz (C#3) with 5.2 Hz vibrato.
	// CRITICAL: phase must be the exact analytic time integral 2π ∫ f0(τ) dτ (never 2π * f0(t) * t,
	// whose derivative 2π * (f0(t) + t * f0'(t)) grows unboundedly with t into an FM siren screech).
	const (
		baseHz  = 138.0
		glideHz = 11.0
		glideRt = 0.42
		vibHz   = 1.6
		vibRt   = 5.2
	)
	glideArg := 2.0 * math.Pi * math.Mod(glideRt*t, 1.0)
	vibArg := 2.0 * math.Pi * math.Mod(vibRt*t, 1.0)
	f0 := baseHz + glideHz*math.Sin(glideArg) + vibHz*math.Sin(vibArg)
	phi0 := 2.0*math.Pi*math.Mod(baseHz*t, 1.0) -
		(glideHz/glideRt)*(math.Cos(glideArg)-1.0) -
		(vibHz/vibRt)*(math.Cos(vibArg)-1.0)

	// Warm /o/ <-> /a/ vowel formants with natural -12 dB/oct glottal spectral tilt:
	f1 := 480.0 + 140.0*math.Sin(2.0*math.Pi*math.Mod(0.55*t, 1.0))
	f2 := 980.0 + 240.0*math.Cos(2.0*math.Pi*math.Mod(0.40*t, 1.0))

	var acc float64
	for h := 1; h <= 8; h++ {
		fh := f0 * float64(h)
		if fh >= sr*0.45 {
			break
		}
		d1 := (fh - f1) / 130.0
		d2 := (fh - f2) / 190.0
		tilt := 1.0 / (float64(h) * math.Sqrt(float64(h)))
		w := tilt * (0.25 + 0.85*math.Exp(-0.5*d1*d1) + 0.40*math.Exp(-0.5*d2*d2))
		acc += w * math.Sin(float64(h)*phi0+float64(h)*0.31)
	}
	v := float32(0.18 * env * acc)
	// Subtle stereo decorrelation when stereo is requested:
	pan := float32(0.04 * math.Sin(2.0*math.Pi*math.Mod(0.8*t, 1.0)))
	return v * (1.0 - pan), v * (1.0 + pan)
}
