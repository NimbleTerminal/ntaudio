// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

//go:build js && wasm

package audiokit

import (
	"math"
	"syscall/js"
	"testing"

	"nimbleterminal.dev/ntaudio"
)

type noopRenderer struct{}

func (noopRenderer) Render(_ uint64, left, right []float32) {
	clear(left)
	clear(right)
}

func (noopRenderer) RenderStream(_ ntaudio.StreamID, _ uint64, mono []float32) {
	clear(mono)
}

func TestHostJSTargetAheadMsReportsRenderAheadNotOutputLatency(t *testing.T) {
	prev := js.Global().Get("__ntaudioBridge")
	defer js.Global().Set("__ntaudioBridge", prev)

	// Install a mock bridge with a large 180 ms downstream hardware outputLatencySec
	// so NowFrames - AudibleFrame (~180 ms) differs sharply from pump RenderAheadFrames (32 ms -> grows on underrun).
	var clockFn js.Value
	bridge := js.Global().Get("Object").New()
	bridge.Set("mode", "messageport")
	bridge.Set("sampleRate", 48000)
	bridge.Set("state", "running")
	bridge.Set("outputLatencySec", 0.180) // 180 ms hardware output latency!
	bridge.Set("capacityFrames", 32768)
	postFn := js.FuncOf(func(_ js.Value, _ []js.Value) any { return nil })
	defer postFn.Release()
	bindFn := js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) >= 2 {
			clockFn = args[1]
		}
		return nil
	})
	defer bindFn.Release()
	bridge.Set("postChunk", postFn)
	bridge.Set("bindCallbacks", bindFn)
	js.Global().Set("__ntaudioBridge", bridge)

	h := NewHost(false)
	defer h.Close()
	if err := h.Start(noopRenderer{}); err != nil {
		t.Fatalf("Host.Start: %v", err)
	}

	// Advance playback clock with 0 underruns: TargetAheadMs must report pump RenderAheadFrames (~32 ms),
	// NEVER the 180 ms hardware outputLatencySec!
	if clockFn.Type() != js.TypeFunction {
		t.Fatal("expected Host to bind clock callback")
	}
	clockFn.Invoke(4800, 0)
	ahead0 := h.TargetAheadMs()
	if math.Abs(ahead0-32.0) > 2.0 {
		t.Fatalf("initial TargetAheadMs = %.2f ms, want ~32.0 ms (not 180 ms hardware latency)", ahead0)
	}

	// Simulate worklet underruns: pump AdaptiveDepth grows RenderAheadFrames and TargetAheadMs must increase!
	clockFn.Invoke(9600, 3)
	ahead1 := h.TargetAheadMs()
	if ahead1 <= ahead0 {
		t.Fatalf("expected TargetAheadMs to grow after underrun, got %.2f ms -> %.2f ms", ahead0, ahead1)
	}
	if ahead1 > 105.0 {
		t.Fatalf("TargetAheadMs = %.2f ms exceeded interactivePortMaxAhead (100 ms), leaked outputLatency!", ahead1)
	}
}
