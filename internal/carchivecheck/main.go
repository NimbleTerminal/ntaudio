// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

//go:build (darwin || ios) && cgo

// Command carchivecheck compiles ntaudio + output/apple into a static C archive
// (-buildmode=c-archive) for visionOS (xros, xrsimulator), iOS, and macOS,
// exporting all C ABI symbols declared in output/apple/ntaudio.h plus bridge
// helpers used by apple/NTAudio's XCTest suite and native host integration.
package main

/*
#include <stdint.h>
*/
import "C"

import (
	"context"
	"fmt"
	"math"
	"net"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/engine"
	"nimbleterminal.dev/ntaudio/engine/spatial"
	"nimbleterminal.dev/ntaudio/examples/piano-scene/scene"
	"nimbleterminal.dev/ntaudio/input"
	inapple "nimbleterminal.dev/ntaudio/input/apple"
	"nimbleterminal.dev/ntaudio/inst"
	"nimbleterminal.dev/ntaudio/inst/sf2"
	"nimbleterminal.dev/ntaudio/internal/testutil"
	"nimbleterminal.dev/ntaudio/midi"
	"nimbleterminal.dev/ntaudio/osc"
	"nimbleterminal.dev/ntaudio/osc/udp"
	"nimbleterminal.dev/ntaudio/output"
	"nimbleterminal.dev/ntaudio/output/apple"
	"nimbleterminal.dev/ntaudio/output/offline"
	"nimbleterminal.dev/ntaudio/seq"
	"nimbleterminal.dev/ntaudio/source/pcm"
)

var (
	bridgeMu       sync.Mutex
	bridgeOut      *apple.Output
	bridgeSR       *offline.SongRenderer
	bridgePiano    *scene.Session
	bridgeLiveEng  *engine.Engine
	bridgeLiveInst *engine.InstrumentSource
	bridgePCMSrc   *pcm.Source
	bridgePCMEng   *engine.Engine
	bridgeMicSt    *inapple.Stream
	bridgeMicPipe  *input.Pipe
	bridgeOSCSrv   *udp.Server
	bridgeGCStop   atomic.Bool
	bridgeGCWG     sync.WaitGroup
)

//export ntaudio_phase1_smoke_check
func ntaudio_phase1_smoke_check() C.int {
	clk := ntaudio.NewVirtualClock(ntaudio.SampleRate)
	var _ output.Output = offline.New()
	var _ inst.Instrument
	_ = sf2.DefaultSynthConfig()
	_ = midi.DefaultLimits()
	_ = seq.New(nil, seq.Config{SampleRate: clk.SampleRate()})
	return C.int(clk.SampleRate())
}

//export ntaudio_bridge_start_fixture
func ntaudio_bridge_start_fixture(gcStress C.int) C.int {
	smfBytes := testutil.MinimalFixtureSMF()
	sf2Bytes := testutil.MinimalPianoSF2()
	return startAppleSong(smfBytes, sf2Bytes, false, true, true, gcStress != 0)
}

//export ntaudio_bridge_start_lan_osc
func ntaudio_bridge_start_lan_osc(port C.int) C.int {
	if port < 0 || port > 65535 {
		return -1
	}
	smfBytes := testutil.MinimalFixtureSMF()
	sf2Bytes := testutil.MinimalPianoSF2()
	if rc := startAppleSong(smfBytes, sf2Bytes, false, true, false, false); rc != 0 {
		return rc
	}
	bridgeMu.Lock()
	defer bridgeMu.Unlock()
	if bridgeOut == nil || bridgeSR == nil {
		stopLocked()
		return -6
	}
	router := osc.NewRouter(osc.RouterConfig{
		Clock:     bridgeOut.Clock(),
		Transport: bridgeSR.Sequencer(),
	})
	router.RegisterInstrument("piano", 0)
	router.RegisterEmitter("piano", 0, nil, nil)
	bridgeSR.AttachProducer(router.Events())

	srv, err := udp.Listen(udp.Config{
		Addr:     fmt.Sprintf("0.0.0.0:%d", int(port)),
		AllowLAN: true,
		Router:   router,
	})
	if err != nil {
		stopLocked()
		return -7
	}
	bridgeOSCSrv = srv
	if ua, ok := srv.Addr().(*net.UDPAddr); ok {
		return C.int(ua.Port)
	}
	return 0
}

//export ntaudio_bridge_start_bytes
func ntaudio_bridge_start_bytes(
	midiPtr *C.uint8_t, midiLen C.int,
	sf2Ptr *C.uint8_t, sf2Len C.int,
	trimSilence C.int,
	loopSong C.int,
	gcStress C.int,
) C.int {
	const (
		maxBridgeMIDIBytes = 64 << 20
		maxBridgeSF2Bytes  = 256 << 20
	)
	if midiPtr == nil || midiLen <= 0 || int(midiLen) > maxBridgeMIDIBytes ||
		sf2Ptr == nil || sf2Len <= 0 || int(sf2Len) > maxBridgeSF2Bytes {
		return -1
	}
	smfBytes := C.GoBytes(unsafe.Pointer(midiPtr), midiLen)
	sf2Bytes := C.GoBytes(unsafe.Pointer(sf2Ptr), sf2Len)
	return startAppleSong(smfBytes, sf2Bytes, trimSilence != 0, loopSong != 0, true, gcStress != 0)
}

func startAppleSong(smfBytes, sf2Bytes []byte, trimSilence, loopSong, autoPlay, gcStress bool) C.int {
	bridgeMu.Lock()
	defer bridgeMu.Unlock()

	stopLocked()

	song, err := midi.Parse(smfBytes)
	if err != nil {
		return -2
	}
	if trimSilence {
		song = song.WithoutLeadingSilence()
	}
	font, err := sf2.ParseSoundFont(sf2Bytes)
	if err != nil {
		return -3
	}
	cfg := sf2.DefaultSynthConfig()
	cfg.MaxPolyphony = sf2.CompactMaxPolyphony
	sy, err := sf2.NewSynth(font, cfg)
	if err != nil {
		return -4
	}

	sr := offline.NewSongRenderer(song, sy, seq.Config{SampleRate: ntaudio.SampleRate})
	if loopSong && song.Duration() >= ntaudio.MinLoopDuration {
		sr.Sequencer().SetLoop(0, song.Duration(), true)
	}
	if autoPlay {
		sr.Sequencer().Play()
	}

	out := apple.New()
	if err := out.Start(sr, output.Config{SampleRate: ntaudio.SampleRate}); err != nil {
		_ = out.Close()
		return -5
	}

	bridgeOut = out
	bridgeSR = sr

	if gcStress {
		bridgeGCStop.Store(false)
		startBridgeGC(&bridgeGCStop, &bridgeGCWG)
	}
	return 0
}

type bridgeHeapNode struct {
	next *bridgeHeapNode
	pad  [64]byte
}

func startBridgeGC(stop *atomic.Bool, wg *sync.WaitGroup) {
	var anchor *bridgeHeapNode
	for i := 0; i < 250_000; i++ {
		anchor = &bridgeHeapNode{next: anchor}
	}
	for w := 0; w < 2; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			var local *bridgeHeapNode
			for !stop.Load() {
				for j := 0; j < 2048; j++ {
					local = &bridgeHeapNode{next: anchor}
				}
				if id == 0 {
					runtime.GC()
					time.Sleep(20 * time.Millisecond)
				} else {
					time.Sleep(5 * time.Millisecond)
				}
			}
			runtime.KeepAlive(anchor)
			runtime.KeepAlive(local)
		}(w)
	}
}

func stopLocked() {
	if bridgeOSCSrv != nil {
		_ = bridgeOSCSrv.Close()
		bridgeOSCSrv = nil
	}
	bridgeGCStop.Store(true)
	bridgeGCWG.Wait()
	if bridgeOut != nil {
		_ = bridgeOut.Close()
		bridgeOut = nil
	}
	bridgeSR = nil
	bridgePiano = nil
	bridgeLiveEng = nil
	bridgeLiveInst = nil
	if bridgeMicPipe != nil {
		_ = bridgeMicPipe.Close()
		bridgeMicPipe = nil
	}
	if bridgeMicSt != nil {
		_ = bridgeMicSt.Close()
		bridgeMicSt = nil
	}
	if bridgePCMSrc != nil {
		_ = bridgePCMSrc.Close()
		bridgePCMSrc = nil
	}
	bridgePCMEng = nil
}

//export ntaudio_bridge_start_piano_spatial
func ntaudio_bridge_start_piano_spatial() C.int {
	bridgeMu.Lock()
	defer bridgeMu.Unlock()
	stopLocked()

	song, err := midi.Parse(testutil.MinimalFixtureSMF())
	if err != nil {
		return -2
	}
	font, err := sf2.ParseSoundFont(testutil.MinimalPianoSF2())
	if err != nil {
		return -3
	}
	sess, err := scene.NewSession(scene.Config{
		Song:            song,
		Font:            font,
		MaxPolyphony:    sf2.CompactMaxPolyphony,
		ExternalSpatial: true,
		InitialPianoPos: [3]float64{0, 3.0, 0}, // 3m North -> (0, 0, -3) in Metal/AVFoundation
	})
	if err != nil {
		return -4
	}
	if song.Duration() >= ntaudio.MinLoopDuration {
		sess.Sequencer().SetLoop(0, song.Duration(), true)
	}
	sess.Sequencer().Play()

	out := apple.New()
	_ = out.EnsureStreamRing(scene.PianoStreamID)
	if err := out.Start(sess.Engine(), output.Config{
		SampleRate:        ntaudio.SampleRate,
		SystemSpatialized: true,
	}); err != nil {
		_ = out.Close()
		return -5
	}
	sess.BindClock(out.Clock())

	metals := sess.Coordinator().MetalEmitters()
	appleEm := make([]apple.EmitterState, len(metals))
	for i, m := range metals {
		appleEm[i] = apple.EmitterState{
			Pos:      m.Pos,
			Gain:     m.Gain,
			RefDist:  m.RefDist,
			MaxDist:  m.MaxDist,
			Rolloff:  m.Rolloff,
			StreamID: uint32(m.StreamID),
			Flags:    m.Flags,
		}
	}
	out.PublishEmitters(appleEm)

	bridgeOut = out
	bridgePiano = sess
	return 0
}

//export ntaudio_bridge_set_piano_emitter_gain
func ntaudio_bridge_set_piano_emitter_gain(gain C.float) C.int {
	bridgeMu.Lock()
	sess := bridgePiano
	out := bridgeOut
	bridgeMu.Unlock()
	if sess == nil || out == nil {
		return -1
	}
	metals := sess.Coordinator().MetalEmitters()
	appleEm := make([]apple.EmitterState, len(metals))
	for i, m := range metals {
		appleEm[i] = apple.EmitterState{
			Pos:      m.Pos,
			Gain:     float32(gain),
			RefDist:  m.RefDist,
			MaxDist:  m.MaxDist,
			Rolloff:  m.Rolloff,
			StreamID: uint32(m.StreamID),
			Flags:    m.Flags,
		}
	}
	out.PublishEmitters(appleEm)
	return 0
}

//export ntaudio_bridge_step_piano_max_sync_ms
func ntaudio_bridge_step_piano_max_sync_ms(activeKeysOut *C.int, eventsSyncedOut *C.uint64_t) C.double {
	bridgeMu.Lock()
	sess := bridgePiano
	out := bridgeOut
	bridgeMu.Unlock()
	if sess == nil || out == nil {
		return -1
	}
	snap := sess.StepFrame(out.Clock())
	if activeKeysOut != nil {
		*activeKeysOut = C.int(snap.ActiveKeyCount)
	}
	if eventsSyncedOut != nil {
		*eventsSyncedOut = C.uint64_t(snap.EventsSynced)
	}
	return C.double(snap.MaxSyncErrorMs)
}

//export ntaudio_bridge_start_live_graph
func ntaudio_bridge_start_live_graph() C.int {
	bridgeMu.Lock()
	defer bridgeMu.Unlock()
	stopLocked()

	song, err := midi.Parse(testutil.MinimalFixtureSMF())
	if err != nil {
		return -2
	}
	font, err := sf2.ParseSoundFont(testutil.MinimalPianoSF2())
	if err != nil {
		return -3
	}
	cfg := sf2.DefaultSynthConfig()
	cfg.MaxPolyphony = sf2.CompactMaxPolyphony
	sy, err := sf2.NewSynth(font, cfg)
	if err != nil {
		return -4
	}

	const instTarget ntaudio.TargetID = 1
	const emTarget ntaudio.TargetID = 10
	const streamID ntaudio.StreamID = 1

	sq := seq.New(song, seq.Config{SampleRate: ntaudio.SampleRate, Target: instTarget})
	if song.Duration() >= ntaudio.MinLoopDuration {
		sq.SetLoop(0, song.Duration(), true)
	}
	sq.Play()
	instSrc := engine.NewInstrumentSource(instTarget, sy, sq)

	eng := engine.New(engine.Config{SampleRate: ntaudio.SampleRate})
	gb := engine.NewGraphBuilder(engine.DefaultMaxBlockFrames)
	emParams := spatial.DefaultEmitterParams()
	emParams.Pos = [3]float32{0.0, 2.5, 0.0}
	emParams.Gain = 1.0
	gb.AddEmitter(emTarget, streamID, instSrc, 0, emParams, nil)
	eng.SwapGraph(gb.Build())

	out := apple.New()
	if err := out.Start(eng, output.Config{SampleRate: ntaudio.SampleRate}); err != nil {
		_ = out.Close()
		return -5
	}
	bridgeOut = out
	bridgeLiveEng = eng
	bridgeLiveInst = instSrc
	return 0
}

//export ntaudio_bridge_swap_live_graph_gain
func ntaudio_bridge_swap_live_graph_gain(newGain C.float) C.int {
	bridgeMu.Lock()
	eng := bridgeLiveEng
	instSrc := bridgeLiveInst
	bridgeMu.Unlock()
	if eng == nil || instSrc == nil {
		return -1
	}
	gb := engine.NewGraphBuilder(engine.DefaultMaxBlockFrames)
	emParams := spatial.DefaultEmitterParams()
	emParams.Pos = [3]float32{0.0, 2.5, 0.0}
	emParams.Gain = float32(newGain)
	gb.AddEmitter(10, 1, instSrc, 0, emParams, nil)
	eng.SwapGraph(gb.Build())
	return 0
}

//export ntaudio_bridge_start_pcm_stream
func ntaudio_bridge_start_pcm_stream(sourceID C.uint32_t, sampleRate C.int, channels C.int) C.int {
	bridgeMu.Lock()
	defer bridgeMu.Unlock()
	stopLocked()

	src, err := pcm.New(pcm.Config{
		SampleRate:     int(sampleRate),
		Channels:       int(channels),
		EngineRate:     ntaudio.SampleRate,
		JitterBuffer:   40 * time.Millisecond,
		BufferCapacity: 800 * time.Millisecond,
	})
	if err != nil {
		return -2
	}

	pcmNode := engine.NewPCMSourceNode(ntaudio.TargetID(sourceID+100), src)
	gb := engine.NewGraphBuilder(engine.DefaultMaxBlockFrames)
	gb.AddChannel(ntaudio.TargetID(sourceID+200), pcmNode, 0, 1.0, 0.0, nil)
	eng := engine.New(engine.Config{SampleRate: ntaudio.SampleRate})
	eng.SwapGraph(gb.Build())

	out := apple.New()
	out.RegisterPCMSource(uint32(sourceID), src)
	if err := out.Start(eng, output.Config{SampleRate: ntaudio.SampleRate}); err != nil {
		_ = out.Close()
		_ = src.Close()
		return -3
	}

	bridgeOut = out
	bridgePCMSrc = src
	bridgePCMEng = eng
	return 0
}

//export ntaudio_bridge_start_mic_loopback
func ntaudio_bridge_start_mic_loopback(sampleRate C.int, channels C.int) C.int {
	bridgeMu.Lock()
	defer bridgeMu.Unlock()
	stopLocked()

	micSt, err := inapple.Open(context.Background(), input.Config{
		SampleRate:   int(sampleRate),
		Channels:     int(channels),
		PeriodFrames: 256,
	})
	if err != nil {
		return -2
	}

	src, err := pcm.New(pcm.Config{
		SampleRate:     micSt.SampleRate(),
		Channels:       micSt.Channels(),
		EngineRate:     ntaudio.SampleRate,
		JitterBuffer:   20 * time.Millisecond,
		BufferCapacity: 500 * time.Millisecond,
	})
	if err != nil {
		_ = micSt.Close()
		return -3
	}

	pipe, err := input.PipeToPCMWithOptions(micSt, src, input.PipeOptions{
		PollInterval: 2 * time.Millisecond,
		ChunkFrames:  256,
	})
	if err != nil {
		_ = src.Close()
		_ = micSt.Close()
		return -4
	}

	pcmNode := engine.NewPCMSourceNode(501, src)
	gb := engine.NewGraphBuilder(engine.DefaultMaxBlockFrames)
	gb.AddChannel(502, pcmNode, 0, 1.0, 0.0, nil)
	eng := engine.New(engine.Config{SampleRate: ntaudio.SampleRate})
	eng.SwapGraph(gb.Build())

	out := apple.New()
	if err := out.Start(eng, output.Config{SampleRate: ntaudio.SampleRate}); err != nil {
		_ = out.Close()
		_ = pipe.Close()
		_ = src.Close()
		_ = micSt.Close()
		return -5
	}

	bridgeOut = out
	bridgePCMSrc = src
	bridgePCMEng = eng
	bridgeMicSt = micSt
	bridgeMicPipe = pipe
	return 0
}

//export ntaudio_bridge_mic_peak
func ntaudio_bridge_mic_peak() C.float {
	bridgeMu.Lock()
	st := bridgeMicSt
	bridgeMu.Unlock()
	if st == nil {
		return 0
	}
	lv := st.Levels()
	return C.float(max(lv.PeakL, lv.PeakR))
}

//export ntaudio_bridge_mic_pause
func ntaudio_bridge_mic_pause(paused C.int) C.int {
	bridgeMu.Lock()
	st := bridgeMicSt
	bridgeMu.Unlock()
	if st == nil {
		return -1
	}
	if paused != 0 {
		if err := st.Pause(); err != nil {
			return -2
		}
		return 0
	}
	if err := st.Resume(context.Background()); err != nil {
		return -3
	}
	return 0
}

//export ntaudio_bridge_mic_state
func ntaudio_bridge_mic_state() C.uint32_t {
	bridgeMu.Lock()
	st := bridgeMicSt
	bridgeMu.Unlock()
	if st == nil {
		return 0
	}
	return C.uint32_t(st.State())
}

//export ntaudio_bridge_mic_sample_rate
func ntaudio_bridge_mic_sample_rate() C.int {
	bridgeMu.Lock()
	st := bridgeMicSt
	bridgeMu.Unlock()
	if st == nil {
		return 0
	}
	return C.int(st.SampleRate())
}

//export ntaudio_bridge_bench_voices_us
func ntaudio_bridge_bench_voices_us(voices C.int, blocks C.int) C.double {
	const maxBenchVoices = 2048
	v := int(voices)
	if v <= 0 || v > maxBenchVoices {
		return -1
	}
	iters := int(blocks)
	if iters <= 0 {
		iters = 1000
	}
	font, err := sf2.ParseSoundFont(testutil.MinimalPianoSF2())
	if err != nil {
		return -2
	}

	gb := engine.NewGraphBuilder(engine.DefaultMaxBlockFrames)
	channels := [...]uint8{0, 1, 2, 3, 4, 5, 6, 7, 8, 10, 11, 12, 13, 14, 15}

	remaining := v
	synthIdx := 0
	for remaining > 0 {
		batch := min(remaining, sf2.DefaultMaxPolyphony)
		cfg := sf2.DefaultSynthConfig()
		cfg.SampleRate = ntaudio.SampleRate
		cfg.MaxPolyphony = sf2.DefaultMaxPolyphony
		cfg.EnableReverbAndChorus = true
		sy, err := sf2.NewSynth(font, cfg)
		if err != nil {
			return -3
		}
		started := 0
		for k := uint8(12); k < 108 && started < batch; k++ {
			for _, ch := range channels {
				if started >= batch {
					break
				}
				sy.Handle(ntaudio.Event{
					Kind: ntaudio.EventNoteOn,
					Chan: ch,
					A:    k,
					B:    96,
				})
				started++
			}
		}
		if started != batch {
			return -4
		}
		srcID := ntaudio.TargetID(synthIdx*2 + 1)
		emID := ntaudio.TargetID(synthIdx*2 + 2)
		streamID := ntaudio.StreamID(synthIdx + 1)
		instNode := engine.NewInstrumentSource(srcID, sy, nil)
		gb.AddEmitter(emID, streamID, instNode, 0, spatial.EmitterParams{
			Pos:     [3]float32{1.5, 3.0, 0.0},
			Gain:    0.85,
			RefDist: 1.0,
			MaxDist: 50.0,
			Rolloff: 1.0,
		}, nil)
		remaining -= batch
		synthIdx++
	}

	eng := engine.New(engine.Config{SampleRate: ntaudio.SampleRate})
	eng.SwapGraph(gb.Build())

	outL := make([]float32, 256)
	outR := make([]float32, 256)
	var peak float32
	for i := 0; i < 8; i++ {
		eng.Render(uint64(i*256), outL, outR)
		for j := range outL {
			al := float32(math.Abs(float64(outL[j])))
			ar := float32(math.Abs(float64(outR[j])))
			if al > peak {
				peak = al
			}
			if ar > peak {
				peak = ar
			}
		}
	}
	if peak <= 0.01 {
		return -5
	}
	t0 := time.Now()
	for i := 0; i < iters; i++ {
		eng.Render(uint64((i+8)*256), outL, outR)
	}
	elapsed := time.Since(t0)
	return C.double(float64(elapsed.Nanoseconds()) / float64(iters) / 1000.0)
}

//export ntaudio_bridge_is_playing
func ntaudio_bridge_is_playing() C.int {
	bridgeMu.Lock()
	sr := bridgeSR
	bridgeMu.Unlock()
	if sr == nil {
		return 0
	}
	if sr.Sequencer().Transport().Snapshot().Playing {
		return 1
	}
	return 0
}

//export ntaudio_bridge_osc_packets
func ntaudio_bridge_osc_packets() C.uint64_t {
	bridgeMu.Lock()
	srv := bridgeOSCSrv
	bridgeMu.Unlock()
	if srv == nil {
		return 0
	}
	return C.uint64_t(srv.Stats().PacketsReceived)
}

//export ntaudio_bridge_stop
func ntaudio_bridge_stop() {
	bridgeMu.Lock()
	defer bridgeMu.Unlock()
	stopLocked()
}

//export ntaudio_bridge_underruns
func ntaudio_bridge_underruns() C.uint64_t {
	bridgeMu.Lock()
	out := bridgeOut
	bridgeMu.Unlock()
	if out == nil {
		return 0
	}
	mr := out.MasterRingForTest()
	if mr == nil {
		return 0
	}
	return C.uint64_t(mr.Underruns())
}

//export ntaudio_bridge_audible_ms
func ntaudio_bridge_audible_ms() C.double {
	bridgeMu.Lock()
	out := bridgeOut
	bridgeMu.Unlock()
	if out == nil {
		return 0
	}
	return C.double(out.Clock().AudibleNow().Seconds() * 1000.0)
}

func main() {}
