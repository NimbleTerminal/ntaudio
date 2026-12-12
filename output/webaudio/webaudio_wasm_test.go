// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

//go:build js && wasm

package webaudio

import (
	"encoding/binary"
	"math"
	"syscall/js"
	"testing"
	"time"

	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/inst/sf2"
	"nimbleterminal.dev/ntaudio/internal/testutil"
	"nimbleterminal.dev/ntaudio/midi"
	"nimbleterminal.dev/ntaudio/output"
	"nimbleterminal.dev/ntaudio/output/offline"
	"nimbleterminal.dev/ntaudio/seq"
)

func TestWebAudioSABAndMessagePortModesInWASM(t *testing.T) {
	song, err := midi.Parse(testutil.MinimalFixtureSMF())
	if err != nil {
		t.Fatal(err)
	}
	font, err := sf2.ParseSoundFont(testutil.MinimalPianoSF2(), sf2.WithLimits(sf2.CompactLimits()))
	if err != nil {
		t.Fatal(err)
	}
	sy, err := sf2.NewSynth(font, sf2.DefaultSynthConfig())
	if err != nil {
		t.Fatal(err)
	}
	sr := offline.NewSongRenderer(song, sy, seq.Config{SampleRate: ntaudio.SampleRate})

	// 1. Test SharedArrayBuffer mode (using SharedArrayBuffer if available in Node, else ArrayBuffer):
	const capFrames = 8192
	sabCtor := js.Global().Get("SharedArrayBuffer")
	useAtomics := js.Value{}
	if sabCtor.IsUndefined() {
		sabCtor = js.Global().Get("ArrayBuffer")
	} else {
		useAtomics = js.Global().Get("Atomics")
	}
	ctrlBuf := sabCtor.New(16)
	ctrlArr := js.Global().Get("Int32Array").New(ctrlBuf)
	sampBuf := sabCtor.New(capFrames * 8)
	sampBytes := js.Global().Get("Uint8Array").New(sampBuf)

	outSAB := New(BridgeOptions{
		Mode:           TransportSAB,
		SampleRate:     48000,
		InitialState:   StateSuspended,
		ControlUint32:  ctrlArr,
		SampleBytes:    sampBytes,
		CapacityFrames: capFrames,
		AtomicsObj:     useAtomics,
	})
	sr.Sequencer().Play()
	if err := outSAB.Start(sr, output.Config{SampleRate: 48000}); err != nil {
		t.Fatalf("SAB Start: %v", err)
	}
	if outSAB.State() != StateSuspended {
		t.Fatalf("expected initial StateSuspended, got %q", outSAB.State())
	}

	// Verify Prefill wrote >= 60 ms (2880 frames) into SAB even before Resume()!
	w0 := uint32(ctrlArr.Index(sabIdxWrite).Int())
	if w0 < 2880 {
		t.Fatalf("expected SAB prefill >= 2880 frames, got %d", w0)
	}

	outSAB.Resume()
	if outSAB.State() != StateRunning {
		t.Fatalf("expected StateRunning after Resume, got %q", outSAB.State())
	}

	// Simulate AudioWorklet consuming 10 quanta (1280 frames) and verify non-silent samples:
	rawBack := make([]byte, 1280*8)
	js.CopyBytesToGo(rawBack, sampBytes.Call("subarray", 0, 1280*8))
	ctrlArr.SetIndex(sabIdxRead, 1280)
	outSAB.StepForTest()
	_ = outSAB.Stop()

	nonZeroSAB := false
	for i := 0; i < 1280*2; i++ {
		bits := binary.LittleEndian.Uint32(rawBack[i*4 : i*4+4])
		if math.Float32frombits(bits) != 0 {
			nonZeroSAB = true
			break
		}
	}
	if !nonZeroSAB {
		t.Fatal("SAB mode produced all-zero samples for playing fixture")
	}

	// 2. Test MessagePort fallback mode + suspend/resume recovery:
	var postedFrames int
	var nonZeroPort bool
	outPort := New(BridgeOptions{
		Mode:         TransportMessagePort,
		SampleRate:   48000,
		InitialState: StateRunning,
		PostChunk: func(b []byte, frames int) {
			postedFrames += frames
			for i := 0; i+4 <= len(b); i += 4 {
				if math.Float32frombits(binary.LittleEndian.Uint32(b[i:i+4])) != 0 {
					nonZeroPort = true
				}
			}
		},
	})
	sr.Sequencer().Play()
	if err := outPort.Start(sr, output.Config{SampleRate: 48000}); err != nil {
		t.Fatalf("MessagePort Start: %v", err)
	}
	if postedFrames < 4800 {
		t.Fatalf("expected MessagePort prefill >= 4800 frames (100ms), got %d", postedFrames)
	}
	if !nonZeroPort {
		t.Fatal("MessagePort fallback produced all-zero samples")
	}

	outPort.NotifyContextState(StateSuspended, 10*time.Millisecond)
	outPort.ReportWorkletClock(2048, 0)
	outPort.NotifyContextState(StateRunning, 10*time.Millisecond)
	outPort.ReportWorkletClock(4096, 0)
	if outPort.Clock().PlayedFrames() != 4096 {
		t.Fatalf("expected PlayedFrames=4096, got %d", outPort.Clock().PlayedFrames())
	}
	_ = outPort.Stop()

	// 3. Verify portRingSink capacity normalization and WriteStereo backpressure:
	var bpChunks int
	var bpFrames int
	ps := newPortRingSink(131072, func(_ []byte, frames int) {
		bpChunks++
		bpFrames += frames
	})
	if ps.Cap() != 131072 {
		t.Fatalf("expected portRingSink Cap=131072, got %d", ps.Cap())
	}
	small := newPortRingSink(4096, func(_ []byte, frames int) {
		bpChunks++
		bpFrames += frames
	})
	bufL := make([]float32, 3000)
	bufR := make([]float32, 3000)
	wp := small.WriteStereo(0, bufL, bufR)
	if wp != 3000 || bpFrames != 3000 {
		t.Fatalf("first WriteStereo: wp=%d bpFrames=%d, want 3000", wp, bpFrames)
	}
	// Second 3000-frame write against 4096 capacity with readPos=0 must clamp at 1096 frames:
	wp = small.WriteStereo(wp, bufL, bufR)
	if wp != 4096 || bpFrames != 4096 {
		t.Fatalf("clamped WriteStereo: wp=%d bpFrames=%d, want 4096", wp, bpFrames)
	}
	// Full ring must apply backpressure without posting a chunk:
	chunksBeforeFull := bpChunks
	wp = small.WriteStereo(wp, bufL, bufR)
	if wp != 4096 || bpChunks != chunksBeforeFull {
		t.Fatalf("full WriteStereo did not apply backpressure: wp=%d chunks=%d->%d", wp, chunksBeforeFull, bpChunks)
	}
}
