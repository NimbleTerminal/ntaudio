---
title: "Getting started"
weight: 10
---

# Getting started

## Install

`ntaudio` is a Go module (`nimbleterminal.dev/ntaudio`) targeting Go 1.26 or later. All core synthesis, sequencing, spatial mixing, PCM resampling, and OSC packages are pure Go and compile anywhere with `CGO_ENABLED=0` (including `GOOS=js GOARCH=wasm`).

```sh
go get nimbleterminal.dev/ntaudio@latest
```

## Package map

Import only the layers your surface needs. Core `ntaudio` never opens an OS audio device on its own; your application selects an `output.Output` backend at the edge.

| Import | Package | Purpose |
| --- | --- | --- |
| `nimbleterminal.dev/ntaudio` | `ntaudio` | Fixed 24-byte `Event` wire codec, master sample `Clock`, and lock-free `Transport` |
| `nimbleterminal.dev/ntaudio/midi` | `midi` | Bounded SMF parser, tempo map, leading-silence trim, and live MIDI port interface |
| `nimbleterminal.dev/ntaudio/osc` | `osc` | Pure-Go OSC 1.0/1.1 codec, router, `osc/udp`, and `osc/ws` transports |
| `nimbleterminal.dev/ntaudio/seq` | `seq` | Sample-accurate lookahead sequencer and controller/pedal chase |
| `nimbleterminal.dev/ntaudio/inst/sf2` | `sf2` | Bounded `go-meltysynth` SoundFont 2 synthesizer (`CC64`, `CC66`, `CC67`, RPN/NRPN) |
| `nimbleterminal.dev/ntaudio/source/pcm` | `pcm` | Lock-free SPSC PCM ring source with Hermite resampling, PI drift recovery, and `source/mediabox` adapter |
| `nimbleterminal.dev/ntaudio/input` | `input` | Cross-surface microphone `Stream` interface, sentinel errors, `PipeToPCM` bridge, `OpenSynthetic`, and opt-in `input/*` backends |
| `nimbleterminal.dev/ntaudio/engine` | `engine` | Zero-alloc mix graph, emitters, buses, soft limiter, and atomic meters |
| `nimbleterminal.dev/ntaudio/scene` | `scene` | 3D listener/emitter `Coordinator` (`NodePositioner`), `CityToMetal` snapshots, and `SongTap` visual sync |
| `nimbleterminal.dev/ntaudio/output/miniaudio` | `miniaudio` | Native desktop CoreAudio / PipeWire / PulseAudio / ALSA / WASAPI backend |
| `nimbleterminal.dev/ntaudio/output/webaudio` | `webaudio` | Browser Web Worker + `AudioWorklet` backend (`SharedArrayBuffer` & `MessagePort`) |
| `nimbleterminal.dev/ntaudio/output/apple` | `apple` | `visionOS` / `iOS` / `macOS` C ABI paired with the `apple/NTAudio` Swift package |
| `nimbleterminal.dev/ntaudio/output/offline` | `offline` | Deterministic `VirtualClock` WAV renderer and `SongRenderer` |

## Fetching a test SoundFont

Binary SoundFonts are never committed to Git. Use `tools/fetch-soundfont` to download and SHA-256-verify an open piano bank into `testdata/soundfonts/`:

```sh
# Pure-Go stdlib .tar.bz2 extraction (no external tools needed):
go run ./tools/fetch-soundfont --font ydp --dir testdata/soundfonts

# Or compact 9 MiB CC0 upright piano (requires 7zz / brew install sevenzip):
task fetch-soundfont
```

## Offline MIDI-to-WAV in pure Go

`output/offline` renders deterministically on a `VirtualClock` with `CGO_ENABLED=0`:

```go
package main

import (
	"log"
	"os"
	"time"

	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/inst/sf2"
	"nimbleterminal.dev/ntaudio/midi"
	"nimbleterminal.dev/ntaudio/output/offline"
	"nimbleterminal.dev/ntaudio/seq"
)

func main() {
	rawMID, err := os.ReadFile("song.mid")
	if err != nil {
		log.Fatal(err)
	}
	song, err := midi.Parse(rawMID)
	if err != nil {
		log.Fatal(err)
	}
	song = song.WithoutLeadingSilence()

	rawSF2, err := os.ReadFile("testdata/soundfonts/YDP-GrandPiano-20160804.sf2")
	if err != nil {
		log.Fatal(err)
	}
	font, err := sf2.ParseSoundFont(rawSF2)
	if err != nil {
		log.Fatal(err)
	}

	synth, err := sf2.NewSynth(font, sf2.DefaultSynthConfig())
	if err != nil {
		log.Fatal(err)
	}
	sr := offline.NewSongRenderer(song, synth, seq.Config{SampleRate: ntaudio.SampleRate})
	sr.Sequencer().Play()

	outFile, err := os.Create("out.wav")
	if err != nil {
		log.Fatal(err)
	}
	defer outFile.Close()

	total := song.Duration() + 2*time.Second
	if err := offline.RenderWAV(outFile, sr, total, offline.WAVPCM16); err != nil {
		log.Fatal(err)
	}
}
```

## Live desktop playback

Swap `offline.RenderWAV` for `miniaudio.New()` to play the exact same `SongRenderer` or `engine.Engine` live through your hardware output:

```go
out := miniaudio.New()
if err := out.Start(sr, output.Config{
	SampleRate:   ntaudio.SampleRate,
	PeriodFrames: 256,
}); err != nil {
	log.Fatal(err)
}
defer out.Stop()
if !out.HasDevice() {
	fmt.Println("no audio device: running silently")
}
```

`Start` can return `nil` on a machine with no audio device, such as a container: the clock runs and the renderer is called, but nothing is heard. Check `HasDevice()` before telling the user that sound is on. See [No audio device](../surfaces/#no-audio-device).

Or try the interactive CLI and `BoobaTerminal` demos right away:

```sh
task build
./dist/ntaudio play song.mid --sf2 testdata/soundfonts/YDP-GrandPiano-20160804.sf2 --trim-silence

# Or launch the interactive browser gallery:
task serve-wasm
```
