// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package ring

import (
	"sync"
	"sync/atomic"

	"nimbleterminal.dev/ntaudio"
)

// DefaultMergerHeapCap is the default preallocated capacity of an EventMerger's
// render-side min-heap.
const DefaultMergerHeapCap = 4096

type scheduledEvent struct {
	ev  ntaudio.Event
	seq uint64
}

func eventBefore(a, b scheduledEvent) bool {
	if a.ev.Frame != b.ev.Frame {
		return a.ev.Frame < b.ev.Frame
	}
	return a.seq < b.seq
}

// EventMerger merges fixed-size Events from multiple single-producer SPSC rings
// (e.g., MIDI sequencer, OSC router, live MIDI input ports) on the single
// audio render owner thread with zero allocations, zero locks, and zero
// head-of-line blocking when a producer schedules out-of-order future timetags
// or note durations.
//
// Control-side producer registration (AddProducer, AttachProducer, RemoveProducer)
// uses copy-on-write atomic slice replacement so the render thread never locks.
type EventMerger struct {
	mu        sync.Mutex // control-thread only: serializes producer slice updates
	producers atomic.Pointer[[]*SPSC[ntaudio.Event]]

	// Render-owner state (mutated only by Poll/PopBefore/DrainBefore on render thread,
	// or Reset on control thread when stopped):
	heap    []scheduledEvent
	nextSeq uint64
	drops   atomic.Uint64
}

// NewEventMerger creates an EventMerger with preallocated render-side heap capacity.
func NewEventMerger(heapCapacity int) *EventMerger {
	if heapCapacity <= 0 {
		heapCapacity = DefaultMergerHeapCap
	}
	m := &EventMerger{
		heap: make([]scheduledEvent, 0, heapCapacity),
	}
	empty := make([]*SPSC[ntaudio.Event], 0)
	m.producers.Store(&empty)
	return m
}

// AddProducer allocates a new SPSC Event ring, attaches it atomically to the
// merger, and returns it to the caller as its dedicated single-producer channel.
func (m *EventMerger) AddProducer(ringCapacity int) *SPSC[ntaudio.Event] {
	r := New[ntaudio.Event](ringCapacity)
	m.AttachProducer(r)
	return r
}

// AttachProducer atomically registers an existing SPSC Event ring with the merger.
func (m *EventMerger) AttachProducer(r *SPSC[ntaudio.Event]) {
	if r == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	cur := *m.producers.Load()
	for _, existing := range cur {
		if existing == r {
			return
		}
	}
	next := make([]*SPSC[ntaudio.Event], len(cur)+1)
	copy(next, cur)
	next[len(cur)] = r
	m.producers.Store(&next)
}

// RemoveProducer atomically detaches r from the merger.
func (m *EventMerger) RemoveProducer(r *SPSC[ntaudio.Event]) {
	if r == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	cur := *m.producers.Load()
	idx := -1
	for i, existing := range cur {
		if existing == r {
			idx = i
			break
		}
	}
	if idx < 0 {
		return
	}
	next := make([]*SPSC[ntaudio.Event], 0, len(cur)-1)
	next = append(next, cur[:idx]...)
	next = append(next, cur[idx+1:]...)
	m.producers.Store(&next)
}

// Drops returns the cumulative count of events dropped across attached SPSC
// rings plus any render-heap capacity overflows.
func (m *EventMerger) Drops() uint64 {
	total := m.drops.Load()
	if ptr := m.producers.Load(); ptr != nil {
		for _, r := range *ptr {
			total += r.Drops()
		}
	}
	return total
}

// Poll drains newly arrived events from all attached SPSC rings into the
// preallocated render-side min-heap. Must be called only on the single render
// owner thread. Allocates zero heap memory.
func (m *EventMerger) Poll() {
	ptr := m.producers.Load()
	if ptr == nil {
		return
	}
	rings := *ptr
	for i := 0; i < len(rings); i++ {
		r := rings[i]
		for {
			ev, ok := r.TryPop()
			if !ok {
				break
			}
			m.pushHeap(ev)
		}
	}
}

// Peek returns the earliest queued Event without removing it.
func (m *EventMerger) Peek() (ntaudio.Event, bool) {
	if len(m.heap) == 0 {
		return ntaudio.Event{}, false
	}
	return m.heap[0].ev, true
}

// PopBefore pops and returns the earliest Event if its Frame is strictly less
// than limitFrame. Must be called only on the single render owner thread.
func (m *EventMerger) PopBefore(limitFrame uint64) (ntaudio.Event, bool) {
	if len(m.heap) == 0 || m.heap[0].ev.Frame >= limitFrame {
		return ntaudio.Event{}, false
	}
	top := m.heap[0].ev
	last := len(m.heap) - 1
	m.heap[0] = m.heap[last]
	m.heap[last] = scheduledEvent{}
	m.heap = m.heap[:last]
	if len(m.heap) > 1 {
		m.siftDown(0)
	}
	return top, true
}

// Reset clears the merger heap and drains all attached SPSC rings from the
// consumer side before starting a new render session (safe even if live
// producers such as OSC or MIDI callbacks are concurrently calling TryPush).
func (m *EventMerger) Reset() {
	clear(m.heap)
	m.heap = m.heap[:0]
	m.nextSeq = 0
	m.drops.Store(0)
	if ptr := m.producers.Load(); ptr != nil {
		for _, r := range *ptr {
			r.Drain()
		}
	}
}

func (m *EventMerger) pushHeap(ev ntaudio.Event) {
	if len(m.heap) >= cap(m.heap) {
		m.drops.Add(1)
		return
	}
	m.nextSeq++
	item := scheduledEvent{ev: ev, seq: m.nextSeq}
	idx := len(m.heap)
	m.heap = append(m.heap, item)
	for idx > 0 {
		parent := (idx - 1) / 2
		if !eventBefore(m.heap[idx], m.heap[parent]) {
			break
		}
		m.heap[idx], m.heap[parent] = m.heap[parent], m.heap[idx]
		idx = parent
	}
}

func (m *EventMerger) siftDown(idx int) {
	n := len(m.heap)
	for {
		left := 2*idx + 1
		if left >= n {
			return
		}
		smallest := left
		if right := left + 1; right < n && eventBefore(m.heap[right], m.heap[left]) {
			smallest = right
		}
		if !eventBefore(m.heap[smallest], m.heap[idx]) {
			return
		}
		m.heap[idx], m.heap[smallest] = m.heap[smallest], m.heap[idx]
		idx = smallest
	}
}
