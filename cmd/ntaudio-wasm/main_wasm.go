// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

//go:build js && wasm

package main

import (
	"context"
	"encoding/binary"
	"math"
	"sync"
	"sync/atomic"
	"syscall/js"
	"time"

	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/engine"
	"nimbleterminal.dev/ntaudio/examples/piano-scene/scene"
	"nimbleterminal.dev/ntaudio/inst"
	"nimbleterminal.dev/ntaudio/inst/sf2"
	"nimbleterminal.dev/ntaudio/internal/ring"
	"nimbleterminal.dev/ntaudio/internal/testutil"
	"nimbleterminal.dev/ntaudio/midi"
	"nimbleterminal.dev/ntaudio/osc"
	"nimbleterminal.dev/ntaudio/osc/ws"
	"nimbleterminal.dev/ntaudio/output"
	"nimbleterminal.dev/ntaudio/output/webaudio"
	"nimbleterminal.dev/ntaudio/seq"
	"nimbleterminal.dev/ntaudio/source/pcm"
)

// workerRenderer combines an atomic Instrument slot, an atomic Sequencer
// pointer, a multi-producer live EventMerger (UI notes, Web MIDI, OSC router),
// and lock-free L/R meters with zero render-path allocations.
type workerRenderer struct {
	engOverride atomic.Pointer[engine.Engine]
	instSlot    *inst.AtomicSlot
	seqPtr      atomic.Pointer[seq.Sequencer]
	seqEvents   *ring.SPSC[ntaudio.Event]
	liveMerge   *ring.EventMerger
	uiRing      *ring.SPSC[ntaudio.Event]
	midiRing    *ring.SPSC[ntaudio.Event]
	gainBits    atomic.Uint32

	peakLBits atomic.Uint32
	peakRBits atomic.Uint32
	rmsLBits  atomic.Uint32
	rmsRBits  atomic.Uint32

	// Optional opt-in microphone capture monitor & metering (zero render-path allocs):
	micPCM           atomic.Pointer[pcm.Source]
	micMonGainBits   atomic.Uint32
	micPeakBits      atomic.Uint32
	micRMSBits       atomic.Uint32
	micDroppedFrames atomic.Uint64
	micEnabled       atomic.Bool
	micScratchL      []float32
	micScratchR      []float32

	// Render-owner tracker so swapping or detaching seqPtr releases held notes & pedals cleanly:
	lastSeq *seq.Sequencer
}

func newWorkerRenderer() *workerRenderer {
	lm := ring.NewEventMerger(ring.DefaultMergerHeapCap)
	w := &workerRenderer{
		instSlot:    inst.NewAtomicSlot(nil),
		seqEvents:   ring.New[ntaudio.Event](8192),
		liveMerge:   lm,
		uiRing:      lm.AddProducer(1024),
		midiRing:    lm.AddProducer(2048),
		micScratchL: make([]float32, 8192),
		micScratchR: make([]float32, 8192),
	}
	w.gainBits.Store(math.Float32bits(1.0))
	return w
}

func (w *workerRenderer) SampleRate() int { return ntaudio.SampleRate }

func (w *workerRenderer) ResetSession() {
	w.seqEvents.Reset()
	w.liveMerge.Reset()
	if eng := w.engOverride.Load(); eng != nil {
		eng.ResetSession()
	}
	if curInst := w.instSlot.Load(); curInst != nil {
		curInst.Reset()
	}
	sq := w.seqPtr.Load()
	w.lastSeq = sq
	if sq != nil {
		sq.ResetSession()
	}
}

func (w *workerRenderer) Render(start uint64, left, right []float32) {
	n := len(left)
	if len(right) < n {
		n = len(right)
	}
	if n == 0 {
		return
	}
	if eng := w.engOverride.Load(); eng != nil {
		eng.Render(start, left[:n], right[:n])
	} else {
		end := start + uint64(n)
		gridEnd := ((end + ntaudio.SynthBlockFrames - 1) / ntaudio.SynthBlockFrames) * ntaudio.SynthBlockFrames

		curInst := w.instSlot.Load()
		sq := w.seqPtr.Load()
		if sq != w.lastSeq {
			if w.lastSeq != nil {
				w.seqEvents.Reset()
				_ = w.seqEvents.TryPush(ntaudio.SystemResetEvent(start, 0))
				_ = w.seqEvents.TryPush(ntaudio.AllNotesOffEvent(start, 0, 0, true))
			}
			w.lastSeq = sq
		}
		if sq != nil {
			sq.AdvanceToRing(start, gridEnd, w.seqEvents)
		}
		inst.RenderBlockFromRingAndMerger(curInst, start, w.seqEvents, w.liveMerge, left[:n], right[:n])
	}

	if mic := w.micPCM.Load(); mic != nil && n <= len(w.micScratchL) {
		ml := w.micScratchL[:n]
		mr := w.micScratchR[:n]
		clear(ml)
		clear(mr)
		mic.Render(start, ml, mr)
		mg := math.Float32frombits(w.micMonGainBits.Load())
		if mg > 0 {
			for i := 0; i < n; i++ {
				left[i] += ml[i] * mg
				right[i] += mr[i] * mg
			}
		}
	}

	var pL, pR float32
	var sumL, sumR float64
	g := math.Float32frombits(w.gainBits.Load())
	for i := 0; i < n; i++ {
		lv := left[i] * g
		rv := right[i] * g
		left[i] = lv
		right[i] = rv
		al := float32(math.Abs(float64(lv)))
		ar := float32(math.Abs(float64(rv)))
		if al > pL {
			pL = al
		}
		if ar > pR {
			pR = ar
		}
		sumL += float64(lv) * float64(lv)
		sumR += float64(rv) * float64(rv)
	}
	w.peakLBits.Store(math.Float32bits(pL))
	w.peakRBits.Store(math.Float32bits(pR))
	w.rmsLBits.Store(math.Float32bits(float32(math.Sqrt(sumL / float64(n)))))
	w.rmsRBits.Store(math.Float32bits(float32(math.Sqrt(sumR / float64(n)))))
}

func (w *workerRenderer) RenderStream(_ ntaudio.StreamID, _ uint64, mono []float32) {
	clear(mono)
}

type dynamicTransportProxy struct {
	renderer *workerRenderer
}

func (d dynamicTransportProxy) Play() bool {
	if sq := d.renderer.seqPtr.Load(); sq != nil {
		return sq.Play()
	}
	return false
}
func (d dynamicTransportProxy) Stop() bool {
	if sq := d.renderer.seqPtr.Load(); sq != nil {
		return sq.Stop()
	}
	return false
}
func (d dynamicTransportProxy) Seek(pos time.Duration) bool {
	if sq := d.renderer.seqPtr.Load(); sq != nil {
		return sq.Seek(pos)
	}
	return false
}
func (d dynamicTransportProxy) SetRate(rate float64) bool {
	if sq := d.renderer.seqPtr.Load(); sq != nil {
		return sq.SetRate(rate)
	}
	return false
}
func (d dynamicTransportProxy) SetLoop(start, end time.Duration, enabled bool) bool {
	if sq := d.renderer.seqPtr.Load(); sq != nil {
		return sq.SetLoop(start, end, enabled)
	}
	return false
}

type wasmController struct {
	mu            sync.Mutex
	renderer      *workerRenderer
	pianoSess     *scene.Session
	baseRouter    *osc.Router
	oscWS         *ws.Client
	oscDialGen    uint64
	oscRx         atomic.Uint64
	out           *webaudio.Output
	song          *midi.File
	font          *sf2.SoundFont
	hidden        bool
	wasPlaying    bool
	jsChunkBuf    js.Value
	micSrc        *pcm.Source
	micSessionGen uint64
	micFrames     uint64
	micGen        uint64
	micDisc       bool
	micScratchB   []byte
	micScratchF   []float32
}

func clampWasmSeconds(sec float64) time.Duration {
	const maxSec = 365 * 24 * 3600.0
	if math.IsNaN(sec) || sec <= 0 {
		return 0
	}
	if math.IsInf(sec, 1) || sec > maxSec {
		sec = maxSec
	}
	return time.Duration(math.Round(sec * float64(time.Second)))
}

func newWasmController() *wasmController {
	r := newWorkerRenderer()
	c := &wasmController{
		renderer: r,
	}
	router := osc.NewRouter(osc.RouterConfig{
		Transport: dynamicTransportProxy{renderer: r},
	})
	router.RegisterInstrument("piano", 0)
	router.RegisterEmitter("piano", 0, nil, func(g float32) {
		if g < 0 {
			g = 0
		} else if g > 2 {
			g = 2
		}
		r.gainBits.Store(math.Float32bits(g))
	})
	r.liveMerge.AttachProducer(router.Events())
	c.baseRouter = router
	return c
}

func (c *wasmController) dispatchIncomingOSC(pkt osc.Packet, reply osc.ReplyFunc) {
	if pkt == nil {
		return
	}
	c.oscRx.Add(1)
	c.mu.Lock()
	sess := c.pianoSess
	engOv := c.renderer.engOverride.Load()
	base := c.baseRouter
	c.mu.Unlock()

	if sess != nil && engOv == sess.Engine() {
		_ = sess.Router().DispatchPacket(pkt, reply)
		return
	}
	if base != nil {
		_ = base.DispatchPacket(pkt, reply)
	}
}

func (c *wasmController) registerJS() js.Value {
	api := js.Global().Get("Object").New()

	api.Set("init", js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) < 1 {
			return map[string]any{"ok": false, "error": "missing init options"}
		}
		opts := args[0]
		c.mu.Lock()
		defer c.mu.Unlock()

		if c.out != nil {
			_ = c.out.Stop()
			c.out = nil
		}
		c.micSessionGen = 0
		c.renderer.micPCM.Store(nil)
		c.renderer.micEnabled.Store(false)
		c.renderer.micPeakBits.Store(0)
		c.renderer.micRMSBits.Store(0)
		c.renderer.micDroppedFrames.Store(0)
		c.renderer.micMonGainBits.Store(0)
		if c.micSrc != nil {
			_ = c.micSrc.Close()
			c.micSrc = nil
		}

		modeStr := opts.Get("mode").String()
		sr := opts.Get("sampleRate").Int()
		if sr <= 0 {
			sr = ntaudio.SampleRate
		}
		initState := webaudio.ContextState(opts.Get("initialState").String())
		if initState == "" {
			initState = webaudio.StateSuspended
		}
		outLatSec := 0.0
		if v := opts.Get("outputLatencySec"); v.Type() == js.TypeNumber {
			outLatSec = v.Float()
		}

		onPostChunk := opts.Get("postChunk")
		onReqState := opts.Get("onRequestState")

		bOpts := webaudio.BridgeOptions{
			Mode:           webaudio.TransportKind(modeStr),
			SampleRate:     sr,
			OutputLatency:  clampWasmSeconds(outLatSec),
			InitialState:   initState,
			CapacityFrames: opts.Get("capacityFrames").Int(),
			OnRequestState: func(want webaudio.ContextState) {
				if onReqState.Type() == js.TypeFunction {
					onReqState.Invoke(string(want))
				}
			},
		}
		if bOpts.Mode == webaudio.TransportSAB {
			bOpts.ControlUint32 = opts.Get("controlInt32")
			bOpts.SampleBytes = opts.Get("sampleBytes")
		} else {
			bOpts.PostChunk = func(interleavedBytes []byte, frames int) {
				if onPostChunk.Type() != js.TypeFunction {
					return
				}
				u8 := js.Global().Get("Uint8Array").New(len(interleavedBytes))
				js.CopyBytesToJS(u8, interleavedBytes)
				onPostChunk.Invoke(u8.Get("buffer"), frames)
			}
		}

		out := webaudio.New(bOpts)
		if err := out.Start(c.renderer, output.Config{SampleRate: sr}); err != nil {
			return map[string]any{"ok": false, "error": err.Error()}
		}
		c.out = out
		c.baseRouter.SetClock(out.Clock())
		if c.pianoSess != nil {
			c.pianoSess.BindClock(out.Clock())
		}
		return map[string]any{"ok": true, "mode": string(out.Mode()), "sampleRate": out.SampleRate()}
	}))

	api.Set("loadSoundFont", js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) < 1 {
			return map[string]any{"ok": false, "error": "missing sf2 Uint8Array"}
		}
		u8 := args[0]
		raw := make([]byte, u8.Get("byteLength").Int())
		js.CopyBytesToGo(raw, u8)

		poly := sf2.CompactMaxPolyphony
		if len(args) >= 2 && args[1].Type() == js.TypeNumber && args[1].Int() > 0 {
			poly = args[1].Int()
		}
		// Allow up to DefaultLimits so desktop browsers can also open larger pianos if desired.
		font, err := sf2.ParseSoundFont(raw, sf2.WithLimits(sf2.DefaultLimits()))
		if err != nil {
			return map[string]any{"ok": false, "error": err.Error()}
		}
		cfg := sf2.DefaultSynthConfig()
		cfg.MaxPolyphony = poly
		sy, err := sf2.NewSynth(font, cfg)
		if err != nil {
			return map[string]any{"ok": false, "error": err.Error()}
		}
		c.mu.Lock()
		c.font = font
		c.mu.Unlock()
		c.renderer.instSlot.Swap(sy)
		return map[string]any{
			"ok":          true,
			"name":        font.Name(),
			"presetCount": font.PresetCount(),
		}
	}))

	api.Set("loadMIDI", js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) < 1 {
			return map[string]any{"ok": false, "error": "missing midi Uint8Array"}
		}
		u8 := args[0]
		raw := make([]byte, u8.Get("byteLength").Int())
		js.CopyBytesToGo(raw, u8)
		trim := len(args) >= 2 && args[1].Truthy()
		return c.installMIDISong(raw, trim)
	}))

	api.Set("loadBuiltinDemo", js.FuncOf(func(_ js.Value, _ []js.Value) any {
		font, err := sf2.ParseSoundFont(testutil.MinimalPianoSF2())
		if err != nil {
			return map[string]any{"ok": false, "error": err.Error()}
		}
		cfg := sf2.DefaultSynthConfig()
		cfg.MaxPolyphony = sf2.CompactMaxPolyphony
		sy, err := sf2.NewSynth(font, cfg)
		if err != nil {
			return map[string]any{"ok": false, "error": err.Error()}
		}
		c.mu.Lock()
		c.font = font
		c.pianoSess = nil
		c.mu.Unlock()
		c.renderer.engOverride.Store(nil)
		c.renderer.instSlot.Swap(sy)
		return c.installMIDISong(testutil.MinimalFixtureSMF(), false)
	}))

	api.Set("play", js.FuncOf(func(_ js.Value, _ []js.Value) any {
		if sq := c.renderer.seqPtr.Load(); sq != nil {
			sq.Play()
		}
		return true
	}))

	api.Set("pause", js.FuncOf(func(_ js.Value, _ []js.Value) any {
		if sq := c.renderer.seqPtr.Load(); sq != nil {
			sq.Stop()
		}
		return true
	}))

	api.Set("stop", js.FuncOf(func(_ js.Value, _ []js.Value) any {
		if sq := c.renderer.seqPtr.Load(); sq != nil {
			sq.Stop()
			sq.Seek(0)
		}
		return true
	}))

	api.Set("seek", js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) >= 1 {
			pos := clampWasmSeconds(args[0].Float())
			if sq := c.renderer.seqPtr.Load(); sq != nil {
				sq.Seek(pos)
			}
		}
		return true
	}))

	api.Set("setLoop", js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) >= 3 {
			startDur := clampWasmSeconds(args[0].Float())
			endDur := clampWasmSeconds(args[1].Float())
			enabled := args[2].Truthy()
			if sq := c.renderer.seqPtr.Load(); sq != nil {
				return sq.SetLoop(startDur, endDur, enabled)
			}
		}
		return false
	}))

	api.Set("setRate", js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) >= 1 {
			if sq := c.renderer.seqPtr.Load(); sq != nil {
				sq.SetRate(args[0].Float())
			}
		}
		return true
	}))

	api.Set("noteOn", js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) >= 3 {
			ch := uint8(args[0].Int() & 0x0F)
			key := uint8(args[1].Int() & 0x7F)
			vel := uint8(args[2].Int() & 0x7F)
			c.pushLiveEvent(ntaudio.NoteOnEvent(0, 0, ch, key, vel), false)
		}
		return true
	}))

	api.Set("noteOff", js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) >= 2 {
			ch := uint8(args[0].Int() & 0x0F)
			key := uint8(args[1].Int() & 0x7F)
			c.pushLiveEvent(ntaudio.NoteOffEvent(0, 0, ch, key, 0), false)
		}
		return true
	}))

	api.Set("cc", js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) >= 3 {
			ch := uint8(args[0].Int() & 0x0F)
			num := uint8(args[1].Int() & 0x7F)
			val := uint8(args[2].Int() & 0x7F)
			c.pushLiveEvent(ntaudio.CCEvent(0, 0, ch, num, val), false)
		}
		return true
	}))

	api.Set("injectMidiBytes", js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) < 1 {
			return false
		}
		u8 := args[0]
		n := u8.Get("byteLength").Int()
		if n <= 0 || n > midi.DefaultMaxLiveSysExBytes+2 {
			return false
		}
		raw := make([]byte, n)
		js.CopyBytesToGo(raw, u8)
		ev, _, ok := midi.ParseLiveBytes(raw, 0, 0)
		if !ok {
			return false
		}
		return c.pushLiveEvent(ev, true)
	}))

	api.Set("connectOsc", js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) < 1 {
			return js.Global().Get("Promise").Call("reject", "missing wsUrl")
		}
		wsURL := args[0].String()
		handler := js.FuncOf(func(_ js.Value, pArgs []js.Value) any {
			resolve, reject := pArgs[0], pArgs[1]
			c.mu.Lock()
			c.oscDialGen++
			myGen := c.oscDialGen
			prevCli := c.oscWS
			c.oscWS = nil
			c.mu.Unlock()
			if prevCli != nil {
				_ = prevCli.Close()
			}
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				cli, err := ws.Dial(ctx, wsURL, nil, func(_ []byte, pkt osc.Packet, reply osc.ReplyFunc) {
					c.dispatchIncomingOSC(pkt, reply)
				})
				if err != nil {
					reject.Invoke(err.Error())
					return
				}
				c.mu.Lock()
				if c.oscDialGen != myGen {
					c.mu.Unlock()
					_ = cli.Close()
					reject.Invoke("osc connection superseded or closed")
					return
				}
				c.oscWS = cli
				c.mu.Unlock()
				resolve.Invoke(true)
			}()
			return nil
		})
		defer handler.Release()
		return js.Global().Get("Promise").New(handler)
	}))

	api.Set("disconnectOsc", js.FuncOf(func(_ js.Value, _ []js.Value) any {
		c.mu.Lock()
		c.oscDialGen++
		cli := c.oscWS
		c.oscWS = nil
		c.mu.Unlock()
		if cli != nil {
			_ = cli.Close()
		}
		return true
	}))

	api.Set("sendOscBytes", js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) < 1 {
			return false
		}
		u8 := args[0]
		raw := make([]byte, u8.Get("byteLength").Int())
		js.CopyBytesToGo(raw, u8)
		c.mu.Lock()
		cli := c.oscWS
		c.mu.Unlock()
		if cli == nil {
			return false
		}
		return cli.SendRaw(raw) == nil
	}))

	api.Set("injectOscBytes", js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) < 1 {
			return false
		}
		u8 := args[0]
		n := u8.Get("byteLength").Int()
		if n <= 0 || n > osc.DefaultMaxPacketBytes {
			return false
		}
		raw := make([]byte, n)
		js.CopyBytesToGo(raw, u8)
		pkt, err := osc.ParsePacket(raw)
		if err != nil {
			return false
		}
		c.dispatchIncomingOSC(pkt, nil)
		return true
	}))

	api.Set("setContextState", js.FuncOf(func(_ js.Value, args []js.Value) any {
		c.mu.Lock()
		out := c.out
		c.mu.Unlock()
		if out != nil && len(args) >= 1 {
			st := webaudio.ContextState(args[0].String())
			var lat time.Duration
			if len(args) >= 2 && args[1].Type() == js.TypeNumber {
				lat = clampWasmSeconds(args[1].Float())
			}
			out.NotifyContextState(st, lat)
		}
		return true
	}))

	api.Set("notifyVisibility", js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) < 1 {
			return false
		}
		hidden := args[0].Truthy()
		c.mu.Lock()
		out := c.out
		sq := c.renderer.seqPtr.Load()
		if hidden {
			if !c.hidden {
				c.hidden = true
				c.renderer.micPeakBits.Store(0)
				c.renderer.micRMSBits.Store(0)
				c.micDisc = true
				c.micFrames = 0
				if sq != nil && out != nil {
					tr := sq.Transport().Snapshot()
					c.wasPlaying = tr.Playing
					if tr.Playing {
						pos := tr.PositionAtFrame(out.Clock().AudibleFrame())
						sq.Stop()
						sq.Seek(pos)
						out.FlushCommands()
					}
				}
			}
			if out != nil {
				out.Suspend()
			}
		} else {
			c.hidden = false
			resumePlay := c.wasPlaying
			c.wasPlaying = false
			if out != nil {
				out.Resume()
			}
			if resumePlay && sq != nil {
				sq.Play()
				if out != nil {
					out.FlushCommands()
				}
			}
		}
		c.mu.Unlock()
		return true
	}))

	api.Set("reportWorkletClock", js.FuncOf(func(_ js.Value, args []js.Value) any {
		c.mu.Lock()
		out := c.out
		c.mu.Unlock()
		if out != nil && len(args) >= 2 {
			played := uint64(args[0].Float())
			underruns := uint64(args[1].Float())
			out.ReportWorkletClock(played, underruns)
		}
		return true
	}))

	api.Set("status", js.FuncOf(func(_ js.Value, _ []js.Value) any {
		c.mu.Lock()
		out := c.out
		song := c.song
		c.mu.Unlock()

		var clkSnap ntaudio.ClockSnapshot
		state := string(webaudio.StateSuspended)
		mode := ""
		if out != nil {
			clkSnap = out.Clock().Snapshot()
			state = string(out.State())
			mode = string(out.Mode())
		}

		playing := false
		loopEnabled := false
		rate := 1.0
		posSec := 0.0
		durSec := 0.0
		if song != nil {
			durSec = song.Duration().Seconds()
		}
		if sq := c.renderer.seqPtr.Load(); sq != nil {
			tr := sq.Transport().Snapshot()
			playing = tr.Playing
			loopEnabled = tr.LoopEnabled
			rate = tr.Rate
			posSec = tr.PositionAtFrame(clkSnap.AudibleFrame).Seconds()
		}

		pL := math.Float32frombits(c.renderer.peakLBits.Load())
		pR := math.Float32frombits(c.renderer.peakRBits.Load())
		rL := math.Float32frombits(c.renderer.rmsLBits.Load())
		rR := math.Float32frombits(c.renderer.rmsRBits.Load())

		return map[string]any{
			"state":            state,
			"mode":             mode,
			"playing":          playing,
			"loopEnabled":      loopEnabled,
			"rate":             rate,
			"positionSec":      posSec,
			"durationSec":      durSec,
			"audibleSec":       clkSnap.AudibleTime().Seconds(),
			"playedFrames":     float64(clkSnap.PlayedFrames),
			"renderAheadMs":    ntaudio.FramesToDuration(clkSnap.RenderAheadFrames, max(1, clkSnap.SampleRate)).Seconds() * 1000.0,
			"latencyMs":        clkSnap.LatencyDuration().Seconds() * 1000.0,
			"underruns":        float64(clkSnap.Underruns),
			"oscPackets":       float64(c.oscRx.Load()),
			"peakL":            float64(pL),
			"peakR":            float64(pR),
			"rmsL":             float64(rL),
			"rmsR":             float64(rR),
			"micEnabled":       c.renderer.micEnabled.Load(),
			"micPeak":          float64(math.Float32frombits(c.renderer.micPeakBits.Load())),
			"micRMS":           float64(math.Float32frombits(c.renderer.micRMSBits.Load())),
			"micDroppedFrames": float64(c.renderer.micDroppedFrames.Load()),
		}
	}))

	api.Set("configureMic", js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) < 1 {
			return map[string]any{"ok": false, "error": "missing enabled argument"}
		}
		enabled := args[0].Truthy()
		var reqGen uint64
		if len(args) >= 5 && args[4].Type() == js.TypeNumber && args[4].Float() > 0 {
			reqGen = uint64(args[4].Float())
		}
		c.mu.Lock()
		defer c.mu.Unlock()

		if !enabled {
			if reqGen > 0 {
				if c.micSessionGen > 0 && reqGen < c.micSessionGen {
					// Ignore stale configureMic(false) from an already-superseded MicrophoneSession.
					return map[string]any{"ok": true, "ignored": true}
				}
				c.micSessionGen = reqGen
			}
			c.renderer.micPCM.Store(nil)
			c.renderer.micEnabled.Store(false)
			c.renderer.micMonGainBits.Store(0)
			c.renderer.micPeakBits.Store(0)
			c.renderer.micRMSBits.Store(0)
			if c.micSrc != nil {
				_ = c.micSrc.Close()
				c.micSrc = nil
			}
			return map[string]any{"ok": true}
		}

		if reqGen > 0 {
			if reqGen < c.micSessionGen {
				return map[string]any{"ok": false, "error": "microphone session superseded"}
			}
		}

		sr := ntaudio.SampleRate
		if len(args) >= 2 && args[1].Type() == js.TypeNumber && args[1].Int() > 0 {
			sr = args[1].Int()
		}
		ch := 1
		if len(args) >= 3 && args[2].Type() == js.TypeNumber && args[2].Int() == 2 {
			ch = 2
		}
		monGain := float32(0)
		if len(args) >= 4 && args[3].Type() == js.TypeNumber {
			g := float32(args[3].Float())
			if !math.IsNaN(float64(g)) {
				monGain = min(max(g, 0), 1)
			}
		}

		// workerRenderer.Render always evaluates at ntaudio.SampleRate (48 kHz) while
		// output/webaudio resamples 48 kHz -> device rate at the ring boundary; always
		// target EngineRate = ntaudio.SampleRate so 44.1/96 kHz mics are never pitch-shifted.
		src, err := pcm.New(pcm.Config{
			SampleRate:     sr,
			Channels:       ch,
			EngineRate:     ntaudio.SampleRate,
			JitterBuffer:   20 * time.Millisecond,
			BufferCapacity: 500 * time.Millisecond,
		})
		if err != nil {
			return map[string]any{"ok": false, "error": err.Error()}
		}

		prev := c.micSrc
		if reqGen > 0 {
			c.micSessionGen = reqGen
		}
		c.micSrc = src
		c.micFrames = 0
		c.micGen++
		c.micDisc = true
		c.renderer.micMonGainBits.Store(math.Float32bits(monGain))
		c.renderer.micDroppedFrames.Store(0)
		c.renderer.micPCM.Store(src)
		c.renderer.micEnabled.Store(true)
		if prev != nil {
			_ = prev.Close()
		}
		return map[string]any{"ok": true, "sampleRate": sr, "channels": ch}
	}))

	api.Set("setMicMonitorGain", js.FuncOf(func(_ js.Value, args []js.Value) any {
		var reqGen uint64
		if len(args) >= 2 && args[1].Type() == js.TypeNumber && args[1].Float() > 0 {
			reqGen = uint64(args[1].Float())
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		if reqGen > 0 && (c.micSessionGen != reqGen || !c.renderer.micEnabled.Load()) {
			return false
		}
		if len(args) >= 1 && args[0].Type() == js.TypeNumber {
			g := float32(args[0].Float())
			if math.IsNaN(float64(g)) || g < 0 {
				g = 0
			} else if g > 1 {
				g = 1
			}
			c.renderer.micMonGainBits.Store(math.Float32bits(g))
		}
		return true
	}))

	api.Set("reportMicDroppedFrames", js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) >= 1 && args[0].Type() == js.TypeNumber {
			n := args[0].Int()
			if n > 0 {
				c.renderer.micDroppedFrames.Add(uint64(n))
			}
		}
		return true
	}))

	api.Set("injectMicBytes", js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) < 1 {
			return false
		}
		u8 := args[0]
		ch := 1
		if len(args) >= 2 && args[1].Type() == js.TypeNumber && args[1].Int() == 2 {
			ch = 2
		}
		byteLen := u8.Get("byteLength").Int()
		bytesPerFrame := 4 * ch
		if byteLen < bytesPerFrame || byteLen > 16384*bytesPerFrame {
			return false
		}
		frames := byteLen / bytesPerFrame

		c.mu.Lock()
		defer c.mu.Unlock()
		if !c.renderer.micEnabled.Load() || c.micSrc == nil || c.micSrc.Channels() != ch {
			return false
		}
		if cap(c.micScratchB) < byteLen {
			c.micScratchB = make([]byte, byteLen)
		}
		raw := c.micScratchB[:byteLen]
		js.CopyBytesToGo(raw, u8)

		samples := frames * ch
		if cap(c.micScratchF) < samples {
			c.micScratchF = make([]float32, samples)
		}
		floats := c.micScratchF[:samples]
		var peak float32
		var sumSq float64
		for i := 0; i < samples; i++ {
			v := math.Float32frombits(binary.LittleEndian.Uint32(raw[i*4 : i*4+4]))
			if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
				v = 0
			} else if v > 1 {
				v = 1
			} else if v < -1 {
				v = -1
			}
			floats[i] = v
			av := float32(math.Abs(float64(v)))
			if av > peak {
				peak = av
			}
			sumSq += float64(v * v)
		}
		c.renderer.micPeakBits.Store(math.Float32bits(peak))
		c.renderer.micRMSBits.Store(math.Float32bits(float32(math.Sqrt(sumSq / float64(samples)))))

		sr := max(1, c.micSrc.SampleRate())
		pts := ntaudio.FramesToDuration(c.micFrames, sr)
		accepted, err := c.micSrc.WriteFloat32(floats, pcm.ChunkMeta{
			Generation:    c.micGen,
			PTS:           pts,
			Discontinuity: c.micDisc,
		})
		if err == nil && accepted {
			c.micFrames += uint64(frames)
			c.micDisc = false
		} else {
			c.micFrames = 0
			c.micDisc = true
			c.renderer.micDroppedFrames.Add(uint64(frames))
		}
		return true
	}))

	api.Set("enablePianoScene", js.FuncOf(func(_ js.Value, _ []js.Value) any {
		c.mu.Lock()
		defer c.mu.Unlock()
		font := c.font
		if font == nil {
			f, err := sf2.ParseSoundFont(testutil.MinimalPianoSF2())
			if err != nil {
				return map[string]any{"ok": false, "error": err.Error()}
			}
			font = f
			c.font = f
		}
		song := c.song
		if song == nil {
			s, err := midi.Parse(testutil.MinimalFixtureSMF())
			if err == nil {
				song = s
				c.song = s
			}
		}
		sess, err := scene.NewSession(scene.Config{
			Song:         song,
			Font:         font,
			MaxPolyphony: sf2.CompactMaxPolyphony,
		})
		if err != nil {
			return map[string]any{"ok": false, "error": err.Error()}
		}
		if c.out != nil {
			sess.BindClock(c.out.Clock())
		}
		if prev := c.renderer.seqPtr.Load(); prev != nil {
			prev.Stop()
		}
		c.pianoSess = sess
		c.renderer.seqPtr.Store(sess.Sequencer())
		c.renderer.engOverride.Store(sess.Engine())

		keysArr := js.Global().Get("Array").New()
		for _, kg := range sess.Keys() {
			ko := js.Global().Get("Object").New()
			ko.Set("midi", int(kg.MIDIKey))
			ko.Set("black", kg.IsBlack)
			ko.Set("x", float64(kg.LocalX))
			ko.Set("w", float64(kg.Width))
			ko.Set("l", float64(kg.Length))
			ko.Set("h", float64(kg.Height))
			keysArr.Call("push", ko)
		}
		return map[string]any{"ok": true, "keys": keysArr}
	}))

	api.Set("stepPianoScene", js.FuncOf(func(_ js.Value, args []js.Value) any {
		c.mu.Lock()
		sess := c.pianoSess
		out := c.out
		c.mu.Unlock()
		if sess == nil {
			return map[string]any{"ok": false, "error": "piano scene not enabled"}
		}
		if len(args) >= 3 {
			sess.OrbitListener(args[0].Float(), args[1].Float(), args[2].Float())
		}
		var clk ntaudio.Clock
		if out != nil {
			clk = out.Clock()
		}
		snap := sess.StepFrame(clk)
		angles := js.Global().Get("Float32Array").New(88)
		for i := 0; i < 88; i++ {
			angles.SetIndex(i, float64(snap.KeyAnglesRad[i]))
		}
		return map[string]any{
			"ok":             true,
			"playing":        snap.Playing,
			"positionSec":    snap.PositionSec,
			"durationSec":    snap.DurationSec,
			"audibleSec":     snap.AudibleSec,
			"activeKeyCount": snap.ActiveKeyCount,
			"keyAngles":      angles,
			"pedalSoft":      float64(snap.PedalSoft),
			"pedalSostenuto": float64(snap.PedalSostenuto),
			"pedalSustain":   float64(snap.PedalSustain),
			"emitterGain":    float64(snap.EmitterGain),
			"peakL":          float64(snap.PeakL),
			"peakR":          float64(snap.PeakR),
			"eventsSynced":   float64(snap.EventsSynced),
			"maxSyncErrorMs": snap.MaxSyncErrorMs,
		}
	}))

	api.Set("stopEngine", js.FuncOf(func(_ js.Value, _ []js.Value) any {
		c.mu.Lock()
		c.oscDialGen++
		out := c.out
		c.out = nil
		oscCli := c.oscWS
		c.oscWS = nil
		c.pianoSess = nil
		c.renderer.engOverride.Store(nil)
		c.renderer.micPCM.Store(nil)
		c.renderer.micEnabled.Store(false)
		c.renderer.micPeakBits.Store(0)
		c.renderer.micRMSBits.Store(0)
		c.renderer.micDroppedFrames.Store(0)
		c.renderer.micMonGainBits.Store(0)
		c.micSessionGen = 0
		micSrc := c.micSrc
		c.micSrc = nil
		c.mu.Unlock()
		if micSrc != nil {
			_ = micSrc.Close()
		}
		if oscCli != nil {
			_ = oscCli.Close()
		}
		if out != nil {
			_ = out.Stop()
		}
		return true
	}))

	return api
}

func (c *wasmController) pushLiveEvent(ev ntaudio.Event, fromMIDI bool) bool {
	c.mu.Lock()
	sess := c.pianoSess
	engOv := c.renderer.engOverride.Load()
	c.mu.Unlock()

	if ev.Kind == ntaudio.EventInvalid {
		return false
	}
	ev.Frame = c.liveTargetFrame()
	if sess != nil && engOv == sess.Engine() {
		ev.Target = scene.PianoInstTarget
		ok := sess.Coordinator().Events().TryPush(ev)
		sess.Coordinator().EnqueueLiveVisualEvent(ev, nil)
		return ok
	}
	if fromMIDI {
		return c.renderer.midiRing.TryPush(ev)
	}
	return c.renderer.uiRing.TryPush(ev)
}

func (c *wasmController) installMIDISong(raw []byte, trim bool) map[string]any {
	song, err := midi.Parse(raw)
	if err != nil {
		return map[string]any{"ok": false, "error": err.Error()}
	}
	if trim {
		song = song.WithoutLeadingSilence()
	}

	c.mu.Lock()
	if prev := c.renderer.seqPtr.Load(); prev != nil {
		prev.Stop()
	}
	sq := seq.New(song, seq.Config{SampleRate: ntaudio.SampleRate})
	c.song = song
	c.pianoSess = nil
	c.renderer.engOverride.Store(nil)
	c.renderer.seqPtr.Store(sq)
	c.mu.Unlock()

	evs := song.Events()
	noteList := js.Global().Get("Array").New()
	noteCount := 0
	for _, te := range evs {
		if te.Event.Kind == ntaudio.EventNoteOn || te.Event.Kind == ntaudio.EventNoteOff {
			if te.Event.Kind == ntaudio.EventNoteOn {
				noteCount++
			}
			if noteList.Length() < 16384 {
				obj := js.Global().Get("Object").New()
				obj.Set("t", te.Time.Seconds())
				obj.Set("on", te.Event.Kind == ntaudio.EventNoteOn)
				obj.Set("ch", int(te.Event.Chan))
				obj.Set("key", int(te.Event.A))
				obj.Set("vel", int(te.Event.B))
				noteList.Call("push", obj)
			}
		}
	}

	return map[string]any{
		"ok":          true,
		"durationSec": song.Duration().Seconds(),
		"eventCount":  len(evs),
		"noteCount":   noteCount,
		"events":      noteList,
	}
}

func (c *wasmController) liveTargetFrame() uint64 {
	c.mu.Lock()
	out := c.out
	c.mu.Unlock()
	if out == nil {
		return 0
	}
	snap := out.Clock().Snapshot()
	return snap.NowFrames + snap.RenderAheadFrames
}

func main() {
	ctrl := newWasmController()
	api := ctrl.registerJS()
	js.Global().Set("__ntaudioWasm", api)
	if cb := js.Global().Get("__ntaudioOnWasmReady"); cb.Type() == js.TypeFunction {
		cb.Invoke(api)
	}
	select {}
}
