// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package mediabox_test

import (
	"encoding/binary"
	"errors"
	"go/parser"
	"go/token"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/engine"
	"nimbleterminal.dev/ntaudio/source/mediabox"
)

func encodeWireAudioPayload(gen, seq uint64, pts time.Duration, frames uint32, flags byte, samples []int16) []byte {
	out := make([]byte, mediabox.AudioHeaderBytes+len(samples)*2)
	binary.BigEndian.PutUint64(out[0:8], gen)
	binary.BigEndian.PutUint64(out[8:16], seq)
	binary.BigEndian.PutUint64(out[16:24], uint64(int64(pts)))
	binary.BigEndian.PutUint32(out[24:28], frames)
	out[28] = flags
	for i, s := range samples {
		binary.BigEndian.PutUint16(out[mediabox.AudioHeaderBytes+i*2:], uint16(s))
	}
	return out
}

func TestAdapterSinkClockEngineIntegrationAndZeroAllocs(t *testing.T) {
	clk := ntaudio.NewVirtualClock(ntaudio.SampleRate)
	clk.SetLatencyFrames(512)

	ad, err := mediabox.New(mediabox.Config{
		Clock:          clk,
		JitterBuffer:   40 * time.Millisecond,
		BufferCapacity: 250 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ad.Close() }()

	// Attach adapter.Source() permanently to an engine graph BEFORE Configure:
	pcmNode := engine.NewPCMSourceNode(10, ad.Source())
	gb := engine.NewGraphBuilder(engine.DefaultMaxBlockFrames)
	gb.AddChannel(11, pcmNode, 0, 1.0, 0.0, nil)
	eng := engine.New(engine.Config{SampleRate: ntaudio.SampleRate})
	eng.SwapGraph(gb.Build())

	if err := ad.Configure(mediabox.AudioConfig{
		Rate:           mediabox.AudioSampleRate,
		Channels:       2,
		MaxChunkFrames: 1024,
	}); err != nil {
		t.Fatalf("Configure stereo: %v", err)
	}

	const chunkFrames = 480 // 10 ms
	stereoChunk := make([]int16, chunkFrames*2)
	for i := 0; i < chunkFrames; i++ {
		ph := 2.0 * math.Pi * 440.0 * float64(i) / 48000.0
		v := int16(math.Round(math.Sin(ph) * 20000.0))
		stereoChunk[i*2] = v
		stereoChunk[i*2+1] = -v
	}

	// Feed 6 chunks (60 ms > 40 ms jitter buffer):
	var seq uint64
	for k := 0; k < 6; k++ {
		seq++
		ok := ad.Write(mediabox.AudioChunk{
			Gen:      1,
			Seq:      seq,
			PTS:      time.Duration(k) * 10 * time.Millisecond,
			Channels: 2,
			Samples:  stereoChunk,
		})
		if !ok {
			t.Fatalf("Write #%d returned false unexpectedly", k+1)
		}
	}

	outL := make([]float32, 256)
	outR := make([]float32, 256)

	// Verify 0 heap allocations on Write + Engine.Render:
	stepK := 6
	allocs := testing.AllocsPerRun(50, func() {
		f := clk.PlayedFrames()
		eng.Render(f, outL, outR)
		clk.Advance(256)
		seq++
		_ = ad.Write(mediabox.AudioChunk{
			Gen:      1,
			Seq:      seq,
			PTS:      time.Duration(stepK) * 10 * time.Millisecond,
			Channels: 2,
			Samples:  stereoChunk[:256*2],
		})
		stepK++
	})
	if allocs != 0 {
		t.Fatalf("Adapter.Write + Engine.Render allocs = %v, want 0", allocs)
	}

	pts, gen, ok := ad.AudibleMediaTime()
	if !ok || gen != 1 || pts <= 0 {
		t.Fatalf("unexpected AudibleMediaTime: pts=%v gen=%d ok=%v", pts, gen, ok)
	}

	// Reconfigure to MONO (simulating audio track switch) while keeping the exact
	// same *pcm.Source wired into engine.Engine, and verify wire parsing + limiter!
	if err := ad.Configure(mediabox.AudioConfig{
		Rate:           mediabox.AudioSampleRate,
		Channels:       1,
		MaxChunkFrames: 1024,
	}); err != nil {
		t.Fatalf("Configure mono: %v", err)
	}
	ad.Flush(2)
	ad.SetGain(50.0) // hostile gain -> clamped to 1.0, and Engine soft-limits at <= 0.999!

	fullScaleMono := make([]int16, chunkFrames)
	for i := range fullScaleMono {
		if i&1 == 0 {
			fullScaleMono[i] = 32767
		} else {
			fullScaleMono[i] = -32768
		}
	}

	for k := 0; k < 6; k++ {
		wire := encodeWireAudioPayload(2, uint64(k+1), 5*time.Second+time.Duration(k)*10*time.Millisecond, chunkFrames, 0, fullScaleMono)
		accepted, werr := ad.ParseAndWriteWireAudio(wire, 2)
		if werr != nil || !accepted {
			t.Fatalf("ParseAndWriteWireAudio #%d: accepted=%v err=%v", k+1, accepted, werr)
		}
	}

	var peak float32
	for b := 0; b < 8; b++ {
		f := clk.PlayedFrames()
		eng.Render(f, outL, outR)
		clk.Advance(256)
		for i := range outL {
			a := float32(math.Abs(float64(outL[i])))
			if a > peak {
				peak = a
			}
			if a > 0.9991 {
				t.Fatalf("full-scale noise exceeded master soft limiter ceiling: %g", a)
			}
		}
	}
	if peak < 0.85 {
		t.Fatalf("expected non-silent mono track output through engine, peak=%g", peak)
	}

	pts2, gen2, ok2 := ad.AudibleMediaTime()
	if !ok2 || gen2 != 2 || pts2 < 5*time.Second {
		t.Fatalf("expected post-switch gen=2 media time >= 5s, got pts=%v gen=%d ok=%v", pts2, gen2, ok2)
	}

	// Finding 10 regression: ParamMute on PCMSourceNode must silence audio WITHOUT
	// pausing the stream (AudibleMediaTime keeps advancing and feeder writes never drop):
	evRing := eng.AddProducer(64)
	evRing.TryPush(ntaudio.ParamEvent(clk.PlayedFrames(), 10, ntaudio.ParamMute, 1.0))
	ptsBeforeMute, _, _ := ad.AudibleMediaTime()
	dropsBeforeMute := ad.DroppedChunks()

	var mutedPeak float32
	for k := 0; k < 10; k++ {
		wire := encodeWireAudioPayload(2, uint64(10+k), 5*time.Second+time.Duration(6+k)*10*time.Millisecond, chunkFrames, 0, fullScaleMono)
		accepted, werr := ad.ParseAndWriteWireAudio(wire, 2)
		if werr != nil || !accepted {
			t.Fatalf("muted feeder write #%d rejected: accepted=%v err=%v", k, accepted, werr)
		}
		f := clk.PlayedFrames()
		eng.Render(f, outL, outR)
		clk.Advance(chunkFrames)
		// Block k==0 ramps smoothly down to 0; blocks k>=1 must be completely silent:
		if k >= 1 {
			for i := range outL {
				if a := float32(math.Abs(float64(outL[i]))); a > mutedPeak {
					mutedPeak = a
				}
			}
		}
	}
	if mutedPeak > 1e-6 {
		t.Fatalf("expected muted PCMSourceNode output == 0, got peak=%g", mutedPeak)
	}
	if ad.DroppedChunks() != dropsBeforeMute {
		t.Fatalf("muting PCMSourceNode caused feeder drops (%d -> %d)", dropsBeforeMute, ad.DroppedChunks())
	}
	ptsAfterMute, _, okAfterMute := ad.AudibleMediaTime()
	if !okAfterMute || ptsAfterMute <= ptsBeforeMute+50*time.Millisecond {
		t.Fatalf("AudibleMediaTime stalled while muted: before=%v after=%v", ptsBeforeMute, ptsAfterMute)
	}

	// Unmuting restores audible output without stale backlog:
	evRing.TryPush(ntaudio.ParamEvent(clk.PlayedFrames(), 10, ntaudio.ParamMute, 0.0))
	var unmutedPeak float32
	for k := 0; k < 3; k++ {
		wire := encodeWireAudioPayload(2, uint64(30+k), 5*time.Second+time.Duration(16+k)*10*time.Millisecond, chunkFrames, 0, fullScaleMono)
		_, _ = ad.ParseAndWriteWireAudio(wire, 2)
		f := clk.PlayedFrames()
		eng.Render(f, outL, outR)
		clk.Advance(chunkFrames)
		for i := range outL {
			if a := float32(math.Abs(float64(outL[i]))); a > unmutedPeak {
				unmutedPeak = a
			}
		}
	}
	if unmutedPeak < 0.5 {
		t.Fatalf("expected unmuted PCMSourceNode to restore gain, got peak=%g", unmutedPeak)
	}
}

func TestAdapterBackpressureAndHostileViolations(t *testing.T) {
	// 1. Write before Configure closes permanently with ErrProtocol:
	adUnconf, err := mediabox.New(mediabox.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if adUnconf.Write(mediabox.AudioChunk{Gen: 1, Seq: 1, Channels: 2, Samples: []int16{1, 2}}) {
		t.Fatal("expected Write before Configure to return false")
	}
	if !adUnconf.Closed() || !adUnconf.Violated() || !errors.Is(adUnconf.LastError(), mediabox.ErrProtocol) {
		t.Fatalf("expected closed+violated ErrProtocol, got err=%v", adUnconf.LastError())
	}

	// 2. Invalid Configure arguments rejected with ErrProtocol:
	adCfg, _ := mediabox.New(mediabox.Config{})
	if err := adCfg.Configure(mediabox.AudioConfig{Rate: 44100, Channels: 2, MaxChunkFrames: 512}); !errors.Is(err, mediabox.ErrProtocol) {
		t.Fatalf("expected ErrProtocol for non-48kHz rate, got %v", err)
	}
	if err := adCfg.Configure(mediabox.AudioConfig{Rate: 48000, Channels: 6, MaxChunkFrames: 512}); !errors.Is(err, mediabox.ErrProtocol) {
		t.Fatalf("expected ErrProtocol for >2 channels, got %v", err)
	}
	if err := adCfg.Configure(mediabox.AudioConfig{Rate: 48000, Channels: 2, MaxChunkFrames: 99999}); !errors.Is(err, mediabox.ErrProtocol) {
		t.Fatalf("expected ErrProtocol for >4096 MaxChunkFrames, got %v", err)
	}

	// 3. Ring flood returns false without closing (honest host backpressure),
	// AND retrying the exact rejected Seq after draining succeeds without tripping ErrProtocol!
	adFlood, _ := mediabox.New(mediabox.Config{
		JitterBuffer:   20 * time.Millisecond,
		BufferCapacity: 80 * time.Millisecond,
	})
	_ = adFlood.Configure(mediabox.AudioConfig{Rate: 48000, Channels: 2, MaxChunkFrames: 1024})
	samples := make([]int16, 512*2)
	var rejectedSeq uint64
	for k := uint64(1); k <= 50; k++ {
		ok := adFlood.Write(mediabox.AudioChunk{
			Gen:      1,
			Seq:      k,
			PTS:      time.Duration(k) * 10 * time.Millisecond,
			Channels: 2,
			Samples:  samples,
		})
		if !ok {
			rejectedSeq = k
			break
		}
	}
	if rejectedSeq == 0 || adFlood.DroppedChunks() == 0 {
		t.Fatal("expected ring flood to trigger backpressure rejection")
	}
	if adFlood.Closed() || adFlood.Violated() {
		t.Fatal("honest ring backpressure must NOT close or violate adapter")
	}

	// Drain buffered audio so ring has space, then retry the EXACT rejectedSeq via both Write and Wire:
	drainL := make([]float32, 1024)
	drainR := make([]float32, 1024)
	for i := 0; i < 6; i++ {
		adFlood.Source().Render(uint64(i*1024), drainL, drainR)
	}
	if !adFlood.Write(mediabox.AudioChunk{
		Gen:      1,
		Seq:      rejectedSeq,
		PTS:      time.Duration(rejectedSeq) * 10 * time.Millisecond,
		Channels: 2,
		Samples:  samples,
	}) {
		t.Fatalf("retry of backpressured chunk Seq=%d failed: closed=%v err=%v", rejectedSeq, adFlood.Closed(), adFlood.LastError())
	}

	// Also verify ParseAndWriteWireAudio backpressure retry on same wire Seq:
	var rejectedWireSeq uint64
	for seq := rejectedSeq + 1; seq <= rejectedSeq+50; seq++ {
		wire := encodeWireAudioPayload(1, seq, time.Duration(seq)*10*time.Millisecond, 512, 0, samples)
		accepted, werr := adFlood.ParseAndWriteWireAudio(wire, 1)
		if werr != nil {
			t.Fatalf("unexpected wire error on flood: %v", werr)
		}
		if !accepted {
			rejectedWireSeq = seq
			break
		}
	}
	if rejectedWireSeq == 0 {
		t.Fatal("expected wire flood to trigger backpressure")
	}
	for i := 0; i < 6; i++ {
		adFlood.Source().Render(uint64(10000+i*1024), drainL, drainR)
	}
	retryWire := encodeWireAudioPayload(1, rejectedWireSeq, time.Duration(rejectedWireSeq)*10*time.Millisecond, 512, 0, samples)
	if accepted, werr := adFlood.ParseAndWriteWireAudio(retryWire, 1); werr != nil || !accepted {
		t.Fatalf("retry of backpressured wire Seq=%d failed: accepted=%v err=%v", rejectedWireSeq, accepted, werr)
	}

	// 4. Duplicate/decreasing Seq (after accepted Seq) closes permanently:
	if adFlood.Write(mediabox.AudioChunk{Gen: 1, Seq: 1, PTS: time.Second, Channels: 2, Samples: samples[:4]}) {
		t.Fatal("expected decreasing Seq to fail")
	}
	if !adFlood.Closed() || !adFlood.Violated() || !errors.Is(adFlood.LastError(), mediabox.ErrProtocol) {
		t.Fatalf("expected ErrProtocol on decreasing Seq, got %v", adFlood.LastError())
	}

	// 5. Wire-level hostile payloads (0xffffffff frames without allocating, unknown flags, future gen):
	cases := []struct {
		name    string
		payload []byte
		maxGen  uint64
	}{
		{
			name: "HugeFramesLie_0xffffffff",
			payload: func() []byte {
				b := make([]byte, mediabox.AudioHeaderBytes+4)
				binary.BigEndian.PutUint64(b[0:8], 1)
				binary.BigEndian.PutUint64(b[8:16], 1)
				binary.BigEndian.PutUint32(b[24:28], 0xffffffff)
				return b
			}(),
			maxGen: 1,
		},
		{
			name:    "UnknownFlagsBit",
			payload: encodeWireAudioPayload(1, 1, 0, 2, 0x80, []int16{1, 2, 3, 4}),
			maxGen:  1,
		},
		{
			name:    "FutureGeneration",
			payload: encodeWireAudioPayload(9, 1, 0, 2, 0, []int16{1, 2, 3, 4}),
			maxGen:  2,
		},
		{
			name:    "ZeroSeq",
			payload: encodeWireAudioPayload(1, 0, 0, 2, 0, []int16{1, 2, 3, 4}),
			maxGen:  1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ad, _ := mediabox.New(mediabox.Config{})
			_ = ad.Configure(mediabox.DefaultAudioConfig())
			ok, werr := ad.ParseAndWriteWireAudio(tc.payload, tc.maxGen)
			if ok || !errors.Is(werr, mediabox.ErrProtocol) || !ad.Closed() || !ad.Violated() {
				t.Fatalf("%s: expected ErrProtocol + closed, got ok=%v err=%v", tc.name, ok, werr)
			}
		})
	}
}

func TestMediaboxImportIsolationRule(t *testing.T) {
	if runtime.GOOS == "js" {
		t.Skip("filesystem AST scan runs on host OS")
	}
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, statErr := os.Stat(filepath.Join(repoRoot, "go.mod")); statErr != nil {
		t.Skip("repo root go.mod not accessible")
	}

	fset := token.NewFileSet()
	sawPkgMediaboxInAdapter := false

	err = filepath.WalkDir(repoRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			name := d.Name()
			if name == ".git" || name == "node_modules" || name == ".build" || name == "dist" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		f, parseErr := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if parseErr != nil {
			return parseErr
		}
		rel, _ := filepath.Rel(repoRoot, path)
		relSlash := filepath.ToSlash(rel)
		for _, imp := range f.Imports {
			impPath := strings.Trim(imp.Path.Value, `"`)
			if impPath == "nimbleterminal.dev/ntconfine" || strings.HasPrefix(impPath, "nimbleterminal.dev/ntconfine/") {
				t.Errorf("%s imports forbidden ntconfine package %q", relSlash, impPath)
			}
			if impPath == "nimbleterminal.dev/ntmediabox" {
				t.Errorf("%s imports forbidden dual-licensed root module %q", relSlash, impPath)
			}
			if strings.HasPrefix(impPath, "nimbleterminal.dev/ntmediabox/") {
				if impPath != "nimbleterminal.dev/ntmediabox/pkg/mediabox" {
					t.Errorf("%s imports disallowed ntmediabox subpackage %q", relSlash, impPath)
				}
				if !strings.HasPrefix(relSlash, "source/mediabox/") {
					t.Errorf("%s imports pkg/mediabox outside source/mediabox", relSlash)
				} else {
					sawPkgMediaboxInAdapter = true
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !sawPkgMediaboxInAdapter {
		t.Fatal("expected source/mediabox to import nimbleterminal.dev/ntmediabox/pkg/mediabox")
	}
}
