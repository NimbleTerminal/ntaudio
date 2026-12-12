// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

//go:build cgo && !js

package cring

/*
#cgo CFLAGS: -O2
#include "ntaudio_ring.h"
*/
import "C"

import (
	"errors"
	"unsafe"
)

var ErrAllocFailed = errors.New("cring: failed to allocate C audio ring")

// Ring wraps a C-allocated ntaudio_ring so Go's GC never scans or relocates its
// sample buffer and C/ObjC/Swift audio threads can read it without entering Go.
type Ring struct {
	ptr      *C.ntaudio_ring
	buf      []float32
	cap      uint64
	mask     uint64
	channels int
}

// MaxCapacityFrames caps C audio ring allocations (~349.5s @ 48 kHz; 128 MiB stereo).
const MaxCapacityFrames = 1 << 24

// New allocates a C ntaudio_ring with capacity rounded up to a power of two
// (minimum 64 frames, maximum MaxCapacityFrames) and channels in {1, 2}.
func New(minCapacity int, channels int) (*Ring, error) {
	if (channels != 1 && channels != 2) || minCapacity <= 0 || minCapacity > MaxCapacityFrames {
		return nil, ErrAllocFailed
	}
	capPow2 := uint64(64)
	if minCapacity > 64 {
		target := uint64(minCapacity)
		for capPow2 < target {
			capPow2 <<= 1
		}
	}
	if capPow2 > MaxCapacityFrames {
		return nil, ErrAllocFailed
	}
	ptr := C.ntaudio_ring_alloc(C.uint32_t(capPow2), C.uint32_t(channels))
	if ptr == nil {
		return nil, ErrAllocFailed
	}
	totalFloats := int(capPow2) * channels
	buf := unsafe.Slice((*float32)(unsafe.Pointer(ptr.buf)), totalFloats)
	return &Ring{
		ptr:      ptr,
		buf:      buf,
		cap:      uint64(capPow2),
		mask:     uint64(capPow2 - 1),
		channels: channels,
	}, nil
}

// Free releases the underlying C memory. Must only be called after both the Go
// producer and the platform audio consumer have stopped.
func (r *Ring) Free() {
	if r == nil || r.ptr == nil {
		return
	}
	C.ntaudio_ring_free(r.ptr)
	r.ptr = nil
	r.buf = nil
}

// Ptr returns the raw *ntaudio_ring pointer for C / Swift consumers.
func (r *Ring) Ptr() unsafe.Pointer {
	if r == nil {
		return nil
	}
	return unsafe.Pointer(r.ptr)
}

// Cap returns the ring capacity in frames.
func (r *Ring) Cap() uint64 { return r.cap }

// Channels returns 1 (mono) or 2 (stereo).
func (r *Ring) Channels() int { return r.channels }

// Reset zeroes the ring and resets write/read/underrun counters when idle.
func (r *Ring) Reset() {
	if r == nil || r.ptr == nil {
		return
	}
	C.ntaudio_ring_reset(r.ptr)
}

// ReadPos returns the cumulative consumer read cursor in frames (acquire load).
func (r *Ring) ReadPos() uint64 {
	return uint64(C.ntaudio_ring_get_read(r.ptr))
}

// SetReadPos advances the consumer read cursor when no C audio consumer is
// concurrently reading r.
func (r *Ring) SetReadPos(rd uint64) {
	if r == nil || r.ptr == nil {
		return
	}
	C.ntaudio_ring_set_read(r.ptr, C.uint64_t(rd))
}

// WritePos returns the cumulative producer write cursor in frames (acquire load).
func (r *Ring) WritePos() uint64 {
	return uint64(C.ntaudio_ring_get_write(r.ptr))
}

// Underruns returns the cumulative consumer underrun count.
func (r *Ring) Underruns() uint64 {
	return uint64(C.ntaudio_ring_get_underruns(r.ptr))
}

// Overruns returns the cumulative dropped capture frame count when full.
func (r *Ring) Overruns() uint64 {
	if r == nil || r.ptr == nil {
		return 0
	}
	return uint64(C.ntaudio_ring_get_overruns(r.ptr))
}

// ReadAvailable reads up to len(dst)/r.Channels() available frames into dst
// without blocking, zero-filling, or incrementing Underruns. Returns the number
// of frames copied. Zero allocations.
func (r *Ring) ReadAvailable(dst []float32) int {
	if r == nil || r.ptr == nil || len(dst) == 0 || r.channels <= 0 {
		return 0
	}
	maxFrames := uint32(len(dst) / r.channels)
	if maxFrames == 0 {
		return 0
	}
	return int(C.ntaudio_ring_read_avail(r.ptr, (*C.float)(unsafe.Pointer(&dst[0])), C.uint32_t(maxFrames)))
}

// WriteInterleaved invokes C ntaudio_ring_write (clamping finite [-1, +1] and
// counting Overruns if full). Returns the number of frames written.
func (r *Ring) WriteInterleaved(src []float32) int {
	if r == nil || r.ptr == nil || len(src) == 0 || r.channels <= 0 {
		return 0
	}
	frames := uint32(len(src) / r.channels)
	if frames == 0 {
		return 0
	}
	return int(C.ntaudio_ring_write(r.ptr, (*C.float)(unsafe.Pointer(&src[0])), C.uint32_t(frames)))
}

// StageStereo interleaves n = min(len(left), len(right)) stereo frames into the
// ring buffer starting at writePos without publishing the updated write cursor.
// Caller must follow up with CommitWrite(next). Zero allocations.
func (r *Ring) StageStereo(writePos uint64, left, right []float32) uint64 {
	n := len(left)
	if len(right) < n {
		n = len(right)
	}
	if n == 0 || r == nil || r.ptr == nil || r.channels != 2 {
		return writePos
	}
	mask := r.mask
	dst := r.buf
	for i := 0; i < n; i++ {
		base := int((writePos+uint64(i))&mask) * 2
		dst[base] = left[i]
		dst[base+1] = right[i]
	}
	return writePos + uint64(n)
}

// StageMono copies len(mono) frames into a mono ring buffer starting at writePos
// without publishing the updated write cursor. Caller must follow up with
// CommitWrite(next). Zero allocations.
func (r *Ring) StageMono(writePos uint64, mono []float32) uint64 {
	n := len(mono)
	if n == 0 || r == nil || r.ptr == nil || r.channels != 1 {
		return writePos
	}
	idx := int(writePos & r.mask)
	first := int(r.cap) - idx
	if first > n {
		first = n
	}
	copy(r.buf[idx:idx+first], mono[:first])
	if n > first {
		copy(r.buf[:n-first], mono[first:n])
	}
	return writePos + uint64(n)
}

// CommitWrite publishes next as the ring's producer write cursor with release ordering.
func (r *Ring) CommitWrite(next uint64) {
	if r == nil || r.ptr == nil {
		return
	}
	C.ntaudio_ring_set_write(r.ptr, C.uint64_t(next))
}

// WriteStereo interleaves n = min(len(left), len(right)) stereo frames into the
// ring starting at writePos and publishes writePos+n with release ordering.
// Caller (Pump) must ensure n <= Cap() - (writePos - ReadPos()). Zero allocations.
func (r *Ring) WriteStereo(writePos uint64, left, right []float32) uint64 {
	next := r.StageStereo(writePos, left, right)
	if next != writePos {
		r.CommitWrite(next)
	}
	return next
}

// WriteMono copies len(mono) frames into a mono ring starting at writePos and
// publishes writePos+len(mono) with release ordering. Zero allocations.
func (r *Ring) WriteMono(writePos uint64, mono []float32) uint64 {
	next := r.StageMono(writePos, mono)
	if next != writePos {
		r.CommitWrite(next)
	}
	return next
}

// ReadInterleavedForTest invokes C ntaudio_ring_read directly (for tests).
func (r *Ring) ReadInterleavedForTest(dst []float32) uint32 {
	if r == nil || r.ptr == nil || len(dst) == 0 {
		return 0
	}
	frames := uint32(len(dst) / r.channels)
	if frames == 0 {
		return 0
	}
	return uint32(C.ntaudio_ring_read(r.ptr, (*C.float)(unsafe.Pointer(&dst[0])), C.uint32_t(frames)))
}

// ReadPlanarStereoForTest invokes C ntaudio_ring_read_planar_stereo directly (for tests).
func (r *Ring) ReadPlanarStereoForTest(left, right []float32) uint32 {
	n := len(left)
	if len(right) < n {
		n = len(right)
	}
	if r == nil || r.ptr == nil || n == 0 {
		return 0
	}
	return uint32(C.ntaudio_ring_read_planar_stereo(
		r.ptr,
		(*C.float)(unsafe.Pointer(&left[0])),
		(*C.float)(unsafe.Pointer(&right[0])),
		C.uint32_t(n),
	))
}

// ReadMonoForTest invokes C ntaudio_ring_read_mono directly (for tests).
func (r *Ring) ReadMonoForTest(mono []float32) uint32 {
	if r == nil || r.ptr == nil || len(mono) == 0 {
		return 0
	}
	return uint32(C.ntaudio_ring_read_mono(
		r.ptr,
		(*C.float)(unsafe.Pointer(&mono[0])),
		C.uint32_t(len(mono)),
	))
}
