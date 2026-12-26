// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

//go:build !js

package audiokit

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"

	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/input"
	inma "nimbleterminal.dev/ntaudio/input/miniaudio"
	"nimbleterminal.dev/ntaudio/inst/sf2"
	"nimbleterminal.dev/ntaudio/output"
	"nimbleterminal.dev/ntaudio/output/miniaudio"
)

type Host struct {
	out  *miniaudio.Output
	null bool

	started atomic.Bool
}

func NewHost(headlessNull bool) *Host {
	return &Host{
		out:  miniaudio.NewWithOptions(miniaudio.Options{NullBackend: headlessNull}),
		null: headlessNull,
	}
}

func (h *Host) Start(r output.Renderer) error {
	err := h.out.Start(r, output.Config{
		SampleRate:   ntaudio.SampleRate,
		PeriodFrames: 256,
	})
	h.started.Store(err == nil)
	return err
}

func (h *Host) Clock() ntaudio.Clock {
	return h.out.Clock()
}

func (h *Host) BackendLabel() string {
	if h.null {
		return "miniaudio (null timer)"
	}
	if h.started.Load() && !h.out.HasDevice() {
		return "miniaudio (no audio device, silent)"
	}
	return "miniaudio (ring)"
}

func (h *Host) StateLabel() string {
	return "running"
}

func (h *Host) IsRunning() bool {
	return true
}

func (h *Host) FlushLiveInput() {}

func (h *Host) TargetAheadMs() float64 {
	st := h.out.Stats()
	if st.DeviceSampleRate <= 0 {
		return 20.0
	}
	return float64(st.RenderAheadFrames) * 1000.0 / float64(st.DeviceSampleRate)
}

func (h *Host) Close() error {
	return h.out.Stop()
}

// ListMicrophones enumerates desktop capture devices without opening hardware.
func ListMicrophones(_ context.Context, headlessNull bool) ([]input.DeviceInfo, error) {
	return inma.ListDevicesWithOptions(inma.Options{NullBackend: headlessNull})
}

// OpenLiveMicrophone opens a desktop microphone via input/miniaudio.
func OpenLiveMicrophone(ctx context.Context, cfg input.Config, headlessNull bool) (input.Stream, error) {
	opts := inma.Options{NullBackend: headlessNull}
	if headlessNull {
		opts.NullSynthHz = 440.0
	}
	st, err := inma.OpenWithOptions(ctx, cfg, opts)
	if err != nil || st == nil {
		return nil, err
	}
	return st, nil
}

// LoadPreferredSoundFont loads customPath or a local testdata SoundFont when
// present on disk, falling back to the embedded 3-preset Studio SoundFont.
func LoadPreferredSoundFont(customPath string) (*sf2.SoundFont, []byte, string, error) {
	candidates := []string{}
	if customPath != "" {
		candidates = append(candidates, customPath)
	} else {
		candidates = append(candidates,
			"testdata/soundfonts/UprightPianoKW-small-20190703.sf2",
			"testdata/soundfonts/YDP-GrandPiano-20160804.sf2",
			"../../testdata/soundfonts/UprightPianoKW-small-20190703.sf2",
			"../../testdata/soundfonts/YDP-GrandPiano-20160804.sf2",
		)
	}
	for _, p := range candidates {
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		font, err := sf2.ParseSoundFont(raw)
		if err == nil {
			return font, raw, filepath.Base(p), nil
		}
	}
	raw := BuildStudioSoundFont()
	font, err := sf2.ParseSoundFont(raw)
	if err != nil {
		return nil, nil, "", err
	}
	return font, raw, "Built-in Studio SF2 (3 presets)", nil
}
