// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package pump

import "sync/atomic"

// RingSink is implemented by platform audio rings (C ntaudio_ring on desktop
// and Apple, SharedArrayBuffer / MessagePort ring in WebAudio, and FloatRing in tests).
type RingSink interface {
	Cap() uint64
	ReadPos() uint64
	Underruns() uint64
	WriteStereo(writePos uint64, left, right []float32) uint64
}

// FloatRing is a pure-Go lock-free SPSC stereo float32 ring mirroring the exact
// semantics of C ntaudio_ring.h for CGO_ENABLED=0, WASM, and property tests.
type FloatRing struct {
	buf       []float32
	cap       uint64
	mask      uint64
	write     atomic.Uint64
	read      atomic.Uint64
	underruns atomic.Uint64
}

// NewFloatRing allocates a power-of-two stereo float32 ring (minimum 64 frames).
func NewFloatRing(minCapacity int) *FloatRing {
	capPow2 := uint64(64)
	if minCapacity > 64 {
		target := uint64(minCapacity)
		for capPow2 < target {
			capPow2 <<= 1
		}
	}
	return &FloatRing{
		buf:  make([]float32, capPow2*2),
		cap:  capPow2,
		mask: capPow2 - 1,
	}
}

func (r *FloatRing) Cap() uint64       { return r.cap }
func (r *FloatRing) ReadPos() uint64   { return r.read.Load() }
func (r *FloatRing) WritePos() uint64  { return r.write.Load() }
func (r *FloatRing) Underruns() uint64 { return r.underruns.Load() }

// Reset clears the ring when neither producer nor consumer is active.
func (r *FloatRing) Reset() {
	clear(r.buf)
	r.write.Store(0)
	r.read.Store(0)
	r.underruns.Store(0)
}

// WriteStereo interleaves stereo frames into r and publishes writePos+n.
func (r *FloatRing) WriteStereo(writePos uint64, left, right []float32) uint64 {
	n := len(left)
	if len(right) < n {
		n = len(right)
	}
	if n == 0 {
		return writePos
	}
	for i := 0; i < n; i++ {
		base := int((writePos+uint64(i))&r.mask) * 2
		r.buf[base] = left[i]
		r.buf[base+1] = right[i]
	}
	next := writePos + uint64(n)
	r.write.Store(next)
	return next
}

// ReadPlanar consumes up to len(left) frames into left/right, zero-filling and
// incrementing Underruns on shortfall. Zero allocations.
func (r *FloatRing) ReadPlanar(left, right []float32) int {
	n := len(left)
	if len(right) < n {
		n = len(right)
	}
	if n == 0 {
		return 0
	}
	w := r.write.Load()
	rd := r.read.Load()
	avail := uint64(0)
	if w >= rd {
		avail = w - rd
	}
	take := int(avail)
	if take > n {
		take = n
	}
	for i := 0; i < take; i++ {
		base := int((rd+uint64(i))&r.mask) * 2
		left[i] = r.buf[base]
		right[i] = r.buf[base+1]
	}
	if take > 0 {
		r.read.Store(rd + uint64(take))
	}
	if take < n {
		clear(left[take:n])
		clear(right[take:n])
		r.underruns.Add(1)
	}
	return take
}

// ReadInterleaved consumes up to len(dst)/2 stereo frames into dst.
func (r *FloatRing) ReadInterleaved(dst []float32) int {
	frames := len(dst) / 2
	if frames == 0 {
		return 0
	}
	w := r.write.Load()
	rd := r.read.Load()
	avail := uint64(0)
	if w >= rd {
		avail = w - rd
	}
	take := int(avail)
	if take > frames {
		take = frames
	}
	for i := 0; i < take; i++ {
		base := int((rd+uint64(i))&r.mask) * 2
		dst[i*2] = r.buf[base]
		dst[i*2+1] = r.buf[base+1]
	}
	if take > 0 {
		r.read.Store(rd + uint64(take))
	}
	if take < frames {
		clear(dst[take*2 : frames*2])
		r.underruns.Add(1)
	}
	return take
}

// SimulateUnderrun increments the underrun counter (for deterministic depth tests).
func (r *FloatRing) SimulateUnderrun() {
	r.underruns.Add(1)
}
