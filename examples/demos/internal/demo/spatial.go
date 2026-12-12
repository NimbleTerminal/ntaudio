// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package demo

import (
	"bytes"
	"flag"
	"fmt"
	"math"
	"os"
	"strings"
	"time"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"gitlab.com/gomidi/midi/v2/smf"
	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/engine"
	"nimbleterminal.dev/ntaudio/engine/spatial"
	"nimbleterminal.dev/ntaudio/examples/demos/internal/audiokit"
	"nimbleterminal.dev/ntaudio/inst/sf2"
	"nimbleterminal.dev/ntaudio/midi"
	"nimbleterminal.dev/ntaudio/scene"
	"nimbleterminal.dev/ntaudio/seq"
)

type spatialTickMsg time.Time

type stemVoice struct {
	name    string
	glyph   string
	target  ntaudio.TargetID
	emitter *scene.AudioEmitter
	meter   *engine.AtomicMeter
	muted   bool
	baseRad float64
	phase   float64
	speed   float64
}

type spatialDemo struct {
	host       *audiokit.Host
	eng        *engine.Engine
	metered    *audiokit.MeteredRenderer
	coord      *scene.Coordinator
	stems      [3]*stemVoice
	orbiting   bool
	orbPhase   float64
	yawDeg     float64
	listenerY  float64
	lastTick   time.Time
	width      int
	height     int
	statusLine string
}

func buildStemSMF(program uint8, notes []uint8, stepTicks uint32, vel uint8) (*midi.File, error) {
	s := smf.New()
	s.TimeFormat = smf.MetricTicks(480)
	var tr smf.Track
	tr.Add(0, smf.MetaTempo(120.0))
	tr.Add(0, smf.Message{0xC0, program})
	for _, n := range notes {
		tr.Add(0, smf.Message{0x90, n, vel})
		tr.Add(stepTicks-20, smf.Message{0x90, n, 0})
		tr.Add(20, smf.Message{0xB0, 1, 64})
	}
	tr.Close(0)
	_ = s.Add(tr)
	var buf bytes.Buffer
	_, _ = s.WriteTo(&buf)
	return midi.Parse(buf.Bytes())
}

func newSpatialDemo(sf2Path string, nullBackend bool) (*spatialDemo, error) {
	font, _, _, err := audiokit.LoadPreferredSoundFont(sf2Path)
	if err != nil {
		return nil, err
	}

	s0, err := buildStemSMF(0, []uint8{36, 36, 43, 45, 41, 41, 43, 47}, 480, 108)
	if err != nil {
		return nil, err
	}
	s1, err := buildStemSMF(4, []uint8{64, 67, 71, 74, 72, 69, 64, 67, 65, 69, 72, 76, 74, 71, 67, 62}, 240, 92)
	if err != nil {
		return nil, err
	}
	s2, err := buildStemSMF(88, []uint8{60, 57, 53, 55}, 960, 84)
	if err != nil {
		return nil, err
	}
	stemSongs := [3]*midi.File{s0, s1, s2}

	eng := engine.New(engine.Config{SampleRate: ntaudio.SampleRate})
	gb := engine.NewGraphBuilder(engine.DefaultMaxBlockFrames)
	coord := scene.NewCoordinator(scene.CoordinatorConfig{})
	eng.AttachProducer(coord.Events())

	specs := [3]struct {
		name  string
		glyph string
		rad   float64
		phase float64
		speed float64
	}{
		{"Bass Pulse", "B", 2.6, 0.0, 0.55},
		{"Rhodes Arp", "R", 3.4, 2.1, -0.85},
		{"Choir Pad", "P", 4.0, 4.2, 0.35},
	}

	var stems [3]*stemVoice
	for i := range 3 {
		sy, err := sf2.NewSynth(font, sf2.SynthConfig{
			SampleRate:            ntaudio.SampleRate,
			MaxPolyphony:          64,
			EnableReverbAndChorus: false,
		})
		if err != nil {
			return nil, err
		}
		sq := seq.New(stemSongs[i], seq.Config{SampleRate: ntaudio.SampleRate, LookaheadFrames: 4800})
		sq.SetLoop(0, stemSongs[i].Duration(), true)
		sq.Play()

		instTarget := ntaudio.TargetID(10 + i)
		emitTarget := ntaudio.TargetID(20 + i)
		streamID := ntaudio.StreamID(1 + i)
		src := engine.NewInstrumentSource(instTarget, sy, sq)

		pos := [3]float64{
			specs[i].rad * math.Cos(specs[i].phase),
			specs[i].rad * math.Sin(specs[i].phase),
			0,
		}
		meter := &engine.AtomicMeter{}
		gb.AddEmitter(emitTarget, streamID, src, 0, spatial.EmitterParams{
			Pos:     [3]float32{float32(pos[0]), float32(pos[1]), 0},
			Gain:    0.9,
			RefDist: 1.5,
			MaxDist: 25.0,
			Rolloff: 1.0,
		}, meter)

		em := scene.NewAudioEmitter(specs[i].name, emitTarget, streamID, pos)
		em.RefDist = 1.5
		em.MaxDist = 25.0
		em.Gain = 0.9
		coord.AddEmitter(em)

		stems[i] = &stemVoice{
			name:    specs[i].name,
			glyph:   specs[i].glyph,
			target:  emitTarget,
			emitter: em,
			meter:   meter,
			baseRad: specs[i].rad,
			phase:   specs[i].phase,
			speed:   specs[i].speed,
		}
	}
	eng.SwapGraph(gb.Build())

	metered := audiokit.NewMeteredRenderer(eng)
	host := audiokit.NewHost(nullBackend)
	if err := host.Start(metered); err != nil {
		return nil, err
	}
	coord.SetClock(host.Clock())

	m := &spatialDemo{
		host:       host,
		eng:        eng,
		metered:    metered,
		coord:      coord,
		stems:      stems,
		orbiting:   true,
		lastTick:   time.Now(),
		width:      92,
		height:     28,
		statusLine: "Three 3D emitters orbiting in ENU space (+X east, +Y north, +Z up)",
	}
	m.syncListener()
	return m, nil
}

func SpatialMain() {
	sf2Flag := flag.String("sf2", "", "Optional path to .sf2 SoundFont")
	nullFlag := flag.Bool("null", false, "Use headless null timer audio backend")
	flag.Parse()

	m, err := newSpatialDemo(*sf2Flag, *nullFlag)
	if err != nil {
		fmt.Fprintf(os.Stderr, "spatial: %v\n", err)
		os.Exit(1)
	}
	if err := audiokit.Run("ntaudio-spatial", m); err != nil {
		fmt.Fprintf(os.Stderr, "spatial: %v\n", err)
		os.Exit(1)
	}
}

func (m *spatialDemo) Close() error {
	return m.host.Close()
}

func (m *spatialDemo) ActionContext() (string, []key.Binding) {
	return "spatial", []key.Binding{
		audiokit.Bind(" ", "space", "orbit"),
		audiokit.Bind("j", "j", "turn L"),
		audiokit.Bind("k", "k", "turn R"),
		audiokit.Bind("w", "w", "step fwd"),
		audiokit.Bind("s", "s", "step back"),
		audiokit.Bind("1", "1", "bass"),
		audiokit.Bind("2", "2", "rhodes"),
		audiokit.Bind("3", "3", "pad"),
		audiokit.Bind("c", "c", "center"),
	}
}

func (m *spatialDemo) syncListener() {
	rad := m.yawDeg * math.Pi / 180.0
	// Yaw=0 faces +Y (north); positive yaw turns clockwise toward +X (east):
	fwd := [3]float32{float32(math.Sin(rad)), float32(math.Cos(rad)), 0}
	right := [3]float32{float32(math.Cos(rad)), float32(-math.Sin(rad)), 0}
	m.coord.SetListenerPose(scene.CameraPose{
		WorldEye: [3]float64{0, m.listenerY, 0},
		Right:    right,
		Forward:  fwd,
		Up:       [3]float32{0, 0, 1},
	})
}

func spatialTick() tea.Cmd {
	return tea.Tick(time.Second/30, func(t time.Time) tea.Msg {
		return spatialTickMsg(t)
	})
}

func (m *spatialDemo) Init() tea.Cmd {
	return spatialTick()
}

func (m *spatialDemo) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
	case spatialTickMsg:
		now := time.Time(msg)
		dt := now.Sub(m.lastTick).Seconds()
		m.lastTick = now
		if dt > 0 && dt < 0.25 && m.orbiting {
			m.orbPhase += dt
			for _, st := range m.stems {
				ang := st.phase + m.orbPhase*st.speed
				pos := [3]float64{
					st.baseRad * math.Cos(ang),
					st.baseRad * math.Sin(ang),
					0,
				}
				m.coord.SetEmitterWorldPos(st.target, pos)
			}
		}
		m.coord.StepFrame(nil)
		return m, spatialTick()
	case tea.KeyPressMsg:
		switch msg.String() {
		case "q", "ctrl+c":
			return m, tea.Quit
		case " ", "space":
			m.orbiting = !m.orbiting
			if m.orbiting {
				m.statusLine = "Emitter orbit resumed"
			} else {
				m.statusLine = "Emitters frozen — rotate head (j/k) to sweep stereo pan"
			}
		case "j", "left":
			m.yawDeg = math.Mod(m.yawDeg-15+360, 360)
			m.syncListener()
			m.statusLine = fmt.Sprintf("Listener head yaw → %.0f°", m.yawDeg)
		case "k", "right":
			m.yawDeg = math.Mod(m.yawDeg+15, 360)
			m.syncListener()
			m.statusLine = fmt.Sprintf("Listener head yaw → %.0f°", m.yawDeg)
		case "w", "up":
			m.listenerY = min(4.5, m.listenerY+0.5)
			m.syncListener()
			m.statusLine = fmt.Sprintf("Listener position → (0.0, %+.1f m)", m.listenerY)
		case "s", "down":
			m.listenerY = max(-4.5, m.listenerY-0.5)
			m.syncListener()
			m.statusLine = fmt.Sprintf("Listener position → (0.0, %+.1f m)", m.listenerY)
		case "c":
			m.yawDeg = 0
			m.listenerY = 0
			m.syncListener()
			m.statusLine = "Listener re-centered at origin facing +Y (north)"
		case "1", "2", "3":
			idx := int(msg.String()[0] - '1')
			st := m.stems[idx]
			st.muted = !st.muted
			gain := float32(0.9)
			if st.muted {
				gain = 0
			}
			m.coord.SetEmitterGain(st.target, gain)
			state := "active"
			if st.muted {
				state = "muted"
			}
			m.statusLine = fmt.Sprintf("%s (%s) %s", st.name, st.glyph, state)
		}
	}
	return m, nil
}

func (m *spatialDemo) renderRoomRadar() string {
	const cols = 33
	const rows = 13
	const span = 5.2 // meters [-5.2 .. +5.2]

	grid := make([][]string, rows)
	for r := range rows {
		grid[r] = make([]string, cols)
		for c := range cols {
			if r == rows/2 && c == cols/2 {
				grid[r][c] = audiokit.MutedStyle.Render("+")
			} else {
				grid[r][c] = audiokit.MutedStyle.Render("·")
			}
		}
	}

	toCell := func(x, y float64) (int, int) {
		c := int(math.Round((x/span*0.5 + 0.5) * float64(cols-1)))
		r := int(math.Round((0.5 - y/span*0.5) * float64(rows-1)))
		return min(max(r, 0), rows-1), min(max(c, 0), cols-1)
	}

	for _, st := range m.stems {
		r, c := toCell(st.emitter.WorldPos[0], st.emitter.WorldPos[1])
		if st.muted {
			grid[r][c] = audiokit.MutedStyle.Render(strings.ToLower(st.glyph))
		} else {
			grid[r][c] = audiokit.CyanStyle.Render(st.glyph)
		}
	}

	lr, lc := toCell(0, m.listenerY)
	arrows := []string{"▲", "◥", "▶", "◢", "▼", "◣", "◀", "◤"}
	dirIdx := int(math.Round(m.yawDeg/45.0)) % 8
	grid[lr][lc] = audiokit.AccentStyle.Render(arrows[dirIdx])

	var b strings.Builder
	for r := range rows {
		b.WriteString(strings.Join(grid[r], ""))
		if r+1 < rows {
			b.WriteByte('\n')
		}
	}
	return b.String()
}

func (m *spatialDemo) View() tea.View {
	pL, pR, rL, rR := m.metered.Levels()
	cs := m.host.Clock().Snapshot()
	radar := audiokit.PanelStyle.Render(m.renderRoomRadar())

	var stemInfo strings.Builder
	stemInfo.WriteString(audiokit.TitleStyle.Render("Emitters (ENU World → Listener Space)") + "\n\n")
	rad := m.yawDeg * math.Pi / 180.0
	rightX, rightY := math.Cos(rad), -math.Sin(rad)
	fwdX, fwdY := math.Sin(rad), math.Cos(rad)

	for i, st := range m.stems {
		dx := st.emitter.WorldPos[0]
		dy := st.emitter.WorldPos[1] - m.listenerY
		dist := math.Hypot(dx, dy)
		localX := dx*rightX + dy*rightY
		localY := dx*fwdX + dy*fwdY
		az := math.Atan2(localX, localY) * 180.0 / math.Pi
		snap := st.meter.Snapshot()
		status := audiokit.AccentStyle.Render("ON ")
		if st.muted {
			status = audiokit.WarnStyle.Render("MUT")
		}
		fmt.Fprintf(&stemInfo, "[%d] %s %s %-11s dist=%4.1fm  az=%+4.0f°  %s\n",
			i+1,
			audiokit.CyanStyle.Render(st.glyph),
			status,
			st.name,
			dist,
			az,
			audiokit.MutedStyle.Render(audiokit.FormatDB(max(snap.PeakL, snap.PeakR))),
		)
	}
	fmt.Fprintf(&stemInfo, "\nListener: pos=(0.0, %+.1fm)  yaw=%.0f°\n", m.listenerY, m.yawDeg)
	fmt.Fprintf(&stemInfo, "Backend:  %s · %s\n", m.host.BackendLabel(), m.host.StateLabel())
	fmt.Fprintf(&stemInfo, "Pump:     ahead=%.1fms  underruns=%d", m.host.TargetAheadMs(), cs.Underruns)

	var b strings.Builder
	b.WriteString(audiokit.TitleStyle.Render("02 / SPATIAL MIXER & NT3D") + "  " +
		audiokit.MutedStyle.Render("Equal-power azimuth + inverse-distance 3D panning") + "\n\n")

	radarLines := strings.Split(radar, "\n")
	infoLines := strings.Split(stemInfo.String(), "\n")
	maxLines := max(len(radarLines), len(infoLines))
	for i := 0; i < maxLines; i++ {
		leftCol := strings.Repeat(" ", 37)
		if i < len(radarLines) {
			leftCol = radarLines[i]
		}
		rightCol := ""
		if i < len(infoLines) {
			rightCol = infoLines[i]
		}
		fmt.Fprintf(&b, "  %s   %s\n", leftCol, rightCol)
	}

	meterW := min(max(m.width-34, 18), 44)
	b.WriteString("\n  " + audiokit.RenderMeterBar("Master L", pL, rL, meterW) + "\n")
	b.WriteString("  " + audiokit.RenderMeterBar("Master R", pR, rR, meterW) + "\n\n")
	fmt.Fprintf(&b, "  %s\n", audiokit.AccentStyle.Render("▸ "+m.statusLine))
	b.WriteString(audiokit.MutedStyle.Render("  Keys: [space] orbit · [j/k] turn head ±15° · [w/s] walk · [1/2/3] mute emitter · [c] center · [q] quit"))

	v := tea.NewView(b.String())
	v.AltScreen = true
	return v
}
