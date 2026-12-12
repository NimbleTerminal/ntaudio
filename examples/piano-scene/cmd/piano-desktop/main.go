// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

// Command piano-desktop runs the Phase 4 3D Spatial Piano Acceptance Demo on
// native desktop (output/miniaudio + osc/udp + engine/spatial + scene taps).
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/examples/piano-scene/scene"
	"nimbleterminal.dev/ntaudio/inst/sf2"
	"nimbleterminal.dev/ntaudio/midi"
	"nimbleterminal.dev/ntaudio/osc/udp"
	"nimbleterminal.dev/ntaudio/output"
	"nimbleterminal.dev/ntaudio/output/miniaudio"
)

// DesktopDemoReport summarizes a completed desktop 3D piano demo run.
type DesktopDemoReport struct {
	Song              string  `json:"song"`
	SoundFont         string  `json:"soundFont"`
	DisplayHz         int     `json:"displayHz"`
	ElapsedSeconds    float64 `json:"elapsedSeconds"`
	PlayedFrames      uint64  `json:"playedFrames"`
	Underruns         uint64  `json:"underruns"`
	EventsSynced      uint64  `json:"eventsSynced"`
	MaxSyncErrorMs    float64 `json:"maxSyncErrorMs"`
	SawRightDominance bool    `json:"sawRightDominance"`
	SawLeftDominance  bool    `json:"sawLeftDominance"`
	OSCPackets        uint64  `json:"oscPackets"`
	EmitterGain       float32 `json:"emitterGain"`
}

func main() {
	var stdin io.Reader
	if st, err := os.Stdin.Stat(); err == nil && (st.Mode()&os.ModeCharDevice) != 0 {
		stdin = os.Stdin
	}
	if err := runWithStdin(os.Args[1:], stdin, os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "piano-desktop: %v\n", err)
		os.Exit(1)
	}
}

func run(rawArgs []string, stdout io.Writer) error {
	return runWithStdin(rawArgs, nil, stdout)
}

func runWithStdin(rawArgs []string, stdin io.Reader, stdout io.Writer) error {
	fs := flag.NewFlagSet("piano-desktop", flag.ContinueOnError)
	midiPath := fs.String("midi", "", "Path to MIDI file (.mid)")
	sf2Path := fs.String("sf2", "", "Path to SoundFont 2 (.sf2)")
	oscAddr := fs.String("osc", "", "Optional UDP OSC listen address (e.g. 127.0.0.1:9000)")
	allowLAN := fs.Bool("allow-lan", false, "Allow non-loopback bind on --osc")
	trimSilence := fs.Bool("trim-silence", true, "Trim leading DAW bar silence before first note")
	autoOrbit := fs.Bool("auto-orbit", true, "Continuously walk/orbit listener around the 3D piano")
	noAutoplay := fs.Bool("no-autoplay", false, "Start stopped (awaiting OSC /transport/play)")
	fps := fs.Int("fps", 60, "Visual frame rate in Hz (60 or 90)")
	runDur := fs.Duration("duration", 0, "Optional wall-clock limit (0 runs through full recording)")
	nullBackend := fs.Bool("null", false, "Use miniaudio null timer backend (headless/CI)")
	headless := fs.Bool("headless", false, "Disable ANSI terminal keyboard rendering")
	jsonOut := fs.Bool("json", false, "Print JSON DesktopDemoReport on exit")

	if err := fs.Parse(rawArgs); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if *midiPath == "" || *sf2Path == "" {
		return errors.New("both --midi <song.mid> and --sf2 <piano.sf2> are required")
	}
	if *fps <= 0 {
		*fps = 60
	} else if *fps > 1000 {
		*fps = 1000
	}

	mf, err := os.Open(*midiPath)
	if err != nil {
		return err
	}
	song, err := midi.Read(mf)
	_ = mf.Close()
	if err != nil {
		return err
	}
	if *trimSilence {
		song = song.WithoutLeadingSilence()
	}

	sfFile, err := os.Open(*sf2Path)
	if err != nil {
		return err
	}
	st, err := sfFile.Stat()
	if err != nil {
		_ = sfFile.Close()
		return err
	}
	font, err := sf2.ReadSoundFontAt(sfFile, st.Size())
	_ = sfFile.Close()
	if err != nil {
		return err
	}

	sess, err := scene.NewSession(scene.Config{
		Song:         song,
		Font:         font,
		MaxPolyphony: sf2.DefaultMaxPolyphony,
	})
	if err != nil {
		return err
	}

	out := miniaudio.NewWithOptions(miniaudio.Options{NullBackend: *nullBackend})
	if err := out.Start(sess.Engine(), output.Config{
		SampleRate:   ntaudio.SampleRate,
		PeriodFrames: 256,
	}); err != nil {
		return err
	}
	sess.BindClock(out.Clock())

	var oscSrv *udp.Server
	if *oscAddr != "" {
		srv, err := udp.Listen(udp.Config{
			Addr:     *oscAddr,
			AllowLAN: *allowLAN,
			Router:   sess.Router(),
		})
		if err != nil {
			_ = out.Stop()
			return err
		}
		oscSrv = srv
	}

	if !*noAutoplay {
		sess.Sequencer().Play()
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	var deadline <-chan time.Time
	if *runDur > 0 {
		tm := time.NewTimer(*runDur)
		defer tm.Stop()
		deadline = tm.C
	}

	var keyCh <-chan byte
	if stdin != nil && (stdin != os.Stdin || (!*headless && !*jsonOut)) {
		if f, ok := stdin.(*os.File); ok && f == os.Stdin {
			restoreTTY := enableTerminalCBreak(f)
			defer restoreTTY()
		}
		ch := make(chan byte, 64)
		keyCh = ch
		go func() {
			var b [1]byte
			for {
				n, rerr := stdin.Read(b[:])
				if n > 0 {
					select {
					case ch <- b[0]:
					default:
					}
				}
				if rerr != nil {
					close(ch)
					return
				}
			}
		}()
	}

	frameInterval := max(time.Second/time.Duration(*fps), time.Millisecond)
	ticker := time.NewTicker(frameInterval)
	defer ticker.Stop()

	tStart := time.Now()
	var latest scene.VisualSnapshot
	var sawRight, sawLeft bool
	songDur := song.Duration()

loop:
	for {
		select {
		case <-sigCh:
			break loop
		case <-deadline:
			break loop
		case key, ok := <-keyCh:
			if !ok {
				keyCh = nil
				continue
			}
			switch key {
			case 'w', 'W':
				*autoOrbit = false
				sess.WalkAndTurn(+0.35, 0, 0)
			case 's', 'S':
				*autoOrbit = false
				sess.WalkAndTurn(-0.35, 0, 0)
			case 'a', 'A':
				*autoOrbit = false
				sess.WalkAndTurn(0, -0.35, 0)
			case 'd', 'D':
				*autoOrbit = false
				sess.WalkAndTurn(0, +0.35, 0)
			case 'q', 'Q':
				*autoOrbit = false
				sess.WalkAndTurn(0, 0, -10.0)
			case 'e', 'E':
				*autoOrbit = false
				sess.WalkAndTurn(0, 0, +10.0)
			case ' ':
				if sess.Sequencer().Transport().Snapshot().Playing {
					sess.Sequencer().Stop()
				} else {
					sess.Sequencer().Play()
				}
			case 'x', 'X', 0x03:
				break loop
			}
		case <-ticker.C:
			if *autoOrbit {
				el := time.Since(tStart).Seconds()
				// Sweep head/walk angle smoothly left and right so spatial pan flips audibly:
				yaw := -55.0
				if int(el*2.5)%2 == 1 {
					yaw = +55.0
				}
				sess.OrbitListener(el*28.0, 2.6, yaw)
			}
			latest = sess.StepFrame(out.Clock())
			if latest.PeakR > latest.PeakL*1.35 && latest.PeakR > 0.003 {
				sawRight = true
			}
			if latest.PeakL > latest.PeakR*1.35 && latest.PeakL > 0.003 {
				sawLeft = true
			}
			if !*headless && !*jsonOut {
				fmt.Fprint(stdout, scene.RenderASCIIKeyboard(latest))
			}
			if *runDur <= 0 && !*noAutoplay && !latest.Playing && latest.PositionSec >= songDur.Seconds() && songDur > 0 {
				break loop
			}
		}
	}

	var oscRx uint64
	if oscSrv != nil {
		oscRx = oscSrv.Stats().PacketsReceived
		_ = oscSrv.Close()
	}
	stats := out.Stats()
	_ = out.Stop()

	rep := DesktopDemoReport{
		Song:              filepath.Base(*midiPath),
		SoundFont:         filepath.Base(*sf2Path),
		DisplayHz:         *fps,
		ElapsedSeconds:    time.Since(tStart).Seconds(),
		PlayedFrames:      stats.PlayedFrames,
		Underruns:         stats.Underruns,
		EventsSynced:      latest.EventsSynced,
		MaxSyncErrorMs:    latest.MaxSyncErrorMs,
		SawRightDominance: sawRight,
		SawLeftDominance:  sawLeft,
		OSCPackets:        oscRx,
		EmitterGain:       latest.EmitterGain,
	}
	if *jsonOut {
		b, _ := json.MarshalIndent(rep, "", "  ")
		fmt.Fprintln(stdout, string(b))
	}
	return nil
}

func enableTerminalCBreak(tty *os.File) func() {
	if runtime.GOOS == "windows" {
		return func() {}
	}
	sttyFlag := "-F"
	if runtime.GOOS == "darwin" {
		sttyFlag = "-f"
	}
	saveCmd := exec.Command("stty", sttyFlag, "/dev/tty", "-g")
	savedBytes, err := saveCmd.Output()
	if err != nil {
		return func() {}
	}
	saved := strings.TrimSpace(string(savedBytes))
	rawCmd := exec.Command("stty", sttyFlag, "/dev/tty", "cbreak", "-echo")
	rawCmd.Stdin = tty
	if err := rawCmd.Run(); err != nil {
		return func() {}
	}
	return func() {
		if saved != "" {
			restoreCmd := exec.Command("stty", sttyFlag, "/dev/tty", saved)
			restoreCmd.Stdin = tty
			_ = restoreCmd.Run()
		}
	}
}
