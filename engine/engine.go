// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package engine

import (
	"reflect"
	"runtime"
	"sync"
	"sync/atomic"

	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/engine/spatial"
	"nimbleterminal.dev/ntaudio/internal/ring"
)

// DefaultEmitterCacheFrames is the minimum preallocated mono cache length per EmitterStrip.
const DefaultEmitterCacheFrames = 65536

const (
	emitterOverflowBlocks   = 8
	sourceCacheWindowBlocks = 8
)

// ChannelStrip routes a non-spatialized SourceNode through smoothed Gain + Pan
// into a named/indexed stereo Bus (used for head-locked beds, UI sounds, and
// non-spatial synth patches).
type ChannelStrip struct {
	Target   ntaudio.TargetID
	Source   SourceNode
	BusIndex int
	Gain     GainRamp
	Pan      PanRamp
	Meter    *AtomicMeter
}

// EmitterStrip routes a SourceNode through smoothed pre-spatial mono Gain into
// an Emitter mono stream (StreamID), then through spatial.Panner into a stereo Bus.
type EmitterStrip struct {
	Target         ntaudio.TargetID
	StreamID       ntaudio.StreamID
	Source         SourceNode
	BusIndex       int
	PreGain        GainRamp
	Params         spatial.EmitterParams
	Panner         spatial.Panner
	Meter          *AtomicMeter
	RoutedToMaster bool
}

type emitterCacheSlot struct {
	streamID            ntaudio.StreamID
	target              ntaudio.TargetID
	source              SourceNode
	sourceComparable    bool
	sessEpoch           uint64
	cachedStart         uint64
	cachedLen           int
	hasCached           bool
	monoBuf             []float32
	overflowCachedStart uint64
	overflowCachedLen   int
	hasOverflowCached   bool
	overflowBuf         []float32
	hasOverflow         bool
	overflowStart       uint64
	overflowEnd         uint64
	overflowPreGain     GainRamp
}

func (c *emitterCacheSlot) reset() {
	c.streamID = 0
	c.target = 0
	c.source = nil
	c.sourceComparable = false
	c.hasCached = false
	c.cachedLen = 0
	c.hasOverflowCached = false
	c.overflowCachedLen = 0
	c.hasOverflow = false
}

const maxRecordedMasterChunks = 64

type masterChunkRamp struct {
	start  uint64
	frames int
	gain   GainRamp
}

type streamRenderBank struct {
	slots        []emitterCacheSlot
	masterChunks []masterChunkRamp
}

// BusStrip sums stereo contributions from ChannelStrips and EmitterStrips,
// applies smoothed bus Gain and optional inline StereoStages (such as
// post-emitter Gain/Pan/Meter nodes), updates its AtomicMeter, and sums into Master.
type BusStrip struct {
	Target    ntaudio.TargetID
	Name      string
	Gain      GainRamp
	Stages    []*StereoStage
	Meter     *AtomicMeter
	DestBuses []int
	ToMaster  bool
}

type seqFanout struct {
	driver  *SequencerDriver
	targets []*InstrumentSource
}

type sourceCacheBlock struct {
	start    uint64
	frames   int
	hasBlock bool
}

type sourceCacheSlot struct {
	maxBlock  int
	nextWrite int
	blocks    [sourceCacheWindowBlocks]sourceCacheBlock
	bufL      []float32
	bufR      []float32
}

func (s *sourceCacheSlot) reset() {
	s.nextWrite = 0
	for i := range s.blocks {
		s.blocks[i].hasBlock = false
	}
}

// Graph is a preallocated DSP topology swapped atomically into an Engine via
// Engine.SwapGraph. All scratch buffers are allocated at Build time; evaluating
// a Graph on the render path allocates zero bytes.
type Graph struct {
	maxBlock             int
	wantMonoCap          int
	wantOverflowCap      int
	sources              []SourceNode
	sideTaps             []SourceNode
	sideTapSlots         []int
	channelSlots         []int
	emitterSlots         []int
	emitterRouted        []bool
	emitterSrcComparable []bool
	sourceSlots          []sourceCacheSlot
	seqFans              []seqFanout
	channels             []*ChannelStrip
	emitters             []*EmitterStrip
	buses                []*BusStrip
	busToMaster          []bool
	busDestBuses         [][]int
	busStages            [][]*StereoStage
	busBufL              [][]float32
	busBufR              [][]float32

	masterTarget         ntaudio.TargetID
	masterGain           GainRamp
	masterMeter          *AtomicMeter
	hasPostEmitterStages bool

	scratchL []float32
	scratchR []float32
	scratchM []float32
}

// GraphBuilder constructs a preallocated *Graph off the render path.
type GraphBuilder struct {
	maxBlock           int
	emitterCacheFrames int
	sources            []SourceNode
	sideTaps           []SourceNode
	seqFans            []seqFanout
	sourceSeen         map[SourceNode]bool
	channels           []*ChannelStrip
	emitters           []*EmitterStrip
	buses              []*BusStrip
	masterTarget       ntaudio.TargetID
	masterCurGain      float32
	masterGain         float32
	masterMeter        *AtomicMeter
}

// NewGraphBuilder starts building a Graph with preallocated buffers up to maxBlockFrames.
func NewGraphBuilder(maxBlockFrames int) *GraphBuilder {
	if maxBlockFrames <= 0 {
		maxBlockFrames = DefaultMaxBlockFrames
	}
	b := &GraphBuilder{
		maxBlock:      maxBlockFrames,
		sourceSeen:    make(map[SourceNode]bool),
		masterCurGain: 1.0,
		masterGain:    1.0,
		masterMeter:   &AtomicMeter{},
	}
	// Bus 0 ("main") always exists by default and sums directly into Master.
	b.AddBus(0, "main", 1.0, &AtomicMeter{})
	return b
}

// SetMaster configures the Master bus parameter TargetID, initial gain, and meter.
func (b *GraphBuilder) SetMaster(target ntaudio.TargetID, initialGain float32, meter *AtomicMeter) {
	b.SetMasterRamp(target, initialGain, initialGain, meter)
}

// SetMasterRamp configures the Master bus with an explicit starting and target gain
// so live graph swaps ramp smoothly without step discontinuities.
func (b *GraphBuilder) SetMasterRamp(target ntaudio.TargetID, fromGain, targetGain float32, meter *AtomicMeter) {
	b.masterTarget = target
	b.masterCurGain = fromGain
	b.masterGain = targetGain
	if meter != nil {
		b.masterMeter = meter
	}
}

// AddBus appends a stereo BusStrip (summing into Master by default) and returns its bus index.
func (b *GraphBuilder) AddBus(target ntaudio.TargetID, name string, initialGain float32, meter *AtomicMeter) int {
	if meter == nil {
		meter = &AtomicMeter{}
	}
	idx := len(b.buses)
	b.buses = append(b.buses, &BusStrip{
		Target:   target,
		Name:     name,
		Gain:     NewGainRamp(initialGain),
		Meter:    meter,
		ToMaster: true,
	})
	return idx
}

// SetBusRouting configures whether busIndex sums into Master and/or downstream
// buses (each dest index must satisfy dest > busIndex for single-pass topological evaluation).
func (b *GraphBuilder) SetBusRouting(busIndex int, toMaster bool, destBuses ...int) {
	if busIndex < 0 || busIndex >= len(b.buses) {
		return
	}
	bus := b.buses[busIndex]
	bus.ToMaster = toMaster
	bus.DestBuses = bus.DestBuses[:0]
	for _, d := range destBuses {
		if d > busIndex && d < len(b.buses) {
			bus.DestBuses = append(bus.DestBuses, d)
		}
	}
}

// AddBusStages appends inline StereoStages (Gain, Pan, Meter) to busIndex so
// post-emitter or bus-insert stages execute in exact topological order before
// summing into Master.
func (b *GraphBuilder) AddBusStages(busIndex int, stages ...*StereoStage) {
	if busIndex < 0 || busIndex >= len(b.buses) || len(stages) == 0 {
		return
	}
	b.buses[busIndex].Stages = append(b.buses[busIndex].Stages, stages...)
}

// AddChannel adds a stereo ChannelStrip feeding busIndex. The returned pointer
// is shared with Graphs built from b; once swapped into an active Engine, update
// live parameters via ParamEvent rather than mutating fields unsynchronized.
func (b *GraphBuilder) AddChannel(target ntaudio.TargetID, src SourceNode, busIndex int, gain, pan float32, meter *AtomicMeter) *ChannelStrip {
	b.trackSource(src)
	if busIndex < 0 || busIndex >= len(b.buses) {
		busIndex = 0
	}
	if meter == nil {
		meter = &AtomicMeter{}
	}
	cs := &ChannelStrip{
		Target:   target,
		Source:   src,
		BusIndex: busIndex,
		Gain:     NewGainRamp(gain),
		Pan:      NewPanRamp(pan),
		Meter:    meter,
	}
	b.channels = append(b.channels, cs)
	return cs
}

// SetEmitterCacheFrames sets the minimum preallocated mono stream cache capacity
// (in frames, rounded up to a multiple of maxBlock) for emitters added to b.
func (b *GraphBuilder) SetEmitterCacheFrames(frames int) {
	if frames > 0 {
		b.emitterCacheFrames = frames
	}
}

func (b *GraphBuilder) effectiveEmitterCacheFrames() int {
	want := max(b.maxBlock*8, DefaultEmitterCacheFrames)
	if b.emitterCacheFrames > 0 {
		want = max(b.emitterCacheFrames, b.maxBlock)
	}
	return ((want + b.maxBlock - 1) / b.maxBlock) * b.maxBlock
}

// AddEmitter adds a 3D spatial EmitterStrip (Source -> PreGain -> StreamID -> Panner -> Bus).
// The returned pointer is shared with Graphs built from b; once swapped into an
// active Engine, update live parameters via ParamEvent rather than mutating fields unsynchronized.
func (b *GraphBuilder) AddEmitter(
	target ntaudio.TargetID,
	streamID ntaudio.StreamID,
	src SourceNode,
	busIndex int,
	params spatial.EmitterParams,
	meter *AtomicMeter,
) *EmitterStrip {
	b.trackSource(src)
	if busIndex < 0 || busIndex >= len(b.buses) {
		busIndex = 0
	}
	if streamID == ntaudio.MasterStream {
		streamID = ntaudio.StreamID(len(b.emitters) + 1)
	}
	if meter == nil {
		meter = &AtomicMeter{}
	}
	es := &EmitterStrip{
		Target:         target,
		StreamID:       streamID,
		Source:         src,
		BusIndex:       busIndex,
		PreGain:        NewGainRamp(1.0),
		Params:         params.Sanitized(),
		Meter:          meter,
		RoutedToMaster: b.buses[busIndex].ToMaster,
	}
	b.emitters = append(b.emitters, es)
	return es
}

// RegisterSource registers src in the Graph's event-dispatch and session-reset
// table if it is not already tracked via AddChannel or AddEmitter.
func (b *GraphBuilder) RegisterSource(src SourceNode) {
	b.trackSource(src)
}

// AddSideTap schedules src to be evaluated once per block during Render (for
// metering or stage side-effects) without summing its audio into any Bus.
func (b *GraphBuilder) AddSideTap(src SourceNode) {
	if src == nil {
		return
	}
	b.trackSource(src)
	b.sideTaps = append(b.sideTaps, src)
}

// AddSequencerFanout schedules driver to advance once per render chunk and fan
// its MIDI events out in lockstep to targets. Duplicate targets and multiple
// AddSequencerFanout calls for the same driver are coalesced automatically.
func (b *GraphBuilder) AddSequencerFanout(driver *SequencerDriver, targets []*InstrumentSource) {
	if driver == nil || len(targets) == 0 {
		return
	}
	for i := range b.seqFans {
		if b.seqFans[i].driver == driver {
			for _, t := range targets {
				if t == nil {
					continue
				}
				b.trackSource(t)
				dup := false
				for _, existing := range b.seqFans[i].targets {
					if existing == t {
						dup = true
						break
					}
				}
				if !dup {
					b.seqFans[i].targets = append(b.seqFans[i].targets, t)
				}
			}
			return
		}
	}
	cp := make([]*InstrumentSource, 0, len(targets))
	for _, t := range targets {
		if t == nil {
			continue
		}
		b.trackSource(t)
		dup := false
		for _, existing := range cp {
			if existing == t {
				dup = true
				break
			}
		}
		if !dup {
			cp = append(cp, t)
		}
	}
	if len(cp) == 0 {
		return
	}
	b.seqFans = append(b.seqFans, seqFanout{driver: driver, targets: cp})
}

func (b *GraphBuilder) trackSource(src SourceNode) {
	if src == nil {
		return
	}
	if rt := reflect.TypeOf(src); rt != nil && rt.Comparable() {
		if b.sourceSeen[src] {
			return
		}
		b.sourceSeen[src] = true
	}
	b.sources = append(b.sources, src)
}

// Build finalizes and returns the preallocated *Graph.
func (b *GraphBuilder) Build() *Graph {
	reachesMaster := make([]bool, len(b.buses))
	hasPostStages := make([]bool, len(b.buses))
	for i := len(b.buses) - 1; i >= 0; i-- {
		bus := b.buses[i]
		if len(bus.Stages) > 0 {
			hasPostStages[i] = true
		}
		if bus.ToMaster {
			reachesMaster[i] = true
		}
		for _, d := range bus.DestBuses {
			if d >= 0 && d < len(b.buses) {
				if reachesMaster[d] {
					reachesMaster[i] = true
				}
				if hasPostStages[d] {
					hasPostStages[i] = true
				}
			}
		}
	}
	wantMonoCap := b.effectiveEmitterCacheFrames()
	wantOverflowCap := b.maxBlock * emitterOverflowBlocks
	graphHasPostEmitterStages := false
	isComparable := func(s SourceNode) bool {
		if s == nil {
			return false
		}
		rt := reflect.TypeOf(s)
		return rt != nil && rt.Comparable()
	}
	emitterRouted := make([]bool, len(b.emitters))
	emitterSrcComparable := make([]bool, len(b.emitters))
	for i, em := range b.emitters {
		routed := false
		if em.BusIndex >= 0 && em.BusIndex < len(b.buses) {
			routed = reachesMaster[em.BusIndex]
			if hasPostStages[em.BusIndex] {
				graphHasPostEmitterStages = true
			}
		}
		emitterRouted[i] = routed
		emitterSrcComparable[i] = isComparable(em.Source)
		em.RoutedToMaster = routed
	}

	// Preallocate Graph-owned maxBlock stereo caches for any SourceNode shared across
	// multiple strips/taps or routed through a spatial EmitterStrip (which may also be
	// read via RenderStream), avoiding duplicate RenderStereo calls at any maxBlock size
	// without mutating live SourceNodes that may still be active in a previous Graph.
	refCounts := make(map[SourceNode]int, len(b.sources))
	emitterSources := make(map[SourceNode]bool, len(b.emitters))
	for _, ch := range b.channels {
		if isComparable(ch.Source) {
			refCounts[ch.Source]++
		}
	}
	for _, em := range b.emitters {
		if isComparable(em.Source) {
			refCounts[em.Source]++
			emitterSources[em.Source] = true
		}
	}
	for _, tap := range b.sideTaps {
		if isComparable(tap) {
			refCounts[tap]++
		}
	}
	slotBySource := make(map[SourceNode]int)
	var sourceSlots []sourceCacheSlot
	assignSlot := func(s SourceNode) int {
		if !isComparable(s) {
			return -1
		}
		if refCounts[s] <= 1 && !emitterSources[s] {
			return -1
		}
		if idx, ok := slotBySource[s]; ok {
			return idx
		}
		idx := len(sourceSlots)
		sourceSlots = append(sourceSlots, sourceCacheSlot{
			maxBlock: b.maxBlock,
			bufL:     make([]float32, b.maxBlock*sourceCacheWindowBlocks),
			bufR:     make([]float32, b.maxBlock*sourceCacheWindowBlocks),
		})
		slotBySource[s] = idx
		return idx
	}
	var gChannels []*ChannelStrip
	channelSlots := make([]int, len(b.channels))
	if len(b.channels) > 0 {
		gChannels = make([]*ChannelStrip, len(b.channels))
		copy(gChannels, b.channels)
		for i, ch := range gChannels {
			channelSlots[i] = assignSlot(ch.Source)
		}
	}
	var gEmitters []*EmitterStrip
	emitterSlots := make([]int, len(b.emitters))
	if len(b.emitters) > 0 {
		gEmitters = make([]*EmitterStrip, len(b.emitters))
		copy(gEmitters, b.emitters)
		for i, em := range gEmitters {
			emitterSlots[i] = assignSlot(em.Source)
		}
	}
	sideTapSlots := make([]int, len(b.sideTaps))
	for i, tap := range b.sideTaps {
		sideTapSlots[i] = assignSlot(tap)
	}
	var gSources []SourceNode
	if len(b.sources) > 0 {
		gSources = make([]SourceNode, len(b.sources))
		copy(gSources, b.sources)
	}
	var gSideTaps []SourceNode
	if len(b.sideTaps) > 0 {
		gSideTaps = make([]SourceNode, len(b.sideTaps))
		copy(gSideTaps, b.sideTaps)
	}
	var gSeqFans []seqFanout
	if len(b.seqFans) > 0 {
		gSeqFans = make([]seqFanout, len(b.seqFans))
		for i, f := range b.seqFans {
			tgts := make([]*InstrumentSource, len(f.targets))
			copy(tgts, f.targets)
			gSeqFans[i] = seqFanout{
				driver:  f.driver,
				targets: tgts,
			}
		}
	}
	var gBuses []*BusStrip
	var busToMaster []bool
	var busDestBuses [][]int
	var busStages [][]*StereoStage
	var busBufL [][]float32
	var busBufR [][]float32
	if len(b.buses) > 0 {
		gBuses = make([]*BusStrip, len(b.buses))
		copy(gBuses, b.buses)
		busToMaster = make([]bool, len(b.buses))
		busDestBuses = make([][]int, len(b.buses))
		busStages = make([][]*StereoStage, len(b.buses))
		busBufL = make([][]float32, len(b.buses))
		busBufR = make([][]float32, len(b.buses))
		for i, bus := range b.buses {
			busToMaster[i] = bus.ToMaster
			if len(bus.DestBuses) > 0 {
				cpDest := make([]int, len(bus.DestBuses))
				copy(cpDest, bus.DestBuses)
				busDestBuses[i] = cpDest
			}
			if len(bus.Stages) > 0 {
				// Copy only the slice header/backing array while preserving caller *StereoStage
				// pointers so live GainRamp/PanRamp state carries across SwapGraph without clicks.
				cpStages := make([]*StereoStage, len(bus.Stages))
				copy(cpStages, bus.Stages)
				busStages[i] = cpStages
			}
			busBufL[i] = make([]float32, b.maxBlock)
			busBufR[i] = make([]float32, b.maxBlock)
		}
	}

	return &Graph{
		maxBlock:             b.maxBlock,
		wantMonoCap:          wantMonoCap,
		wantOverflowCap:      wantOverflowCap,
		sources:              gSources,
		sideTaps:             gSideTaps,
		sideTapSlots:         sideTapSlots,
		channelSlots:         channelSlots,
		emitterSlots:         emitterSlots,
		emitterRouted:        emitterRouted,
		emitterSrcComparable: emitterSrcComparable,
		sourceSlots:          sourceSlots,
		seqFans:              gSeqFans,
		channels:             gChannels,
		emitters:             gEmitters,
		buses:                gBuses,
		busToMaster:          busToMaster,
		busDestBuses:         busDestBuses,
		busStages:            busStages,
		busBufL:              busBufL,
		busBufR:              busBufR,
		masterTarget:         b.masterTarget,
		masterGain:           NewGainRampFrom(b.masterCurGain, b.masterGain, false),
		masterMeter:          b.masterMeter,
		hasPostEmitterStages: graphHasPostEmitterStages,
		scratchL:             make([]float32, b.maxBlock),
		scratchR:             make([]float32, b.maxBlock),
		scratchM:             make([]float32, b.maxBlock),
	}
}

func (g *Graph) MasterMeter() *AtomicMeter { return g.masterMeter }

const sessionHistoryCap = 32

// Engine owns the active atomic *Graph, 3D Listener state, and multi-producer
// SPSC EventMerger, implementing output.Renderer with zero render-path allocations.
type Engine struct {
	sampleRate         int
	graphPtr           atomic.Pointer[Graph]
	swapMu             sync.Mutex   // serializes control-side SwapGraph grace periods only (never touched on render path)
	sessionMu          sync.RWMutex // coordinates ResetSession with multi-node control-plane updates (never touched on render path)
	renderEpoch        atomic.Uint32
	renderActive       [2]atomic.Int64
	events             *ring.EventMerger
	externalSpatial    atomic.Bool
	lastRenderEnd      atomic.Uint64
	prevSessionEnd     atomic.Uint64
	priorSessionsTotal atomic.Uint64
	sessionEpoch       atomic.Uint64
	sessionHistEnd     [sessionHistoryCap]atomic.Uint64
	sessionHistEpoch   [sessionHistoryCap]atomic.Uint64
	masterMeter        *AtomicMeter

	// Control-side stream cache high-water marks (serialized by swapMu) and atomic
	// handoff to the render owner so SwapGraph between Render and RenderStream
	// preserves rendered emitter mono caches across topology swaps with 0 allocs:
	allocStreamSlots  int
	allocMonoCap      int
	allocOverflowCap  int
	allocMasterChunks int
	pendingStreamBank atomic.Pointer[streamRenderBank]

	// Render-owner listener state, emitter stream cache bank, per-chunk master ramps,
	// and monotonic chunk step counter:
	listener         spatial.Listener
	streamBank       []emitterCacheSlot
	streamBankCount  int
	masterChunks     []masterChunkRamp
	masterChunkCount int
	masterFinalGain  GainRamp
	inMasterRender   atomic.Int32
	renderStep       atomic.Uint64
}

// Config configures a new Engine.
type Config struct {
	SampleRate      int
	ExternalSpatial bool
	EventHeapCap    int
}

// New constructs an Engine at 48 kHz (or cfg.SampleRate) with an empty default Graph.
func New(cfg Config) *Engine {
	sr := cfg.SampleRate
	if sr <= 0 {
		sr = ntaudio.SampleRate
	}
	mm := &AtomicMeter{}
	gb := NewGraphBuilder(DefaultMaxBlockFrames)
	gb.SetMaster(0, 1.0, mm)

	e := &Engine{
		sampleRate:        sr,
		events:            ring.NewEventMerger(cfg.EventHeapCap),
		masterMeter:       mm,
		allocMasterChunks: maxRecordedMasterChunks,
		listener:          spatial.DefaultListener(),
		masterChunks:      make([]masterChunkRamp, maxRecordedMasterChunks),
	}
	e.externalSpatial.Store(cfg.ExternalSpatial)
	e.graphPtr.Store(gb.Build())
	return e
}

func (e *Engine) SampleRate() int { return e.sampleRate }

// MasterMeter returns the Engine's persistent master AtomicMeter.
func (e *Engine) MasterMeter() *AtomicMeter { return e.masterMeter }

// SwapGraph atomically replaces the active DSP Graph, waits for any in-flight
// Render or RenderStream calls still observing the previous *Graph to complete,
// and returns the previous *Graph so the caller can safely release or recycle
// its underlying sources off the render path.
//
// If SwapGraph occurs after Engine.Render(start, ...) and before
// Engine.RenderStream(id, start, ...) for the same callback block, surviving
// emitters with matching (StreamID, SourceNode) continue to serve that block's
// pre-spatialized mono signal from Engine's rendered stream cache without
// re-evaluating SourceNode.RenderStereo.
// If next contains post-emitter DSP stages, ExternalSpatial is automatically cleared.
func (e *Engine) SwapGraph(next *Graph) *Graph {
	if next != nil && next.masterMeter == nil {
		next.masterMeter = e.masterMeter
	}
	if next != nil && next.hasPostEmitterStages {
		e.externalSpatial.Store(false)
	}
	e.swapMu.Lock()
	defer e.swapMu.Unlock()

	if next != nil && len(next.emitters) > 0 {
		needSlots := max(e.allocStreamSlots, len(next.emitters))
		needMono := max(e.allocMonoCap, next.wantMonoCap)
		needOver := max(e.allocOverflowCap, next.wantOverflowCap)
		minBlk := max(next.maxBlock, 1)
		needMaster := max(e.allocMasterChunks, (needMono+needOver+minBlk-1)/minBlk+maxRecordedMasterChunks)
		if needSlots > e.allocStreamSlots || needMono > e.allocMonoCap || needOver > e.allocOverflowCap || needMaster > e.allocMasterChunks {
			slots := make([]emitterCacheSlot, needSlots)
			for i := range slots {
				slots[i].monoBuf = make([]float32, needMono)
				slots[i].overflowBuf = make([]float32, needOver)
			}
			bank := &streamRenderBank{
				slots:        slots,
				masterChunks: make([]masterChunkRamp, needMaster),
			}
			e.allocStreamSlots = needSlots
			e.allocMonoCap = needMono
			e.allocOverflowCap = needOver
			e.allocMasterChunks = needMaster
			e.pendingStreamBank.Store(bank)
		}
	}

	cur := e.graphPtr.Load()
	if next != nil && cur != next {
		for _, src := range next.sources {
			forEachSourceRecorder(src, 0, func(rec graphDetachRecorder) {
				if !graphContainsRecorder(cur, rec.graphDetachTarget()) {
					rec.recordGraphAttach(e)
				}
			})
		}
	}

	old := e.graphPtr.Swap(next)
	if old == nil || old == next {
		return old
	}
	curEpoch := e.renderEpoch.Load() & 1
	nextEpoch := curEpoch ^ 1
	for e.renderActive[nextEpoch].Load() > 0 {
		runtime.Gosched()
	}
	e.renderEpoch.Store(nextEpoch)
	for e.renderActive[curEpoch].Load() > 0 {
		runtime.Gosched()
	}
	for _, src := range old.sources {
		forEachSourceRecorder(src, 0, func(rec graphDetachRecorder) {
			if !graphContainsRecorder(next, rec.graphDetachTarget()) {
				rec.recordGraphDetach(e)
			}
		})
	}
	return old
}

const maxCompositeUnwrapDepth = 8

func forEachSourceRecorder(src SourceNode, depth int, fn func(graphDetachRecorder)) {
	if src == nil || depth > maxCompositeUnwrapDepth {
		return
	}
	if rec, ok := src.(graphDetachRecorder); ok && rec.graphDetachTarget() != nil {
		fn(rec)
	}
	if comp, ok := src.(CompositeSource); ok {
		for _, child := range comp.WrappedSources() {
			forEachSourceRecorder(child, depth+1, fn)
		}
	}
}

func graphContainsRecorder(g *Graph, target any) bool {
	if g == nil || target == nil {
		return false
	}
	found := false
	for _, src := range g.sources {
		forEachSourceRecorder(src, 0, func(rec graphDetachRecorder) {
			if rec.graphDetachTarget() == target {
				found = true
			}
		})
		if found {
			return true
		}
	}
	return false
}

// ActiveGraph returns the currently active *Graph.
func (e *Engine) ActiveGraph() *Graph {
	return e.graphPtr.Load()
}

// TrySetExternalSpatial toggles whether spatial EmitterStrips are panned internally
// into Master (false) or exposed exclusively as pre-spatial mono streams via
// RenderStream for Apple's AVAudioEnvironmentNode (true). Returns false without
// enabling external spatialization if the active Graph has post-emitter DSP stages.
func (e *Engine) TrySetExternalSpatial(external bool) bool {
	if external && e.HasPostEmitterStages() {
		return false
	}
	e.externalSpatial.Store(external)
	return true
}

// SetExternalSpatial toggles whether spatial EmitterStrips are panned internally
// into Master (false) or exposed exclusively as pre-spatial mono streams via
// RenderStream for Apple's AVAudioEnvironmentNode (true). Ignored when true if
// the active Graph has post-emitter DSP stages.
func (e *Engine) SetExternalSpatial(external bool) {
	_ = e.TrySetExternalSpatial(external)
}

// ExternalSpatial reports whether external hardware spatialization is active.
func (e *Engine) ExternalSpatial() bool {
	return e.externalSpatial.Load() && !e.HasPostEmitterStages()
}

// HasPostEmitterStages reports whether the active Graph routes any spatial
// EmitterStrip through downstream Bus StereoStages (Gain, Pan, or Meter).
func (e *Engine) HasPostEmitterStages() bool {
	g := e.graphPtr.Load()
	return g != nil && g.hasPostEmitterStages
}

// AddProducer allocates and attaches a dedicated single-producer SPSC Event ring.
func (e *Engine) AddProducer(capacity int) *ring.SPSC[ntaudio.Event] {
	return e.events.AddProducer(capacity)
}

// AttachProducer registers an existing SPSC Event ring with the Engine.
func (e *Engine) AttachProducer(r *ring.SPSC[ntaudio.Event]) {
	e.events.AttachProducer(r)
}

// RemoveProducer detaches r from the Engine.
func (e *Engine) RemoveProducer(r *ring.SPSC[ntaudio.Event]) {
	e.events.RemoveProducer(r)
}

// RenderedFrames returns the end frame of the most recent Render call in the current session.
func (e *Engine) RenderedFrames() uint64 { return e.lastRenderEnd.Load() }

// SessionEpoch returns the monotonic session counter incremented on each ResetSession.
func (e *Engine) SessionEpoch() uint64 { return e.sessionEpoch.Load() }

// PrevSessionEndFrames returns the final RenderedFrames recorded immediately before the most recent ResetSession.
func (e *Engine) PrevSessionEndFrames() uint64 { return e.prevSessionEnd.Load() }

// PriorSessionsRenderedFrames returns the cumulative RenderedFrames across all completed sessions prior to the current session.
func (e *Engine) PriorSessionsRenderedFrames() uint64 { return e.priorSessionsTotal.Load() }

// CompletedSessionFrames returns the final RenderedFrames of completed session epoch,
// or (0, false) if epoch has not completed or has aged out of the bounded history ring.
func (e *Engine) CompletedSessionFrames(epoch uint64) (uint64, bool) {
	slot := epoch % sessionHistoryCap
	if e.sessionHistEpoch[slot].Load() != epoch+1 {
		return 0, false
	}
	end := e.sessionHistEnd[slot].Load()
	if e.sessionHistEpoch[slot].Load() != epoch+1 {
		return 0, false
	}
	return end, true
}

// RLockSession acquires a shared control-plane hold across the current Engine
// session so multi-node control operations never observe a half-reset session.
// Must never be called on the real-time render thread.
func (e *Engine) RLockSession() { e.sessionMu.RLock() }

// RUnlockSession releases a shared session hold acquired by RLockSession.
func (e *Engine) RUnlockSession() { e.sessionMu.RUnlock() }

// ResetSession resets the EventMerger and all SourceNodes in the active Graph
// when an Output starts a new sample-clock session (control-thread lifecycle),
// preserving stateful parameter and program updates queued prior to Start.
func (e *Engine) ResetSession() {
	e.sessionMu.Lock()
	defer e.sessionMu.Unlock()
	e.swapMu.Lock()
	defer e.swapMu.Unlock()

	ended := e.lastRenderEnd.Load()
	ep := e.sessionEpoch.Load()
	slot := ep % sessionHistoryCap
	e.sessionHistEpoch[slot].Store(0)
	e.sessionHistEnd[slot].Store(ended)
	e.sessionHistEpoch[slot].Store(ep + 1)
	e.prevSessionEnd.Store(ended)
	e.priorSessionsTotal.Add(ended)
	e.lastRenderEnd.Store(0)
	e.sessionEpoch.Store(ep + 1)
	e.listener = spatial.DefaultListener()
	g := e.graphPtr.Load()
	if g != nil {
		for _, fan := range g.seqFans {
			if fan.driver != nil {
				fan.driver.ResetSessionAt(ended)
			}
		}
		for _, src := range g.sources {
			if isrc, ok := src.(*InstrumentSource); ok {
				isrc.ResetSessionAt(ended)
			} else {
				src.ResetSession()
			}
		}
		for _, tap := range g.sideTaps {
			tap.ResetSession()
		}
		for i := range g.sourceSlots {
			g.sourceSlots[i].reset()
		}
		for _, em := range g.emitters {
			em.Panner.Reset()
			em.PreGain.Snap()
		}
		e.events.Poll()
		for {
			ev, ok := e.events.PopBefore(^uint64(0))
			if !ok {
				break
			}
			if ev.Kind == ntaudio.EventParam {
				if ev.Target == ntaudio.ListenerTarget {
					e.applyListenerParam(ev.Aux, ev.Value)
				} else {
					e.applyGraphParam(g, ev)
				}
			} else if ev.Kind == ntaudio.EventProgram {
				ev.Frame = 0
				for i := 0; i < len(g.sources); i++ {
					src := g.sources[i]
					if ev.Target == ntaudio.GlobalTarget || src.TargetID() == ev.Target {
						src.HandleEvent(ev)
					}
				}
				for i := 0; i < len(g.sideTaps); i++ {
					tap := g.sideTaps[i]
					if ev.Target == ntaudio.GlobalTarget || tap.TargetID() == ev.Target {
						tap.HandleEvent(ev)
					}
				}
			}
		}
		g.masterGain.Snap()
		for _, ch := range g.channels {
			ch.Gain.Snap()
			ch.Pan.Snap()
		}
		for i, bus := range g.buses {
			bus.Gain.Snap()
			if i < len(g.busStages) {
				for _, st := range g.busStages[i] {
					st.Snap()
				}
			}
		}
	}
	if nb := e.pendingStreamBank.Swap(nil); nb != nil {
		e.streamBank = nb.slots
		e.masterChunks = nb.masterChunks
	}
	for i := range e.streamBank {
		e.streamBank[i].reset()
	}
	e.streamBankCount = 0
	e.masterChunkCount = 0
	e.events.Reset()
}

// Render evaluates the active Graph over [start, start+len(left)) with zero
// heap allocations, zero locks, and zero blocking.
func (e *Engine) Render(start uint64, left, right []float32) {
	total := min(len(left), len(right))
	if total <= 0 {
		return
	}
	ep := e.renderEpoch.Load() & 1
	e.renderActive[ep].Add(1)
	defer e.renderActive[ep].Add(-1)
	e.inMasterRender.Add(1)
	defer e.inMasterRender.Add(-1)

	g := e.graphPtr.Load()
	if nb := e.pendingStreamBank.Swap(nil); nb != nil {
		e.streamBank = nb.slots
		e.masterChunks = nb.masterChunks
	}
	for i := 0; i < e.streamBankCount && i < len(e.streamBank); i++ {
		e.streamBank[i].reset()
	}
	e.streamBankCount = 0
	e.masterChunkCount = 0
	if g == nil {
		clear(left[:total])
		clear(right[:total])
		e.renderStep.Add(1)
		e.lastRenderEnd.Store(start + uint64(total))
		return
	}
	e.streamBankCount = min(len(g.emitters), len(e.streamBank))

	e.events.Poll()
	extSpatial := e.externalSpatial.Load() && !g.hasPostEmitterStages
	sessEpoch := e.sessionEpoch.Load()

	for off := 0; off < total; {
		chunk := total - off
		if chunk > g.maxBlock {
			chunk = g.maxBlock
		}
		subStart := start + uint64(off)
		subEnd := subStart + uint64(chunk)
		gridEnd := ((subEnd + ntaudio.SynthBlockFrames - 1) / ntaudio.SynthBlockFrames) * ntaudio.SynthBlockFrames

		// Dispatch all queued events up to gridEnd before evaluating block DSP:
		for {
			ev, ok := e.events.PopBefore(gridEnd)
			if !ok {
				break
			}
			e.dispatchEvent(g, ev)
		}

		e.recordMasterChunk(subStart, chunk, g.masterGain)

		step := e.renderStep.Add(1)
		e.renderGraphChunk(g, sessEpoch, step, BlockCtx{
			Start:      subStart,
			Frames:     chunk,
			eng:        e,
			sessEpoch:  sessEpoch,
			renderStep: step,
		}, off, extSpatial, left[off:off+chunk], right[off:off+chunk])
		off += chunk
	}
	e.masterFinalGain = g.masterGain
	e.lastRenderEnd.Store(start + uint64(total))
}

func (e *Engine) recordMasterChunk(subStart uint64, frames int, g GainRamp) {
	if frames <= 0 || len(e.masterChunks) == 0 {
		return
	}
	tgt := g.target
	if g.muted {
		tgt = 0
	}
	cur := g.cur
	if !g.initialized {
		cur = tgt
	}
	if cur == tgt && e.masterChunkCount > 0 {
		prev := &e.masterChunks[e.masterChunkCount-1]
		prevTgt := prev.gain.target
		if prev.gain.muted {
			prevTgt = 0
		}
		prevCur := prev.gain.cur
		if !prev.gain.initialized {
			prevCur = prevTgt
		}
		if prevCur == prevTgt && prevTgt == tgt && prev.start+uint64(prev.frames) == subStart {
			prev.frames += frames
			return
		}
	}
	if e.masterChunkCount < len(e.masterChunks) {
		e.masterChunks[e.masterChunkCount] = masterChunkRamp{
			start:  subStart,
			frames: frames,
			gain:   g,
		}
		e.masterChunkCount++
	}
}

func (e *Engine) dispatchEvent(g *Graph, ev ntaudio.Event) {
	if ev.Kind == ntaudio.EventParam {
		if ev.Target == ntaudio.ListenerTarget {
			e.applyListenerParam(ev.Aux, ev.Value)
			return
		}
		e.applyGraphParam(g, ev)
		return
	}
	// Voice / MIDI event -> route to matching SourceNodes (or broadcast on GlobalTarget):
	for i := 0; i < len(g.sources); i++ {
		src := g.sources[i]
		if ev.Target == ntaudio.GlobalTarget || src.TargetID() == ev.Target {
			src.HandleEvent(ev)
		}
	}
}

func (e *Engine) applyListenerParam(paramID uint32, v float32) {
	switch paramID {
	case ntaudio.ParamPosX:
		e.listener.Pos[0] = v
	case ntaudio.ParamPosY:
		e.listener.Pos[1] = v
	case ntaudio.ParamPosZ:
		e.listener.Pos[2] = v
	case ntaudio.ParamRightX:
		e.listener.Right[0] = v
	case ntaudio.ParamRightY:
		e.listener.Right[1] = v
	case ntaudio.ParamRightZ:
		e.listener.Right[2] = v
	case ntaudio.ParamForwardX:
		e.listener.Forward[0] = v
	case ntaudio.ParamForwardY:
		e.listener.Forward[1] = v
	case ntaudio.ParamForwardZ:
		e.listener.Forward[2] = v
	case ntaudio.ParamUpX:
		e.listener.Up[0] = v
	case ntaudio.ParamUpY:
		e.listener.Up[1] = v
	case ntaudio.ParamUpZ:
		e.listener.Up[2] = v
	}
}

func (e *Engine) applyGraphParam(g *Graph, ev ntaudio.Event) {
	if g.masterTarget != 0 && ev.Target == g.masterTarget {
		switch ev.Aux {
		case ntaudio.ParamGain:
			g.masterGain.SetTarget(ev.Value)
		case ntaudio.ParamMute:
			g.masterGain.SetMuted(ev.Value >= 0.5)
		}
	}
	for i := 0; i < len(g.channels); i++ {
		ch := g.channels[i]
		if ch.Target == ev.Target {
			switch ev.Aux {
			case ntaudio.ParamGain:
				ch.Gain.SetTarget(ev.Value)
			case ntaudio.ParamPan:
				ch.Pan.SetPan(ev.Value)
			case ntaudio.ParamMute:
				ch.Gain.SetMuted(ev.Value >= 0.5)
			}
		}
	}
	for i := 0; i < len(g.emitters); i++ {
		em := g.emitters[i]
		if em.Target == ev.Target {
			switch ev.Aux {
			case ntaudio.ParamGain:
				em.Params.Gain = ev.Value
				em.Params = em.Params.Sanitized()
			case ntaudio.ParamPosX:
				em.Params.Pos[0] = ev.Value
			case ntaudio.ParamPosY:
				em.Params.Pos[1] = ev.Value
			case ntaudio.ParamPosZ:
				em.Params.Pos[2] = ev.Value
			case ntaudio.ParamRefDist:
				em.Params.RefDist = ev.Value
				em.Params = em.Params.Sanitized()
			case ntaudio.ParamMaxDist:
				em.Params.MaxDist = ev.Value
				em.Params = em.Params.Sanitized()
			case ntaudio.ParamRolloff:
				em.Params.Rolloff = ev.Value
				em.Params = em.Params.Sanitized()
			case ntaudio.ParamMute:
				em.PreGain.SetMuted(ev.Value >= 0.5)
			}
		}
	}
	for i := 0; i < len(g.buses); i++ {
		bus := g.buses[i]
		if bus.Target != 0 && bus.Target == ev.Target {
			switch ev.Aux {
			case ntaudio.ParamGain:
				bus.Gain.SetTarget(ev.Value)
			case ntaudio.ParamMute:
				bus.Gain.SetMuted(ev.Value >= 0.5)
			}
		}
		if i < len(g.busStages) {
			for j := 0; j < len(g.busStages[i]); j++ {
				g.busStages[i][j].ApplyParam(ev)
			}
		}
	}
	for i := 0; i < len(g.sources); i++ {
		src := g.sources[i]
		if tm, ok := src.(TargetMatcher); ok {
			if tm.MatchesTarget(ev.Target) {
				src.HandleEvent(ev)
			}
		} else if src.TargetID() == ev.Target {
			src.HandleEvent(ev)
		}
	}
	for i := 0; i < len(g.sideTaps); i++ {
		tap := g.sideTaps[i]
		if tm, ok := tap.(TargetMatcher); ok {
			if tm.MatchesTarget(ev.Target) {
				tap.HandleEvent(ev)
			}
		} else if tap.TargetID() == ev.Target {
			tap.HandleEvent(ev)
		}
	}
}

func (g *Graph) evalSource(slotIdx int, src SourceNode, ctx BlockCtx, dstL, dstR []float32, updateCache bool) {
	n := ctx.Frames
	if slotIdx >= 0 && slotIdx < len(g.sourceSlots) {
		slot := &g.sourceSlots[slotIdx]
		if n <= slot.maxBlock {
			for i := 0; i < sourceCacheWindowBlocks; i++ {
				blk := &slot.blocks[i]
				if blk.hasBlock && ctx.Start >= blk.start {
					rel := ctx.Start - blk.start
					if rel < uint64(blk.frames) && uint64(n) <= uint64(blk.frames)-rel {
						off := i*slot.maxBlock + int(rel)
						copy(dstL[:n], slot.bufL[off:off+n])
						copy(dstR[:n], slot.bufR[off:off+n])
						return
					}
				}
			}
		}
		src.RenderStereo(ctx, dstL, dstR)
		if updateCache && n <= slot.maxBlock {
			w := slot.nextWrite
			slot.nextWrite = (w + 1) % sourceCacheWindowBlocks
			base := w * slot.maxBlock
			copy(slot.bufL[base:base+n], dstL[:n])
			copy(slot.bufR[base:base+n], dstR[:n])
			slot.blocks[w] = sourceCacheBlock{
				start:    ctx.Start,
				frames:   n,
				hasBlock: true,
			}
		}
		return
	}
	src.RenderStereo(ctx, dstL, dstR)
}

func (e *Engine) renderGraphChunk(g *Graph, sessEpoch, renderStep uint64, ctx BlockCtx, chunkOffset int, extSpatial bool, outL, outR []float32) {
	n := ctx.Frames
	if chunkOffset == 0 {
		for i := 0; i < len(g.sourceSlots); i++ {
			g.sourceSlots[i].reset()
		}
	}
	if len(g.seqFans) > 0 {
		subEnd := ctx.Start + uint64(n)
		for i := 0; i < len(g.seqFans); i++ {
			fan := g.seqFans[i]
			if fan.driver != nil {
				fan.driver.stepChunk(e, sessEpoch, renderStep, ctx.Start, subEnd, fan.targets)
			}
		}
	}
	for i := 0; i < len(g.buses); i++ {
		clear(g.busBufL[i][:n])
		clear(g.busBufR[i][:n])
	}

	sL := g.scratchL[:n]
	sR := g.scratchR[:n]

	// 1. Direct stereo channels -> Bus:
	for i := 0; i < len(g.channels); i++ {
		ch := g.channels[i]
		if ch.Source == nil {
			continue
		}
		clear(sL)
		clear(sR)
		chSlot := -1
		if i < len(g.channelSlots) {
			chSlot = g.channelSlots[i]
		}
		g.evalSource(chSlot, ch.Source, ctx, sL, sR, true)
		ch.Gain.ProcessStereo(sL, sR)
		ch.Pan.ProcessStereo(sL, sR)
		ch.Meter.ObserveStereo(sL, sR)

		bL := g.busBufL[ch.BusIndex][:n]
		bR := g.busBufR[ch.BusIndex][:n]
		for k := 0; k < n; k++ {
			bL[k] += sL[k]
			bR[k] += sR[k]
		}
	}

	// 2. Spatial emitters: Source -> downmix mono -> PreGain -> monoBuf -> (if !extSpatial: Panner -> Bus):
	for i := 0; i < len(g.emitters); i++ {
		em := g.emitters[i]
		ec := &e.streamBank[i]
		monoCap := min(g.wantMonoCap, len(ec.monoBuf))
		overCap := min(g.wantOverflowCap, len(ec.overflowBuf))
		monoCache := ec.monoBuf[:monoCap]
		overCache := ec.overflowBuf[:overCap]
		preGainBeforeChunk := em.PreGain
		var mono []float32
		inPlaceMonoBuf := false
		if chunkOffset == 0 && n <= monoCap {
			mono = monoCache[:n]
			inPlaceMonoBuf = true
		} else if ec.hasCached && ec.cachedLen+n <= monoCap && ec.cachedStart+uint64(ec.cachedLen) == ctx.Start {
			mono = monoCache[ec.cachedLen : ec.cachedLen+n]
			inPlaceMonoBuf = true
		} else {
			mono = g.scratchM[:n]
		}
		if em.Source == nil {
			clear(mono)
		} else {
			clear(sL)
			clear(sR)
			emSlot := -1
			if i < len(g.emitterSlots) {
				emSlot = g.emitterSlots[i]
			}
			g.evalSource(emSlot, em.Source, ctx, sL, sR, true)
			for k := 0; k < n; k++ {
				mono[k] = 0.5 * (sL[k] + sR[k])
			}
			em.PreGain.ProcessMono(mono)
		}
		em.Meter.ObserveMonoScaled(mono, em.Params.Sanitized().Gain)
		if chunkOffset == 0 {
			ec.streamID = em.StreamID
			ec.target = em.Target
			ec.source = em.Source
			ec.sourceComparable = i < len(g.emitterSrcComparable) && g.emitterSrcComparable[i]
			ec.sessEpoch = sessEpoch
		}
		if inPlaceMonoBuf {
			if chunkOffset == 0 {
				ec.cachedStart = ctx.Start
				ec.cachedLen = n
				ec.hasCached = true
			} else {
				ec.cachedLen += n
			}
		} else {
			cachedHere := 0
			if chunkOffset == 0 && monoCap > 0 {
				cachedHere = min(n, monoCap)
				copy(monoCache[:cachedHere], mono[:cachedHere])
				ec.cachedStart = ctx.Start
				ec.cachedLen = cachedHere
				ec.hasCached = true
			} else if ec.hasCached && ec.cachedLen < monoCap && ec.cachedStart+uint64(ec.cachedLen) == ctx.Start {
				cachedHere = min(n, monoCap-ec.cachedLen)
				copy(monoCache[ec.cachedLen:ec.cachedLen+cachedHere], mono[:cachedHere])
				ec.cachedLen += cachedHere
			}
			overHere := 0
			if rem := n - cachedHere; rem > 0 && overCap > 0 {
				remStart := ctx.Start + uint64(cachedHere)
				if !ec.hasOverflowCached {
					overHere = min(rem, overCap)
					copy(overCache[:overHere], mono[cachedHere:cachedHere+overHere])
					ec.overflowCachedStart = remStart
					ec.overflowCachedLen = overHere
					ec.hasOverflowCached = true
				} else if ec.overflowCachedLen < overCap && ec.overflowCachedStart+uint64(ec.overflowCachedLen) == remStart {
					overHere = min(rem, overCap-ec.overflowCachedLen)
					copy(overCache[ec.overflowCachedLen:ec.overflowCachedLen+overHere], mono[cachedHere:cachedHere+overHere])
					ec.overflowCachedLen += overHere
				}
			}
			if consumed := cachedHere + overHere; consumed < n {
				if !ec.hasOverflow {
					ec.hasOverflow = true
					ec.overflowStart = ctx.Start + uint64(consumed)
					ec.overflowPreGain = preGainBeforeChunk
					if consumed > 0 {
						ec.overflowPreGain.AdvanceFrames(consumed)
					}
				}
				ec.overflowEnd = ctx.Start + uint64(n)
			}
		}

		if !extSpatial {
			em.Panner.ProcessMix(mono, g.busBufL[em.BusIndex][:n], g.busBufR[em.BusIndex][:n], e.listener, em.Params)
		}
	}

	// 2b. Pre-emitter side-tap stages (evaluated for metering/stage side-effects without bus summing):
	for i := 0; i < len(g.sideTaps); i++ {
		tap := g.sideTaps[i]
		if tap == nil {
			continue
		}
		clear(sL)
		clear(sR)
		slotIdx := -1
		if i < len(g.sideTapSlots) {
			slotIdx = g.sideTapSlots[i]
		}
		g.evalSource(slotIdx, tap, ctx, sL, sR, true)
	}

	// 3. Evaluate Buses in topological order -> downstream Buses / Master:
	clear(outL)
	clear(outR)
	for i := 0; i < len(g.buses); i++ {
		bus := g.buses[i]
		bL := g.busBufL[i][:n]
		bR := g.busBufR[i][:n]
		bus.Gain.ProcessStereo(bL, bR)
		for j := 0; j < len(g.busStages[i]); j++ {
			g.busStages[i][j].ProcessStereo(bL, bR)
		}
		bus.Meter.ObserveStereo(bL, bR)
		for _, d := range g.busDestBuses[i] {
			dL := g.busBufL[d][:n]
			dR := g.busBufR[d][:n]
			for k := 0; k < n; k++ {
				dL[k] += bL[k]
				dR[k] += bR[k]
			}
		}
		if g.busToMaster[i] {
			for k := 0; k < n; k++ {
				outL[k] += bL[k]
				outR[k] += bR[k]
			}
		}
	}

	// 4. Master Gain -> SoftLimiter -> Master Meter:
	g.masterGain.ProcessStereo(outL, outR)
	SoftLimitInPlace(outL, outR)
	if g.masterMeter != nil {
		g.masterMeter.ObserveStereo(outL, outR)
	}
	if e.masterMeter != nil && e.masterMeter != g.masterMeter {
		e.masterMeter.ObserveStereo(outL, outR)
	}
}

// RenderStream fills mono with the pre-spatialization mono signal of emitter
// stream id for [start, start+len(mono)). Allocates zero heap memory.
//
// Ordering & SwapGraph contracts:
//   - Standard host order: call Engine.Render(start, left, right) before
//     RenderStream(id, start, mono) for each block so queued Engine events,
//     SequencerDriver fanouts, smoothed PreGain/masterGain ramps, and Engine's
//     per-stream mono cache are evaluated once per block for all SourceNode types.
//   - Mid-block SwapGraph: if SwapGraph(next) runs between Render(start, ...)
//     and RenderStream(id, start, ...), surviving emitters with matching
//     (StreamID, SourceNode) are served from Engine's rendered stream cache
//     without re-evaluating SourceNode.RenderStereo; emitters removed or
//     unrouted in next immediately output silence.
//   - Standalone / RenderStream-first fallback: calling RenderStream without or
//     ahead of Render evaluates the emitter's SourceNode directly using current
//     non-advancing gain snapshots. Because Engine event dispatch and
//     SequencerDriver fan-outs run during Engine.Render, calling RenderStream
//     ahead of Render is not supported for SequencerDriver fan-out targets;
//     non-fanout InstrumentSource and PCMSourceNode emitters share that
//     fallback block with an immediately following Engine.Render in the same session.
func (e *Engine) RenderStream(id ntaudio.StreamID, start uint64, mono []float32) {
	n := len(mono)
	if n == 0 {
		return
	}
	ep := e.renderEpoch.Load() & 1
	e.renderActive[ep].Add(1)
	defer e.renderActive[ep].Add(-1)

	g := e.graphPtr.Load()
	if g == nil || id == ntaudio.MasterStream {
		clear(mono)
		return
	}
	sessEpoch := e.sessionEpoch.Load()
	extSpatial := e.externalSpatial.Load() && !g.hasPostEmitterStages
	for i := 0; i < len(g.emitters); i++ {
		em := g.emitters[i]
		if em.StreamID != id {
			continue
		}
		routedToMaster := g.emitterRouted[i]
		if em.Source == nil || (extSpatial && !routedToMaster) {
			clear(mono)
			return
		}
		emComparable := i < len(g.emitterSrcComparable) && g.emitterSrcComparable[i]
		var ec *emitterCacheSlot
		matchesSlot := func(cand *emitterCacheSlot) bool {
			if cand.streamID != id || cand.sessEpoch != sessEpoch {
				return false
			}
			if emComparable && cand.sourceComparable {
				return cand.source == em.Source
			}
			return !emComparable && !cand.sourceComparable && cand.target == em.Target
		}
		if i < e.streamBankCount && i < len(e.streamBank) && matchesSlot(&e.streamBank[i]) {
			ec = &e.streamBank[i]
		} else {
			limit := min(e.streamBankCount, len(e.streamBank))
			for j := 0; j < limit; j++ {
				if matchesSlot(&e.streamBank[j]) {
					ec = &e.streamBank[j]
					break
				}
			}
		}
		off := 0
		if ec != nil {
			if ec.hasCached && start >= ec.cachedStart {
				rel := start - ec.cachedStart
				if rel < uint64(ec.cachedLen) {
					cacheOff := int(rel)
					hit := min(n, ec.cachedLen-cacheOff)
					copy(mono[:hit], ec.monoBuf[cacheOff:cacheOff+hit])
					off = hit
				}
			}
			if off < n && ec.hasOverflowCached && start+uint64(off) >= ec.overflowCachedStart {
				rel := (start + uint64(off)) - ec.overflowCachedStart
				if rel < uint64(ec.overflowCachedLen) {
					overOff := int(rel)
					hit := min(n-off, ec.overflowCachedLen-overOff)
					copy(mono[off:off+hit], ec.overflowBuf[overOff:overOff+hit])
					off += hit
				}
			}
			if off > 0 && extSpatial {
				applyMasterChunks(mono[:off], start, e.masterChunks[:e.masterChunkCount], e.masterFinalGain)
			}
			if off == n {
				return
			}
		}
		// Standalone fallback if RenderStream was called directly or beyond monoBuf + overflowBuf:
		emSlot := -1
		if i < len(g.emitterSlots) {
			emSlot = g.emitterSlots[i]
		}
		preG := em.PreGain
		inOverflow := ec != nil && ec.hasOverflow && start+uint64(off) >= ec.overflowStart && start+uint64(off) < ec.overflowEnd
		if inOverflow {
			preG = ec.overflowPreGain
			if skip := (start + uint64(off)) - ec.overflowStart; skip > 0 {
				preG.AdvanceFrames(int(skip))
			}
		}
		curStep := e.renderStep.Load()
		for off < n {
			chunk := min(n-off, g.maxBlock)
			if ec != nil && ec.hasCached && start+uint64(off) >= ec.cachedStart {
				remInBlock := g.maxBlock - int(((start+uint64(off))-ec.cachedStart)%uint64(g.maxBlock))
				chunk = min(chunk, remInBlock)
			}
			sL := g.scratchL[:chunk]
			sR := g.scratchR[:chunk]
			clear(sL)
			clear(sR)
			g.evalSource(emSlot, em.Source, BlockCtx{
				Start:          start + uint64(off),
				Frames:         chunk,
				eng:            e,
				sessEpoch:      sessEpoch,
				renderStep:     curStep,
				streamFallback: true,
			}, sL, sR, false)
			dst := mono[off : off+chunk]
			for k := 0; k < chunk; k++ {
				dst[k] = 0.5 * (sL[k] + sR[k])
			}
			// Never mutate em.PreGain or g.masterGain on fallback: replay local copies so
			// PreGain is applied once per sample and subsequent Engine.Render ramps stay intact.
			if inOverflow {
				preG.ProcessMono(dst)
				if extSpatial {
					applyMasterChunks(dst, start+uint64(off), e.masterChunks[:e.masterChunkCount], e.masterFinalGain)
				}
			} else {
				preG.ApplyMonoNonAdvancing(dst)
				if extSpatial {
					g.masterGain.ApplyMonoNonAdvancing(dst)
				}
			}
			off += chunk
		}
		return
	}
	clear(mono)
}

func applyMasterChunks(dst []float32, dstStart uint64, chunks []masterChunkRamp, finalGain GainRamp) {
	n := len(dst)
	if n == 0 {
		return
	}
	if len(chunks) == 0 {
		finalGain.ApplyMonoNonAdvancing(dst)
		return
	}
	dstEnd := dstStart + uint64(n)
	lo, hi := 0, len(chunks)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		ch := chunks[mid]
		if ch.start+uint64(ch.frames) <= dstStart {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	for cIdx := lo; cIdx < len(chunks); cIdx++ {
		ch := chunks[cIdx]
		if ch.start >= dstEnd {
			break
		}
		if ch.frames <= 0 {
			continue
		}
		chEnd := ch.start + uint64(ch.frames)
		if chEnd <= dstStart {
			continue
		}
		ovStart := max(dstStart, ch.start)
		ovEnd := min(dstEnd, chEnd)
		dstOff := int(ovStart - dstStart)
		dstLen := int(ovEnd - ovStart)
		subOff := int(ovStart - ch.start)
		applyGainRampSubRange(dst[dstOff:dstOff+dstLen], subOff, ch.frames, ch.gain)
	}
	lastEnd := chunks[len(chunks)-1].start + uint64(chunks[len(chunks)-1].frames)
	if dstEnd > lastEnd {
		tailStart := max(dstStart, lastEnd)
		dstOff := int(tailStart - dstStart)
		finalGain.ApplyMonoNonAdvancing(dst[dstOff:])
	}
}

func applyGainRampSubRange(dst []float32, subOff, chunkFrames int, g GainRamp) {
	if len(dst) == 0 {
		return
	}
	tgt := g.target
	if g.muted {
		tgt = 0
	}
	cur := g.cur
	if !g.initialized {
		cur = tgt
	}
	if cur == tgt || chunkFrames <= 0 {
		if tgt == 1.0 {
			return
		}
		if tgt == 0 {
			clear(dst)
			return
		}
		for i := range dst {
			dst[i] *= tgt
		}
		return
	}
	step := (tgt - cur) / float32(chunkFrames)
	for i := range dst {
		dst[i] *= cur + step*float32(subOff+i+1)
	}
}
