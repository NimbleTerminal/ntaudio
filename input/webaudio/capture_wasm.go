// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

//go:build js && wasm

package webaudio

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"syscall/js"
	"time"

	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/input"
)

const captureWorkletProcessorJS = `
class NtAudioMicCaptureProcessor extends AudioWorkletProcessor {
  constructor(options) {
    super();
    const opts = (options && options.processorOptions) || {};
    this.channels = opts.channels === 2 ? 2 : 1;
    this.batchFrames = 512;
    const poolSize = opts.poolSize > 0 ? (opts.poolSize | 0) : 96;
    this.pool = [];
    for (let i = 0; i < poolSize; i++) {
      this.pool.push(new Float32Array(this.batchFrames * this.channels));
    }
    this.cur = this.pool.pop() || null;
    this.writeFrames = 0;
    this.pendingDropped = 0;
    this.port.onmessage = (ev) => {
      const d = ev.data;
      const ab = d instanceof ArrayBuffer ? d : (d && d.buf instanceof ArrayBuffer ? d.buf : null);
      if (ab && ab.byteLength >= this.batchFrames * this.channels * 4) {
        this.pool.push(new Float32Array(ab));
        if (!this.cur) this.cur = this.pool.pop() || null;
        if (this.pendingDropped > 0) {
          const dropped = this.pendingDropped;
          this.pendingDropped = 0;
          this.port.postMessage({ dropped });
        }
      }
    };
  }
  process(inputs) {
    const inp = inputs[0];
    if (!inp || inp.length === 0 || !inp[0]) return true;
    const ch0 = inp[0];
    const ch1 = inp.length > 1 && inp[1] ? inp[1] : ch0;
    const frames = ch0.length;
    const ch = this.channels;
    for (let i = 0; i < frames; i++) {
      if (!this.cur) {
        this.pendingDropped += frames - i;
        this.writeFrames = 0;
        break;
      }
      if (ch === 1) {
        this.cur[this.writeFrames] = inp.length > 1 ? 0.5 * (ch0[i] + ch1[i]) : ch0[i];
      } else {
        const base = this.writeFrames * 2;
        this.cur[base] = ch0[i];
        this.cur[base + 1] = ch1[i];
      }
      this.writeFrames++;
      if (this.writeFrames >= this.batchFrames) {
        const ab = this.cur.buffer;
        this.port.postMessage(ab, [ab]);
        this.cur = this.pool.length > 0 ? this.pool.pop() : null;
        this.writeFrames = 0;
      }
    }
    return true;
  }
}
registerProcessor("ntaudio-mic-capture-processor", NtAudioMicCaptureProcessor);
`

func checkMediaDevices() (js.Value, error) {
	g := js.Global()
	if sec := g.Get("isSecureContext"); sec.Type() == js.TypeBoolean && !sec.Bool() {
		return js.Undefined(), input.ErrInsecureContext
	}
	nav := g.Get("navigator")
	if nav.IsUndefined() || nav.IsNull() {
		return js.Undefined(), input.ErrUnsupported
	}
	md := nav.Get("mediaDevices")
	if md.IsUndefined() || md.IsNull() {
		if sec := g.Get("isSecureContext"); sec.Type() == js.TypeBoolean && !sec.Bool() {
			return js.Undefined(), input.ErrInsecureContext
		}
		return js.Undefined(), input.ErrUnsupported
	}
	return md, nil
}

func mapDOMError(jsErr js.Value) error {
	switch jsErr.Type() {
	case js.TypeUndefined, js.TypeNull:
		return input.ErrDeviceUnavailable
	case js.TypeString:
		msg := jsErr.String()
		if msg == "" {
			return input.ErrDeviceUnavailable
		}
		return fmt.Errorf("%w (%s)", input.ErrDeviceUnavailable, msg)
	case js.TypeNumber:
		return fmt.Errorf("%w (code %v)", input.ErrDeviceUnavailable, jsErr.Float())
	case js.TypeBoolean:
		return fmt.Errorf("%w (%t)", input.ErrDeviceUnavailable, jsErr.Bool())
	case js.TypeObject, js.TypeFunction:
		// Inspect DOMException / Error properties below.
	default:
		return input.ErrDeviceUnavailable
	}
	name := ""
	msg := ""
	if n := jsErr.Get("name"); n.Type() == js.TypeString {
		name = n.String()
	}
	if m := jsErr.Get("message"); m.Type() == js.TypeString {
		msg = m.String()
	}
	detail := name
	if msg != "" {
		if detail != "" {
			detail += ": " + msg
		} else {
			detail = msg
		}
	}
	switch name {
	case "NotAllowedError", "PermissionDeniedError":
		return fmt.Errorf("%w (%s)", input.ErrPermissionDenied, detail)
	case "SecurityError":
		return fmt.Errorf("%w (%s)", input.ErrInsecureContext, detail)
	case "NotFoundError", "DevicesNotFoundError":
		return fmt.Errorf("%w (%s)", input.ErrNoDevice, detail)
	case "NotReadableError", "TrackStartError":
		return fmt.Errorf("%w (%s)", input.ErrDeviceInUse, detail)
	case "OverconstrainedError", "ConstraintNotSatisfiedError":
		return fmt.Errorf("%w (%s)", input.ErrDeviceUnavailable, detail)
	case "NotSupportedError", "TypeError":
		if strings.Contains(strings.ToLower(msg), "secure") {
			return fmt.Errorf("%w (%s)", input.ErrInsecureContext, detail)
		}
		return fmt.Errorf("%w (%s)", input.ErrUnsupported, detail)
	default:
		return fmt.Errorf("%w (%s)", input.ErrDeviceUnavailable, detail)
	}
}

func safeJSCall(fn func()) {
	defer func() { _ = recover() }()
	fn()
}

func stopAllTracks(mediaStream js.Value) {
	if mediaStream.Type() != js.TypeObject && mediaStream.Type() != js.TypeFunction {
		return
	}
	var tracks js.Value
	safeJSCall(func() {
		if fn := mediaStream.Get("getTracks"); fn.Type() == js.TypeFunction {
			tracks = mediaStream.Call("getTracks")
		} else if fn := mediaStream.Get("getAudioTracks"); fn.Type() == js.TypeFunction {
			tracks = mediaStream.Call("getAudioTracks")
		}
	})
	if tracks.Type() != js.TypeObject {
		return
	}
	n := tracks.Length()
	for i := 0; i < n; i++ {
		idx := i
		safeJSCall(func() {
			tr := tracks.Index(idx)
			if stopFn := tr.Get("stop"); stopFn.Type() == js.TypeFunction {
				tr.Call("stop")
			}
		})
	}
}

func awaitPromise(ctx context.Context, p js.Value) (js.Value, error) {
	if (p.Type() != js.TypeObject && p.Type() != js.TypeFunction) || p.Get("then").Type() != js.TypeFunction {
		return p, nil
	}
	type res struct {
		val js.Value
		err error
	}
	ch := make(chan res, 1)
	var releaseOnce sync.Once
	var onFulfilled, onRejected js.Func
	releaseBoth := func() {
		releaseOnce.Do(func() {
			onFulfilled.Release()
			onRejected.Release()
		})
	}
	onFulfilled = js.FuncOf(func(_ js.Value, args []js.Value) any {
		defer releaseBoth()
		var v js.Value
		if len(args) > 0 {
			v = args[0]
		}
		select {
		case ch <- res{val: v}:
		default:
		}
		return nil
	})
	onRejected = js.FuncOf(func(_ js.Value, args []js.Value) any {
		defer releaseBoth()
		var e js.Value
		if len(args) > 0 {
			e = args[0]
		}
		select {
		case ch <- res{err: mapDOMError(e)}:
		default:
		}
		return nil
	})

	p.Call("then", onFulfilled, onRejected)

	if ctx == nil {
		r := <-ch
		return r.val, r.err
	}
	select {
	case <-ctx.Done():
		return js.Undefined(), ctx.Err()
	case r := <-ch:
		return r.val, r.err
	}
}

// awaitMediaStream awaits a getUserMedia Promise while guaranteeing that if ctx
// times out or cancels BEFORE the user clicks "Allow", any late-resolving
// MediaStream has all of its tracks stopped immediately upon settlement.
func awaitMediaStream(ctx context.Context, p js.Value) (js.Value, error) {
	if (p.Type() != js.TypeObject && p.Type() != js.TypeFunction) || p.Get("then").Type() != js.TypeFunction {
		return p, nil
	}
	type res struct {
		val js.Value
		err error
	}
	ch := make(chan res, 1)
	var abandoned atomic.Bool
	var releaseOnce sync.Once
	var onFulfilled, onRejected js.Func
	releaseBoth := func() {
		releaseOnce.Do(func() {
			onFulfilled.Release()
			onRejected.Release()
		})
	}
	onFulfilled = js.FuncOf(func(_ js.Value, args []js.Value) any {
		defer releaseBoth()
		var ms js.Value
		if len(args) > 0 {
			ms = args[0]
		}
		if abandoned.Load() {
			stopAllTracks(ms)
			return nil
		}
		select {
		case ch <- res{val: ms}:
		default:
			stopAllTracks(ms)
		}
		return nil
	})
	onRejected = js.FuncOf(func(_ js.Value, args []js.Value) any {
		defer releaseBoth()
		if abandoned.Load() {
			return nil
		}
		var e js.Value
		if len(args) > 0 {
			e = args[0]
		}
		select {
		case ch <- res{err: mapDOMError(e)}:
		default:
		}
		return nil
	})

	p.Call("then", onFulfilled, onRejected)

	if ctx == nil {
		r := <-ch
		return r.val, r.err
	}
	select {
	case <-ctx.Done():
		abandoned.Store(true)
		// Drain if onFulfilled already placed a stream into ch right as ctx cancelled:
		select {
		case r := <-ch:
			if r.err == nil {
				stopAllTracks(r.val)
			}
		default:
		}
		return js.Undefined(), ctx.Err()
	case r := <-ch:
		return r.val, r.err
	}
}

// ListDevices enumerates browser audioinput devices via enumerateDevices()
// without opening hardware or triggering a permission prompt.
func ListDevices(ctx context.Context) ([]input.DeviceInfo, error) {
	md, err := checkMediaDevices()
	if err != nil {
		return nil, err
	}
	if md.Get("enumerateDevices").Type() != js.TypeFunction {
		return nil, input.ErrUnsupported
	}
	list, err := awaitPromise(ctx, md.Call("enumerateDevices"))
	if err != nil {
		return nil, err
	}
	if list.Type() != js.TypeObject {
		return nil, nil
	}
	var out []input.DeviceInfo
	n := list.Length()
	idx := 0
	for i := 0; i < n; i++ {
		d := list.Index(i)
		if d.Get("kind").String() != "audioinput" {
			continue
		}
		id := d.Get("deviceId").String()
		label := d.Get("label").String()
		if label == "" {
			idx++
			label = fmt.Sprintf("Microphone %d", idx)
		}
		out = append(out, input.DeviceInfo{
			ID:          id,
			Name:        label,
			IsDefault:   id == "default" || len(out) == 0,
			MinChannels: 1,
			MaxChannels: 2,
		})
	}
	return out, nil
}

// RequestPermission prompts the user for microphone access via getUserMedia and
// immediately stops all returned tracks so the browser microphone indicator
// clears right after permission is granted.
func RequestPermission(ctx context.Context) error {
	md, err := checkMediaDevices()
	if err != nil {
		return err
	}
	if md.Get("getUserMedia").Type() != js.TypeFunction {
		return input.ErrUnsupported
	}
	constraints := js.Global().Get("Object").New()
	constraints.Set("audio", true)
	ms, err := awaitMediaStream(ctx, md.Call("getUserMedia", constraints))
	if err != nil {
		return err
	}
	stopAllTracks(ms)
	return nil
}

// Stream is a browser WebAudio microphone capture stream implementing input.Stream.
type Stream struct {
	mu         sync.Mutex
	opGen      uint64
	cfg        input.Config
	deviceName string
	state      atomic.Uint32

	// Preallocated power-of-two sample ring protected by ringMu (single JS
	// message callback producer + Go ReadFloat32 consumer, zero allocations):
	ringMu    sync.Mutex
	ringBuf   []float32
	capFrames uint64
	mask      uint64
	writePos  uint64
	readPos   uint64
	scratchB  []byte

	capturedFrames atomic.Uint64
	droppedFrames  atomic.Uint64
	peakLBits      atomic.Uint32
	peakRBits      atomic.Uint32
	rmsLBits       atomic.Uint32
	rmsRBits       atomic.Uint32

	// Active JS handles (cleaned up on Pause / Close):
	mediaStream js.Value
	audioCtx    js.Value
	sourceNode  js.Value
	workletNode js.Value
	blobURL     string
	jsFuncs     []js.Func
}

// Open requests browser microphone access with cfg's constraints and starts
// streaming captured float32 samples through an AudioWorkletProcessor.
func Open(ctx context.Context, cfg input.Config) (*Stream, error) {
	return openWithCapOverride(ctx, cfg, 0)
}

func openWithCapOverride(ctx context.Context, cfg input.Config, forceCapPow2 uint64) (*Stream, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	cfg = cfg.WithDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	capPow2 := forceCapPow2
	if capPow2 == 0 {
		wantCap := ntaudio.DurationToFrames(cfg.RingDuration*2, max(cfg.SampleRate, 48000))
		capPow2 = uint64(8192)
		for capPow2 < wantCap && capPow2 < (1<<20) {
			capPow2 <<= 1
		}
	}

	s := &Stream{
		opGen:     1,
		cfg:       cfg,
		ringBuf:   make([]float32, capPow2*uint64(cfg.Channels)),
		capFrames: capPow2,
		mask:      capPow2 - 1,
		scratchB:  make([]byte, 2048*4*cfg.Channels),
	}
	s.state.Store(uint32(input.StateStarting))

	if err := s.startSession(ctx, 1); err != nil {
		s.mu.Lock()
		s.state.Store(uint32(input.StateClosed))
		s.mu.Unlock()
		return nil, err
	}
	return s, nil
}

func cleanupTransientSession(ms, actx, srcNode, wnode js.Value, blobURL string, fns []js.Func) {
	if !srcNode.IsUndefined() && !srcNode.IsNull() {
		safeJSCall(func() {
			if srcNode.Get("disconnect").Type() == js.TypeFunction {
				srcNode.Call("disconnect")
			}
		})
	}
	if !wnode.IsUndefined() && !wnode.IsNull() {
		safeJSCall(func() {
			if port := wnode.Get("port"); !port.IsUndefined() && !port.IsNull() {
				port.Set("onmessage", js.Null())
			}
		})
		safeJSCall(func() {
			if wnode.Get("disconnect").Type() == js.TypeFunction {
				wnode.Call("disconnect")
			}
		})
	}
	if !ms.IsUndefined() && !ms.IsNull() {
		safeJSCall(func() {
			if ms.Get("getAudioTracks").Type() == js.TypeFunction {
				tracks := ms.Call("getAudioTracks")
				for i := 0; i < tracks.Length(); i++ {
					tr := tracks.Index(i)
					tr.Set("onmute", js.Null())
					tr.Set("onunmute", js.Null())
					tr.Set("onended", js.Null())
				}
			}
		})
		stopAllTracks(ms)
	}
	if !actx.IsUndefined() && !actx.IsNull() {
		safeJSCall(func() {
			if actx.Get("close").Type() == js.TypeFunction {
				_ = actx.Call("close")
			}
		})
	}
	if blobURL != "" {
		safeJSCall(func() {
			urlObj := js.Global().Get("URL")
			if !urlObj.IsUndefined() && urlObj.Get("revokeObjectURL").Type() == js.TypeFunction {
				urlObj.Call("revokeObjectURL", blobURL)
			}
		})
	}
	for _, fn := range fns {
		safeJSCall(fn.Release)
	}
}

func (s *Stream) startSession(ctx context.Context, expectedGen uint64) (retErr error) {
	md, err := checkMediaDevices()
	if err != nil {
		return err
	}
	if md.Get("getUserMedia").Type() != js.TypeFunction {
		return input.ErrUnsupported
	}

	g := js.Global()
	audioCtor := g.Get("AudioContext")
	if audioCtor.IsUndefined() || audioCtor.IsNull() {
		audioCtor = g.Get("webkitAudioContext")
	}
	if audioCtor.IsUndefined() || audioCtor.IsNull() {
		return input.ErrUnsupported
	}

	s.mu.Lock()
	cfgSnap := s.cfg
	s.mu.Unlock()

	audioConstraints := g.Get("Object").New()
	audioConstraints.Set("sampleRate", cfgSnap.SampleRate)
	audioConstraints.Set("channelCount", cfgSnap.Channels)
	audioConstraints.Set("echoCancellation", cfgSnap.EchoCancellation)
	audioConstraints.Set("noiseSuppression", cfgSnap.NoiseSuppression)
	audioConstraints.Set("autoGainControl", cfgSnap.AutoGainControl)
	if cfgSnap.DeviceID != "" {
		exactObj := g.Get("Object").New()
		exactObj.Set("exact", cfgSnap.DeviceID)
		audioConstraints.Set("deviceId", exactObj)
	}
	rootConstraints := g.Get("Object").New()
	rootConstraints.Set("audio", audioConstraints)

	var (
		ms        js.Value
		actx      js.Value
		srcNode   js.Value
		wnode     js.Value
		blobURL   string
		fns       []js.Func
		published bool
	)

	// Guarantee that ANY early return or synchronous JS exception after getUserMedia
	// resolves stops all MediaStreamTracks, closes AudioContext, and releases js.Funcs!
	defer func() {
		if r := recover(); r != nil {
			published = false
			cleanupTransientSession(ms, actx, srcNode, wnode, blobURL, fns)
			retErr = fmt.Errorf("%w: %v", input.ErrDeviceUnavailable, r)
			return
		}
		if !published {
			cleanupTransientSession(ms, actx, srcNode, wnode, blobURL, fns)
		}
	}()

	ms, err = awaitMediaStream(ctx, md.Call("getUserMedia", rootConstraints))
	if err != nil {
		return err
	}

	// Check whether Pause() / Close() / newer Resume() superseded us during the prompt:
	s.mu.Lock()
	if s.opGen != expectedGen {
		curSt := input.State(s.state.Load())
		s.mu.Unlock()
		if curSt == input.StateClosed {
			return input.ErrStreamClosed
		}
		return nil
	}
	s.mu.Unlock()

	// Do NOT force sampleRate on AudioContext construction: Firefox throws
	// NotSupportedError when connecting a MediaStream whose hardware rate differs
	// from a forced AudioContext rate; PipeToPCM resamples smoothly when needed.
	ctxOpts := g.Get("Object").New()
	ctxOpts.Set("latencyHint", "interactive")
	actx = audioCtor.New(ctxOpts)

	actualSR := cfgSnap.SampleRate
	if srVal := actx.Get("sampleRate"); srVal.Type() == js.TypeNumber && srVal.Int() > 0 {
		actualSR = srVal.Int()
	}

	blobCtor := g.Get("Blob")
	urlObj := g.Get("URL")
	moduleURL := "ntaudio-mic-capture-processor.js"
	if !blobCtor.IsUndefined() && !urlObj.IsUndefined() && urlObj.Get("createObjectURL").Type() == js.TypeFunction {
		parts := g.Get("Array").New()
		parts.Call("push", captureWorkletProcessorJS)
		bOpts := g.Get("Object").New()
		bOpts.Set("type", "application/javascript")
		blob := blobCtor.New(parts, bOpts)
		blobURL = urlObj.Call("createObjectURL", blob).String()
		moduleURL = blobURL
	}

	aw := actx.Get("audioWorklet")
	if aw.IsUndefined() || aw.IsNull() {
		return input.ErrUnsupported
	}
	if _, err := awaitPromise(ctx, aw.Call("addModule", moduleURL)); err != nil {
		if blobURL != "" && (ctx == nil || ctx.Err() == nil) {
			dataURL := "data:text/javascript;base64," + base64.StdEncoding.EncodeToString([]byte(captureWorkletProcessorJS))
			if _, fallbackErr := awaitPromise(ctx, aw.Call("addModule", dataURL)); fallbackErr != nil {
				return err
			}
		} else {
			return err
		}
	}

	if st := actx.Get("state"); st.Type() == js.TypeString && st.String() != "running" {
		baseCtx := ctx
		if baseCtx == nil {
			baseCtx = context.Background()
		}
		resCtx, cancel := context.WithTimeout(baseCtx, 2*time.Second)
		_, resErr := awaitPromise(resCtx, actx.Call("resume"))
		cancel()
		if resErr != nil {
			if ctx != nil && ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("%w: AudioContext resume failed (%v)", input.ErrDeviceUnavailable, resErr)
		}
		if afterSt := actx.Get("state"); afterSt.Type() == js.TypeString && afterSt.String() != "running" {
			return fmt.Errorf("%w: AudioContext remained %q (user gesture required)", input.ErrDeviceUnavailable, afterSt.String())
		}
	}

	nodeCtor := g.Get("AudioWorkletNode")
	procOpts := g.Get("Object").New()
	procOpts.Set("channels", cfgSnap.Channels)
	nodeOpts := g.Get("Object").New()
	nodeOpts.Set("numberOfInputs", 1)
	nodeOpts.Set("numberOfOutputs", 1)
	nodeOpts.Set("processorOptions", procOpts)
	wnode = nodeCtor.New(actx, "ntaudio-mic-capture-processor", nodeOpts)
	if dest := actx.Get("destination"); !dest.IsUndefined() && !dest.IsNull() && wnode.Get("connect").Type() == js.TypeFunction {
		wnode.Call("connect", dest)
	}

	port := wnode.Get("port")
	onPortMsg := js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) > 0 {
			data := args[0].Get("data")
			if !data.IsUndefined() && !data.IsNull() {
				s.ingestWorkletData(data, port)
			}
		}
		return nil
	})
	fns = append(fns, onPortMsg)
	port.Set("onmessage", onPortMsg)

	devName := "Browser Microphone"
	initialState := input.StateLive
	tracks := ms.Call("getAudioTracks")
	if tracks.Length() == 0 {
		return fmt.Errorf("%w: MediaStream contains no audio tracks", input.ErrNoDevice)
	}
	tr := tracks.Index(0)
	if rs := tr.Get("readyState"); rs.Type() == js.TypeString && rs.String() == "ended" {
		return fmt.Errorf("%w: microphone track ended before capture started", input.ErrDeviceUnavailable)
	}
	if lbl := tr.Get("label"); lbl.Type() == js.TypeString && lbl.String() != "" {
		devName = lbl.String()
	}
	onMute := js.FuncOf(func(_ js.Value, _ []js.Value) any {
		s.mu.Lock()
		if s.opGen == expectedGen && input.State(s.state.Load()) == input.StateLive {
			s.clearMeters()
			s.state.Store(uint32(input.StateInterrupted))
		}
		s.mu.Unlock()
		return nil
	})
	onUnmute := js.FuncOf(func(_ js.Value, _ []js.Value) any {
		s.mu.Lock()
		if s.opGen == expectedGen && input.State(s.state.Load()) == input.StateInterrupted {
			s.state.Store(uint32(input.StateLive))
		}
		s.mu.Unlock()
		return nil
	})
	onEnded := js.FuncOf(func(_ js.Value, _ []js.Value) any {
		s.mu.Lock()
		if s.opGen == expectedGen {
			cur := input.State(s.state.Load())
			if cur == input.StateLive || cur == input.StateInterrupted {
				s.state.Store(uint32(input.StateLost))
				s.teardownSessionLocked()
			}
		}
		s.mu.Unlock()
		return nil
	})
	fns = append(fns, onMute, onUnmute, onEnded)
	tr.Set("onmute", onMute)
	tr.Set("onunmute", onUnmute)
	tr.Set("onended", onEnded)
	if rs := tr.Get("readyState"); rs.Type() == js.TypeString && rs.String() == "ended" {
		return fmt.Errorf("%w: microphone track ended during setup", input.ErrDeviceUnavailable)
	}
	if mutedVal := tr.Get("muted"); mutedVal.Type() == js.TypeBoolean && mutedVal.Bool() {
		initialState = input.StateInterrupted
	}

	srcNode = actx.Call("createMediaStreamSource", ms)
	srcNode.Call("connect", wnode)

	// Final atomic generation check before publishing live handles:
	s.mu.Lock()
	curSt := input.State(s.state.Load())
	if s.opGen != expectedGen || curSt == input.StateClosed || curSt == input.StatePaused {
		s.mu.Unlock()
		if curSt == input.StateClosed {
			return input.ErrStreamClosed
		}
		return nil
	}
	s.cfg.SampleRate = actualSR
	s.deviceName = devName
	s.mediaStream = ms
	s.audioCtx = actx
	s.sourceNode = srcNode
	s.workletNode = wnode
	s.blobURL = blobURL
	s.jsFuncs = fns
	s.state.Store(uint32(initialState))
	published = true
	s.mu.Unlock()
	return nil
}

func (s *Stream) clearMeters() {
	s.peakLBits.Store(0)
	s.peakRBits.Store(0)
	s.rmsLBits.Store(0)
	s.rmsRBits.Store(0)
}

func (s *Stream) ingestWorkletData(data js.Value, recyclePort js.Value) {
	if data.Type() != js.TypeObject && data.Type() != js.TypeFunction {
		return
	}
	g := js.Global()
	var u8 js.Value
	recycleBuf := data
	isArrayBuffer := false
	abCtor := g.Get("ArrayBuffer")
	u8Ctor := g.Get("Uint8Array")
	if !abCtor.IsUndefined() && data.InstanceOf(abCtor) {
		u8 = u8Ctor.New(data)
		isArrayBuffer = true
	} else if !u8Ctor.IsUndefined() && data.InstanceOf(u8Ctor) {
		u8 = data
	} else {
		if d := data.Get("dropped"); d.Type() == js.TypeNumber && d.Int() > 0 {
			s.droppedFrames.Add(uint64(d.Int()))
		}
		bufVal := data.Get("buf")
		if bufVal.Type() != js.TypeObject {
			return
		}
		if !abCtor.IsUndefined() && bufVal.InstanceOf(abCtor) {
			u8 = u8Ctor.New(bufVal)
			recycleBuf = bufVal
			isArrayBuffer = true
		} else if !u8Ctor.IsUndefined() && bufVal.InstanceOf(u8Ctor) {
			u8 = bufVal
		} else {
			return
		}
	}

	byteLen := u8.Get("byteLength").Int()
	ch := s.cfg.Channels
	bytesPerFrame := 4 * ch
	if byteLen >= bytesPerFrame && input.State(s.state.Load()) == input.StateLive {
		frames := byteLen / bytesPerFrame
		s.ringMu.Lock()
		if len(s.scratchB) < frames*bytesPerFrame {
			s.scratchB = make([]byte, frames*bytesPerFrame)
		}
		raw := s.scratchB[:frames*bytesPerFrame]
		js.CopyBytesToGo(raw, u8)

		used := s.writePos - s.readPos
		avail := uint64(0)
		if s.capFrames > used {
			avail = s.capFrames - used
		}
		take := frames
		if uint64(take) > avail {
			drop := uint64(take) - avail
			s.droppedFrames.Add(drop)
			take = int(avail)
		}

		var pkL, pkR float32
		var sumL, sumR float64

		for i := 0; i < frames; i++ {
			if ch == 1 {
				v := clampFinite(math.Float32frombits(binary.LittleEndian.Uint32(raw[i*4 : i*4+4])))
				av := float32(math.Abs(float64(v)))
				if av > pkL {
					pkL = av
				}
				pkR = pkL
				sumL += float64(v * v)
				sumR = sumL
				if i < take {
					idx := (s.writePos + uint64(i)) & s.mask
					s.ringBuf[idx] = v
				}
			} else {
				off := i * 8
				lv := clampFinite(math.Float32frombits(binary.LittleEndian.Uint32(raw[off : off+4])))
				rv := clampFinite(math.Float32frombits(binary.LittleEndian.Uint32(raw[off+4 : off+8])))
				al := float32(math.Abs(float64(lv)))
				ar := float32(math.Abs(float64(rv)))
				if al > pkL {
					pkL = al
				}
				if ar > pkR {
					pkR = ar
				}
				sumL += float64(lv * lv)
				sumR += float64(rv * rv)
				if i < take {
					idx := ((s.writePos + uint64(i)) & s.mask) * 2
					s.ringBuf[idx] = lv
					s.ringBuf[idx+1] = rv
				}
			}
		}

		if take > 0 {
			s.writePos += uint64(take)
			s.capturedFrames.Add(uint64(take))
		}
		s.ringMu.Unlock()

		s.peakLBits.Store(math.Float32bits(pkL))
		s.peakRBits.Store(math.Float32bits(pkR))
		s.rmsLBits.Store(math.Float32bits(float32(math.Sqrt(sumL / float64(frames)))))
		s.rmsRBits.Store(math.Float32bits(float32(math.Sqrt(sumR / float64(frames)))))
	}

	// Return transferred ArrayBuffer to the worklet's pool so process() never allocates:
	if isArrayBuffer && (recyclePort.Type() == js.TypeObject || recyclePort.Type() == js.TypeFunction) {
		if recyclePort.Get("postMessage").Type() == js.TypeFunction {
			xfer := g.Get("Array").New()
			xfer.Call("push", recycleBuf)
			recyclePort.Call("postMessage", recycleBuf, xfer)
		}
	}
}

func clampFinite(v float32) float32 {
	if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
		return 0
	}
	if v > 1.0 {
		return 1.0
	}
	if v < -1.0 {
		return -1.0
	}
	return v
}

func (s *Stream) teardownSessionLocked() {
	cleanupTransientSession(s.mediaStream, s.audioCtx, s.sourceNode, s.workletNode, s.blobURL, s.jsFuncs)
	s.mediaStream = js.Undefined()
	s.audioCtx = js.Undefined()
	s.sourceNode = js.Undefined()
	s.workletNode = js.Undefined()
	s.blobURL = ""
	s.jsFuncs = nil

	s.ringMu.Lock()
	s.writePos = 0
	s.readPos = 0
	s.ringMu.Unlock()

	s.clearMeters()
}

func (s *Stream) Config() input.Config {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg
}

func (s *Stream) DeviceName() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.deviceName
}

func (s *Stream) SampleRate() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg.SampleRate
}

func (s *Stream) Channels() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg.Channels
}

func (s *Stream) State() input.State {
	return input.State(s.state.Load())
}

func (s *Stream) Levels() input.LevelSnapshot {
	return input.LevelSnapshot{
		PeakL:          math.Float32frombits(s.peakLBits.Load()),
		PeakR:          math.Float32frombits(s.peakRBits.Load()),
		RMSL:           math.Float32frombits(s.rmsLBits.Load()),
		RMSR:           math.Float32frombits(s.rmsRBits.Load()),
		CapturedFrames: s.capturedFrames.Load(),
		DroppedFrames:  s.droppedFrames.Load(),
	}
}

func (s *Stream) ReadFloat32(dst []float32) (int, error) {
	st := input.State(s.state.Load())
	if st == input.StateClosed {
		return 0, input.ErrStreamClosed
	}
	ch := s.cfg.Channels
	maxDst := len(dst) / ch
	if maxDst <= 0 || (st != input.StateLive && st != input.StateInterrupted) {
		return 0, nil
	}

	s.ringMu.Lock()
	defer s.ringMu.Unlock()

	avail := s.writePos - s.readPos
	take := int(min(avail, uint64(maxDst)))
	if take <= 0 {
		return 0, nil
	}
	r := s.readPos
	if ch == 1 {
		for i := 0; i < take; i++ {
			dst[i] = s.ringBuf[(r+uint64(i))&s.mask]
		}
	} else {
		for i := 0; i < take; i++ {
			base := ((r + uint64(i)) & s.mask) * 2
			dst[i*2] = s.ringBuf[base]
			dst[i*2+1] = s.ringBuf[base+1]
		}
	}
	s.readPos = r + uint64(take)
	return take, nil
}

// Pause stops all MediaStreamTracks and closes the AudioContext immediately so
// the browser tab's microphone indicator turns off.
func (s *Stream) Pause() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := input.State(s.state.Load())
	if st == input.StateClosed {
		return input.ErrStreamClosed
	}
	s.opGen++
	if st == input.StatePaused {
		return nil
	}
	s.state.Store(uint32(input.StatePaused))
	s.teardownSessionLocked()
	return nil
}

// Resume re-acquires the microphone via getUserMedia and restarts capture.
func (s *Stream) Resume(ctx context.Context) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	s.mu.Lock()
	st := input.State(s.state.Load())
	if st == input.StateClosed {
		s.mu.Unlock()
		return input.ErrStreamClosed
	}
	if st == input.StateLive {
		s.mu.Unlock()
		return nil
	}
	s.teardownSessionLocked()
	s.opGen++
	myGen := s.opGen
	s.state.Store(uint32(input.StateStarting))
	s.mu.Unlock()

	if err := s.startSession(ctx, myGen); err != nil {
		s.mu.Lock()
		if s.opGen == myGen && input.State(s.state.Load()) == input.StateStarting {
			s.state.Store(uint32(input.StatePaused))
		}
		s.mu.Unlock()
		return err
	}
	return nil
}

// Close permanently stops capture, stops MediaStreamTracks, and releases JS callbacks.
func (s *Stream) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.opGen++
	if input.State(s.state.Load()) == input.StateClosed {
		return nil
	}
	s.state.Store(uint32(input.StateClosed))
	s.teardownSessionLocked()
	return nil
}
