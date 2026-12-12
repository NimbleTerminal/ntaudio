// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package scene

import (
	"go/parser"
	"go/token"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/engine"
	"nimbleterminal.dev/ntaudio/engine/spatial"
	"nimbleterminal.dev/ntaudio/inst/sf2"
	"nimbleterminal.dev/ntaudio/internal/testutil"
	"nimbleterminal.dev/ntaudio/midi"
	"nimbleterminal.dev/ntaudio/seq"
)

type fakeScene struct {
	pos map[uint64][3]float64
}

func (f fakeScene) NodeWorldPosition(id uint64) ([3]float64, bool) {
	p, ok := f.pos[id]
	return p, ok
}

func TestScenePackageNeverImportsOutputBackends(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(".", e.Name()), nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range f.Imports {
			path := strings.Trim(imp.Path.Value, `"`)
			if path == "nimbleterminal.dev/ntaudio/output" ||
				strings.Contains(path, "/output/") ||
				strings.Contains(path, "/input/") ||
				strings.Contains(path, "booba") ||
				strings.Contains(path, "nt3d") ||
				strings.Contains(path, "nebula") ||
				strings.Contains(path, "ntconfine") ||
				path == "C" ||
				path == "unsafe" {
				t.Fatalf("scene file %s must never import forbidden package %q", e.Name(), path)
			}
		}
	}
}

func TestGeographicFloat64PrecisionMetalExportAnd90HzAudibleSync(t *testing.T) {
	song, err := midi.Parse(testutil.MinimalFixtureSMF())
	if err != nil {
		t.Fatal(err)
	}
	font, err := sf2.ParseSoundFont(testutil.MinimalPianoSF2())
	if err != nil {
		t.Fatal(err)
	}
	sy, err := sf2.NewSynth(font, sf2.DefaultSynthConfig())
	if err != nil {
		t.Fatal(err)
	}

	clk := ntaudio.NewVirtualClock(48000)
	// Simulate 40 ms render-ahead + 10 ms output latency on Apple Vision Pro:
	clk.SetLatencyFrames(480) // 10 ms downstream output latency

	sq := seq.New(song, seq.Config{SampleRate: 48000})
	sq.Play()

	eng := engine.New(engine.Config{SampleRate: 48000})
	instSrc := engine.NewInstrumentSource(1, sy, sq)
	gb := engine.NewGraphBuilder(1024)
	gb.AddEmitter(10, 1, instSrc, 0, spatial.DefaultEmitterParams(), nil)
	eng.SwapGraph(gb.Build())

	coord := NewCoordinator(CoordinatorConfig{
		Clock:     clk,
		Song:      song,
		Transport: sq.Transport(),
	})
	eng.AttachProducer(coord.Events())

	// Place camera and piano at large Stamford UTM-like coordinates (~636,000 m East, 4,545,000 m North)
	// separated by exactly +2.0 m East so float32 world coords would lose precision without float64 subtraction!
	const baseEast = 636_412.125
	const baseNorth = 4_545_891.500
	em := NewAudioEmitter("piano", 10, 1, [3]float64{})
	em.NodeID = 42
	em.HasNode = true
	coord.AddEmitter(em)
	coord.SetListenerPose(CameraPose{
		WorldEye: [3]float64{baseEast, baseNorth, 1.65},
		Right:    [3]float32{1, 0, 0},
		Forward:  [3]float32{0, 1, 0},
		Up:       [3]float32{0, 0, 1},
	})
	sc := fakeScene{
		pos: map[uint64][3]float64{
			42: {baseEast + 2.0, baseNorth, 1.65}, // 2m strictly to listener's Right (+X)
		},
	}

	var tappedCount int
	coord.Subscribe(func(ev AudibleEvent) {
		tappedCount++
		// At 90 Hz (533.33 frames = 11.11 ms), every event must arrive within < 1 display frame!
		if ev.SyncDelta > (time.Second/90 + time.Microsecond*100) {
			t.Errorf("sync delta %v exceeded 1 display frame at 90 Hz (11.11ms)", ev.SyncDelta)
		}
	})

	// Verify Metal coordinate conversion (X_city, Z_city, -Y_city):
	scLocal := fakeScene{pos: map[uint64][3]float64{42: {3.0, 5.0, 1.2}}}
	coord.StepFrame(scLocal)
	metalList := coord.MetalEmitters()
	if len(metalList) != 1 || metalList[0].Pos != [3]float32{3.0, 1.2, -5.0} {
		t.Fatalf("unexpected MetalEmitters: %+v", metalList)
	}

	// Step audio + 90 Hz display loop (533 frames/display tick) across full fixture song:
	left := make([]float32, 533)
	right := make([]float32, 533)
	var renderCursor uint64
	// Pre-render 40ms (1920 frames) ahead of speaker clock just like live Pump:
	preL := make([]float32, 1920)
	preR := make([]float32, 1920)
	eng.Render(0, preL, preR)
	renderCursor = 1920

	var lastMetrics SyncMetrics
	for step := 0; step < 160; step++ {
		lastMetrics = coord.StepFrame(sc)
		eng.Render(renderCursor, left, right)
		renderCursor += 533
		clk.Advance(533)
	}

	if tappedCount == 0 || lastMetrics.EventsDelivered == 0 {
		t.Fatalf("expected audible-time visual tap events to fire, got %d", tappedCount)
	}
	if lastMetrics.MaxSyncDelta >= 12*time.Millisecond {
		t.Fatalf("MaxSyncDelta = %v; want < 11.2 ms (1 frame @ 90 Hz)", lastMetrics.MaxSyncDelta)
	}

	// Because piano is +2.0m East (+X) of listener even at 4.545e6 m North, Right peak must dominate Left!
	ms := eng.MasterMeter().Snapshot()
	if ms.PeakR <= 0 || math.Abs(float64(ms.PeakL)) > float64(ms.PeakR)*0.1 {
		t.Fatalf("expected float64-subtracted +2m East emitter to pan cleanly Right, got %+v", ms)
	}
}

func TestSongTap8xRateAt30FPSAndFrameHitchDeliversNoteEvents(t *testing.T) {
	song, err := midi.Parse(testutil.MinimalFixtureSMF())
	if err != nil {
		t.Fatal(err)
	}
	sq := seq.New(song, seq.Config{SampleRate: 48000})
	sq.SetRate(8.0)
	sq.Play()
	var evs []ntaudio.Event
	evs = sq.AdvanceSlice(0, 48000, evs[:0])
	_ = evs

	tap := NewSongTap(song, sq.Transport())
	var noteOnCount int
	tap.Subscribe(func(ae AudibleEvent) {
		if ae.Event.Kind == ntaudio.EventNoteOn {
			noteOnCount++
		}
	})

	// Step at 30 fps (1600 frames = 33.3 ms wall-clock = 266.7 ms musical advance at 8x > 250ms!),
	// including a 150 ms UI frame hitch (7200 frames = 1.2s musical advance at 8x):
	var f uint64
	_ = tap.Step(0, 48000)
	for step := 0; step < 6; step++ {
		if step == 2 {
			f += 7200 // 150 ms frame hitch
		} else {
			f += 1600 // 30 fps tick
		}
		evs = sq.AdvanceSlice(f, f+1600, evs[:0])
		_ = tap.Step(f, 48000)
	}
	if noteOnCount == 0 || tap.Metrics().EventsDelivered == 0 {
		t.Fatalf("SongTap at 8x/30fps dropped note events: noteOns=%d delivered=%d",
			noteOnCount, tap.Metrics().EventsDelivered)
	}
}

func TestSongTapInitialPlayAt25msBackwardLoopSeekReentrantCallbackAndLiveReset(t *testing.T) {
	song, err := midi.Parse(testutil.MinimalFixtureSMF())
	if err != nil {
		t.Fatal(err)
	}

	// 1. Finding 1 reproducer: start Play() at 0, advance audio to 25 ms (1200 frames)
	// BEFORE the first SongTap.Step, and verify initial fixture events at <= 25 ms fire!
	sq := seq.New(song, seq.Config{SampleRate: 48000})
	sq.Play()
	var scratch []ntaudio.Event
	_ = sq.AdvanceSlice(0, 4800, scratch[:0])

	tap := NewSongTap(song, sq.Transport())
	var initialEvents []AudibleEvent
	tap.Subscribe(func(ae AudibleEvent) {
		initialEvents = append(initialEvents, ae)
	})
	m := tap.Step(1200, 48000) // 25 ms @ 48 kHz
	if len(initialEvents) < 2 || m.EventsDelivered < 2 {
		t.Fatalf("expected >= 2 fixture events at <= 25 ms on initial Step, got len=%d metrics=%+v",
			len(initialEvents), m)
	}

	// 2. Cut-list item 2: backward seek inside an active loop [0, 500 ms] (from 400 ms -> 200 ms)
	// MUST NOT be misclassified as a loop wrap and replay [0, 200 ms) events!
	sqLoop := seq.New(song, seq.Config{SampleRate: 48000, LookaheadFrames: 480})
	sqLoop.SetLoop(0, 500*time.Millisecond, true)
	sqLoop.Play()
	tapLoop := NewSongTap(song, sqLoop.Transport())
	var frame uint64
	for frame < 19200 { // advance to 400 ms
		_ = sqLoop.AdvanceSlice(frame, frame+480, scratch[:0])
		_ = tapLoop.Step(frame, 48000)
		frame += 480
	}
	var postSeekEvents []AudibleEvent
	tapLoop.Subscribe(func(ae AudibleEvent) {
		// Ignore synthetic NoteOffs from clearing pre-seek keys (ScheduledAt == 200ms);
		// check that no t=0 NoteOn/Program/CC from [0, 200ms) is replayed!
		if ae.ScheduledAt < 150*time.Millisecond {
			postSeekEvents = append(postSeekEvents, ae)
		}
	})
	sqLoop.Seek(200 * time.Millisecond)
	_ = sqLoop.AdvanceSlice(frame, frame+480, scratch[:0])
	frame += 480
	_ = tapLoop.Step(frame, 48000)
	if len(postSeekEvents) != 0 {
		t.Fatalf("backward seek inside active loop replayed early [0, 200ms) events: %+v", postSeekEvents)
	}

	// 3. Finding 9 (Coordinator re-entrant callback deadlock) + Cut-list item 1 (LiveTapQueue.Reset note-offs):
	clk := ntaudio.NewVirtualClock(48000)
	sqCoord := seq.New(song, seq.Config{SampleRate: 48000})
	sqCoord.Play()
	_ = sqCoord.AdvanceSlice(0, 4800, scratch[:0])

	coord := NewCoordinator(CoordinatorConfig{
		Clock:     clk,
		Song:      song,
		Transport: sqCoord.Transport(),
	})
	coord.AddEmitter(NewAudioEmitter("piano", 10, 1, [3]float64{0, 3, 0}))

	var sawLiveNoteOff bool
	var callbackEntered int
	coord.Subscribe(func(ae AudibleEvent) {
		callbackEntered++
		// Calling back into Coordinator inside TapHandler previously deadlocked on c.mu!
		_ = coord.VisualKeyboardState()
		_ = coord.ListenerPose()
		coord.SetEmitterGain(10, 0.9)
		if ae.Event.Kind == ntaudio.EventNoteOff && ae.Event.A == 77 {
			sawLiveNoteOff = true
		}
	})

	coord.EnqueueLiveVisualEvent(ntaudio.NoteOnEvent(100, 1, 0, 77, 110), nil)
	clk.Advance(1200)
	_ = coord.StepFrame(nil)
	if callbackEntered == 0 {
		t.Fatal("expected Coordinator TapHandler to fire without deadlocking")
	}
	if coord.VisualKeyboardState().KeyVelocity[77] != 110 {
		t.Fatalf("expected live key 77 depressed, got %d", coord.VisualKeyboardState().KeyVelocity[77])
	}

	// Simulate clock session restart (PlayedFrames drops to 0) -> triggers liveTaps.Reset(),
	// which MUST emit NoteOff for key 77 and never deadlock!
	clk2 := ntaudio.NewVirtualClock(48000)
	_ = coord.StepFrameWithClock(clk2, nil)
	if !sawLiveNoteOff {
		t.Fatal("expected LiveTapQueue reset on session restart to emit NoteOff for held live key 77")
	}
	if coord.VisualKeyboardState().KeyVelocity[77] != 0 {
		t.Fatal("expected key 77 cleared after session reset")
	}

	// Also verify SetSong with active keys invokes subscriber outside c.mu without deadlocking:
	clk2.Advance(600)
	_ = coord.StepFrameWithClock(clk2, nil)
	coord.SetSong(song, sqCoord.Transport())
}

func TestSongTapDeliversFinalPreStopAndPreLoopWrapEvents(t *testing.T) {
	// Finding 10 sibling regression in scene: events in the final step window just before
	// EndOfTrack or LoopEnd must reach visual tap subscribers instead of being dropped!
	// Format-0 SMF (480 tpq @ 120 BPM => 96 ticks = 100ms):
	//   tick 0  (0ms):   CC1 = 64
	//   tick 95 (~99ms): CC1 = 127
	//   tick 96 (100ms): EndOfTrack
	rawSMF := []byte{
		'M', 'T', 'h', 'd', 0, 0, 0, 6, 0, 0, 0, 1, 0x01, 0xE0,
		'M', 'T', 'r', 'k', 0, 0, 0, 12,
		0x00, 0xB0, 0x01, 64,
		95, 0xB0, 0x01, 127,
		0x01, 0xFF, 0x2F, 0x00,
	}
	song, err := midi.Parse(rawSMF)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Non-looping run through EndOfTrack:
	sq1 := seq.New(song, seq.Config{SampleRate: 48000, Target: 1})
	sq1.Play()
	tap1 := NewSongTap(song, sq1.Transport())
	var gotCC1 []uint8
	tap1.Subscribe(func(ev AudibleEvent) {
		if ev.Event.Kind == ntaudio.EventCC && ev.Event.A == 1 {
			gotCC1 = append(gotCC1, ev.Event.B)
		}
	})
	var scratch [64]ntaudio.Event
	for f := uint64(0); f <= 6000; f += 1200 { // 25ms steps: 0ms, 25ms, 50ms, 75ms, 100ms, 125ms
		_ = sq1.AdvanceSlice(f, f+1200, scratch[:0])
		tap1.Step(f+1200, 48000)
	}
	if len(gotCC1) != 2 || gotCC1[0] != 64 || gotCC1[1] != 127 {
		t.Fatalf("expected non-looping SongTap to deliver [64 127], got %v", gotCC1)
	}

	// 2. Looping run across 100ms LoopEnd (polled at 90ms then 115ms -> pos=15ms):
	sq2 := seq.New(song, seq.Config{SampleRate: 48000, Target: 1})
	sq2.SetLoop(0, 100*time.Millisecond, true)
	sq2.Play()
	tap2 := NewSongTap(song, sq2.Transport())
	var gotCC2 []uint8
	tap2.Subscribe(func(ev AudibleEvent) {
		if ev.Event.Kind == ntaudio.EventCC && ev.Event.A == 1 {
			gotCC2 = append(gotCC2, ev.Event.B)
		}
	})
	for _, ms := range []int{20, 60, 90, 115} {
		endF := uint64(ms * 48)
		startF := uint64(0)
		if endF >= 1440 {
			startF = endF - 1440
		}
		_ = sq2.AdvanceSlice(startF, endF, scratch[:0])
		tap2.Step(endF, 48000)
	}
	if len(gotCC2) < 3 || gotCC2[0] != 64 || gotCC2[1] != 127 || gotCC2[2] != 64 {
		t.Fatalf("expected looping SongTap across wrap to deliver [64 127 64], got %v", gotCC2)
	}
}

func TestLiveEventSyncMetricsPersistAcrossFramesAndListenerNodeBinding(t *testing.T) {
	clk := ntaudio.NewVirtualClock(48000)
	song, err := midi.Parse(testutil.MinimalFixtureSMF())
	if err != nil {
		t.Fatal(err)
	}
	sq := seq.New(song, seq.Config{SampleRate: 48000})
	coord := NewCoordinator(CoordinatorConfig{
		Clock:     clk,
		Song:      song,
		Transport: sq.Transport(),
	})

	// 1. Nit 7: Enqueue a live NoteOn scheduled at frame 0, then step at frame 2400 (50 ms late).
	// Subsequent StepFrame calls with no new live events MUST retain MaxSyncDelta >= 50 ms!
	coord.EnqueueLiveVisualEvent(ntaudio.NoteOnEvent(0, 1, 0, 64, 100), nil)
	clk.Advance(2400) // 50 ms
	m1 := coord.StepFrame(nil)
	if m1.MaxSyncDelta < 49*time.Millisecond {
		t.Fatalf("expected frame-1 MaxSyncDelta ~50ms, got %v", m1.MaxSyncDelta)
	}
	for i := 0; i < 5; i++ {
		clk.Advance(800)
		mLater := coord.StepFrame(nil)
		if mLater.MaxSyncDelta < 49*time.Millisecond || mLater.EventsDelivered < 1 {
			t.Fatalf("Nit 7: live event MaxSyncDelta/EventsDelivered lost on subsequent frame %d: %+v", i+2, mLater)
		}
	}

	// 2. Nit 10: SetListenerNode binds WorldEye to scene NodeWorldPosition, and ClearListenerNode detaches:
	scene := fakeScene{pos: map[uint64][3]float64{
		99: {125.5, -42.25, 8.0},
	}}
	coord.SetListenerNode(99)
	if !coord.Listener().UseNode || coord.Listener().NodeID != 99 {
		t.Fatalf("unexpected Listener() state after SetListenerNode(99): %+v", coord.Listener())
	}
	_ = coord.StepFrame(scene)
	if gotEye := coord.ListenerPose().WorldEye; gotEye != [3]float64{125.5, -42.25, 8.0} {
		t.Fatalf("Nit 10: listener bound to node 99 did not adopt WorldEye: got %v", gotEye)
	}

	coord.ClearListenerNode()
	coord.SetListenerPose(CameraPose{
		WorldEye: [3]float64{1, 2, 3},
		Right:    [3]float32{1, 0, 0},
		Forward:  [3]float32{0, 1, 0},
		Up:       [3]float32{0, 0, 1},
	})
	_ = coord.StepFrame(scene)
	if gotEye := coord.ListenerPose().WorldEye; gotEye != [3]float64{1, 2, 3} {
		t.Fatalf("ClearListenerNode did not detach from scene node 99: got %v", gotEye)
	}
}

func TestLiveTapQueueOverflowNeverDropsDistinctReleases(t *testing.T) {
	q := NewLiveTapQueue()
	releasedKeys := make(map[uint8]bool)
	q.Subscribe(func(ae AudibleEvent) {
		if ae.Event.Kind == ntaudio.EventNoteOff || (ae.Event.Kind == ntaudio.EventNoteOn && ae.Event.B == 0) {
			releasedKeys[ae.Event.A] = true
		}
	})

	// 1. Depress 64 keys (MIDI 21..84) and step at frame 100 so all 64 are visually held:
	for k := uint8(21); k <= 84; k++ {
		q.Enqueue(ntaudio.NoteOnEvent(100, 1, 0, k, 100), nil)
	}
	q.Enqueue(ntaudio.CCEvent(100, 1, 0, ntaudio.CCSustainPedal, 127), nil)
	var m SyncMetrics
	q.Step(100, 48000, &m)

	var held KeyboardVisualState
	q.OverlayState(&held)
	if held.KeyVelocity[21] != 100 || held.KeyVelocity[84] != 100 || held.SustainCC64 != 127 {
		t.Fatalf("expected keys 21..84 and sustain pedal held before release flood")
	}

	// 2. Enqueue all 64 distinct NoteOffs + pedal release (CC64=0), followed by 5,000 duplicate
	// NoteOffs on key 108 (> 4,096 capacity, forcing overflow of an all-release queue!):
	for k := uint8(21); k <= 84; k++ {
		q.Enqueue(ntaudio.NoteOffEvent(200, 1, 0, k, 0), nil)
	}
	q.Enqueue(ntaudio.CCEvent(200, 1, 0, ntaudio.CCSustainPedal, 0), nil)
	for i := 0; i < 5000; i++ {
		q.Enqueue(ntaudio.NoteOffEvent(200, 1, 0, 108, 0), nil)
	}

	// 3. Step at frame 200: ZERO keys or pedals may stick!
	q.Step(200, 48000, &m)
	var after KeyboardVisualState
	q.OverlayState(&after)
	for k := 0; k < 128; k++ {
		if after.KeyVelocity[k] != 0 {
			t.Fatalf("Nit: key %d stuck visually depressed after all-release queue overflow!", k)
		}
	}
	if after.SustainCC64 != 0 {
		t.Fatalf("Nit: sustain pedal stuck at %d after all-release queue overflow!", after.SustainCC64)
	}
	for k := uint8(21); k <= 84; k++ {
		if !releasedKeys[k] {
			t.Fatalf("Nit: subscriber missed NoteOff for key %d on overflow!", k)
		}
	}
}

func TestSongTapStoredTransportRate(t *testing.T) {
	smf, err := midi.Parse(testutil.MinimalFixtureSMF())
	if err != nil {
		t.Fatal(err)
	}
	for _, rawRate := range []float64{0, -1, math.NaN(), 100} {
		wantRate := ntaudio.StoredTransportRate(rawRate)
		tr := ntaudio.NewTransport(48000)
		tap := NewSongTap(smf, tr)

		// Paused branch must store the resolved segment rate rather than raw seg.Rate.
		tr.Publish(ntaudio.TransportSnapshot{
			SampleRate:   48000,
			SegmentCount: 1,
			Segments: [ntaudio.MaxTransportSegments]ntaudio.TransportSegment{
				{Playing: false, Rate: rawRate, SeekEpoch: 1},
			},
		})
		tap.Step(0, 48000)
		if tap.lastRate != wantRate {
			t.Fatalf("paused SongTap lastRate for %v = %v, want %v", rawRate, tap.lastRate, wantRate)
		}

		// Playing branch must also resolve rawRate and deliver events without NaN thresholds.
		tr.Publish(ntaudio.TransportSnapshot{
			Playing:      true,
			SampleRate:   48000,
			Rate:         rawRate,
			SegmentCount: 1,
			Segments: [ntaudio.MaxTransportSegments]ntaudio.TransportSegment{
				{Playing: true, Rate: rawRate, SeekEpoch: 1},
			},
		})
		m := tap.Step(480, 48000)
		if tap.lastRate != wantRate || m.EventsDelivered == 0 {
			t.Fatalf("playing SongTap for %v: lastRate=%v (want %v), delivered=%d", rawRate, tap.lastRate, wantRate, m.EventsDelivered)
		}
	}
}
