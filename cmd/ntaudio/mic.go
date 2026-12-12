// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/engine"
	"nimbleterminal.dev/ntaudio/input"
	inma "nimbleterminal.dev/ntaudio/input/miniaudio"
	"nimbleterminal.dev/ntaudio/output"
	outma "nimbleterminal.dev/ntaudio/output/miniaudio"
	"nimbleterminal.dev/ntaudio/output/offline"
	"nimbleterminal.dev/ntaudio/source/pcm"
)

// MicReport summarizes a completed `ntaudio mic` session when `--json` is passed.
type MicReport struct {
	Device         string  `json:"device"`
	SampleRate     int     `json:"sample_rate"`
	Channels       int     `json:"channels"`
	CapturedFrames uint64  `json:"captured_frames"`
	DroppedFrames  uint64  `json:"dropped_frames"`
	PeakDBFS       float64 `json:"peak_dbfs"`
	RMSDBFS        float64 `json:"rms_dbfs"`
	WAVPath        string  `json:"wav_path,omitempty"`
}

func runMic(rawArgs []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("mic", flag.ContinueOnError)
	fs.Usage = printUsage

	listDevs := fs.Bool("list", false, "List available audio capture devices without opening hardware")
	devID := fs.String("device", "", "Capture device ID from --list (empty = system default)")
	sampleRate := fs.Int("rate", ntaudio.SampleRate, "Capture sample rate in Hz")
	channels := fs.Int("channels", 1, "Capture channels: 1 (mono) or 2 (stereo)")
	outPath := fs.String("o", "", "Optional output WAV path to record captured audio")
	formatStr := fs.String("format", "pcm16", "WAV encoding when -o is set: pcm16 or float32")
	durFlag := fs.Duration("duration", 0, "Stop automatically after wall-clock duration (e.g. 5s)")
	monitor := fs.Bool("monitor", false, "Monitor live microphone input through speakers/headphones")
	gain := fs.Float64("gain", 0.7, "Monitor gain [0.0..1.0] when --monitor is enabled")
	useSynth := fs.Bool("synth", false, "Use deterministic synthetic formant source (no hardware/permissions)")
	useNull := fs.Bool("null", false, "Use miniaudio null capture/playback backend (for headless testing)")
	headless := fs.Bool("headless", false, "Disable live terminal level meter")
	jsonOut := fs.Bool("json", false, "Emit JSON report on exit")

	if err := fs.Parse(rawArgs); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected positional arguments: %v", fs.Args())
	}
	if *durFlag < 0 {
		return fmt.Errorf("--duration must be >= 0 (got %v)", *durFlag)
	}
	if math.IsNaN(*gain) || *gain < 0 || *gain > 1 {
		return fmt.Errorf("--gain must be within [0.0, 1.0] (got %v)", *gain)
	}

	if *listDevs {
		devs, err := inma.ListDevicesWithOptions(inma.Options{NullBackend: *useNull})
		if err != nil {
			return err
		}
		if *jsonOut {
			enc := json.NewEncoder(stdout)
			enc.SetIndent("", "  ")
			return enc.Encode(devs)
		}
		if len(devs) == 0 {
			fmt.Fprintln(stdout, "No capture devices found.")
			return nil
		}
		for _, d := range devs {
			defMark := " "
			if d.IsDefault {
				defMark = "*"
			}
			fmt.Fprintf(stdout, "%s %-36s (%d..%d ch)  %s\n", defMark, d.ID, d.MinChannels, d.MaxChannels, d.Name)
		}
		return nil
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

	cfg := input.Config{
		DeviceID:     *devID,
		SampleRate:   *sampleRate,
		Channels:     *channels,
		PeriodFrames: 256,
	}.WithDefaults()
	if err := cfg.Validate(); err != nil {
		return err
	}

	// Validate -o destination BEFORE opening hardware capture so existing
	// directories or unwritable parent folders fail upfront without recording:
	var tmpFile *os.File
	var tmpName string
	var outExisted bool
	var outPerm os.FileMode
	var totalCaptured uint64
	cleanupEmptyTmp := func() {
		if tmpFile != nil {
			_ = tmpFile.Close()
			tmpFile = nil
		}
		// Never delete a temp WAV once audio frames have been captured into it!
		if tmpName != "" && totalCaptured == 0 {
			_ = os.Remove(tmpName)
			tmpName = ""
		}
	}
	if *outPath != "" {
		if st, statErr := os.Stat(*outPath); statErr == nil {
			if st.IsDir() {
				return fmt.Errorf("output path %q is a directory", *outPath)
			}
			outExisted = true
			outPerm = st.Mode().Perm()
		}
		f, err := os.CreateTemp(filepath.Dir(*outPath), ".ntaudio-mic-*.wav.tmp")
		if err != nil {
			return fmt.Errorf("create output WAV: %w", err)
		}
		tmpFile = f
		tmpName = f.Name()
	}
	defer cleanupEmptyTmp()

	var stream input.Stream
	var err error
	if *useSynth {
		stream, err = input.OpenSynthetic(cfg, input.SynthVoiceFormant)
	} else {
		opts := inma.Options{NullBackend: *useNull}
		if *useNull {
			opts.NullSynthHz = 440.0
		}
		stream, err = inma.OpenWithOptions(context.Background(), cfg, opts)
	}
	if err != nil {
		return err
	}
	defer stream.Close()

	sr := stream.SampleRate()
	ch := stream.Channels()

	var wavWriter *offline.StreamWAVWriter
	if tmpFile != nil {
		wavWriter, err = offline.NewStreamWAVWriter(tmpFile, sr, ch, wavFmt)
		if err != nil {
			return fmt.Errorf("init WAV writer: %w", err)
		}
	}

	var monOut *outma.Output
	var monPCM *pcm.Source
	if *monitor {
		monPCM, err = pcm.New(pcm.Config{
			SampleRate:     sr,
			Channels:       ch,
			EngineRate:     ntaudio.SampleRate,
			JitterBuffer:   20 * time.Millisecond,
			BufferCapacity: 500 * time.Millisecond,
		})
		if err != nil {
			return err
		}
		defer monPCM.Close()

		eng := engine.New(engine.Config{SampleRate: ntaudio.SampleRate})
		gb := engine.NewGraphBuilder(512)
		gb.AddChannel(1, engine.NewPCMSourceNode(2, monPCM), 0, float32(*gain), 0, nil)
		eng.SwapGraph(gb.Build())

		monOut = outma.NewWithOptions(outma.Options{NullBackend: *useNull})
		if err := monOut.Start(eng, output.Config{
			SampleRate:   ntaudio.SampleRate,
			PeriodFrames: 256,
		}); err != nil {
			return err
		}
		defer monOut.Stop()
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	var deadline <-chan time.Time
	if *durFlag > 0 {
		timer := time.NewTimer(*durFlag)
		defer timer.Stop()
		deadline = timer.C
	}

	readBuf := make([]float32, 1024*ch)
	resampScratch := make([]float32, 4096*ch)
	var cliResamp cliLinearResampler
	cliResamp.reset(sr, sr)
	var maxPeak float32
	var totalSumSq float64
	var totalSampleCount uint64
	var monFrames uint64
	var monGen uint64 = 1
	needDisc := true

	pollTicker := time.NewTicker(8 * time.Millisecond)
	defer pollTicker.Stop()
	uiTicker := time.NewTicker(65 * time.Millisecond)
	defer uiTicker.Stop()

	showMeter := !*headless && !*jsonOut
	if showMeter {
		fmt.Fprintf(stdout, "Capturing from %q (%d Hz, %d ch) — press Ctrl-C to stop\n",
			stream.DeviceName(), sr, ch)
	}

	drainAvailable := func() error {
		curSR := stream.SampleRate()
		if curSR <= 0 {
			curSR = sr
		}
		if curSR != cliResamp.srcRate {
			cliResamp.reset(curSR, sr)
			needDisc = true
			monFrames = 0
		}
		for iter := 0; iter < 8; iter++ {
			n, rerr := stream.ReadFloat32(readBuf)
			if rerr != nil {
				return rerr
			}
			if n <= 0 {
				break
			}
			raw := readBuf[:n*ch]
			for _, v := range raw {
				if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
					continue
				}
				av := float32(math.Abs(float64(v)))
				if av > 1 {
					av = 1
				}
				if av > maxPeak {
					maxPeak = av
				}
				totalSumSq += float64(av) * float64(av)
				totalSampleCount++
			}

			outChunk := raw
			outFrames := n
			if curSR != sr {
				outFrames = cliResamp.process(raw, n, ch, resampScratch)
				outChunk = resampScratch[:outFrames*ch]
			}
			if outFrames == 0 {
				continue
			}

			if monPCM != nil {
				pts := ntaudio.FramesToDuration(monFrames, sr)
				accepted, _ := monPCM.WriteFloat32(outChunk, pcm.ChunkMeta{
					Generation:    monGen,
					PTS:           pts,
					Discontinuity: needDisc,
				})
				if accepted {
					monFrames += uint64(outFrames)
					needDisc = false
				} else {
					monFrames = 0
					needDisc = true
				}
			}
			if wavWriter != nil {
				if werr := wavWriter.WriteInterleaved(outChunk); werr != nil {
					return fmt.Errorf("write WAV: %w", werr)
				}
			}
			totalCaptured += uint64(outFrames)
		}
		return nil
	}

	var captureErr error

loop:
	for {
		select {
		case <-sigCh:
			if derr := drainAvailable(); derr != nil && !errors.Is(derr, input.ErrStreamClosed) {
				captureErr = derr
			}
			break loop
		case <-deadline:
			if derr := drainAvailable(); derr != nil && !errors.Is(derr, input.ErrStreamClosed) {
				captureErr = derr
			}
			break loop
		case <-pollTicker.C:
			if derr := drainAvailable(); derr != nil {
				if !errors.Is(derr, input.ErrStreamClosed) {
					captureErr = derr
				}
				break loop
			}
		case <-uiTicker.C:
			if showMeter {
				lv := stream.Levels()
				pkDB := input.LinearToDBFS(max(lv.PeakL, lv.PeakR))
				rmDB := input.LinearToDBFS(max(lv.RMSL, lv.RMSR))
				bar := renderDBFSBar(pkDB, 28)
				dur := ntaudio.FramesToDuration(totalCaptured, sr).Round(100 * time.Millisecond)
				fmt.Fprintf(stdout, "\r  [%s] peak %6.1f dBFS | rms %6.1f dBFS | %s ",
					bar, pkDB, rmDB, dur)
			}
		}
	}

	if showMeter {
		fmt.Fprintln(stdout)
	}

	// Always finalize and preserve the WAV recording on exit, even if capture
	// stopped due to a mid-stream error (such as the 4 GiB WAV size limit) or if
	// the final rename fails:
	finalWAVPath := *outPath
	if wavWriter != nil && tmpFile != nil {
		preservedTmp := tmpName
		closeWriterErr := wavWriter.Close()
		closeFileErr := tmpFile.Close()
		tmpFile = nil
		if outExisted && outPerm != 0 {
			_ = os.Chmod(preservedTmp, outPerm)
		}

		if totalCaptured == 0 && captureErr != nil {
			// Nothing was recorded before failure; let cleanupEmptyTmp remove the empty header file.
			return captureErr
		}
		// Disarm cleanup so recorded audio is NEVER deleted:
		tmpName = ""

		// Never clobber an existing valid destination file when a flush/close I/O error occurred:
		if outExisted && (closeWriterErr != nil || closeFileErr != nil) {
			finalWAVPath = preservedTmp
			ioErr := closeWriterErr
			if ioErr == nil {
				ioErr = closeFileErr
			}
			return fmt.Errorf("finalize WAV failed (%w); existing %s left untouched and partial recording preserved at %s",
				ioErr, *outPath, preservedTmp)
		}

		if err := os.Rename(preservedTmp, *outPath); err != nil {
			finalWAVPath = preservedTmp
			return fmt.Errorf("rename WAV to %s failed (%w); recorded %d frames preserved at %s",
				*outPath, err, totalCaptured, preservedTmp)
		}
		if closeWriterErr != nil {
			return fmt.Errorf("finalize WAV (%s preserved): %w", *outPath, closeWriterErr)
		}
		if closeFileErr != nil {
			return fmt.Errorf("close WAV (%s preserved): %w", *outPath, closeFileErr)
		}
		if showMeter {
			fmt.Fprintf(stdout, "Saved %d frames (%d ch) to %s\n", totalCaptured, ch, finalWAVPath)
		}
	}

	if captureErr != nil {
		if finalWAVPath != "" && totalCaptured > 0 {
			return fmt.Errorf("%w (partial recording of %d frames saved to %s)", captureErr, totalCaptured, finalWAVPath)
		}
		return captureErr
	}

	lv := stream.Levels()
	sessionRMS := float32(0)
	if totalSampleCount > 0 {
		sessionRMS = float32(math.Sqrt(totalSumSq / float64(totalSampleCount)))
	} else {
		maxPeak = max(maxPeak, max(lv.PeakL, lv.PeakR))
		sessionRMS = max(lv.RMSL, lv.RMSR)
	}
	if *jsonOut {
		rep := MicReport{
			Device:         stream.DeviceName(),
			SampleRate:     sr,
			Channels:       ch,
			CapturedFrames: totalCaptured,
			DroppedFrames:  lv.DroppedFrames,
			PeakDBFS:       input.LinearToDBFS(maxPeak),
			RMSDBFS:        input.LinearToDBFS(sessionRMS),
			WAVPath:        finalWAVPath,
		}
		enc := json.NewEncoder(stdout)
		return enc.Encode(rep)
	}
	return nil
}

func renderDBFSBar(dbfs float64, width int) string {
	norm := (dbfs + 60.0) / 60.0
	if norm < 0 {
		norm = 0
	} else if norm > 1 {
		norm = 1
	}
	filled := int(norm * float64(width))
	return strings.Repeat("#", filled) + strings.Repeat("-", width-filled)
}

type cliLinearResampler struct {
	srcRate int
	dstRate int
	step    float64
	pos     float64
	primed  bool
	prevL   float32
	prevR   float32
}

func (r *cliLinearResampler) reset(srcRate, dstRate int) {
	r.srcRate = srcRate
	r.dstRate = dstRate
	if dstRate > 0 {
		r.step = float64(srcRate) / float64(dstRate)
	} else {
		r.step = 1.0
	}
	r.pos = 0
	r.primed = false
}

func (r *cliLinearResampler) process(in []float32, inFrames, ch int, dst []float32) int {
	outCap := len(dst) / ch
	outFrames := 0
	for i := 0; i < inFrames; i++ {
		var sL, sR float32
		if ch == 1 {
			sL = in[i]
			sR = sL
		} else {
			sL = in[i*2]
			sR = in[i*2+1]
		}
		if !r.primed {
			r.prevL = sL
			r.prevR = sR
			r.primed = true
			r.pos = 0
			continue
		}
		for r.pos < 1.0 && outFrames < outCap {
			t := float32(r.pos)
			oL := r.prevL + t*(sL-r.prevL)
			if ch == 1 {
				dst[outFrames] = oL
			} else {
				oR := r.prevR + t*(sR-r.prevR)
				dst[outFrames*2] = oL
				dst[outFrames*2+1] = oR
			}
			outFrames++
			r.pos += r.step
		}
		r.pos -= 1.0
		r.prevL = sL
		r.prevR = sR
	}
	return outFrames
}
