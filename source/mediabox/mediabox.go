// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

// Package mediabox adapts a confined ntmediabox audio stream onto a lock-free
// ntaudio PCM ring source, implementing the AudioSink and AudioClock contracts
// defined by the companion ntmediabox audio specification.
//
// Licensing & trust boundary:
//   - Imports ONLY nimbleterminal.dev/ntmediabox/pkg/mediabox (MIT, pure Go,
//     standard-library-only). Never imports root ntmediabox or ntconfine.
//   - Treats all feeder metadata and samples as untrusted: validates rates,
//     channel counts, sequence monotonicity, flags, and pre-allocation byte
//     equations; caps gain at unity; never blocks in Write; and permanently
//     closes and silences the source on any protocol violation.
package mediabox

import (
	"encoding/binary"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	upstream "nimbleterminal.dev/ntmediabox/pkg/mediabox"

	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/source/pcm"
)

// Wire and protocol constants matching the companion ntmediabox audio design.
// Once nimbleterminal.dev/ntmediabox/pkg/mediabox tags v0.3.0 with audio support,
// these constants and contract types can alias upstream directly.
const (
	AudioSampleRate        = 48000
	MaxAudioChannels       = 2
	MaxAudioChunkFrames    = 4096
	AudioConfigBytes       = 4 + 1 + 4
	AudioHeaderBytes       = 8 + 8 + 8 + 4 + 1
	TimedFrameHeaderBytes  = upstream.FrameHeaderBytes + 8
	MaxAudioLead           = 2 * time.Second
	AudioFlagDiscontinuity = 1 << 0
)

// ErrProtocol aliases upstream pkg/mediabox.ErrProtocol so callers using
// errors.Is(err, mediabox.ErrProtocol) match seamlessly.
var ErrProtocol = upstream.ErrProtocol

// AudioConfig configures a 48 kHz mono or stereo PCM stream from a confined worker.
type AudioConfig struct {
	Rate           int // must equal AudioSampleRate (48000)
	Channels       int // 1 or 2
	MaxChunkFrames int // 1..MaxAudioChunkFrames (4096)
}

// DefaultAudioConfig returns the standard 48 kHz stereo configuration.
func DefaultAudioConfig() AudioConfig {
	return AudioConfig{
		Rate:           AudioSampleRate,
		Channels:       2,
		MaxChunkFrames: 2048,
	}
}

// AudioChunk carries one validated signed 16-bit interleaved PCM chunk.
type AudioChunk struct {
	Gen           uint64
	Seq           uint64
	PTS           time.Duration
	Channels      int
	Samples       []int16 // interleaved, len == frames * Channels; valid only during Write
	Discontinuity bool
}

// AudioSink is the host-side audio consumer interface driven by ntmediabox / ntvideo.
type AudioSink interface {
	Configure(cfg AudioConfig) error
	Write(c AudioChunk) (accepted bool)
	Flush(gen uint64)
	SetPaused(paused bool)
	SetGain(g float64) // clamped to [0, 1]; volume and mute live on the host
	Close() error
}

// AudioClock reports the media timestamp and command generation currently
// reaching the speakers, accounting for jitter buffering, render-ahead depth,
// and hardware output latency.
type AudioClock interface {
	AudibleMediaTime() (pts time.Duration, gen uint64, ok bool)
}

var (
	_ AudioSink  = (*Adapter)(nil)
	_ AudioClock = (*Adapter)(nil)
)

// Config configures a mediabox Adapter.
type Config struct {
	Clock          ntaudio.Clock // optional at construction; updatable via SetClock
	EngineRate     int           // defaults to ntaudio.SampleRate (48000)
	JitterBuffer   time.Duration // defaults to 150 ms
	BufferCapacity time.Duration // defaults to 1.5 s
	MaxDriftPPM    float64       // defaults to 2500 ppm
}

type clockHolder struct {
	clk ntaudio.Clock
}

// Adapter implements AudioSink and AudioClock over a single reusable *pcm.Source.
//
// Because the underlying *pcm.Source stays fixed across Configure calls and
// mono/stereo track switches, hosts (gloss, NT3D video panels, Nebula
// media-audio nodes) can wire adapter.Source() into an ntaudio/engine graph
// once at session creation time.
type Adapter struct {
	src      *pcm.Source
	clockPtr atomic.Pointer[clockHolder]

	mu          sync.Mutex
	audioCfg    AudioConfig
	configured  bool
	hasSeq      bool
	lastSeq     uint64
	seqGen      uint64
	violated    atomic.Bool
	closed      atomic.Bool
	dropped     atomic.Uint64
	lastErrPtr  atomic.Pointer[error]
	monoScratch [MaxAudioChunkFrames * 2]int16
	wireScratch [MaxAudioChunkFrames * MaxAudioChannels]int16
}

// New constructs a mediabox Adapter backed by a 48 kHz stereo *pcm.Source.
func New(cfg Config) (*Adapter, error) {
	if cfg.EngineRate <= 0 {
		cfg.EngineRate = ntaudio.SampleRate
	}
	if cfg.JitterBuffer <= 0 {
		cfg.JitterBuffer = pcm.DefaultJitterBuffer
	}
	if cfg.BufferCapacity <= 0 {
		cfg.BufferCapacity = pcm.DefaultBufferCapacity
	}
	src, err := pcm.New(pcm.Config{
		SampleRate:     AudioSampleRate,
		Channels:       2,
		EngineRate:     cfg.EngineRate,
		JitterBuffer:   cfg.JitterBuffer,
		BufferCapacity: cfg.BufferCapacity,
		MaxDriftPPM:    cfg.MaxDriftPPM,
		Limits: pcm.Limits{
			MinSampleRate:  AudioSampleRate,
			MaxSampleRate:  AudioSampleRate,
			MaxChannels:    2,
			MaxChunkFrames: MaxAudioChunkFrames,
			MaxBuffer:      pcm.MaxAllowedCapacity,
		},
	})
	if err != nil {
		return nil, err
	}
	a := &Adapter{src: src}
	if cfg.Clock != nil {
		a.SetClock(cfg.Clock)
	}
	return a, nil
}

// Source returns the underlying *pcm.Source for attachment to an engine.PCMSourceNode.
func (a *Adapter) Source() *pcm.Source { return a.src }

// SetClock binds or updates the master output Clock used by AudibleMediaTime.
func (a *Adapter) SetClock(clk ntaudio.Clock) {
	if clk == nil {
		a.clockPtr.Store(nil)
		return
	}
	a.clockPtr.Store(&clockHolder{clk: clk})
}

// DroppedChunks returns the count of valid chunks rejected due to ring-full backpressure.
func (a *Adapter) DroppedChunks() uint64 { return a.dropped.Load() }

// Violated reports whether the Adapter was closed due to a feeder protocol violation.
func (a *Adapter) Violated() bool { return a.violated.Load() }

// Closed reports whether the Adapter has been closed.
func (a *Adapter) Closed() bool { return a.closed.Load() }

// LastError returns the fatal protocol violation error, if any.
func (a *Adapter) LastError() error {
	if p := a.lastErrPtr.Load(); p != nil {
		return *p
	}
	return nil
}

func (a *Adapter) failProtocolLocked(reason string) error {
	err := fmt.Errorf("%w: %s", ErrProtocol, reason)
	a.lastErrPtr.Store(&err)
	a.violated.Store(true)
	a.closed.Store(true)
	_ = a.src.Close()
	return err
}

// Configure validates the stream configuration and prepares the sink for chunks.
func (a *Adapter) Configure(cfg AudioConfig) error {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.closed.Load() {
		if err := a.LastError(); err != nil {
			return err
		}
		return pcm.ErrSourceClosed
	}
	if cfg.Rate != AudioSampleRate {
		return a.failProtocolLocked(fmt.Sprintf("unsupported audio rate %d (want %d)", cfg.Rate, AudioSampleRate))
	}
	if cfg.Channels < 1 || cfg.Channels > MaxAudioChannels {
		return a.failProtocolLocked(fmt.Sprintf("invalid channel count %d (want 1..%d)", cfg.Channels, MaxAudioChannels))
	}
	if cfg.MaxChunkFrames < 1 || cfg.MaxChunkFrames > MaxAudioChunkFrames {
		return a.failProtocolLocked(fmt.Sprintf("invalid maxChunkFrames %d (want 1..%d)", cfg.MaxChunkFrames, MaxAudioChunkFrames))
	}

	a.audioCfg = cfg
	a.configured = true
	a.hasSeq = false
	a.lastSeq = 0
	a.seqGen = a.src.ActiveGeneration()
	a.src.Flush(a.seqGen)
	return nil
}

// Write validates and enqueues c without blocking.
//
// Returns false without closing when the PCM ring is temporarily full (honest
// backpressure). Permanently closes and silences the source on any protocol or
// bounds violation.
func (a *Adapter) Write(c AudioChunk) bool {
	a.mu.Lock()
	defer a.mu.Unlock()

	return a.writeLocked(c)
}

func (a *Adapter) writeLocked(c AudioChunk) bool {
	if a.closed.Load() {
		return false
	}
	if !a.configured {
		_ = a.failProtocolLocked("Write before Configure")
		return false
	}
	if c.Channels != a.audioCfg.Channels {
		_ = a.failProtocolLocked("chunk channel count mismatch")
		return false
	}
	if c.PTS < 0 {
		_ = a.failProtocolLocked("negative PTS")
		return false
	}
	if len(c.Samples) == 0 || len(c.Samples)%c.Channels != 0 {
		_ = a.failProtocolLocked("empty or unaligned sample slice")
		return false
	}
	frames := len(c.Samples) / c.Channels
	if frames < 1 || frames > a.audioCfg.MaxChunkFrames {
		_ = a.failProtocolLocked("chunk frames exceed configured MaxChunkFrames")
		return false
	}
	if c.Gen < a.src.ActiveGeneration() {
		return true
	}
	if c.Gen > a.seqGen {
		a.seqGen = c.Gen
		a.hasSeq = false
		a.lastSeq = 0
	}
	trackSeq := c.Seq > 0 || a.hasSeq
	if trackSeq && a.hasSeq && c.Seq <= a.lastSeq {
		_ = a.failProtocolLocked("non-increasing audio chunk sequence")
		return false
	}

	var stereoSamples []int16
	if c.Channels == 1 {
		dst := a.monoScratch[:frames*2]
		for i := 0; i < frames; i++ {
			v := c.Samples[i]
			dst[i*2] = v
			dst[i*2+1] = v
		}
		stereoSamples = dst
	} else {
		stereoSamples = c.Samples
	}

	ok, err := a.src.WriteInt16(stereoSamples, pcm.ChunkMeta{
		Generation:    c.Gen,
		PTS:           c.PTS,
		Discontinuity: c.Discontinuity,
	})
	if err != nil {
		_ = a.failProtocolLocked(err.Error())
		return false
	}
	if !ok {
		a.dropped.Add(1)
		return false
	}
	if trackSeq {
		a.hasSeq = true
		a.lastSeq = c.Seq
	}
	return true
}

// ParseAndWriteWireAudio validates a raw big-endian msgAudio payload (29-byte
// header + big-endian int16 samples) against all pre-allocation wire equations
// and enqueues it with zero heap allocations.
func (a *Adapter) ParseAndWriteWireAudio(payload []byte, maxGen uint64) (bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.closed.Load() {
		if err := a.LastError(); err != nil {
			return false, err
		}
		return false, pcm.ErrSourceClosed
	}
	if !a.configured {
		return false, a.failProtocolLocked("wire audio before Configure")
	}
	if len(payload) < AudioHeaderBytes {
		return false, a.failProtocolLocked("truncated msgAudio header")
	}

	gen := binary.BigEndian.Uint64(payload[0:8])
	seq := binary.BigEndian.Uint64(payload[8:16])
	ptsNs := int64(binary.BigEndian.Uint64(payload[16:24]))
	frames := binary.BigEndian.Uint32(payload[24:28])
	flags := payload[28]

	if gen > maxGen {
		return false, a.failProtocolLocked("future generation in msgAudio")
	}
	if seq == 0 {
		return false, a.failProtocolLocked("zero wire seq")
	}
	if gen >= a.src.ActiveGeneration() {
		if gen > a.seqGen {
			a.seqGen = gen
			a.hasSeq = false
			a.lastSeq = 0
		}
		if a.hasSeq && seq <= a.lastSeq {
			return false, a.failProtocolLocked("non-increasing wire seq")
		}
	}
	if flags&^byte(AudioFlagDiscontinuity) != 0 {
		return false, a.failProtocolLocked("unknown msgAudio flags")
	}
	if frames < 1 || a.audioCfg.MaxChunkFrames <= 0 || uint64(frames) > uint64(a.audioCfg.MaxChunkFrames) {
		return false, a.failProtocolLocked("msgAudio frames out of bounds")
	}
	expectedBytes := uint64(AudioHeaderBytes) + uint64(frames)*uint64(a.audioCfg.Channels)*2
	if uint64(len(payload)) != expectedBytes {
		return false, a.failProtocolLocked("msgAudio byte length mismatch")
	}
	if ptsNs < 0 {
		return false, a.failProtocolLocked("negative wire PTS")
	}

	sampleCount := int(frames) * a.audioCfg.Channels
	samples := a.wireScratch[:sampleCount]
	raw := payload[AudioHeaderBytes:]
	for i := 0; i < sampleCount; i++ {
		samples[i] = int16(binary.BigEndian.Uint16(raw[i*2 : i*2+2]))
	}

	ok := a.writeLocked(AudioChunk{
		Gen:           gen,
		Seq:           seq,
		PTS:           time.Duration(ptsNs),
		Channels:      a.audioCfg.Channels,
		Samples:       samples,
		Discontinuity: (flags & AudioFlagDiscontinuity) != 0,
	})
	if err := a.LastError(); err != nil {
		return false, err
	}
	return ok, nil
}

// Flush advances the active audio generation and discards pre-seek samples.
func (a *Adapter) Flush(gen uint64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if gen > a.seqGen {
		a.seqGen = gen
		a.hasSeq = false
		a.lastSeq = 0
	}
	a.src.Flush(gen)
}

// SetPaused pauses or resumes audio playback without dropping buffered samples.
func (a *Adapter) SetPaused(paused bool) {
	a.src.SetPaused(paused)
}

// SetGain sets the linear volume in [0.0, 1.0] (unity-capped per trust rules).
func (a *Adapter) SetGain(g float64) {
	a.src.SetGain(float32(g))
}

// Close permanently closes the sink and silences output.
func (a *Adapter) Close() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.closed.Store(true)
	return a.src.Close()
}

// AudibleMediaTime returns (pts, gen, ok) at the master output Clock's audible
// frame, implementing AudioClock for timed video frame presentation.
func (a *Adapter) AudibleMediaTime() (pts time.Duration, gen uint64, ok bool) {
	if a.closed.Load() {
		return 0, 0, false
	}
	h := a.clockPtr.Load()
	if h == nil || h.clk == nil {
		return 0, 0, false
	}
	return a.src.AudibleMediaTimeGen(h.clk)
}

// UpstreamStateCheck references upstream.Idle so go mod tidy always retains the
// explicit MIT nimbleterminal.dev/ntmediabox/pkg/mediabox dependency.
func UpstreamStateCheck() upstream.State {
	return upstream.Idle
}
