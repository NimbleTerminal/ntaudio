// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package demo

import (
	"math"
	"strings"
	"testing"
	"time"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"nimbleterminal.dev/booba/actions/bubblehelp"
	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/engine"
	"nimbleterminal.dev/ntaudio/examples/demos/internal/audiokit"
	"nimbleterminal.dev/ntaudio/input"
	"nimbleterminal.dev/ntaudio/inst/sf2"
	"nimbleterminal.dev/ntaudio/internal/ring"
	"nimbleterminal.dev/ntaudio/midi"
	"nimbleterminal.dev/ntaudio/seq"
	"nimbleterminal.dev/ntaudio/source/pcm"
	nodegraph "nimbleterminal.dev/ntnodegraph"
	"nimbleterminal.dev/ntnodegraph/editor"
)

type testKeyMap struct{ b []key.Binding }

func (km testKeyMap) ShortHelp() []key.Binding  { return km.b }
func (km testKeyMap) FullHelp() [][]key.Binding { return [][]key.Binding{km.b} }

func TestStudioFixturesAndDemosAndActions(t *testing.T) {
	sfBytes := audiokit.BuildStudioSoundFont()
	font, err := sf2.ParseSoundFont(sfBytes)
	if err != nil {
		t.Fatalf("ParseSoundFont(StudioSF2): %v", err)
	}
	for _, prog := range []uint8{0, 4, 88} {
		sy, err := sf2.NewSynth(font, sf2.DefaultSynthConfig())
		if err != nil {
			t.Fatal(err)
		}
		sy.Handle(ntaudio.ProgramEvent(0, 0, 0, prog))
		sy.Handle(ntaudio.NoteOnEvent(0, 0, 0, 60, 100))
		l, r := make([]float32, 256), make([]float32, 256)
		sy.Render(l, r)
		heard := false
		for _, v := range l {
			if v > 0.001 || v < -0.001 {
				heard = true
				break
			}
		}
		if !heard {
			t.Fatalf("program %d produced silence", prog)
		}
	}

	song, err := midi.Parse(audiokit.BuildStudioSongSMF())
	if err != nil || song.Duration() <= 0 {
		t.Fatalf("Parse(StudioSongSMF): dur=%v err=%v", song.Duration(), err)
	}

	seqM, err := newSequencerDemo("", "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer seqM.Close()

	spatM, err := newSpatialDemo("", true)
	if err != nil {
		t.Fatal(err)
	}
	defer spatM.Close()

	mixM, err := newMixerDemo("", true)
	if err != nil {
		t.Fatal(err)
	}
	defer mixM.Close()

	// Exercise live SwapGraph across all 3 mixer topologies + raster/grid toggle + PCM seek flush:
	for topo := range 3 {
		spec := buildMixerNodeGraphSpec(topo, 1.0, 0.80, true, mixM.graphView.reg, mixM.graphView.layoutOpts)
		if _, err := nodegraph.Validate(spec, mixM.graphView.reg, nodegraph.ValidateOptions{}); err != nil {
			t.Fatalf("mixer topology %d failed ntnodegraph.Validate: %v", topo, err)
		}
		sc := editor.BuildSceneWithOptions(spec, mixM.graphView.reg, editor.Selection{}, nil, editor.SceneOptions{Layout: mixM.graphView.layoutOpts})
		cam := fitMixerCamera(sc.WorldBounds, 880, 280)
		img := editor.RenderSceneVector(sc, cam, 880, 280, mixM.graphView.theme, "RASTER")
		if img == nil || img.Bounds().Dx() != 880 || img.Bounds().Dy() != 280 {
			t.Fatalf("mixer topology %d RenderSceneVector returned unexpected image", topo)
		}
		_, _ = mixM.Update(tea.KeyPressMsg{Code: 'p', Text: "p"})
	}
	_, _ = mixM.Update(tea.KeyPressMsg{Code: 'g', Text: "g"})
	if !mixM.graphView.gridMode || !strings.Contains(mixM.View().Content, "GRID") {
		t.Fatal("expected [g] to toggle mixer graph view to GRID mode")
	}
	_, _ = mixM.Update(tea.KeyPressMsg{Code: 'g', Text: "g"})
	if mixM.graphView.gridMode {
		t.Fatal("expected second [g] to restore RASTER mode")
	}
	_, _ = mixM.Update(tea.KeyPressMsg{Code: 'f', Text: "f"})
	if mixM.swaps != 3 || mixM.flushes != 1 {
		t.Fatalf("expected 3 graph swaps and 1 PCM flush, got swaps=%d flushes=%d", mixM.swaps, mixM.flushes)
	}

	synM, err := newSynthDemo("", true)
	if err != nil {
		t.Fatal(err)
	}
	defer synM.Close()

	// Exercise synth live note gating: a late wall-clock tick before PlayedFrames
	// reaches keyOffPlayed MUST NOT prematurely silence a pressed key while audio
	// hardware is still waking up!
	_, _ = synM.Update(tea.KeyPressMsg{Code: 'a', Text: "a"})
	if synM.keyVel[60] == 0 {
		t.Fatal("expected [a] to set keyVel[60] > 0")
	}
	// Pin keyOffPlayed well ahead of current PlayedFrames and deliver a tick 800 ms
	// in the future (greater than the 480 ms gate):
	snapBefore := synM.host.Clock().Snapshot()
	synM.keyOffPlayed[60] = snapBefore.PlayedFrames + 48000*10
	_, _ = synM.Update(synthTickMsg(time.Now().Add(800 * time.Millisecond)))
	if synM.keyVel[60] == 0 {
		t.Fatal("wall-clock synthTickMsg prematurely released note before PlayedFrames advanced!")
	}
	// Once PlayedFrames reaches keyOffPlayed, synthTickMsg releases the note cleanly:
	synM.keyOffPlayed[60] = synM.host.Clock().Snapshot().PlayedFrames
	_, _ = synM.Update(synthTickMsg(time.Now()))
	if synM.keyVel[60] != 0 {
		t.Fatal("expected synthTickMsg to release note once PlayedFrames >= keyOffPlayed")
	}
	// Exercise chord, arpeggio burst, pedals, pitch bend, preset cycle, and panic:
	for _, k := range []rune{'c', 'b', '1', '2', '3', '[', ']', '0', 'p'} {
		_, _ = synM.Update(tea.KeyPressMsg{Code: k, Text: string(k)})
	}
	_, _ = synM.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	if synM.sustain || synM.sostenuto || synM.keyVel[60] != 0 {
		t.Fatal("expected Escape panic to clear pedals and active key velocities")
	}

	micM, err := newMicDemo(true)
	if err != nil {
		t.Fatal(err)
	}
	defer micM.Close()
	// Exercise 3D orbit graph swap, synthetic pause/resume, AND live hardware open -> pause -> resume -> synthetic:
	_, _ = micM.Update(tea.KeyPressMsg{Code: 'o', Text: "o"})
	_, _ = micM.Update(tea.KeyPressMsg{Code: 'p', Text: "p"})
	_, _ = micM.Update(tea.KeyPressMsg{Code: 'p', Text: "p"})

	// Switch to live microphone (null backend in headless test), execute async open cmd:
	_, openCmd := micM.Update(tea.KeyPressMsg{Code: 'c', Text: "c"})
	if openCmd == nil || !micM.opening {
		t.Fatal("expected [c] to start async live microphone open")
	}
	openMsg := openCmd()
	_, _ = micM.Update(openMsg)
	if micM.opening || !micM.liveHardware {
		t.Fatalf("expected liveHardware=true and opening=false after micOpenedMsg, got live=%v opening=%v status=%q",
			micM.liveHardware, micM.opening, micM.statusLine)
	}

	// Finding 16 regression: pause live hardware -> resume live hardware must clear opening=false
	// without spawning a duplicate micTickCmd, and subsequent keys ([p], [c]) must continue working!
	_, _ = micM.Update(tea.KeyPressMsg{Code: 'p', Text: "p"})
	_, resumeCmd := micM.Update(tea.KeyPressMsg{Code: 'p', Text: "p"})
	if resumeCmd == nil || !micM.opening {
		t.Fatal("expected [p] while paused on live hardware to return async resumeCmd")
	}
	resMsg := resumeCmd()
	_, followCmd := micM.Update(resMsg)
	if micM.opening {
		t.Fatal("Finding 16: micDemo.opening remained true after hardware resume completed!")
	}
	if followCmd != nil {
		t.Fatal("Finding 16: hardware resume spawned a duplicate tick command!")
	}
	// Verify keys still work after hardware pause+resume: switch back to synthetic via [c]:
	_, _ = micM.Update(tea.KeyPressMsg{Code: 'c', Text: "c"})
	if micM.liveHardware {
		t.Fatal("expected [c] after hardware resume to switch back to synthetic source")
	}

	// Regression 1: cancelling an in-flight [c] microphone open must NOT crash on typed-nil Stream!
	_, pendingOpenCmd := micM.Update(tea.KeyPressMsg{Code: 'c', Text: "c"})
	if pendingOpenCmd == nil || !micM.opening {
		t.Fatal("expected [c] to start pending open")
	}
	// Press [c] again immediately to cancel while open is pending:
	_, _ = micM.Update(tea.KeyPressMsg{Code: 'c', Text: "c"})
	if micM.opening {
		t.Fatal("expected second [c] to cancel pending open")
	}
	// Deliver the cancelled command's result (which previously carried a typed-nil Stream and crashed with SIGSEGV):
	cancelledMsg := pendingOpenCmd()
	_, _ = micM.Update(cancelledMsg)
	if micM.liveHardware || micM.opening {
		t.Fatalf("expected demo to remain on synthetic after cancelled open: live=%v opening=%v",
			micM.liveHardware, micM.opening)
	}

	// Round-3 Finding 1: cancelling an in-flight hardware Resume with [c] (and delivering
	// its late micResumedMsg) MUST pause m.stream so the microphone does not stay live!
	_, openCmd2 := micM.Update(tea.KeyPressMsg{Code: 'c', Text: "c"})
	_, _ = micM.Update(openCmd2())
	if !micM.liveHardware {
		t.Fatal("expected liveHardware=true")
	}
	// Pause live mic ([p]), start async Resume ([p]), then cancel with [c] BEFORE delivering micResumedMsg:
	_, _ = micM.Update(tea.KeyPressMsg{Code: 'p', Text: "p"})
	_, pendingResumeCmd := micM.Update(tea.KeyPressMsg{Code: 'p', Text: "p"})
	if pendingResumeCmd == nil || !micM.opening {
		t.Fatal("expected pending hardware Resume")
	}
	// Simulate Resume completing right before or after user presses [c]:
	lateResumeMsg := pendingResumeCmd()
	_, _ = micM.Update(tea.KeyPressMsg{Code: 'c', Text: "c"})
	_, _ = micM.Update(lateResumeMsg)
	if micM.stream.State() != input.StatePaused {
		t.Fatalf("Round-3 Finding 1: cancelled hardware Resume left stream in state %v, want StatePaused!", micM.stream.State())
	}

	// Exercise [m] monitor toggle, [-]/[=] gain, [s] synth wave, [e] echo cancel, and spatial orbit tick:
	for _, k := range []rune{'m', '-', '=', 's', 'e', 'o'} {
		_, _ = micM.Update(tea.KeyPressMsg{Code: k, Text: string(k)})
	}
	_, _ = micM.Update(micTickMsg(time.Now()))

	models := []audiokit.InteractiveModel{seqM, spatM, mixM, synM, micM}
	for _, m := range models {
		ctx, bindings := m.ActionContext()
		snap, _, err := bubblehelp.Snapshot(testKeyMap{b: bindings}, "ntaudio-"+ctx, ctx, 1, bubblehelp.Options{})
		if err != nil {
			t.Fatalf("%s bubblehelp.Snapshot: %v", ctx, err)
		}
		if len(snap.Actions) == 0 {
			t.Fatalf("%s produced 0 actions", ctx)
		}
		wrapped, err := bubblehelp.NewModel(m, func(tea.Model) bubblehelp.Description {
			return bubblehelp.Description{Context: ctx, Keys: testKeyMap{b: bindings}}
		}, bubblehelp.ModelOptions{Instance: "ntaudio-" + ctx})
		if err != nil {
			t.Fatalf("%s bubblehelp.NewModel: %v", ctx, err)
		}
		if v := wrapped.View(); v.Content == "" {
			t.Fatalf("%s rendered empty View", ctx)
		}
	}
}

func TestMicViewConstantPanelDimensions(t *testing.T) {
	waveforms := map[string][]float32{
		"empty": nil,
		"zero":  make([]float32, 92),
		"pos":   {0.5, 0.25, 1.0, 0.01, 0.8},
		"neg":   {-0.5, -0.25, -1.0, -0.01, -0.8},
		"nan":   {float32(math.NaN()), float32(math.Inf(1)), float32(math.Inf(-1)), 0.3, -0.3},
		"mixedSine": func() []float32 {
			s := make([]float32, 92)
			for i := range s {
				s[i] = float32(math.Sin(float64(i) * 0.37))
			}
			return s
		}(),
		"posWithTrailingNeg": func() []float32 {
			s := make([]float32, 92)
			for i := range s {
				s[i] = 0.45
			}
			s[91] = -0.75
			return s
		}(),
	}

	for _, termW := range []int{50, 74, 80, 96, 120} {
		innerW := min(max(termW-6, 68), 92)
		wantPanelW := innerW + 4

		for name, samples := range waveforms {
			scopePanel := audiokit.PanelStyle.Width(wantPanelW).Render(
				audiokit.MutedStyle.Render("Capture Waveform (PipeToPCM lock-free tap)") + "\n" +
					renderOscilloscope(samples, innerW),
			)
			if gotW := lipgloss.Width(scopePanel); gotW != wantPanelW {
				t.Fatalf("termW=%d waveform=%s: scopePanel width=%d, want %d", termW, name, gotW, wantPanelW)
			}
			if gotH := lipgloss.Height(scopePanel); gotH != 5 {
				t.Fatalf("termW=%d waveform=%s: scopePanel height=%d, want 5", termW, name, gotH)
			}
			for li, line := range strings.Split(scopePanel, "\n") {
				if lw := lipgloss.Width(line); lw != wantPanelW {
					t.Fatalf("termW=%d waveform=%s line=%d: width=%d, want %d", termW, name, li, lw, wantPanelW)
				}
			}
		}

		// Also verify full micDemo.View() keeps identical outer box width across all 3 panels
		// when toggling synthetic/live, monitor, spatial orbit, and pause:
		m, err := newMicDemo(true)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = m.Update(tea.WindowSizeMsg{Width: termW, Height: 28})
		for _, k := range []rune{'s', 'm', 'o', 'p', 'p'} {
			_, _ = m.Update(tea.KeyPressMsg{Code: k, Text: string(k)})
			v := m.View()
			borderTops := 0
			for _, line := range strings.Split(v.Content, "\n") {
				if strings.Contains(line, "╭") || strings.Contains(line, "╰") || strings.Contains(line, "│") {
					if lw := lipgloss.Width(line); lw != wantPanelW {
						m.Close()
						t.Fatalf("termW=%d after key %q: panel line width=%d, want %d; line=%q",
							termW, string(k), lw, wantPanelW, line)
					}
				}
				if strings.Contains(line, "╭") {
					borderTops++
				}
			}
			if borderTops != 3 {
				m.Close()
				t.Fatalf("termW=%d: expected 3 panels, got %d", termW, borderTops)
			}
		}
		_ = m.Close()
	}
}

func TestMixerHeadroomDecayTuningAndNoStuckVoices(t *testing.T) {
	font, err := sf2.ParseSoundFont(audiokit.BuildStudioSoundFont())
	if err != nil {
		t.Fatal(err)
	}

	// 1. Verify Studio SF2 Grand (prog 0) decays naturally even while CC64=127 is held,
	// instead of sustaining at 0 dB organ volume across the bar.
	dryCfg := sf2.DefaultSynthConfig()
	dryCfg.EnableReverbAndChorus = false
	syCheck, err := sf2.NewSynth(font, dryCfg)
	if err != nil {
		t.Fatal(err)
	}
	syCheck.Handle(ntaudio.CCEvent(0, 0, 0, ntaudio.CCSustainPedal, 127))
	syCheck.Handle(ntaudio.NoteOnEvent(0, 0, 0, 60, 100))
	syCheck.Handle(ntaudio.NoteOffEvent(0, 0, 0, 60, 0))

	atkL, atkR := make([]float32, 2400), make([]float32, 2400) // first 50 ms
	syCheck.Render(atkL, atkR)
	var atkPeak float32
	for _, v := range atkL {
		if a := float32(math.Abs(float64(v))); a > atkPeak {
			atkPeak = a
		}
	}
	drainL, drainR := make([]float32, 48000*2), make([]float32, 48000*2) // 2.0 s
	syCheck.Render(drainL, drainR)
	tailL, tailR := make([]float32, 2400), make([]float32, 2400)
	syCheck.Render(tailL, tailR)
	var sustainedPeak float32
	for _, v := range tailL {
		if a := float32(math.Abs(float64(v))); a > sustainedPeak {
			sustainedPeak = a
		}
	}
	if atkPeak < 0.05 || sustainedPeak > atkPeak*0.15 {
		t.Fatalf("expected struck piano decay under CC64=127: attackPeak=%.4f sustainedPeakAfter2s=%.4f", atkPeak, sustainedPeak)
	}

	// 2. Drive the full 16s 8-bar mixer graph offline across repeated 0->1->2->0 SwapGraph
	// cycles + chord stabs + 44.1k PCM bed, verifying headroom (< 0.95) and zero stuck voices.
	song, err := midi.Parse(audiokit.BuildStudioSongSMF())
	if err != nil {
		t.Fatal(err)
	}
	grandRaw, err := newSynthWithProgram(font, 0)
	if err != nil {
		t.Fatal(err)
	}
	tineRaw, err := newSynthWithProgram(font, 4)
	if err != nil {
		t.Fatal(err)
	}
	padRaw, err := newSynthWithProgram(font, 88)
	if err != nil {
		t.Fatal(err)
	}
	syGrand := engine.NewInstrumentSource(mixerGrandTarget, grandRaw, nil)
	syGrand.SetDefaultProgram(0, true)
	syTine := engine.NewInstrumentSource(mixerTineTarget, tineRaw, nil)
	syTine.SetDefaultProgram(4, true)
	syPad := engine.NewInstrumentSource(mixerPadTarget, padRaw, nil)
	syPad.SetDefaultProgram(88, true)

	sq := seq.New(song, seq.Config{SampleRate: ntaudio.SampleRate})
	sq.SetLoop(0, song.Duration(), true)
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
		t.Fatal(err)
	}
	defer pcmSrc.Close()
	pcmNode := engine.NewPCMSourceNode(mixerPCMTarget, pcmSrc)

	ctrlRing := ring.New[ntaudio.Event](2048)
	eng := engine.New(engine.Config{SampleRate: ntaudio.SampleRate})
	eng.AttachProducer(ctrlRing)

	synthMeter := &engine.AtomicMeter{}
	pcmMeter := &engine.AtomicMeter{}
	masterMeter := &engine.AtomicMeter{}
	eng.SwapGraph(buildMixerGraph(0, 0.80, 0.80, driver, syGrand, syTine, syPad, pcmNode, synthMeter, pcmMeter, masterMeter))

	sim := &mixerDemo{
		eng:        eng,
		ctrlRing:   ctrlRing,
		driver:     driver,
		sq:         sq,
		syGrand:    syGrand,
		syTine:     syTine,
		syPad:      syPad,
		pcmSrc:     pcmSrc,
		pcmNode:    pcmNode,
		pcmGen:     1,
		masterGain: 0.80,
	}
	simClock := time.Unix(1_700_000_000, 0)
	sim.pumpPCMFeederAt(simClock)

	l := make([]float32, 256)
	r := make([]float32, 256)
	var cursor uint64
	var maxMasterPeak float32
	totalBlocks := (48000 * 16) / 256 // full 16s 8-bar progression
	for b := 0; b < totalBlocks; b++ {
		simTime := simClock.Add(ntaudio.FramesToDuration(cursor, ntaudio.SampleRate))
		sim.pumpPCMFeederAt(simTime)
		if b > 0 && b%375 == 0 { // swap topology every ~2s mid-bar
			sim.topoIdx = (sim.topoIdx + 1) % len(mixerTopologyNames)
			eng.SwapGraph(buildMixerGraph(sim.topoIdx, sim.masterGain, sim.masterGain, driver, syGrand, syTine, syPad, pcmNode, synthMeter, pcmMeter, masterMeter))
		}
		if b == 500 || b == 1400 {
			fOn := cursor + 256
			fOff := fOn + ntaudio.DurationToFrames(380*time.Millisecond, ntaudio.SampleRate)
			for _, k := range []uint8{60, 64, 67, 71, 74} {
				_ = ctrlRing.TryPush(ntaudio.NoteOnEvent(fOn, mixerGrandTarget, 0, k, 84))
				_ = ctrlRing.TryPush(ntaudio.NoteOffEvent(fOff, mixerGrandTarget, 0, k, 0))
			}
		}
		eng.Render(cursor, l, r)
		for i := range l {
			p := max(float32(math.Abs(float64(l[i]))), float32(math.Abs(float64(r[i]))))
			if p > maxMasterPeak {
				maxMasterPeak = p
			}
		}
		cursor += 256
	}
	if maxMasterPeak < 0.05 || maxMasterPeak >= 0.95 {
		t.Fatalf("unexpected mixer master peak across 8 bars + SwapGraph: %.4f (want in [0.05, 0.95))", maxMasterPeak)
	}
	if drift := math.Abs(pcmSrc.DriftPPM()); drift > 600 {
		t.Fatalf("PCM drift controller saturated at %.1f ppm, want centered < 600 ppm", drift)
	}

	// Stop sequencer + pause PCM, cycle back through topologies 1 and 2, and verify
	// all synths decay cleanly to silence (zero stuck infinite-loop voices).
	sq.Stop()
	pcmSrc.SetPaused(true)
	for _, idx := range []int{1, 2, 1} {
		eng.SwapGraph(buildMixerGraph(idx, sim.masterGain, sim.masterGain, driver, syGrand, syTine, syPad, pcmNode, synthMeter, pcmMeter, masterMeter))
		for range 150 { // ~800 ms per topology
			eng.Render(cursor, l, r)
			cursor += 256
		}
	}
	var quietPeak float32
	for range 16 {
		eng.Render(cursor, l, r)
		for i := range l {
			quietPeak = max(quietPeak, max(float32(math.Abs(float64(l[i]))), float32(math.Abs(float64(r[i])))))
		}
		cursor += 256
	}
	if quietPeak > 0.005 {
		t.Fatalf("expected mixer synths to decay to silence after stop + SwapGraph, got peak=%.5f", quietPeak)
	}
}

func TestMixerPauseAndStallBoundPCMBufferAndDrift(t *testing.T) {
	const srcRate = 44100
	const maxAllowedBuffered = uint64(5733) // 130 ms @ 44.1 kHz (near 100 ms target, never 300 ms)

	font, err := sf2.ParseSoundFont(audiokit.BuildStudioSoundFont())
	if err != nil {
		t.Fatal(err)
	}
	grandRaw, err := newSynthWithProgram(font, 0)
	if err != nil {
		t.Fatal(err)
	}
	tineRaw, err := newSynthWithProgram(font, 4)
	if err != nil {
		t.Fatal(err)
	}
	padRaw, err := newSynthWithProgram(font, 88)
	if err != nil {
		t.Fatal(err)
	}
	syGrand := engine.NewInstrumentSource(mixerGrandTarget, grandRaw, nil)
	syTine := engine.NewInstrumentSource(mixerTineTarget, tineRaw, nil)
	syPad := engine.NewInstrumentSource(mixerPadTarget, padRaw, nil)

	song, err := midi.Parse(audiokit.BuildStudioSongSMF())
	if err != nil {
		t.Fatal(err)
	}
	sq := seq.New(song, seq.Config{SampleRate: ntaudio.SampleRate})
	sq.SetLoop(0, song.Duration(), true)
	sq.Play()
	driver := engine.NewSequencerDriver(sq)

	pcmSrc, err := pcm.New(pcm.Config{
		SampleRate:     srcRate,
		Channels:       2,
		EngineRate:     ntaudio.SampleRate,
		JitterBuffer:   100 * time.Millisecond,
		BufferCapacity: 800 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pcmSrc.Close()
	pcmNode := engine.NewPCMSourceNode(mixerPCMTarget, pcmSrc)

	ctrlRing := ring.New[ntaudio.Event](2048)
	eng := engine.New(engine.Config{SampleRate: ntaudio.SampleRate})
	eng.AttachProducer(ctrlRing)

	synthMeter := &engine.AtomicMeter{}
	pcmMeter := &engine.AtomicMeter{}
	masterMeter := &engine.AtomicMeter{}
	eng.SwapGraph(buildMixerGraph(0, 0.80, 0.80, driver, syGrand, syTine, syPad, pcmNode, synthMeter, pcmMeter, masterMeter))

	simClock := time.Unix(1_700_000_000, 0)
	sim := &mixerDemo{
		eng:        eng,
		ctrlRing:   ctrlRing,
		driver:     driver,
		sq:         sq,
		syGrand:    syGrand,
		syTine:     syTine,
		syPad:      syPad,
		pcmSrc:     pcmSrc,
		pcmNode:    pcmNode,
		nowFn:      func() time.Time { return simClock },
		pcmGen:     1,
		playing:    true,
		rate:       1.0,
		masterGain: 0.80,
	}
	sim.pumpPCMFeederAt(simClock)

	l := make([]float32, 256)
	r := make([]float32, 256)
	var cursor uint64
	stepPlayback := func(blocks int) {
		for range blocks {
			simClock = simClock.Add(ntaudio.FramesToDuration(256, ntaudio.SampleRate))
			sim.pumpPCMFeederAt(simClock)
			eng.Render(cursor, l, r)
			cursor += 256
		}
	}

	// 1. Steady-state warm-up (~500 ms):
	stepPlayback(94)
	if got := pcmSrc.BufferedFrames(); got > maxAllowedBuffered {
		t.Fatalf("warm-up buffered %d frames (%.1f ms), want <= %d", got, float64(got)*1000/srcRate, maxAllowedBuffered)
	}

	// 2. Press [space] to pause, wait 1.5 s while 20 ms feeder ticks and audio renders continue, then press [space] to resume:
	_, _ = sim.Update(tea.KeyPressMsg{Code: ' ', Text: " "})
	for range 75 { // 75 * 20 ms = 1.5 s paused
		simClock = simClock.Add(20 * time.Millisecond)
		sim.pumpPCMFeederAt(simClock)
		eng.Render(cursor, l, r)
		cursor += 256
	}
	_, _ = sim.Update(tea.KeyPressMsg{Code: ' ', Text: " "})
	sim.pumpPCMFeederAt(simClock)
	if got := pcmSrc.BufferedFrames(); got > maxAllowedBuffered {
		t.Fatalf("after [space] pause/resume buffered %d frames (%.1f ms), want <= %d", got, float64(got)*1000/srcRate, maxAllowedBuffered)
	}
	stepPlayback(94)
	if drift := math.Abs(pcmSrc.DriftPPM()); drift > 600 {
		t.Fatalf("after [space] pause/resume PCM drift pinned at %.1f ppm, want < 600 ppm", drift)
	}

	// 3. Direct SetPaused(true) -> 1.5 s feeder ticks -> SetPaused(false) without Update(" "):
	pcmSrc.SetPaused(true)
	for range 75 {
		simClock = simClock.Add(20 * time.Millisecond)
		sim.pumpPCMFeederAt(simClock)
	}
	pcmSrc.SetPaused(false)
	simClock = simClock.Add(20 * time.Millisecond)
	sim.pumpPCMFeederAt(simClock)
	if got := pcmSrc.BufferedFrames(); got > maxAllowedBuffered {
		t.Fatalf("after direct SetPaused pause/resume buffered %d frames (%.1f ms), want <= %d", got, float64(got)*1000/srcRate, maxAllowedBuffered)
	}

	// 4. Unpaused 1.5 s process suspend / debugger stop followed by a burst of feeder ticks before audio drains:
	simClock = simClock.Add(1500 * time.Millisecond)
	for range 10 {
		sim.pumpPCMFeederAt(simClock)
		simClock = simClock.Add(20 * time.Millisecond)
	}
	if got := pcmSrc.BufferedFrames(); got > maxAllowedBuffered {
		t.Fatalf("after unpaused 1.5s stall buffered %d frames (%.1f ms), want <= %d", got, float64(got)*1000/srcRate, maxAllowedBuffered)
	}
	stepPlayback(94)
	if drift := math.Abs(pcmSrc.DriftPPM()); drift > 600 {
		t.Fatalf("after unpaused 1.5s stall PCM drift pinned at %.1f ppm, want < 600 ppm", drift)
	}

	// 5. Low-water startup render-ahead burst: drain ~85 ms of audio with only 2 ms of wall-clock
	// elapsed, then verify the next feeder tick immediately re-anchors back to ~100 ms:
	for range 16 { // 16 * 256 @ 48 kHz = 85.3 ms drained
		eng.Render(cursor, l, r)
		cursor += 256
	}
	simClock = simClock.Add(2 * time.Millisecond)
	sim.pumpPCMFeederAt(simClock)
	if got := pcmSrc.BufferedFrames(); got < 3969 || got > maxAllowedBuffered {
		t.Fatalf("after low-water render-ahead burst buffered %d frames (%.1f ms), want in [3969, %d]",
			got, float64(got)*1000/srcRate, maxAllowedBuffered)
	}
	stepPlayback(94)
	if drift := math.Abs(pcmSrc.DriftPPM()); drift > 600 {
		t.Fatalf("after low-water recovery PCM drift pinned at %.1f ppm, want < 600 ppm", drift)
	}
}

func TestMixerFeederPartialWriteAccounting(t *testing.T) {
	tightPCM, err := pcm.New(pcm.Config{
		SampleRate:     44100,
		Channels:       2,
		EngineRate:     ntaudio.SampleRate,
		JitterBuffer:   100 * time.Millisecond,
		BufferCapacity: 115 * time.Millisecond, // caps ring near ~5,071 frames (< 6 chunks)
	})
	if err != nil {
		t.Fatal(err)
	}
	defer tightPCM.Close()

	simClock := time.Unix(1_700_000_000, 0)
	sim := &mixerDemo{
		pcmSrc: tightPCM,
		pcmGen: 1,
		nowFn:  func() time.Time { return simClock },
	}
	sim.pumpPCMFeederAt(simClock) // primes 5 chunks (4,410 frames), remaining capacity < 1 chunk
	// Advance 40 ms so dueChunks == 2 while remaining capacity accepts at most 0 chunks:
	simClock = simClock.Add(40 * time.Millisecond)
	sim.pumpPCMFeederAt(simClock)
	if sim.feederSent > tightPCM.BufferedFrames() {
		t.Fatalf("feederSent (%d) exceeded actual accepted frames (%d) after rejected WriteFloat32",
			sim.feederSent, tightPCM.BufferedFrames())
	}
}

func TestStudioSongDamperPedalLiftsSpanMultipleSynthBlocks(t *testing.T) {
	song, err := midi.Parse(audiokit.BuildStudioSongSMF())
	if err != nil {
		t.Fatal(err)
	}
	const minLiftGap = 15 * time.Duration(ntaudio.SynthBlockFrames) * time.Second / ntaudio.SampleRate // >= 20 ms

	var pedalEvents []midi.TimedEvent
	for _, te := range song.Events() {
		if te.Event.Kind == ntaudio.EventCC && te.Event.A == ntaudio.CCSustainPedal {
			pedalEvents = append(pedalEvents, te)
		}
	}
	if len(pedalEvents) < 16 {
		t.Fatalf("expected half-bar and barline damper events across 8 bars, got %d", len(pedalEvents))
	}
	for i, ev := range pedalEvents {
		if ev.Event.B >= 64 {
			continue
		}
		// Find next pedal-down (including across loop wrap to bar 0):
		var gap time.Duration
		found := false
		for j := i + 1; j < len(pedalEvents); j++ {
			if pedalEvents[j].Event.B >= 64 {
				gap = pedalEvents[j].Time - ev.Time
				found = true
				break
			}
		}
		if !found {
			for j := 0; j <= i; j++ {
				if pedalEvents[j].Event.B >= 64 {
					gap = (song.Duration() - ev.Time) + pedalEvents[j].Time
					found = true
					break
				}
			}
		}
		if !found || gap < minLiftGap {
			t.Fatalf("damper lift #%d at %v re-pressed after %v, want >= %v so voices release cleanly",
				i, ev.Time, gap, minLiftGap)
		}
	}
}

func TestMixerGraphCoalescedAsyncRaster(t *testing.T) {
	mixM, err := newMixerDemo("", true)
	if err != nil {
		t.Fatal(err)
	}
	defer mixM.Close()

	beforeRasters := mixM.graphView.rasterCount.Load()
	var burstCmds []tea.Cmd
	for range 5 {
		_, cmd := mixM.Update(tea.KeyPressMsg{Code: '=', Text: "="})
		burstCmds = append(burstCmds, cmd)
	}
	if mixM.graphView.rasterCount.Load() != beforeRasters {
		t.Fatal("expected Update([=]) to defer vector rasterization to tea.Cmd rather than blocking Update")
	}

	var applyCmds func(tea.Cmd)
	applyCmds = func(c tea.Cmd) {
		if c == nil {
			return
		}
		msg := c()
		if msg == nil {
			return
		}
		if batch, ok := msg.(tea.BatchMsg); ok {
			for _, sub := range batch {
				applyCmds(sub)
			}
			return
		}
		_, next := mixM.Update(msg)
		applyCmds(next)
	}
	for _, c := range burstCmds {
		applyCmds(c)
	}
	if got := mixM.graphView.rasterCount.Load(); got != beforeRasters+1 {
		t.Fatalf("expected 5-key burst to coalesce into 1 vector rasterization, got %d (before=%d)", got, beforeRasters)
	}

	// Now masterGain is clamped at 1.50; another [=] key press leaves labels unchanged and must schedule 0 rasters:
	_, clampedCmd := mixM.Update(tea.KeyPressMsg{Code: '=', Text: "="})
	applyCmds(clampedCmd)
	if got := mixM.graphView.rasterCount.Load(); got != beforeRasters+1 {
		t.Fatalf("expected clamped [=] key press with unchanged label to skip rasterization, got %d", got)
	}
}
