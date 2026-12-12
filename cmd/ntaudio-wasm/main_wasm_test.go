// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

//go:build js && wasm

package main

import (
	"syscall/js"
	"testing"

	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/output/webaudio"
)

func TestWasmLiveMIDIControls(t *testing.T) {
	for _, sceneMode := range []string{"standalone", "pianoScene"} {
		t.Run(sceneMode, func(t *testing.T) {
			for _, method := range []string{"noteOn", "noteOff", "cc", "injectMidiBytes"} {
				t.Run(method, func(t *testing.T) {
					c := newWasmController()
					c.out = webaudio.New(webaudio.BridgeOptions{SampleRate: 48000})
					api := c.registerJS()
					defer api.Call("stopEngine")

					switch sceneMode {
					case "standalone":
						res := api.Call("loadBuiltinDemo")
						if !res.Get("ok").Bool() {
							t.Fatal(res.Get("error").String())
						}
					case "pianoScene":
						res := api.Call("enablePianoScene")
						if !res.Get("ok").Bool() {
							t.Fatal(res.Get("error").String())
						}
					}

					left, right := make([]float32, 256), make([]float32, 256)
					renderHasSound := func(start, end uint64) bool {
						heard := false
						for f := start; f < end; f += 256 {
							c.renderer.Render(f, left, right)
							for i := range left {
								if left[i] > 0.001 || left[i] < -0.001 || right[i] > 0.001 || right[i] < -0.001 {
									heard = true
								}
							}
						}
						return heard
					}

					switch method {
					case "noteOn":
						api.Call("noteOn", 0, 60, 120)
					case "noteOff":
						api.Call("noteOn", 0, 60, 120)
						if !renderHasSound(0, 1024) {
							t.Fatal("note was silent before noteOff")
						}
						api.Call("noteOff", 0, 60)
						for f := uint64(1024); f < 96000; f += 256 {
							c.renderer.Render(f, left, right)
						}
						for i := range left {
							if left[i] > 0.001 || left[i] < -0.001 || right[i] > 0.001 || right[i] < -0.001 {
								t.Fatalf("noteOff did not release (tail sample L=%v R=%v)", left[i], right[i])
							}
						}
						return
					case "cc":
						api.Call("noteOn", 0, 60, 120)
						if !renderHasSound(0, 1024) {
							t.Fatal("note was silent before cc")
						}
						api.Call("cc", 0, 7, 0)
						// MinimalPianoSF2 loops indefinitely while held; after CC7=0 silences the
						// channel, allow the built-in Freeverb tail to decay before checking silence.
						for f := uint64(1024); f < 192000; f += 256 {
							c.renderer.Render(f, left, right)
						}
						for i := range left {
							if left[i] > 1e-4 || left[i] < -1e-4 || right[i] > 1e-4 || right[i] < -1e-4 {
								t.Fatalf("cc volume=0 did not silence voice (sample L=%v R=%v)", left[i], right[i])
							}
						}
						return
					case "injectMidiBytes":
						data := js.Global().Get("Uint8Array").New(3)
						js.CopyBytesToJS(data, []byte{0x90, 60, 120})
						if !api.Call("injectMidiBytes", data).Bool() {
							t.Fatal("Web MIDI input rejected")
						}
					}

					if !renderHasSound(0, 1024) {
						t.Fatal("note was silent")
					}
				})
			}
		})
	}
}

func TestPushLiveEventInvalidPacketGuard(t *testing.T) {
	c := newWasmController()
	c.out = webaudio.New(webaudio.BridgeOptions{SampleRate: 48000})
	api := c.registerJS()
	defer api.Call("stopEngine")

	sysex := js.Global().Get("Uint8Array").New(3)
	js.CopyBytesToJS(sysex, []byte{0xF0, 0x41, 0xF7})
	if api.Call("injectMidiBytes", sysex).Bool() {
		t.Fatal("standalone injectMidiBytes accepted non-reset SysEx EventInvalid")
	}
	if _, ok := c.renderer.midiRing.TryPop(); ok {
		t.Fatal("standalone injectMidiBytes queued EventInvalid into midiRing")
	}
	if c.pushLiveEvent(ntaudio.Event{Kind: ntaudio.EventInvalid}, false) {
		t.Fatal("pushLiveEvent accepted EventInvalid")
	}
	if _, ok := c.renderer.uiRing.TryPop(); ok {
		t.Fatal("pushLiveEvent queued EventInvalid into uiRing")
	}

	res := api.Call("enablePianoScene")
	if !res.Get("ok").Bool() {
		t.Fatal(res.Get("error").String())
	}
	if api.Call("injectMidiBytes", sysex).Bool() {
		t.Fatal("pianoScene injectMidiBytes accepted non-reset SysEx EventInvalid")
	}
	if _, ok := c.pianoSess.Coordinator().Events().TryPop(); ok {
		t.Fatal("pianoScene injectMidiBytes queued EventInvalid into coordinator ring")
	}
}
