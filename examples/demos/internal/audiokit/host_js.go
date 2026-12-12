// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

//go:build js && wasm

package audiokit

import (
	"context"
	"syscall/js"
	"time"

	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/input"
	inweb "nimbleterminal.dev/ntaudio/input/webaudio"
	"nimbleterminal.dev/ntaudio/inst/sf2"
	"nimbleterminal.dev/ntaudio/output"
	"nimbleterminal.dev/ntaudio/output/webaudio"
)

const (
	interactiveSABInitialAhead  = 20 * time.Millisecond
	interactiveSABMinAhead      = 16 * time.Millisecond
	interactiveSABMaxAhead      = 80 * time.Millisecond
	interactivePortInitialAhead = 32 * time.Millisecond
	interactivePortMinAhead     = 24 * time.Millisecond
	interactivePortMaxAhead     = 100 * time.Millisecond
)

type Host struct {
	out       *webaudio.Output
	modeLabel string
	funcs     []js.Func
}

func NewHost(_ bool) *Host {
	bridge := js.Global().Get("__ntaudioBridge")
	opts := webaudio.BridgeOptions{
		Mode:           webaudio.TransportMessagePort,
		SampleRate:     ntaudio.SampleRate,
		CapacityFrames: 32768,
		InitialState:   webaudio.StateSuspended,
		PostChunk:      func([]byte, int) {},
	}
	modeLabel := "WebAudio"

	if !bridge.IsUndefined() && !bridge.IsNull() {
		if sr := bridge.Get("sampleRate").Int(); sr > 0 {
			opts.SampleRate = sr
		}
		if bridge.Get("state").String() == "running" {
			opts.InitialState = webaudio.StateRunning
		}
		if latSec := bridge.Get("outputLatencySec").Float(); latSec > 0 {
			opts.OutputLatency = time.Duration(latSec * float64(time.Second))
		}
		if bridge.Get("mode").String() == "sab" {
			opts.Mode = webaudio.TransportSAB
			opts.ControlUint32 = bridge.Get("controlInt32")
			opts.SampleBytes = bridge.Get("sampleBytes")
			opts.CapacityFrames = bridge.Get("capacityFrames").Int()
			modeLabel = "WebAudio (SAB)"
		} else {
			opts.Mode = webaudio.TransportMessagePort
			opts.PostChunk = func(interleavedBytes []byte, frames int) {
				u8 := js.Global().Get("Uint8Array").New(len(interleavedBytes))
				js.CopyBytesToJS(u8, interleavedBytes)
				bridge.Call("postChunk", u8, frames)
			}
			modeLabel = "WebAudio (MessagePort)"
		}
	}

	h := &Host{
		out:       webaudio.New(opts),
		modeLabel: modeLabel,
	}

	if !bridge.IsUndefined() && !bridge.IsNull() {
		onState := js.FuncOf(func(_ js.Value, args []js.Value) any {
			if len(args) >= 1 {
				st := webaudio.ContextState(args[0].String())
				var lat time.Duration
				if len(args) >= 2 && args[1].Float() > 0 {
					lat = time.Duration(args[1].Float() * float64(time.Second))
				}
				h.out.NotifyContextState(st, lat)
			}
			return nil
		})
		onClock := js.FuncOf(func(_ js.Value, args []js.Value) any {
			if len(args) >= 2 {
				played := uint64(args[0].Float())
				under := uint64(args[1].Float())
				h.out.ReportWorkletClock(played, under)
			}
			return nil
		})
		h.funcs = append(h.funcs, onState, onClock)
		bridge.Call("bindCallbacks", onState, onClock)
	}
	return h
}

func (h *Host) Start(r output.Renderer) error {
	cfg := output.Config{
		SampleRate:     ntaudio.SampleRate,
		RenderAhead:    interactivePortInitialAhead,
		MinRenderAhead: interactivePortMinAhead,
		MaxRenderAhead: interactivePortMaxAhead,
	}
	if h.out.Mode() == webaudio.TransportSAB {
		cfg.RenderAhead = interactiveSABInitialAhead
		cfg.MinRenderAhead = interactiveSABMinAhead
		cfg.MaxRenderAhead = interactiveSABMaxAhead
	}
	return h.out.Start(r, cfg)
}

func (h *Host) Clock() ntaudio.Clock {
	return h.out.Clock()
}

func (h *Host) BackendLabel() string {
	return h.modeLabel
}

func (h *Host) StateLabel() string {
	if h.out.State() == webaudio.StateRunning {
		return "running"
	}
	return "suspended (press any key or click to enable audio)"
}

func (h *Host) IsRunning() bool {
	return h.out.State() == webaudio.StateRunning
}

func (h *Host) FlushLiveInput() {
	h.out.FlushLiveInput()
}

func (h *Host) TargetAheadMs() float64 {
	snap := h.out.Clock().Snapshot()
	if snap.RenderAheadFrames == 0 || snap.SampleRate <= 0 {
		if h.out.Mode() == webaudio.TransportSAB {
			return float64(interactiveSABInitialAhead) / float64(time.Millisecond)
		}
		return float64(interactivePortInitialAhead) / float64(time.Millisecond)
	}
	return float64(snap.RenderAheadFrames) * 1000.0 / float64(snap.SampleRate)
}

func (h *Host) Close() error {
	err := h.out.Stop()
	for _, fn := range h.funcs {
		fn.Release()
	}
	h.funcs = nil
	return err
}

func LoadPreferredSoundFont(_ string) (*sf2.SoundFont, []byte, string, error) {
	raw := BuildStudioSoundFont()
	font, err := sf2.ParseSoundFont(raw)
	if err != nil {
		return nil, nil, "", err
	}
	return font, raw, "Built-in Studio SF2 (3 presets)", nil
}

// ListMicrophones enumerates browser audioinput devices without prompting.
func ListMicrophones(ctx context.Context, _ bool) ([]input.DeviceInfo, error) {
	return inweb.ListDevices(ctx)
}

// OpenLiveMicrophone requests browser microphone access via input/webaudio.
func OpenLiveMicrophone(ctx context.Context, cfg input.Config, _ bool) (input.Stream, error) {
	st, err := inweb.Open(ctx, cfg)
	if err != nil || st == nil {
		return nil, err
	}
	return st, nil
}
