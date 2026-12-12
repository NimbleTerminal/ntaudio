// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/inst/sf2"
	"nimbleterminal.dev/ntaudio/midi"
	"nimbleterminal.dev/ntaudio/osc"
	"nimbleterminal.dev/ntaudio/osc/udp"
	"nimbleterminal.dev/ntaudio/output"
	"nimbleterminal.dev/ntaudio/output/miniaudio"
	"nimbleterminal.dev/ntaudio/output/offline"
	"nimbleterminal.dev/ntaudio/seq"
)

// meteredSongRenderer wraps *offline.SongRenderer with lock-free atomic peak/RMS
// metering and output gain scaling with zero render-path allocations.
type meteredSongRenderer struct {
	inner     *offline.SongRenderer
	gainBits  atomic.Uint32
	peakLBits atomic.Uint32
	peakRBits atomic.Uint32
	rmsLBits  atomic.Uint32
	rmsRBits  atomic.Uint32
}

func newMeteredSongRenderer(inner *offline.SongRenderer, gain float32) *meteredSongRenderer {
	if math.IsNaN(float64(gain)) || gain < 0 {
		gain = 0
	} else if gain > 1 {
		gain = 1
	}
	m := &meteredSongRenderer{inner: inner}
	m.gainBits.Store(math.Float32bits(gain))
	return m
}

func (m *meteredSongRenderer) SampleRate() int { return m.inner.SampleRate() }
func (m *meteredSongRenderer) ResetSession()   { m.inner.ResetSession() }

func (m *meteredSongRenderer) Render(start uint64, left, right []float32) {
	m.inner.Render(start, left, right)
	n := len(left)
	if len(right) < n {
		n = len(right)
	}
	if n == 0 {
		return
	}
	var pL, pR float32
	var sumL, sumR float64
	g := math.Float32frombits(m.gainBits.Load())
	if math.IsNaN(float64(g)) || g < 0 {
		g = 0
	}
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
	rmsL := float32(math.Sqrt(sumL / float64(n)))
	rmsR := float32(math.Sqrt(sumR / float64(n)))
	m.peakLBits.Store(math.Float32bits(pL))
	m.peakRBits.Store(math.Float32bits(pR))
	m.rmsLBits.Store(math.Float32bits(rmsL))
	m.rmsRBits.Store(math.Float32bits(rmsR))
}

func (m *meteredSongRenderer) RenderStream(id ntaudio.StreamID, start uint64, mono []float32) {
	m.inner.RenderStream(id, start, mono)
}

func (m *meteredSongRenderer) levels() (peakL, peakR, rmsL, rmsR float32) {
	return math.Float32frombits(m.peakLBits.Load()),
		math.Float32frombits(m.peakRBits.Load()),
		math.Float32frombits(m.rmsLBits.Load()),
		math.Float32frombits(m.rmsRBits.Load())
}

// PlayReport summarizes a completed `ntaudio play` session (printed as JSON when --json is set).
type PlayReport struct {
	Song             string  `json:"song"`
	SoundFont        string  `json:"soundFont"`
	Backend          string  `json:"backend"`
	Mode             string  `json:"mode"`
	DeviceSampleRate int     `json:"deviceSampleRate"`
	PeriodFrames     int     `json:"periodFrames"`
	ElapsedSeconds   float64 `json:"elapsedSeconds"`
	PlayedFrames     uint64  `json:"playedFrames"`
	Callbacks        uint64  `json:"callbacks"`
	Underruns        uint64  `json:"underruns"`
	PeakSample       float32 `json:"peakSample"`
	OSCPackets       uint64  `json:"oscPackets,omitempty"`
	RenderAheadMs    float64 `json:"renderAheadMs"`
	TotalLatencyMs   float64 `json:"totalLatencyMs"`
	MaxCallbackUs    float64 `json:"maxCallbackUs"`
	DeviceRestarts   uint64  `json:"deviceRestarts"`
	GCCycles         uint32  `json:"gcCycles"`
	MaxGCPauseUs     float64 `json:"maxGcPauseUs"`
}

func runPlay(rawArgs []string, stdout io.Writer) error {
	reordered, positional := reorderFlagsFirst(rawArgs, map[string]bool{
		"-sf2": true, "--sf2": true,
		"-osc": true, "--osc": true,
		"-osc-out": true, "--osc-out": true,
		"-start": true, "--start": true,
		"-duration": true, "--duration": true,
		"-ahead": true, "--ahead": true,
		"-period": true, "--period": true,
		"-polyphony": true, "--polyphony": true,
		"-rate": true, "--rate": true,
		"-gain": true, "--gain": true,
	})

	fs := flag.NewFlagSet("play", flag.ContinueOnError)
	fs.Usage = printUsage
	sf2Path := fs.String("sf2", "", "Path to SoundFont 2 (.sf2) file")
	oscAddr := fs.String("osc", "", "Optional UDP OSC control listen address (e.g. 127.0.0.1:9000)")
	oscOutAddr := fs.String("osc-out", "", "Optional UDP OSC mirror destination (e.g. 127.0.0.1:9001)")
	allowLAN := fs.Bool("allow-lan", false, "Allow non-loopback bind on --osc")
	noAutoplay := fs.Bool("no-autoplay", false, "Start stopped (awaiting interactive or OSC /transport/play)")
	trimSilence := fs.Bool("trim-silence", false, "Strip leading timeline silence before first note")
	startPos := fs.Duration("start", 0, "Initial seek position")
	maxRunDur := fs.Duration("duration", 0, "Optional wall-clock run limit (0 plays until finished or quit)")
	loopFlag := fs.Bool("loop", false, "Loop entire song continuously")
	rateFlag := fs.Float64("rate", 1.0, "Initial playback rate multiplier [0.125..8.0]")
	gainFlag := fs.Float64("gain", 1.0, "Master output gain [0.0..1.0]")
	aheadDur := fs.Duration("ahead", 0, "Initial render-ahead depth (0 uses surface default 20ms)")
	periodFrames := fs.Int("period", 256, "Preferred device callback period in frames")
	polyphony := fs.Int("polyphony", sf2.DefaultMaxPolyphony, "Maximum synthesizer polyphony in voices")
	noFX := fs.Bool("no-fx", false, "Disable SoundFont reverb and chorus")
	directMode := fs.Bool("direct", false, "Opt-in low-latency direct Go callback mode (trades GC immunity)")
	nullBackend := fs.Bool("null", false, "Use miniaudio null timer backend (headless/CI)")
	headless := fs.Bool("headless", false, "Disable interactive terminal TUI")
	gcStress := fs.Bool("gc-stress", false, "Run background heap + runtime.GC() stress goroutines (for soak testing)")
	jsonOut := fs.Bool("json", false, "Emit JSON PlayReport summary on exit")

	if err := fs.Parse(reordered); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	positional = append(positional, fs.Args()...)
	if len(positional) > 1 || (len(positional) == 0 && *oscAddr == "") {
		return errors.New("expected <song.mid> path (or --osc <addr> for live OSC-driven synthesis)")
	}
	if *sf2Path == "" {
		return errors.New("missing required --sf2 <piano.sf2> flag")
	}

	var midiPath string
	var song *midi.File
	if len(positional) == 1 {
		midiPath = positional[0]
		midiFile, err := os.Open(midiPath)
		if err != nil {
			return fmt.Errorf("open MIDI: %w", err)
		}
		song, err = midi.Read(midiFile)
		_ = midiFile.Close()
		if err != nil {
			return fmt.Errorf("parse MIDI: %w", err)
		}
		if *trimSilence {
			song = song.WithoutLeadingSilence()
		}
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

	synth, err := sf2.NewSynth(font, sf2.SynthConfig{
		SampleRate:            ntaudio.SampleRate,
		MaxPolyphony:          *polyphony,
		EnableReverbAndChorus: !*noFX,
	})
	if err != nil {
		return fmt.Errorf("init synth: %w", err)
	}

	var songDur time.Duration
	if song != nil {
		songDur = song.Duration()
	}

	sr := offline.NewSongRenderer(song, synth, seq.Config{SampleRate: ntaudio.SampleRate})
	sq := sr.Sequencer()
	if *rateFlag != 1.0 {
		sq.SetRate(*rateFlag)
	}
	if *loopFlag && songDur >= ntaudio.MinLoopDuration {
		sq.SetLoop(0, songDur, true)
	}
	if *startPos > 0 {
		sq.Seek(*startPos)
	}
	if song != nil && !*noAutoplay {
		sq.Play()
	}

	metered := newMeteredSongRenderer(sr, float32(*gainFlag))
	out := miniaudio.NewWithOptions(miniaudio.Options{NullBackend: *nullBackend})

	var oscSrv *udp.Server
	var oscMirror *osc.Mirror
	var oscOutCli *udp.Client
	if *oscOutAddr != "" {
		cli, err := udp.Dial(*oscOutAddr)
		if err != nil {
			return fmt.Errorf("dial --osc-out: %w", err)
		}
		oscOutCli = cli
		defer oscOutCli.Close()
		oscMirror = osc.NewMirror(oscOutCli)
	}

	var msBefore runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&msBefore)

	var gcStop atomic.Bool
	var gcWG sync.WaitGroup
	if *gcStress {
		startPlayGCStress(&gcStop, &gcWG)
	}

	tStart := time.Now()
	if err := out.Start(metered, output.Config{
		SampleRate:   ntaudio.SampleRate,
		PeriodFrames: *periodFrames,
		RenderAhead:  *aheadDur,
		Direct:       *directMode,
	}); err != nil {
		gcStop.Store(true)
		gcWG.Wait()
		return err
	}

	if *oscAddr != "" {
		router := osc.NewRouter(osc.RouterConfig{
			Clock:     out.Clock(),
			Transport: sq,
		})
		router.RegisterInstrument("piano", 0)
		router.RegisterEmitter("piano", 0, nil, func(g float32) {
			if g < 0 {
				g = 0
			} else if g > 1 {
				g = 1
			}
			metered.gainBits.Store(math.Float32bits(g))
		})
		sr.AttachProducer(router.Events())

		srv, err := udp.Listen(udp.Config{
			Addr:     *oscAddr,
			AllowLAN: *allowLAN,
			Router:   router,
		})
		if err != nil {
			_ = out.Stop()
			gcStop.Store(true)
			gcWG.Wait()
			return fmt.Errorf("listen --osc: %w", err)
		}
		oscSrv = srv
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	quitCh := make(chan struct{})
	useTUI := !*headless && !*jsonOut && isTerminal(os.Stdin) && isTerminal(os.Stdout)
	var restoreTerm func()
	if useTUI {
		var ok bool
		restoreTerm, ok = enableRawMode(os.Stdin)
		if !ok {
			useTUI = false
		} else {
			defer restoreTerm()
			// Hide cursor:
			fmt.Fprint(stdout, "\x1b[?25l")
			defer fmt.Fprint(stdout, "\x1b[?25h\n")
			go readPlayKeys(sq, out.Clock(), songDur, quitCh)
		}
	}

	var deadline <-chan time.Time
	if *maxRunDur > 0 {
		timer := time.NewTimer(*maxRunDur)
		defer timer.Stop()
		deadline = timer.C
	}

	uiTicker := time.NewTicker(33 * time.Millisecond)
	defer uiTicker.Stop()

	tailWaitStart := time.Time{}
	songBase := "(live)"
	if midiPath != "" {
		songBase = filepath.Base(midiPath)
	}
	sfBase := filepath.Base(*sf2Path)
	var sessionPeak float32

loop:
	for {
		select {
		case <-sigCh:
			break loop
		case <-quitCh:
			break loop
		case <-deadline:
			break loop
		case <-uiTicker.C:
			clkSnap := out.Clock().Snapshot()
			trSnap := sq.Transport().Snapshot()
			pos := trSnap.PositionAtFrame(clkSnap.AudibleFrame)
			pL, pR, rL, rR := metered.levels()
			if pL > sessionPeak {
				sessionPeak = pL
			}
			if pR > sessionPeak {
				sessionPeak = pR
			}
			if oscMirror != nil {
				_ = oscMirror.SendTransport(trSnap.Playing, pos, trSnap.Rate)
				_ = oscMirror.SendMeters(pL, pR, rL, rR)
			}
			if useTUI {
				renderPlayTUI(stdout, songBase, sfBase, songDur, pos, trSnap, clkSnap, out.Stats(), metered)
			}
			// Auto-exit 1.2s after song finishes when not looping and no explicit --duration or --osc:
			if *maxRunDur <= 0 && *oscAddr == "" && !trSnap.LoopEnabled && !trSnap.Playing && pos >= songDur && songDur > 0 {
				if tailWaitStart.IsZero() {
					tailWaitStart = time.Now()
				} else if time.Since(tailWaitStart) >= 1200*time.Millisecond {
					break loop
				}
			} else {
				tailWaitStart = time.Time{}
			}
		}
	}

	var oscRx uint64
	if oscSrv != nil {
		oscRx = oscSrv.Stats().PacketsReceived
		_ = oscSrv.Close()
	}

	gcStop.Store(true)
	gcWG.Wait()

	finalStats := out.Stats()
	finalClk := out.Clock().Snapshot()
	if pL, pR, _, _ := metered.levels(); max(pL, pR) > sessionPeak {
		sessionPeak = max(pL, pR)
	}
	_ = out.Stop()
	elapsed := time.Since(tStart)

	var msAfter runtime.MemStats
	runtime.ReadMemStats(&msAfter)
	numGC, maxPauseUs := summarizeGCStats(&msBefore, &msAfter)

	mode := "ring"
	if *directMode {
		mode = "direct"
	}
	rep := PlayReport{
		Song:             songBase,
		SoundFont:        sfBase,
		Backend:          finalStats.Backend,
		Mode:             mode,
		DeviceSampleRate: finalStats.DeviceSampleRate,
		PeriodFrames:     finalStats.PeriodFrames,
		ElapsedSeconds:   elapsed.Seconds(),
		PlayedFrames:     finalStats.PlayedFrames,
		Callbacks:        finalStats.Callbacks,
		Underruns:        finalStats.Underruns,
		PeakSample:       sessionPeak,
		OSCPackets:       oscRx,
		RenderAheadMs:    ntaudio.FramesToDuration(finalClk.RenderAheadFrames, finalClk.SampleRate).Seconds() * 1000.0,
		TotalLatencyMs:   finalClk.LatencyDuration().Seconds() * 1000.0,
		MaxCallbackUs:    float64(finalStats.MaxCallbackDuration.Nanoseconds()) / 1000.0,
		DeviceRestarts:   finalStats.DeviceRestarts,
		GCCycles:         numGC,
		MaxGCPauseUs:     maxPauseUs,
	}

	if *jsonOut {
		enc, _ := json.MarshalIndent(rep, "", "  ")
		fmt.Fprintln(stdout, string(enc))
	} else if !useTUI {
		fmt.Fprintf(stdout, "played %s (%s, %s mode): %.2fs | frames=%d | callbacks=%d | underruns=%d | ahead=%.1fms | maxCb=%.1fus | gc=%d (maxPause=%.1fus)\n",
			rep.Song, rep.Backend, rep.Mode, rep.ElapsedSeconds, rep.PlayedFrames, rep.Callbacks,
			rep.Underruns, rep.RenderAheadMs, rep.MaxCallbackUs, rep.GCCycles, rep.MaxGCPauseUs)
	}
	return nil
}

func seekTargetForDelta(tr ntaudio.TransportSnapshot, clk ntaudio.Clock, dur, delta time.Duration) time.Duration {
	audibleFrame := tr.AnchorFrame
	if clk != nil {
		audibleFrame = clk.AudibleFrame()
	}
	target := tr.PositionAtFrame(audibleFrame) + delta
	if target < 0 {
		target = 0
	}
	if dur > 0 && target > dur {
		target = dur
	}
	return target
}

func readPlayKeys(sq *seq.Sequencer, clk ntaudio.Clock, dur time.Duration, quitCh chan<- struct{}) {
	readPlayKeysFrom(os.Stdin, 25*time.Millisecond, sq, clk, dur, quitCh)
}

func readPlayKeysFrom(
	in io.Reader,
	escTimeout time.Duration,
	sq *seq.Sequencer,
	clk ntaudio.Clock,
	dur time.Duration,
	quitCh chan<- struct{},
) {
	type readChunk struct {
		data []byte
		err  error
	}
	ch := make(chan readChunk, 8)
	go func() {
		var raw [64]byte
		for {
			n, err := in.Read(raw[:])
			if n > 0 {
				cp := make([]byte, n)
				copy(cp, raw[:n])
				ch <- readChunk{data: cp, err: err}
			}
			if err != nil || n == 0 {
				if n == 0 {
					ch <- readChunk{err: err}
				}
				close(ch)
				return
			}
		}
	}()

	var buf []byte
	eof := false

	pullMore := func(timeout time.Duration) bool {
		if eof {
			return false
		}
		if timeout <= 0 {
			rc, ok := <-ch
			if !ok {
				eof = true
				return false
			}
			buf = append(buf, rc.data...)
			if rc.err != nil || len(rc.data) == 0 {
				eof = true
			}
			return len(rc.data) > 0
		}
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		select {
		case rc, ok := <-ch:
			if !ok {
				eof = true
				return false
			}
			buf = append(buf, rc.data...)
			if rc.err != nil || len(rc.data) == 0 {
				eof = true
			}
			return len(rc.data) > 0
		case <-timer.C:
			return false
		}
	}

	for {
		if len(buf) == 0 && !pullMore(0) {
			close(quitCh)
			return
		}
		b := buf[0]
		buf = buf[1:]

		if b == 0x1b {
			if len(buf) == 0 && !pullMore(escTimeout) {
				// Bare Escape key with no follow-up bytes within escTimeout -> quit:
				close(quitCh)
				return
			}
			next := buf[0]
			buf = buf[1:]
			switch next {
			case '[':
				// ANSI CSI sequence: \x1b [ <0x20..0x3F params>* <0x40..0x7E final>
				var params []byte
				var final byte
				for {
					if len(buf) == 0 && !pullMore(escTimeout) {
						break
					}
					c := buf[0]
					buf = buf[1:]
					if c >= 0x40 && c <= 0x7E {
						final = c
						break
					}
					params = append(params, c)
				}
				if len(params) == 0 {
					tr := sq.Transport().Snapshot()
					switch final {
					case 'D': // Left arrow: -5s
						sq.Seek(seekTargetForDelta(tr, clk, dur, -5*time.Second))
					case 'C': // Right arrow: +5s
						sq.Seek(seekTargetForDelta(tr, clk, dur, 5*time.Second))
					}
				}
			case 'O':
				// SS3 function-key sequence (F1-F4 / keypad): \x1b O <final>
				if len(buf) > 0 || pullMore(escTimeout) {
					buf = buf[1:]
				}
			default:
				// Alt+key chord (\x1b <char>): ignore without quitting.
			}
			continue
		}

		tr := sq.Transport().Snapshot()
		switch b {
		case 'q', 'Q', 0x03, 0x04:
			close(quitCh)
			return
		case ' ':
			if tr.Playing {
				sq.Stop()
			} else {
				sq.Play()
			}
		case '0', 'r', 'R':
			sq.Seek(0)
		case 'h':
			sq.Seek(seekTargetForDelta(tr, clk, dur, -5*time.Second))
		case 'l':
			sq.Seek(seekTargetForDelta(tr, clk, dur, 5*time.Second))
		case 'o', 'O':
			if dur >= ntaudio.MinLoopDuration {
				sq.SetLoop(0, dur, !tr.LoopEnabled)
			}
		case '[':
			sq.SetRate(tr.Rate - 0.1)
		case ']':
			sq.SetRate(tr.Rate + 0.1)
		case '1':
			sq.SetRate(1.0)
		}
	}
}

func renderPlayTUI(
	w io.Writer,
	songName, sfName string,
	dur, pos time.Duration,
	tr ntaudio.TransportSnapshot,
	clk ntaudio.ClockSnapshot,
	st miniaudio.Stats,
	metered *meteredSongRenderer,
) {
	status := "PAUSED "
	if tr.Playing {
		status = "PLAYING"
	}
	loopStr := "off"
	if tr.LoopEnabled {
		loopStr = "on "
	}
	modeStr := "Ring"
	if st.Direct {
		modeStr = "Direct"
	}

	const barWidth = 36
	frac := 0.0
	if dur > 0 {
		frac = float64(pos) / float64(dur)
		if frac < 0 {
			frac = 0
		} else if frac > 1 {
			frac = 1
		}
	}
	filled := int(math.Round(frac * barWidth))
	progBar := strings.Repeat("█", filled) + strings.Repeat("░", barWidth-filled)

	pL, pR, rL, rR := metered.levels()
	meterL := renderMeterBar(pL, 24)
	meterR := renderMeterBar(pR, 24)

	aheadMs := ntaudio.FramesToDuration(clk.RenderAheadFrames, clk.SampleRate).Seconds() * 1000.0
	totalLatMs := clk.LatencyDuration().Seconds() * 1000.0

	var b strings.Builder
	b.WriteString("\x1b[H\x1b[J")
	fmt.Fprintf(&b, "ntaudio play  │  %s  │  SF2: %s\r\n", songName, sfName)
	fmt.Fprintf(&b, "Backend: %-10s (%s, %d Hz, period %d)  │  Ahead: %4.1f ms  │  Latency: %4.1f ms  │  Underruns: %d\r\n\r\n",
		st.Backend, modeStr, st.DeviceSampleRate, st.PeriodFrames, aheadMs, totalLatMs, st.Underruns)
	fmt.Fprintf(&b, "  [%s]  %s  %s / %s   Rate: %.2fx   Loop: %s\r\n\r\n",
		status, progBar, formatMMSS(pos), formatMMSS(dur), tr.Rate, loopStr)
	fmt.Fprintf(&b, "  L  [%s]  Peak %7s  RMS %7s\r\n", meterL, formatDBFS(float64(pL)), formatDBFS(float64(rL)))
	fmt.Fprintf(&b, "  R  [%s]  Peak %7s  RMS %7s\r\n\r\n", meterR, formatDBFS(float64(pR)), formatDBFS(float64(rR)))
	b.WriteString("  Controls: [Space] Play/Pause  [←/→] Seek ±5s  [0] Restart  [o] Loop  [[/]] Rate  [1] 1.0x  [q] Quit\r\n")
	_, _ = io.WriteString(w, b.String())
}

func renderMeterBar(amp float32, width int) string {
	if amp <= 1e-5 {
		return strings.Repeat("·", width)
	}
	db := 20.0 * math.Log10(float64(amp))
	// Map [-60 dBFS .. 0 dBFS] -> [0 .. width]:
	norm := (db + 60.0) / 60.0
	if norm < 0 {
		norm = 0
	} else if norm > 1 {
		norm = 1
	}
	n := int(math.Round(norm * float64(width)))
	return strings.Repeat("▮", n) + strings.Repeat("·", width-n)
}

func formatMMSS(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	ms := d.Milliseconds()
	mins := ms / 60000
	secs := (ms % 60000) / 1000
	tenths := (ms % 1000) / 100
	return fmt.Sprintf("%02d:%02d.%d", mins, secs, tenths)
}

type stressHeapNode struct {
	next    *stressHeapNode
	payload [96]byte
}

func startPlayGCStress(stop *atomic.Bool, wg *sync.WaitGroup) {
	// Pre-populate a ~60 MiB pointer-rich live graph mimicking NT tile/DOM/scene state,
	// then run 4 worker goroutines allocating + forcing runtime.GC() every 25 ms.
	var anchor *stressHeapNode
	for i := 0; i < 500_000; i++ {
		anchor = &stressHeapNode{next: anchor}
	}
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			var local []*stressHeapNode
			for !stop.Load() {
				batch := make([]*stressHeapNode, 4096)
				for i := range batch {
					batch[i] = &stressHeapNode{next: anchor}
				}
				local = batch
				if id == 0 {
					runtime.GC()
					time.Sleep(25 * time.Millisecond)
				} else {
					time.Sleep(5 * time.Millisecond)
				}
			}
			runtime.KeepAlive(anchor)
			runtime.KeepAlive(local)
		}(w)
	}
}

func summarizeGCStats(before, after *runtime.MemStats) (uint32, float64) {
	numGC := after.NumGC - before.NumGC
	var maxPauseNs uint64
	count := numGC
	if count > 256 {
		count = 256
	}
	for i := uint32(0); i < count; i++ {
		idx := (before.NumGC + i + 256) % 256
		if after.PauseNs[idx] > maxPauseNs {
			maxPauseNs = after.PauseNs[idx]
		}
	}
	return numGC, float64(maxPauseNs) / 1000.0
}
