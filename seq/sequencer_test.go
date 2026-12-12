// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package seq

import (
	"bytes"
	"math"
	"math/rand"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gitlab.com/gomidi/midi/v2/smf"
	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/inst"
	"nimbleterminal.dev/ntaudio/inst/sf2"
	"nimbleterminal.dev/ntaudio/internal/ring"
	"nimbleterminal.dev/ntaudio/internal/testutil"
	"nimbleterminal.dev/ntaudio/midi"
)

func buildRichSong(t *testing.T) *midi.File {
	t.Helper()
	s := smf.New()
	s.TimeFormat = smf.MetricTicks(480) // 120 BPM default -> 960 ticks = 1.0s

	var tr smf.Track
	tr.Add(0, smf.MetaTempo(120.0))
	tr.Add(0, smf.Message{0xB0, ntaudio.CCBankSelectMSB, 0})
	tr.Add(0, smf.Message{0xC0, 0})                     // Program 0 @ 0.0s
	tr.Add(0, smf.Message{0xB0, ntaudio.CCVolume, 100}) // Volume 100 @ 0.0s

	// @ 0.5s (tick 480): Sustain down + C4 NoteOn + PitchBend 10000
	tr.Add(480, smf.Message{0xB0, ntaudio.CCSustainPedal, 127})
	tr.Add(0, smf.Message{0x90, 60, 90})
	tr.Add(0, smf.Message{0xE0, byte(10000 & 0x7F), byte((10000 >> 7) & 0x7F)})

	// @ 1.0s (tick 960): E4 NoteOn, Volume 110
	tr.Add(480, smf.Message{0x90, 64, 95})
	tr.Add(0, smf.Message{0xB0, ntaudio.CCVolume, 110})

	// @ 1.5s (tick 1440): C4 NoteOff (still sustained by CC64=127!), G4 NoteOn (held past 2.0s!)
	tr.Add(480, smf.Message{0x90, 60, 0})
	tr.Add(0, smf.Message{0x90, 67, 100})

	// @ 2.5s (tick 2400): E4 NoteOff, G4 NoteOff, Sustain up
	tr.Add(960, smf.Message{0x90, 64, 0})
	tr.Add(0, smf.Message{0x90, 67, 0})
	tr.Add(0, smf.Message{0xB0, ntaudio.CCSustainPedal, 0})

	// @ 3.0s (tick 2880): C5 NoteOn + NoteOff @ 3.5s (tick 3360)
	tr.Add(480, smf.Message{0x90, 72, 85})
	tr.Add(480, smf.Message{0x90, 72, 0})
	tr.Close(0)
	if err := s.Add(tr); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	if _, err := s.WriteTo(&buf); err != nil {
		t.Fatal(err)
	}
	parsed, err := midi.Parse(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

type channelTracker struct {
	cc      [16][128]uint8
	prog    [16]uint8
	pb      [16]uint16
	notesOn [16][128]bool
}

func newChannelTracker() *channelTracker {
	ct := &channelTracker{}
	for c := 0; c < 16; c++ {
		ct.resetChannelGM(c)
	}
	return ct
}

func (ct *channelTracker) resetChannelGM(c int) {
	ct.cc[c] = [128]uint8{}
	ct.cc[c][ntaudio.CCVolume] = 100
	ct.cc[c][ntaudio.CCPan] = 64
	ct.cc[c][ntaudio.CCExpression] = 127
	ct.cc[c][ntaudio.CCReverbSend] = 40
	ct.prog[c] = 0
	ct.pb[c] = ntaudio.PitchBendCentre
}

func (ct *channelTracker) apply(ev ntaudio.Event) {
	ch := int(ev.Chan & 0x0F)
	switch ev.Kind {
	case ntaudio.EventNoteOn:
		ct.notesOn[ch][ev.A&0x7F] = true
	case ntaudio.EventNoteOff:
		ct.notesOn[ch][ev.A&0x7F] = false
	case ntaudio.EventCC:
		ct.cc[ch][ev.A&0x7F] = ev.B
	case ntaudio.EventProgram:
		if (ev.Aux & ntaudio.EventProgramHasBankFlag) != 0 {
			ct.cc[ch][ntaudio.CCBankSelectMSB] = ev.B & 0x7F
		}
		ct.prog[ch] = ev.A
	case ntaudio.EventPitchBend:
		ct.pb[ch] = ev.PitchBendRaw14()
	case ntaudio.EventAllNotesOff, ntaudio.EventAllSoundOff:
		if (ev.B & ntaudio.EventAllChannelsFlag) != 0 {
			ct.notesOn = [16][128]bool{}
		} else {
			ct.notesOn[ch] = [128]bool{}
		}
	case ntaudio.EventResetControllers:
		resetRP015 := func(c int) {
			ct.cc[c][ntaudio.CCModWheel] = 0
			ct.cc[c][33] = 0
			ct.cc[c][ntaudio.CCExpression] = 127
			ct.cc[c][ntaudio.CCExpressionLSB] = 0
			for p := 64; p <= 69; p++ {
				ct.cc[c][p] = 0
			}
			ct.pb[c] = ntaudio.PitchBendCentre
		}
		if (ev.B & ntaudio.EventAllChannelsFlag) != 0 {
			for c := 0; c < 16; c++ {
				resetRP015(c)
			}
		} else {
			resetRP015(ch)
		}
	case ntaudio.EventSystemReset:
		if (ev.B & ntaudio.EventAllChannelsFlag) != 0 {
			for c := 0; c < 16; c++ {
				ct.resetChannelGM(c)
			}
		} else {
			ct.resetChannelGM(ch)
		}
	}
}

func TestSequencerMonotonicSeekChaseEquivalence(t *testing.T) {
	song := buildRichSong(t)

	// 1. Play continuously from 0 to 1.75s and capture controller state right at 1.75s.
	fullSeq := New(song, Config{SampleRate: 48000, LookaheadFrames: 960})
	fullSeq.Play()
	targetFrame := ntaudio.DurationToFrames(1750*time.Millisecond, 48000)
	fullTrk := newChannelTracker()

	var evs []ntaudio.Event
	var prevFrame uint64
	for f := uint64(0); f < targetFrame; f += 128 {
		evs = fullSeq.AdvanceSlice(f, f+128, evs[:0])
		for _, ev := range evs {
			if ev.Frame < prevFrame {
				t.Fatalf("non-monotonic frame: %d < %d", ev.Frame, prevFrame)
			}
			prevFrame = ev.Frame
			if ev.Frame <= targetFrame {
				fullTrk.apply(ev)
			}
		}
	}

	// 2. Start a second sequencer, play briefly to hold notes/pedal, then Seek(1.75s) and verify:
	//    - No prior held notes remain stuck on after seek
	//    - Chased controller/program/pitch-bend state equals continuous play from 0..1.75s!
	seekSeq := New(song, Config{SampleRate: 48000, LookaheadFrames: 960})
	seekSeq.Play()
	seekTrk := newChannelTracker()
	// Advance 0.75s so C4 + CC64=127 are active
	for f := uint64(0); f < 36000; f += 128 {
		evs = seekSeq.AdvanceSlice(f, f+128, evs[:0])
		for _, ev := range evs {
			seekTrk.apply(ev)
		}
	}
	if !seekTrk.notesOn[0][60] {
		t.Fatal("expected C4 sounding before seek")
	}

	// Now seek to 1.75s
	seekSeq.Seek(1750 * time.Millisecond)
	evs = seekSeq.AdvanceSlice(36000, 36128, evs[:0])
	for _, ev := range evs {
		if ev.Frame == 36000 {
			seekTrk.apply(ev)
		}
	}

	// Verify zero notes stuck after seek
	for ch := 0; ch < 16; ch++ {
		for k := 0; k < 128; k++ {
			if seekTrk.notesOn[ch][k] {
				t.Fatalf("stuck note ch=%d key=%d after seek", ch, k)
			}
		}
	}
	// Verify chased controllers (including CC64 sustain = 127 and CC7 volume = 110!), program, and pitch bend match!
	if seekTrk.cc != fullTrk.cc {
		t.Fatalf("chased CC mismatch:\ngot  CC64=%d CC7=%d\nwant CC64=%d CC7=%d",
			seekTrk.cc[0][ntaudio.CCSustainPedal], seekTrk.cc[0][ntaudio.CCVolume],
			fullTrk.cc[0][ntaudio.CCSustainPedal], fullTrk.cc[0][ntaudio.CCVolume])
	}
	if seekTrk.prog != fullTrk.prog || seekTrk.pb != fullTrk.pb {
		t.Fatalf("chased prog/pb mismatch: prog=%v/%v pb=%v/%v", seekTrk.prog, fullTrk.prog, seekTrk.pb, fullTrk.pb)
	}
}

func TestSequencerLoopBoundaryReleasesNotesAndZeroAlloc(t *testing.T) {
	song := buildRichSong(t)
	// Loop [0.4s, 2.0s): E4 and G4 + CC64=127 are held across 2.0s!
	sq := New(song, Config{SampleRate: 48000, LookaheadFrames: 1024})
	sq.SetLoop(400*time.Millisecond, 2000*time.Millisecond, true)
	sq.Play()

	outRing := ring.New[ntaudio.Event](4096)
	trk := newChannelTracker()

	// Run 5 seconds (across two loop wraps at 2.0s and 3.6s) and verify monotonic frames + clean release at Stop.
	var lastFrame uint64
	allocs := testing.AllocsPerRun(100, func() {
		outRing.Reset()
		// Steady block advance inside the loop
		sq.AdvanceToRing(0, 128, outRing)
		outRing.Drain()
	})
	if allocs != 0 {
		t.Fatalf("AdvanceToRing allocs = %v, want 0", allocs)
	}

	sq2 := New(song, Config{SampleRate: 48000, LookaheadFrames: 1024})
	sq2.SetLoop(400*time.Millisecond, 2000*time.Millisecond, true)
	sq2.Play()
	outRing.Reset()

	totalFrames := uint64(5 * 48000)
	for f := uint64(0); f < totalFrames; f += 256 {
		sq2.AdvanceToRing(f, f+256, outRing)
		for {
			ev, ok := outRing.Peek()
			if !ok || ev.Frame >= f+256 {
				break
			}
			outRing.ConsumeOne()
			if ev.Frame < lastFrame {
				t.Fatalf("non-monotonic event frame across loop: %d < %d", ev.Frame, lastFrame)
			}
			lastFrame = ev.Frame
			trk.apply(ev)
		}
	}

	sq2.Stop()
	sq2.AdvanceToRing(totalFrames, totalFrames+256, outRing)
	for {
		ev, ok := outRing.TryPop()
		if !ok {
			break
		}
		trk.apply(ev)
	}

	for ch := 0; ch < 16; ch++ {
		if trk.cc[ch][ntaudio.CCSustainPedal] != 0 {
			t.Fatalf("expected CC64=0 on Stop, got %d", trk.cc[ch][ntaudio.CCSustainPedal])
		}
		for k := 0; k < 128; k++ {
			if trk.notesOn[ch][k] {
				t.Fatalf("hanging note ch=%d key=%d after loop+Stop", ch, k)
			}
		}
	}
}

func TestSequencerStallRecoveryChasesWithoutNoteBurst(t *testing.T) {
	song := buildRichSong(t)
	sq := New(song, Config{
		SampleRate:        48000,
		LookaheadFrames:   960,  // 20 ms
		StallMarginFrames: 4800, // 100 ms
	})
	sq.Play()

	var evs []ntaudio.Event
	// Render first block at t=0
	evs = sq.AdvanceSlice(0, 128, evs[:0])

	// Simulate tab background / app suspend jumping straight from frame 128 to frame 132,000 (2.75s)!
	// Between 0.02s and 2.75s there were 3 NoteOns (keys 60, 64, 67); NONE of those skipped notes
	// should burst at frame 132,000, while C5 (key 72 @ 3.0s = frame 144,000) SHOULD still play later.
	jumpFrame := uint64(132_000)
	evs = sq.AdvanceSlice(jumpFrame, jumpFrame+128, evs[:0])
	for _, ev := range evs {
		if ev.Kind == ntaudio.EventNoteOn {
			t.Fatalf("unexpected stale NoteOn burst on stall recovery: %+v", ev)
		}
	}

	// Advancing through 3.0s (frame 144,000) schedules C5 (key 72) normally.
	sawC5 := false
	for f := jumpFrame + 128; f <= 145_000; f += 512 {
		evs = sq.AdvanceSlice(f, f+512, evs[:0])
		for _, ev := range evs {
			if ev.Kind == ntaudio.EventNoteOn && ev.A == 72 {
				sawC5 = true
			}
		}
	}
	if !sawC5 {
		t.Fatal("expected post-stall NoteOn C5 (key 72) at 3.0s")
	}
}

func TestLoopFadeOutCC7RestoresDefaultVolume(t *testing.T) {
	// Finding 3 regression: song starts WITHOUT explicit CC7 (relying on GM default 100),
	// fades CC7 down to 0 at 0.5s, and loops [0s, 1.0s). Pass 2 MUST restore CC7=100
	// and render at full amplitude instead of staying silent at CC7=0!
	s := smf.New()
	s.TimeFormat = smf.MetricTicks(480)
	var tr smf.Track
	tr.Add(0, smf.MetaTempo(120.0)) // 960 ticks = 1.0s
	tr.Add(0, smf.Message{0x90, 60, 100})
	tr.Add(240, smf.Message{0x90, 60, 0})               // Note plays 0.00s..0.25s
	tr.Add(240, smf.Message{0xB0, ntaudio.CCVolume, 0}) // Fade out to 0 at 0.50s
	tr.Add(0, smf.Message{0xB0, ntaudio.CCPan, 127})    // Hard right pan at 0.50s
	tr.Close(480)                                       // End at 1.00s
	if err := s.Add(tr); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	_, _ = s.WriteTo(&buf)
	song, err := midi.Parse(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}

	font, err := sf2.ParseSoundFont(testutil.MinimalPianoSF2())
	if err != nil {
		t.Fatal(err)
	}
	cfg := sf2.DefaultSynthConfig()
	cfg.EnableReverbAndChorus = false
	sy, err := sf2.NewSynth(font, cfg)
	if err != nil {
		t.Fatal(err)
	}

	sq := New(song, Config{SampleRate: 48000, LookaheadFrames: 1024})
	sq.SetLoop(0, time.Second, true)
	sq.Play()
	evRing := ring.New[ntaudio.Event](2048)

	renderWindowRMS := func(startFrame, frames uint64) (rmsL, rmsR float64) {
		l := make([]float32, 256)
		r := make([]float32, 256)
		var sqL, sqR float64
		for f := startFrame; f < startFrame+frames; f += 256 {
			sq.AdvanceToRing(f, f+256, evRing)
			inst.RenderBlockFromRing(sy, f, evRing, l, r)
			for i := 0; i < 256; i++ {
				sqL += float64(l[i]) * float64(l[i])
				sqR += float64(r[i]) * float64(r[i])
			}
		}
		return math.Sqrt(sqL / float64(frames)), math.Sqrt(sqR / float64(frames))
	}

	// Render Pass 1 [0.0s .. 1.0s): capture attack RMS in [0.0s..0.2s)
	pass1L, pass1R := renderWindowRMS(0, 9600)
	_, _ = renderWindowRMS(9600, 48000-9600) // finish Pass 1 (triggers CC7=0 and CCPan=127 at 0.5s!)

	// Render Pass 2 [1.0s .. 1.2s): MUST match Pass 1 centered L/R volume!
	pass2L, pass2R := renderWindowRMS(48000, 9600)
	if pass2L < pass1L*0.90 || pass2R < pass1R*0.90 {
		t.Fatalf("loop Pass 2 lost volume/pan after CC7=0 fade: pass1=(%.5f, %.5f) pass2=(%.5f, %.5f)",
			pass1L, pass1R, pass2L, pass2R)
	}
	if math.Abs(pass2L-pass2R) > pass2L*0.05 {
		t.Fatalf("loop Pass 2 kept stale hard-right pan: L=%.5f R=%.5f", pass2L, pass2R)
	}
}

func TestFullRingNeverDropsStopSeekOrLoopNoteOffs(t *testing.T) {
	// Finding 5 regression: use a tiny 2-element SPSC ring so silenceActive and
	// queueChaseAt overflow the ring immediately, verifying pending staging delivers
	// 100% of NoteOffs across subsequent blocks with zero hanging notes.
	song := buildRichSong(t)
	sq := New(song, Config{SampleRate: 48000, LookaheadFrames: 4800})
	sq.Play()

	tinyRing := ring.New[ntaudio.Event](2)
	trk := newChannelTracker()

	drainAndApply := func(upToFrame uint64) {
		for {
			ev, ok := tinyRing.Peek()
			if !ok || ev.Frame > upToFrame {
				break
			}
			tinyRing.ConsumeOne()
			trk.apply(ev)
		}
	}

	// Play through 1.8s so multiple notes (60, 64, 67) and CC64=127 are active.
	for f := uint64(0); f < 86400; f += 128 {
		sq.AdvanceToRing(f, f+128, tinyRing)
		drainAndApply(f + 128)
	}
	if !trk.notesOn[0][64] || !trk.notesOn[0][67] {
		t.Fatalf("expected notes 64 & 67 active before Stop, got %v/%v", trk.notesOn[0][64], trk.notesOn[0][67])
	}

	// Pre-fill tinyRing completely so Stop() encounters 0 free ring slots on its first block!
	for tinyRing.AvailableWrite() > 0 {
		tinyRing.TryPush(ntaudio.CCEvent(86400, 0, 0, ntaudio.CCModWheel, 1))
	}

	sq.Stop()
	// First Advance sees full ring and stages NoteOffs in sq.pending without dropping them.
	sq.AdvanceToRing(86400, 86528, tinyRing)

	// Now drain across subsequent blocks until pending flushes completely.
	for step := uint64(0); step < 32; step++ {
		f := 86528 + step*128
		drainAndApply(math.MaxUint64)
		sq.AdvanceToRing(f, f+128, tinyRing)
	}
	drainAndApply(math.MaxUint64)

	if trk.cc[0][ntaudio.CCSustainPedal] != 0 {
		t.Fatalf("expected CC64=0 after full-ring Stop, got %d", trk.cc[0][ntaudio.CCSustainPedal])
	}
	for ch := 0; ch < 16; ch++ {
		for k := 0; k < 128; k++ {
			if trk.notesOn[ch][k] {
				t.Fatalf("hanging note ch=%d key=%d after full-ring Stop", ch, k)
			}
		}
	}
}

func TestStopAndResumePastLoopEndDoesNotTeleportIntoLoop(t *testing.T) {
	// Finding 6 regression: with a [10s, 20s) loop, Seek(30s), Play for 5s (-> 35s),
	// Stop at 35s, then Play: playhead MUST stay at 35s, not wrap to 15s!
	sq := New(nil, Config{SampleRate: 48000, LookaheadFrames: 960})
	sq.SetLoop(10*time.Second, 20*time.Second, true)
	sq.Seek(30 * time.Second)
	sq.Play()

	var evs []ntaudio.Event
	evs = sq.AdvanceSlice(0, 256, evs[:0])

	fiveSecFrames := uint64(5 * 48000)
	// Check PositionAtFrame at 35s while playing
	if got := sq.Transport().Snapshot().PositionAtFrame(fiveSecFrames); got != 35*time.Second {
		t.Fatalf("playing past loopEnd PositionAtFrame = %v, want 35s", got)
	}

	// Stop at 5s elapsed (media pos = 35s)
	sq.Stop()
	evs = sq.AdvanceSlice(fiveSecFrames, fiveSecFrames+256, evs[:0])
	if got := sq.Transport().Snapshot().PositionAtFrame(fiveSecFrames + 256); got != 35*time.Second {
		t.Fatalf("stopped past loopEnd PositionAtFrame = %v, want 35s", got)
	}

	// Resume Play and advance 1s -> must be at 36s!
	sq.Play()
	evs = sq.AdvanceSlice(fiveSecFrames+256, fiveSecFrames+512, evs[:0])
	if got := sq.Transport().Snapshot().PositionAtFrame(fiveSecFrames + 256 + 48000); got != 36*time.Second {
		t.Fatalf("resumed past loopEnd PositionAtFrame = %v, want 36s", got)
	}
}

func TestAudiblePositionDoesNotSnapEarlyAcrossLookahead(t *testing.T) {
	// Finding 7 regression: with 100 ms (4,800-frame) lookahead and a [0s, 2s) loop
	// (96,000 frames), advancing to blockStart = 92,000 schedules the wrap at 96,000.
	// Audible frames < 96,000 MUST continue reporting ~1.92s..1.999s and only wrap at 96,000!
	song := buildRichSong(t)
	sq := New(song, Config{SampleRate: 48000, LookaheadFrames: 4800})
	sq.SetLoop(0, 2*time.Second, true)
	sq.Play()

	var evs []ntaudio.Event
	for f := uint64(0); f <= 92000; f += 1000 {
		evs = sq.AdvanceSlice(f, f+1000, evs[:0])
	}

	snap := sq.Transport().Snapshot()
	// At frame 93,600 (1.950s < 96,000 wrap), position MUST be 1.950s (not snapped to 0s)!
	if got := snap.PositionAtFrame(93600); got != 1950*time.Millisecond {
		t.Fatalf("PositionAtFrame(93600) before audible wrap = %v, want 1.95s", got)
	}
	// At frame 96,000 (exact wrap), position wraps cleanly to 0s!
	if got := snap.PositionAtFrame(96000); got != 0 {
		t.Fatalf("PositionAtFrame(96000) at wrap = %v, want 0s", got)
	}
	// At frame 97,200 (25 ms after wrap), position is 25 ms!
	if got := snap.PositionAtFrame(97200); got != 25*time.Millisecond {
		t.Fatalf("PositionAtFrame(97200) after wrap = %v, want 25ms", got)
	}

	// Rate change scheduled at atFrame = max(blockStart, lastEmittedFrame) = 96,000
	// keeps 1.0x slope before atFrame and switches to 2.0x strictly from 96,000 onward!
	evs = sq.AdvanceSlice(93000, 95000, evs[:0])
	sq.SetRate(2.0)
	evs = sq.AdvanceSlice(95000, 95256, evs[:0]) // atFrame = 96,000 (lastEmittedFrame from wrap)
	snapRate := sq.Transport().Snapshot()
	// Frame 94,800 (1.975s, BEFORE atFrame 96,000) still evaluates the 1.0x segment -> 1.975s!
	if got := snapRate.PositionAtFrame(94800); got != 1975*time.Millisecond {
		t.Fatalf("PositionAtFrame(94800) before rate pivot = %v, want 1.975s", got)
	}
	// Frame 98,400 (2,400 frames after 96,000 wrap @ 2.0x = 4,800 frame-equivalents = 100 ms)!
	if got := snapRate.PositionAtFrame(98400); got != 100*time.Millisecond {
		t.Fatalf("PositionAtFrame(98400) after rate pivot = %v, want 100ms", got)
	}
}

func TestSubMillisecondLoopRejectedAndNeverStalls(t *testing.T) {
	// Finding 8 regression: SetLoop(0, 1ns, true) must be rejected so Advance
	// plays song events normally instead of spinning 32 zero-frame wraps per call.
	song := buildRichSong(t)
	sq := New(song, Config{SampleRate: 48000, LookaheadFrames: 960})
	if ok := sq.SetLoop(0, time.Nanosecond, true); ok {
		t.Fatal("expected SetLoop(0, 1ns, true) to return false")
	}
	sq.Play()

	sawC4 := false
	var evs []ntaudio.Event
	for f := uint64(0); f <= 26000; f += 512 {
		evs = sq.AdvanceSlice(f, f+512, evs[:0])
		for _, ev := range evs {
			if ev.Kind == ntaudio.EventNoteOn && ev.A == 60 {
				sawC4 = true
			}
		}
	}
	if !sawC4 {
		t.Fatal("expected normal playback of C4 @ 0.5s after sub-ms loop was rejected")
	}
}

func TestPlayAfterFinishReplaysAndClampsPosition(t *testing.T) {
	// Pass 2 Finding 1 regression:
	// (a) Playing to song end sets IsFinished()=true, Playing=false, clamps position
	//     at song.Duration(), and a subsequent Play() replays from 0.
	// (b) When a valid loop is enabled [0.5s, 1.5s) and playback seeks past loopEnd (2.5s),
	//     reaching song.Duration() (3.5s) ALSO finishes cleanly.
	song := buildRichSong(t) // Duration = 3.5s
	sq := New(song, Config{SampleRate: 48000, LookaheadFrames: 960})
	sq.Play()

	var evs []ntaudio.Event
	// Play through 4.0s (past 3.5s duration = 168,000 frames)
	for f := uint64(0); f <= 192000; f += 512 {
		evs = sq.AdvanceSlice(f, f+512, evs[:0])
	}
	if !sq.IsFinished() {
		t.Fatal("expected IsFinished() == true after passing song duration")
	}
	snap := sq.Transport().Snapshot()
	if snap.Playing {
		t.Fatal("expected Playing == false after song finished")
	}
	if got := snap.PositionAtFrame(240000); got != song.Duration() {
		t.Fatalf("post-finish PositionAtFrame = %v, want clamped %v", got, song.Duration())
	}

	// Now call Play() again without Seek -> must replay from 0 and emit C4 @ 0.5s!
	sq.Play()
	sawReplayC4 := false
	for f := uint64(192512); f <= 192512+30000; f += 512 {
		evs = sq.AdvanceSlice(f, f+512, evs[:0])
		for _, ev := range evs {
			if ev.Kind == ntaudio.EventNoteOn && ev.A == 60 {
				sawReplayC4 = true
			}
		}
	}
	if !sawReplayC4 {
		t.Fatal("expected Play() after song finish to replay C4 from start")
	}

	// Part (b): valid loop [0.5s, 1.5s), Seek(2.5s) past loopEnd -> must finish at 3.5s!
	sqLoopPast := New(song, Config{SampleRate: 48000, LookaheadFrames: 960})
	sqLoopPast.SetLoop(500*time.Millisecond, 1500*time.Millisecond, true)
	sqLoopPast.Seek(2500 * time.Millisecond)
	sqLoopPast.Play()
	for f := uint64(0); f <= 60000; f += 512 { // 1.25s elapsed -> reaches 3.75s > 3.5s
		evs = sqLoopPast.AdvanceSlice(f, f+512, evs[:0])
	}
	if !sqLoopPast.IsFinished() {
		t.Fatal("expected IsFinished() == true when playing past loopEnd through song end")
	}
}

func TestStopPlaySetRateInOneAdvancePreservesOrderAndSpacing(t *testing.T) {
	// Pass 2 Finding 2 regression: draining Stop, Play, SetRate(2.0) in one Advance
	// after lookahead events were already emitted must keep segments ordered and
	// schedule notes at 2.0x spacing rather than bursting onto a single frame.
	song := buildRichSong(t)
	sq := New(song, Config{SampleRate: 48000, LookaheadFrames: 30000}) // 625 ms lookahead -> emits C4 @ 24,000!
	sq.Play()

	var evs []ntaudio.Event
	evs = sq.AdvanceSlice(0, 256, evs[:0]) // lastEmittedFrame is now 24,000!

	// Enqueue Stop + Play + SetRate(2.0) in the same block at blockStart = 256 (< 24,000!)
	sq.Stop()
	sq.Play()
	sq.SetRate(2.0)

	var noteFrames []uint64
	for f := uint64(256); f <= 96000; f += 512 {
		evs = sq.AdvanceSlice(f, f+512, evs[:0])
		for _, ev := range evs {
			if ev.Kind == ntaudio.EventNoteOn {
				noteFrames = append(noteFrames, ev.Frame)
			}
		}
	}

	snap := sq.Transport().Snapshot()
	for i := 1; i < snap.SegmentCount; i++ {
		if snap.Segments[i].StartFrame <= snap.Segments[i-1].StartFrame {
			t.Fatalf("non-increasing segment StartFrames: %+v", snap.Segments[:snap.SegmentCount])
		}
	}
	if len(noteFrames) < 3 {
		t.Fatalf("expected >= 3 replayed notes, got %v", noteFrames)
	}
	// C4 @ 0.5s, E4 @ 1.0s, G4 @ 1.5s -> at 2.0x rate (0.25s = 12,000 frames apart), NOT clamped onto one frame!
	if noteFrames[1]-noteFrames[0] < 10000 || noteFrames[2]-noteFrames[1] < 10000 {
		t.Fatalf("expected ~12,000-frame 2x spacing between notes, got frames %v", noteFrames)
	}
}

func TestShortLoopDoesNotFreezeAudiblePositionOrLoseStallTracking(t *testing.T) {
	// Pass 2 Finding 6 regression: 10 ms loop (480 frames) with 100 ms lookahead
	// (4,800 frames = 10 wraps ahead) must NOT evict the segment covering audible frames!
	song := buildRichSong(t)
	sq := New(song, Config{SampleRate: 48000, LookaheadFrames: 4800})
	if !sq.SetLoop(0, 10*time.Millisecond, true) {
		t.Fatal("expected 10ms loop to be accepted")
	}
	sq.Play()

	var evs []ntaudio.Event
	for f := uint64(0); f <= 48000; f += 256 { // 1.0s = 100 loop wraps!
		evs = sq.AdvanceSlice(f, f+256, evs[:0])
	}

	snap := sq.Transport().Snapshot()
	// Query audible frames ~80 ms behind the scheduling horizon (44,160 + 120 = 2.5ms into wrap #92, +240 = 5ms, +360 = 7.5ms)
	p25 := snap.PositionAtFrame(480*92 + 120)
	p50 := snap.PositionAtFrame(480*92 + 240)
	p75 := snap.PositionAtFrame(480*92 + 360)
	if p25 != 2500*time.Microsecond || p50 != 5000*time.Microsecond || p75 != 7500*time.Microsecond {
		t.Fatalf("short-loop audible positions froze/drifted: got (%v, %v, %v), want (2.5ms, 5ms, 7.5ms)", p25, p50, p75)
	}

	// Wrap-cap nit regression: 1 ms loop at 8.0x rate (6 frames/wrap) across a 60,000-frame
	// lookahead hits maxLoopWrapsPerAdvance (4096) and must still preserve hasScheduled!
	sqFast := New(song, Config{SampleRate: 48000, LookaheadFrames: 60000, StallMarginFrames: 4800})
	sqFast.SetLoop(0, time.Millisecond, true)
	sqFast.SetRate(8.0)
	sqFast.Play()
	evs = sqFast.AdvanceSlice(0, 256, evs[:0])
	if !sqFast.hasScheduled || sqFast.scheduledUntilFrame == 0 {
		t.Fatalf("expected hasScheduled=true and scheduledUntilFrame>0 after hitting wrap cap, got %v / %d",
			sqFast.hasScheduled, sqFast.scheduledUntilFrame)
	}
}

func TestCommandsInFinalLookaheadWindow(t *testing.T) {
	// Pass 3 Findings 1, 2, & 3: exercise every transport command inside the final
	// 50 ms of a song (3.45s of a 3.50s song with 100 ms lookahead -> horizon = 3.55s).
	song := buildRichSong(t)        // Duration = 3.50s (168,000 frames @ 48 kHz)
	const finalWindowFrame = 165600 // 3.450s (50 ms before 3.500s end)

	t.Run("SeekContinuesPlaying", func(t *testing.T) {
		sq := New(song, Config{SampleRate: 48000, LookaheadFrames: 4800})
		sq.Play()
		var evs []ntaudio.Event
		for f := uint64(0); f < finalWindowFrame; f += 480 {
			evs = sq.AdvanceSlice(f, f+480, evs[:0])
		}
		// Seek from 3.45s back to 0.40s -> must stay playing and emit C4 @ 0.50s!
		sq.Seek(400 * time.Millisecond)
		sawC4 := false
		for f := uint64(finalWindowFrame); f <= finalWindowFrame+12000; f += 480 {
			evs = sq.AdvanceSlice(f, f+480, evs[:0])
			for _, ev := range evs {
				if ev.Kind == ntaudio.EventNoteOn && ev.A == 60 {
					sawC4 = true
				}
			}
		}
		if !sq.Transport().Snapshot().Playing || !sawC4 {
			t.Fatalf("Seek in final lookahead stopped playback: Playing=%v sawC4=%v",
				sq.Transport().Snapshot().Playing, sawC4)
		}
	})

	t.Run("SetLoopNearEndWrapsAndLoops", func(t *testing.T) {
		sq := New(song, Config{SampleRate: 48000, LookaheadFrames: 4800})
		sq.Play()
		var evs []ntaudio.Event
		// Advance to 1.95s (frame 93,600 -> horizon = 98,400 = 2.05s > 2.00s loopEnd!)
		for f := uint64(0); f < 93600; f += 480 {
			evs = sq.AdvanceSlice(f, f+480, evs[:0])
		}
		sq.SetLoop(0, 2*time.Second, true)
		// Advance another 3.0s (past 3.5s song Duration) -> must keep looping [0, 2s) and never finish!
		c4Count := 0
		for f := uint64(93600); f <= 93600+144000; f += 480 {
			evs = sq.AdvanceSlice(f, f+480, evs[:0])
			for _, ev := range evs {
				if ev.Kind == ntaudio.EventNoteOn && ev.A == 60 {
					c4Count++
				}
			}
		}
		if sq.IsFinished() || !sq.Transport().Snapshot().Playing || c4Count < 1 {
			t.Fatalf("SetLoop near loopEnd failed to loop: finished=%v playing=%v c4Count=%d",
				sq.IsFinished(), sq.Transport().Snapshot().Playing, c4Count)
		}
	})

	t.Run("RedundantPlayIsNoOp", func(t *testing.T) {
		sq := New(song, Config{SampleRate: 48000, LookaheadFrames: 4800})
		sq.Play()
		var evs []ntaudio.Event
		for f := uint64(0); f < finalWindowFrame; f += 480 {
			evs = sq.AdvanceSlice(f, f+480, evs[:0])
		}
		// Redundant Play() 50 ms before end MUST NOT restart from 0!
		sq.Play()
		for f := uint64(finalWindowFrame); f <= finalWindowFrame+9600; f += 480 {
			evs = sq.AdvanceSlice(f, f+480, evs[:0])
			for _, ev := range evs {
				if ev.Kind == ntaudio.EventNoteOn && ev.A == 60 {
					t.Fatal("redundant Play() in final lookahead window restarted song from 0")
				}
			}
		}
		if !sq.IsFinished() {
			t.Fatal("expected song to finish normally at 3.50s after redundant Play()")
		}
	})

	t.Run("StopInFinalWindowNextPlayWorksOnFirstTry", func(t *testing.T) {
		// Exact Finding 3b reproduction: buildRichSong has a NoteOff at 3.50s (168,000),
		// so at 3.45s (165,600) lookahead has already emitted frame 168,000.
		// Calling Stop() at 3.45s lands atFrame at 168,000 (Duration); a single
		// subsequent Play() MUST replay from 0 instead of ending immediately!
		sq := New(song, Config{SampleRate: 48000, LookaheadFrames: 4800})
		sq.Play()
		var evs []ntaudio.Event
		for f := uint64(0); f < finalWindowFrame; f += 480 {
			evs = sq.AdvanceSlice(f, f+480, evs[:0])
		}
		sq.Stop()
		evs = sq.AdvanceSlice(finalWindowFrame, finalWindowFrame+480, evs[:0])

		// Single Play() must replay C4 @ 0.50s without needing a second Play()!
		sq.Play()
		sawC4 := false
		for f := uint64(168480); f <= 168480+30000; f += 480 {
			evs = sq.AdvanceSlice(f, f+480, evs[:0])
			for _, ev := range evs {
				if ev.Kind == ntaudio.EventNoteOn && ev.A == 60 {
					sawC4 = true
				}
			}
		}
		if !sawC4 {
			t.Fatal("single Play() after Stop() in final lookahead window failed to replay")
		}
	})
}

func TestLargeFileLateShortLoopChaseIsCached(t *testing.T) {
	// Pass 3 Finding 4 regression: 100,000-event song with a 1 ms loop near the end
	// must cache the loopStart chase state and complete thousands of wraps in milliseconds
	// with zero allocations.
	s := smf.New()
	s.TimeFormat = smf.MetricTicks(480)
	var tr smf.Track
	tr.Add(0, smf.MetaTempo(120.0))
	for i := 0; i < 50000; i++ {
		tr.Add(1, smf.Message{0x90, 60, 80})
		tr.Add(1, smf.Message{0x90, 60, 0})
	}
	tr.Close(480)
	_ = s.Add(tr)
	var buf bytes.Buffer
	_, _ = s.WriteTo(&buf)
	largeSong, err := midi.Parse(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}

	loopStart := largeSong.Duration() - 10*time.Millisecond
	loopEnd := loopStart + time.Millisecond
	sq := New(largeSong, Config{SampleRate: 48000, LookaheadFrames: 24000})
	sq.SetLoop(loopStart, loopEnd, true)
	sq.Seek(loopStart)
	sq.SetRate(8.0)
	sq.Play()

	outRing := ring.New[ntaudio.Event](8192)
	t0 := time.Now()
	// First Advance caches loopChase and executes ~4,000 wraps over a 100k-event file!
	sq.AdvanceToRing(0, 256, outRing)
	outRing.Drain()
	elapsed := time.Since(t0)
	if elapsed > 250*time.Millisecond {
		t.Fatalf("late short loop on 100k-event file took %v (expected cached O(1) chase)", elapsed)
	}

	f := uint64(256)
	allocs := testing.AllocsPerRun(20, func() {
		sq.AdvanceToRing(f, f+256, outRing)
		outRing.Drain()
		f += 256
	})
	if allocs != 0 {
		t.Fatalf("cached loop wrap AdvanceToRing allocs = %v, want 0", allocs)
	}
}

func TestRapidSetRateAutomationNeverEvictsAudibleSegment(t *testing.T) {
	// Pass 3 Finding 5 regression: send 120 SetRate changes every 4 ms (192 frames)
	// while AudibleFrame trails blockStart by 120 ms (5,760 frames), asserting
	// AudiblePosition advances monotonically without snapping 100 ms ahead or freezing.
	song := buildRichSong(t)
	sq := New(song, Config{SampleRate: 48000, LookaheadFrames: 4800})
	sq.Play()

	const latencyFrames = 5760 // 120 ms render-ahead + device latency
	var evs []ntaudio.Event
	var prevAudible time.Duration

	for step := 0; step < 120; step++ {
		blockStart := uint64(step * 192) // 4 ms per step
		rate := 0.8 + 0.005*float64(step)
		sq.SetRate(rate)
		evs = sq.AdvanceSlice(blockStart, blockStart+192, evs[:0])

		var audibleFrame uint64
		if blockStart > latencyFrames {
			audibleFrame = blockStart - latencyFrames
		}
		snap := sq.Transport().Snapshot()
		if snap.Segments[0].StartFrame > audibleFrame {
			t.Fatalf("step %d: Segments[0].StartFrame (%d) evicted past audibleFrame (%d)!",
				step, snap.Segments[0].StartFrame, audibleFrame)
		}
		got := snap.PositionAtFrame(audibleFrame)
		if got < prevAudible {
			t.Fatalf("step %d: AudiblePosition went backwards (%v < %v)", step, got, prevAudible)
		}
		// Between adjacent 4 ms (192-frame) steps at rate <= 1.4x, audible position
		// can advance at most ~6 ms; a forward snap of >20 ms indicates segment eviction!
		if audibleFrame > 0 && got-prevAudible > 20*time.Millisecond {
			t.Fatalf("step %d: AudiblePosition snapped forward by %v (%v -> %v)",
				step, got-prevAudible, prevAudible, got)
		}
		prevAudible = got
	}
}

func TestCommandPairsInFinalLookaheadAndMidSongMatrix(t *testing.T) {
	// Pass 4 Findings 3, 4 & Nit 1 regression:
	// 1. SetRate(2.0) followed immediately by SetLoop(0, 2s, true) must preserve 2.0x
	//    rate from the shared atFrame pivot without pruning the rate segment or clamping notes.
	// 2. SetRate in the final lookahead window of a trailing-tail song (last note @ 3.0s,
	//    EndOfTrack @ 4.0s) must finish at the true rate-adjusted endFrame without 100 ms delay.
	// 3. Stopped Seek must preserve draining audible history (< atFrame).
	// 4. Exhaustive 5x5 matrix of all command pairs (Play, Stop, Seek, SetLoop, SetRate)
	//    in both mid-song and final-lookahead windows verifying strict invariants:
	//    monotonic Event.Frames, strictly increasing segment StartFrames, and zero stuck notes on Stop.

	// Build a 4.0s song whose last NoteOff is at 3.0s (leaving a 1.0s silent tail before EndOfTrack).
	s := smf.New()
	s.TimeFormat = smf.MetricTicks(480) // 960 ticks = 1.0s
	var tr smf.Track
	tr.Add(0, smf.MetaTempo(120.0))
	tr.Add(0, smf.Message{0xB0, ntaudio.CCRPNMSB, 0})
	tr.Add(0, smf.Message{0xB0, ntaudio.CCRPNLSB, 0})
	tr.Add(0, smf.Message{0xB0, ntaudio.CCDataEntryMSB, 2})
	// NRPN followed by CC6=64 (exercises Finding 1 in buildChaseSnapshot too!)
	tr.Add(0, smf.Message{0xB0, ntaudio.CCNRPNMSB, 1})
	tr.Add(0, smf.Message{0xB0, ntaudio.CCNRPNLSB, 32})
	tr.Add(0, smf.Message{0xB0, ntaudio.CCDataEntryMSB, 64})
	tr.Add(480, smf.Message{0x90, 60, 90}) // 0.5s
	tr.Add(480, smf.Message{0x90, 64, 90}) // 1.0s
	tr.Add(480, smf.Message{0x90, 60, 0})  // 1.5s
	tr.Add(480, smf.Message{0x90, 64, 0})  // 2.0s
	tr.Add(480, smf.Message{0x90, 67, 90}) // 2.5s
	tr.Add(480, smf.Message{0x90, 67, 0})  // 3.0s
	tr.Close(960)                          // EndOfTrack @ 4.0s (192,000 frames)
	_ = s.Add(tr)
	var buf bytes.Buffer
	_, _ = s.WriteTo(&buf)
	tailSong, err := midi.Parse(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}

	t.Run("SetRateThenSetLoopKeepsPivotAndSpacing", func(t *testing.T) {
		sq := New(tailSong, Config{SampleRate: 48000, LookaheadFrames: 4800})
		sq.Play()
		var evs []ntaudio.Event
		evs = sq.AdvanceSlice(0, 480, evs[:0]) // schedules lookahead through 5,280 (< 0.5s = 24,000)

		sq.SetRate(2.0)
		sq.SetLoop(0, 2*time.Second, true)

		var c4Frame, e4Frame uint64
		for f := uint64(480); f <= 48000; f += 480 {
			evs = sq.AdvanceSlice(f, f+480, evs[:0])
			for _, ev := range evs {
				if ev.Kind == ntaudio.EventNoteOn && ev.A == 60 && c4Frame == 0 {
					c4Frame = ev.Frame
				}
				if ev.Kind == ntaudio.EventNoteOn && ev.A == 64 && e4Frame == 0 {
					e4Frame = ev.Frame
				}
			}
		}
		// C4 (0.5s) and E4 (1.0s) are 0.5s apart in media time -> 0.25s = 12,000 frames at 2.0x!
		if e4Frame <= c4Frame || e4Frame-c4Frame != 12000 {
			t.Fatalf("SetRate(2.0)+SetLoop spacing = %d (%d -> %d), want 12000",
				e4Frame-c4Frame, c4Frame, e4Frame)
		}
	})

	t.Run("SetRateInFinalLookaheadFinishesWithoutDelay", func(t *testing.T) {
		sq := New(tailSong, Config{SampleRate: 48000, LookaheadFrames: 4800})
		sq.Play()
		var evs []ntaudio.Event
		// Advance to 3.95s (frame 189,600; 50 ms = 2,400 frames left at 1.0x; horizon = 4.05s > 4.0s!)
		for f := uint64(0); f < 189600; f += 240 {
			evs = sq.AdvanceSlice(f, f+240, evs[:0])
		}
		// Double rate for the last 50 ms -> must finish in 25 ms (1,200 frames -> frame 190,800),
		// NOT delayed to horizon 194,400!
		sq.SetRate(2.0)
		var finishBlockEnd uint64
		for f := uint64(189600); f <= 195000; f += 240 {
			evs = sq.AdvanceSlice(f, f+240, evs[:0])
			if sq.IsFinished() {
				finishBlockEnd = f + 240
				break
			}
		}
		if finishBlockEnd != 190800 {
			t.Fatalf("song finished at frame %d, want exact 190800 (no 100ms lookahead delay)", finishBlockEnd)
		}
	})

	t.Run("StoppedSeekPreservesDrainingAudibleHistory", func(t *testing.T) {
		sq := New(tailSong, Config{SampleRate: 48000, LookaheadFrames: 4800})
		sq.Play()
		var evs []ntaudio.Event
		for f := uint64(0); f < 48000; f += 480 { // play 0..1.0s
			evs = sq.AdvanceSlice(f, f+480, evs[:0])
		}
		sq.Stop()
		evs = sq.AdvanceSlice(48000, 48480, evs[:0])
		// Seek to 2.5s while stopped at frame 48,480; AudibleFrame at 46,080 (0.96s) is still draining!
		sq.Seek(2500 * time.Millisecond)
		evs = sq.AdvanceSlice(48480, 48960, evs[:0])

		snap := sq.Transport().Snapshot()
		if got := snap.PositionAtFrame(46080); got != 960*time.Millisecond {
			t.Fatalf("draining audible frame 46080 jumped to %v on stopped Seek, want 960ms", got)
		}
		if got := snap.PositionAtFrame(48960); got != 2500*time.Millisecond {
			t.Fatalf("post-seek frame 48960 = %v, want 2.5s", got)
		}
	})

	t.Run("CommandPairMatrixInMidAndFinalWindows", func(t *testing.T) {
		type cmdEntry struct {
			name string
			fn   func(*Sequencer)
		}
		cmds := []cmdEntry{
			{"Play", func(sq *Sequencer) { sq.Play() }},
			{"Stop", func(sq *Sequencer) { sq.Stop() }},
			{"Seek1s", func(sq *Sequencer) { sq.Seek(time.Second) }},
			{"Loop0_2s", func(sq *Sequencer) { sq.SetLoop(0, 2*time.Second, true) }},
			{"Rate1_5x", func(sq *Sequencer) { sq.SetRate(1.5) }},
		}

		for _, startAt := range []uint64{48000, 189600} { // 1.00s mid-song AND 3.95s final lookahead!
			for _, c1 := range cmds {
				for _, c2 := range cmds {
					sq := New(tailSong, Config{SampleRate: 48000, LookaheadFrames: 4800})
					sq.Play()
					var evs []ntaudio.Event
					var lastFrame uint64
					trk := newChannelTracker()

					for f := uint64(0); f < startAt; f += 480 {
						evs = sq.AdvanceSlice(f, f+480, evs[:0])
						for _, ev := range evs {
							if ev.Frame < lastFrame {
								t.Fatalf("%s+%s@%d: non-monotonic frame %d < %d", c1.name, c2.name, startAt, ev.Frame, lastFrame)
							}
							lastFrame = ev.Frame
							trk.apply(ev)
						}
					}

					// Fire command pair in the same block AND step forward 0.5s
					c1.fn(sq)
					c2.fn(sq)
					for f := startAt; f < startAt+24000; f += 480 {
						evs = sq.AdvanceSlice(f, f+480, evs[:0])
						for _, ev := range evs {
							if ev.Frame < lastFrame {
								t.Fatalf("%s+%s@%d: post-pair non-monotonic frame %d < %d", c1.name, c2.name, startAt, ev.Frame, lastFrame)
							}
							lastFrame = ev.Frame
							trk.apply(ev)
						}
					}

					// Verify segment StartFrames are strictly increasing
					snap := sq.Transport().Snapshot()
					for i := 1; i < snap.SegmentCount; i++ {
						if snap.Segments[i].StartFrame <= snap.Segments[i-1].StartFrame {
							t.Fatalf("%s+%s@%d: disordered segments %+v",
								c1.name, c2.name, startAt, snap.Segments[:snap.SegmentCount])
						}
					}

					// Verify final Stop leaves zero hanging notes
					sq.Stop()
					evs = sq.AdvanceSlice(startAt+24000, startAt+24480, evs[:0])
					for _, ev := range evs {
						trk.apply(ev)
					}
					for ch := 0; ch < 16; ch++ {
						for k := 0; k < 128; k++ {
							if trk.notesOn[ch][k] {
								t.Fatalf("%s+%s@%d: stuck note ch=%d key=%d", c1.name, c2.name, startAt, ch, k)
							}
						}
					}
				}
			}
		}
	})
}

func TestConcurrentMultiProducerTransportCommandsRaceFreeNoLostCommand(t *testing.T) {
	song := buildRichSong(t)
	sq := New(song, Config{
		SampleRate:      48000,
		CommandCapacity: 4096,
	})
	outRing := ring.New[ntaudio.Event](8192)

	var producersWG sync.WaitGroup
	const numProducers = 8
	const perProducer = 120
	var accepted atomic.Int64

	// Launch AdvanceToRing consumer concurrently with 8 multi-producer goroutines:
	var stopConsumer atomic.Bool
	var nextBlockFrame atomic.Uint64
	var consumerWG sync.WaitGroup
	consumerWG.Add(1)
	go func() {
		defer consumerWG.Done()
		var f uint64
		for !stopConsumer.Load() {
			sq.AdvanceToRing(f, f+256, outRing)
			for {
				if _, ok := outRing.TryPop(); !ok {
					break
				}
			}
			f += 256
			nextBlockFrame.Store(f)
			time.Sleep(200 * time.Microsecond)
		}
	}()

	producersWG.Add(numProducers)
	for g := 0; g < numProducers; g++ {
		go func(id int) {
			defer producersWG.Done()
			for i := 0; i < perProducer; i++ {
				var ok bool
				switch (id + i) % 5 {
				case 0:
					ok = sq.Play()
				case 1:
					ok = sq.Seek(time.Duration((i%20)*50) * time.Millisecond)
				case 2:
					ok = sq.SetRate(1.0 + float64(i%5)*0.1)
				case 3:
					ok = sq.SetLoop(0, time.Second, i%2 == 0)
				case 4:
					ok = sq.Stop()
				}
				if ok {
					accepted.Add(1)
				}
			}
		}(g)
	}
	producersWG.Wait()

	// Final deterministic command after all producers finish must never be lost:
	if !sq.SetRate(1.75) || !sq.Seek(500*time.Millisecond) || !sq.Play() {
		t.Fatal("expected final deterministic commands to enqueue")
	}
	time.Sleep(5 * time.Millisecond)
	stopConsumer.Store(true)
	consumerWG.Wait()

	// Drain one final Advance block to settle snapshot:
	var evs []ntaudio.Event
	endF := nextBlockFrame.Load()
	_ = sq.AdvanceSlice(endF, endF+256, evs)
	snap := sq.Transport().Snapshot()
	if !snap.Playing || math.Abs(snap.Rate-1.75) > 1e-6 {
		t.Fatalf("expected final Play + Rate=1.75 to stick without slot corruption, got %+v", snap)
	}
	if accepted.Load() != numProducers*perProducer {
		t.Fatalf("expected all %d commands accepted into 4096-slot ring, got %d", numProducers*perProducer, accepted.Load())
	}
}

func TestSequencerChasePreservesLiveProgramWhileRestoringSongAutomatedVolume(t *testing.T) {
	makeSong := func(populate func(tr *smf.Track)) *midi.File {
		s := smf.New()
		s.TimeFormat = smf.MetricTicks(480)
		var tr smf.Track
		populate(&tr)
		if err := s.Add(tr); err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		if _, err := s.WriteTo(&buf); err != nil {
			t.Fatal(err)
		}
		parsed, err := midi.Parse(buf.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		return parsed
	}

	// 1. Note-only song (no ProgramChange, Volume, or Pan events in the MIDI file):
	// Live-selected Program/Bank/Volume/Pan MUST survive Play, Seek, and Loop wraps!
	noteOnlySong := makeSong(func(tr *smf.Track) {
		tr.Add(0, smf.MetaTempo(120))
		tr.Add(0, smf.Message{0x90, 60, 100})
		tr.Add(240, smf.Message{0x80, 60, 0})
		tr.Add(240, smf.Message{0x90, 64, 100})
		tr.Add(480, smf.Message{0x80, 64, 0})
		tr.Close(0)
	})

	sq := New(noteOnlySong, Config{SampleRate: 48000, LookaheadFrames: 480})
	trk := newChannelTracker()
	// User selects Guitar (prog=24, bankMSB=1), Volume=82, Pan=18 live before/during playback:
	trk.apply(ntaudio.ProgramBankEvent(0, 0, 0, 1, 0, 24))
	trk.apply(ntaudio.CCEvent(0, 0, 0, ntaudio.CCVolume, 82))
	trk.apply(ntaudio.CCEvent(0, 0, 0, ntaudio.CCPan, 18))

	sq.SetLoop(0, 500*time.Millisecond, true)
	sq.Play()

	var evs []ntaudio.Event
	var frame uint64
	for step := 0; step < 300; step++ { // > 1.5 s -> multiple loop wraps!
		if step == 80 {
			sq.Seek(200 * time.Millisecond)
		}
		evs = sq.AdvanceSlice(frame, frame+256, evs[:0])
		for _, ev := range evs {
			trk.apply(ev)
		}
		frame += 256
	}
	if trk.prog[0] != 24 || trk.cc[0][ntaudio.CCBankSelectMSB] != 1 {
		t.Fatalf("sequencer seek/loop clobbered live-selected program/bank: got prog=%d bank=%d, want 24/1",
			trk.prog[0], trk.cc[0][ntaudio.CCBankSelectMSB])
	}
	if trk.cc[0][ntaudio.CCVolume] != 82 || trk.cc[0][ntaudio.CCPan] != 18 {
		t.Fatalf("sequencer seek/loop clobbered live volume/pan: got vol=%d pan=%d, want 82/18",
			trk.cc[0][ntaudio.CCVolume], trk.cc[0][ntaudio.CCPan])
	}

	// 2. Song that fades CC7 (Volume) down to 0 late in the timeline without setting CC7=100 at t=0:
	// Seeking back or looping to t=0 MUST restore GM default CC7=100 on ch 0 while still preserving
	// live-selected Program=24 on ch 0!
	fadeOutSong := makeSong(func(tr *smf.Track) {
		tr.Add(0, smf.MetaTempo(120))
		tr.Add(0, smf.Message{0x90, 60, 100})
		tr.Add(480, smf.Message{0xB0, ntaudio.CCVolume, 0}) // fade to 0 at 500 ms
		tr.Add(480, smf.Message{0x80, 60, 0})               // end at 1000 ms
		tr.Close(0)
	})

	sqFade := New(fadeOutSong, Config{SampleRate: 48000, LookaheadFrames: 480})
	trkFade := newChannelTracker()
	trkFade.apply(ntaudio.ProgramEvent(0, 0, 0, 24))

	sqFade.Play()
	frame = 0
	// Advance past 600 ms so CC7=0 has been emitted:
	for frame < 32000 {
		evs = sqFade.AdvanceSlice(frame, frame+256, evs[:0])
		for _, ev := range evs {
			trkFade.apply(ev)
		}
		frame += 256
	}
	if trkFade.cc[0][ntaudio.CCVolume] != 0 {
		t.Fatalf("expected CC7=0 after fade-out point, got %d", trkFade.cc[0][ntaudio.CCVolume])
	}

	// Seek back to 100 ms (before CC7=0): Volume must restore to GM 100 while live Program=24 stays!
	sqFade.Seek(100 * time.Millisecond)
	evs = sqFade.AdvanceSlice(frame, frame+256, evs[:0])
	for _, ev := range evs {
		trkFade.apply(ev)
	}
	if trkFade.cc[0][ntaudio.CCVolume] != 100 {
		t.Fatalf("seek before fade-out did not restore GM Volume=100: got %d", trkFade.cc[0][ntaudio.CCVolume])
	}
	if trkFade.prog[0] != 24 {
		t.Fatalf("seek clobbered live Program=24 on song with no ProgramChange: got %d", trkFade.prog[0])
	}
}

func TestSequencerRateOrLoopChangeNearWrapNeverBurstsLoopNotes(t *testing.T) {
	// Finding 4 regression: build a song with 8 distinct notes spaced across [10ms, 80ms]
	// in a 100ms loop where lookahead wraps s.nextIdx to loopStart slightly before
	// evalSegmentPosition's microsecond rounding reaches loopEnd!
	s := smf.New()
	s.TimeFormat = smf.MetricTicks(480) // 120 BPM => 960 ticks/sec => 96 ticks = 100ms
	var tr smf.Track
	tr.Add(0, smf.MetaTempo(120.0))
	prevTick := uint32(0)
	for i := 0; i < 8; i++ {
		onTick := uint32(10 + i*10) // ~10.4ms apart
		offTick := onTick + 4
		key := byte(60 + i)
		tr.Add(onTick-prevTick, smf.Message{0x90, key, 100})
		tr.Add(offTick-onTick, smf.Message{0x90, key, 0})
		prevTick = offTick
	}
	tr.Close(96 - prevTick) // EndOfTrack at tick 96 = 100ms
	if err := s.Add(tr); err != nil {
		t.Fatal(err)
	}
	var smfBuf bytes.Buffer
	if _, err := s.WriteTo(&smfBuf); err != nil {
		t.Fatal(err)
	}
	song, err := midi.Parse(smfBuf.Bytes())
	if err != nil {
		t.Fatal(err)
	}

	// Sweep exact block boundaries around the 100ms (4800-frame) wrap, including fractional rates
	// (e.g. 1.0001, 1.3333333, 0.9999) where evalSegmentPosition microsecond truncation diverges
	// from s.mediaNsToFrame(s.loopEndNs), and test SetRate / no-op SetRate / SetLoop right on the boundary:
	rates := []float64{1.0, 1.0001, 0.9999, 1.333333333333, 0.777777777777, 1.5}
	for ri, initialRate := range rates {
		for offset := -64; offset <= 64; offset++ {
			sq := New(song, Config{
				SampleRate:      48000,
				Target:          1,
				LookaheadFrames: 32,
			})
			sq.SetRate(initialRate)
			sq.SetLoop(0, 100*time.Millisecond, true)
			sq.Play()

			wrapApprox := uint64(float64(4800) / initialRate)
			triggerBlock := uint64(0)
			if int64(wrapApprox)+int64(offset) > 16 {
				triggerBlock = uint64(int64(wrapApprox) + int64(offset))
			}

			var scratch [256]ntaudio.Event
			fired := false
			for f := uint64(0); f < wrapApprox+512; f += 8 {
				if !fired && f+32 >= triggerBlock {
					fired = true
					switch (ri + offset + 128) % 3 {
					case 0:
						sq.SetRate(initialRate * 1.05)
					case 1:
						sq.SetRate(initialRate) // no-op rate value!
					case 2:
						sq.SetLoop(0, 105*time.Millisecond, true)
					}
				}
				evs := sq.AdvanceSlice(f, f+8, scratch[:0])
				// Count NoteOn events emitted within this 8-frame (0.16ms) slice — notes are 10ms apart,
				// so at most 1 NoteOn can ever legitimately fire in a single 8-frame slice!
				noteOns := 0
				for _, ev := range evs {
					if ev.Kind == ntaudio.EventNoteOn {
						noteOns++
					}
				}
				if noteOns > 1 {
					t.Fatalf("Finding 4: burst of %d NoteOn events in single 8-frame slice at f=%d (initialRate=%v, offset=%d)",
						noteOns, f, initialRate, offset)
				}
			}
		}
	}
}

func buildZeroDurationSong(t *testing.T) *midi.File {
	t.Helper()
	s := smf.New()
	s.TimeFormat = smf.MetricTicks(480)
	var tr smf.Track
	tr.Add(0, smf.MetaTempo(120.0))
	tr.Add(0, smf.Message{0xB0, 1, 64})
	tr.Close(0)
	if err := s.Add(tr); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if _, err := s.WriteTo(&buf); err != nil {
		t.Fatal(err)
	}
	song, err := midi.Parse(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	return song
}

// TestSequencerDesiredStateAndFutureEndReplay verifies lock-free DesiredState
// updates (including Play scheduled at a future lookahead frame just past the
// end of a non-looping song, and 20,000 concurrent seeks during live Advance).
func TestSequencerDesiredStateAndFutureEndReplay(t *testing.T) {
	richSong := buildRichSong(t) // 1.0s = 48,000 frames @ 48 kHz

	// 1. Finding #3: Play scheduled at ApplyAtFrame = 51,312 (just past endFrame = 48,000)
	// while current block is [46,512..46,768) with LookaheadFrames = 4,800:
	sq := New(richSong, Config{
		SampleRate:      48000,
		Target:          1,
		LookaheadFrames: 4800,
	})
	sq.Play()
	var scratch [512]ntaudio.Event
	var f uint64
	for f < 46512 {
		step := min(uint64(256), 46512-f)
		_ = sq.AdvanceSlice(f, f+step, scratch[:0])
		f += step
	}
	// Schedule replay from 0 at frame 51,312 (past song end at 48,000) via control Transport:
	ctrlTr := ntaudio.NewTransport(48000)
	replaySeg := ntaudio.TransportSegment{
		Playing:       true,
		CmdID:         1,
		StartFrame:    51312,
		StartPos:      0,
		EndPos:        richSong.Duration(),
		Rate:          1.0,
		SeekEpoch:     2,
		EpochStartPos: 0,
	}
	ctrlSnap := ntaudio.TransportSnapshot{
		Playing:      true,
		AnchorFrame:  51312,
		AnchorPos:    0,
		Rate:         1.0,
		SampleRate:   48000,
		SegmentCount: 1,
	}
	ctrlSnap.Segments[0] = replaySeg
	ctrlTr.Publish(ctrlSnap)
	sq.SetControlTransport(ctrlTr, sq.SessionEpoch(), 1)

	for f < 56000 {
		_ = sq.AdvanceSlice(f, f+256, scratch[:0])
		f += 256
	}
	snap := sq.Transport().Snapshot()
	seg := snap.ActiveSegmentAtFrame(52000)
	if !snap.Playing || sq.IsFinished() || seg.SeekEpoch != 2 || seg.StartFrame != 51312 || seg.StartPos != 0 {
		t.Fatalf("future Play past song end failed: playing=%v fin=%v seg=%+v", snap.Playing, sq.IsFinished(), seg)
	}

	// 2. 20,000 concurrent control-transport seeks while AdvanceSlice runs concurrently
	// MUST produce exact SeekEpoch == 20,001 (never double-counting and never spinning)!
	sqConc := New(richSong, Config{
		SampleRate:      48000,
		Target:          1,
		LookaheadFrames: 480,
	})
	concCtrl := ntaudio.NewTransport(48000)
	sessEp := sqConc.SessionEpoch()
	var stopAdv atomic.Bool
	var wg sync.WaitGroup
	wg.Add(1)
	var curF atomic.Uint64
	var publishedMaxEpoch atomic.Uint64
	publishedMaxEpoch.Store(1)
	var seenEpochs []uint64
	var epochViolation atomic.Uint64
	go func() {
		defer wg.Done()
		var local [512]ntaudio.Event
		var cf uint64
		var lastSeen uint64 = 1
		for !stopAdv.Load() {
			pubBefore := publishedMaxEpoch.Load()
			_ = sqConc.AdvanceSlice(cf, cf+128, local[:0])
			pubAfter := publishedMaxEpoch.Load()
			cf += 128
			curF.Store(cf)
			sn := sqConc.Transport().Snapshot()
			ep := sn.ActiveSegmentAtFrame(sn.AnchorFrame).SeekEpoch
			if ep < lastSeen || ep > pubAfter {
				epochViolation.Store(ep)
			}
			if ep != lastSeen {
				seenEpochs = append(seenEpochs, ep)
				lastSeen = ep
			}
			if cf&2047 == 0 {
				runtime.Gosched()
			}
			_ = pubBefore
		}
	}()
	rng := rand.New(rand.NewSource(42))
	for i := uint64(1); i <= 20000; i++ {
		pos := time.Duration(rng.Intn(900)) * time.Millisecond
		var cs ntaudio.TransportSnapshot
		cs.Playing = true
		cs.AnchorPos = pos
		cs.Rate = 1.0
		cs.SampleRate = 48000
		cs.SegmentCount = 1
		cs.Segments[0] = ntaudio.TransportSegment{
			Playing:       true,
			ExplicitSeek:  true,
			CmdID:         i,
			StartPos:      pos,
			Rate:          1.0,
			SeekEpoch:     i + 1,
			EpochStartPos: pos,
		}
		publishedMaxEpoch.Store(i + 1)
		concCtrl.Publish(cs)
		sqConc.SetControlTransport(concCtrl, sessEp, i)
		if i%2000 == 0 && i < 20000 {
			for sqConc.AppliedCtrlCmdID() < i {
				runtime.Gosched()
			}
		}
	}
	stopAdv.Store(true)
	wg.Wait()

	endF := curF.Load()
	for range 4 {
		_ = sqConc.AdvanceSlice(endF, endF+256, scratch[:0])
		endF += 256
	}
	if bad := epochViolation.Load(); bad != 0 {
		t.Fatalf("concurrent 20,000 seeks observed out-of-bounds/regressing SeekEpoch = %d!", bad)
	}
	if len(seenEpochs) < 9 {
		t.Fatalf("expected >= 9 intermediate concurrent SeekEpoch transitions, got %d (%v)", len(seenEpochs), seenEpochs)
	}
	finalSnap := sqConc.Transport().Snapshot()
	finalSeg := finalSnap.ActiveSegmentAtFrame(finalSnap.AnchorFrame)
	if finalSeg.SeekEpoch != 20001 {
		t.Fatalf("concurrent 20,000 seeks produced SeekEpoch = %d, want 20001!", finalSeg.SeekEpoch)
	}
}

func TestSequencerRound10MultiSegmentLateAndPauseResume(t *testing.T) {
	// Build an 80-note song with 80 distinct MIDI keys (20..99) every 50 ms across 4.0 s:
	s80 := smf.New()
	s80.TimeFormat = smf.MetricTicks(480)
	var tr80 smf.Track
	tr80.Add(0, smf.MetaTempo(120.0))
	var curTick uint32
	for i := 0; i < 80; i++ {
		onTick := uint32(i * 48)
		offTick := onTick + 24
		key := byte(20 + i)
		tr80.Add(onTick-curTick, smf.Message{0x90, key, 100})
		tr80.Add(offTick-onTick, smf.Message{0x80, key, 0})
		curTick = offTick
	}
	tr80.Close(24)
	if err := s80.Add(tr80); err != nil {
		t.Fatal(err)
	}
	var smfBuf bytes.Buffer
	if _, err := s80.WriteTo(&smfBuf); err != nil {
		t.Fatal(err)
	}
	song80, err := midi.Parse(smfBuf.Bytes())
	if err != nil {
		t.Fatalf("midi.Parse failed: %v", err)
	}

	// 1. Multi-segment control timeline: Play at F1=1000 and Stop at F2=6000 both queued
	// before rendering reaches 1000 MUST NOT lose the Play over [1000, 6000)!
	sqMulti := New(song80, Config{
		SampleRate:      48000,
		Target:          1,
		LookaheadFrames: 960,
	})
	ctrl := ntaudio.NewTransport(48000)
	var multiSnap ntaudio.TransportSnapshot
	multiSnap.Playing = false
	multiSnap.AnchorFrame = 6000
	multiSnap.AnchorPos = time.Duration(5000) * time.Second / 48000
	multiSnap.Rate = 1.0
	multiSnap.SampleRate = 48000
	multiSnap.SegmentCount = 2
	multiSnap.Segments[0] = ntaudio.TransportSegment{
		Playing:       true,
		CmdID:         1,
		StartFrame:    1000,
		StartPos:      0,
		EndPos:        song80.Duration(),
		Rate:          1.0,
		SeekEpoch:     1,
		EpochStartPos: 0,
	}
	multiSnap.Segments[1] = ntaudio.TransportSegment{
		Playing:       false,
		CmdID:         2,
		StartFrame:    6000,
		StartPos:      multiSnap.AnchorPos,
		EndPos:        song80.Duration(),
		Rate:          1.0,
		SeekEpoch:     1,
		EpochStartPos: 0,
		EpochProgress: multiSnap.AnchorPos,
	}
	ctrl.Publish(multiSnap)
	sqMulti.SetControlTransport(ctrl, sqMulti.SessionEpoch(), 2)

	var gotEvs []ntaudio.Event
	for f := uint64(0); f < 8000; f += 256 {
		gotEvs = sqMulti.AdvanceSlice(f, f+256, gotEvs)
	}
	noteOnCount := 0
	for _, ev := range gotEvs {
		if ev.Kind == ntaudio.EventNoteOn && ev.B > 0 {
			if ev.Frame < 1000 || ev.Frame >= 6000 {
				t.Fatalf("unexpected NoteOn frame %d outside [1000, 6000)", ev.Frame)
			}
			noteOnCount++
		}
	}
	if noteOnCount != 3 { // 0ms (@1000), 50ms (@3400), 100ms (@5800)
		t.Fatalf("multi-segment Play->Stop lost notes: got %d NoteOns, want 3", noteOnCount)
	}

	// 2. Late control segment landing (atFrame > effAt):
	// (a) Newly enabled loop [50ms, 150ms) scheduled at effAt=4800 (pos=100ms < 150ms)
	// landing late at blockStart=9600 (pos=200ms >= 150ms) MUST wrap into [50ms, 150ms)!
	sqLateLoop := New(song80, Config{
		SampleRate:       48000,
		Target:           1,
		DisableLookahead: true,
	})
	sqLateLoop.Play()
	var scratch [512]ntaudio.Event
	_ = sqLateLoop.AdvanceSlice(0, 9600, scratch[:0])
	loopCtrl := ntaudio.NewTransport(48000)
	var loopSnap ntaudio.TransportSnapshot
	loopSnap.Playing = true
	loopSnap.LoopEnabled = true
	loopSnap.LoopStart = 50 * time.Millisecond
	loopSnap.LoopEnd = 150 * time.Millisecond
	loopSnap.Rate = 1.0
	loopSnap.SampleRate = 48000
	loopSnap.AnchorFrame = 4800
	loopSnap.AnchorPos = 100 * time.Millisecond
	loopSnap.SegmentCount = 1
	loopSnap.Segments[0] = ntaudio.TransportSegment{
		Playing:       true,
		LoopEnabled:   true,
		CmdID:         1,
		StartFrame:    4800,
		StartPos:      100 * time.Millisecond,
		LoopStart:     50 * time.Millisecond,
		LoopEnd:       150 * time.Millisecond,
		Rate:          1.0,
		SeekEpoch:     1,
		EpochProgress: 100 * time.Millisecond,
	}
	loopCtrl.Publish(loopSnap)
	sqLateLoop.SetControlTransport(loopCtrl, sqLateLoop.SessionEpoch(), 1)
	_ = sqLateLoop.AdvanceSlice(9600, 19200, scratch[:0])
	posAfterLateLoop := sqLateLoop.Transport().Snapshot().PositionAtFrame(19200)
	if posAfterLateLoop < 50*time.Millisecond || posAfterLateLoop >= 150*time.Millisecond {
		t.Fatalf("late SetLoop ignored newly enabled loop: pos at 19200 = %v, want inside [50ms, 150ms)", posAfterLateLoop)
	}

	// (b) Late Stop scheduled at effAt=4800 (100ms) landing at blockStart=9600 (200ms)
	// MUST commit retroactively to StartPos (100ms) so multi-song transports stay in lockstep!
	sqLateStop := New(song80, Config{
		SampleRate:       48000,
		Target:           1,
		DisableLookahead: true,
	})
	sqLateStop.Play()
	_ = sqLateStop.AdvanceSlice(0, 9600, scratch[:0])
	stopCtrl := ntaudio.NewTransport(48000)
	var stopSnap ntaudio.TransportSnapshot
	stopSnap.Playing = false
	stopSnap.Rate = 1.0
	stopSnap.SampleRate = 48000
	stopSnap.AnchorFrame = 4800
	stopSnap.AnchorPos = 100 * time.Millisecond
	stopSnap.SegmentCount = 1
	stopSnap.Segments[0] = ntaudio.TransportSegment{
		Playing:       false,
		CmdID:         1,
		StartFrame:    4800,
		StartPos:      100 * time.Millisecond,
		Rate:          1.0,
		SeekEpoch:     1,
		EpochProgress: 100 * time.Millisecond,
	}
	stopCtrl.Publish(stopSnap)
	sqLateStop.SetControlTransport(stopCtrl, sqLateStop.SessionEpoch(), 1)
	_ = sqLateStop.AdvanceSlice(9600, 9856, scratch[:0])
	posAfterLateStop := sqLateStop.Transport().Snapshot().PositionAtFrame(9856)
	if posAfterLateStop != 100*time.Millisecond {
		t.Fatalf("late Stop position mismatch: got %v, want 100ms", posAfterLateStop)
	}

	// 3. Pause and resume across 130+ cycles at non-unity playback rates MUST NOT drop any notes!
	for _, rate := range []float64{1.7, 0.7, 1.3, 0.37, 2.3} {
		sqPR := New(song80, Config{
			SampleRate:      48000,
			Target:          1,
			LookaheadFrames: 1200,
		})
		prCtrl := ntaudio.NewTransport(48000)
		prSess := sqPR.SessionEpoch()
		var cmdID uint64
		publishSeg := func(playing bool, atF uint64, pos time.Duration, prog time.Duration) {
			cmdID++
			var s ntaudio.TransportSnapshot
			s.Playing = playing
			s.AnchorFrame = atF
			s.AnchorPos = pos
			s.Rate = rate
			s.SampleRate = 48000
			s.SegmentCount = 1
			s.Segments[0] = ntaudio.TransportSegment{
				Playing:       playing,
				CmdID:         cmdID,
				StartFrame:    atF,
				StartPos:      pos,
				EndPos:        song80.Duration(),
				Rate:          rate,
				SeekEpoch:     1,
				EpochProgress: prog,
			}
			prCtrl.Publish(s)
			sqPR.SetControlTransport(prCtrl, prSess, cmdID)
		}

		publishSeg(true, 0, 0, 0)
		var allEvs []ntaudio.Event
		var cf uint64
		rngPR := rand.New(rand.NewSource(int64(rate * 1000)))
		cycles := 0
		for !sqPR.IsFinished() && cf < 48000*30 {
			step := uint64(128 + rngPR.Intn(256))
			allEvs = sqPR.AdvanceSlice(cf, cf+step, allEvs)
			cf += step
			curSnap := sqPR.EffectiveTransport().Snapshot()
			if curSnap.Playing && !curSnap.Finished && cycles < 130 && rngPR.Intn(3) == 0 {
				stopAt := max(cf+sqPR.cfg.LookaheadFrames, sqPR.LastEmittedFrame())
				// Also test stopping right on exact note frames!
				if cycles%2 == 0 {
					stopAt = cf + sqPR.cfg.LookaheadFrames + uint64(rngPR.Intn(64))
				}
				st := curSnap.StateAtFrame(stopAt)
				if st.Position < song80.Duration() {
					publishSeg(false, stopAt, st.Position, st.EpochProgress)
					for cf < stopAt+256 {
						allEvs = sqPR.AdvanceSlice(cf, cf+128, allEvs)
						cf += 128
					}
					resumeAt := cf + 64
					publishSeg(true, resumeAt, st.Position, st.EpochProgress)
					cycles++
				}
			}
		}
		// Count per-note strictly positive sounding durations (offFrame > onFrame):
		assertExact80Notes := func(evs []ntaudio.Event) {
			t.Helper()
			activeAt := make(map[uint8]uint64)
			var perKey [128]int
			for _, ev := range evs {
				switch ev.Kind {
				case ntaudio.EventNoteOn:
					if ev.B > 0 {
						activeAt[ev.A] = ev.Frame + 1 // +1 sentinel for frame 0
					} else if onF1, ok := activeAt[ev.A]; ok {
						if ev.Frame > onF1-1 {
							perKey[ev.A]++
						}
						delete(activeAt, ev.A)
					}
				case ntaudio.EventNoteOff:
					if onF1, ok := activeAt[ev.A]; ok {
						if ev.Frame > onF1-1 {
							perKey[ev.A]++
						}
						delete(activeAt, ev.A)
					}
				case ntaudio.EventAllNotesOff, ntaudio.EventAllSoundOff:
					for k, onF1 := range activeAt {
						if ev.Frame > onF1-1 {
							perKey[k]++
						}
						delete(activeAt, k)
					}
				}
			}
			for i := 0; i < 80; i++ {
				key := uint8(20 + i)
				if perKey[key] != 1 {
					t.Fatalf("rate=%v pause/resume (%d cycles): note %d (MIDI key %d) sounded %d times, want exact 1!", rate, cycles, i, key, perKey[key])
				}
			}
		}
		assertExact80Notes(allEvs)
	}

	// Round 11 Finding #4: 400 deterministic seeds mixing SetRate changes immediately
	// before Stop + Play (where pivotPos rounds past or below the last emitted event)
	// MUST sound every single one of the 80 notes exactly once (0 drops, 0 duplicates)!
	ratePool := []float64{0.25, 0.5, 0.7, 0.83, 1.0, 1.17, 1.37, 1.73, 2.0, 2.5}
	for seed := int64(0); seed < 400; seed++ {
		rng := rand.New(rand.NewSource(seed + 10000))
		sqR := New(song80, Config{SampleRate: 48000})
		sqR.Play()
		var allEvs []ntaudio.Event
		var cf uint64
		for !sqR.IsFinished() && cf < 48000*40 {
			step := uint64(64 + rng.Intn(192))
			allEvs = sqR.AdvanceSlice(cf, cf+step, allEvs)
			cf += step
			if sqR.Transport().Snapshot().Playing && !sqR.IsFinished() && rng.Intn(3) == 0 {
				sqR.SetRate(ratePool[rng.Intn(len(ratePool))])
				if rng.Intn(2) == 0 {
					allEvs = sqR.AdvanceSlice(cf, cf+64, allEvs)
					cf += 64
				}
				// Pause shortly after rate change (including at the exact same lastEmittedFrame!):
				sqR.Stop()
				stopWait := 1 + rng.Intn(3)
				for w := 0; w < stopWait; w++ {
					allEvs = sqR.AdvanceSlice(cf, cf+64, allEvs)
					cf += 64
				}
				if rng.Intn(3) == 0 {
					sqR.SetRate(ratePool[rng.Intn(len(ratePool))])
				}
				sqR.Play()
			}
		}
		activeAt := make(map[uint8]uint64)
		var perKey [128]int
		for _, ev := range allEvs {
			switch ev.Kind {
			case ntaudio.EventNoteOn:
				if ev.B > 0 {
					activeAt[ev.A] = ev.Frame + 1
				} else if onF1, ok := activeAt[ev.A]; ok {
					if ev.Frame > onF1-1 {
						perKey[ev.A]++
					}
					delete(activeAt, ev.A)
				}
			case ntaudio.EventNoteOff:
				if onF1, ok := activeAt[ev.A]; ok {
					if ev.Frame > onF1-1 {
						perKey[ev.A]++
					}
					delete(activeAt, ev.A)
				}
			case ntaudio.EventAllNotesOff, ntaudio.EventAllSoundOff:
				for k, onF1 := range activeAt {
					if ev.Frame > onF1-1 {
						perKey[k]++
					}
					delete(activeAt, k)
				}
			}
		}
		for i := 0; i < 80; i++ {
			key := uint8(20 + i)
			if perKey[key] != 1 {
				t.Fatalf("seed %d (SetRate + Stop + Play): note %d (key %d) sounded %d times, want exact 1!",
					seed, i, key, perKey[key])
			}
		}
	}
}

func buildExactTimedNotesFile(t *testing.T, onsets []time.Duration) *midi.File {
	t.Helper()
	s := smf.New()
	s.TimeFormat = smf.MetricTicks(24000) // at 500,000 us/qn (120 BPM): 48,000 ticks/s -> 1 tick = 20.833 us; use 25,000 ticks @ 25,000 us/qn -> 1 tick = 1 us!
	var tr smf.Track
	tr.Add(0, smf.MetaTempo(2400.0)) // 25,000 us per quarter note => 24,000 ticks / 25,000 us => wait: 25,000 ticks/qn @ 25,000 us/qn = 1 tick/us!
	s.TimeFormat = smf.MetricTicks(25000)

	type rawEv struct {
		us   uint64
		data smf.Message
	}
	var raw []rawEv
	for i, d := range onsets {
		key := uint8(60 + (i % 48))
		onUs := uint64(d / time.Microsecond)
		offUs := onUs + 20000 // 20 ms gate
		raw = append(raw,
			rawEv{us: onUs, data: smf.Message{0x90, key, 100}},
			rawEv{us: offUs, data: smf.Message{0x80, key, 0}},
		)
	}
	for i := 1; i < len(raw); i++ {
		for j := i; j > 0 && raw[j].us < raw[j-1].us; j-- {
			raw[j], raw[j-1] = raw[j-1], raw[j]
		}
	}
	var prev uint64
	for _, ev := range raw {
		delta := uint32(ev.us - prev)
		prev = ev.us
		tr.Add(delta, ev.data)
	}
	tr.Close(48000)
	if err := s.Add(tr); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if _, err := s.WriteTo(&buf); err != nil {
		t.Fatal(err)
	}
	parsed, err := midi.Parse(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

func TestSequencerSessionRestartsAndBoundaryRetention(t *testing.T) {
	richSong := buildRichSong(t)

	// 1. Round 14 Nebula #6 (seq/sequencer.go:1587):
	// A Rate or Loop change immediately after ResetSession or InitCommittedSnapshot (before any
	// audio block is advanced) MUST preserve needsSessionChase so the synth receives its full
	// controller/program/pitch-bend chase on the first post-restart block!
	for _, mode := range []string{"reset+rate", "reset+loop", " reset+ctrlRate", "init+ctrlLoop"} {
		var sq *Sequencer
		ctrlTr := ntaudio.NewTransport(48000)
		if mode == "init+ctrlLoop" {
			sq = New(richSong, Config{SampleRate: 48000, LookaheadFrames: 960})
			var initSnap ntaudio.TransportSnapshot
			initSnap.Playing = true
			initSnap.Rate = 1.0
			initSnap.SampleRate = 48000
			initSnap.AnchorPos = 1200 * time.Millisecond
			initSnap.SegmentCount = 1
			initSnap.Segments[0] = ntaudio.TransportSegment{
				Playing:   true,
				StartPos:  1200 * time.Millisecond,
				EndPos:    richSong.Duration(),
				Rate:      1.0,
				SeekEpoch: 1,
			}
			sq.InitCommittedSnapshot(initSnap, 0)
			var segSnap ntaudio.TransportSnapshot
			segSnap.Playing = true
			segSnap.LoopEnabled = true
			segSnap.LoopStart = 200 * time.Millisecond
			segSnap.LoopEnd = 2500 * time.Millisecond
			segSnap.Rate = 1.0
			segSnap.SampleRate = 48000
			segSnap.AnchorPos = 1200 * time.Millisecond
			segSnap.SegmentCount = 1
			segSnap.Segments[0] = ntaudio.TransportSegment{
				Playing:     true,
				LoopEnabled: true,
				CmdID:       1,
				StartPos:    1200 * time.Millisecond,
				EndPos:      richSong.Duration(),
				LoopStart:   200 * time.Millisecond,
				LoopEnd:     2500 * time.Millisecond,
				Rate:        1.0,
				SeekEpoch:   1,
			}
			ctrlTr.Publish(segSnap)
			sq.SetControlTransport(ctrlTr, sq.SessionEpoch(), 1)
		} else {
			sq = New(richSong, Config{SampleRate: 48000, LookaheadFrames: 960})
			sq.Play()
			targetF := ntaudio.DurationToFrames(1200*time.Millisecond, 48000)
			for f := uint64(0); f < targetF; f += 256 {
				_ = sq.AdvanceSlice(f, f+256, nil)
			}
			sq.ResetSession()
			switch mode {
			case "reset+rate":
				sq.SetRate(1.5)
			case "reset+loop":
				sq.SetLoop(200*time.Millisecond, 2500*time.Millisecond, true)
			default:
				var segSnap ntaudio.TransportSnapshot
				segSnap.Playing = true
				segSnap.Rate = 1.5
				segSnap.SampleRate = 48000
				segSnap.AnchorPos = sq.Transport().Snapshot().PositionAtFrame(0)
				segSnap.SegmentCount = 1
				segSnap.Segments[0] = ntaudio.TransportSegment{
					Playing:   true,
					CmdID:     1,
					StartPos:  segSnap.AnchorPos,
					EndPos:    richSong.Duration(),
					Rate:      1.5,
					SeekEpoch: 1,
				}
				ctrlTr.Publish(segSnap)
				sq.SetControlTransport(ctrlTr, sq.SessionEpoch(), 1)
			}
		}

		trk := newChannelTracker()
		// Poison tracker to verify chase actively overwrites synth state:
		trk.cc[0][ntaudio.CCVolume] = 3
		trk.cc[0][ntaudio.CCSustainPedal] = 0
		trk.pb[0] = 100
		evs := sq.AdvanceSlice(0, 256, nil)
		for _, ev := range evs {
			if ev.Frame == 0 {
				trk.apply(ev)
			}
		}
		if trk.cc[0][ntaudio.CCVolume] != 110 || trk.cc[0][ntaudio.CCSustainPedal] != 127 || trk.pb[0] != 10000 {
			t.Fatalf("mode %q: session chase missing after immediate rate/loop update: CC7=%d (want 110) CC64=%d (want 127) PB=%d (want 10000)",
				mode, trk.cc[0][ntaudio.CCVolume], trk.cc[0][ntaudio.CCSustainPedal], trk.pb[0])
		}
	}

	// 2. Round 14 Nebula #7 (seq/sequencer.go:1056, 610, 884, 410):
	// Restart landing on an event frame where rounded media position slightly exceeds ev.Time,
	// followed by Stop -> second ResetSession before any audio -> Play MUST still emit the note!
	{
		const evTime = 103 * time.Millisecond
		const rate0 = 1.03005
		song7 := buildExactTimedNotesFile(t, []time.Duration{evTime, 160 * time.Millisecond})
		sq7 := New(song7, Config{SampleRate: 48000, LookaheadFrames: 960})
		sq7.SetRate(rate0)
		sq7.Play()

		var noteOns [128]int
		for f := uint64(0); f < 4800; f += 400 {
			for _, ev := range sq7.AdvanceSlice(f, f+400, nil) {
				if ev.Frame < 4800 && ev.Kind == ntaudio.EventNoteOn && ev.B > 0 {
					noteOns[ev.A]++
				}
			}
		}
		if noteOns[60] != 0 {
			t.Fatalf("expected note 60 un-emitted strictly before frame 4800, got %d", noteOns[60])
		}

		// Restart #1 at frame 4800 (StartPos rounds to 103,005,000 ns > 103,000,000 ns):
		sq7.ResetSession()
		bIdx, bPos, bEp, bOK := sq7.BoundaryCursorAtFrame(0)
		if !bOK {
			t.Fatal("expected valid BoundaryCursorAtFrame(0) after exact-frame ResetSession")
		}
		effAfterR1 := sq7.EffectiveTransport().Snapshot()

		checkStopResetPlay := func(label string, sq *Sequencer) {
			t.Helper()
			ct := ntaudio.NewTransport(48000)
			stSnap := effAfterR1
			stSnap.Playing = false
			stSnap.Segments[0].Playing = false
			stSnap.Segments[0].CmdID = 1
			stSnap.Segments[0].HasBoundaryIdx = false
			stSnap.Segments[0].BoundaryIdx = 0
			ct.Publish(stSnap)
			sq.SetControlTransport(ct, sq.SessionEpoch(), 1)
			sq.ResetSession()

			plSnap := stSnap
			plSnap.Playing = true
			plSnap.Segments[0].Playing = true
			plSnap.Segments[0].CmdID = 2
			ct.Publish(plSnap)
			sq.SetControlTransport(ct, sq.SessionEpoch(), 2)
			var c60 int
			for cf := uint64(0); !sq.IsFinished() && cf < 24000; cf += 256 {
				for _, ev := range sq.AdvanceSlice(cf, cf+256, nil) {
					if ev.Kind == ntaudio.EventNoteOn && ev.B > 0 && ev.A == 60 {
						c60++
					}
				}
			}
			if c60 != 1 {
				t.Fatalf("%s: got note60=%d, want 1", label, c60)
			}
		}

		// (2a) InitCommittedSnapshot ALONE (via Segment.HasBoundaryIdx) + Stop -> ResetSession -> Play:
		{
			sqInitOnly := New(song7, Config{SampleRate: 48000, LookaheadFrames: 960})
			sqInitOnly.InitCommittedSnapshot(effAfterR1, 0)
			checkStopResetPlay("InitCommittedSnapshot", sqInitOnly)
		}

		// (2b) RestorePausedCursor ALONE (when InitCommittedSnapshot segment lacks HasBoundaryIdx) + Stop -> ResetSession -> Play:
		{
			plainSnap := effAfterR1
			plainSnap.Segments[0].HasBoundaryIdx = false
			plainSnap.Segments[0].BoundaryIdx = 0
			sqRestoreOnly := New(song7, Config{SampleRate: 48000, LookaheadFrames: 960})
			sqRestoreOnly.InitCommittedSnapshot(plainSnap, 0)
			sqRestoreOnly.RestorePausedCursor(bIdx, bPos, bEp)
			checkStopResetPlay("RestorePausedCursor", sqRestoreOnly)
		}

		// (2c) Nebula #7 exact sequence: ResetSession -> Stop published before any audio -> Restart #2 -> Play:
		ctrl7 := ntaudio.NewTransport(48000)
		stopSnap := effAfterR1
		stopSnap.Playing = false
		stopSnap.Segments[0].Playing = false
		stopSnap.Segments[0].CmdID = 1
		stopSnap.Segments[0].HasBoundaryIdx = false
		stopSnap.Segments[0].BoundaryIdx = 0
		ctrl7.Publish(stopSnap)
		sq7.SetControlTransport(ctrl7, sq7.SessionEpoch(), 1)
		sq7.ResetSession()

		playSnap := stopSnap
		playSnap.Playing = true
		playSnap.Segments[0].Playing = true
		playSnap.Segments[0].CmdID = 2
		ctrl7.Publish(playSnap)
		sq7.SetControlTransport(ctrl7, sq7.SessionEpoch(), 2)
		for cf := uint64(0); !sq7.IsFinished() && cf < 24000; cf += 256 {
			for _, ev := range sq7.AdvanceSlice(cf, cf+256, nil) {
				if ev.Kind == ntaudio.EventNoteOn && ev.B > 0 {
					noteOns[ev.A]++
				}
			}
		}
		if noteOns[60] != 1 || noteOns[61] != 1 {
			t.Fatalf("Nebula #7: restart on event frame -> Stop -> restart -> Play: note60=%d note61=%d, want 1, 1",
				noteOns[60], noteOns[61])
		}
	}

	// 3. Pre-first-block InitCommittedSnapshot + ResetSessionAt(sessionEndFrame) (seq/sequencer.go:902):
	{
		song3 := buildRichSong(t)
		sq3 := New(song3, Config{SampleRate: 48000, LookaheadFrames: 960})
		var initSnap ntaudio.TransportSnapshot
		initSnap.Playing = true
		initSnap.Rate = 1.5
		initSnap.SampleRate = 48000
		initSnap.AnchorPos = 100 * time.Millisecond
		initSnap.SegmentCount = 1
		initSnap.Segments[0] = ntaudio.TransportSegment{
			Playing:   true,
			StartPos:  100 * time.Millisecond,
			EndPos:    song3.Duration(),
			Rate:      1.5,
			SeekEpoch: 1,
		}
		sq3.InitCommittedSnapshot(initSnap, 0)
		// Restart after 4800 engine frames (100 ms * 1.5 = 150 ms media) BEFORE sq3 ever rendered a block:
		sq3.ResetSessionAt(4800)
		gotPos := sq3.Transport().Snapshot().PositionAtFrame(0)
		if math.Abs(float64(gotPos-250*time.Millisecond)) > float64(10*time.Microsecond) {
			t.Fatalf("ResetSessionAt(4800) on pre-first-block InitCommittedSnapshot got %v, want 250ms", gotPos)
		}
	}

	// 4. Near-end Rate/Stop/Play/Seek collapse across ResetSession (seq/sequencer.go:790-873, 1617):
	{
		shortSong := buildExactTimedNotesFile(t, []time.Duration{
			50 * time.Millisecond,
			200 * time.Millisecond,
			460 * time.Millisecond,
		})
		sq4 := New(shortSong, Config{SampleRate: 48000, LookaheadFrames: 960})
		sq4.SetRate(2.0) // 500ms song finishes in ~250ms (12,000 frames) at 2x
		sq4.Play()
		// Advance to 9,600 frames (400 ms media; lookahead reaches 10,560 frames = 440 ms):
		var heard62 int
		for f := uint64(0); f < 9600; f += 256 {
			for _, ev := range sq4.AdvanceSlice(f, f+256, nil) {
				if ev.Frame < 9600 && ev.Kind == ntaudio.EventNoteOn && ev.B > 0 && ev.A == 62 {
					heard62++
				}
			}
		}
		// Slow down to 0.25x near the end, advance one block so lookahead crosses old finish frame, then ResetSession:
		sq4.SetRate(0.25)
		for _, ev := range sq4.AdvanceSlice(9600, 9856, nil) {
			if ev.Frame < 9856 && ev.Kind == ntaudio.EventNoteOn && ev.B > 0 && ev.A == 62 {
				heard62++
			}
		}
		sq4.ResetSession()
		if sq4.IsFinished() || !sq4.Transport().Snapshot().Playing {
			t.Fatalf("near-end SetRate(0.25) + ResetSession falsely marked sequencer finished=%v playing=%v",
				sq4.IsFinished(), sq4.Transport().Snapshot().Playing)
		}
		for cf := uint64(0); !sq4.IsFinished() && cf < 48000; cf += 256 {
			for _, ev := range sq4.AdvanceSlice(cf, cf+256, nil) {
				if ev.Kind == ntaudio.EventNoteOn && ev.B > 0 && ev.A == 62 {
					heard62++
				}
			}
		}
		if heard62 != 1 {
			t.Fatalf("near-end SetRate(0.25) + ResetSession sounded final note %d times, want 1", heard62)
		}
	}

	// 5. Randomized multi-restart + pause/resume exact-once 32-note matrix directly in package seq:
	{
		var onsets []time.Duration
		for i := 0; i < 32; i++ {
			onsets = append(onsets, time.Duration(15+i*23)*time.Millisecond)
		}
		gridSong := buildExactTimedNotesFile(t, onsets)
		rates := []float64{0.75, 1.0, 1.03005, 1.25, 1.5}
		for seed := 0; seed < 30; seed++ {
			rng := rand.New(rand.NewSource(int64(9400 + seed)))
			noLA := seed%3 == 0
			laFrames := uint64(960)
			if noLA {
				laFrames = 0
			}
			sqM := New(gridSong, Config{
				SampleRate:       48000,
				LookaheadFrames:  laFrames,
				DisableLookahead: noLA,
			})
			sqM.SetRate(rates[seed%len(rates)])
			sqM.Play()
			outRing := ring.New[ntaudio.Event](4096)

			var noteCount [128]int
			var cf uint64
			for !sqM.IsFinished() && cf < 48000*10 {
				blk := uint64(64 + rng.Intn(320))
				sqM.AdvanceToRing(cf, cf+blk, outRing)
				for {
					ev, ok := outRing.Peek()
					if !ok || ev.Frame >= cf+blk {
						break
					}
					outRing.ConsumeOne()
					if ev.Kind == ntaudio.EventNoteOn && ev.B > 0 {
						noteCount[ev.A]++
					}
				}
				cf += blk
				if rng.Intn(4) == 0 {
					outRing.Reset()
					if rng.Intn(2) == 0 {
						sqM.Stop()
						sqM.ResetSession()
						sqM.SetRate(rates[rng.Intn(len(rates))])
						sqM.Play()
					} else {
						sqM.ResetSession()
					}
					cf = 0
				}
			}
			for i := 0; i < 32; i++ {
				key := uint8(60 + i)
				if noteCount[key] != 1 {
					t.Fatalf("package seq restart matrix (seed %d): note %d (key %d) sounded %d times, want 1",
						seed, i, key, noteCount[key])
				}
			}
		}
	}
}

func TestLateControlStopReplaysLookaheadNotesOnResume(t *testing.T) {
	song := buildRichSong(t) // C4 at frame 24000 (500ms), E4 at 48000 (1s).
	sq := New(song, Config{SampleRate: 48000, LookaheadFrames: 4800})
	sq.Play()
	// Advance [0, 20000): lookahead [0, 24800) already emits C4 at frame 24000.
	_ = sq.AdvanceSlice(0, 20000, nil)
	if sq.LastEmittedFrame() < 24000 {
		t.Fatalf("expected C4 emitted into lookahead, lastEmittedFrame = %d", sq.LastEmittedFrame())
	}
	ctrl := ntaudio.NewTransport(48000)
	send := func(id, frame uint64, pos time.Duration, playing bool) {
		snap := ntaudio.TransportSnapshot{SampleRate: 48000, SegmentCount: 1}
		snap.Segments[0] = ntaudio.TransportSegment{
			CmdID: id, Playing: playing, StartFrame: frame, StartPos: pos,
			Rate: 1, SeekEpoch: 1,
		}
		ctrl.Publish(snap)
		sq.SetControlTransport(ctrl, sq.SessionEpoch(), id)
	}
	// Control stop at audible frame 20000 (before C4's musical position 500ms).
	stopPos := ntaudio.FramesToDuration(20000, 48000)
	send(1, 20000, stopPos, false)
	_ = sq.AdvanceSlice(20000, 20256, nil)
	if got := sq.Transport().Snapshot().PositionAtFrame(25000); got != stopPos {
		t.Fatalf("paused position = %v, want %v", got, stopPos)
	}
	// Resume from stopPos at frame 25000: C4 (500ms > stopPos) must replay at 29000.
	send(2, 25000, stopPos, true)
	var resumedC4 []uint64
	var buf []ntaudio.Event
	for f := uint64(25000); f < 32000; f += 256 {
		buf = sq.AdvanceSlice(f, f+256, buf[:0])
		for _, ev := range buf {
			if ev.Kind == ntaudio.EventNoteOn && ev.A == 60 {
				resumedC4 = append(resumedC4, ev.Frame)
			}
		}
	}
	if len(resumedC4) != 1 || resumedC4[0] != 29000 {
		t.Fatalf("resumed C4 note-on frames = %v, want [29000]", resumedC4)
	}
}

func TestImmediateStopReplaysLookaheadNoteOnResume(t *testing.T) {
	song := buildRichSong(t) // C4 at frame 24000 (500ms), E4 at 48000 (1s).
	sq := New(song, Config{SampleRate: 48000, LookaheadFrames: 4800})
	sq.Play()
	_ = sq.AdvanceSlice(0, 20000, nil)
	if sq.LastEmittedFrame() != 24000 {
		t.Fatalf("lastEmittedFrame = %d, want 24000", sq.LastEmittedFrame())
	}
	sq.Stop()
	_ = sq.AdvanceSlice(20000, 20256, nil)
	if got := sq.Transport().Snapshot().PositionAtFrame(25000); got != 500*time.Millisecond {
		t.Fatalf("paused position = %v, want 500ms", got)
	}
	sq.Play()
	var resumedC4 []uint64
	var buf []ntaudio.Event
	for f := uint64(25000); f < 30000; f += 256 {
		buf = sq.AdvanceSlice(f, f+256, buf[:0])
		for _, ev := range buf {
			if ev.Kind == ntaudio.EventNoteOn && ev.A == 60 {
				resumedC4 = append(resumedC4, ev.Frame)
			}
		}
	}
	if len(resumedC4) != 1 || resumedC4[0] != 25000 {
		t.Fatalf("resumed C4 note-on frames = %v, want [25000]", resumedC4)
	}
}

func TestControlStopAtLastEmittedFrameReplaysOnResume(t *testing.T) {
	song := buildRichSong(t) // C4 at frame 24000 (500ms), E4 at 48000 (1s).
	cases := []struct {
		name       string
		blockStart uint64
	}{
		{"beforeEmittedFrame", 20000},
		{"atEmittedFrame", 24000},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sq := New(song, Config{SampleRate: 48000, LookaheadFrames: 4800})
			sq.Play()
			_ = sq.AdvanceSlice(0, 20000, nil)
			if sq.LastEmittedFrame() != 24000 {
				t.Fatalf("lastEmittedFrame = %d, want 24000", sq.LastEmittedFrame())
			}
			ctrl := ntaudio.NewTransport(48000)
			send := func(id, frame uint64, playing bool) {
				snap := ntaudio.TransportSnapshot{SampleRate: 48000, SegmentCount: 1}
				snap.Segments[0] = ntaudio.TransportSegment{
					CmdID: id, Playing: playing, StartFrame: frame, StartPos: 500 * time.Millisecond,
					Rate: 1, SeekEpoch: 1,
				}
				ctrl.Publish(snap)
				sq.SetControlTransport(ctrl, sq.SessionEpoch(), id)
			}
			send(1, 24000, false)
			_ = sq.AdvanceSlice(tc.blockStart, tc.blockStart+256, nil)
			if got := sq.Transport().Snapshot().PositionAtFrame(25000); got != 500*time.Millisecond {
				t.Fatalf("paused position = %v, want 500ms", got)
			}
			send(2, 25000, true)
			var resumedC4 []uint64
			var buf []ntaudio.Event
			for f := uint64(25000); f < 30000; f += 256 {
				buf = sq.AdvanceSlice(f, f+256, buf[:0])
				for _, ev := range buf {
					if ev.Kind == ntaudio.EventNoteOn && ev.A == 60 {
						resumedC4 = append(resumedC4, ev.Frame)
					}
				}
			}
			if len(resumedC4) != 1 || resumedC4[0] != 25000 {
				t.Fatalf("resumed C4 note-on frames = %v, want [25000]", resumedC4)
			}
		})
	}
}

func TestUnsetRateSchedulesAtReportedPosition(t *testing.T) {
	song := buildRichSong(t)
	for _, mode := range []string{"committed", "segment", "syncOnce", "futureCollapse"} {
		sq := New(song, Config{SampleRate: 48000, DisableLookahead: true})
		snap := ntaudio.TransportSnapshot{Playing: true, SampleRate: 48000}
		switch mode {
		case "segment":
			snap.SegmentCount = 1
			snap.Segments[0] = ntaudio.TransportSegment{Playing: true, CmdID: 1}
			ctrl := ntaudio.NewTransport(48000)
			ctrl.Publish(snap)
			sq.SetControlTransport(ctrl, sq.SessionEpoch(), 1)
		case "syncOnce":
			peer := ntaudio.NewTransport(48000)
			peer.Publish(snap)
			sq.SyncOnceFrom(peer)
		case "futureCollapse":
			sq.SetRate(2.0)
			sq.Play()
			_ = sq.AdvanceSlice(0, 256, nil)
			ctrl := ntaudio.NewTransport(48000)
			fSnap := ntaudio.TransportSnapshot{Playing: true, SampleRate: 48000, SegmentCount: 1}
			fSnap.Segments[0] = ntaudio.TransportSegment{Playing: true, StartFrame: 1000, CmdID: 1, SeekEpoch: 1}
			ctrl.Publish(fSnap)
			sq.SetControlTransport(ctrl, sq.SessionEpoch(), 1)
			sq.ResetSessionAt(256)
			if got := sq.Transport().Snapshot().Rate; got != 1 {
				t.Fatalf("futureCollapse Rate = %v, want 1", got)
			}
			continue
		default:
			sq.InitCommittedSnapshot(snap, 0)
		}
		notes := 0
		for _, ev := range sq.AdvanceSlice(0, 24000, nil) {
			if ev.Kind == ntaudio.EventNoteOn && ev.A == 60 && ev.Frame == 24000 {
				notes++
			}
		}
		if notes != 1 || snap.PositionAtFrame(24000) != 500*time.Millisecond {
			t.Errorf("mode=%s: C4 count at frame 24000 = %d, position = %v", mode, notes, snap.PositionAtFrame(24000))
		}
	}
	sq := New(song, Config{SampleRate: 48000})
	if got := sq.segEventFrame(ntaudio.TransportSegment{Playing: true}, 0, int64(500*time.Millisecond)); got != 24000 {
		t.Fatalf("segEventFrame with unset segment rate = %d, want 24000", got)
	}
}
