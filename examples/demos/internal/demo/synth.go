// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package demo

import (
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/engine"
	"nimbleterminal.dev/ntaudio/examples/demos/internal/audiokit"
	"nimbleterminal.dev/ntaudio/inst/sf2"
	"nimbleterminal.dev/ntaudio/internal/ring"
)

type synthTickMsg time.Time

type synthDemo struct {
	host      *audiokit.Host
	eng       *engine.Engine
	metered   *audiokit.MeteredRenderer
	evRing    *ring.SPSC[ntaudio.Event]
	sfName    string
	presetIdx int
	presets   []struct {
		prog uint8
		name string
	}
	sustain           bool
	sostenuto         bool
	softPedal         bool
	bendSt            int
	chordIdx          int
	keyOffPlayed      [128]uint64
	keyFallbackExpiry [128]time.Time
	keyArpScheduled   [128]bool
	keyVel            [128]uint8
	width             int
	height            int
	statusLine        string
}

const synthInstTarget ntaudio.TargetID = 1

var keymapPiano = map[string]uint8{
	"z": 48, "x": 50, "v": 52, "n": 55, "m": 57,
	"a": 60, "w": 61, "s": 62, "e": 63, "d": 64, "f": 65,
	"t": 66, "g": 67, "y": 68, "h": 69, "u": 70, "j": 71, "k": 72,
}

func newSynthDemo(sf2Path string, nullBackend bool) (*synthDemo, error) {
	font, _, sfName, err := audiokit.LoadPreferredSoundFont(sf2Path)
	if err != nil {
		return nil, err
	}

	sy, err := sf2.NewSynth(font, sf2.DefaultSynthConfig())
	if err != nil {
		return nil, err
	}

	eng := engine.New(engine.Config{SampleRate: ntaudio.SampleRate})
	gb := engine.NewGraphBuilder(engine.DefaultMaxBlockFrames)
	src := engine.NewInstrumentSource(synthInstTarget, sy, nil)
	gb.AddChannel(10, src, 0, 1.0, 0.0, &engine.AtomicMeter{})
	eng.SwapGraph(gb.Build())
	evRing := eng.AddProducer(2048)

	metered := audiokit.NewMeteredRenderer(eng)
	host := audiokit.NewHost(nullBackend)
	if err := host.Start(metered); err != nil {
		return nil, err
	}

	m := &synthDemo{
		host:    host,
		eng:     eng,
		metered: metered,
		evRing:  evRing,
		sfName:  sfName,
		presets: []struct {
			prog uint8
			name string
		}{
			{0, "Acoustic Grand"},
			{4, "Electric Tine"},
			{88, "Warm Choir Pad"},
		},
		width:      92,
		height:     28,
		statusLine: "Play notes with [a w s e d f t g y h u j k], trigger chords with [c], or test pedals [1/2/3]!",
	}
	if host.IsRunning() {
		m.triggerNotes([]uint8{60, 64, 67, 71}, 96, 650*time.Millisecond)
	}
	return m, nil
}

func SynthMain() {
	sf2Flag := flag.String("sf2", "", "Optional path to .sf2 SoundFont")
	nullFlag := flag.Bool("null", false, "Use headless null timer audio backend")
	flag.Parse()

	m, err := newSynthDemo(*sf2Flag, *nullFlag)
	if err != nil {
		fmt.Fprintf(os.Stderr, "synth: %v\n", err)
		os.Exit(1)
	}
	if err := audiokit.Run("ntaudio-synth", m); err != nil {
		fmt.Fprintf(os.Stderr, "synth: %v\n", err)
		os.Exit(1)
	}
}

func (m *synthDemo) Close() error {
	return m.host.Close()
}

func (m *synthDemo) ActionContext() (string, []key.Binding) {
	return "synth", []key.Binding{
		audiokit.Bind("c", "c", "chord"),
		audiokit.Bind("b", "b", "arp burst"),
		audiokit.Bind("1", "1", "sustain"),
		audiokit.Bind("2", "2", "sostenuto"),
		audiokit.Bind("3", "3", "soft"),
		audiokit.Bind("[", "[", "bend -"),
		audiokit.Bind("]", "]", "bend +"),
		audiokit.Bind("p", "p", "preset"),
		audiokit.Bind("escape", "escape", "panic"),
	}
}

func (m *synthDemo) liveFrame() uint64 {
	snap := m.host.Clock().Snapshot()
	return snap.NowFrames
}

func (m *synthDemo) triggerNotes(notes []uint8, vel uint8, gate time.Duration) {
	now := time.Now()
	snap := m.host.Clock().Snapshot()
	f := snap.NowFrames
	sr := snap.SampleRate
	if sr <= 0 {
		sr = ntaudio.SampleRate
	}
	gateFrames := ntaudio.DurationToFrames(gate, sr)
	for _, k := range notes {
		if m.keyVel[k] > 0 {
			m.evRing.TryPush(ntaudio.NoteOffEvent(f, synthInstTarget, 0, k, 0))
		}
		m.evRing.TryPush(ntaudio.NoteOnEvent(f, synthInstTarget, 0, k, vel))
		m.keyVel[k] = vel
		m.keyArpScheduled[k] = false
		m.keyOffPlayed[k] = snap.PlayedFrames + gateFrames
		m.keyFallbackExpiry[k] = now.Add(gate + 1500*time.Millisecond)
	}
	m.host.FlushLiveInput()
}

func synthTick() tea.Cmd {
	return tea.Tick(time.Second/30, func(t time.Time) tea.Msg {
		return synthTickMsg(t)
	})
}

func (m *synthDemo) Init() tea.Cmd {
	return synthTick()
}

func (m *synthDemo) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
	case synthTickMsg:
		now := time.Time(msg)
		snap := m.host.Clock().Snapshot()
		running := m.host.IsRunning()
		flushed := false
		for k := range 128 {
			if m.keyVel[k] == 0 {
				continue
			}
			expired := snap.PlayedFrames >= m.keyOffPlayed[k] || (!running && now.After(m.keyFallbackExpiry[k]))
			if expired {
				m.keyVel[k] = 0
				if !m.keyArpScheduled[k] {
					m.evRing.TryPush(ntaudio.NoteOffEvent(snap.NowFrames, synthInstTarget, 0, uint8(k), 0))
					flushed = true
				}
				m.keyArpScheduled[k] = false
			}
		}
		if flushed {
			m.host.FlushLiveInput()
		}
		return m, synthTick()
	case tea.KeyPressMsg:
		kStr := msg.String()
		if note, ok := keymapPiano[kStr]; ok {
			m.triggerNotes([]uint8{note}, 106, 480*time.Millisecond)
			m.statusLine = fmt.Sprintf("NoteOn MIDI %d (vel=106)", note)
			return m, nil
		}
		f := m.liveFrame()
		switch kStr {
		case "q", "ctrl+c":
			return m, tea.Quit
		case "c":
			chords := []struct {
				name  string
				notes []uint8
			}{
				{"Cmaj9", []uint8{48, 55, 59, 64, 74}},
				{"Am11", []uint8{45, 52, 55, 60, 67, 74}},
				{"Fmaj7#11", []uint8{41, 48, 53, 57, 64, 71}},
				{"G13sus4", []uint8{43, 53, 57, 60, 64, 69}},
			}
			ch := chords[m.chordIdx%len(chords)]
			m.chordIdx++
			m.triggerNotes(ch.notes, 98, 900*time.Millisecond)
			m.statusLine = fmt.Sprintf("Voicing → %s %v (press [2] while held to latch Sostenuto!)", ch.name, ch.notes)
			return m, nil
		case "b":
			now := time.Now()
			snap := m.host.Clock().Snapshot()
			base := snap.PlayedFrames + snap.RenderAheadFrames
			arp := []uint8{48, 52, 55, 59, 60, 64, 67, 71, 72, 76, 79, 83, 84, 79, 76, 72}
			for i, n := range arp {
				onF := base + uint64(i)*1800
				offF := onF + 7200
				m.evRing.TryPush(ntaudio.NoteOnEvent(onF, synthInstTarget, 0, n, 96))
				m.evRing.TryPush(ntaudio.NoteOffEvent(offF, synthInstTarget, 0, n, 0))
				m.keyVel[n] = 96
				m.keyArpScheduled[n] = true
				m.keyOffPlayed[n] = snap.PlayedFrames + uint64(i)*1800 + 7200
				m.keyFallbackExpiry[n] = now.Add(time.Duration(i*38+160)*time.Millisecond + 1500*time.Millisecond)
			}
			m.host.FlushLiveInput()
			m.statusLine = "Scheduled sample-accurate 16-note arpeggio burst across frame horizon!"
		case "1":
			m.sustain = !m.sustain
			val := uint8(0)
			if m.sustain {
				val = 127
			}
			m.evRing.TryPush(ntaudio.CCEvent(f, synthInstTarget, 0, ntaudio.CCSustainPedal, val))
			m.host.FlushLiveInput()
			m.statusLine = fmt.Sprintf("Sustain pedal (CC64) → %d", val)
		case "2":
			m.sostenuto = !m.sostenuto
			val := uint8(0)
			if m.sostenuto {
				val = 127
			}
			m.evRing.TryPush(ntaudio.CCEvent(f, synthInstTarget, 0, ntaudio.CCSostenuto, val))
			m.host.FlushLiveInput()
			m.statusLine = fmt.Sprintf("Sostenuto pedal (CC66) → %d", val)
		case "3":
			m.softPedal = !m.softPedal
			val := uint8(0)
			if m.softPedal {
				val = 127
			}
			m.evRing.TryPush(ntaudio.CCEvent(f, synthInstTarget, 0, ntaudio.CCSoftPedal, val))
			m.host.FlushLiveInput()
			m.statusLine = fmt.Sprintf("Soft / Una Corda pedal (CC67) → %d", val)
		case "[":
			m.bendSt = max(-2, m.bendSt-1)
			raw14 := uint16(8192 + m.bendSt*4095)
			m.evRing.TryPush(ntaudio.PitchBendEvent(f, synthInstTarget, 0, raw14))
			m.host.FlushLiveInput()
			m.statusLine = fmt.Sprintf("Pitch bend → %+d semitones (14-bit=%d)", m.bendSt, raw14)
		case "]":
			m.bendSt = min(2, m.bendSt+1)
			raw14 := uint16(8192 + m.bendSt*4095)
			m.evRing.TryPush(ntaudio.PitchBendEvent(f, synthInstTarget, 0, raw14))
			m.host.FlushLiveInput()
			m.statusLine = fmt.Sprintf("Pitch bend → %+d semitones (14-bit=%d)", m.bendSt, raw14)
		case "0":
			m.bendSt = 0
			m.evRing.TryPush(ntaudio.PitchBendEvent(f, synthInstTarget, 0, 8192))
			m.host.FlushLiveInput()
			m.statusLine = "Pitch bend centered (8192)"
		case "p":
			m.presetIdx = (m.presetIdx + 1) % len(m.presets)
			pr := m.presets[m.presetIdx]
			m.evRing.TryPush(ntaudio.ProgramEvent(f, synthInstTarget, 0, pr.prog))
			m.host.FlushLiveInput()
			m.statusLine = fmt.Sprintf("Preset → %s (GM #%d)", pr.name, pr.prog)
		case "esc", "escape":
			m.sustain = false
			m.sostenuto = false
			m.keyVel = [128]uint8{}
			m.keyArpScheduled = [128]bool{}
			m.evRing.TryPush(ntaudio.CCEvent(f, synthInstTarget, 0, ntaudio.CCSustainPedal, 0))
			m.evRing.TryPush(ntaudio.CCEvent(f, synthInstTarget, 0, ntaudio.CCSostenuto, 0))
			m.evRing.TryPush(ntaudio.CCEvent(f, synthInstTarget, 0, ntaudio.CCAllSoundOff, 0))
			m.host.FlushLiveInput()
			m.statusLine = "All Sound Off (CC120) — voices silenced"
		}
	}
	return m, nil
}

func pedalPill(name string, on bool) string {
	if on {
		return audiokit.AccentStyle.Render("[" + name + ": ON ]")
	}
	return audiokit.MutedStyle.Render("[" + name + ": off]")
}

func (m *synthDemo) View() tea.View {
	pL, pR, rL, rR := m.metered.Levels()
	cs := m.host.Clock().Snapshot()

	var b strings.Builder
	b.WriteString(audiokit.TitleStyle.Render("04 / SOUNDFONT SYNTH & PEDALS") + "  " +
		audiokit.MutedStyle.Render(m.sfName+" · "+m.host.BackendLabel()+" · "+m.host.StateLabel()) + "\n\n")

	fmt.Fprintf(&b, "  Preset: %s   Pitch Bend: %s   %s  %s  %s\n\n",
		audiokit.CyanStyle.Render(m.presets[m.presetIdx].name),
		audiokit.TitleStyle.Render(fmt.Sprintf("%+d st", m.bendSt)),
		pedalPill("1 Sustain CC64", m.sustain),
		pedalPill("2 Sostenuto CC66", m.sostenuto),
		pedalPill("3 Soft CC67", m.softPedal),
	)

	b.WriteString(audiokit.PanelStyle.Render(
		audiokit.MutedStyle.Render("Interactive Keyboard (type [a w s e d f t g y h u j k] for C4..C5, [z x v n m] bass):")+"\n"+
			audiokit.RenderPianoStrip(m.keyVel),
	) + "\n\n")

	meterW := min(max(m.width-34, 18), 44)
	b.WriteString("  " + audiokit.RenderMeterBar("Synth L", pL, rL, meterW) + "\n")
	b.WriteString("  " + audiokit.RenderMeterBar("Synth R", pR, rR, meterW) + "\n\n")

	fmt.Fprintf(&b, "  %s  Ahead=%.1fms  Underruns=%d  SoftLimiter=active  Allocations=0 B/block\n",
		audiokit.MutedStyle.Render("Engine:"),
		m.host.TargetAheadMs(),
		cs.Underruns,
	)
	fmt.Fprintf(&b, "  %s\n", audiokit.AccentStyle.Render("▸ "+m.statusLine))
	b.WriteString(audiokit.MutedStyle.Render("  Keys: [a..k] play C4..C5 · [c] jazz chord · [b] arp burst · [1/2/3] pedals · [/] bend · [p] preset · [esc] panic · [q] quit"))

	v := tea.NewView(b.String())
	v.AltScreen = true
	return v
}
