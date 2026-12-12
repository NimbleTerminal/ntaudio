// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package pump

// StereoResampler resamples stereo float32 blocks from srcRate to dstRate with
// zero heap allocations per call using streaming 4-point Hermite (Catmull-Rom)
// interpolation.
type StereoResampler struct {
	step   float64 // srcRate / dstRate
	pos    float64 // fractional offset relative to hist[1]
	histL  [4]float32
	histR  [4]float32
	primed int
}

// NewStereoResampler initializes a streaming stereo resampler for srcRate -> dstRate.
func NewStereoResampler(srcRate, dstRate int) StereoResampler {
	step := 1.0
	if srcRate > 0 && dstRate > 0 {
		step = float64(srcRate) / float64(dstRate)
	}
	return StereoResampler{step: step}
}

// Reset clears filter history and updates the step ratio.
func (r *StereoResampler) Reset(srcRate, dstRate int) {
	step := 1.0
	if srcRate > 0 && dstRate > 0 {
		step = float64(srcRate) / float64(dstRate)
	}
	r.step = step
	r.pos = 0
	r.histL = [4]float32{}
	r.histR = [4]float32{}
	r.primed = 0
}

// Process consumes all frames in srcL/srcR and writes resampled stereo frames
// into dstL/dstR, returning the number of output frames produced. Caller must
// size dstL/dstR >= int(ceil(len(srcL)/step)) + 4. Zero allocations.
func (r *StereoResampler) Process(srcL, srcR, dstL, dstR []float32) int {
	inN := len(srcL)
	if len(srcR) < inN {
		inN = len(srcR)
	}
	maxOut := len(dstL)
	if len(dstR) < maxOut {
		maxOut = len(dstR)
	}
	if inN == 0 || maxOut == 0 {
		return 0
	}

	outIdx := 0
	srcIdx := 0

	// Prime the 4-sample history window on startup without startup delay:
	for r.primed < 4 && srcIdx < inN {
		l := srcL[srcIdx]
		ri := srcR[srcIdx]
		if r.primed == 0 {
			r.histL = [4]float32{l, l, l, l}
			r.histR = [4]float32{ri, ri, ri, ri}
			r.primed = 3
		} else {
			r.histL[3] = l
			r.histR[3] = ri
			r.primed = 4
		}
		srcIdx++
	}
	if r.primed < 4 {
		return 0
	}

	for outIdx < maxOut {
		for r.pos >= 1.0 {
			if srcIdx >= inN {
				return outIdx
			}
			r.histL[0] = r.histL[1]
			r.histL[1] = r.histL[2]
			r.histL[2] = r.histL[3]
			r.histL[3] = srcL[srcIdx]

			r.histR[0] = r.histR[1]
			r.histR[1] = r.histR[2]
			r.histR[2] = r.histR[3]
			r.histR[3] = srcR[srcIdx]

			srcIdx++
			r.pos -= 1.0
		}
		t := float32(r.pos)
		dstL[outIdx] = hermite4(r.histL[0], r.histL[1], r.histL[2], r.histL[3], t)
		dstR[outIdx] = hermite4(r.histR[0], r.histR[1], r.histR[2], r.histR[3], t)
		outIdx++
		r.pos += r.step
	}
	return outIdx
}

// MonoResampler resamples mono float32 blocks from srcRate to dstRate with
// zero heap allocations per call using streaming 4-point Hermite interpolation
// (matching StereoResampler so per-emitter streams stay phase- and pitch-locked
// with the master stereo mix when device and engine sample rates differ).
type MonoResampler struct {
	step   float64 // srcRate / dstRate
	pos    float64 // fractional offset relative to hist[1]
	hist   [4]float32
	primed int
}

// NewMonoResampler initializes a streaming mono resampler for srcRate -> dstRate.
func NewMonoResampler(srcRate, dstRate int) MonoResampler {
	step := 1.0
	if srcRate > 0 && dstRate > 0 {
		step = float64(srcRate) / float64(dstRate)
	}
	return MonoResampler{step: step}
}

// Reset clears filter history and updates the step ratio.
func (r *MonoResampler) Reset(srcRate, dstRate int) {
	step := 1.0
	if srcRate > 0 && dstRate > 0 {
		step = float64(srcRate) / float64(dstRate)
	}
	r.step = step
	r.pos = 0
	r.hist = [4]float32{}
	r.primed = 0
}

// SyncPhaseFrom aligns r's step ratio, fractional interpolation phase, and
// priming state with master so subsequent Process calls over equal-length input
// blocks produce the exact same output frame count on every chunk.
func (r *MonoResampler) SyncPhaseFrom(master StereoResampler) {
	r.step = master.step
	r.pos = master.pos
	r.primed = master.primed
	r.hist = [4]float32{}
}

// Process consumes all frames in src and writes resampled mono frames into dst,
// returning the number of output frames produced. Caller must size
// dst >= int(ceil(len(src)/step)) + 4. Zero allocations.
func (r *MonoResampler) Process(src, dst []float32) int {
	inN := len(src)
	maxOut := len(dst)
	if inN == 0 || maxOut == 0 {
		return 0
	}

	outIdx := 0
	srcIdx := 0

	for r.primed < 4 && srcIdx < inN {
		v := src[srcIdx]
		if r.primed == 0 {
			r.hist = [4]float32{v, v, v, v}
			r.primed = 3
		} else {
			r.hist[3] = v
			r.primed = 4
		}
		srcIdx++
	}
	if r.primed < 4 {
		return 0
	}

	for outIdx < maxOut {
		for r.pos >= 1.0 {
			if srcIdx >= inN {
				return outIdx
			}
			r.hist[0] = r.hist[1]
			r.hist[1] = r.hist[2]
			r.hist[2] = r.hist[3]
			r.hist[3] = src[srcIdx]
			srcIdx++
			r.pos -= 1.0
		}
		dst[outIdx] = hermite4(r.hist[0], r.hist[1], r.hist[2], r.hist[3], float32(r.pos))
		outIdx++
		r.pos += r.step
	}
	return outIdx
}

func hermite4(y0, y1, y2, y3, t float32) float32 {
	c0 := y1
	c1 := 0.5 * (y2 - y0)
	c2 := y0 - 2.5*y1 + 2.0*y2 - 0.5*y3
	c3 := 0.5*(y3-y0) + 1.5*(y1-y2)
	return ((c3*t+c2)*t+c1)*t + c0
}
