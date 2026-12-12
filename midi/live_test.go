// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package midi

import (
	"bytes"
	"errors"
	"sync"
	"testing"

	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/internal/ring"
)

func TestLiveMIDIParseEncodeHotPlugAndDisconnect(t *testing.T) {
	drv := NewLoopbackDriver()
	defer drv.Close()

	var hotPlugEvents int
	var latestIns []PortInfo
	drv.OnPortChange(func(ins, _ []PortInfo) {
		hotPlugEvents++
		latestIns = ins
	})

	drv.Plug(PortInfo{ID: "yamaha-1", Name: "Yamaha Digital Piano", Manufacturer: "Yamaha"})
	if hotPlugEvents != 1 || len(latestIns) != 1 {
		t.Fatalf("expected 1 hot-plug event with 1 port, got %d (%+v)", hotPlugEvents, latestIns)
	}

	clk := ntaudio.NewVirtualClock(48000)
	clk.Advance(1000)
	evRing := ring.New[ntaudio.Event](64)
	var gotSysEx []byte

	inPort, err := drv.OpenInput("yamaha-1", 3, InputRingHandler(clk, 128, evRing, func(sx []byte) {
		gotSysEx = bytes.Clone(sx)
	}))
	if err != nil {
		t.Fatalf("OpenInput: %v", err)
	}
	defer inPort.Close()

	outPort, err := drv.OpenOutput("yamaha-1")
	if err != nil {
		t.Fatalf("OpenOutput: %v", err)
	}
	defer outPort.Close()

	// Inject NoteOn, NoteOn(vel=0 -> NoteOff), Sustain CC64, PitchBend, and XG SysEx:
	drv.InjectRaw("yamaha-1", []byte{0x90, 60, 100}, 0)
	drv.InjectRaw("yamaha-1", []byte{0x90, 60, 0}, 0)
	drv.InjectRaw("yamaha-1", []byte{0xB0, 64, 127}, 0)
	drv.InjectRaw("yamaha-1", []byte{0xE0, 0x00, 0x40}, 0)
	drv.InjectRaw("yamaha-1", []byte{0xF0, 0x43, 0x10, 0x4C, 0x00, 0x00, 0x7E, 0x00, 0xF7}, 0)

	ev1, ok := evRing.TryPop()
	if !ok || ev1.Kind != ntaudio.EventNoteOn || ev1.Frame != 1128 || ev1.Target != 3 || ev1.A != 60 {
		t.Fatalf("unexpected ev1: %+v", ev1)
	}
	ev2, ok := evRing.TryPop()
	if !ok || ev2.Kind != ntaudio.EventNoteOff || ev2.A != 60 {
		t.Fatalf("expected vel=0 normalized to EventNoteOff, got %+v", ev2)
	}
	ev3, ok := evRing.TryPop()
	if !ok || ev3.Kind != ntaudio.EventCC || ev3.A != 64 || ev3.B != 127 {
		t.Fatalf("unexpected CC64: %+v", ev3)
	}
	ev4, ok := evRing.TryPop()
	if !ok || ev4.Kind != ntaudio.EventPitchBend || ev4.PitchBendRaw14() != 8192 {
		t.Fatalf("unexpected PitchBend: %+v", ev4)
	}
	ev5, ok := evRing.TryPop()
	if !ok || ev5.Kind != ntaudio.EventSystemReset || len(gotSysEx) != 7 {
		t.Fatalf("expected XG reset SysEx -> SystemReset + 7-byte payload, got ev=%+v sysex=%x", ev5, gotSysEx)
	}

	// Test MIDI Out (NoteOn + Banked Program + SysEx):
	if err := outPort.Send(ntaudio.NoteOnEvent(0, 0, 0, 64, 90)); err != nil {
		t.Fatalf("outPort.Send NoteOn: %v", err)
	}
	if err := outPort.Send(ntaudio.ProgramBankEvent(0, 0, 0, 0, 1, 5)); err != nil {
		t.Fatalf("outPort.Send ProgramBank: %v", err)
	}
	if err := outPort.SendSysEx([]byte{0x7E, 0x7F, 0x09, 0x01}); err != nil {
		t.Fatalf("outPort.SendSysEx: %v", err)
	}
	pkts := drv.SentPackets("yamaha-1")
	if len(pkts) != 5 {
		t.Fatalf("got %d sent packets, want 5: %x", len(pkts), pkts)
	}

	// Simulate hot-unplug: driver survives disconnect and returns ErrPortClosed on writes.
	drv.Unplug("yamaha-1")
	if hotPlugEvents != 2 || len(latestIns) != 0 {
		t.Fatalf("expected hot-unplug callback with 0 ports, got %d (%+v)", hotPlugEvents, latestIns)
	}
	if err := outPort.Send(ntaudio.NoteOnEvent(0, 0, 0, 60, 100)); !errors.Is(err, ErrPortClosed) {
		t.Fatalf("expected ErrPortClosed after hot-unplug, got %v", err)
	}
}

func TestMatchPortIndexExactBeforeSubstringAndRejectEmpty(t *testing.T) {
	ports := []PortInfo{
		{ID: "in:0:IAC Driver Bus 1", Name: "IAC Driver Bus 1"},
		{ID: "in:1:Keystation", Name: "Keystation"},
		{ID: "in:2:Bus", Name: "Bus"},
	}
	nums := []int{0, 1, 2}

	// Empty / whitespace query must NOT match port 0:
	if idx, ok := MatchPortIndex(ports, nums, ""); ok || idx != -1 {
		t.Fatalf("empty query matched (%d, %v), want (-1, false)", idx, ok)
	}
	if idx, ok := MatchPortIndex(ports, nums, "   "); ok || idx != -1 {
		t.Fatalf("whitespace query matched (%d, %v), want (-1, false)", idx, ok)
	}

	// Port number "1" must open port 1 ("Keystation"), NOT "IAC Driver Bus 1" at index 0:
	if idx, ok := MatchPortIndex(ports, nums, "1"); !ok || idx != 1 {
		t.Fatalf("query '1' matched (%d, %v), want (1, true)", idx, ok)
	}

	// Exact name "Bus" must open port 2 ("Bus"), NOT substring "IAC Driver Bus 1" at index 0:
	if idx, ok := MatchPortIndex(ports, nums, "Bus"); !ok || idx != 2 {
		t.Fatalf("query 'Bus' matched (%d, %v), want (2, true)", idx, ok)
	}

	// Exact ID must match directly:
	if idx, ok := MatchPortIndex(ports, nums, "in:0:IAC Driver Bus 1"); !ok || idx != 0 {
		t.Fatalf("exact ID matched (%d, %v), want (0, true)", idx, ok)
	}

	// Substring fallback still works when no exact ID/Name/Number matches:
	if idx, ok := MatchPortIndex(ports, nums, "driver"); !ok || idx != 0 {
		t.Fatalf("substring 'driver' matched (%d, %v), want (0, true)", idx, ok)
	}

	// LoopbackDriver rejects empty query and supports concurrent shared InputRingHandler:
	drv := NewLoopbackDriver()
	defer drv.Close()
	drv.Plug(ports[0])
	drv.Plug(ports[1])
	if _, err := drv.OpenInput("", 1, nil); !errors.Is(err, ErrPortNotFound) {
		t.Fatalf("expected ErrPortNotFound for empty OpenInput query, got %v", err)
	}
	p1, err := drv.OpenInput("1", 1, nil)
	if err != nil || p1.Info().Name != "Keystation" {
		t.Fatalf("expected LoopbackDriver.OpenInput('1') -> Keystation, got info=%+v err=%v", p1, err)
	}
	_ = p1.Close()

	// Concurrent multi-port InputRingHandler pushes must be race-free and lose zero events:
	clk := ntaudio.NewVirtualClock(48000)
	evRing := ring.New[ntaudio.Event](1024)
	sharedHandler := InputRingHandler(clk, 128, evRing, nil)
	var wg sync.WaitGroup
	wg.Add(4)
	for g := 0; g < 4; g++ {
		go func(ch uint8) {
			defer wg.Done()
			for i := 0; i < 64; i++ {
				sharedHandler(ntaudio.NoteOnEvent(0, 1, ch, uint8(60+(i%12)), 100), nil)
			}
		}(uint8(g))
	}
	wg.Wait()
	count := 0
	for {
		if _, ok := evRing.TryPop(); !ok {
			break
		}
		count++
	}
	if count != 256 {
		t.Fatalf("shared InputRingHandler delivered %d events, want 256", count)
	}

	// Strict SysEx framing (requires trailing F7 and 7-bit data) & 16-channel reset fan-out:
	if _, _, ok := ParseLiveBytes([]byte{0xF0, 0x7E, 0x7F, 0x09, 0x01}, 0, 0); ok {
		t.Fatal("ParseLiveBytes accepted truncated SysEx without trailing 0xF7")
	}
	if _, _, ok := ParseLiveBytes([]byte{0xF0, 0x7E, 0x90, 0xF7}, 0, 0); ok {
		t.Fatal("ParseLiveBytes accepted SysEx containing status byte >= 0x80")
	}
	outPort, err := drv.OpenOutput("1")
	if err != nil {
		t.Fatal(err)
	}
	if err := outPort.Send(ntaudio.AllNotesOffEvent(0, 0, 0, true)); err != nil {
		t.Fatal(err)
	}
	sent := drv.SentPackets(ports[1].ID)
	if len(sent) != 16 {
		t.Fatalf("AllNotesOff(allChannels=true) emitted %d MIDI messages, want 16", len(sent))
	}
}
