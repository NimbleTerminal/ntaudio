// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package midi

import (
	"math"
	"sort"
	"time"
)

// DefaultMicrosPerQN is the MIDI 1.0 default tempo of 500,000 us/quarter-note (120.0 BPM).
const DefaultMicrosPerQN uint32 = 500_000

// TempoPoint represents a tempo change taking effect at Tick.
type TempoPoint struct {
	Tick        uint64
	MicrosPerQN uint32
	Time        time.Duration
}

// BPM returns the tempo in beats (quarter notes) per minute.
func (p TempoPoint) BPM() float64 {
	if p.MicrosPerQN == 0 {
		return 120.0
	}
	return 60_000_000.0 / float64(p.MicrosPerQN)
}

// TempoMap maps MIDI ticks to wall-clock/media durations and back.
type TempoMap struct {
	ppq           uint16
	smpteTicksSec float64 // > 0 when SMF uses SMPTE timecode division instead of metric PPQ
	points        []TempoPoint
}

type rawTempo struct {
	tick        uint64
	order       int
	microsPerQN uint32
}

func buildMetricTempoMap(ppq uint16, raw []rawTempo) (*TempoMap, error) {
	if ppq == 0 {
		return nil, ErrMalformedSMF
	}
	sort.Slice(raw, func(i, j int) bool {
		if raw[i].tick != raw[j].tick {
			return raw[i].tick < raw[j].tick
		}
		return raw[i].order < raw[j].order
	})

	// Ensure tick 0 always has an active tempo (SMF default 120 BPM when first
	// MetaTempo occurs at tick > 0, as in DAW region exports).
	var points []TempoPoint
	if len(raw) == 0 || raw[0].tick > 0 {
		points = append(points, TempoPoint{
			Tick:        0,
			MicrosPerQN: DefaultMicrosPerQN,
			Time:        0,
		})
	}

	for _, r := range raw {
		us := r.microsPerQN
		if us == 0 {
			us = DefaultMicrosPerQN
		}
		if len(points) > 0 && points[len(points)-1].Tick == r.tick {
			points[len(points)-1].MicrosPerQN = us
			continue
		}
		var prev TempoPoint
		if len(points) > 0 {
			prev = points[len(points)-1]
		}
		dtTicks := r.tick - prev.Tick
		deltaNs, ok := deltaTicksToNs(dtTicks, prev.MicrosPerQN, ppq)
		if !ok || int64(prev.Time) > math.MaxInt64-deltaNs {
			return nil, ErrDurationTooLarge
		}
		points = append(points, TempoPoint{
			Tick:        r.tick,
			MicrosPerQN: us,
			Time:        prev.Time + time.Duration(deltaNs),
		})
	}

	return &TempoMap{
		ppq:    ppq,
		points: points,
	}, nil
}

func buildSMPTETempoMap(framesPerSec float64, ticksPerFrame uint16) (*TempoMap, error) {
	if framesPerSec <= 0 || ticksPerFrame == 0 {
		return nil, ErrMalformedSMF
	}
	return &TempoMap{
		smpteTicksSec: framesPerSec * float64(ticksPerFrame),
		points: []TempoPoint{{
			Tick:        0,
			MicrosPerQN: DefaultMicrosPerQN,
			Time:        0,
		}},
	}, nil
}

func deltaTicksToNs(dtTicks uint64, microsPerQN uint32, ppq uint16) (int64, bool) {
	if dtTicks == 0 {
		return 0, true
	}
	// ns = dtTicks * microsPerQN * 1000 / ppq
	p := uint64(ppq)
	us := uint64(microsPerQN)
	// Avoid uint64 overflow: split dtTicks by ppq first.
	wholeQN := dtTicks / p
	remTicks := dtTicks % p
	if wholeQN > uint64(math.MaxInt64)/(us*1000+1) {
		return 0, false
	}
	nsWhole := wholeQN * us * 1000
	nsRem := (remTicks*us*1000 + p/2) / p
	total := nsWhole + nsRem
	if total > math.MaxInt64 {
		return 0, false
	}
	return int64(total), true
}

// PPQ returns ticks per quarter note for metric SMF files, or 0 for SMPTE files.
func (tm *TempoMap) PPQ() uint16 {
	return tm.ppq
}

// Points returns a copy of the resolved tempo change points.
func (tm *TempoMap) Points() []TempoPoint {
	out := make([]TempoPoint, len(tm.points))
	copy(out, tm.points)
	return out
}

// TicksToDuration converts an absolute tick position to a time.Duration with zero allocations.
func (tm *TempoMap) TicksToDuration(tick uint64) (time.Duration, bool) {
	if tm.smpteTicksSec > 0 {
		sec := float64(tick) / tm.smpteTicksSec
		ns := sec * 1e9
		if ns > float64(math.MaxInt64) {
			return 0, false
		}
		return time.Duration(math.Round(ns)), true
	}
	idx := sort.Search(len(tm.points), func(i int) bool {
		return tm.points[i].Tick > tick
	}) - 1
	if idx < 0 {
		idx = 0
	}
	pt := tm.points[idx]
	deltaNs, ok := deltaTicksToNs(tick-pt.Tick, pt.MicrosPerQN, tm.ppq)
	if !ok || int64(pt.Time) > math.MaxInt64-deltaNs {
		return 0, false
	}
	return pt.Time + time.Duration(deltaNs), true
}

// DurationToTicks converts a media duration to the nearest SMF tick with zero allocations.
func (tm *TempoMap) DurationToTicks(d time.Duration) uint64 {
	if d <= 0 {
		return 0
	}
	if tm.smpteTicksSec > 0 {
		return uint64(math.Round(d.Seconds() * tm.smpteTicksSec))
	}
	idx := sort.Search(len(tm.points), func(i int) bool {
		return tm.points[i].Time > d
	}) - 1
	if idx < 0 {
		idx = 0
	}
	pt := tm.points[idx]
	remNs := float64(d - pt.Time)
	ticks := float64(remNs) * float64(tm.ppq) / (float64(pt.MicrosPerQN) * 1000.0)
	return pt.Tick + uint64(math.Round(ticks))
}

// BPMAtTick returns the active tempo in BPM at tick.
func (tm *TempoMap) BPMAtTick(tick uint64) float64 {
	if len(tm.points) == 0 {
		return 120.0
	}
	idx := sort.Search(len(tm.points), func(i int) bool {
		return tm.points[i].Tick > tick
	}) - 1
	if idx < 0 {
		idx = 0
	}
	return tm.points[idx].BPM()
}

func (tm *TempoMap) shiftedFromTick(offsetTick uint64) *TempoMap {
	if offsetTick == 0 || tm.smpteTicksSec > 0 {
		cp := *tm
		cp.points = tm.Points()
		return &cp
	}
	// Find active tempo at offsetTick
	idx := sort.Search(len(tm.points), func(i int) bool {
		return tm.points[i].Tick > offsetTick
	}) - 1
	if idx < 0 {
		idx = 0
	}
	var raw []rawTempo
	raw = append(raw, rawTempo{
		tick:        0,
		order:       0,
		microsPerQN: tm.points[idx].MicrosPerQN,
	})
	for i := idx + 1; i < len(tm.points); i++ {
		raw = append(raw, rawTempo{
			tick:        tm.points[i].Tick - offsetTick,
			order:       i,
			microsPerQN: tm.points[i].MicrosPerQN,
		})
	}
	shifted, err := buildMetricTempoMap(tm.ppq, raw)
	if err != nil {
		cp := *tm
		cp.points = tm.Points()
		return &cp
	}
	return shifted
}
