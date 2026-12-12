// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package demo

import (
	"flag"
	"fmt"
	"math"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/engine"
	"nimbleterminal.dev/ntaudio/engine/spatial"
	"nimbleterminal.dev/ntaudio/examples/demos/internal/audiokit"
	"nimbleterminal.dev/ntaudio/inst/sf2"
	"nimbleterminal.dev/ntaudio/internal/ring"
	"nimbleterminal.dev/ntaudio/midi"
	"nimbleterminal.dev/ntaudio/seq"
	"nimbleterminal.dev/ntaudio/source/pcm"
)

const (
	mixerGrandTarget  ntaudio.TargetID = 10
	mixerTineTarget   ntaudio.TargetID = 11
	mixerPadTarget    ntaudio.TargetID = 12
	mixerPCMTarget    ntaudio.TargetID = 20
	mixerSynthBusID   ntaudio.TargetID = 30
	mixerPCMBusID     ntaudio.TargetID = 31
	mixerMasterTarget ntaudio.TargetID = 99
)

type mixerTickMsg time.Time

type mixerDemo struct {
	host        *audiokit.Host
	eng         *engine.Engine
	metered     *audiokit.MeteredRenderer
	ctrlRing    *ring.SPSC[ntaudio.Event]
	driver      *engine.SequencerDriver
	sq          *seq.Sequencer
	syGrand     *engine.InstrumentSource
	syTine      *engine.InstrumentSource
	syPad       *engine.InstrumentSource
	pcmSrc      *pcm.Source
	pcmNode     *engine.PCMSourceNode
	synthMeter  *engine.AtomicMeter
	pcmMeter    *engine.AtomicMeter
	masterMeter *engine.AtomicMeter

	feederMu     sync.Mutex
	nowFn        func() time.Time
	pcmGen       uint64
	pcmPTS       time.Duration
	pcmPhase     uint64
	feederPrimed bool
	feederAnchor time.Time
	feederSent   uint64
	stopFeeder   chan struct{}
	feederWG     sync.WaitGroup

	topoIdx    int
	swaps      int
	flushes    int
	playing    bool
	rate       float64
	masterGain float32
	chordStep  int
	width      int
	height     int
	graphView  *mixerGraphView
	statusLine string
	closedOnce atomic.Bool
}

var mixerTopologyNames = []string{
	"Studio Grand + 44.1k PCM Submix",
	"Wide Dual-Synth Split + PCM Submix",
	"Spatial Emitter + Choir Pad + PCM Submix",
}

func buildMixerGraph(
	idx int,
	fromGain, targetGain float32,
	driver *engine.SequencerDriver,
	syGrand, syTine, syPad *engine.InstrumentSource,
	pcmNode *engine.PCMSourceNode,
	synthMeter, pcmMeter, masterMeter *engine.AtomicMeter,
) *engine.Graph {
	gb := engine.NewGraphBuilder(engine.DefaultMaxBlockFrames)
	gb.SetMasterRamp(mixerMasterTarget, fromGain, targetGain, masterMeter)
	synthBus := gb.AddBus(mixerSynthBusID, "synths", 0.75, synthMeter)
	pcmBus := gb.AddBus(mixerPCMBusID, "pcm-bed", 0.38, pcmMeter)
	gb.AddChannel(201, pcmNode, pcmBus, 1.0, 0.0, nil)

	switch idx {
	case 1:
		gb.AddSequencerFanout(driver, []*engine.InstrumentSource{syGrand, syTine})
		gb.AddChannel(101, syGrand, synthBus, 0.56, -0.55, nil)
		gb.AddChannel(102, syTine, synthBus, 0.48, +0.55, nil)
	case 2:
		gb.AddSequencerFanout(driver, []*engine.InstrumentSource{syGrand, syPad})
		em := spatial.DefaultEmitterParams()
		em.Pos = [3]float32{1.8, 2.4, 0.2}
		em.Gain = 0.72
		gb.AddEmitter(103, 1, syGrand, synthBus, em, nil)
		gb.AddChannel(104, syPad, synthBus, 0.36, -0.35, nil)
	default:
		gb.AddSequencerFanout(driver, []*engine.InstrumentSource{syGrand})
		gb.AddChannel(100, syGrand, synthBus, 0.78, 0.0, nil)
	}
	return gb.Build()
}

func newSynthWithProgram(font *sf2.SoundFont, prog uint8) (*sf2.Synth, error) {
	cfg := sf2.DefaultSynthConfig()
	cfg.MaxPolyphony = sf2.CompactMaxPolyphony
	sy, err := sf2.NewSynth(font, cfg)
	if err != nil {
		return nil, err
	}
	sy.Handle(ntaudio.ProgramEvent(0, 0, 0, prog))
	return sy, nil
}

func newMixerDemo(sf2Path string, nullBackend bool) (*mixerDemo, error) {
	_, sfBytes, _, err := audiokit.LoadPreferredSoundFont(sf2Path)
	if err != nil {
		return nil, err
	}
	font, err := sf2.ParseSoundFont(sfBytes, sf2.WithLimits(sf2.DefaultLimits()))
	if err != nil {
		return nil, err
	}
	song, err := midi.Parse(audiokit.BuildStudioSongSMF())
	if err != nil {
		return nil, err
	}

	grandRaw, err := newSynthWithProgram(font, 0)
	if err != nil {
		return nil, err
	}
	tineRaw, err := newSynthWithProgram(font, 4)
	if err != nil {
		return nil, err
	}
	padRaw, err := newSynthWithProgram(font, 88)
	if err != nil {
		return nil, err
	}

	syGrand := engine.NewInstrumentSource(mixerGrandTarget, grandRaw, nil)
	syGrand.SetDefaultProgram(0, true)
	syTine := engine.NewInstrumentSource(mixerTineTarget, tineRaw, nil)
	syTine.SetDefaultProgram(4, true)
	syPad := engine.NewInstrumentSource(mixerPadTarget, padRaw, nil)
	syPad.SetDefaultProgram(88, true)

	sq := seq.New(song, seq.Config{SampleRate: ntaudio.SampleRate})
	if song.Duration() >= ntaudio.MinLoopDuration {
		sq.SetLoop(0, song.Duration(), true)
	}
	sq.Play()
	driver := engine.NewSequencerDriver(sq)

	pcmSrc, err := pcm.New(pcm.Config{
		SampleRate:     44100,
		Channels:       2,
		EngineRate:     ntaudio.SampleRate,
		JitterBuffer:   100 * time.Millisecond,
		BufferCapacity: 800 * time.Millisecond,
	})
	if err != nil {
		return nil, err
	}
	pcmNode := engine.NewPCMSourceNode(mixerPCMTarget, pcmSrc)

	ctrlRing := ring.New[ntaudio.Event](2048)
	eng := engine.New(engine.Config{SampleRate: ntaudio.SampleRate})
	eng.AttachProducer(ctrlRing)

	synthMeter := &engine.AtomicMeter{}
	pcmMeter := &engine.AtomicMeter{}
	masterMeter := &engine.AtomicMeter{}
	eng.SwapGraph(buildMixerGraph(0, 0.80, 0.80, driver, syGrand, syTine, syPad, pcmNode, synthMeter, pcmMeter, masterMeter))

	host := audiokit.NewHost(nullBackend)
	gv := newMixerGraphView(88, 14)
	m := &mixerDemo{
		host:        host,
		eng:         eng,
		metered:     audiokit.NewMeteredRenderer(eng),
		ctrlRing:    ctrlRing,
		driver:      driver,
		sq:          sq,
		syGrand:     syGrand,
		syTine:      syTine,
		syPad:       syPad,
		pcmSrc:      pcmSrc,
		pcmNode:     pcmNode,
		synthMeter:  synthMeter,
		pcmMeter:    pcmMeter,
		masterMeter: masterMeter,
		pcmGen:      1,
		stopFeeder:  make(chan struct{}),
		playing:     true,
		rate:        1.0,
		masterGain:  0.80,
		width:       92,
		height:      28,
		graphView:   gv,
		statusLine:  "Engine.SwapGraph + ntnodegraph raster view active — [p] swap topology, [g] raster/grid!",
	}
	m.pumpPCMFeeder()
	m.startFeederLoop()

	if err := host.Start(m.metered); err != nil {
		_ = m.Close()
		return nil, err
	}
	return m, nil
}

func (m *mixerDemo) startFeederLoop() {
	m.feederWG.Add(1)
	go func() {
		defer m.feederWG.Done()
		tk := time.NewTicker(20 * time.Millisecond)
		defer tk.Stop()
		for {
			select {
			case <-m.stopFeeder:
				return
			case <-tk.C:
				m.pumpPCMFeeder()
			}
		}
	}()
}

func (m *mixerDemo) now() time.Time {
	if m.nowFn != nil {
		return m.nowFn()
	}
	return time.Now()
}

// pumpPCMFeeder synthesizes a time-paced 44.1 kHz stereo G2/D3/G3 pedal-fifth
// ambient bed with continuous PTS metadata centered on the 100 ms PCM jitter
// target so PI drift locks smoothly near 0 ppm without clashing across bars.
func (m *mixerDemo) pumpPCMFeeder() {
	m.pumpPCMFeederAt(m.now())
}

func (m *mixerDemo) pumpPCMFeederAt(now time.Time) {
	const srcRate = 44100
	const chunkFrames = 882                                              // 20 ms @ 44.1 kHz
	const jitterHoldFrames = 4410                                        // 100 ms @ 44.1 kHz (matches JitterBuffer)
	const minHoldFrames = jitterHoldFrames - chunkFrames - chunkFrames/2 // 70 ms low-water floor
	const targetTroughFrames = jitterHoldFrames - chunkFrames/2          // 90 ms trough before 20 ms chunk write
	const targetPeakFrames = jitterHoldFrames + chunkFrames/2            // 110 ms peak after 20 ms chunk write (100 ms mean)
	const maxHoldFrames = jitterHoldFrames + chunkFrames + chunkFrames/2 // 130 ms high-water ceiling

	m.feederMu.Lock()
	defer m.feederMu.Unlock()
	if m.pcmSrc.Closed() {
		return
	}
	if m.pcmSrc.Paused() {
		m.feederPrimed = false
		m.feederAnchor = now
		m.feederSent = 0
		return
	}

	writeChunks := func(count int) int {
		if count <= 0 {
			return 0
		}
		buf := make([]float32, chunkFrames*2)
		written := 0
		for c := 0; c < count; c++ {
			for i := 0; i < chunkFrames; i++ {
				t := float64(m.pcmPhase+uint64(i)) / float64(srcRate)
				lfoL := 0.65 + 0.35*math.Sin(2*math.Pi*0.18*t)
				lfoR := 0.65 + 0.35*math.Sin(2*math.Pi*0.18*t+1.1)
				g2 := math.Sin(2 * math.Pi * 97.9989 * t)
				d3 := math.Sin(2 * math.Pi * 146.8324 * t)
				g3 := math.Sin(2 * math.Pi * 195.9977 * t)
				left := float32(0.11 * lfoL * (0.58*g2 + 0.16*d3 + 0.26*g3))
				right := float32(0.11 * lfoR * (0.58*g2 + 0.20*d3 + 0.22*g3))
				buf[i*2] = left
				buf[i*2+1] = right
			}
			accepted, err := m.pcmSrc.WriteFloat32(buf, pcm.ChunkMeta{
				Generation: m.pcmGen,
				PTS:        m.pcmPTS,
			})
			if err != nil || !accepted {
				return written
			}
			m.pcmPhase += chunkFrames
			m.pcmPTS += 20 * time.Millisecond
			written++
		}
		return written
	}

	// anchorToFill aligns feederAnchor with sub-chunk precision so the 20 ms
	// write sawtooth stays centered on [90 ms, 110 ms] (100 ms mean -> ~0 ppm drift)
	// across startup, arbitrary pause/resume instants, and debugger/device stalls.
	anchorToFill := func() {
		cur := m.pcmSrc.BufferedFrames()
		if cur < targetTroughFrames {
			need := int((jitterHoldFrames - cur + chunkFrames - 1) / chunkFrames)
			writeChunks(need)
			cur = m.pcmSrc.BufferedFrames()
		}
		m.feederSent = 0
		if cur < targetPeakFrames {
			deficit := targetPeakFrames - cur
			m.feederAnchor = now.Add(-time.Duration(deficit) * time.Second / srcRate)
		} else {
			excess := cur - targetPeakFrames
			m.feederAnchor = now.Add(time.Duration(excess) * time.Second / srcRate)
		}
	}

	if !m.feederPrimed {
		anchorToFill()
		m.feederPrimed = true
		return
	}

	if m.host != nil && !m.host.IsRunning() {
		m.feederPrimed = false
		m.feederSent = 0
		return
	}

	elapsed := now.Sub(m.feederAnchor)
	var dueChunks int
	if elapsed > 0 {
		wantSent := uint64(elapsed.Seconds() * float64(srcRate))
		if wantSent >= m.feederSent+chunkFrames {
			dueChunks = int((wantSent - m.feederSent) / chunkFrames)
		}
	}
	cur := m.pcmSrc.BufferedFrames()
	projected := cur + uint64(dueChunks)*chunkFrames
	// Re-anchor near jitterHoldFrames on both low-water drain (e.g. initial output
	// pump render-ahead burst or underrun recovery) and high-water stall (e.g. pause,
	// debugger/process suspend, or background tab throttling):
	if projected < minHoldFrames || cur >= maxHoldFrames || projected > maxHoldFrames {
		anchorToFill()
		return
	}
	if dueChunks == 0 {
		return
	}
	chunks := min(dueChunks, 8)
	written := writeChunks(chunks)
	m.feederSent += uint64(written * chunkFrames)
}

func MixerMain() {
	sf2Flag := flag.String("sf2", "", "Optional path to .sf2 SoundFont")
	nullFlag := flag.Bool("null", false, "Use headless null timer audio backend")
	flag.Parse()

	m, err := newMixerDemo(*sf2Flag, *nullFlag)
	if err != nil {
		fmt.Fprintf(os.Stderr, "mixer: %v\n", err)
		os.Exit(1)
	}
	if err := audiokit.Run("ntaudio-mixer", m); err != nil {
		fmt.Fprintf(os.Stderr, "mixer: %v\n", err)
		os.Exit(1)
	}
}

func (m *mixerDemo) Close() error {
	if !m.closedOnce.CompareAndSwap(false, true) {
		return nil
	}
	close(m.stopFeeder)
	m.feederWG.Wait()
	_ = m.host.Close()
	if m.pcmSrc != nil {
		_ = m.pcmSrc.Close()
	}
	return nil
}

func (m *mixerDemo) ActionContext() (string, []key.Binding) {
	return "mixer", []key.Binding{
		audiokit.Bind("p", "p", "swap graph"),
		audiokit.Bind("g", "g", "raster/grid"),
		audiokit.Bind(" ", "space", "play/pause"),
		audiokit.Bind("m", "m", "chord stab"),
		audiokit.Bind("f", "f", "flush PCM"),
		audiokit.Bind("[", "[", "slower"),
		audiokit.Bind("]", "]", "faster"),
		audiokit.Bind("-", "-", "gain -"),
		audiokit.Bind("=", "=", "gain +"),
	}
}

func (m *mixerDemo) liveFrame() uint64 {
	snap := m.host.Clock().Snapshot()
	return snap.NowFrames + snap.RenderAheadFrames
}

func (m *mixerDemo) injectChord() []uint8 {
	voicings := [][]uint8{
		{60, 64, 67, 71, 74}, // Cmaj9
		{57, 60, 64, 67, 71}, // Am9
		{53, 57, 60, 64, 69}, // Fmaj6/9
		{55, 59, 62, 65, 69}, // G13
	}
	v := voicings[m.chordStep%len(voicings)]
	m.chordStep++
	fOn := m.liveFrame()
	fOff := fOn + ntaudio.DurationToFrames(380*time.Millisecond, ntaudio.SampleRate)
	for _, k := range v {
		_ = m.ctrlRing.TryPush(ntaudio.NoteOnEvent(fOn, mixerGrandTarget, 0, k, 84))
		_ = m.ctrlRing.TryPush(ntaudio.NoteOffEvent(fOff, mixerGrandTarget, 0, k, 0))
	}
	return v
}

func mixerTick() tea.Cmd {
	return tea.Tick(time.Second/30, func(t time.Time) tea.Msg {
		return mixerTickMsg(t)
	})
}

func (m *mixerDemo) refreshGraphView() tea.Cmd {
	if m.graphView == nil {
		return nil
	}
	cols, rows := m.graphView.dimensionsForWindow(m.width, m.height)
	return m.graphView.refresh(m.topoIdx, m.rate, m.masterGain, m.playing, cols, rows)
}

func (m *mixerDemo) Init() tea.Cmd {
	var graphCmd tea.Cmd
	if m.graphView != nil {
		cols, rows := m.graphView.dimensionsForWindow(m.width, m.height)
		m.graphView.cols = cols
		m.graphView.rows = rows
		graphCmd = m.graphView.init(m.topoIdx, m.rate, m.masterGain, m.playing)
	}
	return tea.Batch(mixerTick(), graphCmd)
}

func (m *mixerDemo) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmds []tea.Cmd
	if m.graphView != nil {
		if cmd := m.graphView.update(msg, m.topoIdx, m.rate, m.masterGain, m.playing); cmd != nil {
			cmds = append(cmds, cmd)
		}
	}

	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		cmds = append(cmds, m.refreshGraphView())
	case mixerTickMsg:
		cmds = append(cmds, mixerTick())
	case tea.KeyPressMsg:
		switch msg.String() {
		case "q", "ctrl+c":
			if m.graphView != nil {
				return m, tea.Sequence(m.graphView.closeCmd(), tea.Quit)
			}
			return m, tea.Quit
		case "g":
			if m.graphView != nil {
				m.graphView.gridMode = !m.graphView.gridMode
				cmds = append(cmds, m.refreshGraphView())
				m.statusLine = fmt.Sprintf("Graph view → %s", m.graphView.modeBadge())
			}
		case "p":
			m.topoIdx = (m.topoIdx + 1) % len(mixerTopologyNames)
			next := buildMixerGraph(
				m.topoIdx,
				m.masterGain, m.masterGain,
				m.driver, m.syGrand, m.syTine, m.syPad, m.pcmNode,
				m.synthMeter, m.pcmMeter, m.masterMeter,
			)
			m.eng.SwapGraph(next)
			m.swaps++
			cmds = append(cmds, m.refreshGraphView())
			m.statusLine = fmt.Sprintf("SwapGraph #%d → %s (live sources & voices preserved!)", m.swaps, mixerTopologyNames[m.topoIdx])
		case " ", "space":
			m.playing = !m.playing
			if m.playing {
				m.sq.Play()
				m.feederMu.Lock()
				m.feederPrimed = false
				m.feederSent = 0
				m.pcmSrc.SetPaused(false)
				m.feederMu.Unlock()
				m.pumpPCMFeeder()
				m.statusLine = "Sequencer + PCM stream → playing"
			} else {
				m.sq.Stop()
				m.feederMu.Lock()
				m.pcmSrc.SetPaused(true)
				m.feederPrimed = false
				m.feederSent = 0
				m.feederMu.Unlock()
				m.statusLine = "Sequencer + PCM stream → paused"
			}
			cmds = append(cmds, m.refreshGraphView())
		case "m":
			v := m.injectChord()
			m.statusLine = fmt.Sprintf("Queued sample-accurate chord %v → Grand Piano", v)
		case "f":
			m.feederMu.Lock()
			m.pcmGen++
			m.pcmPTS += 10 * time.Second
			m.feederPrimed = false
			newGen := m.pcmGen
			newPTS := m.pcmPTS
			m.pcmSrc.Flush(newGen)
			m.feederMu.Unlock()
			m.pumpPCMFeeder()
			m.flushes++
			m.statusLine = fmt.Sprintf("PCM Flush(gen=%d) → seeked media PTS to %.1fs!", newGen, newPTS.Seconds())
		case "[":
			m.rate = ntaudio.ClampRate(m.rate - 0.25)
			m.sq.SetRate(m.rate)
			cmds = append(cmds, m.refreshGraphView())
			m.statusLine = fmt.Sprintf("Sequencer rate → %.2fx", m.rate)
		case "]":
			m.rate = ntaudio.ClampRate(m.rate + 0.25)
			m.sq.SetRate(m.rate)
			cmds = append(cmds, m.refreshGraphView())
			m.statusLine = fmt.Sprintf("Sequencer rate → %.2fx", m.rate)
		case "-", "_":
			m.masterGain = max(0.10, m.masterGain-0.15)
			_ = m.ctrlRing.TryPush(ntaudio.ParamEvent(m.liveFrame(), mixerMasterTarget, ntaudio.ParamGain, m.masterGain))
			cmds = append(cmds, m.refreshGraphView())
			m.statusLine = fmt.Sprintf("Master GainRamp → %.2f", m.masterGain)
		case "=", "+":
			m.masterGain = min(1.50, m.masterGain+0.15)
			_ = m.ctrlRing.TryPush(ntaudio.ParamEvent(m.liveFrame(), mixerMasterTarget, ntaudio.ParamGain, m.masterGain))
			cmds = append(cmds, m.refreshGraphView())
			m.statusLine = fmt.Sprintf("Master GainRamp → %.2f", m.masterGain)
		}
	}
	return m, tea.Batch(cmds...)
}

func (m *mixerDemo) renderTopologyDiagram() string {
	switch m.topoIdx {
	case 1:
		return strings.Join([]string{
			"  [seqDriver] ──┬──► [syGrand (prog 0) pan -0.65] ──┐",
			"                └──► [syTine  (prog 4) pan +0.65] ──┴──► [synths bus] ──┬──► [master] ──► [out]",
			"  [44.1k PCM feeder] ──► [Hermite 48k + PI drift] ─────► [pcm-bed bus] ─┘",
		}, "\n")
	case 2:
		return strings.Join([]string{
			"  [seqDriver] ──┬──► [syGrand] ──► [emitter (+1.8,+2.4)] ─┐",
			"                └──► [syPad (prog 88 Choir) pan -0.35] ───┴► [synths bus] ──┬► [master] ──► [out]",
			"  [44.1k PCM feeder] ──► [Hermite 48k + PI drift] ─────────► [pcm-bed bus] ─┘",
		}, "\n")
	default:
		return strings.Join([]string{
			"  [seqDriver] ─────────► [syGrand (prog 0) center] ────────► [synths bus] ──┬► [master] ──► [out]",
			"                                                                            │",
			"  [44.1k PCM feeder] ──► [Hermite 48k + PI drift] ─────────► [pcm-bed bus] ─┘",
		}, "\n")
	}
}

func (m *mixerDemo) View() tea.View {
	pL, pR, rL, rR := m.metered.Levels()
	synSnap := m.synthMeter.Snapshot()
	pcmSnap := m.pcmMeter.Snapshot()
	cs := m.host.Clock().Snapshot()
	tr := m.sq.Transport().Snapshot()
	seqPos := tr.PositionAtFrame(cs.AudibleFrame).Seconds()

	mediaPTS, mediaGen, mediaOK := m.pcmSrc.AudibleMediaTimeGen(m.host.Clock())
	mediaLabel := "priming…"
	if mediaOK {
		mediaLabel = fmt.Sprintf("%.2fs (gen %d)", mediaPTS.Seconds(), mediaGen)
	}
	bufMs := float64(m.pcmSrc.BufferedFrames()) * 1000.0 / float64(m.pcmSrc.SampleRate())

	playBadge := audiokit.WarnStyle.Render("PAUSED ")
	if m.playing {
		playBadge = audiokit.AccentStyle.Render("PLAYING")
	}
	viewBadge := "RASTER"
	if m.graphView != nil {
		viewBadge = m.graphView.modeBadge()
	}

	var b strings.Builder
	b.WriteString(audiokit.TitleStyle.Render("03 / LIVE GRAPH & PCM MIXER") + "  " +
		audiokit.MutedStyle.Render(m.host.BackendLabel()+" · "+m.host.StateLabel()) + "\n")

	fmt.Fprintf(&b, "  Topology [%d/3]: %s   Swaps: %s   View: %s   %s\n",
		m.topoIdx+1,
		audiokit.CyanStyle.Render(mixerTopologyNames[m.topoIdx]),
		audiokit.AccentStyle.Render(fmt.Sprintf("%d", m.swaps)),
		audiokit.MutedStyle.Render(viewBadge),
		playBadge,
	)

	if m.graphView != nil {
		b.WriteString(m.graphView.render() + "\n")
	} else {
		b.WriteString(audiokit.PanelStyle.Render(m.renderTopologyDiagram()) + "\n")
	}

	fmt.Fprintf(&b, "  Seq:  audible=%s   rate=%s   master.gain=%s\n",
		audiokit.TitleStyle.Render(fmt.Sprintf("%.2fs", seqPos)),
		audiokit.AccentStyle.Render(fmt.Sprintf("%.2fx", m.rate)),
		audiokit.AccentStyle.Render(fmt.Sprintf("%.2f", m.masterGain)),
	)
	fmt.Fprintf(&b, "  PCM:  audiblePTS=%s   fill=%s   drift=%s   underruns=%d\n",
		audiokit.CyanStyle.Render(mediaLabel),
		audiokit.TitleStyle.Render(fmt.Sprintf("%.0fms", bufMs)),
		audiokit.AccentStyle.Render(fmt.Sprintf("%+.1fppm", m.pcmSrc.DriftPPM())),
		m.pcmSrc.Underruns(),
	)

	meterW := min(max(m.width-34, 18), 44)
	b.WriteString("  " + audiokit.RenderMeterBar("Synths ", max(synSnap.PeakL, synSnap.PeakR), max(synSnap.RMSL, synSnap.RMSR), meterW) + "\n")
	b.WriteString("  " + audiokit.RenderMeterBar("PCM Bed", max(pcmSnap.PeakL, pcmSnap.PeakR), max(pcmSnap.RMSL, pcmSnap.RMSR), meterW) + "\n")
	b.WriteString("  " + audiokit.RenderMeterBar("Master ", max(pL, pR), max(rL, rR), meterW) + "\n")

	fmt.Fprintf(&b, "  %s\n", audiokit.AccentStyle.Render("▸ "+m.statusLine))
	b.WriteString(audiokit.MutedStyle.Render("  Keys: [p] SwapGraph · [g] raster/grid · [space] play/pause · [m] chord · [f] PCM flush · [/] rate · [-/=] gain · [q] quit"))

	v := tea.NewView(b.String())
	v.AltScreen = true
	if m.graphView != nil {
		v.Images = m.graphView.teaImages(2, 2)
	}
	return v
}
