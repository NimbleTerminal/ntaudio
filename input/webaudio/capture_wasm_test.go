// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

//go:build js && wasm

package webaudio

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"syscall/js"
	"testing"
	"time"

	"nimbleterminal.dev/ntaudio/input"
)

type mockMediaHarness struct {
	pushFrames     func(samples []float32)
	pushDropNotice func(dropped int)
	fireTrackEvent func(name string)
	stoppedTracks  func() int
	closedCtxs     func() int
	resolveNextGUM func()
}

func installMockBrowserMedia(t *testing.T, opts map[string]any) mockMediaHarness {
	t.Helper()
	g := js.Global()
	origSecure := g.Get("isSecureContext")
	origNav := g.Get("navigator")
	origAudioCtx := g.Get("AudioContext")
	origWorkletNode := g.Get("AudioWorkletNode")

	var fns []js.Func
	reg := func(fn func(this js.Value, args []js.Value) any) js.Func {
		jf := js.FuncOf(fn)
		fns = append(fns, jf)
		return jf
	}

	defineGlobal := func(prop string, val any) {
		desc := g.Get("Object").New()
		desc.Set("value", val)
		desc.Set("configurable", true)
		desc.Set("writable", true)
		g.Get("Object").Call("defineProperty", g, prop, desc)
	}

	t.Cleanup(func() {
		defineGlobal("isSecureContext", origSecure)
		defineGlobal("navigator", origNav)
		defineGlobal("AudioContext", origAudioCtx)
		defineGlobal("AudioWorkletNode", origWorkletNode)
		for _, f := range fns {
			f.Release()
		}
	})

	secure, ok := opts["secure"].(bool)
	if !ok {
		secure = true
	}
	defineGlobal("isSecureContext", secure)

	errName, _ := opts["gumError"].(string)
	hasPrimitiveReject := false
	primitiveRejectVal := opts["gumRejectPrimitive"]
	if _, exists := opts["gumRejectPrimitive"]; exists {
		hasPrimitiveReject = true
	}
	manualGUM, _ := opts["manualGUM"].(bool)
	throwCreateSource, _ := opts["throwCreateSource"].(bool)
	ctxInitialState, _ := opts["ctxState"].(string)
	if ctxInitialState == "" {
		ctxInitialState = "running"
	}
	resumeStaysSuspended, _ := opts["resumeStaysSuspended"].(bool)

	stoppedTracks := 0
	closedCtxs := 0
	var activePort js.Value
	var pendingResolve js.Value
	var lastTrack js.Value

	makeStream := func() js.Value {
		track := g.Get("Object").New()
		track.Set("label", "USB Studio Condenser")
		track.Set("stop", reg(func(_ js.Value, _ []js.Value) any {
			stoppedTracks++
			return nil
		}))
		lastTrack = track
		tracks := g.Get("Array").New()
		tracks.Call("push", track)

		ms := g.Get("Object").New()
		ms.Set("getTracks", reg(func(_ js.Value, _ []js.Value) any { return tracks }))
		ms.Set("getAudioTracks", reg(func(_ js.Value, _ []js.Value) any { return tracks }))
		return ms
	}

	navObj := g.Get("Object").New()
	mdObj := g.Get("Object").New()

	mdObj.Set("enumerateDevices", reg(func(_ js.Value, _ []js.Value) any {
		arr := g.Get("Array").New()
		d1 := g.Get("Object").New()
		d1.Set("kind", "audioinput")
		d1.Set("deviceId", "usb-mic-1")
		d1.Set("label", "USB Studio Condenser")
		arr.Call("push", d1)

		d2 := g.Get("Object").New()
		d2.Set("kind", "audiooutput")
		d2.Set("deviceId", "spk-1")
		d2.Set("label", "Speakers")
		arr.Call("push", d2)
		return g.Get("Promise").Call("resolve", arr)
	}))

	mdObj.Set("getUserMedia", reg(func(_ js.Value, _ []js.Value) any {
		if hasPrimitiveReject {
			return g.Get("Promise").Call("reject", primitiveRejectVal)
		}
		if errName != "" {
			domErr := g.Get("Object").New()
			domErr.Set("name", errName)
			domErr.Set("message", "simulated "+errName)
			return g.Get("Promise").Call("reject", domErr)
		}
		if manualGUM {
			exec := reg(func(_ js.Value, pArgs []js.Value) any {
				pendingResolve = pArgs[0]
				return nil
			})
			return g.Get("Promise").New(exec)
		}
		return g.Get("Promise").Call("resolve", makeStream())
	}))
	navObj.Set("mediaDevices", mdObj)
	defineGlobal("navigator", navObj)

	defineGlobal("AudioContext", reg(func(_ js.Value, _ []js.Value) any {
		ctxObj := g.Get("Object").New()
		ctxObj.Set("sampleRate", 48000)
		ctxObj.Set("state", ctxInitialState)
		ctxObj.Set("resume", reg(func(_ js.Value, _ []js.Value) any {
			if !resumeStaysSuspended {
				ctxObj.Set("state", "running")
			}
			return g.Get("Promise").Call("resolve", js.Undefined())
		}))
		aw := g.Get("Object").New()
		aw.Set("addModule", reg(func(_ js.Value, _ []js.Value) any {
			return g.Get("Promise").Call("resolve", js.Undefined())
		}))
		ctxObj.Set("audioWorklet", aw)
		if throwCreateSource {
			ctxObj.Set("createMediaStreamSource", g.Get("Function").New(`throw new Error("Connecting AudioNodes from AudioContexts with different sample-rate")`))
		} else {
			ctxObj.Set("createMediaStreamSource", reg(func(_ js.Value, _ []js.Value) any {
				src := g.Get("Object").New()
				src.Set("connect", reg(func(_ js.Value, _ []js.Value) any { return nil }))
				src.Set("disconnect", reg(func(_ js.Value, _ []js.Value) any { return nil }))
				return src
			}))
		}
		ctxObj.Set("close", reg(func(_ js.Value, _ []js.Value) any {
			closedCtxs++
			return g.Get("Promise").Call("resolve", js.Undefined())
		}))
		return ctxObj
	}))

	var recycledCount int
	defineGlobal("AudioWorkletNode", reg(func(_ js.Value, _ []js.Value) any {
		node := g.Get("Object").New()
		port := g.Get("Object").New()
		port.Set("postMessage", reg(func(_ js.Value, args []js.Value) any {
			if len(args) > 0 && args[0].InstanceOf(g.Get("ArrayBuffer")) {
				recycledCount++
			}
			return nil
		}))
		activePort = port
		node.Set("port", port)
		node.Set("connect", reg(func(_ js.Value, _ []js.Value) any { return nil }))
		node.Set("disconnect", reg(func(_ js.Value, _ []js.Value) any { return nil }))
		return node
	}))

	return mockMediaHarness{
		pushFrames: func(samples []float32) {
			if activePort.IsUndefined() || activePort.IsNull() {
				return
			}
			cb := activePort.Get("onmessage")
			if cb.Type() != js.TypeFunction {
				return
			}
			raw := make([]byte, len(samples)*4)
			for i, v := range samples {
				binary.LittleEndian.PutUint32(raw[i*4:i*4+4], math.Float32bits(v))
			}
			u8 := g.Get("Uint8Array").New(len(raw))
			js.CopyBytesToJS(u8, raw)
			// Deliver the underlying ArrayBuffer (matching real NtAudioMicCaptureProcessor)
			// and verify recyclePort.postMessage returns it to the worklet pool!
			beforeRecycle := recycledCount
			ev := g.Get("Object").New()
			ev.Set("data", u8.Get("buffer"))
			cb.Invoke(ev)
			if recycledCount != beforeRecycle+1 {
				panic(fmt.Sprintf("ingestWorkletData failed to recycle ArrayBuffer back to worklet port (recycled=%d->%d)", beforeRecycle, recycledCount))
			}
		},
		pushDropNotice: func(dropped int) {
			if activePort.IsUndefined() || activePort.IsNull() {
				return
			}
			cb := activePort.Get("onmessage")
			if cb.Type() != js.TypeFunction {
				return
			}
			payload := g.Get("Object").New()
			payload.Set("dropped", dropped)
			ev := g.Get("Object").New()
			ev.Set("data", payload)
			cb.Invoke(ev)
		},
		fireTrackEvent: func(name string) {
			if lastTrack.IsUndefined() || lastTrack.IsNull() {
				return
			}
			cb := lastTrack.Get(name)
			if cb.Type() == js.TypeFunction {
				cb.Invoke()
			}
		},
		stoppedTracks: func() int { return stoppedTracks },
		closedCtxs:    func() int { return closedCtxs },
		resolveNextGUM: func() {
			if !pendingResolve.IsUndefined() && pendingResolve.Type() == js.TypeFunction {
				fn := pendingResolve
				pendingResolve = js.Undefined()
				fn.Invoke(makeStream())
			}
		},
	}
}

func TestWebAudioCaptureErrorsAndLifecycle(t *testing.T) {
	// 1. Insecure context:
	installMockBrowserMedia(t, map[string]any{"secure": false})
	if _, err := Open(context.Background(), input.Config{}); !errors.Is(err, input.ErrInsecureContext) {
		t.Fatalf("expected ErrInsecureContext, got %v", err)
	}

	// 2. Permission denied (NotAllowedError -> ErrPermissionDenied):
	installMockBrowserMedia(t, map[string]any{"gumError": "NotAllowedError"})
	if err := RequestPermission(context.Background()); !errors.Is(err, input.ErrPermissionDenied) {
		t.Fatalf("expected ErrPermissionDenied, got %v", err)
	}

	// 3. Missing hardware (NotFoundError -> ErrNoDevice / ErrDeviceUnavailable):
	installMockBrowserMedia(t, map[string]any{"gumError": "NotFoundError"})
	if _, err := Open(context.Background(), input.Config{}); !errors.Is(err, input.ErrNoDevice) || !errors.Is(err, input.ErrDeviceUnavailable) {
		t.Fatalf("expected ErrNoDevice wrapping ErrDeviceUnavailable, got %v", err)
	}

	// 4. Finding 6: Synchronous JS exception after getUserMedia grant must NOT panic and MUST stop tracks!
	hThrow := installMockBrowserMedia(t, map[string]any{"throwCreateSource": true})
	if _, err := Open(context.Background(), input.Config{}); !errors.Is(err, input.ErrDeviceUnavailable) {
		t.Fatalf("expected ErrDeviceUnavailable on createMediaStreamSource throw, got %v", err)
	}
	if hThrow.stoppedTracks() != 1 || hThrow.closedCtxs() != 1 {
		t.Fatalf("JS exception leaked MediaStream or AudioContext: stopped=%d closed=%d",
			hThrow.stoppedTracks(), hThrow.closedCtxs())
	}

	// 5. Finding 13: Suspended AudioContext whose resume() stays "suspended" must fail with ErrDeviceUnavailable
	// (NOT ErrPermissionDenied, since getUserMedia already succeeded) & stop tracks (never report Live):
	hSusp := installMockBrowserMedia(t, map[string]any{"ctxState": "suspended", "resumeStaysSuspended": true})
	if _, err := Open(context.Background(), input.Config{}); !errors.Is(err, input.ErrDeviceUnavailable) || errors.Is(err, input.ErrPermissionDenied) {
		t.Fatalf("expected ErrDeviceUnavailable (and not ErrPermissionDenied) when AudioContext stays suspended, got %v", err)
	}
	if hSusp.stoppedTracks() != 1 || hSusp.closedCtxs() != 1 {
		t.Fatalf("suspended AudioContext leaked MediaStream or AudioContext: stopped=%d closed=%d",
			hSusp.stoppedTracks(), hSusp.closedCtxs())
	}

	// 6. Finding 4: Late grant after context timeout MUST stop the granted tracks immediately!
	hLate := installMockBrowserMedia(t, map[string]any{"manualGUM": true})
	shortCtx, cancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
	_, lateErr := Open(shortCtx, input.Config{})
	cancel()
	if !errors.Is(lateErr, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded, got %v", lateErr)
	}
	// User clicks Allow AFTER Open timed out:
	hLate.resolveNextGUM()
	time.Sleep(15 * time.Millisecond)
	if hLate.stoppedTracks() != 1 {
		t.Fatalf("late grant after context timeout leaked live microphone! stopped=%d, want 1", hLate.stoppedTracks())
	}

	// 7. Live enumeration, ring wraparound (kills broken-ring-index mutation), Pause, Close-during-Resume (Finding 5), and Close teardown:
	h := installMockBrowserMedia(t, map[string]any{})
	devs, err := ListDevices(context.Background())
	if err != nil || len(devs) != 1 || devs[0].ID != "usb-mic-1" {
		t.Fatalf("ListDevices = (%+v, %v)", devs, err)
	}

	st, err := openWithCapOverride(context.Background(), input.Config{
		DeviceID:   "usb-mic-1",
		SampleRate: 48000,
		Channels:   1,
	}, 64) // small 64-frame ring forces multiple wraparounds!
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// Push & verify 400 sequential frames across 6+ wraparounds of the 64-frame ring:
	chunk := make([]float32, 37)
	out := make([]float32, 37)
	for base := 0; base < 400; base += 37 {
		for i := range chunk {
			chunk[i] = float32(((base+i)%199)-99) / 100.0
		}
		h.pushFrames(chunk)
		got, rerr := st.ReadFloat32(out)
		if rerr != nil || got != 37 {
			t.Fatalf("wraparound ReadFloat32 = (%d, %v), want (37, nil)", got, rerr)
		}
		for i := range out {
			want := float32(((base+i)%199)-99) / 100.0
			if math.Float32bits(out[i]) != math.Float32bits(want) {
				t.Fatalf("ring index corruption at frame %d: got %g, want %g", base+i, out[i], want)
			}
		}
	}

	// Pause must call track.stop() AND audioCtx.close():
	prevStops := h.stoppedTracks()
	prevCloses := h.closedCtxs()
	if err := st.Pause(); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if h.stoppedTracks() != prevStops+1 || h.closedCtxs() != prevCloses+1 || st.State() != input.StatePaused {
		t.Fatalf("Pause did not tear down hardware: stops=%d closes=%d state=%v",
			h.stoppedTracks(), h.closedCtxs(), st.State())
	}

	// Resume cleanly, then verify Close() calls track.stop() + audioCtx.close():
	if err := st.Resume(context.Background()); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	prevStops = h.stoppedTracks()
	prevCloses = h.closedCtxs()
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if h.stoppedTracks() != prevStops+1 || h.closedCtxs() != prevCloses+1 || st.State() != input.StateClosed {
		t.Fatalf("Close() did not tear down hardware! stops=%d->%d closes=%d->%d state=%v",
			prevStops, h.stoppedTracks(), prevCloses, h.closedCtxs(), st.State())
	}

	// 8. Finding 5: Close() called WHILE Resume() is awaiting getUserMedia must NOT revive the stream!
	hResumeRace := installMockBrowserMedia(t, map[string]any{})
	st2, err := Open(context.Background(), input.Config{SampleRate: 48000, Channels: 1})
	if err != nil {
		t.Fatal(err)
	}
	_ = st2.Pause()

	// Switch mock to manualGUM for the Resume() call:
	hPending := installMockBrowserMedia(t, map[string]any{"manualGUM": true})
	resumeDone := make(chan error, 1)
	go func() {
		resumeDone <- st2.Resume(context.Background())
	}()
	time.Sleep(10 * time.Millisecond)
	if err := st2.Close(); err != nil {
		t.Fatalf("Close during pending Resume: %v", err)
	}
	// Resolve getUserMedia AFTER Close() returned:
	hPending.resolveNextGUM()
	resErr := <-resumeDone
	if !errors.Is(resErr, input.ErrStreamClosed) {
		t.Fatalf("expected Resume raced with Close to return ErrStreamClosed, got %v", resErr)
	}
	if st2.State() != input.StateClosed || hPending.stoppedTracks() != 1 {
		t.Fatalf("Close during pending Resume leaked or revived stream! state=%v stopped=%d",
			st2.State(), hPending.stoppedTracks())
	}
	_ = hResumeRace

	// 9. Item 14a: Promise rejected with JS primitives ("denied", 403, false, nil) must NEVER panic!
	for _, prim := range []any{"denied-string", 403, false, nil} {
		installMockBrowserMedia(t, map[string]any{"gumRejectPrimitive": prim})
		if _, err := Open(context.Background(), input.Config{}); !errors.Is(err, input.ErrDeviceUnavailable) {
			t.Fatalf("primitive rejection (%v): expected ErrDeviceUnavailable, got %v", prim, err)
		}
	}

	// Additional sentinel mappings (NotReadableError -> ErrDeviceInUse, SecurityError -> ErrInsecureContext, NotSupportedError -> ErrUnsupported):
	installMockBrowserMedia(t, map[string]any{"gumError": "NotReadableError"})
	if _, err := Open(context.Background(), input.Config{}); !errors.Is(err, input.ErrDeviceInUse) {
		t.Fatalf("expected ErrDeviceInUse, got %v", err)
	}
	installMockBrowserMedia(t, map[string]any{"gumError": "SecurityError"})
	if _, err := Open(context.Background(), input.Config{}); !errors.Is(err, input.ErrInsecureContext) {
		t.Fatalf("expected ErrInsecureContext, got %v", err)
	}
	installMockBrowserMedia(t, map[string]any{"gumError": "NotSupportedError"})
	if _, err := Open(context.Background(), input.Config{}); !errors.Is(err, input.ErrUnsupported) {
		t.Fatalf("expected ErrUnsupported, got %v", err)
	}

	// 10. Stereo L != R fidelity, DroppedFrames accounting (ring overrun + worklet pool drop),
	// Pause-during-pending-Resume generation guard, and track mute/unmute/ended transitions:
	hStereo := installMockBrowserMedia(t, map[string]any{})
	stStereo, err := openWithCapOverride(context.Background(), input.Config{
		SampleRate: 48000,
		Channels:   2,
	}, 64)
	if err != nil {
		t.Fatalf("Open stereo: %v", err)
	}
	defer stStereo.Close()

	// Push 100 stereo frames into a 64-frame ring -> 64 captured, 36 dropped!
	inStereo := make([]float32, 100*2)
	for i := 0; i < 100; i++ {
		inStereo[i*2] = 0.25   // Left
		inStereo[i*2+1] = -0.8 // Right (distinct!)
	}
	hStereo.pushFrames(inStereo)
	lv := stStereo.Levels()
	if lv.CapturedFrames != 64 || lv.DroppedFrames != 36 {
		t.Fatalf("ring overflow Levels() = %+v, want CapturedFrames=64 DroppedFrames=36", lv)
	}
	if math.Abs(float64(lv.PeakL-0.25)) > 1e-5 || math.Abs(float64(lv.PeakR-0.8)) > 1e-5 {
		t.Fatalf("distinct stereo PeakL/PeakR mismatch: %+v", lv)
	}
	outStereo := make([]float32, 64*2)
	gotN, err := stStereo.ReadFloat32(outStereo)
	if err != nil || gotN != 64 || outStereo[0] != 0.25 || outStereo[1] != -0.8 {
		t.Fatalf("stereo ReadFloat32 = (%d, %v), samples=[%g, %g]", gotN, err, outStereo[0], outStereo[1])
	}

	// Worklet pool drop notification increments DroppedFrames:
	hStereo.pushDropNotice(512)
	if gotDrop := stStereo.Levels().DroppedFrames; gotDrop != 36+512 {
		t.Fatalf("DroppedFrames after worklet drop notice = %d, want %d", gotDrop, 36+512)
	}

	// Track mute -> StateInterrupted (clears meters), unmute -> StateLive, ended -> StateLost:
	hStereo.fireTrackEvent("onmute")
	if stStereo.State() != input.StateInterrupted || stStereo.Levels().PeakR != 0 {
		t.Fatalf("after onmute: state=%v peakR=%g", stStereo.State(), stStereo.Levels().PeakR)
	}
	hStereo.fireTrackEvent("onunmute")
	if stStereo.State() != input.StateLive {
		t.Fatalf("after onunmute: state=%v, want StateLive", stStereo.State())
	}
	hStereo.fireTrackEvent("onended")
	if stStereo.State() != input.StateLost {
		t.Fatalf("after onended: state=%v, want StateLost", stStereo.State())
	}

	// Pause() during a pending Resume() must keep StatePaused and stop late-granted tracks:
	_ = stStereo.Pause()
	hPauseRace := installMockBrowserMedia(t, map[string]any{"manualGUM": true})
	resPauseCh := make(chan error, 1)
	go func() {
		resPauseCh <- stStereo.Resume(context.Background())
	}()
	time.Sleep(10 * time.Millisecond)
	if err := stStereo.Pause(); err != nil {
		t.Fatalf("Pause during pending Resume: %v", err)
	}
	hPauseRace.resolveNextGUM()
	if rerr := <-resPauseCh; rerr != nil {
		t.Fatalf("expected nil from superseded Resume after Pause, got %v", rerr)
	}
	if stStereo.State() != input.StatePaused || hPauseRace.stoppedTracks() != 1 {
		t.Fatalf("Pause during pending Resume revived or leaked track! state=%v stopped=%d",
			stStereo.State(), hPauseRace.stoppedTracks())
	}
}

func TestInlineCaptureWorkletProcessorPoolStallAndDropAccounting(t *testing.T) {
	// Execute captureWorkletProcessorJS in JS to verify:
	// (a) a 125 ms receiver stall (6,144 frames = 12 batches of 512) loses 0 frames with the 96-buffer pool;
	// (b) exhausting a small 3-buffer pool reports exact dropped frames upon recycle.
	g := js.Global()
	res := g.Get("Function").New("src", `
		let Registered = null;
		const prevAWP = globalThis.AudioWorkletProcessor;
		const prevReg = globalThis.registerProcessor;
		try {
			globalThis.AudioWorkletProcessor = class {
				constructor() {
					this._out = [];
					this.port = {
						onmessage: null,
						postMessage: (msg) => { this._out.push(msg); },
					};
				}
			};
			globalThis.registerProcessor = (_name, cls) => { Registered = cls; };
			(0, eval)(src);

			// Part A: default pool (96 buffers = 49,152 frames) absorbs 125 ms stall (6,144 frames = 48 x 128) with 0 drops:
			const procA = new Registered({ processorOptions: { channels: 1 } });
			const q = new Float32Array(128);
			q.fill(0.5);
			for (let i = 0; i < 48; i++) {
				procA.process([[q]]);
			}
			const batchesStalled = procA._out.length;
			for (const ab of procA._out.splice(0)) {
				procA.port.onmessage({ data: ab });
			}
			const postRecycleMsgsA = procA._out.length;

			// Part B: small poolSize=3 stalled for 7 batches (28 x 128 = 3,584 frames) -> 3 posted, 4 * 512 = 2,048 dropped!
			const procB = new Registered({ processorOptions: { channels: 1, poolSize: 3 } });
			for (let i = 0; i < 28; i++) {
				procB.process([[q]]);
			}
			const postedBeforeRecycle = procB._out.length;
			const firstBuf = procB._out.shift();
			procB._out.length = 0;
			procB.port.onmessage({ data: firstBuf });
			const dropNotice = procB._out.length > 0 ? procB._out[0].dropped : -1;

			// Part C (Round-3 Finding #8): mid-batch 1-quantum (128-frame) exhaustion followed by recycle
			// MUST NOT splice stale samples from the recycled buffer AND MUST report exact 128 dropped frames!
			const procC = new Registered({ processorOptions: { channels: 2, poolSize: 1 } });
			const staleL = new Float32Array(128).fill(0.9);
			const staleR = new Float32Array(128).fill(-0.9);
			for (let i = 0; i < 4; i++) {
				procC.process([[staleL, staleR]]); // fills & posts the 1 stereo buffer (512 frames)
			}
			const usedAb = procC._out.shift();
			// Run 1 quantum (128 frames) while pool is empty:
			const droppedL = new Float32Array(128).fill(0.77);
			const droppedR = new Float32Array(128).fill(-0.77);
			procC.process([[droppedL, droppedR]]);
			// Reject undersized ArrayBuffer recycle, then recycle valid usedAb mid-batch:
			procC.port.onmessage({ data: new ArrayBuffer(16) });
			procC.port.onmessage({ data: usedAb });
			const midBatchDrop = procC._out.length > 0 ? procC._out.shift().dropped : -1;
			// Now feed 4 fresh quanta of 0.25/-0.25 -> resulting 512-frame stereo chunk must contain ZERO 0.9/-0.9 stale samples!
			const freshL = new Float32Array(128).fill(0.25);
			const freshR = new Float32Array(128).fill(-0.25);
			for (let i = 0; i < 4; i++) {
				procC.process([[freshL, freshR]]);
			}
			const freshBuf = new Float32Array(procC._out.shift());
			let staleCount = 0;
			let rightMismatch = 0;
			for (let i = 0; i < 512; i++) {
				if (Math.abs(freshBuf[i * 2] - 0.25) > 1e-5) staleCount++;
				if (Math.abs(freshBuf[i * 2 + 1] + 0.25) > 1e-5) rightMismatch++;
			}

			return { batchesStalled, postRecycleMsgsA, postedBeforeRecycle, dropNotice, midBatchDrop, staleCount, rightMismatch };
		} finally {
			globalThis.AudioWorkletProcessor = prevAWP;
			globalThis.registerProcessor = prevReg;
		}
	`).Invoke(captureWorkletProcessorJS)

	if got := res.Get("batchesStalled").Int(); got != 12 {
		t.Fatalf("Regression 3: 125ms stall delivered %d batches, want 12 (6,144 frames, 0 lost)", got)
	}
	if got := res.Get("postRecycleMsgsA").Int(); got != 0 {
		t.Fatalf("expected 0 drop notices when pool did not exhaust, got %d", got)
	}
	if got := res.Get("postedBeforeRecycle").Int(); got != 3 {
		t.Fatalf("poolSize=3 posted %d batches, want 3", got)
	}
	if got := res.Get("dropNotice").Int(); got != 2048 {
		t.Fatalf("Regression 3: poolSize=3 exhaustion reported %d dropped frames, want 2048", got)
	}
	if got := res.Get("midBatchDrop").Int(); got != 128 {
		t.Fatalf("Round-3 Finding 8: 1-quantum exhaustion reported %d dropped frames, want 128", got)
	}
	if sc, rm := res.Get("staleCount").Int(), res.Get("rightMismatch").Int(); sc != 0 || rm != 0 {
		t.Fatalf("Round-3 Finding 8: mid-batch recycle spliced stale samples (%d) or corrupted stereo R (%d)!", sc, rm)
	}

	// Verify clampFinite sanitizes NaN, Inf, and out-of-range amplitudes:
	if clampFinite(float32(math.NaN())) != 0 || clampFinite(float32(math.Inf(1))) != 0 || clampFinite(2.5) != 1.0 || clampFinite(-3.0) != -1.0 {
		t.Fatal("clampFinite failed to sanitize NaN/Inf/out-of-range samples")
	}
}
