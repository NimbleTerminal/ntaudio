// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

//go:build js && wasm

package webaudio

import (
	"encoding/binary"
	"math"
	"sync"
	"sync/atomic"
	"syscall/js"
	"time"

	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/output"
	"nimbleterminal.dev/ntaudio/output/internal/pump"
)

// SABControlIndices inside the 4-element Uint32Array SharedArrayBuffer header:
const (
	sabIdxWrite     = 0 // uint32 frame cursor written by Go Worker
	sabIdxRead      = 1 // uint32 frame cursor written by AudioWorkletProcessor
	sabIdxUnderruns = 2 // uint32 underrun count written by AudioWorkletProcessor
	sabIdxCapacity  = 3 // uint32 capacity in stereo frames (power of two)
)

// BridgeOptions connects webaudio.Output inside a Web Worker to the JS AudioWorklet.
type BridgeOptions struct {
	Mode           TransportKind
	SampleRate     int
	OutputLatency  time.Duration
	InitialState   ContextState
	ControlUint32  js.Value                                  // Int32Array/Uint32Array over control SAB (TransportSAB)
	SampleBytes    js.Value                                  // Uint8Array view over float32 stereo sample SAB (TransportSAB)
	CapacityFrames int                                       // ring capacity in frames
	PostChunk      func(interleavedBytes []byte, frames int) // sends stereo f32 chunk over MessagePort (TransportMessagePort)
	OnRequestState func(want ContextState)                   // notifies main thread AudioContext.resume()/suspend()
	AtomicsObj     js.Value                                  // defaults to js.Global().Get("Atomics")
}

// sabRingSink writes stereo float32 frames into a SharedArrayBuffer backed by JS
// Uint8Array + Atomics over Int32Array/Uint32Array.
type sabRingSink struct {
	atomics  js.Value
	ctrl     js.Value
	bytesDst js.Value
	capF     uint64
	mask     uint64
	scratch  []byte

	mu             sync.Mutex
	lastRead32     uint32
	unwrappedRead  uint64
	lastUnder32    uint32
	unwrappedUnder uint64
}

func newSABRingSink(atomics, ctrl, sampleBytes js.Value, capFrames int) *sabRingSink {
	capU := uint64(capFrames)
	s := &sabRingSink{
		atomics:  atomics,
		ctrl:     ctrl,
		bytesDst: sampleBytes,
		capF:     capU,
		mask:     capU - 1,
		scratch:  make([]byte, 4096*8),
	}
	if !atomics.IsUndefined() && !atomics.IsNull() {
		atomics.Call("store", ctrl, sabIdxWrite, 0)
		atomics.Call("store", ctrl, sabIdxRead, 0)
		atomics.Call("store", ctrl, sabIdxUnderruns, 0)
		atomics.Call("store", ctrl, sabIdxCapacity, capFrames)
	} else {
		ctrl.SetIndex(sabIdxWrite, 0)
		ctrl.SetIndex(sabIdxRead, 0)
		ctrl.SetIndex(sabIdxUnderruns, 0)
		ctrl.SetIndex(sabIdxCapacity, capFrames)
	}
	return s
}

func (s *sabRingSink) Cap() uint64 { return s.capF }

func (s *sabRingSink) loadU32(idx int) uint32 {
	if !s.atomics.IsUndefined() && !s.atomics.IsNull() {
		return uint32(s.atomics.Call("load", s.ctrl, idx).Int())
	}
	return uint32(s.ctrl.Index(idx).Int())
}

func (s *sabRingSink) storeU32(idx int, val uint32) {
	if !s.atomics.IsUndefined() && !s.atomics.IsNull() {
		s.atomics.Call("store", s.ctrl, idx, int32(val))
		return
	}
	s.ctrl.SetIndex(idx, val)
}

func (s *sabRingSink) ReadPos() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := s.loadU32(sabIdxRead)
	delta := cur - s.lastRead32
	s.lastRead32 = cur
	s.unwrappedRead += uint64(delta)
	return s.unwrappedRead
}

func (s *sabRingSink) Underruns() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := s.loadU32(sabIdxUnderruns)
	delta := cur - s.lastUnder32
	s.lastUnder32 = cur
	s.unwrappedUnder += uint64(delta)
	return s.unwrappedUnder
}

func (s *sabRingSink) WriteStereo(writePos uint64, left, right []float32) uint64 {
	n := len(left)
	if len(right) < n {
		n = len(right)
	}
	if n == 0 {
		return writePos
	}
	needBytes := n * 8
	if len(s.scratch) < needBytes {
		s.scratch = make([]byte, needBytes)
	}
	for i := 0; i < n; i++ {
		off := i * 8
		binary.LittleEndian.PutUint32(s.scratch[off:off+4], math.Float32bits(left[i]))
		binary.LittleEndian.PutUint32(s.scratch[off+4:off+8], math.Float32bits(right[i]))
	}

	idx := int(writePos & s.mask)
	first := int(s.capF) - idx
	if first > n {
		first = n
	}
	firstByteOff := idx * 8
	firstByteLen := first * 8
	sub1 := s.bytesDst.Call("subarray", firstByteOff, firstByteOff+firstByteLen)
	js.CopyBytesToJS(sub1, s.scratch[:firstByteLen])

	if n > first {
		remByteLen := (n - first) * 8
		sub2 := s.bytesDst.Call("subarray", 0, remByteLen)
		js.CopyBytesToJS(sub2, s.scratch[firstByteLen:firstByteLen+remByteLen])
	}

	next := writePos + uint64(n)
	s.storeU32(sabIdxWrite, uint32(next))
	return next
}

// portRingSink streams stereo float32 chunks over a MessagePort to the
// AudioWorkletProcessor when SharedArrayBuffer / COOP+COEP is unavailable.
type portRingSink struct {
	capF      uint64
	postChunk func(interleavedBytes []byte, frames int)
	scratch   []byte
	readPos   atomic.Uint64
	underruns atomic.Uint64
}

func normalizePortRingCap(capFrames int) int {
	if capFrames <= 0 {
		return 65536
	}
	if capFrames < 4096 {
		return 4096
	}
	if capFrames > 262144 {
		return 262144
	}
	p := 4096
	for p < capFrames && p < 262144 {
		p <<= 1
	}
	return p
}

func newPortRingSink(capFrames int, postChunk func([]byte, int)) *portRingSink {
	capFrames = normalizePortRingCap(capFrames)
	return &portRingSink{
		capF:      uint64(capFrames),
		postChunk: postChunk,
		scratch:   make([]byte, 4096*8),
	}
}

func (p *portRingSink) Cap() uint64       { return p.capF }
func (p *portRingSink) ReadPos() uint64   { return p.readPos.Load() }
func (p *portRingSink) Underruns() uint64 { return p.underruns.Load() }

func (p *portRingSink) ReportTelemetry(playedFrames, underruns uint64) {
	for {
		prev := p.readPos.Load()
		if playedFrames <= prev || p.readPos.CompareAndSwap(prev, playedFrames) {
			break
		}
	}
	p.underruns.Store(underruns)
}

func (p *portRingSink) WriteStereo(writePos uint64, left, right []float32) uint64 {
	n := len(left)
	if len(right) < n {
		n = len(right)
	}
	if n == 0 {
		return writePos
	}
	rd := p.readPos.Load()
	used := uint64(0)
	if writePos > rd {
		used = writePos - rd
	}
	if used >= p.capF {
		return writePos
	}
	if avail := int(p.capF - used); n > avail {
		n = avail
	}
	needBytes := n * 8
	if len(p.scratch) < needBytes {
		p.scratch = make([]byte, needBytes)
	}
	for i := 0; i < n; i++ {
		off := i * 8
		binary.LittleEndian.PutUint32(p.scratch[off:off+4], math.Float32bits(left[i]))
		binary.LittleEndian.PutUint32(p.scratch[off+4:off+8], math.Float32bits(right[i]))
	}
	if p.postChunk != nil {
		p.postChunk(p.scratch[:needBytes], n)
	}
	return writePos + uint64(n)
}

// Output implements output.Output inside a browser Web Worker.
type Output struct {
	lifecycleMu sync.Mutex // serializes Start and Stop so p.Stop() completes before a subsequent Start()
	mu          sync.Mutex
	opts        BridgeOptions
	clock       *pump.LiveClock
	pump        *pump.Pump
	sabSink     *sabRingSink
	portSink    *portRingSink
	state       ContextState
	started     bool
	devRate     int
}

// New constructs a browser Output with the given JS Worker<->Worklet bridge options.
func New(opts BridgeOptions) *Output {
	sr := opts.SampleRate
	if sr <= 0 {
		sr = ntaudio.SampleRate
	}
	st := opts.InitialState
	if st == "" {
		st = StateSuspended
	}
	return &Output{
		opts:    opts,
		clock:   pump.NewLiveClock(ntaudio.SampleRate),
		state:   st,
		devRate: sr,
	}
}

func (o *Output) Clock() ntaudio.Clock { return o.clock }

func (o *Output) SampleRate() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.devRate <= 0 {
		return ntaudio.SampleRate
	}
	return o.devRate
}

func (o *Output) Mode() TransportKind {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.opts.Mode
}

func (o *Output) State() ContextState {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.state
}

// Start initializes the SAB or MessagePort ring sink, pre-fills initial
// render-ahead audio, and starts the Worker pump loop.
func (o *Output) Start(r output.Renderer, cfg output.Config) error {
	if r == nil {
		return ErrNilRenderer
	}
	o.lifecycleMu.Lock()
	defer o.lifecycleMu.Unlock()

	o.mu.Lock()
	defer o.mu.Unlock()
	if o.started {
		return ErrAlreadyStarted
	}

	cfg = cfg.WithDefaults()
	engineRate := ntaudio.SampleRate
	if srp, ok := r.(output.SampleRateProvider); ok && srp.SampleRate() > 0 {
		engineRate = srp.SampleRate()
	}
	if ss, ok := r.(output.SessionStarter); ok {
		ss.ResetSession()
	}

	devRate := o.opts.SampleRate
	if devRate <= 0 {
		devRate = cfg.SampleRate
	}
	o.devRate = devRate

	var sink pump.RingSink
	var initAhead, minAhead, maxAhead time.Duration
	switch o.opts.Mode {
	case TransportSAB:
		if o.opts.ControlUint32.IsUndefined() || o.opts.SampleBytes.IsUndefined() ||
			o.opts.CapacityFrames < 256 || (o.opts.CapacityFrames&(o.opts.CapacityFrames-1)) != 0 {
			return ErrMissingBridge
		}
		atomics := o.opts.AtomicsObj
		if atomics.IsUndefined() {
			atomics = js.Global().Get("Atomics")
		}
		o.sabSink = newSABRingSink(atomics, o.opts.ControlUint32, o.opts.SampleBytes, o.opts.CapacityFrames)
		sink = o.sabSink
		initAhead = DefaultSABInitialAhead
		minAhead = DefaultSABMinAhead
		maxAhead = DefaultSABMaxAhead

	case TransportMessagePort:
		if o.opts.PostChunk == nil {
			return ErrMissingBridge
		}
		o.portSink = newPortRingSink(o.opts.CapacityFrames, o.opts.PostChunk)
		sink = o.portSink
		initAhead = DefaultPortInitialAhead
		minAhead = DefaultPortMinAhead
		maxAhead = DefaultPortMaxAhead

	default:
		return ErrMissingBridge
	}

	if cfg.RenderAhead > 0 {
		initAhead = cfg.RenderAhead
	}
	if cfg.MinRenderAhead > 0 {
		minAhead = cfg.MinRenderAhead
	}
	if cfg.MaxRenderAhead > 0 {
		maxAhead = cfg.MaxRenderAhead
	}

	outLat := o.opts.OutputLatency
	if outLat <= 0 {
		outLat = ntaudio.FramesToDuration(WebAudioQuantumFrames, devRate)
	}

	p := pump.New(r, sink, o.clock, pump.Config{
		EngineRate:    engineRate,
		DeviceRate:    devRate,
		PeriodFrames:  WebAudioQuantumFrames,
		ChunkFrames:   256,
		InitialAhead:  initAhead,
		MinAhead:      minAhead,
		MaxAhead:      maxAhead,
		OutputLatency: outLat,
		PollInterval:  4 * time.Millisecond,
	})
	p.Prefill()
	if o.state != StateRunning {
		// Pre-filled so first AudioWorklet quantum has audio immediately on user
		// gesture, then hold pump paused until AudioContext transitions to "running".
		p.SetPaused(true)
	}
	p.Start()

	o.pump = p
	o.started = true
	return nil
}

// Resume requests AudioContext activation (after a user gesture or tab return)
// and unpauses the Worker pump.
func (o *Output) Resume() {
	o.mu.Lock()
	cb := o.opts.OnRequestState
	o.state = StateRunning
	if o.pump != nil {
		o.pump.SetPaused(false)
		o.pump.Step()
	}
	o.mu.Unlock()
	if cb != nil {
		cb(StateRunning)
	}
}

// Suspend pauses the Worker pump when the AudioContext suspends or tab backgrounds.
func (o *Output) Suspend() {
	o.mu.Lock()
	cb := o.opts.OnRequestState
	o.state = StateSuspended
	if o.pump != nil {
		o.pump.SetPaused(true)
	}
	o.mu.Unlock()
	if cb != nil {
		cb(StateSuspended)
	}
}

// NotifyContextState updates internal state and output latency from the main-thread
// AudioContext ("suspended" / "running" / "closed").
func (o *Output) NotifyContextState(state ContextState, outputLatency time.Duration) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.state = state
	if o.pump != nil {
		if outputLatency > 0 {
			o.pump.SetOutputLatency(outputLatency)
		}
		if state == StateRunning {
			o.pump.SetPaused(false)
			o.pump.Step()
		} else {
			o.pump.SetPaused(true)
		}
	}
}

// ReportWorkletClock feeds MessagePort fallback telemetry from the AudioWorkletProcessor.
func (o *Output) ReportWorkletClock(playedFrames, underruns uint64) {
	o.mu.Lock()
	ps := o.portSink
	p := o.pump
	o.mu.Unlock()
	if ps != nil {
		ps.ReportTelemetry(playedFrames, underruns)
	}
	if p != nil {
		p.Step()
	}
}

// StepForTest executes one synchronous pump step (for deterministic WASM tests).
func (o *Output) StepForTest() {
	o.mu.Lock()
	p := o.pump
	o.mu.Unlock()
	if p != nil {
		p.Step()
	}
}

// FlushCommands forces one 64-frame render pass so queued transport commands
// drain immediately (used on background-tab suspend/resume).
func (o *Output) FlushCommands() {
	o.mu.Lock()
	p := o.pump
	o.mu.Unlock()
	if p != nil {
		p.FlushControlChunk()
		p.Step()
	}
}

// FlushLiveInput immediately renders pending live interactive events into the
// SAB or MessagePort ring without waiting for the next polling interval.
func (o *Output) FlushLiveInput() {
	o.mu.Lock()
	p := o.pump
	o.mu.Unlock()
	if p != nil {
		p.FlushLiveChunk()
	}
}

func (o *Output) Stop() error {
	o.lifecycleMu.Lock()
	defer o.lifecycleMu.Unlock()

	o.mu.Lock()
	if !o.started {
		o.mu.Unlock()
		return nil
	}
	p := o.pump
	o.pump = nil
	o.sabSink = nil
	o.portSink = nil
	o.state = StateClosed
	o.started = false
	o.mu.Unlock()

	if p != nil {
		p.Stop()
	}
	return nil
}
