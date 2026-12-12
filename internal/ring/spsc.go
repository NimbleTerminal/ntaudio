// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

// Package ring provides a lock-free, zero-allocation single-producer
// single-consumer (SPSC) bounded ring buffer for fixed-size value types.
package ring

import "sync/atomic"

// SPSC is a bounded single-producer single-consumer ring buffer with power-of-two
// capacity. All storage is preallocated at construction; Push, Pop, Peek, and
// Consume never allocate, lock, or block.
//
// Concurrency contract: at most one goroutine may call producer methods
// (TryPush, PushSlice) and at most one goroutine may call consumer methods
// (TryPop, PopSlice, Peek, ConsumeOne, Drain). Reset may only be called when
// neither producer nor consumer is concurrently active.
type SPSC[T any] struct {
	buf  []T
	mask uint64

	_pad0 [56]byte
	write atomic.Uint64
	_pad1 [56]byte
	read  atomic.Uint64
	_pad2 [56]byte
	drops atomic.Uint64
}

// New allocates an SPSC ring whose capacity is minCapacity rounded up to the
// next power of two (minimum 2).
func New[T any](minCapacity int) *SPSC[T] {
	capPow2 := uint64(2)
	if minCapacity > 2 {
		target := uint64(minCapacity)
		for capPow2 < target {
			capPow2 <<= 1
		}
	}
	return &SPSC[T]{
		buf:  make([]T, capPow2),
		mask: capPow2 - 1,
	}
}

// Cap returns the ring's capacity in elements.
func (r *SPSC[T]) Cap() int {
	return len(r.buf)
}

// WriteCount returns the monotonic count of elements ever written to the ring.
func (r *SPSC[T]) WriteCount() uint64 {
	return r.write.Load()
}

// ReadCount returns the monotonic count of elements ever consumed from the ring.
func (r *SPSC[T]) ReadCount() uint64 {
	return r.read.Load()
}

// Len returns the approximate number of elements currently queued.
func (r *SPSC[T]) Len() int {
	w := r.write.Load()
	rd := r.read.Load()
	if w <= rd {
		return 0
	}
	return int(w - rd)
}

// AvailableWrite returns how many elements the producer can currently push.
func (r *SPSC[T]) AvailableWrite() int {
	used := r.Len()
	if used >= len(r.buf) {
		return 0
	}
	return len(r.buf) - used
}

// Drops returns the cumulative count of failed TryPush attempts due to a full ring.
func (r *SPSC[T]) Drops() uint64 {
	return r.drops.Load()
}

// TryPush enqueues v if space is available. If full, it increments Drops and returns false.
func (r *SPSC[T]) TryPush(v T) bool {
	w := r.write.Load()
	rd := r.read.Load()
	if w-rd >= uint64(len(r.buf)) {
		r.drops.Add(1)
		return false
	}
	r.buf[w&r.mask] = v
	r.write.Store(w + 1)
	return true
}

// PushSlice enqueues as many elements of src as fit and returns the count written.
func (r *SPSC[T]) PushSlice(src []T) int {
	if len(src) == 0 {
		return 0
	}
	w := r.write.Load()
	rd := r.read.Load()
	avail := uint64(len(r.buf)) - (w - rd)
	n := uint64(len(src))
	if n > avail {
		r.drops.Add(n - avail)
		n = avail
	}
	for i := uint64(0); i < n; i++ {
		r.buf[(w+i)&r.mask] = src[i]
	}
	r.write.Store(w + n)
	return int(n)
}

// Peek returns the oldest queued element without removing it.
func (r *SPSC[T]) Peek() (T, bool) {
	rd := r.read.Load()
	w := r.write.Load()
	if rd == w {
		var zero T
		return zero, false
	}
	return r.buf[rd&r.mask], true
}

// ConsumeOne advances the consumer cursor past one previously peeked element.
func (r *SPSC[T]) ConsumeOne() bool {
	rd := r.read.Load()
	w := r.write.Load()
	if rd == w {
		return false
	}
	var zero T
	r.buf[rd&r.mask] = zero
	r.read.Store(rd + 1)
	return true
}

// TryPop dequeues and returns the oldest element, or (zero, false) if empty.
func (r *SPSC[T]) TryPop() (T, bool) {
	rd := r.read.Load()
	w := r.write.Load()
	if rd == w {
		var zero T
		return zero, false
	}
	idx := rd & r.mask
	v := r.buf[idx]
	var zero T
	r.buf[idx] = zero
	r.read.Store(rd + 1)
	return v, true
}

// PopSlice dequeues up to len(dst) elements into dst and returns the count read.
func (r *SPSC[T]) PopSlice(dst []T) int {
	if len(dst) == 0 {
		return 0
	}
	rd := r.read.Load()
	w := r.write.Load()
	avail := w - rd
	n := uint64(len(dst))
	if n > avail {
		n = avail
	}
	var zero T
	for i := uint64(0); i < n; i++ {
		idx := (rd + i) & r.mask
		dst[i] = r.buf[idx]
		r.buf[idx] = zero
	}
	r.read.Store(rd + n)
	return int(n)
}

// Drain discards all currently queued elements from the consumer side.
func (r *SPSC[T]) Drain() int {
	n := 0
	for {
		if _, ok := r.TryPop(); !ok {
			return n
		}
		n++
	}
}

// Reset clears the ring when neither producer nor consumer is active.
func (r *SPSC[T]) Reset() {
	var zero T
	for i := range r.buf {
		r.buf[i] = zero
	}
	r.write.Store(0)
	r.read.Store(0)
	r.drops.Store(0)
}
