// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

// Package inst defines the surface-neutral Instrument synthesis contract and
// atomic swap helper used by the ntaudio engine.
package inst

import (
	"sync/atomic"

	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/internal/ring"
)

// Instrument synthesizes stereo float32 audio at SampleRate() Hz and consumes
// render-side Events.
//
// Handle, Render, and SampleRate are real-time render-path methods: they MUST
// perform zero allocations, zero locks, zero syscalls, and zero blocking.
//
// Reset is a control-thread lifecycle method that restores exact deterministic
// power-on state before starting or restarting a session; on the real-time
// render thread, silence/reset is performed via EventAllSoundOff and
// EventResetControllers passed to Handle.
type Instrument interface {
	Handle(e ntaudio.Event)
	Render(left, right []float32)
	SampleRate() int
	Reset() // control-thread only: full power-on voice, controller, and FX reset
}

// ChannelStateTransfer may be implemented by an Instrument to copy all 16 MIDI
// channels' active program, bank, controller, pitch-bend, channel-pressure, and
// RPN state into a newly hot-swapped Instrument on the render thread with zero
// heap allocations.
type ChannelStateTransfer interface {
	TransferChannelStateTo(dst Instrument)
}

// RenderBlockFromRing renders frames [blockStart, blockStart+len(left)) from inst
// while draining events from events aligned to the global 64-frame
// (SynthBlockFrames) synthesis grid starting at frames 0, 64, 128, and so on. Event timing is
// independent of callback size when the full cell's events are queued before
// its first sample. The live engine delivers sequencer events through each
// callback, so splitting a cell can delay events in its tail.
//
// Preconditions: len(left) == len(right). Allocates zero heap memory.
func RenderBlockFromRing(inst Instrument, blockStart uint64, events *ring.SPSC[ntaudio.Event], left, right []float32) {
	n := len(left)
	if len(right) < n {
		n = len(right)
	}
	if n == 0 {
		return
	}
	if inst == nil {
		clear(left[:n])
		clear(right[:n])
		if events != nil {
			blockEnd := blockStart + uint64(n)
			for {
				ev, ok := events.Peek()
				if !ok || ev.Frame >= blockEnd {
					break
				}
				events.ConsumeOne()
			}
		}
		return
	}

	for off := 0; off < n; {
		curFrame := blockStart + uint64(off)
		gridEnd := ((curFrame / ntaudio.SynthBlockFrames) + 1) * ntaudio.SynthBlockFrames
		remInGrid := int(gridEnd - curFrame)
		subLen := n - off
		if subLen > remInGrid {
			subLen = remInGrid
		}
		if events != nil {
			for {
				ev, ok := events.Peek()
				if !ok || ev.Frame >= gridEnd {
					break
				}
				events.ConsumeOne()
				inst.Handle(ev)
			}
		}
		inst.Render(left[off:off+subLen], right[off:off+subLen])
		off += subLen
	}
}

// RenderBlockFromRingAndMerger renders frames [blockStart, blockStart+len(left))
// while merging sequenced events from events and live/scheduled events from live
// in deterministic frame order on the global 64-frame synthesis grid.
// Allocates zero heap memory.
func RenderBlockFromRingAndMerger(inst Instrument, blockStart uint64, events *ring.SPSC[ntaudio.Event], live *ring.EventMerger, left, right []float32) {
	if live == nil {
		RenderBlockFromRing(inst, blockStart, events, left, right)
		return
	}
	live.Poll()
	n := len(left)
	if len(right) < n {
		n = len(right)
	}
	if n == 0 {
		return
	}
	if inst == nil {
		clear(left[:n])
		clear(right[:n])
		blockEnd := blockStart + uint64(n)
		if events != nil {
			for {
				ev, ok := events.Peek()
				if !ok || ev.Frame >= blockEnd {
					break
				}
				events.ConsumeOne()
			}
		}
		for {
			if _, ok := live.PopBefore(blockEnd); !ok {
				break
			}
		}
		return
	}

	for off := 0; off < n; {
		curFrame := blockStart + uint64(off)
		gridEnd := ((curFrame / ntaudio.SynthBlockFrames) + 1) * ntaudio.SynthBlockFrames
		remInGrid := int(gridEnd - curFrame)
		subLen := n - off
		if subLen > remInGrid {
			subLen = remInGrid
		}
		for {
			var seqEv, liveEv ntaudio.Event
			hasSeq := false
			if events != nil {
				if ev, ok := events.Peek(); ok && ev.Frame < gridEnd {
					seqEv = ev
					hasSeq = true
				}
			}
			hasLive := false
			if ev, ok := live.Peek(); ok && ev.Frame < gridEnd {
				liveEv = ev
				hasLive = true
			}
			if !hasSeq && !hasLive {
				break
			}
			if hasSeq && (!hasLive || seqEv.Frame <= liveEv.Frame) {
				events.ConsumeOne()
				inst.Handle(seqEv)
			} else {
				ev, _ := live.PopBefore(gridEnd)
				inst.Handle(ev)
			}
		}
		inst.Render(left[off:off+subLen], right[off:off+subLen])
		off += subLen
	}
}

type slotHolder struct {
	inst Instrument
}

// AtomicSlot holds a live Instrument pointer that can be swapped atomically
// from a control/loader goroutine without blocking or locking the render path.
type AtomicSlot struct {
	ptr atomic.Pointer[slotHolder]
}

// NewAtomicSlot returns an AtomicSlot initialized with initial (may be nil).
func NewAtomicSlot(initial Instrument) *AtomicSlot {
	s := &AtomicSlot{}
	if initial != nil {
		s.Swap(initial)
	}
	return s
}

// Swap atomically replaces the active Instrument and returns the previous one
// so the caller can release it off the render path.
func (s *AtomicSlot) Swap(next Instrument) Instrument {
	var h *slotHolder
	if next != nil {
		h = &slotHolder{inst: next}
	}
	prev := s.ptr.Swap(h)
	if prev == nil {
		return nil
	}
	return prev.inst
}

// Load returns the currently active Instrument (or nil).
func (s *AtomicSlot) Load() Instrument {
	h := s.ptr.Load()
	if h == nil {
		return nil
	}
	return h.inst
}

// RenderBlockFromRing renders using the currently swapped-in Instrument (or
// silence if nil) with zero heap allocations.
func (s *AtomicSlot) RenderBlockFromRing(blockStart uint64, events *ring.SPSC[ntaudio.Event], left, right []float32) {
	RenderBlockFromRing(s.Load(), blockStart, events, left, right)
}
