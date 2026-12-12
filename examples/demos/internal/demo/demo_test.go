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
	"nimbleterminal.dev/ntaudio/examples/demos/internal/audiokit"
	"nimbleterminal.dev/ntaudio/input"
	"nimbleterminal.dev/ntaudio/inst/sf2"
	"nimbleterminal.dev/ntaudio/midi"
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

	// Exercise live SwapGraph across all 3 mixer topologies + PCM seek flush:
	for range 3 {
		_, _ = mixM.Update(tea.KeyPressMsg{Code: 'p', Text: "p"})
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
