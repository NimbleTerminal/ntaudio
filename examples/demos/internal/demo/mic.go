// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package demo

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"math"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/engine"
	"nimbleterminal.dev/ntaudio/engine/spatial"
	"nimbleterminal.dev/ntaudio/examples/demos/internal/audiokit"
	"nimbleterminal.dev/ntaudio/input"
	"nimbleterminal.dev/ntaudio/internal/ring"
	"nimbleterminal.dev/ntaudio/source/pcm"
)

const (
	micSourceTarget  ntaudio.TargetID = 41
	micChannelTarget ntaudio.TargetID = 42
	micEmitterTarget ntaudio.TargetID = 43
	micMasterTarget  ntaudio.TargetID = 99
)

type micTickMsg time.Time

type micOpenedMsg struct {
	opGen  uint64
	stream input.Stream
	live   bool
	err    error
}

type micResumedMsg struct {
	opGen uint64
	err   error
}

type micDevicesMsg struct {
	devices []input.DeviceInfo
	err     error
}

type micDemo struct {
	host         *audiokit.Host
	headlessNull bool
	eng          *engine.Engine
	metered      *audiokit.MeteredRenderer
	ctrlRing     *ring.SPSC[ntaudio.Event]
	pcmSrc       *pcm.Source
	pcmNode      *engine.PCMSourceNode
	masterMeter  *engine.AtomicMeter

	stream       input.Stream
	pipe         *input.Pipe
	liveHardware bool
	synthSig     input.SynthSignal
	spatialMode  bool
	orbitAngle   float64
	monitoring   bool
	monitorGain  float32
	echoCancel   bool
	devices      []input.DeviceInfo
	opening      bool
	opGen        uint64
	reqCancel    context.CancelFunc

	scopeScratch []float32
	width        int
	height       int
	statusLine   string
	closedOnce   atomic.Bool
}

func buildMicGraph(
	spatialOrbit bool,
	azimuthRad float64,
	pcmNode *engine.PCMSourceNode,
	monGain float32,
	masterMeter *engine.AtomicMeter,
) *engine.Graph {
	gb := engine.NewGraphBuilder(engine.DefaultMaxBlockFrames)
	gb.SetMaster(micMasterTarget, 1.0, masterMeter)
	if spatialOrbit {
		em := spatial.DefaultEmitterParams()
		em.Pos = [3]float32{
			float32(2.2 * math.Sin(azimuthRad)),
			float32(2.2 * math.Cos(azimuthRad)),
			0.15,
		}
		em.Gain = monGain
		gb.AddEmitter(micEmitterTarget, 1, pcmNode, 0, em, nil)
	} else {
		gb.AddChannel(micChannelTarget, pcmNode, 0, monGain, 0.0, nil)
	}
	return gb.Build()
}

func newMicDemo(headlessNull bool) (*micDemo, error) {
	pcmSrc, err := pcm.New(pcm.Config{
		SampleRate:     ntaudio.SampleRate,
		Channels:       1,
		EngineRate:     ntaudio.SampleRate,
		JitterBuffer:   25 * time.Millisecond,
		BufferCapacity: 600 * time.Millisecond,
	})
	if err != nil {
		return nil, err
	}
	pcmNode := engine.NewPCMSourceNode(micSourceTarget, pcmSrc)

	synthSt, err := input.OpenSynthetic(input.Config{
		SampleRate:   ntaudio.SampleRate,
		Channels:     1,
		PeriodFrames: 256,
	}, input.SynthVoiceFormant)
	if err != nil {
		_ = pcmSrc.Close()
		return nil, err
	}

	pipe, err := input.PipeToPCM(synthSt, pcmSrc)
	if err != nil {
		_ = synthSt.Close()
		_ = pcmSrc.Close()
		return nil, err
	}

	masterMeter := &engine.AtomicMeter{}
	ctrlRing := ring.New[ntaudio.Event](256)
	eng := engine.New(engine.Config{SampleRate: ntaudio.SampleRate})
	eng.AttachProducer(ctrlRing)
	monGain := float32(0.80)
	eng.SwapGraph(buildMicGraph(false, 0, pcmNode, monGain, masterMeter))

	metered := audiokit.NewMeteredRenderer(eng)
	host := audiokit.NewHost(headlessNull)
	if err := host.Start(metered); err != nil {
		_ = pipe.Close()
		_ = synthSt.Close()
		_ = pcmSrc.Close()
		return nil, err
	}

	return &micDemo{
		host:         host,
		headlessNull: headlessNull,
		eng:          eng,
		metered:      metered,
		ctrlRing:     ctrlRing,
		pcmSrc:       pcmSrc,
		pcmNode:      pcmNode,
		masterMeter:  masterMeter,
		stream:       synthSt,
		pipe:         pipe,
		synthSig:     input.SynthVoiceFormant,
		monitoring:   true,
		monitorGain:  monGain,
		scopeScratch: make([]float32, 64),
		width:        96,
		height:       28,
		statusLine:   "Synthetic formant active (zero permission prompts) — press [c] for live microphone",
	}, nil
}

func (m *micDemo) effectiveMonitorGain() float32 {
	if !m.monitoring {
		return 0
	}
	return m.monitorGain
}

func (m *micDemo) syncMonitorGraph() {
	g := buildMicGraph(m.spatialMode, m.orbitAngle, m.pcmNode, m.effectiveMonitorGain(), m.masterMeter)
	m.eng.SwapGraph(g)
}

func (m *micDemo) installStream(next input.Stream, isLive bool) error {
	pcmRate := next.SampleRate()
	if pcmRate < input.MinSampleRate {
		pcmRate = ntaudio.SampleRate
	} else if pcmRate > pcm.DefaultMaxSampleRate {
		pcmRate = pcm.DefaultMaxSampleRate
	}
	newPCM, err := pcm.New(pcm.Config{
		SampleRate:     pcmRate,
		Channels:       next.Channels(),
		EngineRate:     ntaudio.SampleRate,
		JitterBuffer:   25 * time.Millisecond,
		BufferCapacity: 600 * time.Millisecond,
	})
	if err != nil {
		_ = next.Close()
		return err
	}
	newNode := engine.NewPCMSourceNode(micSourceTarget, newPCM)
	newPipe, err := input.PipeToPCM(next, newPCM)
	if err != nil {
		_ = newPCM.Close()
		_ = next.Close()
		return err
	}

	oldPipe := m.pipe
	oldStream := m.stream
	oldPCM := m.pcmSrc

	m.stream = next
	m.pipe = newPipe
	m.pcmSrc = newPCM
	m.pcmNode = newNode
	m.liveHardware = isLive

	// Default live hardware mic to monitor-muted initially so laptop speakers
	// never squeal with acoustic feedback until the user presses [m]:
	if isLive && !m.headlessNull {
		m.monitoring = false
	} else if !isLive {
		m.monitoring = true
	}
	m.syncMonitorGraph()

	if oldPipe != nil {
		_ = oldPipe.Close()
	}
	if oldStream != nil {
		_ = oldStream.Close()
	}
	if oldPCM != nil {
		_ = oldPCM.Close()
	}
	return nil
}

func (m *micDemo) Close() error {
	if m.closedOnce.Swap(true) {
		return nil
	}
	if m.reqCancel != nil {
		m.reqCancel()
		m.reqCancel = nil
	}
	if m.pipe != nil {
		_ = m.pipe.Close()
	}
	if m.stream != nil {
		_ = m.stream.Close()
	}
	if m.pcmSrc != nil {
		_ = m.pcmSrc.Close()
	}
	if m.host != nil {
		return m.host.Close()
	}
	return nil
}

func (m *micDemo) ActionContext() (string, []key.Binding) {
	srcDesc := "live mic"
	if m.liveHardware {
		srcDesc = "synth source"
	}
	pauseDesc := "pause mic"
	if m.stream != nil {
		if st := m.stream.State(); st == input.StatePaused || st == input.StateLost {
			pauseDesc = "resume mic"
		}
	}
	monDesc := "monitor on"
	if m.monitoring {
		monDesc = "mute monitor"
	}
	return "mic", []key.Binding{
		audiokit.Bind("c", "c", srcDesc),
		audiokit.Bind("p", "p", pauseDesc),
		audiokit.Bind("m", "m", monDesc),
		audiokit.Bind("o", "o", "3D orbit"),
		audiokit.Bind("s", "s", "synth wave"),
		audiokit.Bind("e", "e", "echo cancel"),
		audiokit.Bind("-", "-", "gain -"),
		audiokit.Bind("=", "=", "gain +"),
		audiokit.Bind("q", "q", "quit"),
	}
}

func micTickCmd() tea.Cmd {
	return tea.Tick(45*time.Millisecond, func(t time.Time) tea.Msg {
		return micTickMsg(t)
	})
}

func enumerateMicsCmd(headlessNull bool) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		devs, err := audiokit.ListMicrophones(ctx, headlessNull)
		return micDevicesMsg{devices: devs, err: err}
	}
}

func openHardwareMicCmd(ctx context.Context, opGen uint64, echoCancel, headlessNull bool, closedFlag *atomic.Bool) tea.Cmd {
	return func() tea.Msg {
		st, err := audiokit.OpenLiveMicrophone(ctx, input.Config{
			SampleRate:       ntaudio.SampleRate,
			Channels:         1,
			PeriodFrames:     256,
			EchoCancellation: echoCancel,
		}, headlessNull)
		if err == nil && st != nil && closedFlag.Load() {
			_ = st.Close()
			return micOpenedMsg{opGen: opGen, err: input.ErrStreamClosed}
		}
		return micOpenedMsg{opGen: opGen, stream: st, live: true, err: err}
	}
}

func (m *micDemo) Init() tea.Cmd {
	return tea.Batch(micTickCmd(), enumerateMicsCmd(m.headlessNull))
}

func (m *micDemo) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height

	case micDevicesMsg:
		if msg.err == nil {
			m.devices = msg.devices
		}

	case micOpenedMsg:
		if msg.opGen != m.opGen || m.closedOnce.Load() {
			if msg.err == nil && msg.stream != nil {
				_ = msg.stream.Close()
			}
			return m, nil
		}
		m.opening = false
		if m.reqCancel != nil {
			m.reqCancel()
			m.reqCancel = nil
		}
		if msg.err != nil {
			switch {
			case errors.Is(msg.err, context.Canceled):
				m.statusLine = "Cancelled microphone request — staying on synthetic source"
			case errors.Is(msg.err, input.ErrPermissionDenied):
				m.statusLine = "Microphone permission denied — staying on synthetic source"
			case errors.Is(msg.err, input.ErrInsecureContext):
				m.statusLine = "Live mic requires HTTPS or localhost — staying on synthetic source"
			case errors.Is(msg.err, input.ErrNoDevice):
				m.statusLine = "No microphone hardware detected — staying on synthetic source"
			default:
				m.statusLine = fmt.Sprintf("Live mic unavailable (%v) — staying on synthetic source", msg.err)
			}
			return m, nil
		}
		if err := m.installStream(msg.stream, msg.live); err != nil {
			m.statusLine = fmt.Sprintf("Failed to attach stream: %v", err)
			return m, nil
		}
		monNote := "monitor muted to prevent feedback ([m] to hear)"
		if m.monitoring {
			monNote = "monitor active"
		}
		m.statusLine = fmt.Sprintf("Live microphone %q (%d Hz) — %s", m.stream.DeviceName(), m.stream.SampleRate(), monNote)
		return m, enumerateMicsCmd(m.headlessNull)

	case micResumedMsg:
		if msg.opGen != m.opGen || m.closedOnce.Load() {
			if msg.err == nil && m.liveHardware && m.stream != nil {
				if m.closedOnce.Load() {
					_ = m.stream.Close()
				} else {
					_ = m.stream.Pause()
				}
			}
			return m, nil
		}
		m.opening = false
		if m.reqCancel != nil {
			m.reqCancel()
			m.reqCancel = nil
		}
		if msg.err != nil {
			m.statusLine = fmt.Sprintf("Microphone resume failed (%v) — press [c] for synthetic source", msg.err)
			return m, nil
		}
		if m.stream != nil {
			m.statusLine = fmt.Sprintf("Resumed live microphone %q (%d Hz)", m.stream.DeviceName(), m.stream.SampleRate())
		}
		return m, nil

	case micTickMsg:
		if m.spatialMode && m.stream != nil && m.stream.State() == input.StateLive {
			m.orbitAngle += 0.055
			if m.orbitAngle > 2*math.Pi {
				m.orbitAngle -= 2 * math.Pi
			}
			x := float32(2.2 * math.Sin(m.orbitAngle))
			y := float32(2.2 * math.Cos(m.orbitAngle))
			_ = m.ctrlRing.TryPush(ntaudio.ParamEvent(0, micEmitterTarget, ntaudio.ParamPosX, x))
			_ = m.ctrlRing.TryPush(ntaudio.ParamEvent(0, micEmitterTarget, ntaudio.ParamPosY, y))
		}
		return m, micTickCmd()

	case tea.KeyPressMsg:
		switch msg.String() {
		case "q", "ctrl+c":
			return m, tea.Quit

		case "c":
			if m.opening {
				// Allow cancelling an in-flight permission prompt or hardware resume cleanly:
				m.opGen++
				m.opening = false
				if m.reqCancel != nil {
					m.reqCancel()
					m.reqCancel = nil
				}
				if m.liveHardware && m.stream != nil {
					_ = m.stream.Pause()
				}
				m.statusLine = "Cancelled pending microphone request"
				return m, nil
			}
			if m.liveHardware {
				st, err := input.OpenSynthetic(input.Config{
					SampleRate: ntaudio.SampleRate,
					Channels:   1,
				}, m.synthSig)
				if err == nil {
					_ = m.installStream(st, false)
					m.statusLine = "Switched to synthetic source (hardware microphone released)"
				}
				return m, nil
			}
			m.opGen++
			myGen := m.opGen
			m.opening = true
			if m.reqCancel != nil {
				m.reqCancel()
			}
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			m.reqCancel = cancel
			m.statusLine = "Requesting live microphone capture… (press [c] to cancel)"
			return m, openHardwareMicCmd(ctx, myGen, m.echoCancel, m.headlessNull, &m.closedOnce)

		case "p", "space":
			if m.stream == nil || m.opening {
				return m, nil
			}
			if curSt := m.stream.State(); curSt == input.StatePaused || curSt == input.StateLost {
				if m.liveHardware {
					m.opGen++
					myGen := m.opGen
					m.opening = true
					if m.reqCancel != nil {
						m.reqCancel()
					}
					ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
					m.reqCancel = cancel
					m.statusLine = "Resuming hardware microphone…"
					st := m.stream
					closedFlag := &m.closedOnce
					return m, func() tea.Msg {
						err := st.Resume(ctx)
						if err == nil && closedFlag.Load() {
							_ = st.Close()
							return micResumedMsg{opGen: myGen, err: input.ErrStreamClosed}
						}
						return micResumedMsg{opGen: myGen, err: err}
					}
				}
				_ = m.stream.Resume(context.Background())
				m.statusLine = "Resumed synthetic capture stream"
			} else {
				m.opGen++
				_ = m.stream.Pause()
				if m.liveHardware {
					m.statusLine = "Paused: OS / browser microphone privacy indicator released"
				} else {
					m.statusLine = "Paused synthetic capture stream"
				}
			}

		case "m":
			m.monitoring = !m.monitoring
			m.syncMonitorGraph()
			if m.monitoring {
				m.statusLine = "Speaker/headphone monitor ENABLED (use headphones with live mic)"
			} else {
				m.statusLine = "Speaker/headphone monitor MUTED (capture & meters remain active)"
			}

		case "o":
			m.spatialMode = !m.spatialMode
			m.syncMonitorGraph()
			if m.spatialMode {
				m.statusLine = "Swapped graph -> 3D orbiting ENU spatial emitter"
			} else {
				m.statusLine = "Swapped graph -> center stereo channel strip"
			}

		case "s":
			if m.synthSig == input.SynthVoiceFormant {
				m.synthSig = input.SynthSine440
			} else {
				m.synthSig = input.SynthVoiceFormant
			}
			if !m.liveHardware {
				st, err := input.OpenSynthetic(input.Config{
					SampleRate: ntaudio.SampleRate,
					Channels:   1,
				}, m.synthSig)
				if err == nil {
					_ = m.installStream(st, false)
					m.statusLine = fmt.Sprintf("Synthetic signal -> %s", st.DeviceName())
				}
			} else {
				m.statusLine = "Updated synthetic waveform selection (press [c] to switch)"
			}

		case "e":
			m.echoCancel = !m.echoCancel
			if m.echoCancel {
				m.statusLine = "Echo cancellation hint ON (applies on next live mic open)"
			} else {
				m.statusLine = "Echo cancellation hint OFF (clean musical capture)"
			}

		case "-", "_":
			m.monitorGain = max(0.0, m.monitorGain-0.10)
			m.syncMonitorGraph()
			m.statusLine = fmt.Sprintf("Monitor gain %.0f%%", m.monitorGain*100)

		case "=", "+":
			m.monitorGain = min(1.0, m.monitorGain+0.10)
			m.syncMonitorGraph()
			m.statusLine = fmt.Sprintf("Monitor gain %.0f%%", m.monitorGain*100)
		}
	}
	return m, nil
}

func truncateField(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	if maxRunes == 1 {
		return "…"
	}
	return string(r[:maxRunes-1]) + "…"
}

func renderOscilloscope(samples []float32, width int) string {
	glyphs := []rune{' ', '▁', '▂', '▃', '▄', '▅', '▆', '▇', '█'}
	if width < 16 {
		width = 16
	}
	if len(samples) == 0 {
		return audiokit.MutedStyle.Render(strings.Repeat("·", width)) + "\n" + strings.Repeat(" ", width)
	}
	var top, bot strings.Builder
	step := float64(len(samples)) / float64(width)
	for x := 0; x < width; x++ {
		idx := min(len(samples)-1, int(float64(x)*step))
		v := samples[idx]
		if math.IsNaN(float64(v)) {
			v = 0
		} else if v > 1 {
			v = 1
		} else if v < -1 {
			v = -1
		}
		if v >= 0 {
			lvl := max(0, min(8, int(math.Round(math.Sqrt(float64(v))*8))))
			if lvl == 0 {
				top.WriteString(audiokit.MutedStyle.Render("·"))
			} else {
				top.WriteString(audiokit.CyanStyle.Render(string(glyphs[lvl])))
			}
			// Always emit a plain ASCII space (never ANSI-styled whitespace, which
			// inflates cellbuf.Wrap's byte-based space width calculation).
			bot.WriteByte(' ')
		} else {
			top.WriteString(audiokit.MutedStyle.Render("·"))
			lvl := max(0, min(8, int(math.Round(math.Sqrt(float64(-v))*8))))
			if lvl == 0 {
				bot.WriteByte(' ')
			} else {
				bot.WriteString(audiokit.AccentStyle.Render(string(glyphs[lvl])))
			}
		}
	}
	return top.String() + "\n" + bot.String()
}

func (m *micDemo) View() tea.View {
	innerW := min(max(m.width-6, 68), 92)
	if cap(m.scopeScratch) < innerW {
		m.scopeScratch = make([]float32, innerW)
	}
	scopeSlice := m.scopeScratch[:innerW]
	gotScope := 0
	var forwarded uint64
	if m.pipe != nil {
		gotScope = m.pipe.RecentSamples(scopeSlice)
		forwarded = m.pipe.FramesForwarded()
	}

	var lv input.LevelSnapshot
	devName := "none"
	stateStr := "idle"
	sr := ntaudio.SampleRate
	ch := 1
	if m.stream != nil {
		lv = m.stream.Levels()
		devName = m.stream.DeviceName()
		stateStr = m.stream.State().String()
		sr = m.stream.SampleRate()
		ch = m.stream.Channels()
	}

	modeBadge := audiokit.CyanStyle.Render("SYNTHETIC (ZERO-PROMPT)")
	if m.liveHardware {
		switch stateStr {
		case "paused":
			modeBadge = audiokit.WarnStyle.Render("HARDWARE PAUSED (INDICATOR OFF)")
		case "lost":
			modeBadge = audiokit.WarnStyle.Render("DEVICE LOST ([P] RESUME / [C] SYNTH)")
		case "interrupted":
			modeBadge = audiokit.WarnStyle.Render("HARDWARE INTERRUPTED")
		default:
			modeBadge = audiokit.AccentStyle.Render("LIVE MICROPHONE")
		}
	}

	// PanelStyle has RoundedBorder (2 cols) + Padding(0, 1) (2 cols) = 4 cols of horizontal chrome,
	// so outer Width(panelW) gives an exact inner content wrap width of innerW.
	panelW := innerW + 4
	colW := min(30, max(14, innerW-54))

	routeStr := "Center Stereo Strip"
	if m.spatialMode {
		deg := int(math.Mod(m.orbitAngle*180.0/math.Pi, 360.0))
		routeStr = fmt.Sprintf("3D ENU Orbit (%03d° @ 2.2m)", deg)
	}
	monStr := audiokit.WarnStyle.Render(fmt.Sprintf("%-9s", "MUTED"))
	if m.monitoring {
		monStr = audiokit.AccentStyle.Render(fmt.Sprintf("%-9s", fmt.Sprintf("ON (%.0f%%)", m.monitorGain*100)))
	}

	outPeakL, outPeakR, outRMSL, outRMSR := m.metered.Levels()
	meterW := max(18, innerW-20)

	header := fmt.Sprintf("%s  %s  %s",
		audiokit.TitleStyle.Render("05 / MICROPHONE & INPUT LAB"),
		modeBadge,
		audiokit.MutedStyle.Render("["+m.host.BackendLabel()+"]"),
	)

	metaPanel := audiokit.PanelStyle.Width(panelW).Render(strings.Join([]string{
		fmt.Sprintf("Source: %-*s  State: %-11s  Format: %d Hz / %d ch",
			colW, truncateField(devName, colW), strings.ToUpper(stateStr), sr, ch),
		fmt.Sprintf("Graph:  %-*s  Monitor: %s  Drift: %+.0f ppm",
			colW, truncateField(routeStr, colW), monStr, m.pcmSrc.DriftPPM()),
		fmt.Sprintf("Frames: %-10d  Overruns: %-6d  Inputs: %-2d  EchoCancel: %v",
			forwarded, lv.DroppedFrames, len(m.devices), m.echoCancel),
	}, "\n"))

	scopePanel := audiokit.PanelStyle.Width(panelW).Render(
		audiokit.MutedStyle.Render("Capture Waveform (PipeToPCM lock-free tap)") + "\n" +
			renderOscilloscope(scopeSlice[:gotScope], innerW),
	)

	metersPanel := audiokit.PanelStyle.Width(panelW).Render(strings.Join([]string{
		audiokit.RenderMeterBar("MIC IN ", max(lv.PeakL, lv.PeakR), max(lv.RMSL, lv.RMSR), meterW),
		audiokit.RenderMeterBar("OUT L  ", outPeakL, outRMSL, meterW),
		audiokit.RenderMeterBar("OUT R  ", outPeakR, outRMSR, meterW),
	}, "\n"))

	helpLine := audiokit.MutedStyle.Render(
		"[c] live mic/synth · [p] pause (indicator off) · [m] monitor · [o] 3D orbit · [s] wave · [-/=] gain · [q] quit",
	)
	status := audiokit.AccentStyle.Render("▸ ") + m.statusLine

	body := strings.Join([]string{
		header,
		metaPanel,
		scopePanel,
		metersPanel,
		status,
		helpLine,
	}, "\n")

	v := tea.NewView(body)
	v.AltScreen = true
	return v
}

// MicMain runs the interactive microphone & input lab demo.
func MicMain() {
	nullFlag := flag.Bool("null", false, "Use null audio backend (for headless CI)")
	flag.Parse()

	m, err := newMicDemo(*nullFlag)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ntaudio-mic: %v\n", err)
		os.Exit(1)
	}
	if err := audiokit.Run("ntaudio-mic", m); err != nil {
		fmt.Fprintf(os.Stderr, "ntaudio-mic: %v\n", err)
		os.Exit(1)
	}
}
