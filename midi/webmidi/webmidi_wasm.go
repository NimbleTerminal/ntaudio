// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

//go:build js && wasm

package webmidi

import (
	"context"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall/js"

	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/midi"
)

// Driver wraps a browser MIDIAccess object behind midi.Driver.
type Driver struct {
	mu         sync.Mutex
	access     js.Value
	clk        ntaudio.Clock
	opts       Options
	changes    []midi.PortChangeHandler
	stateFunc  js.Func
	nextSub    uint64
	inDispatch map[string]*webPortDispatcher
	closed     bool
}

type webPortSub struct {
	id     uint64
	target ntaudio.TargetID
	fn     midi.InputHandler
}

type webPortDispatcher struct {
	jsPort js.Value
	msgFn  js.Func
	subs   []webPortSub
}

var attachGuardedPromise = js.Global().Call("eval", `(promise, onResolve, onReject) => {
	const state = { done: false };
	Promise.resolve(promise).then(
		(val) => {
			if (!state.done) {
				state.done = true;
				onResolve(val);
			}
		},
		(err) => {
			if (!state.done) {
				state.done = true;
				onReject(err);
			}
		}
	);
	return state;
}`)

func inSyncJSEventCallback() bool {
	var pcs [64]uintptr
	n := runtime.Callers(2, pcs[:])
	if n == 0 {
		return false
	}
	frames := runtime.CallersFrames(pcs[:n])
	for {
		f, more := frames.Next()
		if f.Function == "syscall/js.handleEvent" {
			return true
		}
		if !more {
			break
		}
	}
	return false
}

// RequestAccess invokes navigator.requestMIDIAccess({sysex: opts.SysEx}), waits
// for the browser permission prompt Promise, and returns a live Web MIDI Driver.
//
// Because awaiting a JavaScript Promise requires Go's WASM event loop goroutine
// to remain free to service Promise callbacks, calling RequestAccess directly
// inside a synchronous js.FuncOf callback returns ErrSyncJSCallback instead of
// deadlocking the WASM runtime; spawn a goroutine or call RequestAccessAsync.
//
// Returns midi.ErrPortsUnavailable if the browser does not implement Web MIDI,
// or midi.ErrPermissionDenied if the user/policy rejects access.
func RequestAccess(ctx context.Context, clk ntaudio.Clock, opts Options) (*Driver, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if inSyncJSEventCallback() {
		return nil, ErrSyncJSCallback
	}
	type res struct {
		drv *Driver
		err error
	}
	ch := make(chan res, 1)
	RequestAccessAsync(ctx, clk, opts, func(drv *Driver, err error) {
		ch <- res{drv: drv, err: err}
	})
	r := <-ch
	return r.drv, r.err
}

// RequestAccessAsync invokes navigator.requestMIDIAccess({sysex: opts.SysEx})
// without blocking Go's WASM event loop, making it safe to call directly inside
// synchronous js.FuncOf callbacks. The callback cb is invoked once on its own
// goroutine when the permission Promise settles or ctx is cancelled.
func RequestAccessAsync(ctx context.Context, clk ntaudio.Clock, opts Options, cb func(*Driver, error)) {
	if cb == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		go cb(nil, err)
		return
	}
	nav := js.Global().Get("navigator")
	if nav.IsUndefined() || nav.IsNull() {
		go cb(nil, midi.ErrPortsUnavailable)
		return
	}
	reqFn := nav.Get("requestMIDIAccess")
	if reqFn.Type() != js.TypeFunction {
		go cb(nil, midi.ErrPortsUnavailable)
		return
	}

	jsOpts := js.Global().Get("Object").New()
	jsOpts.Set("sysex", opts.SysEx)
	promise := nav.Call("requestMIDIAccess", jsOpts)

	var thenFn, catchFn js.Func
	var guardState js.Value
	var settleOnce sync.Once
	settledCh := make(chan struct{})
	finish := func(drv *Driver, err error) {
		settleOnce.Do(func() {
			close(settledCh)
			if !guardState.IsUndefined() && !guardState.IsNull() {
				guardState.Set("done", true)
			}
			thenFn.Release()
			catchFn.Release()
			go cb(drv, err)
		})
	}

	thenFn = js.FuncOf(func(_ js.Value, args []js.Value) any {
		var access js.Value
		if len(args) > 0 {
			access = args[0]
		}
		d := &Driver{
			access:     access,
			clk:        clk,
			opts:       opts,
			inDispatch: make(map[string]*webPortDispatcher),
		}
		d.stateFunc = js.FuncOf(func(_ js.Value, _ []js.Value) any {
			d.handleStateChange()
			return nil
		})
		d.access.Set("onstatechange", d.stateFunc)
		finish(d, nil)
		return nil
	})
	catchFn = js.FuncOf(func(_ js.Value, args []js.Value) any {
		msg := "rejected"
		if len(args) > 0 && !args[0].IsUndefined() && !args[0].IsNull() {
			if m := args[0].Get("message"); m.Type() == js.TypeString {
				msg = m.String()
			} else if n := args[0].Get("name"); n.Type() == js.TypeString {
				msg = n.String()
			}
		}
		finish(nil, fmt.Errorf("%w: %s", midi.ErrPermissionDenied, msg))
		return nil
	})

	guardState = attachGuardedPromise.Invoke(promise, thenFn, catchFn)

	if doneCh := ctx.Done(); doneCh != nil {
		go func() {
			select {
			case <-doneCh:
				finish(nil, ctx.Err())
			case <-settledCh:
			}
		}()
	}
}

func (d *Driver) Inputs() ([]midi.PortInfo, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil, midi.ErrPortClosed
	}
	return enumerateMapPorts(d.access.Get("inputs")), nil
}

func (d *Driver) Outputs() ([]midi.PortInfo, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil, midi.ErrPortClosed
	}
	return enumerateMapPorts(d.access.Get("outputs")), nil
}

func (d *Driver) OpenInput(id string, target ntaudio.TargetID, fn midi.InputHandler) (midi.InputPort, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil, midi.ErrPortClosed
	}
	jsPort, info, ok := lookupMapPort(d.access.Get("inputs"), id)
	if !ok {
		return nil, fmt.Errorf("%w: %q", midi.ErrPortNotFound, id)
	}

	d.nextSub++
	subID := d.nextSub
	disp, exists := d.inDispatch[info.ID]
	if !exists {
		disp = &webPortDispatcher{jsPort: jsPort}
		portKey := info.ID
		disp.msgFn = js.FuncOf(func(_ js.Value, args []js.Value) any {
			if len(args) == 0 {
				return nil
			}
			dataVal := args[0].Get("data")
			if dataVal.IsUndefined() || dataVal.IsNull() {
				return nil
			}
			n := dataVal.Get("length").Int()
			if n <= 0 || n > midi.DefaultMaxLiveSysExBytes+2 {
				return nil
			}
			raw := make([]byte, n)
			js.CopyBytesToGo(raw, dataVal)

			d.mu.Lock()
			cur := d.inDispatch[portKey]
			var subs []webPortSub
			if cur != nil && !d.closed {
				subs = append([]webPortSub(nil), cur.subs...)
			}
			d.mu.Unlock()
			if len(subs) == 0 {
				return nil
			}

			frame := midi.LiveFrameForClock(d.clk, 128)
			for _, sub := range subs {
				if sub.fn == nil {
					continue
				}
				ev, sx, parsed := midi.ParseLiveBytes(raw, sub.target, frame)
				if parsed {
					sub.fn(ev, sx)
				}
			}
			return nil
		})
		jsPort.Set("onmidimessage", disp.msgFn)
		d.inDispatch[info.ID] = disp
	}
	disp.subs = append(disp.subs, webPortSub{id: subID, target: target, fn: fn})
	return &webInPort{
		drv:    d,
		portID: info.ID,
		subID:  subID,
		info:   info,
	}, nil
}

func (d *Driver) OpenOutput(id string) (midi.OutputPort, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil, midi.ErrPortClosed
	}
	jsPort, info, ok := lookupMapPort(d.access.Get("outputs"), id)
	if !ok {
		return nil, fmt.Errorf("%w: %q", midi.ErrPortNotFound, id)
	}
	return &webOutPort{
		info:      info,
		jsPort:    jsPort,
		allowSysX: d.opts.SysEx,
	}, nil
}

func (d *Driver) OnPortChange(fn midi.PortChangeHandler) {
	if fn == nil {
		return
	}
	d.mu.Lock()
	if !d.closed {
		d.changes = append(d.changes, fn)
	}
	d.mu.Unlock()
}

func (d *Driver) Close() error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil
	}
	d.closed = true
	disps := make([]*webPortDispatcher, 0, len(d.inDispatch))
	for _, disp := range d.inDispatch {
		disps = append(disps, disp)
	}
	d.inDispatch = nil
	if !d.access.IsUndefined() && !d.access.IsNull() {
		d.access.Set("onstatechange", js.Null())
	}
	d.mu.Unlock()

	for _, disp := range disps {
		if !disp.jsPort.IsUndefined() && !disp.jsPort.IsNull() {
			disp.jsPort.Set("onmidimessage", js.Null())
		}
		disp.msgFn.Release()
	}
	d.stateFunc.Release()
	return nil
}

func (d *Driver) handleStateChange() {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return
	}
	ins := enumerateMapPorts(d.access.Get("inputs"))
	outs := enumerateMapPorts(d.access.Get("outputs"))
	cbs := append([]midi.PortChangeHandler(nil), d.changes...)
	d.mu.Unlock()

	for _, cb := range cbs {
		cb(ins, outs)
	}
}

func enumerateMapPorts(portMap js.Value) []midi.PortInfo {
	if portMap.IsUndefined() || portMap.IsNull() {
		return nil
	}
	var out []midi.PortInfo
	cb := js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) == 0 {
			return nil
		}
		p := args[0]
		state := strProp(p, "state")
		if state != "" && state != "connected" {
			return nil
		}
		out = append(out, midi.PortInfo{
			ID:           strProp(p, "id"),
			Name:         strProp(p, "name"),
			Manufacturer: strProp(p, "manufacturer"),
		})
		return nil
	})
	defer cb.Release()
	portMap.Call("forEach", cb)
	return out
}

func lookupMapPort(portMap js.Value, query string) (js.Value, midi.PortInfo, bool) {
	if portMap.IsUndefined() || portMap.IsNull() {
		return js.Undefined(), midi.PortInfo{}, false
	}
	var jsPorts []js.Value
	var infos []midi.PortInfo

	cb := js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) == 0 {
			return nil
		}
		p := args[0]
		if st := strProp(p, "state"); st != "" && st != "connected" {
			return nil
		}
		jsPorts = append(jsPorts, p)
		infos = append(infos, midi.PortInfo{
			ID:           strProp(p, "id"),
			Name:         strProp(p, "name"),
			Manufacturer: strProp(p, "manufacturer"),
		})
		return nil
	})
	defer cb.Release()
	portMap.Call("forEach", cb)

	idx, ok := midi.MatchPortIndex(infos, nil, query)
	if !ok {
		return js.Undefined(), midi.PortInfo{}, false
	}
	return jsPorts[idx], infos[idx], true
}

func strProp(v js.Value, key string) string {
	f := v.Get(key)
	if f.Type() == js.TypeString {
		return f.String()
	}
	return ""
}

type webInPort struct {
	drv    *Driver
	portID string
	subID  uint64
	info   midi.PortInfo
	closed atomic.Bool
}

func (p *webInPort) Info() midi.PortInfo { return p.info }

func (p *webInPort) Close() error {
	if p.closed.Swap(true) {
		return nil
	}
	p.drv.mu.Lock()
	disp := p.drv.inDispatch[p.portID]
	var releaseDisp *webPortDispatcher
	if disp != nil {
		rem := disp.subs[:0]
		for _, s := range disp.subs {
			if s.id != p.subID {
				rem = append(rem, s)
			}
		}
		disp.subs = rem
		if len(disp.subs) == 0 {
			delete(p.drv.inDispatch, p.portID)
			releaseDisp = disp
		}
	}
	p.drv.mu.Unlock()

	if releaseDisp != nil {
		if !releaseDisp.jsPort.IsUndefined() && !releaseDisp.jsPort.IsNull() {
			releaseDisp.jsPort.Set("onmidimessage", js.Null())
		}
		releaseDisp.msgFn.Release()
	}
	return nil
}

type webOutPort struct {
	mu        sync.Mutex
	info      midi.PortInfo
	jsPort    js.Value
	allowSysX bool
	closed    bool
}

func (p *webOutPort) Info() midi.PortInfo { return p.info }

func (p *webOutPort) Send(ev ntaudio.Event) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || !p.isConnected() {
		return midi.ErrPortClosed
	}
	return midi.EncodeLiveEventMessages(ev, p.sendRawLocked)
}

func (p *webOutPort) SendSysEx(payload []byte) error {
	if !p.allowSysX {
		return midi.ErrPermissionDenied
	}
	framed, err := midi.FrameSysEx(payload)
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || !p.isConnected() {
		return midi.ErrPortClosed
	}
	return p.sendRawLocked(framed)
}

func (p *webOutPort) sendRawLocked(b []byte) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = midi.ErrPortClosed
		}
	}()
	u8 := js.Global().Get("Uint8Array").New(len(b))
	js.CopyBytesToJS(u8, b)
	p.jsPort.Call("send", u8)
	return nil
}

func (p *webOutPort) isConnected() bool {
	if p.jsPort.IsUndefined() || p.jsPort.IsNull() {
		return false
	}
	st := strProp(p.jsPort, "state")
	return st == "" || st == "connected"
}

func (p *webOutPort) Close() error {
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
	return nil
}
