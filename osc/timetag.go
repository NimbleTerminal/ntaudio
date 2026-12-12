// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package osc

import (
	"math"
	"time"

	"nimbleterminal.dev/ntaudio"
)

// ntpEpochOffset is the number of seconds between the NTP epoch
// (1900-01-01T00:00:00Z) and the Unix epoch (1970-01-01T00:00:00Z).
const (
	ntpEpochOffset int64  = 2208988800
	ntpEraSpan     int64  = 1 << 32    // 4294967296 seconds (~136.1 years)
	ntpEra0MinSec  int64  = 0x80000000 // 1968-01-20T03:14:08Z (RFC 4330 Section 3 MSB pivot)
	ntpEra1MaxSec  int64  = ntpEraSpan + ntpEra0MinSec - 1
	maxEra1Timetag uint64 = (uint64(0x7FFFFFFF) << 32) | 0xFFFFFFFF
)

// Timetag is a 64-bit big-endian OSC/NTP fixed-point timestamp (upper 32 bits:
// NTP seconds using RFC 4330 Section 3 Era 0/1 MSB convention across 1968..2104;
// lower 32 bits: fractional seconds in 1/2^32 s).
type Timetag uint64

// ImmediateTimetag (0x0000000000000001) instructs the receiver to apply the
// bundle or message as soon as possible.
const ImmediateTimetag Timetag = 1

// IsImmediate reports whether t specifies immediate execution (0 or 1).
func (t Timetag) IsImmediate() bool {
	return t == 0 || t == ImmediateTimetag
}

// TimetagFromTime converts a UTC/wall-clock time.Time to an OSC Timetag using
// RFC 4330 Section 3's MSB era convention (supporting timestamps past the
// 2036-02-07T06:28:16Z NTP Era 0 rollover through 2104-02-26T09:42:23Z).
// Zero times or times prior to 1968-01-20T03:14:08Z return ImmediateTimetag.
func TimetagFromTime(tm time.Time) Timetag {
	if tm.IsZero() {
		return ImmediateTimetag
	}
	ntpSec := tm.Unix() + ntpEpochOffset
	if ntpSec < ntpEra0MinSec {
		return ImmediateTimetag
	}
	if ntpSec > ntpEra1MaxSec {
		return Timetag(maxEra1Timetag)
	}
	nsec := uint64(tm.Nanosecond())
	frac := uint64(math.Round(float64(nsec) * float64(uint64(1)<<32) / 1e9))
	if frac >= (uint64(1) << 32) {
		ntpSec++
		frac = 0
		if ntpSec > ntpEra1MaxSec {
			return Timetag(maxEra1Timetag)
		}
	}
	sec32 := uint32(uint64(ntpSec))
	if sec32 == 0 && frac <= 1 {
		// 0x0000000000000000 and 0x0000000000000001 are reserved for immediate
		// execution; nudge exact 2036-02-07T06:28:16.000000000Z by ~0.47 ns.
		frac = 2
	}
	return Timetag((uint64(sec32) << 32) | (frac & 0xFFFFFFFF))
}

// Time converts an OSC Timetag into a UTC time.Time using RFC 4330 Section 3's
// MSB convention (bit 31 == 1 -> NTP Era 0 1968..2036; bit 31 == 0 -> NTP Era 1
// 2036..2104). ImmediateTimetag returns the zero Time.
func (t Timetag) Time() time.Time {
	if t.IsImmediate() {
		return time.Time{}
	}
	sec32 := uint64(t) >> 32
	ntpSec := int64(sec32)
	if sec32 < uint64(ntpEra0MinSec) {
		ntpSec += ntpEraSpan
	}
	frac := uint64(t) & 0xFFFFFFFF
	unixSec := ntpSec - ntpEpochOffset
	nsec := int64(math.Round(float64(frac) * 1e9 / float64(uint64(1)<<32)))
	if nsec >= 1_000_000_000 {
		unixSec++
		nsec -= 1_000_000_000
	}
	return time.Unix(unixSec, nsec).UTC()
}

// ResolveFrame maps an OSC Timetag onto an absolute engine sample frame using clk.
//
// An immediate or past timetag returns "as soon as possible" on the live render
// stream (NowFrames + RenderAheadFrames, or Period-aligned NowFrames when
// RenderAheadFrames == 0). A future timetag is offset ahead of that horizon by
// tag.Time().Sub(now), clamped to maxFuture when maxFuture > 0.
func ResolveFrame(tag Timetag, now time.Time, clk ntaudio.Clock, maxFuture time.Duration) uint64 {
	if clk == nil {
		return 0
	}
	snap := clk.Snapshot()
	asap := snap.NowFrames + snap.RenderAheadFrames
	if tag.IsImmediate() || now.IsZero() {
		return asap
	}
	target := tag.Time()
	delta := target.Sub(now)
	if delta <= 0 {
		return asap
	}
	if maxFuture > 0 && delta > maxFuture {
		delta = maxFuture
	}
	sr := snap.SampleRate
	if sr <= 0 {
		sr = ntaudio.SampleRate
	}
	return asap + ntaudio.DurationToFrames(delta, sr)
}
