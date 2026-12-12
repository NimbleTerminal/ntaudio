// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

// Package spatial implements Spatial Audio v1 for the ntaudio engine:
// listener-relative equal-power azimuth stereo panning, clamped inverse
// distance attenuation, per-sample linear gain ramping (zero zipper noise),
// and the single canonical ENU-to-Metal coordinate conversion.
//
// World coordinate conventions:
//   - NT3D / ENU scene space: right-handed Z-up ENU (+X east/right, +Y north/forward, +Z up).
//   - Metal / ARKit / AVAudioEnvironmentNode space: right-handed Y-up (+X east/right, +Y up, -Z forward = -Y_city).
package spatial

import "math"

const (
	DefaultRefDistance = 1.0
	DefaultMaxDistance = 100.0
	DefaultRolloff     = 1.0
)

// Listener describes the active 3D listener pose in scene coordinates (Z-up ENU
// by default: Right=+X, Forward=+Y, Up=+Z).
type Listener struct {
	Pos     [3]float32
	Right   [3]float32
	Forward [3]float32
	Up      [3]float32
}

// DefaultListener returns a listener at the origin facing +Y (north/forward in Z-up ENU) with +X right and +Z up.
func DefaultListener() Listener {
	return Listener{
		Pos:     [3]float32{0, 0, 0},
		Right:   [3]float32{1, 0, 0},
		Forward: [3]float32{0, 1, 0},
		Up:      [3]float32{0, 0, 1},
	}
}

func isFiniteVec3(v [3]float32) bool {
	for i := range v {
		if math.IsNaN(float64(v[i])) || math.IsInf(float64(v[i]), 0) {
			return false
		}
	}
	return true
}

func sanitizeVec3(v [3]float32) [3]float32 {
	for i := range v {
		if math.IsNaN(float64(v[i])) || math.IsInf(float64(v[i]), 0) {
			v[i] = 0
		}
	}
	return v
}

// Normalized returns l with finite Pos and unit-length Right/Forward/Up basis
// vectors (falling back to DefaultListener basis if degenerate or non-finite).
func (l Listener) Normalized() Listener {
	l.Pos = sanitizeVec3(l.Pos)
	if !isFiniteVec3(l.Right) || !isFiniteVec3(l.Forward) {
		def := DefaultListener()
		def.Pos = l.Pos
		return def
	}
	rNorm := vecLen(l.Right)
	fNorm := vecLen(l.Forward)
	if !(rNorm >= 1e-6) || math.IsInf(float64(rNorm), 0) || !(fNorm >= 1e-6) || math.IsInf(float64(fNorm), 0) {
		def := DefaultListener()
		def.Pos = l.Pos
		return def
	}
	l.Right = [3]float32{l.Right[0] / rNorm, l.Right[1] / rNorm, l.Right[2] / rNorm}
	l.Forward = [3]float32{l.Forward[0] / fNorm, l.Forward[1] / fNorm, l.Forward[2] / fNorm}
	if isFiniteVec3(l.Up) {
		if uNorm := vecLen(l.Up); uNorm >= 1e-6 && !math.IsInf(float64(uNorm), 0) {
			l.Up = [3]float32{l.Up[0] / uNorm, l.Up[1] / uNorm, l.Up[2] / uNorm}
		} else {
			l.Up = [3]float32{0, 0, 1}
		}
	} else {
		l.Up = [3]float32{0, 0, 1}
	}
	return l
}

// EmitterParams holds the spatial parameters of a 3D point source, matching the
// fields carried in output/apple's shared C emitter table.
type EmitterParams struct {
	Pos     [3]float32
	Gain    float32
	RefDist float32
	MaxDist float32
	Rolloff float32
}

// DefaultEmitterParams returns unity-gain emitter parameters with RefDist=1m, MaxDist=100m, Rolloff=1.
func DefaultEmitterParams() EmitterParams {
	return EmitterParams{
		Gain:    1.0,
		RefDist: DefaultRefDistance,
		MaxDist: DefaultMaxDistance,
		Rolloff: DefaultRolloff,
	}
}

func (e EmitterParams) Sanitized() EmitterParams {
	if math.IsNaN(float64(e.Gain)) || e.Gain < 0 {
		e.Gain = 0
	} else if e.Gain > 4.0 {
		e.Gain = 4.0
	}
	if !(e.RefDist > 1e-4) {
		e.RefDist = DefaultRefDistance
	}
	if !(e.MaxDist >= e.RefDist) {
		e.MaxDist = max(e.RefDist, DefaultMaxDistance)
	}
	if math.IsNaN(float64(e.Rolloff)) || e.Rolloff < 0 {
		e.Rolloff = DefaultRolloff
	}
	for i := range e.Pos {
		if math.IsNaN(float64(e.Pos[i])) || math.IsInf(float64(e.Pos[i]), 0) {
			e.Pos[i] = 0
		}
	}
	return e
}

// CityToMetal converts Z-up ENU coordinates (X east, Y north, Z up)
// into Metal / ARKit / AVFoundation Y-up coordinates (X east, Y up, Z south = -Y_city).
func CityToMetal(pos [3]float32) [3]float32 {
	pos = sanitizeVec3(pos)
	return [3]float32{pos[0], pos[2], -pos[1]}
}

// MetalToCity converts Metal / ARKit Y-up coordinates back to Z-up ENU coordinates.
func MetalToCity(pos [3]float32) [3]float32 {
	pos = sanitizeVec3(pos)
	return [3]float32{pos[0], -pos[2], pos[1]}
}

// ComputeStereoGains computes equal-power left/right linear gains for emitter
// relative to listener using clamped inverse distance attenuation.
func ComputeStereoGains(listener Listener, emitter EmitterParams) (gainL, gainR float32) {
	l := listener.Normalized()
	e := emitter.Sanitized()
	if e.Gain == 0 {
		return 0, 0
	}

	dx := e.Pos[0] - l.Pos[0]
	dy := e.Pos[1] - l.Pos[1]
	dz := e.Pos[2] - l.Pos[2]
	dist := float32(math.Sqrt(float64(dx*dx + dy*dy + dz*dz)))

	// Clamped inverse distance attenuation (matches AVAudioEnvironmentNode .inverse):
	clamped := dist
	if clamped < e.RefDist {
		clamped = e.RefDist
	} else if clamped > e.MaxDist {
		clamped = e.MaxDist
	}
	denom := e.RefDist + e.Rolloff*(clamped-e.RefDist)
	att := float32(1.0)
	if denom > 1e-6 {
		att = e.RefDist / denom
	}

	// Azimuth projection onto listener's Right axis (dividing by 3D dist avoids
	// zenith singularity when an emitter passes directly overhead).
	pan := float32(0)
	if dist > 1e-5 {
		rightProj := dx*l.Right[0] + dy*l.Right[1] + dz*l.Right[2]
		pan = rightProj / dist
		if pan < -1 {
			pan = -1
		} else if pan > 1 {
			pan = 1
		}
	}

	// Constant-power pan law: theta in [0, pi/2], cos^2(theta) + sin^2(theta) == 1.
	theta := float64(pan+1.0) * (math.Pi * 0.25)
	panL := float32(math.Cos(theta))
	panR := float32(math.Sin(theta))

	scale := e.Gain * att
	return scale * panL, scale * panR
}

// Panner spatializes a mono emitter stream into stereo with linear per-sample
// gain smoothing across each block so rapid camera/emitter movement never clicks.
type Panner struct {
	initialized bool
	curL        float32
	curR        float32
}

// Reset clears smoothed gain history (control-thread session reset).
func (p *Panner) Reset() {
	p.initialized = false
	p.curL = 0
	p.curR = 0
}

// ProcessMix spatializes mono[:n] and adds the result into dstL[:n] and dstR[:n],
// ramping linearly from the previous block's gains to (targetL, targetR).
// Allocates zero heap memory.
func (p *Panner) ProcessMix(mono, dstL, dstR []float32, listener Listener, emitter EmitterParams) {
	n := len(mono)
	if len(dstL) < n {
		n = len(dstL)
	}
	if len(dstR) < n {
		n = len(dstR)
	}
	if n == 0 {
		return
	}

	targetL, targetR := ComputeStereoGains(listener, emitter)
	if !p.initialized {
		p.curL = targetL
		p.curR = targetR
		p.initialized = true
	}

	if p.curL == targetL && p.curR == targetR {
		if targetL == 0 && targetR == 0 {
			return
		}
		gL, gR := targetL, targetR
		for i := 0; i < n; i++ {
			s := mono[i]
			dstL[i] += s * gL
			dstR[i] += s * gR
		}
		return
	}

	invN := 1.0 / float32(n)
	stepL := (targetL - p.curL) * invN
	stepR := (targetR - p.curR) * invN
	gL := p.curL
	gR := p.curR
	for i := 0; i < n; i++ {
		gL += stepL
		gR += stepR
		s := mono[i]
		dstL[i] += s * gL
		dstR[i] += s * gR
	}
	p.curL = targetL
	p.curR = targetR
}

func vecLen(v [3]float32) float32 {
	return float32(math.Sqrt(float64(v[0]*v[0] + v[1]*v[1] + v[2]*v[2])))
}
