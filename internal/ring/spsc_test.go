// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package ring

import (
	"math/rand/v2"
	"runtime"
	"sync"
	"testing"

	"nimbleterminal.dev/ntaudio"
)

func TestSPSCPowerOfTwoAndZeroAlloc(t *testing.T) {
	r := New[ntaudio.Event](100)
	if r.Cap() != 128 {
		t.Fatalf("Cap = %d, want 128", r.Cap())
	}

	ev := ntaudio.NoteOnEvent(42, 1, 0, 60, 100)
	allocs := testing.AllocsPerRun(1000, func() {
		if !r.TryPush(ev) {
			t.Fatal("unexpected full")
		}
		p, ok := r.Peek()
		if !ok || p != ev {
			t.Fatal("peek mismatch")
		}
		if !r.ConsumeOne() {
			t.Fatal("consume failed")
		}
	})
	if allocs != 0 {
		t.Fatalf("SPSC TryPush/Peek/ConsumeOne allocs = %v, want 0", allocs)
	}
}

func TestSPSCConcurrentPropertyNoLossOrDuplication(t *testing.T) {
	const total = 100_000
	r := New[ntaudio.Event](64)

	var wg sync.WaitGroup
	wg.Add(2)

	// Producer with randomized burst pacing
	go func() {
		defer wg.Done()
		rng := rand.New(rand.NewPCG(1, 2))
		batch := make([]ntaudio.Event, 16)
		sent := uint64(0)
		for sent < total {
			if rng.IntN(2) == 0 {
				ev := ntaudio.NoteOnEvent(sent, 1, uint8(sent&0x0F), uint8(sent&0x7F), 100)
				if r.TryPush(ev) {
					sent++
				} else {
					runtime.Gosched()
				}
			} else {
				n := 1 + rng.IntN(len(batch))
				if uint64(n) > total-sent {
					n = int(total - sent)
				}
				for i := 0; i < n; i++ {
					batch[i] = ntaudio.NoteOnEvent(sent+uint64(i), 1, uint8((sent+uint64(i))&0x0F), uint8((sent+uint64(i))&0x7F), 100)
				}
				wrote := r.PushSlice(batch[:n])
				sent += uint64(wrote)
				if wrote == 0 {
					runtime.Gosched()
				}
			}
		}
	}()

	// Consumer verifying strict monotonic sequence without loss or duplication
	var errOut error
	go func() {
		defer wg.Done()
		rng := rand.New(rand.NewPCG(3, 4))
		batch := make([]ntaudio.Event, 16)
		expect := uint64(0)
		for expect < total {
			switch rng.IntN(3) {
			case 0:
				ev, ok := r.TryPop()
				if !ok {
					runtime.Gosched()
					continue
				}
				if ev.Frame != expect {
					errOut = errMismatch(expect, ev.Frame)
					return
				}
				expect++
			case 1:
				ev, ok := r.Peek()
				if !ok {
					runtime.Gosched()
					continue
				}
				if ev.Frame != expect {
					errOut = errMismatch(expect, ev.Frame)
					return
				}
				r.ConsumeOne()
				expect++
			default:
				n := r.PopSlice(batch[:1+rng.IntN(len(batch))])
				if n == 0 {
					runtime.Gosched()
					continue
				}
				for i := 0; i < n; i++ {
					if batch[i].Frame != expect {
						errOut = errMismatch(expect, batch[i].Frame)
						return
					}
					expect++
				}
			}
		}
	}()

	wg.Wait()
	if errOut != nil {
		t.Fatal(errOut)
	}
}

type seqMismatchError struct {
	want, got uint64
}

func (e seqMismatchError) Error() string {
	return "ring sequence mismatch"
}

func errMismatch(want, got uint64) error {
	return seqMismatchError{want: want, got: got}
}
