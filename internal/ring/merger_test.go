// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package ring

import (
	"testing"

	"nimbleterminal.dev/ntaudio"
)

func TestEventMergerOutOfOrderAndZeroAlloc(t *testing.T) {
	m := NewEventMerger(128)
	p1 := m.AddProducer(64)
	p2 := m.AddProducer(64)

	// Producer 1 pushes a note-on at frame 100 and its scheduled note-off at frame 5000,
	// then later pushes an immediate note-on at frame 200 (out of FIFO order).
	p1.TryPush(ntaudio.NoteOnEvent(100, 0, 0, 60, 100))
	p1.TryPush(ntaudio.NoteOffEvent(5000, 0, 0, 60, 0))
	p1.TryPush(ntaudio.NoteOnEvent(200, 0, 0, 64, 100))

	// Producer 2 pushes events at frames 150 and 200 (tie-broken deterministically by arrival).
	p2.TryPush(ntaudio.CCEvent(150, 0, 0, ntaudio.CCSustainPedal, 127))
	p2.TryPush(ntaudio.NoteOnEvent(200, 0, 0, 67, 90))

	m.Poll()

	wantFrames := []uint64{100, 150, 200, 200}
	wantKeys := []uint8{60, ntaudio.CCSustainPedal, 64, 67}
	for i := range wantFrames {
		ev, ok := m.PopBefore(1000)
		if !ok {
			t.Fatalf("step %d: expected event before frame 1000", i)
		}
		if ev.Frame != wantFrames[i] || ev.A != wantKeys[i] {
			t.Fatalf("step %d: got (frame=%d, A=%d), want (frame=%d, A=%d)", i, ev.Frame, ev.A, wantFrames[i], wantKeys[i])
		}
	}
	if _, ok := m.PopBefore(1000); ok {
		t.Fatal("expected frame-5000 NoteOff to remain scheduled until >= 5001")
	}
	ev, ok := m.PopBefore(5001)
	if !ok || ev.Kind != ntaudio.EventNoteOff || ev.Frame != 5000 {
		t.Fatalf("expected frame-5000 NoteOff, got (%+v, %v)", ev, ok)
	}

	// Verify zero heap allocations on the Poll + PopBefore render path.
	allocs := testing.AllocsPerRun(200, func() {
		p1.TryPush(ntaudio.NoteOnEvent(300, 0, 0, 60, 100))
		p2.TryPush(ntaudio.NoteOffEvent(250, 0, 0, 60, 0))
		m.Poll()
		for {
			if _, ok := m.PopBefore(1000); !ok {
				break
			}
		}
	})
	if allocs != 0 {
		t.Fatalf("EventMerger Poll+PopBefore allocated %.2f objects/op; want 0", allocs)
	}

	m.RemoveProducer(p2)
	p2.TryPush(ntaudio.NoteOnEvent(10, 0, 0, 72, 100))
	m.Poll()
	if _, ok := m.Peek(); ok {
		t.Fatal("detached producer should no longer feed merger")
	}
}
