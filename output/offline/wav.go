// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package offline

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"time"

	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/inst"
	"nimbleterminal.dev/ntaudio/midi"
	"nimbleterminal.dev/ntaudio/output"
	"nimbleterminal.dev/ntaudio/seq"
)

// WAVFormat selects the sample encoding written to a RIFF WAVE container.
type WAVFormat uint16

const (
	// WAVPCM16 writes 16-bit signed little-endian PCM (WAVE_FORMAT_PCM = 1).
	WAVPCM16 WAVFormat = 1
	// WAVFloat32 writes 32-bit IEEE float little-endian PCM (WAVE_FORMAT_IEEE_FLOAT = 3).
	WAVFloat32 WAVFormat = 3
)

const (
	// DefaultMaxWAVBytes bounds in-process uncompressed WAV loading (256 MiB).
	DefaultMaxWAVBytes = 256 << 20
	// DefaultTailDuration is appended past SMF EndOfTrack so piano release/reverb tails decay naturally.
	DefaultTailDuration = 2 * time.Second
)

var (
	ErrMalformedWAV = errors.New("offline: malformed or unsupported WAV file")
	ErrWAVTooLarge  = errors.New("offline: WAV exceeds maximum byte limit")
)

// RenderOptions configures offline song-to-WAV rendering.
type RenderOptions struct {
	SampleRate  int
	BlockFrames int
	Tail        time.Duration // negative disables tail; 0 uses DefaultTailDuration (2s)
	NoTail      bool          // when true and Tail == 0, renders exact song Duration()
	Format      WAVFormat     // defaults to WAVPCM16
	MaxDuration time.Duration // safety cap (defaults to 4 hours)
}

func (o RenderOptions) withDefaults() RenderOptions {
	if o.SampleRate <= 0 {
		o.SampleRate = ntaudio.SampleRate
	}
	if o.BlockFrames <= 0 {
		o.BlockFrames = 256
	}
	if o.Tail < 0 {
		o.Tail = 0
	} else if o.Tail == 0 && !o.NoTail {
		o.Tail = DefaultTailDuration
	}
	if o.Format != WAVPCM16 && o.Format != WAVFloat32 {
		o.Format = WAVPCM16
	}
	if o.MaxDuration <= 0 {
		o.MaxDuration = 4 * time.Hour
	}
	return o
}

// RenderStats summarizes an offline render pass.
type RenderStats struct {
	SampleRate     int
	FramesRendered uint64
	Duration       time.Duration
	Peak           float64
	RMS            float64
	ClippedSamples uint64
}

// RenderSongBuffers renders song through instrument into in-memory float32
// stereo slices (convenient for golden & WASM parity tests).
func RenderSongBuffers(song *midi.File, instrument inst.Instrument, opts RenderOptions) (left, right []float32, stats RenderStats, err error) {
	opts = opts.withDefaults()
	if instrument != nil && instrument.SampleRate() > 0 && instrument.SampleRate() != opts.SampleRate {
		return nil, nil, RenderStats{}, fmt.Errorf("%w: instrument=%d render=%d", ErrSampleRateMismatch, instrument.SampleRate(), opts.SampleRate)
	}
	var totalDur time.Duration
	if song != nil {
		totalDur = song.Duration() + opts.Tail
	} else {
		totalDur = opts.Tail
	}
	if totalDur > opts.MaxDuration {
		return nil, nil, RenderStats{}, fmt.Errorf("offline: render duration %v exceeds limit %v", totalDur, opts.MaxDuration)
	}

	totalFrames := ntaudio.DurationToFrames(totalDur, opts.SampleRate)
	left = make([]float32, totalFrames)
	right = make([]float32, totalFrames)

	sr := NewSongRenderer(song, instrument, seq.Config{SampleRate: opts.SampleRate})
	sr.Sequencer().Play()

	out := New()
	if err := out.Start(sr, output.Config{
		SampleRate:   opts.SampleRate,
		PeriodFrames: opts.BlockFrames,
	}); err != nil {
		return nil, nil, RenderStats{}, err
	}
	defer out.Stop()

	var peak float64
	var sumSq float64
	var clipped uint64

	for frame := uint64(0); frame < totalFrames; {
		chunk := uint64(opts.BlockFrames)
		if totalFrames-frame < chunk {
			chunk = totalFrames - frame
		}
		lSlice := left[frame : frame+chunk]
		rSlice := right[frame : frame+chunk]
		if err := out.Step(lSlice, rSlice); err != nil {
			return nil, nil, RenderStats{}, err
		}
		for i := range lSlice {
			lv := sanitizeSample(lSlice[i])
			rv := sanitizeSample(rSlice[i])
			lSlice[i] = lv
			rSlice[i] = rv
			al := math.Abs(float64(lv))
			ar := math.Abs(float64(rv))
			if al > peak {
				peak = al
			}
			if ar > peak {
				peak = ar
			}
			if al > 1.0 {
				clipped++
			}
			if ar > 1.0 {
				clipped++
			}
			sumSq += float64(lv)*float64(lv) + float64(rv)*float64(rv)
		}
		frame += chunk
	}

	var rms float64
	if totalFrames > 0 {
		rms = math.Sqrt(sumSq / float64(totalFrames*2))
	}
	stats = RenderStats{
		SampleRate:     opts.SampleRate,
		FramesRendered: totalFrames,
		Duration:       ntaudio.FramesToDuration(totalFrames, opts.SampleRate),
		Peak:           peak,
		RMS:            rms,
		ClippedSamples: clipped,
	}
	return left, right, stats, nil
}

// RenderSongToWAV streams song through instrument directly to w as a stereo
// RIFF WAVE file without buffering the entire song in memory.
func RenderSongToWAV(w io.Writer, song *midi.File, instrument inst.Instrument, opts RenderOptions) (RenderStats, error) {
	opts = opts.withDefaults()
	if instrument != nil && instrument.SampleRate() > 0 && instrument.SampleRate() != opts.SampleRate {
		return RenderStats{}, fmt.Errorf("%w: instrument=%d render=%d", ErrSampleRateMismatch, instrument.SampleRate(), opts.SampleRate)
	}
	var totalDur time.Duration
	if song != nil {
		totalDur = song.Duration() + opts.Tail
	} else {
		totalDur = opts.Tail
	}
	if totalDur > opts.MaxDuration {
		return RenderStats{}, fmt.Errorf("offline: render duration %v exceeds limit %v", totalDur, opts.MaxDuration)
	}

	totalFrames := ntaudio.DurationToFrames(totalDur, opts.SampleRate)
	bytesPerSample := uint16(2)
	if opts.Format == WAVFloat32 {
		bytesPerSample = 4
	}
	const numChannels = 2
	dataBytes64 := totalFrames * uint64(numChannels) * uint64(bytesPerSample)
	if dataBytes64 > math.MaxUint32-36 {
		return RenderStats{}, ErrWAVTooLarge
	}
	dataBytes := uint32(dataBytes64)

	if err := writeWAVHeader(w, uint32(opts.SampleRate), numChannels, opts.Format, dataBytes); err != nil {
		return RenderStats{}, err
	}

	sr := NewSongRenderer(song, instrument, seq.Config{SampleRate: opts.SampleRate})
	sr.Sequencer().Play()

	out := New()
	if err := out.Start(sr, output.Config{
		SampleRate:   opts.SampleRate,
		PeriodFrames: opts.BlockFrames,
	}); err != nil {
		return RenderStats{}, err
	}
	defer out.Stop()

	blockL := make([]float32, opts.BlockFrames)
	blockR := make([]float32, opts.BlockFrames)
	byteBuf := make([]byte, opts.BlockFrames*numChannels*int(bytesPerSample))

	var peak float64
	var sumSq float64
	var clipped uint64

	for frame := uint64(0); frame < totalFrames; {
		chunk := uint64(opts.BlockFrames)
		if totalFrames-frame < chunk {
			chunk = totalFrames - frame
		}
		lSlice := blockL[:chunk]
		rSlice := blockR[:chunk]
		if err := out.Step(lSlice, rSlice); err != nil {
			return RenderStats{}, err
		}

		for i := uint64(0); i < chunk; i++ {
			lv := sanitizeSample(lSlice[i])
			rv := sanitizeSample(rSlice[i])
			al := math.Abs(float64(lv))
			ar := math.Abs(float64(rv))
			if al > peak {
				peak = al
			}
			if ar > peak {
				peak = ar
			}
			if al > 1.0 {
				clipped++
			}
			if ar > 1.0 {
				clipped++
			}
			sumSq += float64(lv)*float64(lv) + float64(rv)*float64(rv)

			if opts.Format == WAVFloat32 {
				off := int(i) * 8
				binary.LittleEndian.PutUint32(byteBuf[off:off+4], math.Float32bits(lv))
				binary.LittleEndian.PutUint32(byteBuf[off+4:off+8], math.Float32bits(rv))
			} else {
				off := int(i) * 4
				binary.LittleEndian.PutUint16(byteBuf[off:off+2], uint16(floatToPCM16(lv)))
				binary.LittleEndian.PutUint16(byteBuf[off+2:off+4], uint16(floatToPCM16(rv)))
			}
		}

		nBytes := int(chunk) * numChannels * int(bytesPerSample)
		if _, err := w.Write(byteBuf[:nBytes]); err != nil {
			return RenderStats{}, err
		}
		frame += chunk
	}

	var rms float64
	if totalFrames > 0 {
		rms = math.Sqrt(sumSq / float64(totalFrames*2))
	}
	return RenderStats{
		SampleRate:     opts.SampleRate,
		FramesRendered: totalFrames,
		Duration:       ntaudio.FramesToDuration(totalFrames, opts.SampleRate),
		Peak:           peak,
		RMS:            rms,
		ClippedSamples: clipped,
	}, nil
}

// WriteWAV encodes stereo float32 buffers to w in the requested WAVFormat.
func WriteWAV(w io.Writer, sampleRate int, left, right []float32, format WAVFormat) error {
	if sampleRate <= 0 {
		sampleRate = ntaudio.SampleRate
	}
	if format != WAVPCM16 && format != WAVFloat32 {
		format = WAVPCM16
	}
	n := len(left)
	if len(right) < n {
		n = len(right)
	}
	bytesPerSample := uint16(2)
	if format == WAVFloat32 {
		bytesPerSample = 4
	}
	dataBytes64 := uint64(n) * 2 * uint64(bytesPerSample)
	if dataBytes64 > math.MaxUint32-36 {
		return ErrWAVTooLarge
	}
	if err := writeWAVHeader(w, uint32(sampleRate), 2, format, uint32(dataBytes64)); err != nil {
		return err
	}
	const chunkFrames = 1024
	buf := make([]byte, chunkFrames*2*int(bytesPerSample))
	for off := 0; off < n; off += chunkFrames {
		cnt := n - off
		if cnt > chunkFrames {
			cnt = chunkFrames
		}
		for i := 0; i < cnt; i++ {
			lv := sanitizeSample(left[off+i])
			rv := sanitizeSample(right[off+i])
			if format == WAVFloat32 {
				bOff := i * 8
				binary.LittleEndian.PutUint32(buf[bOff:bOff+4], math.Float32bits(lv))
				binary.LittleEndian.PutUint32(buf[bOff+4:bOff+8], math.Float32bits(rv))
			} else {
				bOff := i * 4
				binary.LittleEndian.PutUint16(buf[bOff:bOff+2], uint16(floatToPCM16(lv)))
				binary.LittleEndian.PutUint16(buf[bOff+2:bOff+4], uint16(floatToPCM16(rv)))
			}
		}
		if _, err := w.Write(buf[:cnt*2*int(bytesPerSample)]); err != nil {
			return err
		}
	}
	return nil
}

// StreamWAVWriter streams mono or stereo PCM16/Float32 samples incrementally to
// an io.WriteSeeker with constant memory overhead, patching the RIFF WAVE byte
// sizes on Close.
type StreamWAVWriter struct {
	ws             io.WriteSeeker
	bw             *bufio.Writer
	sampleRate     uint32
	channels       uint16
	format         WAVFormat
	bytesPerSample uint16
	dataBytes      uint64
	scratch        []byte
	closed         bool
}

// NewStreamWAVWriter writes an initial 44-byte RIFF WAVE header immediately
// (verifying destination writability before capture starts) and prepares a
// buffered incremental encoder.
func NewStreamWAVWriter(ws io.WriteSeeker, sampleRate, channels int, format WAVFormat) (*StreamWAVWriter, error) {
	if ws == nil || sampleRate < 8000 || sampleRate > 384000 || (channels != 1 && channels != 2) {
		return nil, ErrMalformedWAV
	}
	if format != WAVPCM16 && format != WAVFloat32 {
		format = WAVPCM16
	}
	bps := uint16(2)
	if format == WAVFloat32 {
		bps = 4
	}
	if _, err := ws.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	if err := writeWAVHeader(ws, uint32(sampleRate), uint16(channels), format, 0); err != nil {
		return nil, err
	}
	return &StreamWAVWriter{
		ws:             ws,
		bw:             bufio.NewWriterSize(ws, 64<<10),
		sampleRate:     uint32(sampleRate),
		channels:       uint16(channels),
		format:         format,
		bytesPerSample: bps,
		scratch:        make([]byte, 1024*channels*int(bps)),
	}, nil
}

// WriteInterleaved encodes and writes interleaved mono or stereo float32 frames.
func (sw *StreamWAVWriter) WriteInterleaved(samples []float32) error {
	if sw == nil || sw.closed || len(samples) == 0 {
		return nil
	}
	ch := int(sw.channels)
	frames := len(samples) / ch
	if frames == 0 {
		return nil
	}
	addBytes := uint64(frames) * uint64(ch) * uint64(sw.bytesPerSample)
	if sw.dataBytes+addBytes > math.MaxUint32-36 {
		return ErrWAVTooLarge
	}
	const chunkSamples = 1024
	totalSamples := frames * ch
	bps := int(sw.bytesPerSample)
	if cap(sw.scratch) < chunkSamples*bps {
		sw.scratch = make([]byte, chunkSamples*bps)
	}
	for off := 0; off < totalSamples; off += chunkSamples {
		cnt := min(chunkSamples, totalSamples-off)
		if sw.format == WAVFloat32 {
			for i := 0; i < cnt; i++ {
				v := sanitizeSample(samples[off+i])
				binary.LittleEndian.PutUint32(sw.scratch[i*4:i*4+4], math.Float32bits(v))
			}
		} else {
			for i := 0; i < cnt; i++ {
				v := sanitizeSample(samples[off+i])
				binary.LittleEndian.PutUint16(sw.scratch[i*2:i*2+2], uint16(floatToPCM16(v)))
			}
		}
		nw, err := sw.bw.Write(sw.scratch[:cnt*bps])
		if nw > 0 {
			sw.dataBytes += uint64(nw)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// Close flushes buffered audio and rewrites the finalized 44-byte RIFF WAVE header.
// Even if flushing encounters a mid-stream error (such as ENOSPC), Close still
// seeks back to offset 0 and patches the header with the exact whole-frame byte
// count persisted to ws so partial recordings remain valid WAV files.
func (sw *StreamWAVWriter) Close() error {
	if sw == nil || sw.closed {
		return nil
	}
	sw.closed = true
	flushErr := sw.bw.Flush()
	actualBytes := sw.dataBytes
	if flushErr != nil {
		if curOff, curErr := sw.ws.Seek(0, io.SeekCurrent); curErr == nil && curOff >= 44 {
			actualBytes = uint64(curOff - 44)
		}
	}
	frameAlign := uint64(sw.channels) * uint64(sw.bytesPerSample)
	if frameAlign > 0 {
		actualBytes = (actualBytes / frameAlign) * frameAlign
	}
	if actualBytes > math.MaxUint32-36 {
		actualBytes = ((math.MaxUint32 - 36) / frameAlign) * frameAlign
	}
	_, seekErr := sw.ws.Seek(0, io.SeekStart)
	var hdrErr error
	if seekErr == nil {
		hdrErr = writeWAVHeader(sw.ws, sw.sampleRate, sw.channels, sw.format, uint32(actualBytes))
	}
	if flushErr != nil {
		return flushErr
	}
	if seekErr != nil {
		return seekErr
	}
	return hdrErr
}

// WAVData holds decoded PCM frames from a trusted local uncompressed WAV file.
type WAVData struct {
	SampleRate int
	Channels   int
	Left       []float32
	Right      []float32
}

// ReadWAV decodes a 16-bit PCM or 32-bit IEEE float mono/stereo RIFF WAVE stream
// under strict byte limits (maxBytes <= 0 defaults to DefaultMaxWAVBytes).
func ReadWAV(r io.Reader, maxBytes int) (*WAVData, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxWAVBytes
	}
	raw, err := io.ReadAll(io.LimitReader(r, int64(maxBytes)+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxBytes {
		return nil, ErrWAVTooLarge
	}
	if len(raw) < 44 || string(raw[0:4]) != "RIFF" || string(raw[8:12]) != "WAVE" {
		return nil, ErrMalformedWAV
	}

	var audioFmt uint16
	var numCh uint16
	var sampleRate uint32
	var bitsPerSample uint16
	var sawFmt bool
	var dataSlice []byte

	off := 12
	for off+8 <= len(raw) {
		id := string(raw[off : off+4])
		sz := binary.LittleEndian.Uint32(raw[off+4 : off+8])
		if uint64(off)+8+uint64(sz) > uint64(len(raw)) {
			return nil, ErrMalformedWAV
		}
		body := raw[off+8 : off+8+int(sz)]
		switch id {
		case "fmt ":
			if len(body) < 16 {
				return nil, ErrMalformedWAV
			}
			audioFmt = binary.LittleEndian.Uint16(body[0:2])
			numCh = binary.LittleEndian.Uint16(body[2:4])
			sampleRate = binary.LittleEndian.Uint32(body[4:8])
			bitsPerSample = binary.LittleEndian.Uint16(body[14:16])
			sawFmt = true
		case "data":
			dataSlice = body
		}
		padded := uint64(sz) + (uint64(sz) & 1)
		next := uint64(off) + 8 + padded
		if next > uint64(len(raw)) {
			break
		}
		off = int(next)
	}

	if !sawFmt || dataSlice == nil || (numCh != 1 && numCh != 2) || sampleRate < 8000 || sampleRate > 384000 {
		return nil, ErrMalformedWAV
	}
	if (audioFmt == uint16(WAVPCM16) && bitsPerSample != 16) ||
		(audioFmt == uint16(WAVFloat32) && bitsPerSample != 32) ||
		(audioFmt != uint16(WAVPCM16) && audioFmt != uint16(WAVFloat32)) {
		return nil, ErrMalformedWAV
	}

	frameBytes := int(numCh) * int(bitsPerSample/8)
	if len(dataSlice)%frameBytes != 0 {
		return nil, ErrMalformedWAV
	}
	frames := len(dataSlice) / frameBytes
	left := make([]float32, frames)
	right := make([]float32, frames)

	for i := 0; i < frames; i++ {
		foff := i * frameBytes
		if audioFmt == uint16(WAVFloat32) {
			l := sanitizeSample(math.Float32frombits(binary.LittleEndian.Uint32(dataSlice[foff : foff+4])))
			rCh := l
			if numCh == 2 {
				rCh = sanitizeSample(math.Float32frombits(binary.LittleEndian.Uint32(dataSlice[foff+4 : foff+8])))
			}
			left[i] = l
			right[i] = rCh
		} else {
			l16 := int16(binary.LittleEndian.Uint16(dataSlice[foff : foff+2]))
			l := float32(l16) / 32768.0
			rCh := l
			if numCh == 2 {
				r16 := int16(binary.LittleEndian.Uint16(dataSlice[foff+2 : foff+4]))
				rCh = float32(r16) / 32768.0
			}
			left[i] = l
			right[i] = rCh
		}
	}

	return &WAVData{
		SampleRate: int(sampleRate),
		Channels:   int(numCh),
		Left:       left,
		Right:      right,
	}, nil
}

func writeWAVHeader(w io.Writer, sampleRate uint32, channels uint16, format WAVFormat, dataBytes uint32) error {
	bitsPerSample := uint16(16)
	if format == WAVFloat32 {
		bitsPerSample = 32
	}
	blockAlign := channels * (bitsPerSample / 8)
	byteRate := sampleRate * uint32(blockAlign)

	var hdr bytes.Buffer
	hdr.Grow(44)
	hdr.WriteString("RIFF")
	_ = binary.Write(&hdr, binary.LittleEndian, uint32(36+dataBytes))
	hdr.WriteString("WAVE")
	hdr.WriteString("fmt ")
	_ = binary.Write(&hdr, binary.LittleEndian, uint32(16))
	_ = binary.Write(&hdr, binary.LittleEndian, uint16(format))
	_ = binary.Write(&hdr, binary.LittleEndian, channels)
	_ = binary.Write(&hdr, binary.LittleEndian, sampleRate)
	_ = binary.Write(&hdr, binary.LittleEndian, byteRate)
	_ = binary.Write(&hdr, binary.LittleEndian, blockAlign)
	_ = binary.Write(&hdr, binary.LittleEndian, bitsPerSample)
	hdr.WriteString("data")
	_ = binary.Write(&hdr, binary.LittleEndian, dataBytes)
	_, err := w.Write(hdr.Bytes())
	return err
}

func sanitizeSample(v float32) float32 {
	if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
		return 0
	}
	return v
}

func floatToPCM16(v float32) int16 {
	if v >= 1.0 {
		return 32767
	}
	if v <= -1.0 {
		return -32768
	}
	scaled := math.Round(float64(v) * 32767.0)
	if scaled > 32767 {
		return 32767
	}
	if scaled < -32768 {
		return -32768
	}
	return int16(scaled)
}
