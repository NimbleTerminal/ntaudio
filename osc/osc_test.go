// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package osc

import (
	"bytes"
	"encoding/binary"
	"errors"
	"sync"
	"testing"
	"time"

	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/seq"
)

func TestCodecRoundTripAllTypesAndNestedBundles(t *testing.T) {
	refTime := time.Date(2026, 11, 30, 15, 0, 0, 250_000_000, time.UTC)
	tag := TimetagFromTime(refTime)
	if diff := tag.Time().Sub(refTime).Abs(); diff > time.Microsecond {
		t.Fatalf("Timetag round-trip drift = %v; want <= 1µs", diff)
	}

	m1 := NewMessage("/inst/piano/note",
		Int32(60),
		Int64(9001),
		Float32(0.75),
		Float64(1.25),
		String("yamaha"),
		Blob([]byte{1, 2, 3, 4, 5}),
		TimetagArg(tag),
		Char('A'),
		Bool(true),
		Bool(false),
		Nil(),
		Impulse(),
	)
	m2 := NewMessage("/transport/play")
	inner := NewBundle(tag, m1)
	outer := NewBundle(ImmediateTimetag, inner, m2)

	raw, err := outer.Encode()
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if len(raw)%4 != 0 {
		t.Fatalf("encoded length %d not 4-byte aligned", len(raw))
	}

	parsed, err := ParsePacket(raw)
	if err != nil {
		t.Fatalf("ParsePacket: %v", err)
	}
	b, ok := parsed.(*Bundle)
	if !ok || len(b.Elements) != 2 || !b.Timetag.IsImmediate() {
		t.Fatalf("unexpected outer bundle: %+v", parsed)
	}
	bInner, ok := b.Elements[0].(*Bundle)
	if !ok || len(bInner.Elements) != 1 || bInner.Timetag != tag {
		t.Fatalf("unexpected inner bundle: %+v", b.Elements[0])
	}
	gotM1 := bInner.Elements[0].(*Message)
	if gotM1.Address != "/inst/piano/note" || len(gotM1.Args) != 12 {
		t.Fatalf("unexpected m1: %+v", gotM1)
	}
	if v, ok := gotM1.Args[0].Int32Val(); !ok || v != 60 {
		t.Fatalf("arg0 = %v", gotM1.Args[0])
	}
	if v, ok := gotM1.Args[4].StringVal(); !ok || v != "yamaha" {
		t.Fatalf("arg4 = %v", gotM1.Args[4])
	}
	if blob, ok := gotM1.Args[5].BlobVal(); !ok || !bytes.Equal(blob, []byte{1, 2, 3, 4, 5}) {
		t.Fatalf("arg5 = %v", gotM1.Args[5])
	}
}

func TestLimitsRejectHostilePacketsWithoutPanic(t *testing.T) {
	lim := Limits{
		MaxPacketBytes:    256,
		MaxBundleDepth:    2,
		MaxBundleElements: 4,
		MaxArgs:           4,
		MaxAddressBytes:   32,
		MaxBlobBytes:      16,
	}

	// 1. Oversized packet:
	if _, err := ParsePacketWithLimits(make([]byte, 260), lim); !errors.Is(err, ErrPacketTooLarge) {
		t.Fatalf("oversized err = %v; want ErrPacketTooLarge", err)
	}

	// 2. Hostile 2 GiB blob length claim inside tiny 24-byte packet:
	var fakeBlob []byte
	fakeBlob = appendOSCString(fakeBlob, "/x")
	fakeBlob = appendOSCString(fakeBlob, ",b")
	fakeBlob = binary.BigEndian.AppendUint32(fakeBlob, 0x7FFFFFF0)
	if _, err := ParsePacketWithLimits(fakeBlob, lim); !errors.Is(err, ErrBlobTooLarge) {
		t.Fatalf("hostile blob err = %v; want ErrBlobTooLarge", err)
	}

	// 3. Bundle nesting exceeding MaxBundleDepth=2:
	leaf := NewMessage("/a")
	b1 := NewBundle(ImmediateTimetag, leaf)
	b2 := NewBundle(ImmediateTimetag, b1)
	b3 := NewBundle(ImmediateTimetag, b2)
	b4 := NewBundle(ImmediateTimetag, b3)
	rawDeep, _ := b4.Encode()
	if _, err := ParsePacketWithLimits(rawDeep, lim); !errors.Is(err, ErrBundleTooDeep) {
		t.Fatalf("deep bundle err = %v; want ErrBundleTooDeep", err)
	}
}

func TestMatchPatternWildcardsAndHostileInputs(t *testing.T) {
	cases := []struct {
		pat  string
		addr string
		want bool
	}{
		{"/transport/play", "/transport/play", true},
		{"/transport/*", "/transport/seek", true},
		{"/transport/*", "/transport/a/b", false},
		{"/inst/p?ano/note", "/inst/piano/note", true},
		{"/inst/[a-z]0/note", "/inst/p0/note", true},
		{"/inst/[!0-9]0/note", "/inst/p0/note", true},
		{"/inst/[!0-9]0/note", "/inst/30/note", false},
		{"/emitter/{piano,bass}/gain", "/emitter/piano/gain", true},
		{"/emitter/{piano,bass}/gain", "/emitter/bass/gain", true},
		{"/emitter/{piano,bass}/gain", "/emitter/drums/gain", false},
		{"//gain", "/emitter/piano/gain", true},
		// Hostile patterns that crash go-osc via regexp.MustCompile:
		{"/[", "/a", false},
		{"/inst/{unclosed/note", "/inst/piano/note", false},
		{"/inst/{a,{nested}}/note", "/inst/a/note", false},
		{"/a*a*a*a*a*a*a*a*a*b", "/aaaaaaaaaaaaaaaaaaaaaaaaaaac", false},
	}
	for _, tc := range cases {
		if got := MatchPattern(tc.pat, tc.addr); got != tc.want {
			t.Errorf("MatchPattern(%q, %q) = %v; want %v", tc.pat, tc.addr, got, tc.want)
		}
	}

	allocs := testing.AllocsPerRun(200, func() {
		_ = MatchPattern("/emitter/{piano,bass}/[gG]ai*", "/emitter/piano/gain")
	})
	if allocs != 0 {
		t.Fatalf("MatchPattern allocated %.2f objects/op; want 0", allocs)
	}

	validPatterns := []string{
		"/",
		"/*",
		"//gain",
		"/emitter/[0-9]/gain",
		"/emitter/[!a-z]/gain",
		"/inst/{piano,bass}/note",
		"/synth{,2}/note",
	}
	for _, vp := range validPatterns {
		if err := ValidatePattern(vp); err != nil {
			t.Fatalf("ValidatePattern(%q) unexpected error: %v", vp, err)
		}
	}
	invalidPatterns := []string{
		"",
		"no-leading-slash",
		"/trailing/",
		"/unclosed/[abc",
		"/empty/[]",
		"/empty/[!]",
		"/stray/a]b",
		"/unclosed/{a,b",
		"/empty/{}",
		"/nested/{a,{b,c}}",
		"/stray/a}b",
		"/comma/a,b",
		"/space/a b",
		"/hash/a#b",
	}
	for _, ip := range invalidPatterns {
		if err := ValidatePattern(ip); !errors.Is(err, ErrInvalidPattern) {
			t.Fatalf("ValidatePattern(%q) = %v; want ErrInvalidPattern", ip, err)
		}
	}
}

func TestRouterTimetagsAddressSpaceAndDescribe(t *testing.T) {
	clk := ntaudio.NewVirtualClock(48000)
	clk.Advance(4800) // NowFrames = 4800 (100 ms)
	sq := seq.New(nil, seq.Config{SampleRate: 48000})

	baseNow := time.Date(2026, 11, 30, 15, 0, 0, 0, time.UTC)
	router := NewRouter(RouterConfig{
		Clock:     clk,
		Transport: sq,
		NowFunc:   func() time.Time { return baseNow },
	})
	router.RegisterInstrument("piano", 1)
	router.RegisterEmitter("piano", 10, nil, nil)
	router.RegisterParam(ParamDescriptor{
		NodeID:      "reverb",
		Param:       "wet",
		Target:      20,
		ParamID:     1,
		Min:         0,
		Max:         1,
		Description: "Wet mix",
	})

	// Schedule a bundle 50 ms in the future (2400 frames -> targetFrame = 4800 + 2400 = 7200)
	// with a 100 ms note duration (NoteOff at 7200 + 4800 = 12000).
	futureTag := TimetagFromTime(baseNow.Add(50 * time.Millisecond))
	bundle := NewBundle(futureTag,
		NewMessage("/inst/piano/note", Int32(60), Int32(100), Float32(0.1)),
		NewMessage("/node/reverb/wet", Float32(1.5)), // clamped to 1.0
		NewMessage("/emitter/piano/pos", Float32(1), Float32(2), Float32(-3)),
		NewMessage("/emitter/piano/gain", Float32(0.8)),
	)
	raw, err := bundle.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if err := router.DispatchBytes(raw, nil); err != nil {
		t.Fatal(err)
	}

	var evs []ntaudio.Event
	for {
		ev, ok := router.Events().TryPop()
		if !ok {
			break
		}
		evs = append(evs, ev)
	}
	if len(evs) != 7 {
		t.Fatalf("got %d events, want 7: %+v", len(evs), evs)
	}
	if evs[0].Kind != ntaudio.EventNoteOn || evs[0].Frame != 7200 || evs[0].Target != 1 || evs[0].A != 60 {
		t.Fatalf("unexpected NoteOn: %+v", evs[0])
	}
	if evs[1].Kind != ntaudio.EventNoteOff || evs[1].Frame != 12000 || evs[1].Target != 1 || evs[1].A != 60 {
		t.Fatalf("unexpected scheduled NoteOff: %+v", evs[1])
	}
	if evs[2].Kind != ntaudio.EventParam || evs[2].Target != 20 || evs[2].Value != 1.0 {
		t.Fatalf("expected clamped node param 1.0, got %+v", evs[2])
	}

	// Verify /ntaudio/describe round-trip:
	var descReply Packet
	if err := router.DispatchPacket(NewMessage(DescribeRequestAddress), func(pkt Packet) error {
		descReply = pkt
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	docs, err := ParseDescribeReply(descReply)
	if err != nil || len(docs) < 10 {
		t.Fatalf("ParseDescribeReply: len=%d err=%v", len(docs), err)
	}
}

func TestConcurrentImmediateAndFutureTimetaggedTransportRaceFree(t *testing.T) {
	clk := ntaudio.NewVirtualClock(48000)
	sq := seq.New(nil, seq.Config{SampleRate: 48000, CommandCapacity: 1024})
	router := NewRouter(RouterConfig{
		Clock:     clk,
		Transport: sq,
	})

	var wg sync.WaitGroup
	// 1. Fire future-timetagged /transport/* bundles (spawning time.AfterFunc timers):
	wg.Add(4)
	for g := 0; g < 4; g++ {
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 25; i++ {
				now := time.Now()
				b := NewBundle(TimetagFromTime(now.Add(time.Duration(2+(i%5))*time.Millisecond)),
					NewMessage("/transport/rate", Float32(1.0+float32(id)*0.1)),
					NewMessage("/transport/seek", Float32(float32(i)*0.05)),
					NewMessage("/transport/play"),
				)
				_ = router.DispatchPacket(b, nil)
			}
		}(g)
	}

	// 2. Fire immediate /transport/* + direct TUI-style Sequencer calls concurrently:
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			_ = router.DispatchPacket(NewMessage("/transport/play"), nil)
			_ = router.DispatchPacket(NewMessage("/transport/stop"), nil)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			sq.Seek(time.Duration(i) * 10 * time.Millisecond)
			sq.Play()
		}
	}()

	// 3. Drain Sequencer concurrently on simulated render thread:
	doneDrain := make(chan struct{})
	go func() {
		defer close(doneDrain)
		var evs []ntaudio.Event
		for f := uint64(0); f < 60*256; f += 256 {
			evs = sq.AdvanceSlice(f, f+256, evs[:0])
			time.Sleep(400 * time.Microsecond)
		}
	}()

	wg.Wait()
	time.Sleep(15 * time.Millisecond) // allow pending 2..7 ms AfterFunc timers to complete
	<-doneDrain
}

func TestAlternationBracePatternWireRoundTripAndPost2036Timetags(t *testing.T) {
	// Finding 8: {foo,bar} alternation patterns on the wire must encode, parse, and route cleanly,
	// while unbraced commas outside {foo,bar} remain rejected!
	clk := ntaudio.NewVirtualClock(48000)
	router := NewRouter(RouterConfig{Clock: clk})
	router.RegisterParam(ParamDescriptor{NodeID: "lead", Param: "gain", Target: 11, ParamID: ntaudio.ParamGain, Min: 0, Max: 2})
	router.RegisterParam(ParamDescriptor{NodeID: "pad", Param: "gain", Target: 12, ParamID: ntaudio.ParamGain, Min: 0, Max: 2})
	router.RegisterParam(ParamDescriptor{NodeID: "drums", Param: "gain", Target: 13, ParamID: ntaudio.ParamGain, Min: 0, Max: 2})

	msg := NewMessage("/node/{lead,pad}/gain", Float32(0.75))
	raw, err := msg.Encode()
	if err != nil {
		t.Fatalf("Finding 8: Encode({lead,pad}) failed: %v", err)
	}
	if err := router.DispatchBytes(raw, nil); err != nil {
		t.Fatalf("Finding 8: DispatchBytes({lead,pad}) failed: %v", err)
	}

	gotTargets := map[ntaudio.TargetID]float32{}
	for {
		ev, ok := router.Events().TryPop()
		if !ok {
			break
		}
		gotTargets[ev.Target] = ev.Value
	}
	if len(gotTargets) != 2 || gotTargets[11] != 0.75 || gotTargets[12] != 0.75 {
		t.Fatalf("Finding 8: expected targets 11 & 12 to receive 0.75, got %+v", gotTargets)
	}

	// Unbraced comma or nested/unclosed brace with comma must still fail with ErrInvalidAddress:
	for _, badAddr := range []string{"/node/lead,pad/gain", "/node/{lead/gain,x", "/node/{a,{b,c}}/gain"} {
		if _, err := NewMessage(badAddr).Encode(); !errors.Is(err, ErrInvalidAddress) {
			t.Fatalf("expected Encode(%q) to fail with ErrInvalidAddress, got %v", badAddr, err)
		}
		var pkt []byte
		pkt = appendOSCString(pkt, badAddr)
		pkt = appendOSCString(pkt, ",")
		if _, err := ParsePacket(pkt); !errors.Is(err, ErrInvalidAddress) {
			t.Fatalf("expected ParsePacket(%q) to fail with ErrInvalidAddress, got %v", badAddr, err)
		}
	}

	// Nit 7: Timetags past 2036-02-07T06:28:15Z (NTP Era 1) must round-trip accurately!
	for _, ts := range []time.Time{
		time.Date(2036, 2, 7, 6, 28, 15, 500_000_000, time.UTC), // Era 0 end
		time.Date(2036, 2, 7, 6, 28, 16, 0, time.UTC),           // Exact Era 1 rollover second!
		time.Date(2050, 6, 15, 12, 30, 45, 125_000_000, time.UTC),
		time.Date(2099, 12, 31, 23, 59, 59, 750_000_000, time.UTC),
	} {
		tag := TimetagFromTime(ts)
		if tag.IsImmediate() {
			t.Fatalf("Nit 7: TimetagFromTime(%v) returned ImmediateTimetag", ts)
		}
		got := tag.Time()
		if diff := got.Sub(ts).Abs(); diff > time.Microsecond {
			t.Fatalf("Nit 7: post-2036 timetag %v round-tripped to %v (drift=%v)", ts, got, diff)
		}
	}
}
