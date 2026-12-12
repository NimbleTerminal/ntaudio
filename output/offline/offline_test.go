// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package offline

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/inst/sf2"
	"nimbleterminal.dev/ntaudio/internal/ring"
	"nimbleterminal.dev/ntaudio/internal/testutil"
	"nimbleterminal.dev/ntaudio/midi"
	"nimbleterminal.dev/ntaudio/output"
	"nimbleterminal.dev/ntaudio/seq"
)

//go:embed testdata/golden_fixture.json
var goldenFixtureJSON []byte

type goldenReference struct {
	SampleRate    int          `json:"sample_rate"`
	Frames        uint64       `json:"frames"`
	Peak          float64      `json:"peak"`
	RMS           float64      `json:"rms"`
	Float32SHA256 string       `json:"float32_sha256"`
	EnvelopeRMS   []float64    `json:"envelope_rms"`
	Checkpoints   []sampleSpot `json:"checkpoints"`
}

type sampleSpot struct {
	Frame int     `json:"frame"`
	Left  float32 `json:"left"`
	Right float32 `json:"right"`
}

func TestOfflineRenderZeroAllocDeterminismAndWAVRoundTrip(t *testing.T) {
	song, err := midi.Parse(testutil.MinimalFixtureSMF())
	if err != nil {
		t.Fatalf("midi.Parse: %v", err)
	}
	font, err := sf2.ParseSoundFont(testutil.MinimalPianoSF2())
	if err != nil {
		t.Fatalf("sf2.ParseSoundFont: %v", err)
	}

	// 1. Verify zero allocations on steady offline Step + SongRenderer.Render
	syAlloc, err := sf2.NewSynth(font, sf2.DefaultSynthConfig())
	if err != nil {
		t.Fatal(err)
	}
	sr := NewSongRenderer(song, syAlloc, seq.Config{SampleRate: ntaudio.SampleRate})
	sr.Sequencer().SetLoop(0, song.Duration(), true)
	sr.Sequencer().Play()

	out := New()
	if err := out.Start(sr, output.Config{SampleRate: ntaudio.SampleRate, PeriodFrames: 256}); err != nil {
		t.Fatal(err)
	}
	blockL := make([]float32, 256)
	blockR := make([]float32, 256)
	// Warm up one block to drain initial Play command
	if err := out.Step(blockL, blockR); err != nil {
		t.Fatal(err)
	}
	allocs := testing.AllocsPerRun(200, func() {
		if err := out.Step(blockL, blockR); err != nil {
			t.Fatal(err)
		}
	})
	_ = out.Stop()
	if allocs != 0 {
		t.Fatalf("offline Output.Step + SongRenderer.Render allocs = %v, want 0", allocs)
	}

	// 2. Verify bit-exact determinism across two independent renders on the same host
	opts := RenderOptions{
		SampleRate:  ntaudio.SampleRate,
		BlockFrames: 256,
		Tail:        500 * time.Millisecond,
		Format:      WAVFloat32,
	}
	sy1, _ := sf2.NewSynth(font, sf2.DefaultSynthConfig())
	l1, r1, st1, err := RenderSongBuffers(song, sy1, opts)
	if err != nil {
		t.Fatal(err)
	}
	sy2, _ := sf2.NewSynth(font, sf2.DefaultSynthConfig())
	l2, r2, st2, err := RenderSongBuffers(song, sy2, opts)
	if err != nil {
		t.Fatal(err)
	}
	if st1 != st2 || len(l1) != len(l2) {
		t.Fatalf("non-deterministic stats: %+v vs %+v", st1, st2)
	}
	for i := range l1 {
		if math.Float32bits(l1[i]) != math.Float32bits(l2[i]) || math.Float32bits(r1[i]) != math.Float32bits(r2[i]) {
			t.Fatalf("non-deterministic sample at frame %d", i)
		}
	}

	// 3. Verify WAVFloat32 and WAVPCM16 streaming round-trips match RenderSongBuffers
	for _, fmtType := range []WAVFormat{WAVFloat32, WAVPCM16} {
		syW, _ := sf2.NewSynth(font, sf2.DefaultSynthConfig())
		var wavBuf bytes.Buffer
		wOpts := opts
		wOpts.Format = fmtType
		wStats, err := RenderSongToWAV(&wavBuf, song, syW, wOpts)
		if err != nil {
			t.Fatalf("RenderSongToWAV(%d): %v", fmtType, err)
		}
		if wStats.FramesRendered != st1.FramesRendered {
			t.Fatalf("FramesRendered = %d, want %d", wStats.FramesRendered, st1.FramesRendered)
		}
		decoded, err := ReadWAV(&wavBuf, 0)
		if err != nil {
			t.Fatalf("ReadWAV(%d): %v", fmtType, err)
		}
		if len(decoded.Left) != len(l1) {
			t.Fatalf("decoded frames = %d, want %d", len(decoded.Left), len(l1))
		}
		tol := 1e-7
		if fmtType == WAVPCM16 {
			tol = 2.0 / 32768.0
		}
		for i := range l1 {
			if math.Abs(float64(decoded.Left[i]-l1[i])) > tol || math.Abs(float64(decoded.Right[i]-r1[i])) > tol {
				t.Fatalf("WAV(%d) mismatch at %d: got (%f,%f), want (%f,%f)",
					fmtType, i, decoded.Left[i], decoded.Right[i], l1[i], r1[i])
			}
		}
	}
}

func TestGoldenFixtureParity(t *testing.T) {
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

	opts := RenderOptions{
		SampleRate:  ntaudio.SampleRate,
		BlockFrames: 256,
		Tail:        500 * time.Millisecond,
	}
	left, right, stats, err := RenderSongBuffers(song, sy, opts)
	if err != nil {
		t.Fatal(err)
	}

	got := computeGolden(left, right, stats)

	if os.Getenv("NTAUDIO_UPDATE_GOLDEN") == "1" {
		encoded, err := json.MarshalIndent(got, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		encoded = append(encoded, '\n')
		dst := filepath.Join("testdata", "golden_fixture.json")
		if err := os.WriteFile(dst, encoded, 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("updated %s (sha256=%s)", dst, got.Float32SHA256)
		return
	}

	var want goldenReference
	if err := json.Unmarshal(goldenFixtureJSON, &want); err != nil {
		t.Fatalf("unmarshal golden_fixture.json: %v", err)
	}
	if got.SampleRate != want.SampleRate || got.Frames != want.Frames {
		t.Fatalf("frame/rate mismatch: got %d@%d, want %d@%d", got.Frames, got.SampleRate, want.Frames, want.SampleRate)
	}

	// Tolerance-based comparison across CPU architectures and GOOS=js GOARCH=wasm:
	const tol = 1e-5
	if math.Abs(got.Peak-want.Peak) > tol || math.Abs(got.RMS-want.RMS) > tol {
		t.Fatalf("peak/rms drift: got (%.7f, %.7f), want (%.7f, %.7f)", got.Peak, got.RMS, want.Peak, want.RMS)
	}
	if len(got.EnvelopeRMS) != len(want.EnvelopeRMS) {
		t.Fatalf("envelope length %d != %d", len(got.EnvelopeRMS), len(want.EnvelopeRMS))
	}
	for i := range want.EnvelopeRMS {
		if math.Abs(got.EnvelopeRMS[i]-want.EnvelopeRMS[i]) > tol {
			t.Fatalf("envelope[%d] drift: got %.7f, want %.7f", i, got.EnvelopeRMS[i], want.EnvelopeRMS[i])
		}
	}
	for _, cp := range want.Checkpoints {
		dl := math.Abs(float64(left[cp.Frame] - cp.Left))
		dr := math.Abs(float64(right[cp.Frame] - cp.Right))
		if dl > tol || dr > tol {
			t.Fatalf("checkpoint frame %d drift: got (%.7f, %.7f), want (%.7f, %.7f)",
				cp.Frame, left[cp.Frame], right[cp.Frame], cp.Left, cp.Right)
		}
	}
	if got.Float32SHA256 == want.Float32SHA256 {
		t.Logf("golden match is bit-exact (SHA-256 %s)", got.Float32SHA256)
	} else {
		t.Logf("golden match within %.1e tolerance (got SHA-256 %s, ref %s)", tol, got.Float32SHA256, want.Float32SHA256)
	}
}

func TestOfflineClockBeforeStartAndConcurrentStopRace(t *testing.T) {
	// Pass 2 Finding 4 regression:
	// 1. A Clock reference obtained BEFORE Start() must observe SampleRate and frame advances.
	// 2. Concurrent Step() and Stop() must be race-free and never nil-dereference renderer.
	song, err := midi.Parse(testutil.MinimalFixtureSMF())
	if err != nil {
		t.Fatal(err)
	}
	font, err := sf2.ParseSoundFont(testutil.MinimalPianoSF2())
	if err != nil {
		t.Fatal(err)
	}
	sy, err := sf2.NewSynth(font, sf2.SynthConfig{SampleRate: 44100})
	if err != nil {
		t.Fatal(err)
	}
	sr := NewSongRenderer(song, sy, seq.Config{SampleRate: 44100})
	sr.Sequencer().Play()

	out := New()
	clkBefore := out.Clock()
	if err := out.Start(sr, output.Config{SampleRate: 44100, PeriodFrames: 128}); err != nil {
		t.Fatal(err)
	}
	l := make([]float32, 128)
	r := make([]float32, 128)
	if err := out.Step(l, r); err != nil {
		t.Fatal(err)
	}
	if clkBefore.SampleRate() != 44100 || clkBefore.PlayedFrames() != 128 {
		t.Fatalf("pre-Start Clock() = %d frames @ %d Hz, want 128 @ 44100 Hz",
			clkBefore.PlayedFrames(), clkBefore.SampleRate())
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		bufL := make([]float32, 64)
		bufR := make([]float32, 64)
		for i := 0; i < 200; i++ {
			_ = out.Step(bufL, bufR)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			_ = out.Stop()
			_ = out.Start(sr, output.Config{SampleRate: 44100, PeriodFrames: 64})
		}
		_ = out.Stop()
	}()
	wg.Wait()
}

func TestBlockSizeBitExactInvarianceAndReusedSynthReset(t *testing.T) {
	// Pass 4 Nits 2 & 3 regression:
	// 1. Rendering the same song across arbitrary callback block sizes (17, 64, 100,
	//    128 WebAudio, 256 miniaudio, 480 visionOS, 512 macOS) must produce BIT-EXACT
	//    identical float32 samples!
	// 2. Rendering a second time on the SAME *sf2.Synth (with Reverb+Chorus ON) must
	//    reset residual FX tails and match a fresh *sf2.Synth bit-for-bit!
	song, err := midi.Parse(testutil.MinimalFixtureSMF())
	if err != nil {
		t.Fatal(err)
	}
	font, err := sf2.ParseSoundFont(testutil.MinimalPianoSF2())
	if err != nil {
		t.Fatal(err)
	}

	syShared, err := sf2.NewSynth(font, sf2.DefaultSynthConfig())
	if err != nil {
		t.Fatal(err)
	}

	refL, refR, _, err := RenderSongBuffers(song, syShared, RenderOptions{
		SampleRate:  ntaudio.SampleRate,
		BlockFrames: 256,
		Tail:        200 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, blockFrames := range []int{17, 64, 100, 128, 480, 512} {
		// Intentionally reuse syShared across every run to verify automatic Reset() too!
		gotL, gotR, _, err := RenderSongBuffers(song, syShared, RenderOptions{
			SampleRate:  ntaudio.SampleRate,
			BlockFrames: blockFrames,
			Tail:        200 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("BlockFrames=%d: %v", blockFrames, err)
		}
		if len(gotL) != len(refL) {
			t.Fatalf("BlockFrames=%d: len=%d, want %d", blockFrames, len(gotL), len(refL))
		}
		for i := range refL {
			if math.Float32bits(gotL[i]) != math.Float32bits(refL[i]) ||
				math.Float32bits(gotR[i]) != math.Float32bits(refR[i]) {
				t.Fatalf("BlockFrames=%d: sample mismatch at frame %d: got (%g,%g), want (%g,%g)",
					blockFrames, i, gotL[i], gotR[i], refL[i], refR[i])
			}
		}
	}
}

func TestOutputRestartWithSameSongRendererAndRateMismatchAndTail(t *testing.T) {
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

	// 1. Pass 5 Finding 3: 10 s playback (480,000 frames) -> Stop -> Start -> Play
	// on the SAME SongRenderer must immediately produce non-silent, bit-exact audio
	// from frame 0 in Session 2 instead of 10 s of silence!
	sr := NewSongRenderer(song, sy, seq.Config{SampleRate: ntaudio.SampleRate})
	out := New()
	if err := out.Start(sr, output.Config{SampleRate: ntaudio.SampleRate, PeriodFrames: 256}); err != nil {
		t.Fatal(err)
	}
	sr.Sequencer().Play()

	const tenSecFrames = 10 * ntaudio.SampleRate
	const windowFrames = 20 * 256 // ~106.7 ms, exact multiple of 256
	sess1First := make([]float32, windowFrames)
	sess1FirstR := make([]float32, windowFrames)
	bufL := make([]float32, 256)
	bufR := make([]float32, 256)
	for f := 0; f < tenSecFrames; f += 256 {
		if err := out.Step(bufL, bufR); err != nil {
			t.Fatal(err)
		}
		if f+256 <= len(sess1First) {
			copy(sess1First[f:f+256], bufL)
			copy(sess1FirstR[f:f+256], bufR)
		}
	}
	if err := out.Stop(); err != nil {
		t.Fatal(err)
	}

	// Restart output (clock resets to 0) and call Play()!
	if err := out.Start(sr, output.Config{SampleRate: ntaudio.SampleRate, PeriodFrames: 256}); err != nil {
		t.Fatal(err)
	}
	sr.Sequencer().Play()

	sess2First := make([]float32, windowFrames)
	sess2FirstR := make([]float32, windowFrames)
	nonZero := false
	for f := 0; f < len(sess2First); f += 256 {
		if err := out.Step(bufL, bufR); err != nil {
			t.Fatal(err)
		}
		copy(sess2First[f:f+256], bufL)
		copy(sess2FirstR[f:f+256], bufR)
		for i := range bufL {
			if bufL[i] != 0 || bufR[i] != 0 {
				nonZero = true
			}
		}
	}
	_ = out.Stop()
	if !nonZero {
		t.Fatal("Session 2 produced silence in the first 100 ms after Output restart")
	}
	for i := range sess1First {
		if math.Float32bits(sess2First[i]) != math.Float32bits(sess1First[i]) ||
			math.Float32bits(sess2FirstR[i]) != math.Float32bits(sess1FirstR[i]) {
			t.Fatalf("Session 2 mismatch at frame %d: got (%g,%g), want (%g,%g)",
				i, sess2First[i], sess2FirstR[i], sess1First[i], sess1FirstR[i])
		}
	}

	// Also verify raw Sequencer ResetSession rebase without Output.Start:
	rawSeq := seq.New(song, seq.Config{SampleRate: ntaudio.SampleRate})
	evRing := ring.New[ntaudio.Event](2048)
	rawSeq.Play()
	rawSeq.AdvanceToRing(480000, 480256, evRing)
	evRing.Reset()
	rawSeq.ResetSession()
	rawSeq.Seek(0)
	rawSeq.AdvanceToRing(0, 256, evRing)
	sawEarlyNote := false
	for {
		ev, ok := evRing.TryPop()
		if !ok {
			break
		}
		if ev.Kind == ntaudio.EventNoteOn && ev.Frame < 4800 {
			sawEarlyNote = true
		}
	}
	if !sawEarlyNote {
		t.Fatal("expected NoteOn stamped in [0, 4800) after raw ResetSession")
	}

	// 2. Pass 5 Nit 1: sample-rate mismatch between Instrument and RenderOptions / Output.Start
	cfg44k := sf2.DefaultSynthConfig()
	cfg44k.SampleRate = 44100
	sy44k, err := sf2.NewSynth(font, cfg44k)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := RenderSongBuffers(song, sy44k, RenderOptions{SampleRate: 48000}); !errors.Is(err, ErrSampleRateMismatch) {
		t.Fatalf("expected ErrSampleRateMismatch from RenderSongBuffers, got %v", err)
	}
	var wavBuf bytes.Buffer
	if _, err := RenderSongToWAV(&wavBuf, song, sy44k, RenderOptions{SampleRate: 48000}); !errors.Is(err, ErrSampleRateMismatch) {
		t.Fatalf("expected ErrSampleRateMismatch from RenderSongToWAV, got %v", err)
	}
	if wavBuf.Len() != 0 {
		t.Fatalf("expected 0 WAV bytes written on sample-rate mismatch, got %d", wavBuf.Len())
	}

	// 3. Pass 5 Nit 3: explicit positive Tail is honored even if NoTail is true
	explicitTail := 250 * time.Millisecond
	_, _, stTail, err := RenderSongBuffers(song, sy, RenderOptions{
		SampleRate: ntaudio.SampleRate,
		Tail:       explicitTail,
		NoTail:     true,
	})
	if err != nil {
		t.Fatal(err)
	}
	wantFrames := ntaudio.DurationToFrames(song.Duration()+explicitTail, ntaudio.SampleRate)
	if stTail.FramesRendered != wantFrames {
		t.Fatalf("FramesRendered with explicit Tail + NoTail = %d, want %d", stTail.FramesRendered, wantFrames)
	}
}

func computeGolden(left, right []float32, stats RenderStats) goldenReference {
	h := sha256.New()
	var b [8]byte
	for i := range left {
		binary.LittleEndian.PutUint32(b[0:4], math.Float32bits(left[i]))
		binary.LittleEndian.PutUint32(b[4:8], math.Float32bits(right[i]))
		_, _ = h.Write(b[:])
	}

	const win = 960 // 20 ms windows
	var env []float64
	for off := 0; off < len(left); off += win {
		end := off + win
		if end > len(left) {
			end = len(left)
		}
		var sq float64
		for i := off; i < end; i++ {
			sq += float64(left[i])*float64(left[i]) + float64(right[i])*float64(right[i])
		}
		env = append(env, math.Sqrt(sq/float64(2*(end-off))))
	}

	var spots []sampleSpot
	step := len(left) / 32
	if step < 1 {
		step = 1
	}
	for f := 128; f < len(left); f += step {
		spots = append(spots, sampleSpot{
			Frame: f,
			Left:  left[f],
			Right: right[f],
		})
	}

	return goldenReference{
		SampleRate:    stats.SampleRate,
		Frames:        stats.FramesRendered,
		Peak:          stats.Peak,
		RMS:           stats.RMS,
		Float32SHA256: hex.EncodeToString(h.Sum(nil)),
		EnvelopeRMS:   env,
		Checkpoints:   spots,
	}
}
