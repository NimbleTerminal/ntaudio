// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package engine

import (
	"bytes"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gitlab.com/gomidi/midi/v2/smf"

	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/engine/spatial"
	"nimbleterminal.dev/ntaudio/inst/sf2"
	"nimbleterminal.dev/ntaudio/internal/testutil"
	"nimbleterminal.dev/ntaudio/midi"
	"nimbleterminal.dev/ntaudio/seq"
	"nimbleterminal.dev/ntaudio/source/pcm"
)

func TestEngineZeroAllocSpatialStreamsLimiterAndAtomicSwap(t *testing.T) {
	font, err := sf2.ParseSoundFont(testutil.MinimalPianoSF2())
	if err != nil {
		t.Fatal(err)
	}
	sy, err := sf2.NewSynth(font, sf2.DefaultSynthConfig())
	if err != nil {
		t.Fatal(err)
	}

	eng := New(Config{SampleRate: 48000})
	prod := eng.AddProducer(1024)

	instSrc := NewInstrumentSource(1, sy, nil)
	gb := NewGraphBuilder(512)
	emParams := spatial.DefaultEmitterParams()
	emParams.Pos = [3]float32{2.0, 0.0, 0.0} // Hard right (+X)
	gb.AddEmitter(10, 1, instSrc, 0, emParams, nil)
	eng.SwapGraph(gb.Build())

	prod.TryPush(ntaudio.NoteOnEvent(0, 1, 0, 60, 120))

	left := make([]float32, 256)
	right := make([]float32, 256)
	mono := make([]float32, 256)

	var frame uint64
	for i := 0; i < 4; i++ {
		eng.Render(frame, left, right)
		eng.RenderStream(1, frame, mono)
		frame += 256
	}

	// Right channel must dominate Left channel for +X emitter:
	ms := eng.MasterMeter().Snapshot()
	if ms.PeakR <= 0.01 || ms.PeakR <= ms.PeakL*5 {
		t.Fatalf("expected +X emitter to pan strongly Right, got PeakL=%f PeakR=%f", ms.PeakL, ms.PeakR)
	}
	var monoPeak float32
	for _, v := range mono {
		if math.Abs(float64(v)) > float64(monoPeak) {
			monoPeak = float32(math.Abs(float64(v)))
		}
	}
	if monoPeak <= 0.01 {
		t.Fatalf("expected non-silent pre-spatial RenderStream(1), got %f", monoPeak)
	}

	// Verify ExternalSpatial mode suppresses spatial emitters on Master while keeping RenderStream active:
	eng.SetExternalSpatial(true)
	eng.Render(frame, left, right)
	eng.RenderStream(1, frame, mono)
	frame += 256
	msExt := eng.MasterMeter().Snapshot()
	if msExt.PeakL != 0 || msExt.PeakR != 0 {
		t.Fatalf("expected Master silent when ExternalSpatial=true and only spatial emitters exist, got %+v", msExt)
	}
	eng.SetExternalSpatial(false)

	// Verify zero heap allocations on Render + RenderStream + ParamEvent updates:
	allocs := testing.AllocsPerRun(200, func() {
		prod.TryPush(ntaudio.ParamEvent(frame, 10, ntaudio.ParamPosX, -1.5))
		eng.Render(frame, left, right)
		eng.RenderStream(1, frame, mono)
		frame += 256
	})
	if allocs != 0 {
		t.Fatalf("Engine Render+RenderStream allocated %.2f objects/op; want 0", allocs)
	}

	// Verify Atomic Graph Swap preserves sounding instSrc without dropping voices:
	gb2 := NewGraphBuilder(512)
	emParams2 := spatial.DefaultEmitterParams()
	emParams2.Pos = [3]float32{-2.0, 0.0, 0.0} // Hard left (-X), reusing live instSrc!
	gb2.AddEmitter(10, 1, instSrc, 0, emParams2, nil)
	eng.SwapGraph(gb2.Build())

	eng.Render(frame, left, right)
	if eng.MasterMeter().Snapshot().PeakL <= 0.005 {
		t.Fatalf("expected sounding note to survive atomic SwapGraph, got %+v", eng.MasterMeter().Snapshot())
	}

	// Verify Master SoftLimiter holds full-scale noise strictly below 1.0:
	pcmSrc, err := pcm.New(pcm.Config{
		SampleRate:   48000,
		Channels:     2,
		JitterBuffer: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	loud := make([]float32, 512*2)
	for i := range loud {
		loud[i] = 4.0 // +12 dBFS hostile full-scale signal
	}
	if _, err := pcmSrc.WriteFloat32(loud, pcm.ChunkMeta{PTS: 0}); err != nil {
		t.Fatal(err)
	}

	gb3 := NewGraphBuilder(512)
	gb3.AddChannel(20, NewPCMSourceNode(20, pcmSrc), 0, 4.0, 0.0, nil)
	eng.SwapGraph(gb3.Build())
	eng.Render(frame+256, left, right)
	for i := range left {
		if math.Abs(float64(left[i])) >= 1.0 || math.Abs(float64(right[i])) >= 1.0 {
			t.Fatalf("SoftLimiter exceeded [-1, 1] at sample %d: L=%f R=%f", i, left[i], right[i])
		}
	}
}

type countingSourceNode struct {
	target       ntaudio.TargetID
	calls        int
	framesCalled int
}

func (c *countingSourceNode) TargetID() ntaudio.TargetID { return c.target }
func (c *countingSourceNode) HandleEvent(ntaudio.Event)  {}
func (c *countingSourceNode) ResetSession()              {}
func (c *countingSourceNode) RenderStereo(ctx BlockCtx, left, right []float32) {
	c.calls++
	c.framesCalled += ctx.Frames
	for i := 0; i < ctx.Frames; i++ {
		v := float32(float64((int(ctx.Start)+i)%251) / 500.0)
		left[i] = v
		right[i] = v
	}
}

func TestRenderStreamMultiChunkCacheAvoidsDuplicateSourceRender(t *testing.T) {
	// Nit 5 regression: when Engine.Render is called with > maxBlock frames (e.g. 8192 > 4096),
	// a subsequent RenderStream(id, start, mono8192) must hit the cached monoBuf without
	// calling SourceNode.RenderStereo a second time, and with 0 heap allocations.
	eng := New(Config{SampleRate: 48000, ExternalSpatial: true})
	src := &countingSourceNode{target: 1}
	gb := NewGraphBuilder(DefaultMaxBlockFrames) // maxBlock = 4096
	gb.AddEmitter(10, 1, src, 0, spatial.DefaultEmitterParams(), nil)
	eng.SwapGraph(gb.Build())

	const block = 8192
	left := make([]float32, block)
	right := make([]float32, block)
	mono := make([]float32, block)

	eng.Render(0, left, right)
	if src.framesCalled != block {
		t.Fatalf("expected Render(8192) to evaluate source for %d frames, got %d", block, src.framesCalled)
	}
	eng.RenderStream(1, 0, mono)
	if src.framesCalled != block {
		t.Fatalf("Nit 5: RenderStream(8192) re-evaluated SourceNode (%d total frames instead of %d cached)!", src.framesCalled, block)
	}
	for i := 0; i < block; i++ {
		want := float32(float64(i%251) / 500.0)
		if math.Abs(float64(mono[i]-want)) > 1e-6 {
			t.Fatalf("cached mono[%d] = %f, want %f", i, mono[i], want)
		}
	}

	var f uint64 = block
	allocs := testing.AllocsPerRun(50, func() {
		eng.Render(f, left, right)
		eng.RenderStream(1, f, mono)
		f += block
	})
	if allocs != 0 {
		t.Fatalf("8192-frame Render+RenderStream allocated %.2f objects/op; want 0", allocs)
	}

	// Multi-block overflow beyond len(em.monoBuf) AND beyond len(em.monoBuf)+len(em.overflowBuf)
	// with PreGain target = 0.5 (not 1.0) MUST NOT re-synthesize overflow blocks, MUST NOT apply
	// PreGain twice (0.5 -> 0.25), and MUST remain 0-alloc:
	em := eng.ActiveGraph().emitters[0]
	em.PreGain = NewGainRamp(0.5)
	startF := f
	for _, overflowBlock := range []int{
		len(em.monoBuf) + 3*DefaultMaxBlockFrames,
		len(em.monoBuf) + len(em.overflowBuf) + 3*DefaultMaxBlockFrames,
	} {
		bigL := make([]float32, overflowBlock)
		bigR := make([]float32, overflowBlock)
		bigMono := make([]float32, overflowBlock)
		src.calls = 0
		src.framesCalled = 0

		eng.Render(startF, bigL, bigR)
		eng.RenderStream(1, startF, bigMono)
		if src.framesCalled != overflowBlock {
			t.Fatalf("multi-block overflow (%d frames) evaluated source for %d frames, want %d",
				overflowBlock, src.framesCalled, overflowBlock)
		}
		for i := 0; i < overflowBlock; i++ {
			raw := float32(float64((int(startF)+i)%251) / 500.0)
			want := 0.5 * raw
			if math.Abs(float64(bigMono[i]-want)) > 1e-6 {
				t.Fatalf("overflow bigMono[%d] (total=%d monoBufCap=%d) = %f, want %f (double PreGain would be %f)",
					i, overflowBlock, len(em.monoBuf), bigMono[i], want, 0.25*raw)
			}
		}
		startF += uint64(overflowBlock)
		overflowAllocs := testing.AllocsPerRun(5, func() {
			eng.Render(startF, bigL, bigR)
			eng.RenderStream(1, startF, bigMono)
			startF += uint64(overflowBlock)
		})
		if overflowAllocs != 0 {
			t.Fatalf("overflow (%d frames) Render+RenderStream allocated %.2f objects/op; want 0",
				overflowBlock, overflowAllocs)
		}
	}

	// Mid-render ParamMute scheduled on the second overflow block must be preserved
	// accurately in RenderStream without re-evaluating SourceNode:
	prod := eng.AddProducer(16)
	midOverflowLen := len(em.monoBuf) + 3*DefaultMaxBlockFrames
	muteFrame := startF + uint64(len(em.monoBuf)+DefaultMaxBlockFrames)
	prod.TryPush(ntaudio.ParamEvent(muteFrame, 10, ntaudio.ParamMute, 1.0))
	midL := make([]float32, midOverflowLen)
	midR := make([]float32, midOverflowLen)
	midM := make([]float32, midOverflowLen)
	src.calls = 0
	src.framesCalled = 0
	eng.Render(startF, midL, midR)
	eng.RenderStream(1, startF, midM)
	if src.framesCalled != midOverflowLen {
		t.Fatalf("mid-overflow ParamMute evaluated source for %d frames, want %d", src.framesCalled, midOverflowLen)
	}
	firstOverflowSample := len(em.monoBuf) + 5
	wantPreMute := 0.5 * float32(float64((int(startF)+firstOverflowSample)%251)/500.0)
	if math.Abs(float64(midM[firstOverflowSample]-wantPreMute)) > 1e-6 {
		t.Fatalf("first overflow block before mute = %f, want %f", midM[firstOverflowSample], wantPreMute)
	}
	if midM[midOverflowLen-1] != 0 {
		t.Fatalf("third overflow block after mute ramp = %f, want 0", midM[midOverflowLen-1])
	}
}

func TestRenderStreamMultiBlockOverflowPCMEmitterNoDoubleConsume(t *testing.T) {
	const maxBlk = 512
	// Exercise both overflow tiers:
	// 1) len(monoBuf) + 3*maxBlock (multi-block overflow into overflowBuf)
	// 2) len(monoBuf) + len(overflowBuf) + 3*maxBlock (multi-block overflow into sourceSlots ring)
	for caseIdx := 0; caseIdx < 2; caseIdx++ {
		eng := New(Config{SampleRate: 48000, ExternalSpatial: true})
		pcmSrc, err := pcm.New(pcm.Config{
			SampleRate:             48000,
			Channels:               2,
			JitterBuffer:           time.Millisecond,
			BufferCapacity:         2 * time.Second,
			DisableDriftCorrection: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		pcmNode := NewPCMSourceNode(2, pcmSrc)

		gb := NewGraphBuilder(maxBlk)
		gb.SetEmitterCacheFrames(maxBlk * 2) // monoBuf = 1024 frames, overflowBuf = 4096 frames
		em := gb.AddEmitter(10, 1, pcmNode, 0, spatial.DefaultEmitterParams(), nil)
		em.PreGain = NewGainRamp(0.5)
		eng.SwapGraph(gb.Build())

		totalFrames := len(em.monoBuf) + 3*maxBlk
		if caseIdx == 1 {
			totalFrames = len(em.monoBuf) + len(em.overflowBuf) + 3*maxBlk
		}

		chunkPCM := make([]float32, 2048*2)
		for i := range chunkPCM {
			chunkPCM[i] = 0.4
		}
		var fed int
		for fed < totalFrames*8 {
			pts := time.Duration(fed) * time.Second / 48000
			if _, err := pcmSrc.WriteFloat32(chunkPCM, pcm.ChunkMeta{PTS: pts}); err != nil {
				t.Fatal(err)
			}
			fed += 2048
		}
		before := pcmSrc.BufferedFrames()

		left := make([]float32, totalFrames)
		right := make([]float32, totalFrames)
		mono := make([]float32, totalFrames)

		var cursor uint64
		eng.Render(cursor, left, right)
		afterRender := pcmSrc.BufferedFrames()
		eng.RenderStream(1, cursor, mono)
		afterStream := pcmSrc.BufferedFrames()

		if afterStream != afterRender {
			t.Fatalf("totalFrames=%d: RenderStream consumed %d extra PCM frames from ring (before=%d afterRender=%d afterStream=%d)",
				totalFrames, afterRender-afterStream, before, afterRender, afterStream)
		}
		consumed := before - afterStream
		if consumed < uint64(totalFrames) || consumed > uint64(totalFrames+4) {
			t.Fatalf("totalFrames=%d: unexpected PCM ring consumption %d frames, want %d..%d",
				totalFrames, consumed, totalFrames, totalFrames+4)
		}
		for i := range mono {
			if math.Abs(float64(mono[i]-0.2)) > 1e-4 {
				t.Fatalf("totalFrames=%d: mono[%d] = %f, want 0.2 (0.5 * 0.4)", totalFrames, i, mono[i])
			}
		}
		cursor += uint64(totalFrames)
		allocs := testing.AllocsPerRun(5, func() {
			eng.Render(cursor, left, right)
			eng.RenderStream(1, cursor, mono)
			cursor += uint64(totalFrames)
		})
		if allocs != 0 {
			t.Fatalf("totalFrames=%d: PCM overflow Render+RenderStream allocated %.2f objects/op; want 0",
				totalFrames, allocs)
		}
	}
}

func TestSharedSourceMaxBlock8192SingleRenderPerChunk(t *testing.T) {
	const maxBlk = 8192
	eng := New(Config{SampleRate: 48000})
	cntSrc := &countingSourceNode{target: 1}

	pcmSrc, err := pcm.New(pcm.Config{
		SampleRate:     48000,
		Channels:       2,
		JitterBuffer:   time.Millisecond,
		BufferCapacity: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	pcmData := make([]float32, maxBlk*2*2)
	for i := 0; i < maxBlk; i++ {
		pcmData[i*2] = 0.25
		pcmData[i*2+1] = 0.25
	}
	for i := maxBlk; i < maxBlk*2; i++ {
		pcmData[i*2] = 0.75
		pcmData[i*2+1] = 0.75
	}
	if _, err := pcmSrc.WriteFloat32(pcmData, pcm.ChunkMeta{PTS: 0}); err != nil {
		t.Fatal(err)
	}
	pcmNode := NewPCMSourceNode(2, pcmSrc)

	gb := NewGraphBuilder(maxBlk)
	gb.AddChannel(10, cntSrc, 0, 0.5, 0.0, nil)
	gb.AddChannel(11, cntSrc, 0, 0.5, 0.0, nil)
	gb.AddChannel(20, pcmNode, 0, 0.5, 0.0, nil)
	gb.AddChannel(21, pcmNode, 0, 0.5, 0.0, nil)
	eng.SwapGraph(gb.Build())

	left := make([]float32, maxBlk)
	right := make([]float32, maxBlk)
	eng.Render(0, left, right)

	if cntSrc.calls != 1 || cntSrc.framesCalled != maxBlk {
		t.Fatalf("shared countingSourceNode with maxBlock=%d: calls=%d frames=%d, want calls=1 frames=%d",
			maxBlk, cntSrc.calls, cntSrc.framesCalled, maxBlk)
	}
	// If pcmNode were double-rendered across ch20 and ch21, the second 8192-frame region (0.75) would have been consumed in chunk 0!
	if pcmSrc.BufferedFrames() < maxBlk-64 {
		t.Fatalf("shared PCMSourceNode with maxBlock=%d double-consumed ring: only %d frames remaining (want ~%d)",
			maxBlk, pcmSrc.BufferedFrames(), maxBlk)
	}
	// Also verify explicit SetMaxBlockFrames(8192) caches direct standalone RenderStereo calls:
	pcmNode.SetMaxBlockFrames(maxBlk)
	beforeDirect := pcmSrc.BufferedFrames()
	pcmNode.RenderStereo(BlockCtx{Start: maxBlk, Frames: maxBlk}, left, right)
	afterFirstDirect := pcmSrc.BufferedFrames()
	pcmNode.RenderStereo(BlockCtx{Start: maxBlk, Frames: maxBlk}, left, right)
	if pcmSrc.BufferedFrames() != afterFirstDirect || beforeDirect == afterFirstDirect {
		t.Fatalf("standalone PCMSourceNode.SetMaxBlockFrames(8192) missed block cache: %d -> %d -> %d",
			beforeDirect, afterFirstDirect, pcmSrc.BufferedFrames())
	}
}

type noteBalanceInst struct {
	active  [16][128]int
	noteOns int
	noteOff int
}

func (n *noteBalanceInst) Handle(ev ntaudio.Event) {
	ch := ev.Chan & 0x0F
	switch ev.Kind {
	case ntaudio.EventNoteOn:
		k := ev.A & 0x7F
		if ev.B > 0 {
			n.active[ch][k]++
			n.noteOns++
		} else if n.active[ch][k] > 0 {
			n.active[ch][k]--
			n.noteOff++
		}
	case ntaudio.EventNoteOff:
		k := ev.A & 0x7F
		if n.active[ch][k] > 0 {
			n.active[ch][k]--
			n.noteOff++
		}
	case ntaudio.EventCC:
		if ev.A == ntaudio.CCAllNotesOff || ev.A == ntaudio.CCAllSoundOff {
			for k := 0; k < 128; k++ {
				n.active[ch][k] = 0
			}
		}
	case ntaudio.EventAllNotesOff, ntaudio.EventAllSoundOff:
		if (ev.B & ntaudio.EventAllChannelsFlag) != 0 {
			n.active = [16][128]int{}
		} else {
			n.active[ch] = [128]int{}
		}
	case ntaudio.EventSystemReset:
		n.active = [16][128]int{}
	}
}
func (n *noteBalanceInst) Render(left, right []float32) { clear(left); clear(right) }
func (n *noteBalanceInst) Reset()                       { n.active = [16][128]int{} }
func (n *noteBalanceInst) SampleRate() int              { return 48000 }

func TestDense1msLoopWith16ChannelChaseDropsZeroEvents(t *testing.T) {
	// Build a song with 16-channel controller/program/pitch-bend setup before 1ms
	// and a dense chord burst inside [1ms, 2ms), looped at 1ms with first-attach chase:
	s := smf.New()
	s.TimeFormat = smf.MetricTicks(25000)
	var tr smf.Track
	tr.Add(0, smf.MetaTempo(2400.0)) // 1 tick = 1 us
	first := true
	addAtDelta := func(delta uint32, msg smf.Message) {
		tr.Add(delta, msg)
	}
	for ch := uint8(0); ch < 16; ch++ {
		d := uint32(0)
		if first {
			first = false
		}
		addAtDelta(d, smf.Message{0xC0 | ch, ch})
		addAtDelta(0, smf.Message{0xE0 | ch, 0x00, 0x48})
		addAtDelta(0, smf.Message{0xD0 | ch, 64})
		for cc := uint8(1); cc < 120; cc++ {
			if cc == 6 || cc == 32 || cc == 38 || cc == 98 || cc == 99 || cc == 100 || cc == 101 {
				continue
			}
			addAtDelta(0, smf.Message{0xB0 | ch, cc, 64})
		}
	}
	// At 1000 us (1 ms), trigger 16*8 = 128 notes, and release them at 1800 us (1.8 ms):
	addAtDelta(1000, smf.Message{0x90, 60, 100})
	for ch := uint8(0); ch < 16; ch++ {
		for k := uint8(0); k < 8; k++ {
			if ch == 0 && k == 0 {
				continue
			}
			addAtDelta(0, smf.Message{0x90 | ch, 60 + k, 100})
		}
	}
	addAtDelta(800, smf.Message{0x80, 60, 0})
	for ch := uint8(0); ch < 16; ch++ {
		for k := uint8(0); k < 8; k++ {
			if ch == 0 && k == 0 {
				continue
			}
			addAtDelta(0, smf.Message{0x80 | ch, 60 + k, 0})
		}
	}
	tr.Close(2000)
	if err := s.Add(tr); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if _, err := s.WriteTo(&buf); err != nil {
		t.Fatal(err)
	}
	song, err := midi.Parse(buf.Bytes(), midi.WithLimits(midi.Limits{MaxFileBytes: 1 << 20, MaxTracks: 4, MaxEvents: 100000}))
	if err != nil {
		t.Fatal(err)
	}

	for _, useDriver := range []bool{true, false} {
		sq := seq.New(song, seq.Config{SampleRate: 48000})
		sq.SetLoop(time.Millisecond, 2*time.Millisecond, true)
		sq.Play()

		instA := &noteBalanceInst{}
		instB := &noteBalanceInst{}
		srcA := NewInstrumentSource(1, instA, nil)
		srcB := NewInstrumentSource(2, instB, nil)
		var drv *SequencerDriver

		eng := New(Config{SampleRate: 48000})
		l := make([]float32, 256)
		r := make([]float32, 256)

		if useDriver {
			drv = NewSequencerDriver(sq)
			gb1 := NewGraphBuilder(256)
			gb1.AddSequencerFanout(drv, []*InstrumentSource{srcA})
			gb1.AddChannel(10, srcA, 0, 1.0, 0, nil)
			eng.SwapGraph(gb1.Build())
			eng.Render(0, l, r)

			// Attach srcB on frame 256 so first-attach EmitChaseAtFrame + tight 1ms loop burst hit seqEvents in one 256-frame Render!
			gb2 := NewGraphBuilder(256)
			gb2.AddSequencerFanout(drv, []*InstrumentSource{srcA, srcB})
			gb2.AddChannel(10, srcA, 0, 1.0, 0, nil)
			gb2.AddChannel(11, srcB, 0, 1.0, 0, nil)
			eng.SwapGraph(gb2.Build())
			eng.Render(256, l, r)
		} else {
			srcA.SetSequencer(sq)
			gb := NewGraphBuilder(256)
			gb.AddChannel(10, srcA, 0, 1.0, 0, nil)
			eng.SwapGraph(gb.Build())
			eng.Render(0, l, r)
			eng.Render(256, l, r)
		}

		if srcA.seqEvents.Drops() != 0 || srcB.seqEvents.Drops() != 0 {
			t.Fatalf("useDriver=%v: seqEvents dropped MIDI events: A=%d B=%d",
				useDriver, srcA.seqEvents.Drops(), srcB.seqEvents.Drops())
		}
		if instA.noteOns == 0 || instA.noteOff == 0 {
			t.Fatalf("useDriver=%v: expected NoteOns and NoteOffs, got on=%d off=%d",
				useDriver, instA.noteOns, instA.noteOff)
		}

		// Stop playback and render one more block; verify zero stuck voices on both synths!
		sq.Stop()
		eng.Render(512, l, r)
		for ch := 0; ch < 16; ch++ {
			for k := 0; k < 128; k++ {
				if instA.active[ch][k] != 0 || instB.active[ch][k] != 0 {
					t.Fatalf("useDriver=%v: stuck voice ch=%d key=%d activeA=%d activeB=%d",
						useDriver, ch, k, instA.active[ch][k], instB.active[ch][k])
				}
			}
		}
	}
}

func TestResetSessionConcurrentWithActiveProducersRaceFree(t *testing.T) {
	// Core Nit 2 regression: ResetSession() drains attached SPSC producer rings
	// from the consumer side instead of calling SPSC.Reset(), so live OSC/MIDI
	// producers concurrently calling TryPush never race with Output.Start.
	eng := New(Config{SampleRate: 48000})
	p1 := eng.AddProducer(256)
	p2 := eng.AddProducer(256)

	var stop atomic.Bool
	var wg sync.WaitGroup
	for _, p := range []*struct{ push func(ntaudio.Event) bool }{
		{push: p1.TryPush},
		{push: p2.TryPush},
	} {
		prod := p
		wg.Add(1)
		go func() {
			defer wg.Done()
			var f uint64
			for !stop.Load() {
				prod.push(ntaudio.NoteOnEvent(f, 1, 0, 60, 100))
				f++
			}
		}()
	}

	for i := 0; i < 300; i++ {
		eng.ResetSession()
	}
	stop.Store(true)
	wg.Wait()
	eng.ResetSession()
}

type engineRecordingInst struct {
	noteOns  [128]int
	lastProg int
	resets   int
}

func (r *engineRecordingInst) Handle(ev ntaudio.Event) {
	switch ev.Kind {
	case ntaudio.EventNoteOn:
		if ev.B > 0 {
			r.noteOns[ev.A&0x7F]++
		}
	case ntaudio.EventProgram:
		r.lastProg = int(ev.A & 0x7F)
	case ntaudio.EventSystemReset:
		r.lastProg = 0
	}
}

func (r *engineRecordingInst) Render(left, right []float32) {
	clear(left)
	clear(right)
}

func (r *engineRecordingInst) Reset() {
	r.resets++
	r.lastProg = 0
}

func (r *engineRecordingInst) SampleRate() int { return 48000 }

func buildEngineTestMIDI(t *testing.T, onsets []time.Duration) *midi.File {
	t.Helper()
	s := smf.New()
	s.TimeFormat = smf.MetricTicks(25000)
	var tr smf.Track
	tr.Add(0, smf.MetaTempo(2400.0)) // 25,000 us/qn => 1 tick = 1 us
	type rawEv struct {
		us   uint64
		data smf.Message
	}
	var raw []rawEv
	for i, d := range onsets {
		key := uint8(60 + (i % 48))
		onUs := uint64(d / time.Microsecond)
		offUs := onUs + 15000
		raw = append(raw,
			rawEv{us: onUs, data: smf.Message{0x90, key, 100}},
			rawEv{us: offUs, data: smf.Message{0x80, key, 0}},
		)
	}
	for i := 1; i < len(raw); i++ {
		for j := i; j > 0 && raw[j].us < raw[j-1].us; j-- {
			raw[j], raw[j-1] = raw[j-1], raw[j]
		}
	}
	var prev uint64
	for _, ev := range raw {
		tr.Add(uint32(ev.us-prev), ev.data)
		prev = ev.us
	}
	tr.Close(48000)
	if err := s.Add(tr); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if _, err := s.WriteTo(&buf); err != nil {
		t.Fatal(err)
	}
	parsed, err := midi.Parse(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

func TestEngineSessionRestartsSub64BlocksAndCompletedHistory(t *testing.T) {
	// 1. Sub-64-frame non-grid block sizes (480, 441, 471, 100) across Engine.ResetSession()
	// MUST deliver notes before blk, inside [blk, gridEnd), and after gridEnd EXACTLY ONCE
	// for both SequencerDriver fanout (2 synths) and direct InstrumentSource!
	for _, blk := range []int{480, 441, 471, 100} {
		gridEnd := ((blk + ntaudio.SynthBlockFrames - 1) / ntaudio.SynthBlockFrames) * ntaudio.SynthBlockFrames
		preFrame := blk / 2
		gapFrame := blk + (gridEnd-blk)/2
		postFrame := gridEnd + 40
		song := buildEngineTestMIDI(t, []time.Duration{
			time.Duration(math.Round(float64(preFrame) * 1e9 / 48000.0)),
			time.Duration(math.Round(float64(gapFrame) * 1e9 / 48000.0)),
			time.Duration(math.Round(float64(postFrame) * 1e9 / 48000.0)),
		})
		for _, direct := range []bool{false, true} {
			sq := seq.New(song, seq.Config{SampleRate: 48000})
			sq.Play()
			recA := &engineRecordingInst{lastProg: -1}
			recB := &engineRecordingInst{lastProg: -1}
			gb := NewGraphBuilder(1024)
			if direct {
				srcA := NewInstrumentSource(1, recA, sq)
				srcA.SetDefaultProgram(33, true)
				gb.AddChannel(1, srcA, 0, 1.0, 0.0, nil)
			} else {
				drv := NewSequencerDriver(sq)
				srcA := NewInstrumentSource(1, recA, nil)
				srcB := NewInstrumentSource(2, recB, nil)
				srcA.SetDefaultProgram(33, true)
				srcB.SetDefaultProgram(44, true)
				gb.AddSequencerFanout(drv, []*InstrumentSource{srcA, srcB})
				gb.AddChannel(1, srcA, 0, 1.0, 0.0, nil)
				gb.AddChannel(2, srcB, 0, 1.0, 0.0, nil)
			}
			eng := New(Config{SampleRate: 48000})
			eng.SwapGraph(gb.Build())

			l := make([]float32, blk)
			r := make([]float32, blk)
			eng.Render(0, l, r)
			if recA.noteOns[60] != 1 || recA.noteOns[61] != 0 {
				t.Fatalf("direct=%v blk=%d pre-restart: note60=%d (want 1) note61=%d (want 0)",
					direct, blk, recA.noteOns[60], recA.noteOns[61])
			}
			eng.ResetSession()
			if recA.lastProg != 33 || (!direct && recB.lastProg != 44) {
				t.Fatalf("direct=%v blk=%d: SetDefaultProgram not restored on ResetSession: progA=%d progB=%d",
					direct, blk, recA.lastProg, recB.lastProg)
			}
			var cf uint64
			for range 12 {
				eng.Render(cf, l, r)
				cf += uint64(blk)
			}
			for n := 0; n < 3; n++ {
				key := uint8(60 + n)
				if recA.noteOns[key] != 1 {
					t.Fatalf("direct=%v blk=%d: synth A note %d triggered %d times across restart, want 1",
						direct, blk, key, recA.noteOns[key])
				}
				if !direct && recB.noteOns[key] != 1 {
					t.Fatalf("direct=%v blk=%d: synth B note %d triggered %d times across restart, want 1",
						direct, blk, key, recB.noteOns[key])
				}
			}
		}
	}

	// 2. Engine.ResetSession passing ended frames into ResetSessionAt(ended) for pre-first-block
	// SequencerDriver and InstrumentSource, plus CompletedSessionFrames history ring:
	{
		song := buildEngineTestMIDI(t, []time.Duration{50 * time.Millisecond, 300 * time.Millisecond})
		eng := New(Config{SampleRate: 48000})
		l := make([]float32, 240)
		r := make([]float32, 240)

		wantEnds := []uint64{1200, 0, 3600, 480, 2400}
		var sumEnds uint64
		for ep, total := range wantEnds {
			for cf := uint64(0); cf < total; cf += 240 {
				eng.Render(cf, l, r)
			}
			if ep == 4 {
				// Before ResetSession on epoch 4 (ended == 2400 = 50ms), swap in a pre-first-block
				// SequencerDriver & InstrumentSource anchored at frame 0 (StartPos=100ms, Rate=2.0)
				// and verify Engine.ResetSession() advances both by 2400 frames (100ms media -> 200ms)!
				mkInitSnap := func() ntaudio.TransportSnapshot {
					var sn ntaudio.TransportSnapshot
					sn.Playing = true
					sn.Rate = 2.0
					sn.SampleRate = 48000
					sn.AnchorPos = 100 * time.Millisecond
					sn.SegmentCount = 1
					sn.Segments[0] = ntaudio.TransportSegment{
						Playing:   true,
						StartPos:  100 * time.Millisecond,
						EndPos:    time.Second,
						Rate:      2.0,
						SeekEpoch: 1,
					}
					return sn
				}
				sqDrv := seq.New(song, seq.Config{SampleRate: 48000})
				sqDrv.InitCommittedSnapshot(mkInitSnap(), 0)
				sqSrc := seq.New(song, seq.Config{SampleRate: 48000})
				sqSrc.InitCommittedSnapshot(mkInitSnap(), 0)

				drv := NewSequencerDriver(sqDrv)
				srcFan := NewInstrumentSource(1, &engineRecordingInst{}, nil)
				srcDir := NewInstrumentSource(2, &engineRecordingInst{}, sqSrc)
				gb := NewGraphBuilder(512)
				gb.AddSequencerFanout(drv, []*InstrumentSource{srcFan})
				gb.AddChannel(1, srcFan, 0, 1.0, 0.0, nil)
				gb.AddChannel(2, srcDir, 0, 1.0, 0.0, nil)
				eng.SwapGraph(gb.Build())

				eng.ResetSession()
				posDrv := sqDrv.Transport().Snapshot().PositionAtFrame(0)
				posSrc := sqSrc.Transport().Snapshot().PositionAtFrame(0)
				if math.Abs(float64(posDrv-200*time.Millisecond)) > float64(10*time.Microsecond) ||
					math.Abs(float64(posSrc-200*time.Millisecond)) > float64(10*time.Microsecond) {
					t.Fatalf("Engine.ResetSession pre-first-block ResetSessionAt(2400): drv=%v src=%v, want both 200ms",
						posDrv, posSrc)
				}
			} else {
				eng.ResetSession()
			}
			sumEnds += total
		}

		if eng.SessionEpoch() != 5 {
			t.Fatalf("SessionEpoch = %d, want 5", eng.SessionEpoch())
		}
		if eng.PrevSessionEndFrames() != 2400 {
			t.Fatalf("PrevSessionEndFrames = %d, want 2400", eng.PrevSessionEndFrames())
		}
		if eng.PriorSessionsRenderedFrames() != sumEnds {
			t.Fatalf("PriorSessionsRenderedFrames = %d, want %d", eng.PriorSessionsRenderedFrames(), sumEnds)
		}
		for ep, want := range wantEnds {
			got, ok := eng.CompletedSessionFrames(uint64(ep))
			if !ok || got != want {
				t.Fatalf("CompletedSessionFrames(%d) = (%d, %v), want (%d, true)", ep, got, ok, want)
			}
		}
		if _, ok := eng.CompletedSessionFrames(5); ok {
			t.Fatal("CompletedSessionFrames(current epoch 5) returned ok=true, want false")
		}

		// Wrap past 32 sessions and verify oldest epochs evict cleanly while newest 32 remain exact:
		for extra := 0; extra < 30; extra++ {
			eng.Render(0, l[:120], r[:120])
			eng.ResetSession()
		}
		curEp := eng.SessionEpoch() // 35
		if _, ok := eng.CompletedSessionFrames(0); ok {
			t.Fatal("expected epoch 0 to be evicted after 35 sessions (> 32 ring capacity)")
		}
		for ep := curEp - 32; ep < curEp; ep++ {
			got, ok := eng.CompletedSessionFrames(ep)
			if !ok {
				t.Fatalf("expected CompletedSessionFrames(%d) ok=true within latest 32 sessions", ep)
			}
			if ep >= 5 && got != 120 {
				t.Fatalf("CompletedSessionFrames(%d) = %d, want 120", ep, got)
			}
		}
	}
}
