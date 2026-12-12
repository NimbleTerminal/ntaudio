// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package demo

import (
	"flag"
	"fmt"
	"math"
	"os"
	"strings"
	"time"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/examples/demos/internal/audiokit"
	"nimbleterminal.dev/ntaudio/inst/sf2"
	"nimbleterminal.dev/ntaudio/internal/ring"
	"nimbleterminal.dev/ntaudio/midi"
	"nimbleterminal.dev/ntaudio/output/offline"
	"nimbleterminal.dev/ntaudio/scene"
	"nimbleterminal.dev/ntaudio/seq"
)

type seqTickMsg time.Time

type sequencerDemo struct {
	host      *audiokit.Host
	renderer  *offline.SongRenderer
	metered   *audiokit.MeteredRenderer
	liveRing  *ring.SPSC[ntaudio.Event]
	sq        *seq.Sequencer
	tap       *scene.SongTap
	songDur   time.Duration
	sfName    string
	presetIdx int
	presets   []struct {
		prog uint8
		name string
	}
	shortLoop  bool
	resets     int
	width      int
	height     int
	statusLine string
}

func newSequencerDemo(sf2Path, midiPath string, nullBackend bool) (*sequencerDemo, error) {
	font, _, sfName, err := audiokit.LoadPreferredSoundFont(sf2Path)
	if err != nil {
		return nil, err
	}

	var song *midi.File
	if midiPath != "" {
		raw, err := os.ReadFile(midiPath)
		if err != nil {
			return nil, err
		}
		song, err = midi.Parse(raw)
		if err != nil {
			return nil, err
		}
		song = song.WithoutLeadingSilence()
	} else {
		song, err = midi.Parse(audiokit.BuildStudioSongSMF())
		if err != nil {
			return nil, err
		}
	}

	synth, err := sf2.NewSynth(font, sf2.DefaultSynthConfig())
	if err != nil {
		return nil, err
	}
	sr := offline.NewSongRenderer(song, synth, seq.Config{
		SampleRate:      ntaudio.SampleRate,
		LookaheadFrames: 4800, // 100 ms lookahead window
	})
	liveRing := sr.AddProducer(256)
	sq := sr.Sequencer()
	sq.SetLoop(0, song.Duration(), true)
	sq.Play()

	metered := audiokit.NewMeteredRenderer(sr)
	host := audiokit.NewHost(nullBackend)
	if err := host.Start(metered); err != nil {
		return nil, err
	}

	return &sequencerDemo{
		host:     host,
		renderer: sr,
		metered:  metered,
		liveRing: liveRing,
		sq:       sq,
		tap:      scene.NewSongTap(song, sq.Transport()),
		songDur:  song.Duration(),
		sfName:   sfName,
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
		statusLine: "Lookahead sequencer active (4,800f = 100 ms horizon)",
	}, nil
}

func SequencerMain() {
	sf2Flag := flag.String("sf2", "", "Optional path to .sf2 SoundFont")
	midiFlag := flag.String("midi", "", "Optional path to .mid song")
	nullFlag := flag.Bool("null", false, "Use headless null timer audio backend")
	flag.Parse()

	m, err := newSequencerDemo(*sf2Flag, *midiFlag, *nullFlag)
	if err != nil {
		fmt.Fprintf(os.Stderr, "sequencer: %v\n", err)
		os.Exit(1)
	}
	if err := audiokit.Run("ntaudio-sequencer", m); err != nil {
		fmt.Fprintf(os.Stderr, "sequencer: %v\n", err)
		os.Exit(1)
	}
}

func (m *sequencerDemo) Close() error {
	return m.host.Close()
}

func (m *sequencerDemo) ActionContext() (string, []key.Binding) {
	return "sequencer", []key.Binding{
		audiokit.Bind(" ", "space", "play/stop"),
		audiokit.Bind("[", "[", "slower"),
		audiokit.Bind("]", "]", "faster"),
		audiokit.Bind("1", "1", "1.0x"),
		audiokit.Bind(",", ",", "-2s"),
		audiokit.Bind(".", ".", "+2s"),
		audiokit.Bind("l", "l", "loop region"),
		audiokit.Bind("p", "p", "preset"),
	}
}

func seqTick() tea.Cmd {
	return tea.Tick(time.Second/30, func(t time.Time) tea.Msg {
		return seqTickMsg(t)
	})
}

func (m *sequencerDemo) Init() tea.Cmd {
	return seqTick()
}

func (m *sequencerDemo) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
	case seqTickMsg:
		cs := m.host.Clock().Snapshot()
		m.tap.Step(cs.AudibleFrame, cs.SampleRate)
		return m, seqTick()
	case tea.KeyPressMsg:
		tr := m.sq.Transport().Snapshot()
		cs := m.host.Clock().Snapshot()
		pos := tr.PositionAtFrame(cs.AudibleFrame)
		switch msg.String() {
		case "q", "ctrl+c":
			return m, tea.Quit
		case " ", "space":
			if tr.Playing {
				m.sq.Stop()
				m.statusLine = "Stopped — lookahead notes parked for replay on resume"
			} else {
				m.sq.Play()
				m.statusLine = "Playing — controller/pedal state chased on resume"
			}
		case "[":
			next := ntaudio.ClampRate(tr.Rate - 0.25)
			m.sq.SetRate(next)
			m.statusLine = fmt.Sprintf("Playback rate → %.3fx", next)
		case "]":
			next := ntaudio.ClampRate(tr.Rate + 0.25)
			m.sq.SetRate(next)
			m.statusLine = fmt.Sprintf("Playback rate → %.2fx", next)
		case "1":
			m.sq.SetRate(1.0)
			m.statusLine = "Playback rate reset → 1.00x"
		case ",", "left", "h":
			target := max(time.Duration(0), pos-2*time.Second)
			m.sq.Seek(target)
			m.statusLine = fmt.Sprintf("Sought → %s", audiokit.FormatDuration(target))
		case ".", "right", "k":
			target := min(m.songDur, pos+2*time.Second)
			m.sq.Seek(target)
			m.statusLine = fmt.Sprintf("Sought → %s", audiokit.FormatDuration(target))
		case "0":
			m.sq.Seek(0)
			m.statusLine = "Rewound → 00:00.00"
		case "l":
			m.shortLoop = !m.shortLoop
			if m.shortLoop && m.songDur >= 6*time.Second {
				m.sq.SetLoop(2*time.Second, 6*time.Second, true)
				m.statusLine = "Tight loop region [00:02.00 .. 00:06.00) enabled (cached chase)"
			} else {
				m.sq.SetLoop(0, m.songDur, true)
				m.statusLine = "Full-song loop enabled"
			}
		case "p":
			m.presetIdx = (m.presetIdx + 1) % len(m.presets)
			pr := m.presets[m.presetIdx]
			m.liveRing.TryPush(ntaudio.ProgramEvent(0, 0, 0, pr.prog))
			m.statusLine = fmt.Sprintf("Switched preset → %s (GM #%d)", pr.name, pr.prog)
		case "r":
			m.renderer.ResetSession()
			m.resets++
			m.statusLine = fmt.Sprintf("Session reset #%d — frame domain rebased to 0 seamlessly", m.resets)
		}
	}
	return m, nil
}

func (m *sequencerDemo) View() tea.View {
	cs := m.host.Clock().Snapshot()
	tr := m.sq.Transport().Snapshot()
	st := tr.StateAtFrame(cs.AudibleFrame)
	pos := st.Position
	aheadPos := tr.PositionAtFrame(m.sq.LastEmittedFrame())
	pL, pR, rL, rR := m.metered.Levels()
	vis := m.tap.State()
	metrics := m.tap.Metrics()

	barW := min(max(m.width-28, 24), 56)
	audIdx, emitIdx := 0, 0
	if m.songDur > 0 {
		audIdx = int(math.Round(float64(pos) / float64(m.songDur) * float64(barW)))
		emitIdx = int(math.Round(float64(aheadPos) / float64(m.songDur) * float64(barW)))
	}
	audIdx = min(max(audIdx, 0), barW)
	emitIdx = min(max(emitIdx, 0), barW)

	var tl strings.Builder
	for i := 0; i < barW; i++ {
		switch {
		case i < audIdx:
			tl.WriteString(audiokit.AccentStyle.Render("█"))
		case i >= audIdx && i < emitIdx && tr.Playing:
			tl.WriteString(audiokit.CyanStyle.Render("▒"))
		default:
			tl.WriteString(audiokit.MutedStyle.Render("─"))
		}
	}

	stateBadge := audiokit.WarnStyle.Render("PAUSED ")
	if tr.Playing {
		stateBadge = audiokit.AccentStyle.Render("PLAYING")
	}
	pedalBadge := audiokit.MutedStyle.Render("CC64: up  ")
	if vis.SustainCC64 >= 64 {
		pedalBadge = audiokit.CyanStyle.Render(fmt.Sprintf("CC64: %3d ", vis.SustainCC64))
	}

	var b strings.Builder
	b.WriteString(audiokit.TitleStyle.Render("01 / SEQUENCER & TRANSPORT") + "  " +
		audiokit.MutedStyle.Render(m.sfName+" · "+m.host.BackendLabel()+" · "+m.host.StateLabel()) + "\n\n")

	fmt.Fprintf(&b, "  %s  %s / %s   Rate: %s   Preset: %s\n",
		stateBadge,
		audiokit.TitleStyle.Render(audiokit.FormatDuration(pos)),
		audiokit.FormatDuration(m.songDur),
		audiokit.AccentStyle.Render(fmt.Sprintf("%.3fx", ntaudio.StoredTransportRate(tr.Rate))),
		audiokit.CyanStyle.Render(m.presets[m.presetIdx].name),
	)
	fmt.Fprintf(&b, "  Timeline [%s]  %s=audible %s=lookahead\n\n",
		tl.String(),
		audiokit.AccentStyle.Render("█"),
		audiokit.CyanStyle.Render("▒"),
	)

	b.WriteString(audiokit.PanelStyle.Render(
		audiokit.MutedStyle.Render("Audible Visual Tap (scene.SongTap @ Clock.AudibleNow):")+"   "+pedalBadge+"\n"+
			audiokit.RenderPianoStrip(vis.KeyVelocity),
	) + "\n\n")

	meterW := min(max(m.width-34, 18), 44)
	b.WriteString("  " + audiokit.RenderMeterBar("Out L", pL, rL, meterW) + "\n")
	b.WriteString("  " + audiokit.RenderMeterBar("Out R", pR, rR, meterW) + "\n\n")

	fmt.Fprintf(&b, "  %s  SessionEpoch=%d  SeekEpoch=%d  LoopPass=%d  Ahead=%.1fms  Underruns=%d  MaxSyncΔ=%.2fms\n",
		audiokit.MutedStyle.Render("Telemetry:"),
		m.sq.SessionEpoch(),
		st.Segment.SeekEpoch,
		st.LoopPass,
		m.host.TargetAheadMs(),
		cs.Underruns,
		float64(metrics.MaxSyncDelta)/float64(time.Millisecond),
	)
	fmt.Fprintf(&b, "  %s\n", audiokit.AccentStyle.Render("▸ "+m.statusLine))
	b.WriteString(audiokit.MutedStyle.Render("  Keys: [space] play/stop · [/] rate · [1] 1.0x · [,/·] seek ±2s · [0] rewind · [l] loop · [p] preset · [r] reset session · [q] quit"))

	v := tea.NewView(b.String())
	v.AltScreen = true
	return v
}
