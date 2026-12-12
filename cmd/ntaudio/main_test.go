// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

//go:build !js

package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/input"
	"nimbleterminal.dev/ntaudio/internal/testutil"
	"nimbleterminal.dev/ntaudio/output/miniaudio"
	"nimbleterminal.dev/ntaudio/output/offline"
	"nimbleterminal.dev/ntaudio/seq"
)

func TestCLIRenderEndToEnd(t *testing.T) {
	// Pass 2 Nit 4 regression: -h and --help on render subcommand must return nil (exit 0).
	if err := runRender([]string{"-h"}); err != nil {
		t.Fatalf("runRender -h returned error: %v", err)
	}
	if err := runRender([]string{"--help"}); err != nil {
		t.Fatalf("runRender --help returned error: %v", err)
	}

	dir := t.TempDir()
	midiPath := filepath.Join(dir, "song.mid")
	sf2Path := filepath.Join(dir, "piano.sf2")
	wav16Path := filepath.Join(dir, "out16.wav")
	wav32Path := filepath.Join(dir, "out32.wav")

	if err := os.WriteFile(midiPath, testutil.MinimalFixtureSMF(), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sf2Path, testutil.MinimalPianoSF2(), 0o644); err != nil {
		t.Fatal(err)
	}

	// Exact invocation shape from Phase 1 exit criterion:
	//   ntaudio render song.mid --sf2 piano.sf2 -o out.wav
	if err := runRender([]string{midiPath, "--sf2", sf2Path, "-o", wav16Path, "--tail", "250ms"}); err != nil {
		t.Fatalf("runRender pcm16: %v", err)
	}
	if err := runRender([]string{"--sf2", sf2Path, "--format", "float32", "--trim-silence", "--tail", "250ms", "-o", wav32Path, midiPath}); err != nil {
		t.Fatalf("runRender float32: %v", err)
	}

	f16, err := os.Open(wav16Path)
	if err != nil {
		t.Fatal(err)
	}
	defer f16.Close()
	d16, err := offline.ReadWAV(f16, 0)
	if err != nil {
		t.Fatalf("ReadWAV pcm16: %v", err)
	}
	// 1.50 s song + 0.25 s tail @ 48 kHz = 84,000 frames
	if len(d16.Left) != 84000 || d16.SampleRate != 48000 {
		t.Fatalf("unexpected pcm16 WAV frames=%d rate=%d", len(d16.Left), d16.SampleRate)
	}

	f32, err := os.Open(wav32Path)
	if err != nil {
		t.Fatal(err)
	}
	defer f32.Close()
	d32, err := offline.ReadWAV(f32, 0)
	if err != nil {
		t.Fatalf("ReadWAV float32: %v", err)
	}
	if len(d32.Left) != 84000 {
		t.Fatalf("unexpected float32 WAV frames=%d", len(d32.Left))
	}
}

func TestCLIPlayNullBackendAndTUIFormatting(t *testing.T) {
	if err := runPlay([]string{"-h"}, &bytes.Buffer{}); err != nil {
		t.Fatalf("runPlay -h returned error: %v", err)
	}
	if runtime.GOOS == "ios" {
		t.Skip("desktop play not supported on ios")
	}

	dir := t.TempDir()
	midiPath := filepath.Join(dir, "song.mid")
	sf2Path := filepath.Join(dir, "piano.sf2")
	if err := os.WriteFile(midiPath, testutil.MinimalFixtureSMF(), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sf2Path, testutil.MinimalPianoSF2(), 0o644); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := runPlay([]string{
		midiPath,
		"--sf2", sf2Path,
		"--null",
		"--loop",
		"--duration", "250ms",
		"--json",
	}, &out); err != nil {
		if errors.Is(err, miniaudio.ErrUnsupportedPlatform) {
			t.Skipf("skipping live miniaudio null-backend check: %v", err)
		}
		t.Fatalf("runPlay --null: %v", err)
	}

	var rep PlayReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("unmarshal PlayReport: %v\nraw:\n%s", err, out.String())
	}
	if rep.PlayedFrames == 0 || rep.Callbacks == 0 {
		t.Fatalf("expected active playback in PlayReport, got %+v", rep)
	}
	if rep.Underruns != 0 {
		t.Fatalf("unexpected underruns in PlayReport: %+v", rep)
	}
}

func TestCLIMicListAndRecordNullAndSynth(t *testing.T) {
	if err := runMic([]string{"-h"}, &bytes.Buffer{}); err != nil {
		t.Fatalf("runMic -h returned error: %v", err)
	}

	// 1. Validation: negative --duration, invalid --channels, invalid --format, invalid --gain must fail fast:
	for _, badArgs := range [][]string{
		{"--synth", "--duration", "-1s"},
		{"--synth", "--channels", "3", "--duration", "50ms"},
		{"--synth", "--format", "mp3", "--duration", "50ms"},
		{"--synth", "--gain", "1.5", "--duration", "50ms"},
		{"--synth", "--gain", "-0.1", "--duration", "50ms"},
		{"--synth", "--gain", "NaN", "--duration", "50ms"},
		{"--synth", "unexpected-positional"},
	} {
		if err := runMic(badArgs, &bytes.Buffer{}); err == nil {
			t.Fatalf("expected error for args %v, got nil", badArgs)
		}
	}

	// 2. Bad output path (-o in non-existent directory OR -o naming an existing directory)
	// must fail BEFORE running a 10s capture!
	t0 := time.Now()
	badOut := filepath.Join(t.TempDir(), "does-not-exist", "out.wav")
	if err := runMic([]string{"--synth", "-o", badOut, "--duration", "10s", "--headless"}, &bytes.Buffer{}); err == nil {
		t.Fatal("expected error for unwritable -o directory, got nil")
	}
	existingDir := t.TempDir()
	if err := runMic([]string{"--synth", "-o", existingDir, "--duration", "10s", "--headless"}, &bytes.Buffer{}); err == nil {
		t.Fatal("expected error when -o names an existing directory, got nil")
	}
	if elapsed := time.Since(t0); elapsed > 500*time.Millisecond {
		t.Fatalf("invalid -o path waited %v instead of failing upfront!", elapsed)
	}

	// 2b. Regression 5: if destination becomes an obstructing directory DURING capture (causing final
	// os.Rename to fail), the recorded WAV must be finalized and PRESERVED on disk, never deleted!
	raceDir := t.TempDir()
	obstructedTarget := filepath.Join(raceDir, "take.wav")
	go func() {
		time.Sleep(35 * time.Millisecond)
		_ = os.Mkdir(obstructedTarget, 0o755)
	}()
	renErr := runMic([]string{"--synth", "-o", obstructedTarget, "--duration", "110ms", "--headless"}, &bytes.Buffer{})
	if renErr == nil || !strings.Contains(renErr.Error(), "preserved at") {
		t.Fatalf("expected rename failure preserving recording, got %v", renErr)
	}
	entries, err := os.ReadDir(raceDir)
	if err != nil {
		t.Fatal(err)
	}
	preservedFound := false
	for _, ent := range entries {
		if strings.HasPrefix(ent.Name(), ".ntaudio-mic-") {
			pf, err := os.Open(filepath.Join(raceDir, ent.Name()))
			if err != nil {
				t.Fatal(err)
			}
			pdec, err := offline.ReadWAV(pf, 0)
			_ = pf.Close()
			if err != nil || len(pdec.Left) == 0 {
				t.Fatalf("preserved WAV unreadable or empty: err=%v frames=%d", err, len(pdec.Left))
			}
			preservedFound = true
		}
	}
	if !preservedFound {
		t.Fatal("Regression 5: recorded audio temp file was deleted on rename error!")
	}

	// 3. Synthetic mode --rate 44100, --format pcm16 vs float32, --channels 1 vs 2, non-zero energy & distinct stereo L!=R:
	dir := t.TempDir()
	for _, tc := range []struct {
		wantCh     int
		wantRate   int
		fmtFlag    string
		wantFmtTag uint16
	}{
		{wantCh: 1, wantRate: 44100, fmtFlag: "pcm16", wantFmtTag: 1},
		{wantCh: 2, wantRate: 48000, fmtFlag: "float32", wantFmtTag: 3},
	} {
		wavPath := filepath.Join(dir, tc.fmtFlag+".wav")
		var synthOut bytes.Buffer
		chStr := "1"
		if tc.wantCh == 2 {
			chStr = "2"
		}
		rateStr := "48000"
		if tc.wantRate == 44100 {
			rateStr = "44100"
		}
		if err := runMic([]string{
			"--synth",
			"--rate", rateStr,
			"--channels", chStr,
			"--format", tc.fmtFlag,
			"-o", wavPath,
			"--duration", "140ms",
			"--json",
		}, &synthOut); err != nil {
			t.Fatalf("runMic --synth (%+v): %v", tc, err)
		}
		var synthRep MicReport
		if err := json.Unmarshal(synthOut.Bytes(), &synthRep); err != nil {
			t.Fatalf("unmarshal synth MicReport: %v\nraw:\n%s", err, synthOut.String())
		}
		if synthRep.CapturedFrames == 0 || synthRep.Channels != tc.wantCh || synthRep.SampleRate != tc.wantRate {
			t.Fatalf("unexpected MicReport for %+v: %+v", tc, synthRep)
		}
		rawBytes, err := os.ReadFile(wavPath)
		if err != nil {
			t.Fatal(err)
		}
		// Verify RIFF fmt chunk audioFormat tag (offset 20..22): 1 = PCM16, 3 = IEEE Float32
		if gotTag := binary.LittleEndian.Uint16(rawBytes[20:22]); gotTag != tc.wantFmtTag {
			t.Fatalf("--format %s wrote WAV audioFormat tag %d, want %d", tc.fmtFlag, gotTag, tc.wantFmtTag)
		}
		dec, err := offline.ReadWAV(bytes.NewReader(rawBytes), 0)
		if err != nil {
			t.Fatalf("ReadWAV (%+v): %v", tc, err)
		}
		if dec.Channels != tc.wantCh || dec.SampleRate != tc.wantRate {
			t.Fatalf("WAV metadata got ch=%d rate=%d, want ch=%d rate=%d",
				dec.Channels, dec.SampleRate, tc.wantCh, tc.wantRate)
		}
		if len(dec.Left) != int(synthRep.CapturedFrames) {
			t.Fatalf("WAV frame count = %d, want CapturedFrames=%d", len(dec.Left), synthRep.CapturedFrames)
		}
		var peak float64
		hasStereoDiff := false
		for i := range dec.Left {
			a := math.Abs(float64(dec.Left[i]))
			if a > peak {
				peak = a
			}
			if math.Abs(float64(dec.Left[i]-dec.Right[i])) > 1e-4 {
				hasStereoDiff = true
			}
		}
		if peak < 0.05 {
			t.Fatalf("WAV recorded silence (peak=%f) for %+v!", peak, tc)
		}
		if tc.wantCh == 2 && !hasStereoDiff {
			t.Fatal("stereo WAV copied Left to Right instead of preserving distinct stereo channels!")
		}
	}

	// 4. Null miniaudio backend list (JSON + human-readable) + non-headless meter + monitor + float32 WAV record:
	var meterOut bytes.Buffer
	if err := runMic([]string{"--synth", "--duration", "90ms"}, &meterOut); err != nil {
		t.Fatalf("runMic --synth live meter: %v", err)
	}
	if !strings.Contains(meterOut.String(), "Capturing from") || !strings.Contains(meterOut.String(), "dBFS") {
		t.Fatalf("expected live terminal meter output, got %q", meterOut.String())
	}
	if barZero, barSilence := renderDBFSBar(0, 10), renderDBFSBar(-80, 10); barZero != "##########" || barSilence != "----------" {
		t.Fatalf("unexpected renderDBFSBar output: zero=%q silence=%q", barZero, barSilence)
	}

	// Verify StreamWAVWriter patches valid partial WAV header even when mid-stream ENOSPC occurs:
	cappedWS := &cappedWriteSeeker{limit: 44 + 4096}
	sw, err := offline.NewStreamWAVWriter(cappedWS, 48000, 1, offline.WAVPCM16)
	if err != nil {
		t.Fatal(err)
	}
	tone := make([]float32, 4096) // 8192 PCM16 bytes > 4096 byte limit after flush!
	for i := range tone {
		tone[i] = 0.5
	}
	_ = sw.WriteInterleaved(tone)
	if cerr := sw.Close(); cerr == nil {
		t.Fatal("expected StreamWAVWriter.Close() to report ENOSPC flush error")
	}
	partialDec, err := offline.ReadWAV(bytes.NewReader(cappedWS.buf), 0)
	if err != nil || len(partialDec.Left) != 2048 {
		t.Fatalf("StreamWAVWriter failed to patch valid partial WAV header on ENOSPC! err=%v frames=%d",
			err, func() int {
				if partialDec == nil {
					return -1
				}
				return len(partialDec.Left)
			}())
	}

	var listOut bytes.Buffer
	if err := runMic([]string{"--list", "--null", "--json"}, &listOut); err != nil {
		if errors.Is(err, input.ErrUnsupported) {
			return // CGO_ENABLED=0 build
		}
		t.Fatalf("runMic --list --null: %v", err)
	}
	var listedDevs []input.DeviceInfo
	if err := json.Unmarshal(listOut.Bytes(), &listedDevs); err != nil {
		t.Fatalf("unmarshal --list --json output: %v (raw=%q)", err, listOut.String())
	}
	var humanListOut bytes.Buffer
	if err := runMic([]string{"--list", "--null"}, &humanListOut); err != nil {
		t.Fatalf("runMic --list --null (human): %v", err)
	}
	if strings.TrimSpace(humanListOut.String()) == "" {
		t.Fatal("expected non-empty human-readable --list output")
	}

	nullWAV := filepath.Join(dir, "null_f32.wav")
	var nullOut bytes.Buffer
	if err := runMic([]string{
		"--null",
		"--monitor",
		"--channels", "1",
		"--format", "float32",
		"-o", nullWAV,
		"--duration", "160ms",
		"--json",
	}, &nullOut); err != nil {
		t.Fatalf("runMic --null --monitor: %v", err)
	}
	var nullRep MicReport
	if err := json.Unmarshal(nullOut.Bytes(), &nullRep); err != nil {
		t.Fatalf("unmarshal null MicReport: %v", err)
	}
	if nullRep.CapturedFrames == 0 || nullRep.PeakDBFS < -30 {
		t.Fatalf("expected active 440 Hz capture in null MicReport, got %+v", nullRep)
	}
	nf, err := os.Open(nullWAV)
	if err != nil {
		t.Fatal(err)
	}
	ndec, err := offline.ReadWAV(nf, 0)
	_ = nf.Close()
	if err != nil || ndec.Channels != 1 || len(ndec.Left) == 0 {
		t.Fatalf("unexpected null float32 mono WAV: dec=%+v err=%v", ndec, err)
	}
}

func TestSeekTargetForDeltaUsesAudibleFrameAfter60sPlayback(t *testing.T) {
	sq := seq.New(nil, seq.Config{SampleRate: 48000})
	sq.Play()
	var evs []ntaudio.Event
	// Start playback at frame 0 (so tr.AnchorFrame remains 0!) and run to 60s (2,880,000 frames):
	evs = sq.AdvanceSlice(0, 256, evs[:0])
	_ = evs

	clk := ntaudio.NewVirtualClock(48000)
	clk.Advance(60 * 48000) // AudibleFrame == 2,880,000 (1:00)

	tr := sq.Transport().Snapshot()
	if tr.AnchorFrame != 0 {
		t.Fatalf("expected AnchorFrame=0 for uninterrupted playback, got %d", tr.AnchorFrame)
	}

	const songDur = 3 * time.Minute
	forward := seekTargetForDelta(tr, clk, songDur, 5*time.Second)
	if forward != 65*time.Second {
		t.Fatalf("Right/'l' seek after 60s = %v, want 1m5s (65s, not 5s!)", forward)
	}
	backward := seekTargetForDelta(tr, clk, songDur, -5*time.Second)
	if backward != 55*time.Second {
		t.Fatalf("Left/'h' seek after 60s = %v, want 55s (not 0s!)", backward)
	}
}

func TestPlayAheadOneHourFailsPromptlyWithoutHanging(t *testing.T) {
	if runtime.GOOS == "ios" {
		t.Skip("desktop play not supported on ios")
	}
	dir := t.TempDir()
	midiPath := filepath.Join(dir, "song.mid")
	sf2Path := filepath.Join(dir, "piano.sf2")
	if err := os.WriteFile(midiPath, testutil.MinimalFixtureSMF(), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sf2Path, testutil.MinimalPianoSF2(), 0o644); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() {
		done <- runPlay([]string{midiPath, "--sf2", sf2Path, "--null", "--ahead", "1h", "--headless"}, &bytes.Buffer{})
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected --ahead 1h to fail with allocation error, got nil")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Core Nit 4: runPlay --ahead 1h hung!")
	}
}

func TestReadPlayKeysIgnoresFunctionAltMouseAndHandlesSplitArrowKeys(t *testing.T) {
	sq := seq.New(nil, seq.Config{SampleRate: 48000})
	sq.Play()
	var evs []ntaudio.Event
	evs = sq.AdvanceSlice(0, 256, evs[:0])
	_ = evs

	clk := ntaudio.NewVirtualClock(48000)
	clk.Advance(20 * 48000) // AudibleFrame = 20s

	pr, pw := io.Pipe()
	defer pr.Close()
	defer pw.Close()

	quitCh := make(chan struct{})
	go readPlayKeysFrom(pr, 25*time.Millisecond, sq, clk, time.Minute, quitCh)

	// 1. Function keys (F1 = \x1bOP, F5 = \x1b[15~), Alt+q (\x1bq), and SGR mouse (\x1b[<0;40;12M)
	// must NOT quit the player and must NOT trigger stray '0' seek-to-zero!
	for _, seqBytes := range [][]byte{
		[]byte("\x1bOP"),
		[]byte("\x1b[15~"),
		[]byte("\x1bq"),
		[]byte("\x1b[<0;40;12M"),
	} {
		if _, err := pw.Write(seqBytes); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(15 * time.Millisecond)
	select {
	case <-quitCh:
		t.Fatal("Core Nit 5: function key / Alt-combo / mouse sequence prematurely quit the player!")
	default:
	}
	evs = sq.AdvanceSlice(256, 512, evs[:0])
	if pos := sq.Transport().Snapshot().PositionAtFrame(20 * 48000); pos < 19*time.Second {
		t.Fatalf("SGR mouse sequence triggered stray seek to %v!", pos)
	}

	// 2. Split Right-Arrow sequence (\x1b, [ , C across separate writes) must seek +5s (20s -> 25s) without quitting:
	for _, b := range []byte{0x1b, '[', 'C'} {
		if _, err := pw.Write([]byte{b}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(3 * time.Millisecond)
	}
	time.Sleep(15 * time.Millisecond)
	select {
	case <-quitCh:
		t.Fatal("Core Nit 5: split Right-Arrow sequence quit the player!")
	default:
	}
	evs = sq.AdvanceSlice(512, 768, evs[:0])
	_ = evs
	if got := sq.Transport().Snapshot().PositionAtFrame(768); got < 24*time.Second || got > 26*time.Second {
		t.Fatalf("expected split Right-Arrow to seek near 25s, got %v", got)
	}

	// 3. Bare Escape (\x1b with >25ms silence) MUST quit cleanly:
	if _, err := pw.Write([]byte{0x1b}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-quitCh:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("bare Escape key did not quit within timeout")
	}
}

type cappedWriteSeeker struct {
	buf   []byte
	pos   int
	limit int
}

func (c *cappedWriteSeeker) Write(p []byte) (int, error) {
	written := 0
	for _, b := range p {
		if c.pos >= c.limit {
			return written, errors.New("simulated ENOSPC: no space left on device")
		}
		if c.pos == len(c.buf) {
			c.buf = append(c.buf, b)
		} else {
			c.buf[c.pos] = b
		}
		c.pos++
		written++
	}
	return written, nil
}

func (c *cappedWriteSeeker) Seek(offset int64, whence int) (int64, error) {
	var next int64
	switch whence {
	case io.SeekStart:
		next = offset
	case io.SeekCurrent:
		next = int64(c.pos) + offset
	case io.SeekEnd:
		next = int64(len(c.buf)) + offset
	default:
		return 0, errors.New("bad whence")
	}
	if next < 0 || next > int64(len(c.buf)) {
		return 0, errors.New("seek out of bounds")
	}
	c.pos = int(next)
	return next, nil
}
