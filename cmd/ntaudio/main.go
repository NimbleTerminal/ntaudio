// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

// Command ntaudio provides CLI subcommands for offline MIDI-to-WAV rendering,
// live playback, microphone capture/monitoring, and OSC bridging/monitoring.
package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/inst/sf2"
	"nimbleterminal.dev/ntaudio/midi"
	"nimbleterminal.dev/ntaudio/output/offline"
)

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(2)
	}
	sub := os.Args[1]
	switch sub {
	case "render":
		if err := runRender(os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "ntaudio render: %v\n", err)
			os.Exit(1)
		}
	case "play":
		if err := runPlay(os.Args[2:], os.Stdout); err != nil {
			fmt.Fprintf(os.Stderr, "ntaudio play: %v\n", err)
			os.Exit(1)
		}
	case "osc-bridge":
		if err := runOSCBridge(os.Args[2:], os.Stdout); err != nil {
			fmt.Fprintf(os.Stderr, "ntaudio osc-bridge: %v\n", err)
			os.Exit(1)
		}
	case "osc-monitor":
		if err := runOSCMonitor(os.Args[2:], os.Stdout); err != nil {
			fmt.Fprintf(os.Stderr, "ntaudio osc-monitor: %v\n", err)
			os.Exit(1)
		}
	case "mic":
		if err := runMic(os.Args[2:], os.Stdout); err != nil {
			fmt.Fprintf(os.Stderr, "ntaudio mic: %v\n", err)
			os.Exit(1)
		}
	case "-h", "--help", "help":
		printUsage()
	default:
		fmt.Fprintf(os.Stderr, "ntaudio: unknown command %q\n\n", sub)
		printUsage()
		os.Exit(2)
	}
}

func printUsage() {
	fmt.Fprintf(os.Stderr, `Usage:
  ntaudio render      <song.mid> --sf2 <piano.sf2> -o <out.wav> [flags]
  ntaudio play        [<song.mid>] --sf2 <piano.sf2> [flags]
  ntaudio mic         [--list] [-o <out.wav>] [--monitor] [flags]
  ntaudio osc-bridge  [--udp 127.0.0.1:9000] [--ws 127.0.0.1:9080] [flags]
  ntaudio osc-monitor [--udp 127.0.0.1:9000] [--ws ws://...] [flags]

Flags for render:
  --sf2 <path>       Path to SoundFont 2 (.sf2) file (required)
  -o <path>          Output WAV path (required)
  --format <fmt>     WAV encoding: pcm16 (default) or float32
  --tail <dur>       Release/reverb tail appended past EndOfTrack (default 2s)
  --trim-silence     Strip leading timeline silence before the first note
  --polyphony <n>    Maximum synthesizer voice count (default 256)
  --no-fx            Disable built-in SoundFont reverb and chorus

Flags for play:
  --sf2 <path>       Path to SoundFont 2 (.sf2) file (required)
  --osc <addr>       Optional UDP OSC control listener (e.g. 127.0.0.1:9000)
  --osc-out <addr>   Optional UDP target for outbound OSC transport/meter mirror
  --allow-lan        Allow non-loopback bind on --osc
  --trim-silence     Strip leading timeline silence before the first note
  --start <dur>      Initial seek position (e.g. 10s)
  --loop             Loop entire song continuously
  --rate <float>     Initial playback rate multiplier [0.125..8.0] (default 1.0)
  --gain <float>     Master output gain [0.0..1.0] (default 1.0)
  --direct           Low-latency direct Go callback mode (trades GC immunity)
  --ahead <dur>      Initial render-ahead depth (default 20ms)
  --duration <dur>   Stop automatically after wall-clock duration
  --headless         Disable interactive terminal TUI

Flags for mic:
  --list             List available audio capture devices without opening hardware
  --device <id>      Capture device ID from --list (empty = system default)
  --rate <hz>        Capture sample rate in Hz (default 48000)
  --channels <1|2>   Capture channel count (default 1)
  -o <path>          Record captured audio to WAV file
  --format <fmt>     WAV encoding when -o is set: pcm16 (default) or float32
  --duration <dur>   Stop automatically after wall-clock duration (e.g. 5s)
  --monitor          Monitor live microphone input through speakers/headphones
  --gain <float>     Monitor output gain [0.0..1.0] (default 0.7)
  --synth            Use synthetic formant source (no hardware/permissions)
  --headless         Disable live terminal level meter
`)
}

func runRender(rawArgs []string) error {
	// Reorder positional song.mid so Go's standard flag package parses flags
	// whether placed before or after <song.mid>:
	//   ntaudio render song.mid --sf2 piano.sf2 -o out.wav
	reordered, positional := reorderFlagsFirst(rawArgs, map[string]bool{
		"-sf2": true, "--sf2": true,
		"-o": true, "--o": true,
		"-format": true, "--format": true,
		"-tail": true, "--tail": true,
		"-polyphony": true, "--polyphony": true,
	})

	fs := flag.NewFlagSet("render", flag.ContinueOnError)
	fs.Usage = printUsage
	sf2Path := fs.String("sf2", "", "Path to SoundFont 2 (.sf2) file")
	outPath := fs.String("o", "", "Output WAV file path")
	formatStr := fs.String("format", "pcm16", "WAV sample format: pcm16 or float32")
	tailDur := fs.Duration("tail", 2*time.Second, "Decay tail duration after EndOfTrack")
	trimSilence := fs.Bool("trim-silence", false, "Strip leading timeline silence before first note")
	polyphony := fs.Int("polyphony", sf2.DefaultMaxPolyphony, "Maximum synthesizer polyphony in voices")
	noFX := fs.Bool("no-fx", false, "Disable SoundFont reverb and chorus")

	if err := fs.Parse(reordered); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	positional = append(positional, fs.Args()...)
	if len(positional) != 1 {
		return errors.New("expected exactly one input <song.mid> path")
	}
	midiPath := positional[0]
	if *sf2Path == "" {
		return errors.New("missing required --sf2 <piano.sf2> flag")
	}
	if *outPath == "" {
		return errors.New("missing required -o <out.wav> flag")
	}

	var wavFmt offline.WAVFormat
	switch strings.ToLower(*formatStr) {
	case "pcm16", "s16", "16":
		wavFmt = offline.WAVPCM16
	case "float32", "f32", "float":
		wavFmt = offline.WAVFloat32
	default:
		return fmt.Errorf("unsupported --format %q (use pcm16 or float32)", *formatStr)
	}

	tStart := time.Now()

	midiFile, err := os.Open(midiPath)
	if err != nil {
		return fmt.Errorf("open MIDI: %w", err)
	}
	song, err := midi.Read(midiFile)
	_ = midiFile.Close()
	if err != nil {
		return fmt.Errorf("parse MIDI: %w", err)
	}
	if *trimSilence {
		song = song.WithoutLeadingSilence()
	}

	sfFile, err := os.Open(*sf2Path)
	if err != nil {
		return fmt.Errorf("open SF2: %w", err)
	}
	st, err := sfFile.Stat()
	if err != nil {
		_ = sfFile.Close()
		return fmt.Errorf("stat SF2: %w", err)
	}
	font, err := sf2.ReadSoundFontAt(sfFile, st.Size())
	_ = sfFile.Close()
	if err != nil {
		return fmt.Errorf("parse SF2: %w", err)
	}

	synthCfg := sf2.SynthConfig{
		SampleRate:            ntaudio.SampleRate,
		MaxPolyphony:          *polyphony,
		EnableReverbAndChorus: !*noFX,
	}
	synth, err := sf2.NewSynth(font, synthCfg)
	if err != nil {
		return fmt.Errorf("init synth: %w", err)
	}

	var outFile *os.File
	var tmpOut string
	if destStat, statErr := os.Stat(*outPath); statErr == nil && !destStat.Mode().IsRegular() {
		// Character/FIFO/device target such as -o /dev/null: write directly without rename.
		outFile, err = os.OpenFile(*outPath, os.O_WRONLY|os.O_TRUNC, 0o666)
		if err != nil {
			return fmt.Errorf("open output WAV: %w", err)
		}
	} else {
		outFile, err = os.CreateTemp(filepath.Dir(*outPath), ".ntaudio-*.wav.tmp")
		if err != nil {
			return fmt.Errorf("create output WAV: %w", err)
		}
		tmpOut = outFile.Name()
	}
	bw := bufio.NewWriterSize(outFile, 256<<10)

	noTail := *tailDur <= 0
	stats, renderErr := offline.RenderSongToWAV(bw, song, synth, offline.RenderOptions{
		SampleRate:  ntaudio.SampleRate,
		BlockFrames: 256,
		Tail:        *tailDur,
		NoTail:      noTail,
		Format:      wavFmt,
	})
	flushErr := bw.Flush()
	closeErr := outFile.Close()
	cleanupTmp := func() {
		if tmpOut != "" {
			_ = os.Remove(tmpOut)
		}
	}
	if renderErr != nil {
		cleanupTmp()
		return renderErr
	}
	if flushErr != nil {
		cleanupTmp()
		return flushErr
	}
	if closeErr != nil {
		cleanupTmp()
		return closeErr
	}
	if tmpOut != "" {
		_ = os.Chmod(tmpOut, 0o644)
		if err := os.Rename(tmpOut, *outPath); err != nil {
			cleanupTmp()
			return err
		}
	}

	elapsed := time.Since(tStart)
	speedup := 0.0
	if elapsed > 0 {
		speedup = stats.Duration.Seconds() / elapsed.Seconds()
	}
	fmt.Printf("rendered %s -> %s\n", midiPath, *outPath)
	fmt.Printf("  duration: %s (%d frames @ %d Hz) | peak: %s | RMS: %s | clipped: %d | elapsed: %s (%.1fx realtime)\n",
		stats.Duration.Round(time.Millisecond),
		stats.FramesRendered,
		stats.SampleRate,
		formatDBFS(stats.Peak),
		formatDBFS(stats.RMS),
		stats.ClippedSamples,
		elapsed.Round(time.Millisecond),
		speedup,
	)
	return nil
}

func formatDBFS(amp float64) string {
	if amp <= 1e-9 {
		return "-inf dBFS"
	}
	return fmt.Sprintf("%.2f dBFS", 20.0*math.Log10(amp))
}

func reorderFlagsFirst(args []string, valueFlags map[string]bool) (flags, positional []string) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if strings.HasPrefix(a, "-") && a != "-" {
			flags = append(flags, a)
			if !strings.Contains(a, "=") && valueFlags[a] && i+1 < len(args) {
				i++
				flags = append(flags, args[i])
			}
		} else {
			positional = append(positional, a)
		}
	}
	return flags, positional
}
