// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

//go:build js && wasm

package webmidi

import (
	"context"
	"errors"
	"syscall/js"
	"testing"
	"time"

	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/midi"
)

func TestWebMIDIUnavailablePermissionAndHotPlug(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	// Node v21+ defines globalThis.navigator as a getter-only property; use Object.defineProperty.
	setNav := js.Global().Call("eval", `(val) => {
		Object.defineProperty(globalThis, "navigator", { value: val, configurable: true, writable: true });
	}`)
	origNav := js.Global().Get("navigator")
	defer setNav.Invoke(origNav)

	// 1. Missing navigator.requestMIDIAccess -> ErrPortsUnavailable:
	setNav.Invoke(js.Global().Get("Object").New())
	if _, err := RequestAccess(ctx, nil, Options{}); !errors.Is(err, midi.ErrPortsUnavailable) {
		t.Fatalf("expected ErrPortsUnavailable, got %v", err)
	}

	// 2. Permission rejected -> ErrPermissionDenied:
	rejectHelper := js.Global().Call("eval", `(() => ({
		requestMIDIAccess: () => Promise.reject(new Error("SecurityError: user denied MIDI"))
	}))()`)
	setNav.Invoke(rejectHelper)
	if _, err := RequestAccess(ctx, nil, Options{}); !errors.Is(err, midi.ErrPermissionDenied) {
		t.Fatalf("expected ErrPermissionDenied, got %v", err)
	}

	// 3. Connected input + output + hot-plug + disconnect:
	mockEnv := js.Global().Call("eval", `(() => {
		const inputs = new Map();
		const outputs = new Map();
		const sent = [];
		const iacPort = {
			id: "iac-0",
			name: "IAC Driver Bus 1",
			manufacturer: "Apple",
			state: "connected",
			onmidimessage: null
		};
		const inPort = {
			id: "kbd-1",
			name: "Yamaha P-515",
			manufacturer: "Yamaha",
			state: "connected",
			onmidimessage: null
		};
		const outPort = {
			id: "kbd-out-1",
			name: "Yamaha P-515 Out",
			manufacturer: "Yamaha",
			state: "connected",
			send(bytes) { sent.push(Array.from(bytes)); }
		};
		inputs.set(iacPort.id, iacPort);
		inputs.set(inPort.id, inPort);
		outputs.set(outPort.id, outPort);
		const access = { inputs, outputs, onstatechange: null };
		return {
			nav: { requestMIDIAccess: () => Promise.resolve(access) },
			inPort,
			outPort,
			access,
			sent,
			emitNote(arr) {
				if (inPort.onmidimessage) {
					inPort.onmidimessage({ data: new Uint8Array(arr) });
				}
			},
			unplug() {
				iacPort.state = "disconnected";
				inPort.state = "disconnected";
				outPort.state = "disconnected";
				if (access.onstatechange) access.onstatechange({});
			}
		};
	})()`)
	setNav.Invoke(mockEnv.Get("nav"))

	clk := ntaudio.NewVirtualClock(48000)
	clk.Advance(2400)
	drv, err := RequestAccess(ctx, clk, Options{SysEx: true})
	if err != nil {
		t.Fatalf("RequestAccess: %v", err)
	}
	defer drv.Close()

	ins, err := drv.Inputs()
	if err != nil || len(ins) != 2 || ins[1].Name != "Yamaha P-515" {
		t.Fatalf("Inputs: %+v, err=%v", ins, err)
	}

	// Empty query must fail with ErrPortNotFound (never matching port 0):
	if _, err := drv.OpenInput("", 2, nil); !errors.Is(err, midi.ErrPortNotFound) {
		t.Fatalf("expected ErrPortNotFound for empty OpenInput, got %v", err)
	}

	// Numeric index "1" must open port 1 ("Yamaha P-515"), NOT "IAC Driver Bus 1" at index 0:
	var gotEvents []ntaudio.Event
	inP, err := drv.OpenInput("1", 2, func(ev ntaudio.Event, _ []byte) {
		gotEvents = append(gotEvents, ev)
	})
	if err != nil || inP.Info().Name != "Yamaha P-515" {
		t.Fatalf("OpenInput('1'): info=%+v err=%v", inP, err)
	}
	defer inP.Close()

	// Opening a second handle on the same port and closing an older handle must NOT
	// clear jsPort.onmidimessage for the remaining open handle (Finding 3 regression):
	inP2, err := drv.OpenInput("kbd-1", 5, func(_ ntaudio.Event, _ []byte) {})
	if err != nil {
		t.Fatalf("second OpenInput('kbd-1'): %v", err)
	}
	_ = inP2.Close()

	outP, err := drv.OpenOutput("Yamaha")
	if err != nil {
		t.Fatalf("OpenOutput: %v", err)
	}
	defer outP.Close()

	arr := js.Global().Get("Array").New(3)
	arr.SetIndex(0, 0x90)
	arr.SetIndex(1, 60)
	arr.SetIndex(2, 112)
	mockEnv.Call("emitNote", arr)

	if len(gotEvents) != 1 || gotEvents[0].Kind != ntaudio.EventNoteOn || gotEvents[0].A != 60 || gotEvents[0].B != 112 || gotEvents[0].Frame != 2528 {
		t.Fatalf("unexpected Web MIDI input events: %+v", gotEvents)
	}

	if err := outP.Send(ntaudio.NoteOnEvent(0, 0, 0, 67, 100)); err != nil {
		t.Fatalf("outP.Send: %v", err)
	}
	if mockEnv.Get("sent").Get("length").Int() != 1 {
		t.Fatalf("expected 1 sent Web MIDI packet")
	}

	var hotPlugChanges int
	drv.OnPortChange(func(newIns, _ []midi.PortInfo) {
		hotPlugChanges++
		if len(newIns) != 0 {
			t.Errorf("expected 0 inputs after unplug, got %+v", newIns)
		}
	})
	mockEnv.Call("unplug")
	if hotPlugChanges != 1 {
		t.Fatalf("expected 1 hot-plug notification, got %d", hotPlugChanges)
	}
	if err := outP.Send(ntaudio.NoteOnEvent(0, 0, 0, 67, 100)); !errors.Is(err, midi.ErrPortClosed) {
		t.Fatalf("expected ErrPortClosed after disconnect, got %v", err)
	}

	// 4. Cut 7: Calling RequestAccess synchronously inside a js.FuncOf callback
	// must return ErrSyncJSCallback immediately instead of deadlocking Go's WASM
	// event loop, while RequestAccessAsync works safely inside js.FuncOf:
	asyncDone := make(chan error, 1)
	syncCb := js.FuncOf(func(_ js.Value, _ []js.Value) any {
		if _, syncErr := RequestAccess(ctx, clk, Options{}); !errors.Is(syncErr, ErrSyncJSCallback) {
			asyncDone <- errors.New("expected ErrSyncJSCallback inside synchronous js.FuncOf")
			return nil
		}
		RequestAccessAsync(ctx, clk, Options{}, func(d *Driver, aerr error) {
			if d != nil {
				_ = d.Close()
			}
			asyncDone <- aerr
		})
		return nil
	})
	defer syncCb.Release()
	js.Global().Call("eval", `(fn) => fn()`).Invoke(syncCb)
	if aerr := <-asyncDone; aerr != nil {
		t.Fatalf("RequestAccessAsync from js.FuncOf failed: %v", aerr)
	}

	// 5. Cut 7: Context cancellation on a never-settling Promise returns DeadlineExceeded cleanly:
	neverNav := js.Global().Call("eval", `({ requestMIDIAccess: () => new Promise(() => {}) })`)
	setNav.Invoke(neverNav)
	shortCtx, shortCancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer shortCancel()
	if _, cerr := RequestAccess(shortCtx, nil, Options{}); !errors.Is(cerr, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded on hung requestMIDIAccess, got %v", cerr)
	}
}
