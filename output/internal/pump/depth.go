// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package pump

import (
	"math"
	"time"

	"nimbleterminal.dev/ntaudio"
)

const minUnderrunStepDur = (512*time.Second + 24000) / 48000 // ~10.667 ms (512 frames @ 48 kHz)

// AdaptiveDepth manages the target render-ahead depth in device frames:
//   - Stores base bounds and underrun-earned growth in duration/period units
//     and recomputes frame targets idempotently from sample rate and callback
//     period on every change.
//   - Grows immediately when consumer underruns increase.
//   - Shrinks gradually toward minFrames after sustained underrun-free playback.
//   - Always enforces minFrames >= 2 * periodFrames and maxFrames <= ringCapacity - periodFrames.
type AdaptiveDepth struct {
	sampleRate       int
	baseInitialDur   time.Duration
	baseMinDur       time.Duration
	baseMaxDur       time.Duration
	healthyWindowDur time.Duration

	periodFrames  uint64
	ringCapFrames uint64

	currentFrames uint64
	initialFrames uint64
	minFrames     uint64
	maxFrames     uint64

	targetDur       time.Duration
	underrunPeriods float64

	lastUnderruns     uint64
	healthySinceFrame uint64
}

// DepthConfig parameterizes an AdaptiveDepth controller.
// Durations (InitialAhead, MinAhead, MaxAhead, HealthyWindow) take precedence
// when positive; otherwise the corresponding *Frames fields are converted at SampleRate.
type DepthConfig struct {
	SampleRate          int
	InitialAhead        time.Duration
	MinAhead            time.Duration
	MaxAhead            time.Duration
	HealthyWindow       time.Duration
	InitialFrames       uint64
	MinFrames           uint64
	MaxFrames           uint64
	PeriodFrames        uint64
	RingCapacityFrames  uint64
	HealthyWindowFrames uint64 // frames of clean playback before shrinking one step
}

// NewAdaptiveDepth returns a clamped AdaptiveDepth controller.
func NewAdaptiveDepth(cfg DepthConfig) AdaptiveDepth {
	sr := cfg.SampleRate
	if sr <= 0 {
		sr = ntaudio.SampleRate
	}
	period := cfg.PeriodFrames
	if period == 0 {
		period = 256
	}
	initDur := cfg.InitialAhead
	if initDur <= 0 && cfg.InitialFrames > 0 {
		initDur = ntaudio.FramesToDuration(cfg.InitialFrames, sr)
	}
	minDur := cfg.MinAhead
	if minDur <= 0 && cfg.MinFrames > 0 {
		minDur = ntaudio.FramesToDuration(cfg.MinFrames, sr)
	}
	maxDur := cfg.MaxAhead
	if maxDur <= 0 && cfg.MaxFrames > 0 {
		maxDur = ntaudio.FramesToDuration(cfg.MaxFrames, sr)
	}
	winDur := cfg.HealthyWindow
	if winDur <= 0 {
		if cfg.HealthyWindowFrames > 0 {
			winDur = ntaudio.FramesToDuration(cfg.HealthyWindowFrames, sr)
		} else {
			winDur = 30 * time.Second
		}
	}

	d := AdaptiveDepth{
		sampleRate:       sr,
		baseInitialDur:   initDur,
		baseMinDur:       minDur,
		baseMaxDur:       maxDur,
		healthyWindowDur: winDur,
		periodFrames:     period,
		ringCapFrames:    cfg.RingCapacityFrames,
		targetDur:        initDur,
	}
	d.recompute()
	return d
}

func (d *AdaptiveDepth) recompute() {
	sr := d.sampleRate
	if sr <= 0 {
		sr = ntaudio.SampleRate
	}
	period := d.periodFrames
	if period == 0 {
		period = 256
	}
	floor := period * 2

	minF := ntaudio.DurationToFrames(d.baseMinDur, sr)
	if minF < floor {
		minF = floor
	}

	maxCap := d.ringCapFrames
	if maxCap > period {
		maxCap -= period
	}
	maxF := ntaudio.DurationToFrames(d.baseMaxDur, sr)
	if maxF < minF {
		maxF = minF * 4
	}
	if maxCap > 0 && maxF > maxCap {
		maxF = maxCap
	}
	if minF > maxF {
		minF = maxF
	}

	initF := ntaudio.DurationToFrames(d.baseInitialDur, sr)
	if initF < minF {
		initF = minF
	}
	if initF > maxF {
		initF = maxF
	}

	d.minFrames = minF
	d.maxFrames = maxF
	d.initialFrames = initF

	durTarget := ntaudio.DurationToFrames(d.targetDur, sr)
	want := durTarget
	if d.underrunPeriods > 0 {
		perExtra := uint64(math.Round(d.underrunPeriods * float64(period)))
		perTarget := floor + perExtra
		if perTarget < floor {
			perTarget = maxF
		}
		if perTarget > want {
			want = perTarget
		}
	}
	if d.targetDur >= d.baseInitialDur && initF > want {
		want = initF
	}
	if want < minF {
		want = minF
	}
	if want > maxF {
		want = maxF
	}
	d.currentFrames = want
}

// TargetFrames returns the current render-ahead target in device frames.
func (d *AdaptiveDepth) TargetFrames() uint64 {
	return d.currentFrames
}

// MinFrames returns the minimum allowed render-ahead depth in device frames.
func (d *AdaptiveDepth) MinFrames() uint64 {
	return d.minFrames
}

// MaxFrames returns the maximum allowed render-ahead depth in device frames.
func (d *AdaptiveDepth) MaxFrames() uint64 {
	return d.maxFrames
}

// ReconfigurePeriod updates the callback quantum floor and recomputes frame
// targets from sample rate, period, and persisted underrun growth. Once target
// depth is above MinFrames(), a healthy shrink window caps persisted growth to
// the lower of MaxAhead and the ring ceiling.
func (d *AdaptiveDepth) ReconfigurePeriod(periodFrames, ringCap uint64) {
	if periodFrames == 0 {
		return
	}
	d.periodFrames = periodFrames
	d.ringCapFrames = ringCap
	d.recompute()
}

// ReconfigureRate updates the consumer sample rate (and period/capacity) while
// preserving underrun-earned growth in duration/period units across rate and
// period changes; once target depth is above MinFrames(), a healthy shrink
// window caps persisted growth to the lower of MaxAhead and the ring ceiling.
func (d *AdaptiveDepth) ReconfigureRate(cfg DepthConfig) {
	sr := cfg.SampleRate
	if sr <= 0 {
		sr = d.sampleRate
		if sr <= 0 {
			sr = ntaudio.SampleRate
		}
	}
	d.sampleRate = sr
	if cfg.InitialAhead > 0 {
		d.baseInitialDur = cfg.InitialAhead
	} else if cfg.InitialFrames > 0 {
		d.baseInitialDur = ntaudio.FramesToDuration(cfg.InitialFrames, sr)
	}
	if cfg.MinAhead > 0 {
		d.baseMinDur = cfg.MinAhead
	} else if cfg.MinFrames > 0 {
		d.baseMinDur = ntaudio.FramesToDuration(cfg.MinFrames, sr)
	}
	if cfg.MaxAhead > 0 {
		d.baseMaxDur = cfg.MaxAhead
	} else if cfg.MaxFrames > 0 {
		d.baseMaxDur = ntaudio.FramesToDuration(cfg.MaxFrames, sr)
	}
	if cfg.HealthyWindow > 0 {
		d.healthyWindowDur = cfg.HealthyWindow
	} else if cfg.HealthyWindowFrames > 0 {
		d.healthyWindowDur = ntaudio.FramesToDuration(cfg.HealthyWindowFrames, sr)
	}
	if cfg.PeriodFrames > 0 {
		d.periodFrames = cfg.PeriodFrames
	}
	if cfg.RingCapacityFrames > 0 {
		d.ringCapFrames = cfg.RingCapacityFrames
	}
	d.recompute()
}

// Rebase updates the consumer read-cursor and cumulative underrun baselines
// after an underlying ring reset so post-restart underruns and healthy shrink
// windows take effect immediately.
func (d *AdaptiveDepth) Rebase(readFrames, underruns uint64) {
	d.healthySinceFrame = readFrames
	d.lastUnderruns = underruns
}

// Observe updates the target depth given the consumer's latest read position and
// cumulative underrun count.
func (d *AdaptiveDepth) Observe(readFrames, underruns uint64) uint64 {
	if underruns > d.lastUnderruns {
		delta := underruns - d.lastUnderruns
		d.lastUnderruns = underruns
		d.healthySinceFrame = readFrames

		sr := d.sampleRate
		if sr <= 0 {
			sr = ntaudio.SampleRate
		}
		period := max(d.periodFrames, 1)
		floor := period * 2
		prevDurTarget := ntaudio.DurationToFrames(d.targetDur, sr)
		prevPerTarget := floor + uint64(math.Round(d.underrunPeriods*float64(period)))
		periodLimited := prevPerTarget >= prevDurTarget

		if d.targetDur < d.baseInitialDur {
			d.targetDur = d.baseInitialDur
		}
		durCap := d.baseMaxDur
		if minCap := d.baseMinDur * 4; durCap < minCap {
			durCap = minCap
		}
		if frameMaxDur := ntaudio.FramesToDuration(d.maxFrames, sr); durCap <= 0 || (d.baseMaxDur <= 0 && frameMaxDur < durCap) {
			durCap = frameMaxDur
		}
		for i := uint64(0); i < delta; i++ {
			stepDur := d.targetDur / 2
			if stepDur < minUnderrunStepDur {
				stepDur = minUnderrunStepDur
			}
			d.targetDur += stepDur
			if durCap > 0 && d.targetDur >= durCap {
				d.targetDur = durCap
				break
			}
		}

		if periodLimited {
			var maxExtraPer float64
			if d.maxFrames > floor {
				maxExtraPer = float64(d.maxFrames-floor) / float64(period)
			}
			for i := uint64(0); i < delta; i++ {
				pTotal := 2.0 + d.underrunPeriods
				pStep := pTotal * 0.5
				if pStep < 2.0 {
					pStep = 2.0
				}
				d.underrunPeriods += pStep
				if d.underrunPeriods >= maxExtraPer {
					d.underrunPeriods = maxExtraPer
					break
				}
			}
		}

		d.recompute()
		return d.currentFrames
	}

	if d.healthySinceFrame == 0 && readFrames > 0 {
		d.healthySinceFrame = readFrames
	}
	healthyWindowF := max(uint64(1), ntaudio.DurationToFrames(d.healthyWindowDur, d.sampleRate))
	if d.currentFrames > d.minFrames && readFrames >= d.healthySinceFrame+healthyWindowF {
		// Shrink gently (at most ~1 ms or period/4) when healthy.
		oneMsF := max(uint64(1), ntaudio.DurationToFrames(time.Millisecond, d.sampleRate))
		shrink := max(d.periodFrames/4, oneMsF)
		// An underrun burst or a smaller ring may have capped the audible
		// target. Discard excess above that cap before taking this step.
		d.targetDur = min(d.targetDur, ntaudio.FramesToDuration(d.maxFrames, d.sampleRate))
		d.targetDur = max(d.baseMinDur, d.targetDur-ntaudio.FramesToDuration(shrink, d.sampleRate))
		period := max(d.periodFrames, 1)
		maxPeriods := float64(d.maxFrames)/float64(period) - 2
		d.underrunPeriods = max(0, min(d.underrunPeriods, maxPeriods)-float64(shrink)/float64(period))
		d.recompute()
		d.healthySinceFrame = readFrames
	}
	return d.currentFrames
}
