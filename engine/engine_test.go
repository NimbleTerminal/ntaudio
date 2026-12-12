// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package engine

import (
	"bytes"
	"math"
	"runtime"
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

	// Multi-block overflow beyond g.wantMonoCap AND beyond g.wantMonoCap+g.wantOverflowCap
	// with PreGain target = 0.5 (not 1.0) MUST NOT re-synthesize overflow blocks, MUST NOT apply
	// PreGain twice (0.5 -> 0.25), and MUST remain 0-alloc:
	activeG := eng.ActiveGraph()
	em := activeG.emitters[0]
	monoCap := activeG.wantMonoCap
	overCap := activeG.wantOverflowCap
	em.PreGain = NewGainRamp(0.5)
	startF := f
	for _, overflowBlock := range []int{
		monoCap + 3*DefaultMaxBlockFrames,
		monoCap + overCap + 3*DefaultMaxBlockFrames,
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
					i, overflowBlock, monoCap, bigMono[i], want, 0.25*raw)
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
	midOverflowLen := monoCap + 3*DefaultMaxBlockFrames
	muteFrame := startF + uint64(monoCap+DefaultMaxBlockFrames)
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
	firstOverflowSample := monoCap + 5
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
		g := gb.Build()
		eng.SwapGraph(g)

		totalFrames := g.wantMonoCap + 3*maxBlk
		if caseIdx == 1 {
			totalFrames = g.wantMonoCap + g.wantOverflowCap + 3*maxBlk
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

func TestSequencerDriverSwapGraphReattachSilencesOrphanedSustainVoices(t *testing.T) {
	font, err := sf2.ParseSoundFont(testutil.MinimalPianoSF2())
	if err != nil {
		t.Fatal(err)
	}
	dryCfg := sf2.DefaultSynthConfig()
	dryCfg.EnableReverbAndChorus = false
	rawA, err := sf2.NewSynth(font, dryCfg)
	if err != nil {
		t.Fatal(err)
	}
	rawB, err := sf2.NewSynth(font, dryCfg)
	if err != nil {
		t.Fatal(err)
	}

	// Song: sustain pedal CC64=127 + chord at t=0, NoteOff + CC64=0 at t=100ms, silence from 100ms..1500ms.
	smfData := smf.New()
	smfData.TimeFormat = smf.MetricTicks(480) // 960 ticks = 1.0 s @ 120 BPM
	var tr smf.Track
	tr.Add(0, smf.MetaTempo(120.0))
	tr.Add(0, smf.Message{0xB0, ntaudio.CCSustainPedal, 127})
	tr.Add(0, smf.Message{0x90, 60, 110})
	tr.Add(0, smf.Message{0x90, 64, 110})
	tr.Add(96, smf.Message{0x90, 60, 0})
	tr.Add(0, smf.Message{0x90, 64, 0})
	tr.Add(0, smf.Message{0xB0, ntaudio.CCSustainPedal, 0})
	tr.Close(1344) // 1440 ticks = 1.5 s
	_ = smfData.Add(tr)
	var smfBuf bytes.Buffer
	if _, err := smfData.WriteTo(&smfBuf); err != nil {
		t.Fatal(err)
	}
	song, err := midi.Parse(smfBuf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	sq := seq.New(song, seq.Config{SampleRate: ntaudio.SampleRate})
	sq.Play()
	drv := NewSequencerDriver(sq)

	syA := NewInstrumentSource(10, rawA, nil)
	syB := NewInstrumentSource(11, rawB, nil)

	meterA := &AtomicMeter{}
	meterB := &AtomicMeter{}
	buildDual := func() *Graph {
		gb := NewGraphBuilder(DefaultMaxBlockFrames)
		bus := gb.AddBus(1, "synths", 1.0, nil)
		gb.AddSequencerFanout(drv, []*InstrumentSource{syA, syB})
		gb.AddChannel(101, syA, bus, 1.0, 0, meterA)
		gb.AddChannel(102, syB, bus, 1.0, 0, meterB)
		return gb.Build()
	}
	buildSoloA := func() *Graph {
		gb := NewGraphBuilder(DefaultMaxBlockFrames)
		bus := gb.AddBus(1, "synths", 1.0, nil)
		gb.AddSequencerFanout(drv, []*InstrumentSource{syA})
		gb.AddChannel(101, syA, bus, 1.0, 0, meterA)
		return gb.Build()
	}

	eng := New(Config{SampleRate: ntaudio.SampleRate})
	eng.SwapGraph(buildDual())

	l := make([]float32, 256)
	r := make([]float32, 256)
	var cursor uint64

	// 1. Render 50 ms (while both synths hold CC64=127 + active looping voices):
	for cursor < 2400 {
		eng.Render(cursor, l, r)
		cursor += 256
	}
	if meterB.Snapshot().PeakL < 0.01 {
		t.Fatal("expected syB to be sounding before SwapGraph detach")
	}

	// 2. Swap syB out of the graph across t=100ms (so syB misses NoteOff + CC64=0),
	// advancing past syA's release tail to t=1.0s:
	eng.SwapGraph(buildSoloA())
	for cursor < 48000 {
		eng.Render(cursor, l, r)
		cursor += 256
	}

	// 3. Swap syB back into the graph during the silent bar (t=1.0s): syB MUST NOT
	// resume screaming its orphaned voices from t=50ms, and Render must allocate 0 B/op.
	meterB.Snapshot() // clear meterB
	eng.SwapGraph(buildDual())

	allocs := testing.AllocsPerRun(10, func() {
		eng.Render(cursor, l, r)
		cursor += 256
	})
	if allocs != 0 {
		t.Fatalf("Engine.Render after fanout reattach allocated %v objects, want 0", allocs)
	}
	snapB := meterB.Snapshot()
	if snapB.PeakL > 1e-6 || snapB.PeakR > 1e-6 {
		t.Fatalf("reattached syB leaked stuck voices across SwapGraph: peak=(%f, %f), want 0", snapB.PeakL, snapB.PeakR)
	}
}

type fanoutTrackInst struct {
	active       [16][128]int
	prog         [16]uint8
	cc           [16][128]uint8
	noteOns      int
	noteOffs     int
	allSoundOffs int
	systemResets int
}

func (f *fanoutTrackInst) Handle(ev ntaudio.Event) {
	ch := ev.Chan & 0x0F
	switch ev.Kind {
	case ntaudio.EventProgram:
		f.prog[ch] = ev.A & 0x7F
	case ntaudio.EventCC:
		f.cc[ch][ev.A&0x7F] = ev.B & 0x7F
	case ntaudio.EventNoteOn:
		k := ev.A & 0x7F
		if ev.B == 0 {
			if f.active[ch][k] > 0 {
				f.active[ch][k]--
				f.noteOffs++
			}
		} else {
			f.active[ch][k]++
			f.noteOns++
		}
	case ntaudio.EventNoteOff:
		k := ev.A & 0x7F
		if f.active[ch][k] > 0 {
			f.active[ch][k]--
			f.noteOffs++
		}
	case ntaudio.EventAllSoundOff:
		f.allSoundOffs++
		if (ev.B & ntaudio.EventAllChannelsFlag) != 0 {
			f.active = [16][128]int{}
		} else {
			f.active[ch] = [128]int{}
		}
	case ntaudio.EventAllNotesOff:
		if (ev.B & ntaudio.EventAllChannelsFlag) != 0 {
			f.active = [16][128]int{}
		} else {
			f.active[ch] = [128]int{}
		}
	case ntaudio.EventSystemReset:
		f.systemResets++
		f.active = [16][128]int{}
		f.prog = [16]uint8{}
		f.cc = [16][128]uint8{}
	}
}

func (f *fanoutTrackInst) Render(left, right []float32) {
	activeVoices := 0
	for ch := 0; ch < 16; ch++ {
		for k := 0; k < 128; k++ {
			activeVoices += f.active[ch][k]
		}
	}
	if activeVoices == 0 {
		clear(left)
		clear(right)
		return
	}
	amp := float32(activeVoices) * 0.05 * (1.0 + float32(f.prog[0])*0.01)
	for i := range left {
		left[i] = amp
		if i < len(right) {
			right[i] = amp
		}
	}
}

func (f *fanoutTrackInst) Reset() {
	f.active = [16][128]int{}
	f.prog = [16]uint8{}
	f.cc = [16][128]uint8{}
}

func (f *fanoutTrackInst) SampleRate() int { return ntaudio.SampleRate }

func TestSequencerDriverReattachPreservesAudibleNowLiveEventsAndDropsPreDetachStaleEvents(t *testing.T) {
	// Song: NoteOn(60) at t=0, NoteOff(60) at t=100ms, silence thereafter.
	smfData := smf.New()
	smfData.TimeFormat = smf.MetricTicks(480)
	var tr smf.Track
	tr.Add(0, smf.MetaTempo(120.0))
	tr.Add(0, smf.Message{0x90, 60, 100})
	tr.Add(96, smf.Message{0x80, 60, 0})
	tr.Close(1920) // 2.0 s
	_ = smfData.Add(tr)
	var smfBuf bytes.Buffer
	if _, err := smfData.WriteTo(&smfBuf); err != nil {
		t.Fatal(err)
	}
	song, err := midi.Parse(smfBuf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	sq := seq.New(song, seq.Config{SampleRate: ntaudio.SampleRate})
	sq.Play()
	drv := NewSequencerDriver(sq)

	rawA := &fanoutTrackInst{}
	rawB := &fanoutTrackInst{}
	syA := NewInstrumentSource(10, rawA, nil)
	syB := NewInstrumentSource(11, rawB, nil)
	syB.SetDefaultProgram(4, true)

	meterB := &AtomicMeter{}
	buildDual := func() *Graph {
		gb := NewGraphBuilder(DefaultMaxBlockFrames)
		bus := gb.AddBus(1, "synths", 1.0, nil)
		gb.AddSequencerFanout(drv, []*InstrumentSource{syA, syB})
		gb.AddChannel(101, syA, bus, 1.0, 0, nil)
		gb.AddChannel(102, syB, bus, 1.0, 0, meterB)
		return gb.Build()
	}
	buildSoloA := func() *Graph {
		gb := NewGraphBuilder(DefaultMaxBlockFrames)
		bus := gb.AddBus(1, "synths", 1.0, nil)
		gb.AddSequencerFanout(drv, []*InstrumentSource{syA})
		gb.AddChannel(101, syA, bus, 1.0, 0, nil)
		return gb.Build()
	}

	eng := New(Config{SampleRate: ntaudio.SampleRate})
	ctrl := eng.AddProducer(64)
	eng.SwapGraph(buildDual())

	l := make([]float32, 256)
	r := make([]float32, 256)
	var cursor uint64
	for cursor < 2400 {
		eng.Render(cursor, l, r)
		cursor += 256
	}
	if rawB.active[0][60] != 1 {
		t.Fatalf("expected syB note 60 active before detach, got %d", rawB.active[0][60])
	}

	// Enqueue a past-due event (falling inside the detached interval [2560, 48128)) directly on syB
	// prior to detaching syB; reattach must drop it rather than rebasing and firing it late.
	syB.HandleEvent(ntaudio.NoteOnEvent(20000, 11, 0, 55, 100))

	// Detach syB across t=100ms NoteOff(60), advancing to t=1.0s (48,000 frames):
	eng.SwapGraph(buildSoloA())
	for cursor < 48000 {
		eng.Render(cursor, l, r)
		cursor += 256
	}

	// Reattach syB and push a ProgramEvent + NoteOn stamped at AudibleNow (< subStart)
	// in the same tick, simulating 100 ms render-ahead:
	audibleNow := cursor - 4800
	meterB.Snapshot()
	eng.SwapGraph(buildDual())
	_ = ctrl.TryPush(ntaudio.ProgramEvent(audibleNow, 11, 0, 24))
	_ = ctrl.TryPush(ntaudio.NoteOnEvent(audibleNow, 11, 0, 72, 100))

	eng.Render(cursor, l, r)
	cursor += 256

	if rawB.active[0][60] != 0 {
		t.Fatalf("expected orphaned note 60 silenced on reattach, got active=%d", rawB.active[0][60])
	}
	if rawB.prog[0] != 24 {
		t.Fatalf("expected AudibleNow ProgramEvent(24) preserved on reattach chunk, got prog=%d", rawB.prog[0])
	}
	if rawB.active[0][72] != 1 || meterB.Snapshot().PeakL <= 0 {
		t.Fatalf("expected AudibleNow NoteOn(72) heard on first reattach chunk, got active=%d", rawB.active[0][72])
	}

	// Advance past frame 60,000 and verify the pre-detach stale NoteOn(55) never fired,
	// while steady-state rendering remains zero-allocation:
	allocs := testing.AllocsPerRun(20, func() {
		eng.Render(cursor, l, r)
		cursor += 256
	})
	if allocs != 0 {
		t.Fatalf("Engine.Render allocated %v objects/op, want 0", allocs)
	}
	for cursor < 62000 {
		eng.Render(cursor, l, r)
		cursor += 256
	}
	if rawB.active[0][55] != 0 {
		t.Fatalf("expected pre-detach stale NoteOn(55) drained on detach, got active=%d", rawB.active[0][55])
	}
}

func TestSequencerDriverDuplicateFanoutTargetsPlayOnceWithoutSelfReset(t *testing.T) {
	smfData := smf.New()
	smfData.TimeFormat = smf.MetricTicks(480)
	var tr smf.Track
	tr.Add(0, smf.MetaTempo(120.0))
	tr.Add(0, smf.Message{0x90, 60, 100})
	tr.Add(960, smf.Message{0x80, 60, 0})
	tr.Close(960)
	_ = smfData.Add(tr)
	var smfBuf bytes.Buffer
	if _, err := smfData.WriteTo(&smfBuf); err != nil {
		t.Fatal(err)
	}
	song, err := midi.Parse(smfBuf.Bytes())
	if err != nil {
		t.Fatal(err)
	}

	for _, multiCall := range []bool{false, true} {
		sq := seq.New(song, seq.Config{SampleRate: ntaudio.SampleRate})
		sq.Play()
		drv := NewSequencerDriver(sq)

		rawA := &fanoutTrackInst{}
		rawB := &fanoutTrackInst{}
		rawC := &fanoutTrackInst{}
		syA := NewInstrumentSource(10, rawA, nil)
		syB := NewInstrumentSource(11, rawB, nil)
		syC := NewInstrumentSource(12, rawC, nil)

		meterA := &AtomicMeter{}
		gb := NewGraphBuilder(DefaultMaxBlockFrames)
		bus := gb.AddBus(1, "synths", 1.0, nil)
		if !multiCall {
			gb.AddSequencerFanout(drv, []*InstrumentSource{syA, syA})
			gb.AddChannel(101, syA, bus, 1.0, 0, meterA)
		} else {
			gb.AddSequencerFanout(drv, []*InstrumentSource{syA, syB})
			gb.AddSequencerFanout(drv, []*InstrumentSource{syA, syC})
			gb.AddChannel(101, syA, bus, 1.0, 0, meterA)
			gb.AddChannel(102, syB, bus, 1.0, 0, nil)
			gb.AddChannel(103, syC, bus, 1.0, 0, nil)
		}

		eng := New(Config{SampleRate: ntaudio.SampleRate})
		eng.SwapGraph(gb.Build())

		l := make([]float32, 256)
		r := make([]float32, 256)
		var cursor uint64
		for step := 0; step < 10; step++ {
			meterA.Snapshot()
			eng.Render(cursor, l, r)
			cursor += 256
			if meterA.Snapshot().PeakL <= 0 {
				t.Fatalf("multiCall=%v step=%d: duplicate fanout target syA went silent!", multiCall, step)
			}
		}
		if rawA.noteOns != 1 || rawA.systemResets != 0 || rawA.allSoundOffs != 0 {
			t.Fatalf("multiCall=%v: unexpected syA event counts: noteOns=%d resets=%d soundOffs=%d",
				multiCall, rawA.noteOns, rawA.systemResets, rawA.allSoundOffs)
		}
		if multiCall && (rawB.noteOns != 1 || rawC.noteOns != 1) {
			t.Fatalf("multiCall=true: expected coalesced fanout siblings syB/syC to each receive 1 NoteOn, got B=%d C=%d",
				rawB.noteOns, rawC.noteOns)
		}
	}
}

func TestSequencerDriverNonContiguousRenderPreservesHeldVoices(t *testing.T) {
	smfData := smf.New()
	smfData.TimeFormat = smf.MetricTicks(480)
	var tr smf.Track
	tr.Add(0, smf.MetaTempo(120.0))
	tr.Add(0, smf.Message{0x90, 60, 100})
	tr.Add(1920, smf.Message{0x80, 60, 0}) // held for 2.0 s
	tr.Close(1920)
	_ = smfData.Add(tr)
	var smfBuf bytes.Buffer
	if _, err := smfData.WriteTo(&smfBuf); err != nil {
		t.Fatal(err)
	}
	song, err := midi.Parse(smfBuf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	sq := seq.New(song, seq.Config{SampleRate: ntaudio.SampleRate})
	sq.Play()
	drv := NewSequencerDriver(sq)

	rawA := &fanoutTrackInst{}
	syA := NewInstrumentSource(10, rawA, nil)
	meterA := &AtomicMeter{}
	gb := NewGraphBuilder(DefaultMaxBlockFrames)
	bus := gb.AddBus(1, "synths", 1.0, nil)
	gb.AddSequencerFanout(drv, []*InstrumentSource{syA})
	gb.AddChannel(101, syA, bus, 1.0, 0, meterA)

	eng := New(Config{SampleRate: ntaudio.SampleRate})
	eng.SwapGraph(gb.Build())

	l := make([]float32, 256)
	r := make([]float32, 256)

	// Render initial block [0, 256), then skip ahead (underrun), repeat, and rewind:
	starts := []uint64{0, 1024, 1024, 512, 1280}
	for i, st := range starts {
		meterA.Snapshot()
		eng.Render(st, l, r)
		if rawA.active[0][60] != 1 || rawA.systemResets != 0 || rawA.allSoundOffs != 0 {
			t.Fatalf("call %d (start=%d): non-contiguous Render hard-reset fanout target: active=%d resets=%d soundOffs=%d",
				i, st, rawA.active[0][60], rawA.systemResets, rawA.allSoundOffs)
		}
		if meterA.Snapshot().PeakL <= 0 {
			t.Fatalf("call %d (start=%d): expected held voice to stay audible across non-contiguous Render", i, st)
		}
	}
}

func TestReattachLiveEventsPreserveOrderAtExactBoundaryFrame(t *testing.T) {
	smfData := smf.New()
	smfData.TimeFormat = smf.MetricTicks(480)
	var tr smf.Track
	tr.Add(0, smf.MetaTempo(120.0))
	tr.Add(0, smf.Message{0x90, 60, 100})
	tr.Add(96, smf.Message{0x80, 60, 0})
	tr.Close(1920)
	_ = smfData.Add(tr)
	var smfBuf bytes.Buffer
	if _, err := smfData.WriteTo(&smfBuf); err != nil {
		t.Fatal(err)
	}
	song, err := midi.Parse(smfBuf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	sq := seq.New(song, seq.Config{SampleRate: ntaudio.SampleRate})
	sq.Play()
	drv := NewSequencerDriver(sq)

	rawA := &fanoutTrackInst{}
	rawB := &fanoutTrackInst{}
	syA := NewInstrumentSource(10, rawA, nil)
	syB := NewInstrumentSource(11, rawB, nil)

	buildDual := func() *Graph {
		gb := NewGraphBuilder(DefaultMaxBlockFrames)
		bus := gb.AddBus(1, "synths", 1.0, nil)
		gb.AddSequencerFanout(drv, []*InstrumentSource{syA, syB})
		gb.AddChannel(101, syA, bus, 1.0, 0, nil)
		gb.AddChannel(102, syB, bus, 1.0, 0, nil)
		return gb.Build()
	}
	buildSoloA := func() *Graph {
		gb := NewGraphBuilder(DefaultMaxBlockFrames)
		bus := gb.AddBus(1, "synths", 1.0, nil)
		gb.AddSequencerFanout(drv, []*InstrumentSource{syA})
		gb.AddChannel(101, syA, bus, 1.0, 0, nil)
		return gb.Build()
	}

	eng := New(Config{SampleRate: ntaudio.SampleRate})
	ctrl := eng.AddProducer(64)
	eng.SwapGraph(buildDual())

	l := make([]float32, 256)
	r := make([]float32, 256)
	var cursor uint64
	for cursor < 2400 {
		eng.Render(cursor, l, r)
		cursor += 256
	}
	eng.SwapGraph(buildSoloA())
	for cursor < 48000 {
		eng.Render(cursor, l, r)
		cursor += 256
	}

	// Reattach syB and push NoteOn stamped at AudibleNow (< subStart) followed by
	// its matching NoteOff stamped at exactly subStart (cursor): NoteOn MUST fire
	// before NoteOff rather than getting a newer sequence number and sticking!
	audibleNow := cursor - 4800
	eng.SwapGraph(buildDual())
	_ = ctrl.TryPush(ntaudio.NoteOnEvent(audibleNow, 11, 0, 72, 100))
	_ = ctrl.TryPush(ntaudio.NoteOffEvent(cursor, 11, 0, 72, 0))

	eng.Render(cursor, l, r)
	if rawB.active[0][72] != 0 || rawB.noteOffs == 0 {
		t.Fatalf("NoteOn(AudibleNow) + NoteOff(subStart) fired out of order on reattach: active=%d noteOns=%d noteOffs=%d",
			rawB.active[0][72], rawB.noteOns, rawB.noteOffs)
	}
}

func TestSwapGraphStandaloneSourceSilencesHeldVoiceAndPreservesProgramAndCC(t *testing.T) {
	rawLive := &fanoutTrackInst{}
	syLive := NewInstrumentSource(10, rawLive, nil)
	meterLive := &AtomicMeter{}

	buildWithLive := func() *Graph {
		gb := NewGraphBuilder(DefaultMaxBlockFrames)
		gb.AddChannel(101, syLive, 0, 1.0, 0, meterLive)
		return gb.Build()
	}
	buildEmpty := func() *Graph {
		gb := NewGraphBuilder(DefaultMaxBlockFrames)
		return gb.Build()
	}

	eng := New(Config{SampleRate: ntaudio.SampleRate})
	ctrl := eng.AddProducer(64)
	eng.SwapGraph(buildWithLive())

	// Start a live note on Program 24 with its NoteOff scheduled at frame 4096,
	// plus a direct ProgramEvent(40) at frame 8192 and a past-due pre-detach NoteOn(55) at frame 5000:
	_ = ctrl.TryPush(ntaudio.ProgramEvent(0, 10, 0, 24))
	_ = ctrl.TryPush(ntaudio.NoteOnEvent(0, 10, 0, 60, 100))
	_ = ctrl.TryPush(ntaudio.NoteOffEvent(4096, 10, 0, 60, 0))
	syLive.HandleEvent(ntaudio.ProgramEvent(8192, 10, 0, 40))
	syLive.HandleEvent(ntaudio.NoteOnEvent(5000, 10, 0, 55, 100))

	l := make([]float32, 256)
	r := make([]float32, 256)
	var cursor uint64
	for cursor < 1024 {
		eng.Render(cursor, l, r)
		cursor += 256
	}
	if rawLive.active[0][60] != 1 || rawLive.prog[0] != 24 {
		t.Fatalf("expected active note 60 on prog 24 before detach, got active=%d prog=%d", rawLive.active[0][60], rawLive.prog[0])
	}

	// Swap syLive out across frame 4096 so its NoteOff passes while detached:
	eng.SwapGraph(buildEmpty())
	for cursor < 8192 {
		eng.Render(cursor, l, r)
		cursor += 256
	}

	// Swap syLive back in at frame 8192: held voice 60 must release immediately,
	// queued ProgramEvent(40) must NOT have been discarded on detach (nor wiped by SystemReset),
	// and pre-detach stale NoteOn(55) must have been dropped.
	meterLive.Snapshot()
	eng.SwapGraph(buildWithLive())
	eng.Render(cursor, l, r)
	cursor += 256

	if rawLive.active[0][60] != 0 {
		t.Fatalf("standalone reattached source leaked stuck note 60: active=%d", rawLive.active[0][60])
	}
	if rawLive.prog[0] != 40 {
		t.Fatalf("expected queued ProgramEvent(40) preserved across SwapGraph detach/reattach, got prog=%d", rawLive.prog[0])
	}
	for cursor < 11000 {
		eng.Render(cursor, l, r)
		cursor += 256
	}
	if rawLive.active[0][55] != 0 {
		t.Fatalf("expected pre-detach stale NoteOn(55) dropped on detach, got active=%d", rawLive.active[0][55])
	}
}

func TestGraphBuilderReuseDoesNotMutateOrRaceLiveGraph(t *testing.T) {
	smfData := smf.New()
	smfData.TimeFormat = smf.MetricTicks(480)
	var tr smf.Track
	tr.Add(0, smf.MetaTempo(120.0))
	for step := 0; step < 40; step++ {
		d := uint32(24)
		if step == 0 {
			d = 0
		}
		tr.Add(d, smf.Message{0x90, 60, 100})
		tr.Add(12, smf.Message{0x80, 60, 0})
	}
	tr.Close(48)
	_ = smfData.Add(tr)
	var smfBuf bytes.Buffer
	if _, err := smfData.WriteTo(&smfBuf); err != nil {
		t.Fatal(err)
	}
	song, err := midi.Parse(smfBuf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	sq := seq.New(song, seq.Config{SampleRate: ntaudio.SampleRate})
	sq.SetLoop(0, song.Duration(), true)
	sq.Play()
	drv := NewSequencerDriver(sq)

	rawA := &fanoutTrackInst{}
	rawB := &fanoutTrackInst{}
	syA := NewInstrumentSource(10, rawA, nil)
	syB := NewInstrumentSource(11, rawB, nil)

	// Pass a trailing nil in targets so the initial slice allocation has cap=2, len=1;
	// reusing gb with AddSequencerFanout(drv, {syB}) would overwrite g1's backing array
	// if Build() did not clone builder state.
	gb := NewGraphBuilder(256)
	bus := gb.AddBus(1, "synths", 1.0, nil)
	gb.AddSequencerFanout(drv, []*InstrumentSource{syA, nil})
	gb.AddChannel(101, syA, bus, 1.0, 0, nil)
	g1 := gb.Build()

	eng := New(Config{SampleRate: ntaudio.SampleRate})
	eng.SwapGraph(g1)

	var stopRender atomic.Bool
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		l := make([]float32, 256)
		r := make([]float32, 256)
		var cursor uint64
		for !stopRender.Load() {
			eng.Render(cursor, l, r)
			cursor += 256
			runtime.Gosched()
		}
	}()

	// Mutate the reused GraphBuilder concurrently while g1 is actively rendering:
	gb.AddSequencerFanout(drv, []*InstrumentSource{syB})
	gb.AddChannel(102, syB, bus, 0.8, 0.25, nil)
	gb.SetBusRouting(bus, true)
	g2 := gb.Build()

	time.Sleep(10 * time.Millisecond)
	stopRender.Store(true)
	wg.Wait()

	if rawB.noteOns != 0 {
		t.Fatalf("reusing GraphBuilder mutated live g1: syB received %d NoteOns before SwapGraph(g2)!", rawB.noteOns)
	}

	// Now swap g2 in and verify syB starts receiving fanout events cleanly:
	eng.SwapGraph(g2)
	l := make([]float32, 256)
	r := make([]float32, 256)
	base := eng.RenderedFrames()
	for step := 0; step < 20; step++ {
		eng.Render(base+uint64(step*256), l, r)
	}
	if rawB.noteOns == 0 {
		t.Fatal("expected syB to receive fanout NoteOns after SwapGraph(g2)")
	}
}

type compositeDelegatingSource struct {
	target ntaudio.TargetID
	inner  SourceNode
}

func (c *compositeDelegatingSource) TargetID() ntaudio.TargetID { return c.target }
func (c *compositeDelegatingSource) HandleEvent(ev ntaudio.Event) {
	c.inner.HandleEvent(ev)
}
func (c *compositeDelegatingSource) ResetSession() {
	c.inner.ResetSession()
}
func (c *compositeDelegatingSource) RenderStereo(ctx BlockCtx, left, right []float32) {
	c.inner.RenderStereo(ctx, left, right)
}

func TestSwapGraphDetachDoesNotRaceConcurrentCompositeOrExternalRender(t *testing.T) {
	// 1. Composite SourceNode delegation: moving an InstrumentSource from top-level
	// into a composite wrapper on the next chunk must preserve active notes and queued NoteOns.
	rawInner := &fanoutTrackInst{}
	syInner := NewInstrumentSource(10, rawInner, nil)

	gb1 := NewGraphBuilder(256)
	gb1.AddChannel(101, syInner, 0, 1.0, 0, nil)
	g1 := gb1.Build()

	gb2 := NewGraphBuilder(256)
	gb2.AddChannel(101, &compositeDelegatingSource{target: 10, inner: syInner}, 0, 1.0, 0, nil)
	g2 := gb2.Build()

	eng := New(Config{SampleRate: ntaudio.SampleRate})
	eng.SwapGraph(g1)

	syInner.HandleEvent(ntaudio.NoteOnEvent(0, 10, 0, 60, 100))
	syInner.HandleEvent(ntaudio.NoteOnEvent(300, 10, 0, 64, 100))

	l := make([]float32, 256)
	r := make([]float32, 256)
	eng.Render(0, l, r)
	if rawInner.active[0][60] != 1 {
		t.Fatalf("expected note 60 active in g1, got %d", rawInner.active[0][60])
	}

	eng.SwapGraph(g2)
	eng.Render(256, l, r)
	if rawInner.active[0][60] != 1 || rawInner.active[0][64] != 1 || rawInner.allSoundOffs != 0 {
		t.Fatalf("composite delegation lost active/queued notes across SwapGraph: n60=%d n64=%d soundOffs=%d",
			rawInner.active[0][60], rawInner.active[0][64], rawInner.allSoundOffs)
	}

	// 2. Concurrent SwapGraph detach on eng1 while eng2 actively renders and consumes liveQueue:
	rawShared := &fanoutTrackInst{}
	syShared := NewInstrumentSource(20, rawShared, nil)

	gbWith := NewGraphBuilder(256)
	gbWith.AddChannel(201, syShared, 0, 1.0, 0, nil)
	gWith := gbWith.Build()
	gEmpty := NewGraphBuilder(256).Build()

	eng1 := New(Config{SampleRate: ntaudio.SampleRate})
	eng2 := New(Config{SampleRate: ntaudio.SampleRate})
	eng2.SwapGraph(NewGraphBuilder(256).Build())

	gbEng2 := NewGraphBuilder(256)
	gbEng2.AddChannel(201, syShared, 0, 1.0, 0, nil)
	eng2.SwapGraph(gbEng2.Build())

	var stop atomic.Bool
	var iters atomic.Int64
	started := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		bufL := make([]float32, 256)
		bufR := make([]float32, 256)
		var frame uint64
		for !stop.Load() {
			syShared.HandleEvent(ntaudio.NoteOnEvent(frame+16, 20, 0, 60, 100))
			syShared.HandleEvent(ntaudio.NoteOffEvent(frame+128, 20, 0, 60, 0))
			eng2.Render(frame, bufL, bufR)
			frame += 256
			if iters.Add(1) == 1 {
				close(started)
			}
			runtime.Gosched()
		}
	}()

	<-started
	for i := 0; i < 128 || iters.Load() < 32; i++ {
		eng1.SwapGraph(gWith)
		eng1.SwapGraph(gEmpty)
		if i%16 == 0 {
			time.Sleep(100 * time.Microsecond)
		}
	}
	stop.Store(true)
	wg.Wait()

	if rawShared.noteOns == 0 || rawShared.noteOns != rawShared.noteOffs || rawShared.active[0][60] != 0 {
		t.Fatalf("concurrent SwapGraph detach corrupted eng2 liveQueue: ons=%d offs=%d active=%d",
			rawShared.noteOns, rawShared.noteOffs, rawShared.active[0][60])
	}
}

func TestSwapGraphOutAndBackBetweenRenderChunksPreservesQueuedNoteOns(t *testing.T) {
	smfData := smf.New()
	smfData.TimeFormat = smf.MetricTicks(480)
	var tr smf.Track
	tr.Add(0, smf.MetaTempo(120.0))
	tr.Close(1920)
	_ = smfData.Add(tr)
	var smfBuf bytes.Buffer
	if _, err := smfData.WriteTo(&smfBuf); err != nil {
		t.Fatal(err)
	}
	song, err := midi.Parse(smfBuf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	sq := seq.New(song, seq.Config{SampleRate: ntaudio.SampleRate})
	sq.Play()
	drv := NewSequencerDriver(sq)

	rawA := &fanoutTrackInst{}
	rawTine := &fanoutTrackInst{}
	rawLive := &fanoutTrackInst{}
	syA := NewInstrumentSource(10, rawA, nil)
	syTine := NewInstrumentSource(11, rawTine, nil)
	syLive := NewInstrumentSource(12, rawLive, nil)

	buildFull := func() *Graph {
		gb := NewGraphBuilder(256)
		gb.AddSequencerFanout(drv, []*InstrumentSource{syA, syTine})
		gb.AddChannel(101, syA, 0, 1.0, 0, nil)
		gb.AddChannel(102, syTine, 0, 1.0, 0, nil)
		gb.AddChannel(103, syLive, 0, 1.0, 0, nil)
		return gb.Build()
	}
	buildReduced := func() *Graph {
		gb := NewGraphBuilder(256)
		gb.AddSequencerFanout(drv, []*InstrumentSource{syA})
		gb.AddChannel(101, syA, 0, 1.0, 0, nil)
		return gb.Build()
	}

	eng := New(Config{SampleRate: ntaudio.SampleRate})
	eng.SwapGraph(buildFull())

	l := make([]float32, 256)
	r := make([]float32, 256)
	eng.Render(0, l, r)

	// Queue future NoteOns + NoteOffs, then swap syTine & syLive out and right back in
	// before any render chunk executes:
	syTine.HandleEvent(ntaudio.NoteOnEvent(300, 11, 0, 64, 100))
	syTine.HandleEvent(ntaudio.NoteOffEvent(700, 11, 0, 64, 0))
	syLive.HandleEvent(ntaudio.NoteOnEvent(300, 12, 0, 67, 100))
	syLive.HandleEvent(ntaudio.NoteOffEvent(700, 12, 0, 67, 0))

	eng.SwapGraph(buildReduced())
	eng.SwapGraph(buildFull())

	eng.Render(256, l, r) // [256, 512) -> NoteOns at 300 MUST fire!
	if rawTine.active[0][64] != 1 || rawTine.allSoundOffs != 0 || rawTine.systemResets != 0 {
		t.Fatalf("zero-chunk out-and-back SwapGraph dropped/reset fanout syTine: active=%d soundOffs=%d resets=%d",
			rawTine.active[0][64], rawTine.allSoundOffs, rawTine.systemResets)
	}
	if rawLive.active[0][67] != 1 || rawLive.allSoundOffs != 0 {
		t.Fatalf("zero-chunk out-and-back SwapGraph dropped/reset standalone syLive: active=%d soundOffs=%d",
			rawLive.active[0][67], rawLive.allSoundOffs)
	}

	eng.Render(512, l, r) // [512, 768) -> NoteOffs at 700 release cleanly!
	if rawTine.active[0][64] != 0 || rawLive.active[0][67] != 0 {
		t.Fatalf("expected NoteOffs at 700 to release voices: tine=%d live=%d",
			rawTine.active[0][64], rawLive.active[0][67])
	}
}

func TestBusStereoStageAndStripHandlesShareLiveStateAcrossSwapGraph(t *testing.T) {
	srcEm := &countingSourceNode{target: 1}
	srcCh := &countingSourceNode{target: 2}

	stage := &StereoStage{
		Target: 500,
		Kind:   StageGain,
		Gain:   NewGainRamp(1.0),
	}
	emMeter := &AtomicMeter{}
	chMeter := &AtomicMeter{}

	gb1 := NewGraphBuilder(256)
	bus1 := gb1.AddBus(1, "sub", 1.0, nil)
	gb1.AddBusStages(bus1, stage)
	emParams := spatial.DefaultEmitterParams()
	emParams.Pos = [3]float32{2.0, 0.0, 0.0} // Hard right (+X)
	em := gb1.AddEmitter(10, 1, srcEm, bus1, emParams, emMeter)
	ch := gb1.AddChannel(20, srcCh, bus1, 0.8, 0.0, chMeter)

	eng := New(Config{SampleRate: ntaudio.SampleRate})
	ctrl := eng.AddProducer(64)
	eng.SwapGraph(gb1.Build())

	// Send live ParamEvents targeting the bus insert stage (gain -> 0.2), emitter (PosX -> -2.0), and channel (gain -> 0.25):
	_ = ctrl.TryPush(ntaudio.ParamEvent(0, 500, ntaudio.ParamGain, 0.2))
	_ = ctrl.TryPush(ntaudio.ParamEvent(0, 10, ntaudio.ParamPosX, -2.0))
	_ = ctrl.TryPush(ntaudio.ParamEvent(0, 20, ntaudio.ParamGain, 0.25))

	l := make([]float32, 256)
	r := make([]float32, 256)
	eng.Render(0, l, r)
	eng.Render(256, l, r) // steady state after ramp completes

	// 1. Returned strip handles reflect live ParamEvent state directly:
	if em.Params.Pos[0] != -2.0 {
		t.Fatalf("expected live EmitterStrip handle Pos[0] == -2.0 after ParamEvent, got %f", em.Params.Pos[0])
	}
	if math.Abs(float64(ch.Gain.cur-0.25)) > 1e-5 {
		t.Fatalf("expected live ChannelStrip handle Gain == 0.25 after ParamEvent, got %f", ch.Gain.cur)
	}
	snapBeforeSwap := eng.MasterMeter().Snapshot()

	// 2. Rebuild a new Graph sharing the same *StereoStage and swap: stage gain MUST stay at 0.2 (no jump back to 1.0!):
	gb2 := NewGraphBuilder(256)
	bus2 := gb2.AddBus(1, "sub", 1.0, nil)
	gb2.AddBusStages(bus2, stage)
	gb2.AddChannel(20, srcCh, bus2, 0.25, 0.0, chMeter)
	gb2.AddEmitter(10, 1, srcEm, bus2, em.Params, emMeter)
	eng.SwapGraph(gb2.Build())

	eng.MasterMeter().Snapshot()
	eng.Render(512, l, r)
	snapAfterSwap := eng.MasterMeter().Snapshot()
	if math.Abs(float64(stage.Gain.cur-0.2)) > 1e-5 {
		t.Fatalf("shared StereoStage lost live gain across SwapGraph: cur=%f, want 0.2", stage.Gain.cur)
	}
	if snapAfterSwap.PeakL > snapBeforeSwap.PeakL*1.5 {
		t.Fatalf("bus output jumped after SwapGraph (stage gain reset): before=%f after=%f",
			snapBeforeSwap.PeakL, snapAfterSwap.PeakL)
	}

	// 3. Rebuilding from gb1 also preserves live em/ch/stage pointers without resetting them:
	eng.SwapGraph(gb1.Build())
	eng.MasterMeter().Snapshot()
	eng.Render(768, l, r)
	snapRebuilt := eng.MasterMeter().Snapshot()
	if snapRebuilt.PeakL <= snapRebuilt.PeakR {
		t.Fatalf("expected rebuilt gb1 graph to preserve emitter PosX=-2.0 (left > right): L=%f R=%f",
			snapRebuilt.PeakL, snapRebuilt.PeakR)
	}
}

func TestStandaloneSequencerAndDriverPreserveLookaheadNotesAcrossShortStepGap(t *testing.T) {
	// Song with 5 short notes spaced every 20 ms (t = 0, 20, 40, 60, 80 ms), all inside
	// Sequencer's 100 ms lookahead window from Chunk 0:
	smfData := smf.New()
	smfData.TimeFormat = smf.MetricTicks(500) // 1,000 ticks = 1.0 s @ 120 BPM (1 tick = 1 ms)
	var tr smf.Track
	tr.Add(0, smf.MetaTempo(120.0))
	for i := 0; i < 5; i++ {
		d := uint32(10)
		if i == 0 {
			d = 0
		}
		tr.Add(d, smf.Message{0x90, uint8(60 + i), 100})
		tr.Add(10, smf.Message{0x80, uint8(60 + i), 0})
	}
	tr.Close(200)
	_ = smfData.Add(tr)
	var smfBuf bytes.Buffer
	if _, err := smfData.WriteTo(&smfBuf); err != nil {
		t.Fatal(err)
	}
	song, err := midi.Parse(smfBuf.Bytes())
	if err != nil {
		t.Fatal(err)
	}

	for _, useDriver := range []bool{false, true} {
		sq := seq.New(song, seq.Config{SampleRate: ntaudio.SampleRate})
		sq.Play()

		raw := &fanoutTrackInst{}
		var sy *InstrumentSource
		var drv *SequencerDriver
		if useDriver {
			drv = NewSequencerDriver(sq)
			sy = NewInstrumentSource(10, raw, nil)
		} else {
			sy = NewInstrumentSource(10, raw, sq)
		}

		buildWith := func() *Graph {
			gb := NewGraphBuilder(256)
			if useDriver {
				gb.AddSequencerFanout(drv, []*InstrumentSource{sy})
			}
			gb.AddChannel(101, sy, 0, 1.0, 0, nil)
			return gb.Build()
		}
		gEmpty := NewGraphBuilder(256).Build()

		eng := New(Config{SampleRate: ntaudio.SampleRate})
		eng.SwapGraph(buildWith())

		l := make([]float32, 256)
		r := make([]float32, 256)

		// Chunk 0 [0, 256) (~5.3 ms): plays note 0 (t=0) and pre-populates lookahead through ~105 ms (notes 1..4)!
		eng.Render(0, l, r)
		if raw.noteOns != 1 {
			t.Fatalf("useDriver=%v: expected 1 NoteOn in chunk 0, got %d", useDriver, raw.noteOns)
		}

		// Swap out for 1 chunk [256, 512) (5.3..10.7 ms — between note 0 and note 1 at 20 ms):
		eng.SwapGraph(gEmpty)
		eng.Render(256, l, r)

		// Swap back in at [512, 768) (10.7 ms) and render through 100 ms (frame 4800):
		// Notes 1..4 (at 20, 40, 60, 80 ms) MUST all still play!
		eng.SwapGraph(buildWith())
		for frame := uint64(512); frame < 5120; frame += 256 {
			eng.Render(frame, l, r)
		}
		if raw.noteOns != 5 {
			t.Fatalf("useDriver=%v: short render gap dropped lookahead notes: got %d NoteOns, want 5",
				useDriver, raw.noteOns)
		}
	}
}

type subChunkingCompositeSource struct {
	target ntaudio.TargetID
	inner  SourceNode
}

func (s *subChunkingCompositeSource) TargetID() ntaudio.TargetID { return s.target }
func (s *subChunkingCompositeSource) HandleEvent(ev ntaudio.Event) {
	s.inner.HandleEvent(ev)
}
func (s *subChunkingCompositeSource) ResetSession() {
	s.inner.ResetSession()
}
func (s *subChunkingCompositeSource) RenderStereo(ctx BlockCtx, left, right []float32) {
	half := ctx.Frames / 2
	if half <= 0 {
		s.inner.RenderStereo(ctx, left, right)
		return
	}
	ctx1 := ctx
	ctx1.Frames = half
	s.inner.RenderStereo(ctx1, left[:half], right[:half])

	ctx2 := ctx
	ctx2.Start = ctx.Start + uint64(half)
	ctx2.Frames = ctx.Frames - half
	s.inner.RenderStereo(ctx2, left[half:ctx.Frames], right[half:ctx.Frames])
}

func TestSubChunkingCompositeSourceDoesNotTriggerStepGap(t *testing.T) {
	smfData := smf.New()
	smfData.TimeFormat = smf.MetricTicks(480)
	var tr smf.Track
	tr.Add(0, smf.MetaTempo(120.0))
	tr.Add(0, smf.Message{0x90, 60, 100})
	tr.Add(960, smf.Message{0x80, 60, 0})
	tr.Close(960)
	_ = smfData.Add(tr)
	var smfBuf bytes.Buffer
	if _, err := smfData.WriteTo(&smfBuf); err != nil {
		t.Fatal(err)
	}
	song, err := midi.Parse(smfBuf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	sq := seq.New(song, seq.Config{SampleRate: ntaudio.SampleRate})
	sq.Play()
	drv := NewSequencerDriver(sq)

	rawDriven := &fanoutTrackInst{}
	rawLive := &fanoutTrackInst{}
	syDriven := NewInstrumentSource(10, rawDriven, nil)
	syLive := NewInstrumentSource(11, rawLive, nil)

	gb := NewGraphBuilder(256)
	gb.AddSequencerFanout(drv, []*InstrumentSource{syDriven})
	gb.AddChannel(101, &subChunkingCompositeSource{target: 10, inner: syDriven}, 0, 1.0, 0, nil)
	gb.AddChannel(102, &subChunkingCompositeSource{target: 11, inner: syLive}, 0, 1.0, 0, nil)

	eng := New(Config{SampleRate: ntaudio.SampleRate})
	eng.SwapGraph(gb.Build())
	syLive.HandleEvent(ntaudio.NoteOnEvent(0, 11, 0, 67, 100))

	l := make([]float32, 256)
	r := make([]float32, 256)
	for step := 0; step < 6; step++ {
		eng.Render(uint64(step*256), l, r)
		if rawDriven.active[0][60] != 1 || rawDriven.allSoundOffs != 0 || rawDriven.systemResets != 0 {
			t.Fatalf("step %d: sub-chunking composite reset driven source: active=%d soundOffs=%d resets=%d",
				step, rawDriven.active[0][60], rawDriven.allSoundOffs, rawDriven.systemResets)
		}
		if rawLive.active[0][67] != 1 || rawLive.allSoundOffs != 0 {
			t.Fatalf("step %d: sub-chunking composite reset standalone source: active=%d soundOffs=%d",
				step, rawLive.active[0][67], rawLive.allSoundOffs)
		}
		if l[64] == 0 || l[192] == 0 {
			t.Fatalf("step %d: expected non-zero audio in both sub-chunks, got l[64]=%f l[192]=%f", step, l[64], l[192])
		}
	}
}

func TestRepeatedStartFrameWithoutResetSessionDoesNotReplayStaleSourceCache(t *testing.T) {
	smfData := smf.New()
	smfData.TimeFormat = smf.MetricTicks(480)
	var tr smf.Track
	tr.Add(0, smf.MetaTempo(120.0))
	tr.Add(0, smf.Message{0x90, 60, 100})
	tr.Close(960)
	_ = smfData.Add(tr)
	var smfBuf bytes.Buffer
	if _, err := smfData.WriteTo(&smfBuf); err != nil {
		t.Fatal(err)
	}
	song, err := midi.Parse(smfBuf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	sq := seq.New(song, seq.Config{SampleRate: ntaudio.SampleRate})
	sq.Play()
	drv := NewSequencerDriver(sq)

	rawDriven := &fanoutTrackInst{}
	syDriven := NewInstrumentSource(10, rawDriven, nil)
	meterDriven := &AtomicMeter{}

	pcmSrc, err := pcm.New(pcm.Config{
		SampleRate:   48000,
		Channels:     2,
		EngineRate:   48000,
		JitterBuffer: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pcmSrc.Close()
	pcmBuf := make([]float32, 512*2)
	for i := 0; i < 256*2; i++ {
		pcmBuf[i] = 0.6
	}
	for i := 256 * 2; i < 512*2; i++ {
		pcmBuf[i] = 0.1
	}
	if _, err := pcmSrc.WriteFloat32(pcmBuf, pcm.ChunkMeta{PTS: 0}); err != nil {
		t.Fatal(err)
	}
	pcmNode := NewPCMSourceNode(20, pcmSrc)
	meterPCM := &AtomicMeter{}

	gb := NewGraphBuilder(256)
	gb.AddSequencerFanout(drv, []*InstrumentSource{syDriven})
	gb.AddChannel(101, syDriven, 0, 1.0, 0, meterDriven)
	gb.AddChannel(102, pcmNode, 0, 1.0, 0, meterPCM)

	eng := New(Config{SampleRate: ntaudio.SampleRate})
	eng.SwapGraph(gb.Build())

	l := make([]float32, 256)
	r := make([]float32, 256)

	// Call 1 at start = 0: syDriven sounds note 60, pcmNode drains first 256 frames (~0.6):
	eng.Render(0, l, r)
	if meterDriven.Snapshot().PeakL <= 0 {
		t.Fatal("expected driven source audible on first Render(0)")
	}
	firstPCMPeak := meterPCM.Snapshot().PeakL
	if firstPCMPeak < 0.4 {
		t.Fatalf("expected first PCM block peak >= 0.4, got %f", firstPCMPeak)
	}

	// Release note 60 on syDriven and call Render(0) AGAIN without ResetSession:
	// Both syDriven and pcmNode MUST synthesize fresh audio rather than replaying stale block cache!
	syDriven.HandleEvent(ntaudio.NoteOffEvent(0, 10, 0, 60, 0))
	eng.Render(0, l, r)
	if got := meterDriven.Snapshot().PeakL; got != 0 {
		t.Fatalf("fanout target replayed stale block cache on repeated start frame: PeakL=%f, want 0", got)
	}
	if got := meterPCM.Snapshot().PeakL; got >= 0.3 {
		t.Fatalf("PCMSourceNode replayed stale block cache on repeated start frame: PeakL=%f, want ~0.1", got)
	}
}

func TestGraphBuilderRebuildPreservesLiveBusGainAndMute(t *testing.T) {
	src1 := &countingSourceNode{target: 1}
	src2 := &countingSourceNode{target: 2}

	busMeter := &AtomicMeter{}
	gb := NewGraphBuilder(256)
	busIdx := gb.AddBus(300, "synths", 1.0, busMeter)
	gb.AddChannel(101, src1, busIdx, 1.0, 0.0, nil)

	eng := New(Config{SampleRate: ntaudio.SampleRate})
	ctrl := eng.AddProducer(64)
	eng.SwapGraph(gb.Build())

	l := make([]float32, 256)
	r := make([]float32, 256)

	// 1. Set bus gain to 0.2 via ParamEvent and render to steady state:
	_ = ctrl.TryPush(ntaudio.ParamEvent(0, 300, ntaudio.ParamGain, 0.2))
	eng.Render(0, l, r)
	busMeter.Snapshot()
	eng.Render(256, l, r)
	steadyLowPeak := busMeter.Snapshot().PeakL
	if steadyLowPeak <= 0 || steadyLowPeak > 0.15 {
		t.Fatalf("expected attenuated bus peak (<= 0.15) at gain=0.2, got %f", steadyLowPeak)
	}

	// Rebuild from the same GraphBuilder with an identical silent channel added;
	// bus gain MUST remain 0.2 rather than jumping back to 1.0!
	gb.AddChannel(102, src2, busIdx, 0.0, 0.0, nil)
	eng.SwapGraph(gb.Build())
	busMeter.Snapshot()
	eng.Render(512, l, r)
	afterRebuildPeak := busMeter.Snapshot().PeakL
	if afterRebuildPeak > steadyLowPeak*1.25 {
		t.Fatalf("rebuilding from GraphBuilder reset live bus gain: before=%f after=%f",
			steadyLowPeak, afterRebuildPeak)
	}

	// 2. Mute the bus via ParamMute=1.0, rebuild from gb again, and verify it stays muted:
	_ = ctrl.TryPush(ntaudio.ParamEvent(768, 300, ntaudio.ParamMute, 1.0))
	eng.Render(768, l, r)
	busMeter.Snapshot()
	eng.Render(1024, l, r)
	if got := busMeter.Snapshot().PeakL; got != 0 {
		t.Fatalf("expected muted bus PeakL=0, got %f", got)
	}

	gb.AddChannel(103, src2, busIdx, 0.0, 0.0, nil)
	eng.SwapGraph(gb.Build())
	busMeter.Snapshot()
	eng.Render(1280, l, r)
	if got := busMeter.Snapshot().PeakL; got != 0 {
		t.Fatalf("rebuilding from GraphBuilder unmuted live bus: PeakL=%f, want 0", got)
	}
}

func TestSwapGraphNilAndRestoreResetsOrphanedVoicesAndDropsPreDetachNoteOns(t *testing.T) {
	smfData := smf.New()
	smfData.TimeFormat = smf.MetricTicks(480)
	var tr smf.Track
	tr.Add(0, smf.MetaTempo(120.0))
	tr.Add(0, smf.Message{0xB0, ntaudio.CCSustainPedal, 127})
	tr.Add(0, smf.Message{0x90, 60, 100})
	tr.Add(96, smf.Message{0x80, 60, 0})
	tr.Add(0, smf.Message{0xB0, ntaudio.CCSustainPedal, 0})
	tr.Close(1920)
	_ = smfData.Add(tr)
	var smfBuf bytes.Buffer
	if _, err := smfData.WriteTo(&smfBuf); err != nil {
		t.Fatal(err)
	}
	song, err := midi.Parse(smfBuf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	sq := seq.New(song, seq.Config{SampleRate: ntaudio.SampleRate})
	sq.Play()
	drv := NewSequencerDriver(sq)

	rawDriven := &fanoutTrackInst{}
	rawLive := &fanoutTrackInst{}
	syDriven := NewInstrumentSource(10, rawDriven, nil)
	syLive := NewInstrumentSource(11, rawLive, nil)

	meterDriven := &AtomicMeter{}
	meterLive := &AtomicMeter{}
	gb := NewGraphBuilder(256)
	gb.AddSequencerFanout(drv, []*InstrumentSource{syDriven})
	gb.AddChannel(101, syDriven, 0, 1.0, 0, meterDriven)
	gb.AddChannel(102, syLive, 0, 1.0, 0, meterLive)
	g := gb.Build()

	eng := New(Config{SampleRate: ntaudio.SampleRate})
	eng.SwapGraph(g)

	syLive.HandleEvent(ntaudio.NoteOnEvent(0, 11, 0, 64, 100))
	syLive.HandleEvent(ntaudio.NoteOnEvent(20000, 11, 0, 55, 100))

	l := make([]float32, 256)
	r := make([]float32, 256)
	var cursor uint64
	for cursor < 2048 {
		eng.Render(cursor, l, r)
		cursor += 256
	}

	// Zero-chunk SwapGraph(nil) -> SwapGraph(g) (no Render while nil) preserves active voices:
	eng.SwapGraph(nil)
	eng.SwapGraph(g)
	eng.Render(cursor, l, r)
	cursor += 256
	if rawDriven.active[0][60] != 1 || rawLive.active[0][64] != 1 {
		t.Fatalf("zero-chunk SwapGraph(nil)->SwapGraph(g) dropped active voices: driven=%d live=%d",
			rawDriven.active[0][60], rawLive.active[0][64])
	}

	// Now SwapGraph(nil) across >= 1s of Render calls, then restore g: orphaned voices
	// and past-due pre-detach NoteOn(55) at frame 20,000 MUST be silenced/dropped!
	eng.SwapGraph(nil)
	for cursor < 50432 {
		eng.Render(cursor, l, r)
		cursor += 256
	}
	meterDriven.Snapshot()
	meterLive.Snapshot()
	eng.SwapGraph(g)
	eng.Render(cursor, l, r)
	cursor += 256

	if rawDriven.active[0][60] != 0 || meterDriven.Snapshot().PeakL != 0 {
		t.Fatalf("SwapGraph(nil) reattach leaked stuck fanout voice: active=%d", rawDriven.active[0][60])
	}
	if rawLive.active[0][64] != 0 || meterLive.Snapshot().PeakL != 0 {
		t.Fatalf("SwapGraph(nil) reattach leaked stuck standalone voice: active=%d", rawLive.active[0][64])
	}
	for cursor < 62000 {
		eng.Render(cursor, l, r)
		cursor += 256
	}
	if rawLive.active[0][55] != 0 {
		t.Fatalf("expected pre-detach NoteOn(55) dropped after nil-Graph render gap, got active=%d", rawLive.active[0][55])
	}
}

type stepRampInst struct {
	renders int
}

func (s *stepRampInst) Handle(ntaudio.Event) {}
func (s *stepRampInst) Render(left, right []float32) {
	s.renders++
	v := float32(s.renders) * 0.05
	for i := range left {
		left[i] = v
		if i < len(right) {
			right[i] = v
		}
	}
}
func (s *stepRampInst) Reset()          { s.renders = 0 }
func (s *stepRampInst) SampleRate() int { return ntaudio.SampleRate }

func TestRenderStreamBeforeRenderEvaluatesSourceOncePerBlock(t *testing.T) {
	pcmSrc, err := pcm.New(pcm.Config{
		SampleRate:     48000,
		Channels:       2,
		EngineRate:     48000,
		JitterBuffer:   time.Millisecond,
		BufferCapacity: 500 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pcmSrc.Close()

	pcmData := make([]float32, 4096*2)
	for b := 0; b < 16; b++ {
		val := float32(0.1 + 0.02*float64(b))
		for i := 0; i < 256*2; i++ {
			pcmData[b*512+i] = val
		}
	}
	if _, err := pcmSrc.WriteFloat32(pcmData, pcm.ChunkMeta{PTS: 0}); err != nil {
		t.Fatal(err)
	}
	pcmNode := NewPCMSourceNode(20, pcmSrc)

	rampInst := &stepRampInst{}
	instNode := NewInstrumentSource(10, rampInst, nil)

	gb := NewGraphBuilder(256)
	emParams := spatial.DefaultEmitterParams()
	emParams.Pos = [3]float32{0, 1, 0} // 1m straight ahead (refDist=1 -> unity attenuation)
	gb.AddEmitter(101, 1, pcmNode, 0, emParams, nil)
	gb.AddEmitter(102, 2, instNode, 0, emParams, nil)

	eng := New(Config{SampleRate: 48000})
	eng.SwapGraph(gb.Build())

	beforeBuffered := pcmSrc.BufferedFrames()
	l := make([]float32, 256)
	r := make([]float32, 256)
	mono1 := make([]float32, 256)
	mono2 := make([]float32, 256)

	// Call RenderStream BEFORE Render for 4 consecutive 256-frame blocks (1,024 frames total):
	var cursor uint64
	allocs := testing.AllocsPerRun(4, func() {
		eng.RenderStream(1, cursor, mono1)
		eng.RenderStream(2, cursor, mono2)
		eng.Render(cursor, l, r)
		cursor += 256
	})
	if allocs != 0 {
		t.Fatalf("RenderStream-before-Render allocated %v objects/op, want 0", allocs)
	}

	// AllocsPerRun runs 1 warmup + 4 measured iterations = 5 blocks = 1,280 frames:
	const totalBlocks = 5
	//SynthBlockFrames=64 -> 4 sub-blocks per 256-frame block -> 5 * 4 = 20 synth Render calls (NOT 40!):
	wantSynthCalls := totalBlocks * (256 / int(ntaudio.SynthBlockFrames))
	if rampInst.renders != wantSynthCalls {
		t.Fatalf("InstrumentSource evaluated %d synth blocks across %d RenderStream+Render cycles, want %d (once per cycle)",
			rampInst.renders, totalBlocks, wantSynthCalls)
	}
	consumed := beforeBuffered - pcmSrc.BufferedFrames()
	wantConsumed := uint64(totalBlocks * 256)
	if consumed > wantConsumed+4 || consumed+4 < wantConsumed {
		t.Fatalf("PCMSourceNode drained %d frames across %d RenderStream+Render cycles, want ~%d (not 2x!)",
			consumed, totalBlocks, wantConsumed)
	}
}

func TestNilGraphPreservesQueuedControlAndProgramEventsForNextGraph(t *testing.T) {
	eng := New(Config{SampleRate: ntaudio.SampleRate})
	ctrl := eng.AddProducer(64)

	// Enter nil-graph state while rebuilding topology:
	eng.SwapGraph(nil)

	// Queue master/bus/channel/listener ParamEvents, a ProgramEvent, and a live NoteOn while nil:
	const (
		masterTarget  ntaudio.TargetID = 900
		busTarget     ntaudio.TargetID = 300
		chLiveTarget  ntaudio.TargetID = 101
		chMutedTarget ntaudio.TargetID = 102
		synthTarget   ntaudio.TargetID = 10
		constTarget   ntaudio.TargetID = 20
	)
	if !ctrl.TryPush(ntaudio.ParamEvent(0, masterTarget, ntaudio.ParamGain, 0.25)) ||
		!ctrl.TryPush(ntaudio.ParamEvent(0, busTarget, ntaudio.ParamGain, 0.5)) ||
		!ctrl.TryPush(ntaudio.ParamEvent(0, chMutedTarget, ntaudio.ParamMute, 1.0)) ||
		!ctrl.TryPush(ntaudio.ParamEvent(0, ntaudio.ListenerTarget, ntaudio.ParamPosX, 5.0)) ||
		!ctrl.TryPush(ntaudio.ProgramEvent(10, synthTarget, 0, 42)) ||
		!ctrl.TryPush(ntaudio.NoteOnEvent(20, synthTarget, 0, 67, 100)) {
		t.Fatal("failed to enqueue events during nil graph")
	}

	l := make([]float32, 256)
	r := make([]float32, 256)

	// Render one block while no graph is installed: output must be silent and events stay queued.
	eng.Render(0, l, r)
	for i := range l {
		if l[i] != 0 || r[i] != 0 {
			t.Fatalf("expected silence while Graph is nil, got (%f, %f) at %d", l[i], r[i], i)
		}
	}

	// Build and swap in the new Graph:
	rawInst := &fanoutTrackInst{}
	sy := NewInstrumentSource(synthTarget, rawInst, nil)
	cnt := &countingSourceNode{target: constTarget}

	masterMeter := &AtomicMeter{}
	busMeter := &AtomicMeter{}
	mutedChMeter := &AtomicMeter{}
	gb := NewGraphBuilder(256)
	gb.SetMaster(masterTarget, 1.0, masterMeter)
	busIdx := gb.AddBus(busTarget, "main", 1.0, busMeter)
	gb.AddChannel(chLiveTarget, sy, busIdx, 1.0, 0.0, nil)
	gb.AddChannel(chMutedTarget, cnt, busIdx, 1.0, 0.0, mutedChMeter)
	newGraph := gb.Build()
	eng.SwapGraph(newGraph)

	// Render two blocks so GainRamps settle and verify all queued events took effect:
	eng.Render(256, l, r)
	mutedChMeter.Snapshot()
	busMeter.Snapshot()
	masterMeter.Snapshot()
	eng.Render(512, l, r)

	if rawInst.prog[0] != 42 {
		t.Fatalf("ProgramEvent queued during nil graph was lost: prog=%d, want 42", rawInst.prog[0])
	}
	if rawInst.active[0][67] != 1 {
		t.Fatalf("NoteOnEvent queued during nil graph was lost: active=%d, want 1", rawInst.active[0][67])
	}
	if got := mutedChMeter.Snapshot().PeakL; got != 0 {
		t.Fatalf("channel ParamMute queued during nil graph was lost: PeakL=%f, want 0", got)
	}
	if eng.listener.Pos[0] != 5.0 {
		t.Fatalf("listener ParamPosX queued during nil graph was lost: PosX=%f, want 5.0", eng.listener.Pos[0])
	}
	// fanoutTrackInst amplitude with 1 voice and prog=42 is 0.05 * 1.42 = 0.071;
	// after busGain=0.5 -> ~0.0355, after masterGain=0.25 -> ~0.008875.
	busPeak := busMeter.Snapshot().PeakL
	masterPeak := masterMeter.Snapshot().PeakL
	if math.Abs(float64(busPeak-0.0355)) > 0.004 {
		t.Fatalf("bus ParamGain queued during nil graph did not apply: busPeak=%f, want ~0.0355", busPeak)
	}
	if math.Abs(float64(masterPeak-0.008875)) > 0.002 {
		t.Fatalf("master ParamGain queued during nil graph did not apply: masterPeak=%f, want ~0.008875", masterPeak)
	}
}

func TestGraphBuilderRebuildUpdatesEmitterCacheFramesAndRoutedToMaster(t *testing.T) {
	const maxBlk = 512
	cntSrc := &countingSourceNode{target: 10}

	gb := NewGraphBuilder(maxBlk)
	gb.SetEmitterCacheFrames(maxBlk) // initial monoBuf = 512 frames
	bus := gb.AddBus(300, "spatial", 1.0, nil)
	em := gb.AddEmitter(101, 1, cntSrc, bus, spatial.DefaultEmitterParams(), nil)
	em.PreGain = NewGainRamp(0.5)

	g1 := gb.Build()
	if !em.RoutedToMaster {
		t.Fatal("expected em.RoutedToMaster == true on g1")
	}
	if g1.wantMonoCap != maxBlk {
		t.Fatalf("g1 wantMonoCap = %d, want %d", g1.wantMonoCap, maxBlk)
	}

	eng := New(Config{SampleRate: ntaudio.SampleRate, ExternalSpatial: true})
	eng.SwapGraph(g1)

	smallL := make([]float32, maxBlk)
	smallR := make([]float32, maxBlk)
	eng.Render(0, smallL, smallR)

	// Grow emitter cache to 4,096 frames and unroute bus from Master on the SAME builder:
	const bigFrames = 4096
	gb.SetEmitterCacheFrames(bigFrames)
	gb.SetBusRouting(bus, false)
	g2 := gb.Build()
	if em.RoutedToMaster {
		t.Fatal("expected em.RoutedToMaster refreshed to false after SetBusRouting(bus, false) + Build()")
	}
	if g2.wantMonoCap != bigFrames {
		t.Fatalf("g2 wantMonoCap = %d, want %d", g2.wantMonoCap, bigFrames)
	}
	if g1.wantMonoCap != maxBlk {
		t.Fatalf("g1 wantMonoCap mutated by g2 Build(): %d, want %d", g1.wantMonoCap, maxBlk)
	}

	bigL := make([]float32, bigFrames)
	bigR := make([]float32, bigFrames)
	bigM := make([]float32, bigFrames)

	eng.SwapGraph(g2)
	eng.Render(maxBlk, bigL, bigR)
	eng.RenderStream(1, maxBlk, bigM)
	for i, v := range bigM {
		if v != 0 {
			t.Fatalf("expected unrouted external-spatial emitter stream silent on g2, got %f at %d", v, i)
		}
	}

	// Re-route bus to Master on the same builder and verify enlarged 4,096-frame monoBuf hits with 0 re-synthesis:
	gb.SetBusRouting(bus, true)
	g3 := gb.Build()
	if !em.RoutedToMaster {
		t.Fatal("expected em.RoutedToMaster refreshed back to true on g3")
	}
	eng.SwapGraph(g3)

	cntSrc.calls = 0
	cntSrc.framesCalled = 0
	start := uint64(maxBlk + bigFrames)
	eng.Render(start, bigL, bigR)
	callsAfterRender := cntSrc.calls
	eng.RenderStream(1, start, bigM)
	if callsAfterRender != bigFrames/maxBlk {
		t.Fatalf("expected %d block evaluations during Render, got %d", bigFrames/maxBlk, callsAfterRender)
	}
	if cntSrc.calls != callsAfterRender {
		t.Fatalf("RenderStream missed enlarged 4096-frame emitter cache after rebuild: calls went %d -> %d",
			callsAfterRender, cntSrc.calls)
	}
	for i, v := range bigM {
		want := 0.5 * float32(float64((int(start)+i)%251)/500.0)
		if math.Abs(float64(v-want)) > 1e-6 {
			t.Fatalf("bigM[%d] = %f, want %f", i, v, want)
		}
	}
}

type bareSubChunkWrapperSource struct {
	target    ntaudio.TargetID
	inner     SourceNode
	useSlice  bool
	gateInput bool
}

func (w *bareSubChunkWrapperSource) TargetID() ntaudio.TargetID { return w.target }
func (w *bareSubChunkWrapperSource) HandleEvent(ev ntaudio.Event) {
	w.inner.HandleEvent(ev)
}
func (w *bareSubChunkWrapperSource) ResetSession() {
	w.inner.ResetSession()
}
func (w *bareSubChunkWrapperSource) RenderStereo(ctx BlockCtx, left, right []float32) {
	if w.gateInput {
		clear(left[:ctx.Frames])
		clear(right[:ctx.Frames])
		return
	}
	half := ctx.Frames / 2
	if half <= 0 {
		if w.useSlice {
			w.inner.RenderStereo(ctx.Slice(ctx.Start, ctx.Frames), left, right)
		} else {
			w.inner.RenderStereo(BlockCtx{Start: ctx.Start, Frames: ctx.Frames}, left, right)
		}
		return
	}
	if w.useSlice {
		w.inner.RenderStereo(ctx.Slice(ctx.Start, half), left[:half], right[:half])
		w.inner.RenderStereo(ctx.Slice(ctx.Start+uint64(half), ctx.Frames-half), left[half:ctx.Frames], right[half:ctx.Frames])
		return
	}
	// Out-of-package style literal BlockCtx with unexported engine fields zeroed (eng == nil):
	w.inner.RenderStereo(BlockCtx{Start: ctx.Start, Frames: half}, left[:half], right[:half])
	w.inner.RenderStereo(BlockCtx{Start: ctx.Start + uint64(half), Frames: ctx.Frames - half}, left[half:ctx.Frames], right[half:ctx.Frames])
}

func TestWrapperWithBareOrSlicedBlockCtxResetsWhenFanoutDriverRemoved(t *testing.T) {
	for _, tc := range []struct {
		name           string
		useSlice       bool
		gateBeforeSwap bool
	}{
		{name: "BareBlockCtx", useSlice: false, gateBeforeSwap: false},
		{name: "BareBlockCtxAfterGatedChunk", useSlice: false, gateBeforeSwap: true},
		{name: "SlicedBlockCtx", useSlice: true, gateBeforeSwap: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			smfData := smf.New()
			smfData.TimeFormat = smf.MetricTicks(480)
			var tr smf.Track
			tr.Add(0, smf.MetaTempo(120.0))
			tr.Add(0, smf.Message{0xB0, ntaudio.CCSustainPedal, 127})
			tr.Add(0, smf.Message{0x90, 60, 100})
			tr.Add(1920, smf.Message{0x80, 60, 0})
			tr.Close(1920)
			_ = smfData.Add(tr)
			var smfBuf bytes.Buffer
			if _, err := smfData.WriteTo(&smfBuf); err != nil {
				t.Fatal(err)
			}
			song, err := midi.Parse(smfBuf.Bytes())
			if err != nil {
				t.Fatal(err)
			}
			sq := seq.New(song, seq.Config{SampleRate: ntaudio.SampleRate})
			sq.Play()
			drv := NewSequencerDriver(sq)

			raw := &fanoutTrackInst{}
			sy := NewInstrumentSource(10, raw, nil)
			sy.SetDefaultProgram(24, true)
			wrapper := &bareSubChunkWrapperSource{
				target:   10,
				inner:    sy,
				useSlice: tc.useSlice,
			}

			meter := &AtomicMeter{}
			gbDriven := NewGraphBuilder(256)
			gbDriven.AddSequencerFanout(drv, []*InstrumentSource{sy})
			gbDriven.AddChannel(101, wrapper, 0, 1.0, 0.0, meter)

			gbDetached := NewGraphBuilder(256)
			gbDetached.AddChannel(101, wrapper, 0, 1.0, 0.0, meter)

			eng := New(Config{SampleRate: ntaudio.SampleRate})
			eng.SwapGraph(gbDriven.Build())

			l := make([]float32, 256)
			r := make([]float32, 256)
			var cursor uint64
			for step := 0; step < 4; step++ {
				eng.Render(cursor, l, r)
				cursor += 256
			}
			if raw.active[0][60] != 1 || meter.Snapshot().PeakL <= 0 {
				t.Fatalf("expected wrapped driven source playing note 60, active=%d", raw.active[0][60])
			}
			if raw.allSoundOffs != 0 || raw.systemResets != 0 {
				t.Fatalf("unexpected resets while driven across sub-chunks: allSoundOffs=%d systemResets=%d",
					raw.allSoundOffs, raw.systemResets)
			}

			if tc.gateBeforeSwap {
				// Skip calling inner.RenderStereo on the final driven chunk so drivenStart/drivenEnd stay set:
				wrapper.gateInput = true
				eng.Render(cursor, l, r)
				cursor += 256
				wrapper.gateInput = false
			}

			// Swap to graph without fanout while sequenced note 60 is still held:
			eng.SwapGraph(gbDetached.Build())
			meter.Snapshot()
			eng.Render(cursor, l, r)
			cursor += 256

			if raw.active[0][60] != 0 || meter.Snapshot().PeakL != 0 {
				t.Fatalf("wrapped InstrumentSource leaked stuck sequenced voice after fanout removal: active=%d peak=%f",
					raw.active[0][60], meter.Snapshot().PeakL)
			}
			if raw.allSoundOffs != 1 || raw.systemResets != 1 {
				t.Fatalf("expected exactly 1 AllSoundOff + SystemReset on fanout removal, got allSoundOffs=%d systemResets=%d",
					raw.allSoundOffs, raw.systemResets)
			}
			if raw.prog[0] != 24 {
				t.Fatalf("expected default program 24 restored after fanout removal, got %d", raw.prog[0])
			}
		})
	}
}

func TestSwapGraphBetweenRenderAndRenderStreamEvaluatesSourcesOnce(t *testing.T) {
	pcmSrc, err := pcm.New(pcm.Config{
		SampleRate:             48000,
		Channels:               2,
		EngineRate:             48000,
		JitterBuffer:           time.Millisecond,
		BufferCapacity:         500 * time.Millisecond,
		DisableDriftCorrection: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pcmSrc.Close()

	// Write 16 distinct 128-frame regions (amplitude 0.10, 0.12, 0.14, ...) so any double-read is detectable:
	pcmData := make([]float32, 4096*2)
	for b := 0; b < 32; b++ {
		val := float32(0.10 + 0.01*float64(b))
		for i := 0; i < 128*2; i++ {
			pcmData[b*256+i] = val
		}
	}
	if _, err := pcmSrc.WriteFloat32(pcmData, pcm.ChunkMeta{PTS: 0}); err != nil {
		t.Fatal(err)
	}
	pcmNode := NewPCMSourceNode(20, pcmSrc)

	rampInst := &stepRampInst{}
	instNode := NewInstrumentSource(10, rampInst, nil)

	emParams := spatial.DefaultEmitterParams()
	emParams.Pos = [3]float32{0, 1, 0}

	gbA := NewGraphBuilder(256)
	gbA.AddEmitter(101, 1, pcmNode, 0, emParams, nil)
	gbA.AddEmitter(102, 2, instNode, 0, emParams, nil)
	gA := gbA.Build()

	// gBSameBuilder reuses gbA; gCSmallBlock uses maxBlock=128 to exercise sub-range cache reuse;
	// gBFreshBuilder uses a fresh GraphBuilder (as mixer demo does on 'p').
	gBSameBuilder := gbA.Build()

	gbSmall := NewGraphBuilder(128)
	gbSmall.AddEmitter(101, 1, pcmNode, 0, emParams, nil)
	gbSmall.AddEmitter(102, 2, instNode, 0, emParams, nil)
	gCSmallBlock := gbSmall.Build()

	gbFresh := NewGraphBuilder(256)
	gbFresh.AddEmitter(101, 1, pcmNode, 0, emParams, nil)
	gbFresh.AddEmitter(102, 2, instNode, 0, emParams, nil)
	gBFreshBuilder := gbFresh.Build()

	eng := New(Config{SampleRate: 48000, ExternalSpatial: true})
	eng.SwapGraph(gA)

	beforeBuffered := pcmSrc.BufferedFrames()
	l := make([]float32, 256)
	r := make([]float32, 256)
	mono1 := make([]float32, 256)
	mono2 := make([]float32, 256)

	swapSteps := []struct {
		frames int
		nextG  *Graph
	}{
		{frames: 256, nextG: gBSameBuilder},
		{frames: 256, nextG: gCSmallBlock},
		{frames: 128, nextG: gBFreshBuilder},
	}
	var cursor uint64
	var totalFramesRendered int
	for stepIdx, st := range swapSteps {
		n := st.frames
		wantLastPCM := float32(0.10 + 0.01*float64((totalFramesRendered+n-1)/128))

		// 1. Engine.Render(cursor) evaluates current graph:
		eng.Render(cursor, l[:n], r[:n])
		afterRenderBuf := pcmSrc.BufferedFrames()
		afterRenderSynth := rampInst.renders

		// 2. UI thread swaps in nextG BEFORE RenderStream runs for the same block:
		eng.SwapGraph(st.nextG)

		// 3. External-spatial host pulls RenderStream(1..2, cursor): MUST reuse the block just rendered!
		eng.RenderStream(1, cursor, mono1[:n])
		eng.RenderStream(2, cursor, mono2[:n])

		if pcmSrc.BufferedFrames() != afterRenderBuf {
			t.Fatalf("step %d: RenderStream after SwapGraph drained %d extra PCM frames",
				stepIdx, afterRenderBuf-pcmSrc.BufferedFrames())
		}
		if rampInst.renders != afterRenderSynth {
			t.Fatalf("step %d: RenderStream after SwapGraph advanced InstrumentSource %d extra synth blocks",
				stepIdx, rampInst.renders-afterRenderSynth)
		}
		if math.Abs(float64(mono1[n-1]-wantLastPCM)) > 1e-4 {
			t.Fatalf("step %d: mono1[%d] = %f, want %f", stepIdx, n-1, mono1[n-1], wantLastPCM)
		}
		wantLastSynthSubBlock := float32(afterRenderSynth) * 0.05
		if math.Abs(float64(mono2[n-1]-wantLastSynthSubBlock)) > 1e-5 {
			t.Fatalf("step %d: mono2[%d] = %f, want %f", stepIdx, n-1, mono2[n-1], wantLastSynthSubBlock)
		}
		cursor += uint64(n)
		totalFramesRendered += n
	}

	// 4. Also verify reverse swap timing: RenderStream(cursor) -> SwapGraph(gA) -> Render(cursor):
	eng.RenderStream(1, cursor, mono1)
	eng.RenderStream(2, cursor, mono2)
	afterStreamBuf := pcmSrc.BufferedFrames()
	afterStreamSynth := rampInst.renders
	eng.SwapGraph(gA)
	eng.Render(cursor, l, r)
	if pcmSrc.BufferedFrames() != afterStreamBuf {
		t.Fatalf("reverse SwapGraph between RenderStream and Render drained %d extra PCM frames",
			afterStreamBuf-pcmSrc.BufferedFrames())
	}
	if rampInst.renders != afterStreamSynth {
		t.Fatalf("reverse SwapGraph between RenderStream and Render advanced synth %d extra blocks",
			rampInst.renders-afterStreamSynth)
	}
	cursor += 256
	totalFramesRendered += 256

	totalConsumed := beforeBuffered - pcmSrc.BufferedFrames()
	wantTotalConsumed := uint64(totalFramesRendered)
	if totalConsumed > wantTotalConsumed+4 || totalConsumed+4 < wantTotalConsumed {
		t.Fatalf("total PCM consumed across swap cycles = %d, want ~%d",
			totalConsumed, wantTotalConsumed)
	}
	wantTotalSynth := totalFramesRendered / int(ntaudio.SynthBlockFrames)
	if rampInst.renders != wantTotalSynth {
		t.Fatalf("total synth sub-blocks across swap cycles = %d, want %d",
			rampInst.renders, wantTotalSynth)
	}

	// 5. Verify 0 heap allocations across Render -> SwapGraph -> RenderStream:
	toggle := false
	allocs := testing.AllocsPerRun(4, func() {
		eng.Render(cursor, l, r)
		if toggle {
			eng.SwapGraph(gA)
		} else {
			eng.SwapGraph(gBFreshBuilder)
		}
		toggle = !toggle
		eng.RenderStream(1, cursor, mono1)
		eng.RenderStream(2, cursor, mono2)
		cursor += 256
	})
	if allocs != 0 {
		t.Fatalf("Render -> SwapGraph -> RenderStream allocated %v objects/op, want 0", allocs)
	}
}

type countingVoiceInst struct {
	fanoutTrackInst
	renders int
}

func (c *countingVoiceInst) Render(left, right []float32) {
	c.renders++
	c.fanoutTrackInst.Render(left, right)
}

func TestRenderStreamLargerBlockThanMultiChunkRenderPreservesHeldVoices(t *testing.T) {
	raw := &countingVoiceInst{}
	sy := NewInstrumentSource(10, raw, nil)

	emParams := spatial.DefaultEmitterParams()
	emParams.Pos = [3]float32{0, 1, 0}

	gb := NewGraphBuilder(DefaultMaxBlockFrames)
	gb.AddEmitter(101, 1, sy, 0, emParams, nil)

	eng := New(Config{SampleRate: 48000})
	eng.SwapGraph(gb.Build())

	// Hold sustain + live note 60 across multiple 1024-frame callbacks:
	sy.HandleEvent(ntaudio.CCEvent(0, 10, 0, ntaudio.CCSustainPedal, 127))
	sy.HandleEvent(ntaudio.NoteOnEvent(0, 10, 0, 60, 100))

	mono1024 := make([]float32, 1024)
	l512 := make([]float32, 512)
	r512 := make([]float32, 512)

	var cursor uint64
	const callbacks = 4
	for cb := 0; cb < callbacks; cb++ {
		eng.RenderStream(1, cursor, mono1024)
		eng.Render(cursor, l512, r512)
		if raw.active[0][60] != 1 || raw.allSoundOffs != 0 {
			t.Fatalf("callback %d first 512-frame Render cut held voice: active=%d allSoundOffs=%d",
				cb, raw.active[0][60], raw.allSoundOffs)
		}
		eng.Render(cursor+512, l512, r512)
		if raw.active[0][60] != 1 || raw.allSoundOffs != 0 {
			t.Fatalf("callback %d second 512-frame Render triggered false step-gap reset: active=%d allSoundOffs=%d",
				cb, raw.active[0][60], raw.allSoundOffs)
		}
		if l512[511] <= 0 {
			t.Fatalf("callback %d second 512-frame Render produced silence (%f)", cb, l512[511])
		}
		cursor += 1024
	}

	wantSynthCalls := callbacks * (1024 / int(ntaudio.SynthBlockFrames))
	if raw.renders != wantSynthCalls {
		t.Fatalf("synth evaluated %d sub-blocks across %d 1024-frame callbacks, want %d (once per callback)",
			raw.renders, callbacks, wantSynthCalls)
	}
}

func TestDetachedNodeNeverReplaysStaleFallbackCacheInLaterSessionOrAfterDetach(t *testing.T) {
	pcmSrc, err := pcm.New(pcm.Config{
		SampleRate:             48000,
		Channels:               2,
		EngineRate:             48000,
		JitterBuffer:           time.Millisecond,
		BufferCapacity:         500 * time.Millisecond,
		DisableDriftCorrection: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pcmSrc.Close()

	writeConstPCM := func(amp float32, frames int, gen uint64) {
		buf := make([]float32, frames*2)
		for i := range buf {
			buf[i] = amp
		}
		if _, err := pcmSrc.WriteFloat32(buf, pcm.ChunkMeta{PTS: 0, Generation: gen}); err != nil {
			t.Fatal(err)
		}
	}

	// Session 1: feed amplitude 0.60 into pcmSrc and populate fallback cache via RenderStream(0..256):
	writeConstPCM(0.60, 1024, 0)
	pcmNode := NewPCMSourceNode(20, pcmSrc)

	rawInst := &fanoutTrackInst{}
	instNode := NewInstrumentSource(10, rawInst, nil)
	instNode.HandleEvent(ntaudio.NoteOnEvent(0, 10, 0, 60, 100))

	emParams := spatial.DefaultEmitterParams()
	emParams.Pos = [3]float32{0, 1, 0}

	pcmMeter := &AtomicMeter{}
	instMeter := &AtomicMeter{}
	gbWithNodes := NewGraphBuilder(256)
	gbWithNodes.AddEmitter(101, 1, pcmNode, 0, emParams, nil)
	gbWithNodes.AddEmitter(102, 2, instNode, 0, emParams, nil)
	gbWithNodes.AddChannel(201, pcmNode, 0, 1.0, 0.0, pcmMeter)
	gbWithNodes.AddChannel(202, instNode, 0, 1.0, 0.0, instMeter)
	gWithNodes := gbWithNodes.Build()

	gEmpty := NewGraphBuilder(256).Build()

	eng := New(Config{SampleRate: 48000, ExternalSpatial: true})
	eng.SwapGraph(gWithNodes)

	mono256 := make([]float32, 256)
	l256 := make([]float32, 256)
	r256 := make([]float32, 256)

	// Populate fallback caches on both nodes at [0, 256) without calling Engine.Render:
	eng.RenderStream(1, 0, mono256)
	eng.RenderStream(2, 0, mono256)
	if math.Abs(float64(mono256[0]-0.05)) > 1e-4 {
		t.Fatalf("expected Session-1 inst fallback mono=0.05, got %f", mono256[0])
	}

	// Swap both nodes out BEFORE ResetSession so Engine.ResetSession does not reset them:
	eng.SwapGraph(gEmpty)
	eng.ResetSession()

	// Prepare Session-2 audio: PCM amplitude 0.15, inst silenced (NoteOff at frame 0):
	pcmSrc.Flush(1)
	writeConstPCM(0.15, 1024, 1)
	instNode.HandleEvent(ntaudio.NoteOffEvent(0, 10, 0, 60, 0))

	// Swap nodes back in during Session 2 and render [0, 256): MUST NOT replay Session 1's 0.60 / note 60!
	eng.SwapGraph(gWithNodes)
	pcmMeter.Snapshot()
	instMeter.Snapshot()
	eng.Render(0, l256, r256)

	gotPCMSess2 := pcmMeter.Snapshot().PeakL
	if math.Abs(float64(gotPCMSess2-0.15)) > 0.02 {
		t.Fatalf("PCMSourceNode replayed stale Session-1 fallback cache: PeakL=%f, want ~0.15 (stale=0.60)",
			gotPCMSess2)
	}
	if gotInstSess2 := instMeter.Snapshot().PeakL; gotInstSess2 != 0 {
		t.Fatalf("InstrumentSource replayed stale Session-1 fallback cache: PeakL=%f, want 0", gotInstSess2)
	}

	// Also verify same-session detach (without ResetSession): cache [256, 512) at 0.15 via RenderStream,
	// swap out, Flush(2) + write 0.35, swap back in, and Render(256): MUST output 0.35, not stale 0.15!
	eng.RenderStream(1, 256, mono256)
	eng.SwapGraph(gEmpty)
	pcmSrc.Flush(2)
	writeConstPCM(0.35, 1024, 2)
	eng.SwapGraph(gWithNodes)
	pcmMeter.Snapshot()
	eng.Render(256, l256, r256)

	gotPCMAfterDetach := pcmMeter.Snapshot().PeakL
	if math.Abs(float64(gotPCMAfterDetach-0.35)) > 0.02 {
		t.Fatalf("PCMSourceNode replayed pre-detach fallback cache in same session: PeakL=%f, want ~0.35 (stale=0.15)",
			gotPCMAfterDetach)
	}
}

type bareWrapperFullOrSubSource struct {
	target   ntaudio.TargetID
	inner    SourceNode
	subChunk bool
	useSlice bool
}

func (w *bareWrapperFullOrSubSource) TargetID() ntaudio.TargetID { return w.target }
func (w *bareWrapperFullOrSubSource) HandleEvent(ev ntaudio.Event) {
	w.inner.HandleEvent(ev)
}
func (w *bareWrapperFullOrSubSource) ResetSession() {
	w.inner.ResetSession()
}
func (w *bareWrapperFullOrSubSource) RenderStereo(ctx BlockCtx, left, right []float32) {
	if !w.subChunk || ctx.Frames < 2 {
		if w.useSlice {
			w.inner.RenderStereo(ctx.Slice(ctx.Start, ctx.Frames), left, right)
		} else {
			w.inner.RenderStereo(BlockCtx{Start: ctx.Start, Frames: ctx.Frames}, left, right)
		}
		return
	}
	half := ctx.Frames / 2
	if w.useSlice {
		w.inner.RenderStereo(ctx.Slice(ctx.Start, half), left[:half], right[:half])
		w.inner.RenderStereo(ctx.Slice(ctx.Start+uint64(half), ctx.Frames-half), left[half:ctx.Frames], right[half:ctx.Frames])
		return
	}
	w.inner.RenderStereo(BlockCtx{Start: ctx.Start, Frames: half}, left[:half], right[:half])
	w.inner.RenderStereo(BlockCtx{Start: ctx.Start + uint64(half), Frames: ctx.Frames - half}, left[half:ctx.Frames], right[half:ctx.Frames])
}

func TestSharedSourceDirectAndHandBuiltWrapperBlockCtxEvaluatesOnce(t *testing.T) {
	for _, tc := range []struct {
		name         string
		wrapperFirst bool
		subChunk     bool
		useSlice     bool
	}{
		{name: "DirectFirst_FullBareCtx", wrapperFirst: false, subChunk: false, useSlice: false},
		{name: "DirectFirst_SubChunkBareCtx", wrapperFirst: false, subChunk: true, useSlice: false},
		{name: "WrapperFirst_FullBareCtx", wrapperFirst: true, subChunk: false, useSlice: false},
		{name: "WrapperFirst_SubChunkSlicedCtx", wrapperFirst: true, subChunk: true, useSlice: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pcmSrc, err := pcm.New(pcm.Config{
				SampleRate:             48000,
				Channels:               2,
				EngineRate:             48000,
				JitterBuffer:           time.Millisecond,
				BufferCapacity:         500 * time.Millisecond,
				DisableDriftCorrection: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer pcmSrc.Close()

			pcmData := make([]float32, 4096*2)
			for b := 0; b < 16; b++ {
				val := float32(0.10 + 0.04*float64(b))
				for i := 0; i < 256*2; i++ {
					pcmData[b*512+i] = val
				}
			}
			if _, err := pcmSrc.WriteFloat32(pcmData, pcm.ChunkMeta{PTS: 0}); err != nil {
				t.Fatal(err)
			}
			pcmNode := NewPCMSourceNode(20, pcmSrc)

			rampInst := &stepRampInst{}
			instNode := NewInstrumentSource(10, rampInst, nil)

			wrapInst := &bareWrapperFullOrSubSource{target: 11, inner: instNode, subChunk: tc.subChunk, useSlice: tc.useSlice}
			wrapPCM := &bareWrapperFullOrSubSource{target: 21, inner: pcmNode, subChunk: tc.subChunk, useSlice: tc.useSlice}

			mDirectInst := &AtomicMeter{}
			mWrapInst := &AtomicMeter{}
			mDirectPCM := &AtomicMeter{}
			mWrapPCM := &AtomicMeter{}

			gb := NewGraphBuilder(256)
			if tc.wrapperFirst {
				gb.AddChannel(101, wrapInst, 0, 1.0, 0.0, mWrapInst)
				gb.AddChannel(102, instNode, 0, 1.0, 0.0, mDirectInst)
				gb.AddChannel(201, wrapPCM, 0, 1.0, 0.0, mWrapPCM)
				gb.AddChannel(202, pcmNode, 0, 1.0, 0.0, mDirectPCM)
			} else {
				gb.AddChannel(102, instNode, 0, 1.0, 0.0, mDirectInst)
				gb.AddChannel(101, wrapInst, 0, 1.0, 0.0, mWrapInst)
				gb.AddChannel(202, pcmNode, 0, 1.0, 0.0, mDirectPCM)
				gb.AddChannel(201, wrapPCM, 0, 1.0, 0.0, mWrapPCM)
			}

			eng := New(Config{SampleRate: 48000})
			eng.SwapGraph(gb.Build())

			beforeBuf := pcmSrc.BufferedFrames()
			l := make([]float32, 256)
			r := make([]float32, 256)

			const blocks = 4
			var cursor uint64
			for b := 0; b < blocks; b++ {
				mDirectInst.Snapshot()
				mWrapInst.Snapshot()
				mDirectPCM.Snapshot()
				mWrapPCM.Snapshot()
				eng.Render(cursor, l, r)

				if gotA, gotB := mDirectInst.Snapshot().PeakL, mWrapInst.Snapshot().PeakL; math.Abs(float64(gotA-gotB)) > 1e-6 {
					t.Fatalf("block %d: direct vs wrapper inst PeakL mismatch: %f vs %f", b, gotA, gotB)
				}
				wantPCM := float32(0.10 + 0.04*float64(b))
				gotDirectPCM := mDirectPCM.Snapshot().PeakL
				gotWrapPCM := mWrapPCM.Snapshot().PeakL
				if math.Abs(float64(gotDirectPCM-wantPCM)) > 1e-4 || math.Abs(float64(gotWrapPCM-wantPCM)) > 1e-4 {
					t.Fatalf("block %d: direct/wrap PCM PeakL = (%f, %f), want %f",
						b, gotDirectPCM, gotWrapPCM, wantPCM)
				}
				cursor += 256
			}

			wantSynthSubBlocks := blocks * (256 / int(ntaudio.SynthBlockFrames))
			if rampInst.renders != wantSynthSubBlocks {
				t.Fatalf("shared InstrumentSource evaluated %d synth sub-blocks across %d blocks, want %d (once per block)",
					rampInst.renders, blocks, wantSynthSubBlocks)
			}
			consumed := beforeBuf - pcmSrc.BufferedFrames()
			wantConsumed := uint64(blocks * 256)
			if consumed > wantConsumed+4 || consumed+4 < wantConsumed {
				t.Fatalf("shared PCMSourceNode drained %d frames across %d blocks, want ~%d (once per block)",
					consumed, blocks, wantConsumed)
			}

			// Repeated start frame 0 without ResetSession MUST synthesize fresh block 5 rather than replaying block 0!
			mDirectPCM.Snapshot()
			mWrapPCM.Snapshot()
			eng.Render(0, l, r)
			wantFreshPCM := float32(0.10 + 0.04*float64(blocks))
			if got := mDirectPCM.Snapshot().PeakL; math.Abs(float64(got-wantFreshPCM)) > 1e-4 {
				t.Fatalf("repeated start=0 replayed stale cache: direct PCM PeakL=%f, want %f", got, wantFreshPCM)
			}
			if got := mWrapPCM.Snapshot().PeakL; math.Abs(float64(got-wantFreshPCM)) > 1e-4 {
				t.Fatalf("repeated start=0 replayed stale cache: wrapper PCM PeakL=%f, want %f", got, wantFreshPCM)
			}
		})
	}
}

type statefulUncachedPhaseSource struct {
	target ntaudio.TargetID
	calls  int
	phase  int
}

func (s *statefulUncachedPhaseSource) TargetID() ntaudio.TargetID { return s.target }
func (s *statefulUncachedPhaseSource) HandleEvent(ntaudio.Event)  {}
func (s *statefulUncachedPhaseSource) ResetSession() {
	s.calls = 0
	s.phase = 0
}
func (s *statefulUncachedPhaseSource) RenderStereo(ctx BlockCtx, left, right []float32) {
	s.calls++
	for i := 0; i < ctx.Frames; i++ {
		s.phase++
		v := 0.25 + 0.001*float32(s.phase%128)
		left[i] = v
		right[i] = v
	}
}

type uncomparableValueSource struct {
	target ntaudio.TargetID
	tag    []byte // makes struct non-comparable in Go interface ==
	state  *statefulUncachedPhaseSource
}

func (u uncomparableValueSource) TargetID() ntaudio.TargetID { return u.target }
func (u uncomparableValueSource) HandleEvent(ntaudio.Event)  {}
func (u uncomparableValueSource) ResetSession()              { u.state.ResetSession() }
func (u uncomparableValueSource) RenderStereo(ctx BlockCtx, left, right []float32) {
	u.state.RenderStereo(ctx, left, right)
}

func TestSwapGraphBetweenRenderAndRenderStreamCustomUncachedSourceAndPreGainRamp(t *testing.T) {
	src := &statefulUncachedPhaseSource{target: 10}
	uncompState := &statefulUncachedPhaseSource{target: 20}
	uncompSrc := uncomparableValueSource{target: 20, tag: []byte("uncomp"), state: uncompState}

	emParams := spatial.DefaultEmitterParams()
	emParams.Pos = [3]float32{0, 1, 0}

	buildGraph := func(routed bool) (*Graph, *EmitterStrip) {
		gb := NewGraphBuilder(256)
		bus := gb.AddBus(300, "spatial", 1.0, nil)
		gb.SetBusRouting(bus, routed)
		em1 := gb.AddEmitter(101, 1, src, bus, emParams, nil)
		gb.AddEmitter(102, 2, uncompSrc, bus, emParams, nil)
		// Configure an active PreGain ramp from 0.20 -> 0.80 across the block:
		em1.PreGain = NewGainRampFrom(0.20, 0.80, false)
		return gb.Build(), em1
	}

	gA, emA := buildGraph(true)
	gB, _ := buildGraph(true)
	gUnrouted, _ := buildGraph(false)

	// Reference engine without mid-block SwapGraph to capture exact mid-ramp mono samples:
	refSrc := &statefulUncachedPhaseSource{target: 10}
	gbRef := NewGraphBuilder(256)
	busRef := gbRef.AddBus(300, "spatial", 1.0, nil)
	emRef := gbRef.AddEmitter(101, 1, refSrc, busRef, emParams, nil)
	emRef.PreGain = NewGainRampFrom(0.20, 0.80, false)
	engRef := New(Config{SampleRate: 48000, ExternalSpatial: true})
	engRef.SwapGraph(gbRef.Build())

	l := make([]float32, 256)
	r := make([]float32, 256)
	wantMono := make([]float32, 256)
	engRef.Render(0, l, r)
	engRef.RenderStream(1, 0, wantMono)

	// Under test: Render(0) on gA (advancing emA.PreGain from 0.20 toward 0.80),
	// SwapGraph(gB) mid-block, then RenderStream(1..2, 0):
	eng := New(Config{SampleRate: 48000, ExternalSpatial: true})
	eng.SwapGraph(gA)

	eng.Render(0, l, r)
	if src.calls != 1 || uncompState.calls != 1 {
		t.Fatalf("expected 1 RenderStereo call during Render, got src=%d uncomp=%d", src.calls, uncompState.calls)
	}
	if emA.PreGain.Current() <= 0.20 {
		t.Fatalf("expected emA.PreGain ramp to advance during Render, got %f", emA.PreGain.Current())
	}

	// Swap in gB BEFORE calling RenderStream for block 0:
	eng.SwapGraph(gB)

	gotMono1 := make([]float32, 256)
	gotMono2 := make([]float32, 256)
	eng.RenderStream(1, 0, gotMono1)
	eng.RenderStream(2, 0, gotMono2)

	if src.calls != 1 {
		t.Fatalf("custom uncached SourceNode evaluated %d times across Render -> SwapGraph -> RenderStream, want 1",
			src.calls)
	}
	if uncompState.calls != 1 {
		t.Fatalf("uncomparable custom SourceNode evaluated %d times across Render -> SwapGraph -> RenderStream, want 1",
			uncompState.calls)
	}
	for i := range wantMono {
		if math.Abs(float64(gotMono1[i]-wantMono[i])) > 1e-6 {
			t.Fatalf("PreGain ramp mismatch after mid-block SwapGraph at sample %d: got %f, want %f",
				i, gotMono1[i], wantMono[i])
		}
	}

	// Swapping to a graph that unroutes the emitter bus mid-block MUST immediately silence RenderStream:
	eng.Render(256, l, r)
	eng.SwapGraph(gUnrouted)
	eng.RenderStream(1, 256, gotMono1)
	for i, v := range gotMono1 {
		if v != 0 {
			t.Fatalf("expected unrouted emitter stream silent immediately after SwapGraph, got %f at %d", v, i)
		}
	}

	// Verify 0 heap allocations in steady-state Render -> SwapGraph -> RenderStream on custom source:
	eng.SwapGraph(gA)
	var cursor uint64 = 512
	toggle := false
	allocs := testing.AllocsPerRun(4, func() {
		eng.Render(cursor, l, r)
		if toggle {
			eng.SwapGraph(gA)
		} else {
			eng.SwapGraph(gB)
		}
		toggle = !toggle
		eng.RenderStream(1, cursor, gotMono1)
		eng.RenderStream(2, cursor, gotMono2)
		cursor += 256
	})
	if allocs != 0 {
		t.Fatalf("custom SourceNode Render -> SwapGraph -> RenderStream allocated %v objects/op, want 0", allocs)
	}
}

func TestStandaloneHandBuiltBlockCtxLoopBackAndEventMutationNeverReplaysStaleCache(t *testing.T) {
	// 1. InstrumentSource: [0, 512) -> [512, 1024) -> loop back to [0, 512), plus immediate repeat after event/slot swap:
	inst1 := &countingVoiceInst{}
	sy := NewInstrumentSource(10, inst1, nil)
	l := make([]float32, 512)
	r := make([]float32, 512)

	sy.RenderStereo(BlockCtx{Start: 0, Frames: 512}, l, r)
	rendersAfterB0 := inst1.renders
	// Immediate identical [0, 512) with no state changes reuses the preceding block:
	sy.RenderStereo(BlockCtx{Start: 0, Frames: 512}, l, r)
	if inst1.renders != rendersAfterB0 {
		t.Fatalf("expected identical back-to-back [0, 512) hit, renders went %d -> %d", rendersAfterB0, inst1.renders)
	}

	// Pushing a live event invalidates even an immediate [0, 512) repeat:
	sy.HandleEvent(ntaudio.NoteOnEvent(0, 10, 0, 60, 100))
	sy.RenderStereo(BlockCtx{Start: 0, Frames: 512}, l, r)
	if inst1.active[0][60] != 1 || l[0] <= 0 {
		t.Fatalf("expected NoteOn consumed on [0, 512) after HandleEvent, active=%d l[0]=%f", inst1.active[0][60], l[0])
	}

	// Render [512, 1024), then push a second NoteOn (or swap instrument) and loop back to [0, 512):
	sy.RenderStereo(BlockCtx{Start: 512, Frames: 512}, l, r)
	rendersAfterB1 := inst1.renders
	sy.HandleEvent(ntaudio.NoteOnEvent(0, 10, 0, 64, 100))
	sy.RenderStereo(BlockCtx{Start: 0, Frames: 512}, l, r)
	if inst1.renders == rendersAfterB1 || inst1.active[0][64] != 1 {
		t.Fatalf("looping back to [0, 512) after [512, 1024) replayed stale cache: renders=%d->%d active64=%d",
			rendersAfterB1, inst1.renders, inst1.active[0][64])
	}

	// Swapping the instrument via Slot().Swap also invalidates an immediate [0, 512) repeat:
	inst2 := &countingVoiceInst{}
	sy.Slot().Swap(inst2)
	sy.RenderStereo(BlockCtx{Start: 0, Frames: 512}, l, r)
	if inst2.renders == 0 {
		t.Fatal("expected swapped instrument rendered on [0, 512) instead of replaying old instrument cache")
	}

	// 2. PCMSourceNode: [0, 512) (0.10) -> [512, 1024) (0.30) -> loop back to [0, 512) MUST drain 0.50 (not replay 0.10):
	pcmSrc, err := pcm.New(pcm.Config{
		SampleRate:             48000,
		Channels:               2,
		EngineRate:             48000,
		JitterBuffer:           time.Millisecond,
		BufferCapacity:         500 * time.Millisecond,
		DisableDriftCorrection: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pcmSrc.Close()

	amps := []float32{0.10, 0.30, 0.50, 0.70}
	pcmBuf := make([]float32, len(amps)*512*2)
	for reg, amp := range amps {
		for i := 0; i < 512*2; i++ {
			pcmBuf[reg*1024+i] = amp
		}
	}
	if _, err := pcmSrc.WriteFloat32(pcmBuf, pcm.ChunkMeta{PTS: 0}); err != nil {
		t.Fatal(err)
	}

	pcmNode := NewPCMSourceNode(20, pcmSrc)
	pcmNode.RenderStereo(BlockCtx{Start: 0, Frames: 512}, l, r)
	if math.Abs(float64(l[256]-0.10)) > 1e-3 {
		t.Fatalf("first [0, 512) = %f, want 0.10", l[256])
	}
	pcmNode.RenderStereo(BlockCtx{Start: 512, Frames: 512}, l, r)
	if math.Abs(float64(l[256]-0.30)) > 1e-3 {
		t.Fatalf("second [512, 1024) = %f, want 0.30", l[256])
	}
	// Loop back to [0, 512): MUST consume the third 512-frame region (0.50)!
	pcmNode.RenderStereo(BlockCtx{Start: 0, Frames: 512}, l, r)
	if math.Abs(float64(l[256]-0.50)) > 1e-3 {
		t.Fatalf("loop-back [0, 512) replayed stale cache: got %f, want 0.50", l[256])
	}
	// Immediate identical [0, 512) repeat still hits the most recently rendered block (0.50):
	bufAfterLoop := pcmSrc.BufferedFrames()
	pcmNode.RenderStereo(BlockCtx{Start: 0, Frames: 512}, l, r)
	if pcmSrc.BufferedFrames() != bufAfterLoop {
		t.Fatal("expected immediate identical [0, 512) repeat to hit preceding block cache")
	}

	// Attaching pcmNode to an Engine via SwapGraph invalidates the pre-attach standalone cache:
	chMeter := &AtomicMeter{}
	gb := NewGraphBuilder(512)
	gb.AddChannel(101, pcmNode, 0, 1.0, 0.0, chMeter)
	eng := New(Config{SampleRate: 48000})
	eng.SwapGraph(gb.Build())
	eng.Render(0, l, r)
	if got := chMeter.Snapshot().PeakL; math.Abs(float64(got-0.70)) > 0.02 {
		t.Fatalf("Engine.Render(0) replayed pre-attach standalone cache: PeakL=%f, want ~0.70", got)
	}
}

type nonComparableEmbeddedPCMWrapper struct {
	*PCMSourceNode
	env []float32
}

func (w nonComparableEmbeddedPCMWrapper) TargetID() ntaudio.TargetID {
	if w.PCMSourceNode == nil {
		return 0
	}
	return w.PCMSourceNode.TargetID()
}

func (w nonComparableEmbeddedPCMWrapper) RenderStereo(ctx BlockCtx, left, right []float32) {
	if w.PCMSourceNode == nil {
		clear(left[:ctx.Frames])
		clear(right[:ctx.Frames])
		return
	}
	w.PCMSourceNode.RenderStereo(ctx, left, right)
}

type nonComparableEmbeddedInstWrapper struct {
	*InstrumentSource
	env []float32
}

func (w nonComparableEmbeddedInstWrapper) TargetID() ntaudio.TargetID {
	if w.InstrumentSource == nil {
		return 0
	}
	return w.InstrumentSource.TargetID()
}

func (w nonComparableEmbeddedInstWrapper) RenderStereo(ctx BlockCtx, left, right []float32) {
	if w.InstrumentSource == nil {
		clear(left[:ctx.Frames])
		clear(right[:ctx.Frames])
		return
	}
	w.InstrumentSource.RenderStereo(ctx, left, right)
}

func TestSwapGraphNonComparableEmbeddedSourceWrapperDoesNotPanic(t *testing.T) {
	pcmSrc, err := pcm.New(pcm.Config{
		SampleRate:     48000,
		Channels:       2,
		EngineRate:     48000,
		JitterBuffer:   time.Millisecond,
		BufferCapacity: 250 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pcmSrc.Close()

	pcmNode := NewPCMSourceNode(20, pcmSrc)
	instNode := NewInstrumentSource(10, &fanoutTrackInst{}, nil)

	gb1 := NewGraphBuilder(256)
	gb1.AddChannel(101, nonComparableEmbeddedPCMWrapper{PCMSourceNode: pcmNode, env: []float32{1.0}}, 0, 1.0, 0.0, nil)
	gb1.AddChannel(102, nonComparableEmbeddedInstWrapper{InstrumentSource: instNode, env: []float32{1.0}}, 0, 1.0, 0.0, nil)
	gb1.AddChannel(103, nonComparableEmbeddedPCMWrapper{PCMSourceNode: nil, env: []float32{0.0}}, 0, 1.0, 0.0, nil)
	g1 := gb1.Build()

	gb2 := NewGraphBuilder(256)
	gb2.AddChannel(101, nonComparableEmbeddedPCMWrapper{PCMSourceNode: pcmNode, env: []float32{0.5, 0.5}}, 0, 1.0, 0.0, nil)
	gb2.AddChannel(102, nonComparableEmbeddedInstWrapper{InstrumentSource: instNode, env: []float32{0.5, 0.5}}, 0, 1.0, 0.0, nil)
	g2 := gb2.Build()

	gEmpty := NewGraphBuilder(256).Build()

	eng := New(Config{SampleRate: 48000})
	l := make([]float32, 256)
	r := make([]float32, 256)

	eng.SwapGraph(g1)
	eng.Render(0, l, r)
	// Swapping to another graph holding non-comparable embedded value wrappers must never panic:
	eng.SwapGraph(g2)
	eng.Render(256, l, r)
	eng.SwapGraph(gEmpty)
	eng.Render(512, l, r)
	eng.SwapGraph(g1)
	eng.Render(768, l, r)
	eng.ResetSession()
}

func TestSwapGraphDetachPreservesFutureScheduledNotesAndDropsPastDuePreDetachNotes(t *testing.T) {
	smfData := smf.New()
	smfData.TimeFormat = smf.MetricTicks(480)
	var tr smf.Track
	tr.Add(0, smf.MetaTempo(120.0))
	tr.Close(1920)
	_ = smfData.Add(tr)
	var smfBuf bytes.Buffer
	if _, err := smfData.WriteTo(&smfBuf); err != nil {
		t.Fatal(err)
	}
	song, err := midi.Parse(smfBuf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	sq := seq.New(song, seq.Config{SampleRate: ntaudio.SampleRate})
	sq.Play()
	drv := NewSequencerDriver(sq)

	rawDriven := &fanoutTrackInst{}
	rawStandalone := &fanoutTrackInst{}
	syDriven := NewInstrumentSource(10, rawDriven, nil)
	syStandalone := NewInstrumentSource(11, rawStandalone, nil)

	buildBoth := func() *Graph {
		gb := NewGraphBuilder(256)
		gb.AddSequencerFanout(drv, []*InstrumentSource{syDriven})
		gb.AddChannel(101, syDriven, 0, 1.0, 0.0, nil)
		gb.AddChannel(102, syStandalone, 0, 1.0, 0.0, nil)
		return gb.Build()
	}
	gEmpty := NewGraphBuilder(256).Build()

	eng := New(Config{SampleRate: ntaudio.SampleRate})
	eng.SwapGraph(buildBoth())

	// Queue BOTH:
	// - a past-due pre-detach NoteOn(55) at frame 2,000 (falls inside detached window [1024, 4096)), and
	// - a future-scheduled NoteOn(67) at frame 6,000 + NoteOff(67) at frame 7,000 (after reattach at 4,096).
	for _, tc := range []struct {
		sy     *InstrumentSource
		target ntaudio.TargetID
	}{
		{sy: syDriven, target: 10},
		{sy: syStandalone, target: 11},
	} {
		tc.sy.HandleEvent(ntaudio.NoteOnEvent(2000, tc.target, 0, 55, 100))
		tc.sy.HandleEvent(ntaudio.NoteOnEvent(6000, tc.target, 0, 67, 100))
		tc.sy.HandleEvent(ntaudio.NoteOffEvent(7000, tc.target, 0, 67, 0))
	}

	l := make([]float32, 256)
	r := make([]float32, 256)
	var cursor uint64
	for cursor < 1024 {
		eng.Render(cursor, l, r)
		cursor += 256
	}

	// Swap both instruments out across [1024, 4096) and reattach at frame 4,096 (before frame 6,000!):
	eng.SwapGraph(gEmpty)
	for cursor < 4096 {
		eng.Render(cursor, l, r)
		cursor += 256
	}
	eng.SwapGraph(buildBoth())
	eng.Render(cursor, l, r)
	cursor += 256

	if rawDriven.active[0][55] != 0 || rawStandalone.active[0][55] != 0 {
		t.Fatalf("past-due pre-detach NoteOn(55) fired late on reattach: driven=%d standalone=%d",
			rawDriven.active[0][55], rawStandalone.active[0][55])
	}
	if rawDriven.active[0][67] != 0 || rawStandalone.active[0][67] != 0 {
		t.Fatalf("future NoteOn(67) fired early before frame 6000: driven=%d standalone=%d",
			rawDriven.active[0][67], rawStandalone.active[0][67])
	}

	// Advance past frame 6,000 (before 7,000): future NoteOn(67) MUST fire on schedule!
	for cursor < 6400 {
		eng.Render(cursor, l, r)
		cursor += 256
	}
	if rawDriven.active[0][67] != 1 || rawStandalone.active[0][67] != 1 {
		t.Fatalf("future-scheduled NoteOn(67) lost across SwapGraph detach/reattach: driven=%d standalone=%d",
			rawDriven.active[0][67], rawStandalone.active[0][67])
	}

	// Advance past frame 7,000: matching NoteOff(67) releases cleanly!
	for cursor < 7424 {
		eng.Render(cursor, l, r)
		cursor += 256
	}
	if rawDriven.active[0][67] != 0 || rawStandalone.active[0][67] != 0 {
		t.Fatalf("matching future NoteOff(67) did not release voice: driven=%d standalone=%d",
			rawDriven.active[0][67], rawStandalone.active[0][67])
	}
}

func TestToggleExternalSpatialBetweenRenderAndRenderStreamEvaluatesCustomSourceOnce(t *testing.T) {
	src := &statefulUncachedPhaseSource{target: 10}
	emParams := spatial.DefaultEmitterParams()
	emParams.Pos = [3]float32{0, 1, 0}

	// Use maxBlock=256 and render 512 frames (2 chunks) with a ramping Master gain (0.40 -> 0.80)
	// and PreGain=0.50 so multi-chunk Render + GainRamp adjustment are both verified:
	gb := NewGraphBuilder(256)
	gb.SetMasterRamp(900, 0.40, 0.80, nil)
	em := gb.AddEmitter(101, 1, src, 0, emParams, nil)
	em.PreGain = NewGainRamp(0.50)

	eng := New(Config{SampleRate: 48000, ExternalSpatial: false})
	eng.SwapGraph(gb.Build())

	l := make([]float32, 512)
	r := make([]float32, 512)
	mono := make([]float32, 512)

	// 1. Render [0, 512) (2 chunks of 256) while ExternalSpatial == false,
	// toggle SetExternalSpatial(true) mid-block, then call RenderStream(1, 0, mono):
	eng.Render(0, l, r)
	if src.calls != 2 || src.phase != 512 {
		t.Fatalf("expected 2 chunk evaluations (512 frames) during Render, got calls=%d phase=%d",
			src.calls, src.phase)
	}
	eng.SetExternalSpatial(true)
	eng.RenderStream(1, 0, mono)

	if src.calls != 2 || src.phase != 512 {
		t.Fatalf("SetExternalSpatial(true) between Render and RenderStream re-evaluated custom source: calls=%d phase=%d, want 2 / 512",
			src.calls, src.phase)
	}
	// Verify master ramp (0.40 -> 0.80 across first 256-frame chunk, 0.80 across second 256-frame chunk) was applied:
	for i := 0; i < 512; i++ {
		raw := 0.25 + 0.001*float32((i+1)%128)
		masGain := float32(0.80)
		if i < 256 {
			masGain = 0.40 + ((0.80-0.40)/256.0)*float32(i+1)
		}
		want := raw * 0.50 * masGain
		if math.Abs(float64(mono[i]-want)) > 1e-5 {
			t.Fatalf("false->true toggle mono[%d] = %f, want %f", i, mono[i], want)
		}
	}

	// 2. Reverse toggle: Render [512, 1024) while ExternalSpatial == true,
	// toggle SetExternalSpatial(false) mid-block, then call RenderStream(1, 512, mono):
	eng.Render(512, l, r)
	if src.calls != 4 || src.phase != 1024 {
		t.Fatalf("expected 4 total chunk evaluations (1024 frames), got calls=%d phase=%d",
			src.calls, src.phase)
	}
	eng.SetExternalSpatial(false)
	eng.RenderStream(1, 512, mono)

	if src.calls != 4 || src.phase != 1024 {
		t.Fatalf("SetExternalSpatial(false) between Render and RenderStream re-evaluated custom source: calls=%d phase=%d, want 4 / 1024",
			src.calls, src.phase)
	}
	for i := 0; i < 512; i++ {
		raw := 0.25 + 0.001*float32((512+i+1)%128)
		want := raw * 0.50 // pre-master mono when ExternalSpatial == false
		if math.Abs(float64(mono[i]-want)) > 1e-5 {
			t.Fatalf("true->false toggle mono[%d] = %f, want %f", i, mono[i], want)
		}
	}

	// 3. Verify 0 heap allocations across mid-block ExternalSpatial toggles:
	var cursor uint64 = 1024
	ext := false
	allocs := testing.AllocsPerRun(4, func() {
		eng.Render(cursor, l[:256], r[:256])
		ext = !ext
		eng.SetExternalSpatial(ext)
		eng.RenderStream(1, cursor, mono[:256])
		cursor += 256
	})
	if allocs != 0 {
		t.Fatalf("mid-block SetExternalSpatial Render+RenderStream allocated %v objects/op, want 0", allocs)
	}
}

type latencyCompBareWrapper struct {
	target ntaudio.TargetID
	inner  SourceNode
	delay  uint64
}

func (w *latencyCompBareWrapper) TargetID() ntaudio.TargetID { return w.target }
func (w *latencyCompBareWrapper) HandleEvent(ev ntaudio.Event) {
	w.inner.HandleEvent(ev)
}
func (w *latencyCompBareWrapper) ResetSession() {
	w.inner.ResetSession()
}
func (w *latencyCompBareWrapper) RenderStereo(ctx BlockCtx, left, right []float32) {
	shifted := uint64(0)
	if ctx.Start > w.delay {
		shifted = ctx.Start - w.delay
	}
	w.inner.RenderStereo(BlockCtx{Start: shifted, Frames: ctx.Frames}, left, right)
}

func TestLatencyCompensatingHandBuiltWrapperOnFanoutTargetNeverCutsVoices(t *testing.T) {
	smfData := smf.New()
	smfData.TimeFormat = smf.MetricTicks(480)
	var tr smf.Track
	tr.Add(0, smf.MetaTempo(120.0))
	tr.Add(0, smf.Message{0xB0, ntaudio.CCSustainPedal, 127})
	tr.Add(0, smf.Message{0x90, 60, 100})
	tr.Add(1920, smf.Message{0x80, 60, 0})
	tr.Close(1920)
	_ = smfData.Add(tr)
	var smfBuf bytes.Buffer
	if _, err := smfData.WriteTo(&smfBuf); err != nil {
		t.Fatal(err)
	}
	song, err := midi.Parse(smfBuf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	sq := seq.New(song, seq.Config{SampleRate: ntaudio.SampleRate})
	sq.Play()
	drv := NewSequencerDriver(sq)

	raw := &fanoutTrackInst{}
	sy := NewInstrumentSource(10, raw, nil)
	wrap := &latencyCompBareWrapper{target: 10, inner: sy, delay: 512}

	meter := &AtomicMeter{}
	gbDriven := NewGraphBuilder(256)
	gbDriven.AddSequencerFanout(drv, []*InstrumentSource{sy})
	gbDriven.AddChannel(101, wrap, 0, 1.0, 0.0, meter)

	gbDetached := NewGraphBuilder(256)
	gbDetached.AddChannel(101, wrap, 0, 1.0, 0.0, meter)

	eng := New(Config{SampleRate: ntaudio.SampleRate})
	eng.SwapGraph(gbDriven.Build())

	l := make([]float32, 256)
	r := make([]float32, 256)
	// Start at cursor = 1024 so ctx.Start - delay (512) falls completely outside [ctx.Start, ctx.Start+256):
	var cursor uint64 = 1024
	for step := 0; step < 6; step++ {
		eng.Render(cursor, l, r)
		cursor += 256
	}
	if raw.active[0][60] != 1 || meter.Snapshot().PeakL <= 0 {
		t.Fatalf("latency-compensating wrapper failed to play sequenced voice: active=%d", raw.active[0][60])
	}
	if raw.allSoundOffs != 0 || raw.systemResets != 0 {
		t.Fatalf("latency-compensating wrapper falsely reset fanout target: allSoundOffs=%d systemResets=%d",
			raw.allSoundOffs, raw.systemResets)
	}

	// Removing fanout must still silence the held sequenced voice immediately:
	eng.SwapGraph(gbDetached.Build())
	meter.Snapshot()
	eng.Render(cursor, l, r)
	if raw.active[0][60] != 0 || meter.Snapshot().PeakL != 0 || raw.allSoundOffs != 1 || raw.systemResets != 1 {
		t.Fatalf("expected clean reset after fanout removal: active=%d allSoundOffs=%d systemResets=%d",
			raw.active[0][60], raw.allSoundOffs, raw.systemResets)
	}
}

type compositeHookWrapper struct {
	target ntaudio.TargetID
	inner  SourceNode
}

func (w *compositeHookWrapper) TargetID() ntaudio.TargetID   { return w.target }
func (w *compositeHookWrapper) HandleEvent(ev ntaudio.Event) { w.inner.HandleEvent(ev) }
func (w *compositeHookWrapper) ResetSession()                { w.inner.ResetSession() }
func (w *compositeHookWrapper) WrappedSources() []SourceNode { return []SourceNode{w.inner} }
func (w *compositeHookWrapper) RenderStereo(ctx BlockCtx, left, right []float32) {
	w.inner.RenderStereo(ctx, left, right)
}

func TestWrappedInstrumentSourceDetachAndReattachDropsPastDueNotes(t *testing.T) {
	for _, useCompositeHook := range []bool{true, false} {
		name := "OpaqueForwardingWrapper"
		if useCompositeHook {
			name = "CompositeSourceWrapper"
		}
		t.Run(name, func(t *testing.T) {
			raw := &fanoutTrackInst{}
			sy := NewInstrumentSource(10, raw, nil)
			var wrap SourceNode
			if useCompositeHook {
				wrap = &compositeHookWrapper{target: 10, inner: sy}
			} else {
				wrap = &compositeDelegatingSource{target: 10, inner: sy}
			}

			gbWith := NewGraphBuilder(256)
			gbWith.AddChannel(101, wrap, 0, 1.0, 0.0, nil)
			gWith := gbWith.Build()
			gEmpty := NewGraphBuilder(256).Build()

			eng := New(Config{SampleRate: ntaudio.SampleRate})
			ctrl := eng.AddProducer(64)
			eng.SwapGraph(gWith)

			// Schedule past-due notes (1500, 2000, 2500 inside detached window [1024, 4096))
			// plus a future note (6000..7000 after reattach at 4096):
			sy.HandleEvent(ntaudio.NoteOnEvent(1500, 10, 0, 50, 100))
			sy.HandleEvent(ntaudio.NoteOnEvent(2000, 10, 0, 52, 100))
			sy.HandleEvent(ntaudio.NoteOnEvent(2500, 10, 0, 55, 100))
			sy.HandleEvent(ntaudio.NoteOnEvent(6000, 10, 0, 67, 100))
			sy.HandleEvent(ntaudio.NoteOffEvent(7000, 10, 0, 67, 0))

			l := make([]float32, 256)
			r := make([]float32, 256)
			var cursor uint64
			for cursor < 1024 {
				eng.Render(cursor, l, r)
				cursor += 256
			}
			// If using CompositeSource, also push a past-due note after the last chunk before SwapGraph:
			if useCompositeHook {
				sy.HandleEvent(ntaudio.NoteOnEvent(3000, 10, 0, 57, 100))
			}

			eng.SwapGraph(gEmpty)
			for cursor < 4096 {
				eng.Render(cursor, l, r)
				cursor += 256
			}

			// Reattach at 4096 and push a same-tick AudibleNow NoteOn(72) at frame 3500:
			eng.SwapGraph(gWith)
			_ = ctrl.TryPush(ntaudio.NoteOnEvent(3500, 10, 0, 72, 100))
			eng.Render(cursor, l, r)
			cursor += 256

			for _, staleKey := range []uint8{50, 52, 55, 57} {
				if raw.active[0][staleKey] != 0 {
					t.Fatalf("stale pre-detach NoteOn(%d) fired as late chord on reattach", staleKey)
				}
			}
			if raw.active[0][72] != 1 {
				t.Fatalf("expected same-tick AudibleNow NoteOn(72) preserved on reattach, got %d", raw.active[0][72])
			}
			for cursor < 6400 {
				eng.Render(cursor, l, r)
				cursor += 256
			}
			if raw.active[0][67] != 1 {
				t.Fatalf("expected future NoteOn(67) preserved across wrapped detach/reattach, got %d", raw.active[0][67])
			}
		})
	}
}

func TestMultiChunkRenderMidRenderMasterGainAndMuteAcrossExternalSpatialToggle(t *testing.T) {
	src := &statefulUncachedPhaseSource{target: 10}
	emParams := spatial.DefaultEmitterParams()
	emParams.Pos = [3]float32{0, 1, 0}

	gb := NewGraphBuilder(4096)
	gb.SetMaster(900, 0.25, nil)
	em := gb.AddEmitter(101, 1, src, 0, emParams, nil)
	em.PreGain = NewGainRamp(0.50)

	eng := New(Config{SampleRate: 48000, ExternalSpatial: false})
	ctrl := eng.AddProducer(16)
	eng.SwapGraph(gb.Build())

	// Schedule a Master gain ramp from 0.25 -> 0.75 starting at the second 4096-frame chunk:
	_ = ctrl.TryPush(ntaudio.ParamEvent(4096, 900, ntaudio.ParamGain, 0.75))

	l8192 := make([]float32, 8192)
	r8192 := make([]float32, 8192)
	mono8192 := make([]float32, 8192)

	eng.Render(0, l8192, r8192)
	if src.calls != 2 || src.phase != 8192 {
		t.Fatalf("expected 2 chunks (8192 frames) evaluated during Render, got calls=%d phase=%d", src.calls, src.phase)
	}
	eng.SetExternalSpatial(true)
	eng.RenderStream(1, 0, mono8192)
	if src.calls != 2 {
		t.Fatalf("mid-block SetExternalSpatial(true) re-evaluated source: calls=%d, want 2", src.calls)
	}
	for i := 0; i < 8192; i++ {
		raw := 0.25 + 0.001*float32((i+1)%128)
		masG := float32(0.25)
		if i >= 4096 {
			masG = 0.25 + ((0.75-0.25)/4096.0)*float32((i-4096)+1)
		}
		want := raw * 0.50 * masG
		if math.Abs(float64(mono8192[i]-want)) > 1e-5 {
			t.Fatalf("multi-chunk mid-render master gain mismatch at %d: got %f, want %f", i, mono8192[i], want)
		}
	}

	// Mute Master (gain -> 0) during ExternalSpatial=true Render, then toggle ExternalSpatial=false
	// before RenderStream: pre-master mono MUST remain intact rather than collapsing to silence!
	_ = ctrl.TryPush(ntaudio.ParamEvent(8192, 900, ntaudio.ParamMute, 1.0))
	eng.Render(8192, l8192[:4096], r8192[:4096])  // ramps 0.75 -> 0
	eng.Render(12288, l8192[:4096], r8192[:4096]) // steady-state muted (0.0)
	callsBefore := src.calls
	eng.SetExternalSpatial(false)
	eng.RenderStream(1, 12288, mono8192[:4096])
	if src.calls != callsBefore {
		t.Fatalf("mid-block SetExternalSpatial(false) re-evaluated source: calls=%d->%d", callsBefore, src.calls)
	}
	for i := 0; i < 4096; i++ {
		raw := 0.25 + 0.001*float32((12288+i+1)%128)
		want := raw * 0.50
		if math.Abs(float64(mono8192[i]-want)) > 1e-5 {
			t.Fatalf("muted-master true->false toggle lost pre-master signal at %d: got %f, want %f",
				i, mono8192[i], want)
		}
	}
}

func TestHandBuiltWrapperRewindNeverPromotesStaleWindowToEngineStep(t *testing.T) {
	pcmSrc, err := pcm.New(pcm.Config{
		SampleRate:             48000,
		Channels:               2,
		EngineRate:             48000,
		JitterBuffer:           time.Millisecond,
		BufferCapacity:         500 * time.Millisecond,
		DisableDriftCorrection: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pcmSrc.Close()

	amps := []float32{0.10, 0.30, 0.50}
	pcmBuf := make([]float32, len(amps)*512*2)
	for reg, amp := range amps {
		for i := 0; i < 512*2; i++ {
			pcmBuf[reg*1024+i] = amp
		}
	}
	if _, err := pcmSrc.WriteFloat32(pcmBuf, pcm.ChunkMeta{PTS: 0}); err != nil {
		t.Fatal(err)
	}
	pcmNode := NewPCMSourceNode(20, pcmSrc)
	bareWrap := &bareWrapperFullOrSubSource{target: 21, inner: pcmNode, subChunk: false, useSlice: false}

	meter := &AtomicMeter{}
	gb := NewGraphBuilder(512)
	gb.AddChannel(101, bareWrap, 0, 1.0, 0.0, nil)
	gb.AddChannel(102, pcmNode, 0, 1.0, 0.0, meter)

	eng := New(Config{SampleRate: 48000})
	eng.SwapGraph(gb.Build())

	l := make([]float32, 512)
	r := make([]float32, 512)

	// Pass 1: [0, 512) (0.10) then [512, 1024) (0.30):
	eng.Render(0, l, r)
	eng.Render(512, l, r)

	// Rewind to [0, 512) without ResetSession: MUST render fresh 0.50 rather than promoting 0.10!
	meter.Snapshot()
	eng.Render(0, l, r)
	if got := meter.Snapshot().PeakL; math.Abs(float64(got-0.50)) > 0.02 {
		t.Fatalf("rewind to [0, 512) replayed previous pass's audio: PeakL=%f, want ~0.50 (stale=0.10)", got)
	}
}

type literalBlockCtxCompositeWrapper struct {
	target    ntaudio.TargetID
	inner     SourceNode
	composite bool
}

func (w *literalBlockCtxCompositeWrapper) TargetID() ntaudio.TargetID   { return w.target }
func (w *literalBlockCtxCompositeWrapper) HandleEvent(ev ntaudio.Event) { w.inner.HandleEvent(ev) }
func (w *literalBlockCtxCompositeWrapper) ResetSession()                { w.inner.ResetSession() }
func (w *literalBlockCtxCompositeWrapper) WrappedSources() []SourceNode {
	if !w.composite {
		return nil
	}
	return []SourceNode{w.inner}
}
func (w *literalBlockCtxCompositeWrapper) RenderStereo(ctx BlockCtx, left, right []float32) {
	w.inner.RenderStereo(BlockCtx{Start: ctx.Start, Frames: ctx.Frames}, left, right)
}

func TestManyChunksRenderMasterGainReachesRenderStreamAtExactOffset(t *testing.T) {
	src := &statefulUncachedPhaseSource{target: 10}
	emParams := spatial.DefaultEmitterParams()
	emParams.Pos = [3]float32{0, 1, 0}

	// 16-frame maxBlock across an 8192-frame Render = 512 chunks (> 64):
	gb := NewGraphBuilder(16)
	gb.SetMaster(900, 1.0, nil)
	em := gb.AddEmitter(101, 1, src, 0, emParams, nil)
	em.PreGain = NewGainRamp(0.50)

	eng := New(Config{SampleRate: 48000, ExternalSpatial: true, EventHeapCap: 512})
	ctrl := eng.AddProducer(512)
	eng.SwapGraph(gb.Build())

	// Master ParamGain -> 0.0 at frame offset 6400 (chunk 400 of 512):
	_ = ctrl.TryPush(ntaudio.ParamEvent(6400, 900, ntaudio.ParamGain, 0.0))

	l8192 := make([]float32, 8192)
	r8192 := make([]float32, 8192)
	mono8192 := make([]float32, 8192)

	eng.Render(0, l8192, r8192)
	if src.calls != 512 {
		t.Fatalf("expected 512 16-frame chunks evaluated, got %d", src.calls)
	}
	eng.RenderStream(1, 0, mono8192)
	if src.calls != 512 {
		t.Fatalf("RenderStream re-evaluated source: calls=%d, want 512", src.calls)
	}
	for i := 0; i < 8192; i++ {
		raw := 0.25 + 0.001*float32((i+1)%128)
		var masG float32
		switch {
		case i < 6400:
			masG = 1.0
		case i < 6416:
			masG = 1.0 - (1.0/16.0)*float32((i-6400)+1)
		default:
			masG = 0.0
		}
		want := raw * 0.50 * masG
		if math.Abs(float64(mono8192[i]-want)) > 1e-5 {
			t.Fatalf("512-chunk RenderStream mismatch at frame %d: got %f, want %f", i, mono8192[i], want)
		}
	}

	// Also exercise > 64 distinct non-coalescable ParamGain ramps in a single Render:
	// schedule 100 distinct gain targets at every 64 frames (every 4th 16-frame chunk) over [8192, 16384):
	const base = 8192
	var targets [128]float32
	curG := float32(0.0)
	for stepIdx := 0; stepIdx < 100; stepIdx++ {
		gVal := float32(0.10 + 0.80*float64((stepIdx*17)%100)/100.0)
		if gVal == curG {
			gVal += 0.05
		}
		targets[stepIdx] = gVal
		curG = gVal
		evFrame := uint64(base + stepIdx*64)
		if !ctrl.TryPush(ntaudio.ParamEvent(evFrame, 900, ntaudio.ParamGain, gVal)) {
			t.Fatalf("failed pushing ParamGain event %d", stepIdx)
		}
	}
	eng.Render(base, l8192, r8192)
	eng.RenderStream(1, base, mono8192)

	prevG := float32(0.0)
	for chunkIdx := 0; chunkIdx < 512; chunkIdx++ {
		tgtG := prevG
		if chunkIdx%4 == 0 && chunkIdx/4 < 100 {
			// Note: gridEnd rounds subEnd up to SynthBlockFrames (64), so chunks 0..3 inside each 64-frame
			// synth grid pop the event at chunkIdx%4 == 0!
			tgtG = targets[chunkIdx/4]
		}
		for k := 0; k < 16; k++ {
			idx := chunkIdx*16 + k
			raw := 0.25 + 0.001*float32((base+idx+1)%128)
			masG := tgtG
			if prevG != tgtG {
				masG = prevG + ((tgtG-prevG)/16.0)*float32(k+1)
			}
			want := raw * 0.50 * masG
			if math.Abs(float64(mono8192[idx]-want)) > 1e-5 {
				t.Fatalf("multi-ramp (>64 ramps) mismatch at frame %d (chunk %d+%d): got %f, want %f",
					idx, chunkIdx, k, mono8192[idx], want)
			}
		}
		prevG = tgtG
	}

	// Verify 0 heap allocations across 512-chunk Render + mid-render ParamGain + RenderStream:
	var cursor uint64 = 16384
	flip := false
	allocs := testing.AllocsPerRun(5, func() {
		flip = !flip
		g := float32(0.25)
		if flip {
			g = 0.75
		}
		_ = ctrl.TryPush(ntaudio.ParamEvent(cursor+6400, 900, ntaudio.ParamGain, g))
		eng.Render(cursor, l8192, r8192)
		eng.RenderStream(1, cursor, mono8192)
		cursor += 8192
	})
	if allocs != 0 {
		t.Fatalf("512-chunk Render + RenderStream allocated %v objects/op, want 0", allocs)
	}
}

func TestLiteralBlockCtxWrapperRejoiningFanoutPreservesHeldLiveVoice(t *testing.T) {
	for _, exposeComposite := range []bool{true, false} {
		name := "OpaqueLiteralWrapper"
		if exposeComposite {
			name = "CompositeLiteralWrapper"
		}
		t.Run(name, func(t *testing.T) {
			smfData := smf.New()
			smfData.TimeFormat = smf.MetricTicks(480)
			var tr smf.Track
			tr.Add(0, smf.MetaTempo(120.0))
			tr.Add(0, smf.Message{0x90, 60, 100})
			tr.Add(480, smf.Message{0x80, 60, 0})
			tr.Close(9600)
			_ = smfData.Add(tr)
			var smfBuf bytes.Buffer
			if _, err := smfData.WriteTo(&smfBuf); err != nil {
				t.Fatal(err)
			}
			song, err := midi.Parse(smfBuf.Bytes())
			if err != nil {
				t.Fatal(err)
			}
			sq := seq.New(song, seq.Config{SampleRate: ntaudio.SampleRate})
			sq.Play()
			drv := NewSequencerDriver(sq)

			raw := &fanoutTrackInst{}
			sy := NewInstrumentSource(10, raw, nil)
			wrap := &literalBlockCtxCompositeWrapper{target: 10, inner: sy, composite: exposeComposite}

			meter := &AtomicMeter{}
			gbFan := NewGraphBuilder(256)
			gbFan.AddSequencerFanout(drv, []*InstrumentSource{sy})
			gbFan.AddChannel(101, wrap, 0, 1.0, 0.0, meter)
			gFan := gbFan.Build()

			gbUndriven := NewGraphBuilder(256)
			gbUndriven.AddChannel(101, wrap, 0, 1.0, 0.0, meter)
			gUndriven := gbUndriven.Build()

			eng := New(Config{SampleRate: ntaudio.SampleRate})
			ctrl := eng.AddProducer(32)
			eng.SwapGraph(gFan)

			l := make([]float32, 256)
			r := make([]float32, 256)
			var cursor uint64
			for step := 0; step < 6; step++ {
				eng.Render(cursor, l, r)
				cursor += 256
			}
			if raw.active[0][60] != 1 {
				t.Fatalf("expected sequenced note 60 active during initial fanout, got %d", raw.active[0][60])
			}

			// Swap out of fanout while keeping the same literal-context wrapper in the active graph:
			eng.SwapGraph(gUndriven)
			eng.Render(cursor, l, r)
			cursor += 256
			if raw.active[0][60] != 0 {
				t.Fatalf("expected sequenced note 60 cleared on fanout removal, got %d", raw.active[0][60])
			}

			// Hold a live NoteOn(72) across 14 undriven chunks:
			_ = ctrl.TryPush(ntaudio.NoteOnEvent(cursor, 10, 0, 72, 100))
			for step := 0; step < 14; step++ {
				eng.Render(cursor, l, r)
				cursor += 256
			}
			if raw.active[0][72] != 1 {
				t.Fatalf("expected live note 72 held during undriven period, got %d", raw.active[0][72])
			}
			soundOffsBefore := raw.allSoundOffs
			sysResetsBefore := raw.systemResets

			// Rejoin the fanout: sy never left the graph, so its held live NoteOn(72) MUST NOT be killed!
			eng.SwapGraph(gFan)
			meter.Snapshot()
			eng.Render(cursor, l, r)
			if raw.allSoundOffs != soundOffsBefore || raw.systemResets != sysResetsBefore {
				t.Fatalf("rejoining fanout falsely reset never-detached source: allSoundOffs=%d->%d systemResets=%d->%d",
					soundOffsBefore, raw.allSoundOffs, sysResetsBefore, raw.systemResets)
			}
			if raw.active[0][72] != 1 || meter.Snapshot().PeakL <= 0 {
				t.Fatalf("held live NoteOn(72) killed on fanout rejoin: active=%d peak=%f",
					raw.active[0][72], meter.Snapshot().PeakL)
			}
		})
	}
}

func TestLiteralBlockCtxWrapperExposedSourceRunsDetachCleanup(t *testing.T) {
	for _, useComposite := range []bool{true, false} {
		name := "RegisterSource"
		if useComposite {
			name = "CompositeSource"
		}
		t.Run(name, func(t *testing.T) {
			raw := &fanoutTrackInst{}
			sy := NewInstrumentSource(10, raw, nil)
			wrapTarget := ntaudio.TargetID(10)
			if !useComposite {
				// RegisterSource registers sy (target 10) directly in g.sources for event dispatch,
				// while the outer wrapper owns its own distinct stage TargetID (20).
				wrapTarget = 20
			}
			wrap := &literalBlockCtxCompositeWrapper{target: wrapTarget, inner: sy, composite: useComposite}

			meter := &AtomicMeter{}
			gbWith := NewGraphBuilder(256)
			if !useComposite {
				gbWith.RegisterSource(sy)
			}
			gbWith.AddChannel(101, wrap, 0, 1.0, 0.0, meter)
			gWith := gbWith.Build()
			gEmpty := NewGraphBuilder(256).Build()

			eng := New(Config{SampleRate: ntaudio.SampleRate})
			ctrl := eng.AddProducer(64)
			eng.SwapGraph(gWith)

			// Engage sustain + sostenuto pedals and hold live NoteOn(64):
			_ = ctrl.TryPush(ntaudio.CCEvent(0, 10, 0, ntaudio.CCSustainPedal, 127))
			_ = ctrl.TryPush(ntaudio.CCEvent(0, 10, 0, ntaudio.CCSostenuto, 127))
			_ = ctrl.TryPush(ntaudio.NoteOnEvent(0, 10, 0, 64, 100))

			l := make([]float32, 256)
			r := make([]float32, 256)
			var cursor uint64
			for step := 0; step < 4; step++ {
				eng.Render(cursor, l, r)
				cursor += 256
			}
			if raw.active[0][64] != 1 || raw.cc[0][ntaudio.CCSustainPedal] != 127 || raw.cc[0][ntaudio.CCSostenuto] != 127 {
				t.Fatalf("expected note 64 and pedals active before detach: active=%d cc64=%d cc66=%d",
					raw.active[0][64], raw.cc[0][ntaudio.CCSustainPedal], raw.cc[0][ntaudio.CCSostenuto])
			}

			// Zero-chunk swap bounce (SwapGraph out and immediately back with no Render in between)
			// MUST NOT reset the held note or pedals:
			eng.SwapGraph(gEmpty)
			eng.SwapGraph(gWith)
			eng.Render(cursor, l, r)
			cursor += 256
			if raw.active[0][64] != 1 || raw.cc[0][ntaudio.CCSustainPedal] != 127 {
				t.Fatalf("zero-chunk SwapGraph bounce falsely reset held voice: active=%d cc64=%d",
					raw.active[0][64], raw.cc[0][ntaudio.CCSustainPedal])
			}

			// Queue a past-due pre-detach NoteOn(50) (frame 2000 inside detached window [1280, 3840))
			// and a future NoteOn(67) (frame 4500 after reattach at 3840):
			sy.HandleEvent(ntaudio.NoteOnEvent(2000, 10, 0, 50, 100))
			sy.HandleEvent(ntaudio.NoteOnEvent(4500, 10, 0, 67, 100))

			// Swap to empty graph for 10 rendered chunks:
			eng.SwapGraph(gEmpty)
			for step := 0; step < 10; step++ {
				eng.Render(cursor, l, r)
				cursor += 256
			}

			// Reattach and render: held note 64, sustain/sostenuto pedals, and past-due NoteOn(50)
			// must all be cleared, while future NoteOn(67) remains scheduled!
			eng.SwapGraph(gWith)
			meter.Snapshot()
			eng.Render(cursor, l, r)
			cursor += 256
			if raw.active[0][64] != 0 || meter.Snapshot().PeakL != 0 {
				t.Fatalf("held note 64 survived 10-chunk detach on literal-BlockCtx wrapper: active=%d peak=%f",
					raw.active[0][64], meter.Snapshot().PeakL)
			}
			if raw.cc[0][ntaudio.CCSustainPedal] != 0 || raw.cc[0][ntaudio.CCSostenuto] != 0 {
				t.Fatalf("pedals not reset after 10-chunk detach: cc64=%d cc66=%d",
					raw.cc[0][ntaudio.CCSustainPedal], raw.cc[0][ntaudio.CCSostenuto])
			}
			if raw.active[0][50] != 0 {
				t.Fatalf("past-due pre-detach NoteOn(50) fired on reattach")
			}

			for cursor < 4864 {
				eng.Render(cursor, l, r)
				cursor += 256
			}
			if raw.active[0][67] != 1 {
				t.Fatalf("expected future NoteOn(67) preserved across detach/reattach, got %d", raw.active[0][67])
			}
		})
	}
}

func TestDetachedInstrumentSourceWithSequencerChangeSilencesVoicesOnReattach(t *testing.T) {
	font, err := sf2.ParseSoundFont(testutil.MinimalPianoSF2())
	if err != nil {
		t.Fatal(err)
	}

	buildHeldTwoNoteSong := func(startTick uint32) *midi.File {
		smfData := smf.New()
		smfData.TimeFormat = smf.MetricTicks(480)
		var tr smf.Track
		tr.Add(0, smf.MetaTempo(120.0))
		if startTick > 0 {
			tr.Add(startTick, smf.Message{0x90, 67, 100})
			tr.Add(960, smf.Message{0x80, 67, 0})
			tr.Close(960)
		} else {
			tr.Add(0, smf.Message{0xB0, ntaudio.CCSustainPedal, 127})
			tr.Add(0, smf.Message{0x90, 60, 100})
			tr.Add(0, smf.Message{0x90, 64, 100})
			tr.Add(9600, smf.Message{0x80, 60, 0})
			tr.Add(0, smf.Message{0x80, 64, 0})
			tr.Close(9600)
		}
		_ = smfData.Add(tr)
		var buf bytes.Buffer
		if _, err := smfData.WriteTo(&buf); err != nil {
			t.Fatal(err)
		}
		song, err := midi.Parse(buf.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		return song
	}

	songHeld := buildHeldTwoNoteSong(0)
	songDelayed := buildHeldTwoNoteSong(1920) // first note 2.0s into song

	blockPeak := func(l, r []float32) float32 {
		var pk float32
		for i := range l {
			if a := float32(math.Abs(float64(l[i]))); a > pk {
				pk = a
			}
		}
		for i := range r {
			if a := float32(math.Abs(float64(r[i]))); a > pk {
				pk = a
			}
		}
		return pk
	}

	cases := []struct {
		name           string
		setNil         bool
		playOther      bool
		literalWrapper bool
		withFX         bool
	}{
		{name: "SetSequencerNil", setNil: true},
		{name: "SetSequencerStoppedOther", setNil: false, playOther: false},
		{name: "SetSequencerPlayingDelayedOther", setNil: false, playOther: true},
		{name: "LiteralWrapperSetSequencerOther", setNil: false, playOther: false, literalWrapper: true},
		{name: "WithReverbAndChorus", setNil: false, playOther: false, withFX: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := sf2.SynthConfig{SampleRate: ntaudio.SampleRate}
			if tc.withFX {
				cfg = sf2.DefaultSynthConfig()
			}
			synth, err := sf2.NewSynth(font, cfg)
			if err != nil {
				t.Fatal(err)
			}
			sq1 := seq.New(songHeld, seq.Config{SampleRate: ntaudio.SampleRate})
			sq1.Play()
			src := NewInstrumentSource(10, synth, sq1)

			var node SourceNode = src
			if tc.literalWrapper {
				node = &literalBlockCtxCompositeWrapper{target: 10, inner: src, composite: true}
			}

			meter := &AtomicMeter{}
			gbWith := NewGraphBuilder(256)
			gbWith.AddChannel(101, node, 0, 1.0, 0.0, meter)
			gWith := gbWith.Build()
			gEmpty := NewGraphBuilder(256).Build()

			eng := New(Config{SampleRate: ntaudio.SampleRate})
			eng.SwapGraph(gWith)

			l := make([]float32, 256)
			r := make([]float32, 256)
			var cursor uint64
			for step := 0; step < 6; step++ {
				eng.Render(cursor, l, r)
				cursor += 256
			}
			preDetachPeak := blockPeak(l, r)
			if preDetachPeak <= 0.05 {
				t.Fatalf("expected two sounding SF2 voices before detach, got peak=%f", preDetachPeak)
			}

			// Detach for 20 blocks and replace/clear the source's sequencer while out of the graph:
			eng.SwapGraph(gEmpty)
			for step := 0; step < 20; step++ {
				eng.Render(cursor, l, r)
				cursor += 256
			}
			var sq2 *seq.Sequencer
			if tc.setNil {
				src.SetSequencer(nil)
			} else {
				sq2 = seq.New(songDelayed, seq.Config{SampleRate: ntaudio.SampleRate})
				if tc.playOther {
					sq2.Play()
				}
				src.SetSequencer(sq2)
			}

			// Reattach: dry voices MUST be completely silent (peak == 0.0); with Freeverb FX enabled,
			// only the low-level room comb-filter tail may remain (never the ~0.082/0.063 ringing voice tail):
			eng.SwapGraph(gWith)
			meter.Snapshot()
			eng.Render(cursor, l, r)
			cursor += 256
			maxAllowed := float32(0)
			if tc.withFX {
				maxAllowed = 0.01
			}
			if pk := blockPeak(l, r); pk > maxAllowed || meter.Snapshot().PeakL > maxAllowed {
				t.Fatalf("orphaned voices sounded on first block after reattach with sequencer change: peak=%f meter=%f (max=%f)",
					pk, meter.Snapshot().PeakL, maxAllowed)
			}
			for step := 0; step < 8; step++ {
				eng.Render(cursor, l, r)
				cursor += 256
			}
			if pk := blockPeak(l, r); pk > maxAllowed {
				t.Fatalf("orphaned voices still sounding eight blocks after reattach: peak=%f (max=%f)", pk, maxAllowed)
			}

			if tc.playOther {
				// Advance past the 2.0s delayed note onset and confirm the replacement sequencer plays normally:
				var maxLater float32
				for step := 0; step < 400; step++ {
					eng.Render(cursor, l, r)
					cursor += 256
					if pk := blockPeak(l, r); pk > maxLater {
						maxLater = pk
					}
				}
				if maxLater <= 0.02 {
					t.Fatalf("expected replacement sequencer note to sound later, got maxPeak=%f", maxLater)
				}
			}
		})
	}
}
