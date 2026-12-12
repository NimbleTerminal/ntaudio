// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package spatial

import (
	"math"
	"testing"
)

func TestSpatialPanLawDistanceAttenuationAndZeroAlloc(t *testing.T) {
	lis := DefaultListener()

	// 1. Dead-ahead emitter at RefDist=1m -> equal L/R = sqrt(2)/2:
	emAhead := DefaultEmitterParams()
	emAhead.Pos = [3]float32{0, 1, 0}
	gL, gR := ComputeStereoGains(lis, emAhead)
	wantCenter := float32(math.Sqrt2 * 0.5)
	if math.Abs(float64(gL-wantCenter)) > 1e-5 || math.Abs(float64(gR-wantCenter)) > 1e-5 {
		t.Fatalf("ahead gains = (%f, %f); want (%f, %f)", gL, gR, wantCenter, wantCenter)
	}

	// 2. Hard-right (+X) at 1m -> gL ~ 0, gR ~ 1:
	emRight := DefaultEmitterParams()
	emRight.Pos = [3]float32{1, 0, 0}
	gL, gR = ComputeStereoGains(lis, emRight)
	if gL > 1e-5 || math.Abs(float64(gR-1.0)) > 1e-5 {
		t.Fatalf("hard-right gains = (%f, %f); want (0, 1)", gL, gR)
	}

	// 3. Hard-left (-X) at 2m (RefDist=1, Rolloff=1 -> att = 0.5) -> gL ~ 0.5, gR ~ 0:
	emLeftFar := DefaultEmitterParams()
	emLeftFar.Pos = [3]float32{-2, 0, 0}
	gL, gR = ComputeStereoGains(lis, emLeftFar)
	if math.Abs(float64(gL-0.5)) > 1e-5 || gR > 1e-5 {
		t.Fatalf("left@2m gains = (%f, %f); want (0.5, 0)", gL, gR)
	}

	// 4. Coordinate round-trip ENU (X,Y,Z) <-> Metal (X,Z,-Y):
	orig := [3]float32{3.5, 10.0, 1.7}
	metal := CityToMetal(orig)
	if metal != [3]float32{3.5, 1.7, -10.0} {
		t.Fatalf("CityToMetal(%v) = %v; want [3.5 1.7 -10.0]", orig, metal)
	}
	if back := MetalToCity(metal); back != orig {
		t.Fatalf("MetalToCity(%v) = %v; want %v", metal, back, orig)
	}

	// 5. Panner smoothing & zero allocations:
	var panner Panner
	mono := make([]float32, 256)
	dstL := make([]float32, 256)
	dstR := make([]float32, 256)
	for i := range mono {
		mono[i] = 1.0
	}
	allocs := testing.AllocsPerRun(200, func() {
		clear(dstL)
		clear(dstR)
		emRight.Pos[0] = -emRight.Pos[0]
		panner.ProcessMix(mono, dstL, dstR, lis, emRight)
	})
	if allocs != 0 {
		t.Fatalf("Panner.ProcessMix allocated %.2f objects/op; want 0", allocs)
	}

	// 6. NaN / Inf listener & emitter coordinates never poison ComputeStereoGains or Panner:
	badLis := Listener{
		Pos:     [3]float32{float32(math.NaN()), float32(math.Inf(1)), 0},
		Right:   [3]float32{float32(math.NaN()), 0, 0},
		Forward: [3]float32{0, float32(math.Inf(-1)), 0},
	}
	badEm := EmitterParams{
		Pos:  [3]float32{float32(math.Inf(1)), float32(math.NaN()), 0},
		Gain: 1.0,
	}
	bL, bR := ComputeStereoGains(badLis, badEm)
	if math.IsNaN(float64(bL)) || math.IsInf(float64(bL), 0) || math.IsNaN(float64(bR)) || math.IsInf(float64(bR), 0) {
		t.Fatalf("ComputeStereoGains returned non-finite (%v, %v) for NaN/Inf inputs", bL, bR)
	}
}
