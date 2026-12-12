// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package ntaudio

import (
	"go/parser"
	"go/token"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestEventLayoutAndNoPointers(t *testing.T) {
	rt := reflect.TypeFor[Event]()
	if rt.Size() != EventWireBytes {
		t.Fatalf("sizeof(Event) = %d, want %d", rt.Size(), EventWireBytes)
	}
	for i := 0; i < rt.NumField(); i++ {
		f := rt.Field(i)
		switch f.Type.Kind() {
		case reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Float32:
		default:
			t.Fatalf("Event field %s has kind %s; Event must remain flat and pointer-free", f.Name, f.Type.Kind())
		}
	}
}

func TestEventWireRoundTripAndZeroAlloc(t *testing.T) {
	events := []Event{
		NoteOnEvent(0, 1, 0, 60, 100),
		NoteOnEvent(480, 1, 0, 60, 0), // normalized to NoteOff
		NoteOffEvent(960, 1, 0, 64, 42),
		CCEvent(1024, 2, 3, CCSustainPedal, 127),
		PitchBendEvent(2048, 1, 0, 12288),
		ProgramEvent(4096, 1, 2, 5),
		ChannelPressureEvent(8192, 1, 0, 99),
		PolyPressureEvent(8200, 1, 0, 60, 88),
		ParamEvent(16384, 7, 42, -0.75),
		AllNotesOffEvent(32768, 0, 0, true),
		AllSoundOffEvent(32769, 0, 5, false),
		ResetControllersEvent(32770, 0, 0, true),
		SystemResetEvent(32771, 0),
	}
	if events[1].Kind != EventNoteOff {
		t.Fatalf("NoteOn(vel=0) kind = %v, want EventNoteOff", events[1].Kind)
	}

	var raw [EventWireBytes]byte
	for i, want := range events {
		want.PutWire(raw[:])
		got, err := DecodeEvent(raw[:])
		if err != nil {
			t.Fatalf("DecodeEvent[%d]: %v", i, err)
		}
		if got != want {
			t.Fatalf("round-trip[%d]: got %+v, want %+v", i, got, want)
		}
	}

	// Non-finite float scrubbing on wire decode
	nanEv := ParamEvent(100, 1, 9, float32(math.NaN()))
	nanEv.PutWire(raw[:])
	gotNaN, err := DecodeEvent(raw[:])
	if err != nil {
		t.Fatal(err)
	}
	if gotNaN.Value != 0 {
		t.Fatalf("expected NaN scrubbed to 0, got %v", gotNaN.Value)
	}

	// Stream batch encode/decode
	stream := EncodeEvents(nil, events)
	if len(stream) != len(events)*EventWireBytes {
		t.Fatalf("stream len = %d, want %d", len(stream), len(events)*EventWireBytes)
	}
	dst := make([]Event, len(events))
	decoded, err := DecodeEventsInto(dst[:0], stream, 100)
	if err != nil {
		t.Fatal(err)
	}
	for i := range events {
		if decoded[i] != events[i] {
			t.Fatalf("batch[%d]: got %+v, want %+v", i, decoded[i], events[i])
		}
	}
	if _, err := DecodeEventsInto(nil, stream[:len(stream)-1], 100); err != ErrInvalidEventStreamLength {
		t.Fatalf("expected ErrInvalidEventStreamLength, got %v", err)
	}

	ev := events[4]
	if ev.PitchBendRaw14() != 12288 {
		t.Fatalf("PitchBendRaw14 = %d, want 12288", ev.PitchBendRaw14())
	}

	allocs := testing.AllocsPerRun(1000, func() {
		ev.PutWire(raw[:])
		_, _ = DecodeEvent(raw[:])
	})
	if allocs != 0 {
		t.Fatalf("PutWire+DecodeEvent allocs = %v, want 0", allocs)
	}
}

func TestVirtualClockAndFrameMath(t *testing.T) {
	clk := NewVirtualClock(SampleRate)
	clk.SetLatencyFrames(960) // 20 ms
	if clk.AudibleFrame() != 0 {
		t.Fatalf("initial AudibleFrame = %d, want 0", clk.AudibleFrame())
	}
	clk.Advance(48000) // 1.0 s
	if clk.Now() != time.Second {
		t.Fatalf("Now = %v, want 1s", clk.Now())
	}
	if clk.AudibleNow() != 980*time.Millisecond {
		t.Fatalf("AudibleNow = %v, want 980ms", clk.AudibleNow())
	}

	// Multi-hour frame conversion overflow check (100 hours @ 48 kHz)
	tenHoursFrames := uint64(SampleRate) * 3600 * 100
	dur := FramesToDuration(tenHoursFrames, SampleRate)
	if dur != 100*time.Hour {
		t.Fatalf("100h FramesToDuration = %v, want 100h", dur)
	}
	if back := DurationToFrames(dur, SampleRate); back != tenHoursFrames {
		t.Fatalf("100h DurationToFrames = %d, want %d", back, tenHoursFrames)
	}

	// Pass 4 Nit 4 regression: FramesToDuration must saturate at math.MaxInt64 instead of wrapping uint64.
	if sat := FramesToDuration(math.MaxUint64, SampleRate); sat != time.Duration(math.MaxInt64) {
		t.Fatalf("FramesToDuration(MaxUint64) = %v, want MaxInt64", sat)
	}
}

func TestTransportZeroAllocAndLoopPosition(t *testing.T) {
	tr := NewTransport(SampleRate)
	snap := TransportSnapshot{
		Playing:     true,
		AnchorFrame: 48000,
		AnchorPos:   2 * time.Second,
		LoopStart:   1 * time.Second,
		LoopEnd:     5 * time.Second,
		LoopEnabled: true,
		Rate:        1.0,
		SampleRate:  SampleRate,
	}
	allocs := testing.AllocsPerRun(1000, func() {
		tr.Publish(snap)
		_ = tr.Snapshot()
	})
	if allocs != 0 {
		t.Fatalf("Transport Publish+Snapshot allocs = %v, want 0", allocs)
	}
	// 4 seconds after anchorPos=2s reaches 6s -> wraps inside [1s, 5s) to 2s
	gotPos := tr.Snapshot().PositionAtFrame(48000 + 4*48000)
	if gotPos != 2*time.Second {
		t.Fatalf("loop wrapped PositionAtFrame = %v, want 2s", gotPos)
	}
}

func FuzzDecodeEvent(f *testing.F) {
	var seed [EventWireBytes]byte
	NoteOnEvent(12345, 2, 0, 60, 100).PutWire(seed[:])
	f.Add(seed[:])
	f.Add([]byte{0, 1, 2})
	f.Fuzz(func(t *testing.T, data []byte) {
		ev, err := DecodeEvent(data)
		if len(data) < EventWireBytes {
			if err == nil {
				t.Fatalf("expected error on short input len=%d", len(data))
			}
			return
		}
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if math.IsNaN(float64(ev.Value)) || math.IsInf(float64(ev.Value), 0) {
			t.Fatalf("non-finite Value survived DecodeEvent: %v", ev.Value)
		}
		var out [EventWireBytes]byte
		ev.PutWire(out[:])
		ev2, err := DecodeEvent(out[:])
		if err != nil || ev2 != ev {
			t.Fatalf("re-decode mismatch: %+v vs %+v (err=%v)", ev2, ev, err)
		}
	})
}

func FuzzDecodeEventsInto(f *testing.F) {
	var two [EventWireBytes * 2]byte
	NoteOnEvent(100, 1, 0, 60, 110).PutWire(two[:EventWireBytes])
	ParamEvent(200, 2, ParamGain, 0.5).PutWire(two[EventWireBytes:])
	f.Add(two[:], 8)
	f.Add([]byte{}, 0)
	f.Add([]byte{1, 2, 3, 4, 5}, 4)

	f.Fuzz(func(t *testing.T, data []byte, maxEvents int) {
		if len(data) > 4096 {
			data = data[:4096]
		}
		if maxEvents < -2 {
			maxEvents = -2
		} else if maxEvents > 128 {
			maxEvents = 128
		}
		var prealloc [4]Event
		evs, err := DecodeEventsInto(prealloc[:0], data, maxEvents)
		if len(data)%EventWireBytes != 0 {
			if err == nil {
				t.Fatalf("expected error on misaligned stream len=%d", len(data))
			}
			return
		}
		wantCount := len(data) / EventWireBytes
		if maxEvents > 0 && wantCount > maxEvents {
			if err == nil {
				t.Fatalf("expected error when count %d > maxEvents %d", wantCount, maxEvents)
			}
			return
		}
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(evs) != wantCount {
			t.Fatalf("decoded %d events, want %d", len(evs), wantCount)
		}
		for i, ev := range evs {
			if math.IsNaN(float64(ev.Value)) || math.IsInf(float64(ev.Value), 0) {
				t.Fatalf("event %d retained non-finite Value %v", i, ev.Value)
			}
		}
		reencoded := EncodeEvents(nil, evs)
		evs2, err := DecodeEventsInto(nil, reencoded, maxEvents)
		if err != nil || len(evs2) != len(evs) {
			t.Fatalf("round-trip failed: len=%d->%d err=%v", len(evs), len(evs2), err)
		}
		for i := range evs {
			if evs2[i] != evs[i] {
				t.Fatalf("round-trip event %d mismatch: %+v vs %+v", i, evs2[i], evs[i])
			}
		}
	})
}

func TestClampRateFaderMinimum(t *testing.T) {
	for _, rate := range []float64{0, -1, math.Inf(-1)} {
		if got := ClampRate(rate); got != MinTransportRate {
			t.Errorf("ClampRate(%v) = %v, want %v", rate, got, MinTransportRate)
		}
	}
}

func TestStoredTransportRateAndPositionEval(t *testing.T) {
	cases := []struct {
		rate    float64
		want    float64
		wantPos time.Duration
	}{
		{0, 1, time.Second},
		{-2, 1, time.Second},
		{math.NaN(), 1, time.Second},
		{0.01, MinTransportRate, 125 * time.Millisecond},
		{100, MaxTransportRate, 8 * time.Second},
	}
	for _, tc := range cases {
		if got := StoredTransportRate(tc.rate); got != tc.want {
			t.Errorf("StoredTransportRate(%v) = %v, want %v", tc.rate, got, tc.want)
		}
		snap := TransportSnapshot{
			SampleRate:   48000,
			SegmentCount: 1,
			Segments: [MaxTransportSegments]TransportSegment{
				{Playing: true, Rate: tc.rate, SeekEpoch: 1},
			},
		}
		if got := snap.PositionAtFrame(48000); got != tc.wantPos {
			t.Errorf("PositionAtFrame(48000) at stored rate %v = %v, want %v", tc.rate, got, tc.wantPos)
		}
	}
}

func TestCorePackagesDomainIsolationAndModuleConsistency(t *testing.T) {
	coreDirs := []string{
		".",
		"midi",
		"osc",
		"osc/udp",
		"osc/ws",
		"seq",
		"inst",
		"inst/sf2",
		"source/pcm",
		"source/mediabox",
		"input",
		"engine",
		"engine/spatial",
		"scene",
		"internal/ring",
	}
	fset := token.NewFileSet()
	for _, dir := range coreDirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("ReadDir(%q): %v", dir, err)
		}
		for _, ent := range entries {
			if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".go") || strings.HasSuffix(ent.Name(), "_test.go") {
				continue
			}
			full := filepath.Join(dir, ent.Name())
			f, err := parser.ParseFile(fset, full, nil, parser.ImportsOnly)
			if err != nil {
				t.Fatalf("ParseFile(%q): %v", full, err)
			}
			for _, imp := range f.Imports {
				p := strings.Trim(imp.Path.Value, `"`)
				isNtMediaboxWire := p == "nimbleterminal.dev/ntmediabox/pkg/mediabox"
				if p == "C" ||
					p == "unsafe" ||
					p == "nimbleterminal.dev/ntaudio/output" ||
					strings.Contains(p, "/output/") ||
					strings.Contains(p, "/input/") ||
					strings.Contains(p, "/midi/rtmidi") ||
					strings.Contains(p, "/midi/webmidi") ||
					strings.Contains(p, "booba") ||
					strings.Contains(p, "nt3d") ||
					strings.Contains(p, "nebula") ||
					strings.Contains(p, "ntconfine") ||
					(strings.Contains(p, "ntmediabox") && !isNtMediaboxWire) {
					t.Fatalf("core file %s imports forbidden package %q", full, p)
				}
			}
		}
	}

	// Output packages must never import core input or input/* capture backends:
	outputDirs := []string{
		"output",
		"output/offline",
		"output/miniaudio",
		"output/apple",
		"output/webaudio",
		"output/internal/pump",
	}
	for _, dir := range outputDirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("ReadDir(%q): %v", dir, err)
		}
		for _, ent := range entries {
			if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".go") || strings.HasSuffix(ent.Name(), "_test.go") {
				continue
			}
			full := filepath.Join(dir, ent.Name())
			f, err := parser.ParseFile(fset, full, nil, parser.ImportsOnly)
			if err != nil {
				t.Fatalf("ParseFile(%q): %v", full, err)
			}
			for _, imp := range f.Imports {
				p := strings.Trim(imp.Path.Value, `"`)
				if p == "nimbleterminal.dev/ntaudio/input" || strings.Contains(p, "/input/") {
					t.Fatalf("output file %s imports capture package %q", full, p)
				}
			}
		}
	}

	// Root go.mod and examples/demos/go.mod must stay on the same Go toolchain directive:
	extractGoDirective := func(path string) string {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("ReadFile(%q): %v", path, err)
		}
		for _, line := range strings.Split(string(b), "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "go ") {
				return strings.TrimSpace(strings.TrimPrefix(line, "go "))
			}
		}
		t.Fatalf("missing go directive in %s", path)
		return ""
	}
	rootGo := extractGoDirective("go.mod")
	demosGo := extractGoDirective(filepath.Join("examples", "demos", "go.mod"))
	if rootGo != demosGo {
		t.Fatalf("go.mod version mismatch: root=%q vs examples/demos=%q", rootGo, demosGo)
	}

	licBytes, err := os.ReadFile("LICENSE")
	if err != nil {
		t.Fatalf("missing root LICENSE file: %v", err)
	}
	if !strings.Contains(string(licBytes), "MIT License") || !strings.Contains(string(licBytes), "Neomantra Corp.") {
		t.Fatalf("root LICENSE missing expected MIT License / copyright text")
	}
}
