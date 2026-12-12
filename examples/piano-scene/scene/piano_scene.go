// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

// Package scene implements the surface-neutral 3D piano acceptance demo scene
// shared across desktop, WebAssembly (browser), and visionOS:
//   - Procedural 88-key 3D piano keyboard (MIDI 21..108) + 3 pedals (CC67/66/64)
//   - Spatial AudioEmitter placed at the piano (0, 3.0, 0) in Z-up ENU space
//   - Mobile AudioListener with orbit/walk camera controls
//   - Audible-time EventTap driving 3D key depression and pedal motion in sync
//     with Clock.AudibleNow() (< 1 display frame error at 60 Hz and 90 Hz)
//   - External OSC control (/transport/*, /emitter/piano/gain, /emitter/piano/pos, /inst/piano/*)
package scene

import (
	"fmt"
	"math"
	"strings"
	"time"

	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/engine"
	"nimbleterminal.dev/ntaudio/engine/spatial"
	"nimbleterminal.dev/ntaudio/inst/sf2"
	"nimbleterminal.dev/ntaudio/midi"
	"nimbleterminal.dev/ntaudio/osc"
	ntscene "nimbleterminal.dev/ntaudio/scene"
	"nimbleterminal.dev/ntaudio/seq"
)

const (
	PianoFirstMIDIKey = 21  // A0
	PianoLastMIDIKey  = 108 // C8
	PianoKeyCount     = 88

	PianoInstTarget    ntaudio.TargetID = 1
	PianoEmitterTarget ntaudio.TargetID = 10
	PianoStreamID      ntaudio.StreamID = 1
)

// KeyGeometry describes the static 3D dimensions and rest position of one of
// the 88 piano keys in piano-local Z-up coordinates (meters).
type KeyGeometry struct {
	MIDIKey  uint8
	IsBlack  bool
	LocalX   float32 // lateral offset along keyboard [-0.61 .. +0.61] m
	Width    float32
	Length   float32
	Height   float32
	MaxAngle float32 // radians of downward key depression at velocity 127
}

// Build88KeyGeometry returns the 88-key geometry table for A0..C8.
func Build88KeyGeometry() [PianoKeyCount]KeyGeometry {
	var out [PianoKeyCount]KeyGeometry
	const whiteSpacing = float32(0.0236) // 23.6 mm standard concert key spacing (52 whites = 1.227 m)
	const halfSpan = float32(51) * whiteSpacing * 0.5

	whiteIdx := 0
	for k := 0; k < PianoKeyCount; k++ {
		midiNote := uint8(PianoFirstMIDIKey + k)
		pc := midiNote % 12
		isBlack := pc == 1 || pc == 3 || pc == 6 || pc == 8 || pc == 10
		if !isBlack {
			x := float32(whiteIdx)*whiteSpacing - halfSpan
			out[k] = KeyGeometry{
				MIDIKey:  midiNote,
				IsBlack:  false,
				LocalX:   x,
				Width:    0.022,
				Length:   0.148,
				Height:   0.022,
				MaxAngle: 0.096, // ~5.5 degrees
			}
			whiteIdx++
		} else {
			// Black key sits midway between the preceding and next white key:
			x := (float32(whiteIdx)-0.5)*whiteSpacing - halfSpan
			out[k] = KeyGeometry{
				MIDIKey:  midiNote,
				IsBlack:  true,
				LocalX:   x,
				Width:    0.013,
				Length:   0.095,
				Height:   0.034,
				MaxAngle: 0.082,
			}
		}
	}
	return out
}

// VisualSnapshot captures the 3D scene and audio state for one display frame.
type VisualSnapshot struct {
	Playing         bool          `json:"playing"`
	PositionSec     float64       `json:"positionSec"`
	DurationSec     float64       `json:"durationSec"`
	AudibleSec      float64       `json:"audibleSec"`
	KeyAnglesRad    [88]float32   `json:"keyAnglesRad"`
	ActiveKeyCount  int           `json:"activeKeyCount"`
	PedalSoft       float32       `json:"pedalSoft"`
	PedalSostenuto  float32       `json:"pedalSostenuto"`
	PedalSustain    float32       `json:"pedalSustain"`
	ListenerPos     [3]float64    `json:"listenerPos"`
	ListenerForward [3]float32    `json:"listenerForward"`
	PianoPos        [3]float64    `json:"pianoPos"`
	EmitterGain     float32       `json:"emitterGain"`
	PeakL           float32       `json:"peakL"`
	PeakR           float32       `json:"peakR"`
	RMSL            float32       `json:"rmsL"`
	RMSR            float32       `json:"rmsR"`
	EventsSynced    uint64        `json:"eventsSynced"`
	MaxSyncErrorMs  float64       `json:"maxSyncErrorMs"`
	MaxSyncDelta    time.Duration `json:"-"`
}

// Config configures a PianoScene Session.
type Config struct {
	Song            *midi.File
	Font            *sf2.SoundFont
	MaxPolyphony    int
	ExternalSpatial bool // true on Apple visionOS .systemSpatialized mode
	InitialPianoPos [3]float64
}

// Session owns the Surface-Neutral Engine, Sequencer, Spatial Emitter, NT3D
// Coordinator, and OSC Router for the 3D Piano Acceptance Demo.
type Session struct {
	keys        [PianoKeyCount]KeyGeometry
	eng         *engine.Engine
	instSrc     *engine.InstrumentSource
	emitter     *ntscene.AudioEmitter
	emitterNode *engine.EmitterStrip
	coord       *ntscene.Coordinator
	router      *osc.Router
	song        *midi.File
}

// NewSession constructs a complete 3D piano scene Session.
func NewSession(cfg Config) (*Session, error) {
	poly := cfg.MaxPolyphony
	if poly <= 0 {
		poly = sf2.CompactMaxPolyphony
	}
	synthCfg := sf2.DefaultSynthConfig()
	synthCfg.MaxPolyphony = poly
	sy, err := sf2.NewSynth(cfg.Font, synthCfg)
	if err != nil {
		return nil, err
	}

	sq := seq.New(cfg.Song, seq.Config{
		SampleRate: ntaudio.SampleRate,
		Target:     PianoInstTarget,
	})
	instSrc := engine.NewInstrumentSource(PianoInstTarget, sy, sq)

	pianoPos := cfg.InitialPianoPos
	if pianoPos == ([3]float64{}) {
		pianoPos = [3]float64{0, 3.0, 0.75} // 3m ahead (+Y north), keyboard height 0.75m (+Z up)
	}

	eng := engine.New(engine.Config{
		SampleRate:      ntaudio.SampleRate,
		ExternalSpatial: cfg.ExternalSpatial,
	})
	gb := engine.NewGraphBuilder(engine.DefaultMaxBlockFrames)
	emParams := spatial.DefaultEmitterParams()
	emParams.Pos = [3]float32{float32(pianoPos[0]), float32(pianoPos[1]), float32(pianoPos[2])}
	emNode := gb.AddEmitter(PianoEmitterTarget, PianoStreamID, instSrc, 0, emParams, nil)
	eng.SwapGraph(gb.Build())

	coord := ntscene.NewCoordinator(ntscene.CoordinatorConfig{
		Song:      cfg.Song,
		Transport: sq.Transport(),
	})
	emComp := ntscene.NewAudioEmitter("piano", PianoEmitterTarget, PianoStreamID, pianoPos)
	coord.AddEmitter(emComp)
	// Listener starts at (0, 0, 1.55m eye height) facing +Y towards the piano at (0, 3.0, 0.75):
	coord.SetListenerPose(ntscene.CameraPose{
		WorldEye: [3]float64{0, 0, 1.55},
		Right:    [3]float32{1, 0, 0},
		Forward:  [3]float32{0, 1, 0},
		Up:       [3]float32{0, 0, 1},
	})
	eng.AttachProducer(coord.Events())

	router := osc.NewRouter(osc.RouterConfig{
		Transport: sq,
	})
	router.RegisterInstrument("piano", PianoInstTarget)
	router.RegisterInstrument("0", PianoInstTarget)
	// Register target 0 on OSC emitter so raw world coordinates aren't sent directly
	// to Engine; instead SetEmitterWorldPos/SetEmitterGain updates Coordinator under
	// lock and emits camera-origin-subtracted coordinates!
	router.RegisterEmitter("piano", 0,
		func(x, y, z float32) {
			coord.SetEmitterWorldPos(PianoEmitterTarget, [3]float64{float64(x), float64(y), float64(z)})
		},
		func(gain float32) {
			coord.SetEmitterGain(PianoEmitterTarget, gain)
		},
	)
	router.OnInstrumentEvent(func(ev ntaudio.Event) {
		coord.EnqueueLiveVisualEvent(ev, nil)
	})
	eng.AttachProducer(router.Events())

	s := &Session{
		keys:        Build88KeyGeometry(),
		eng:         eng,
		instSrc:     instSrc,
		emitter:     emComp,
		emitterNode: emNode,
		coord:       coord,
		router:      router,
		song:        cfg.Song,
	}
	return s, nil
}

func (s *Session) Engine() *engine.Engine            { return s.eng }
func (s *Session) Sequencer() *seq.Sequencer         { return s.instSrc.Sequencer() }
func (s *Session) Coordinator() *ntscene.Coordinator { return s.coord }
func (s *Session) Router() *osc.Router               { return s.router }
func (s *Session) Keys() [88]KeyGeometry             { return s.keys }
func (s *Session) Emitter() *ntscene.AudioEmitter    { return s.emitter }

// BindClock attaches an Output backend's sample Clock to both the NT3D
// Coordinator and the OSC Router.
func (s *Session) BindClock(clk ntaudio.Clock) {
	s.coord.SetClock(clk)
	s.router.SetClock(clk)
}

// SetListenerWalk updates the listener's world position and look yaw (in degrees,
// 0 = looking +Y north, +90 = looking +X east) in Z-up ENU space.
func (s *Session) SetListenerWalk(eyeX, eyeY, eyeZ, yawDeg float64) {
	rad := yawDeg * (math.Pi / 180.0)
	fwd := [3]float32{float32(math.Sin(rad)), float32(math.Cos(rad)), 0}
	right := [3]float32{float32(math.Cos(rad)), float32(-math.Sin(rad)), 0}
	s.coord.SetListenerPose(ntscene.CameraPose{
		WorldEye: [3]float64{eyeX, eyeY, eyeZ},
		Right:    right,
		Forward:  fwd,
		Up:       [3]float32{0, 0, 1},
	})
}

// WalkAndTurn moves the listener in the horizontal XY plane along its current
// heading (forwardMeters, strafeRightMeters) and rotates yaw by turnYawDeg.
func (s *Session) WalkAndTurn(forwardMeters, strafeRightMeters, turnYawDeg float64) {
	pose := s.coord.ListenerPose()
	curYaw := math.Atan2(float64(pose.Forward[0]), float64(pose.Forward[1])) * (180.0 / math.Pi)
	nextYaw := curYaw + turnYawDeg
	rad := nextYaw * (math.Pi / 180.0)
	sinY, cosY := math.Sin(rad), math.Cos(rad)
	eyeX := pose.WorldEye[0] + forwardMeters*sinY + strafeRightMeters*cosY
	eyeY := pose.WorldEye[1] + forwardMeters*cosY - strafeRightMeters*sinY
	eyeZ := pose.WorldEye[2]
	if eyeZ == 0 {
		eyeZ = 1.55
	}
	s.SetListenerWalk(eyeX, eyeY, eyeZ, nextYaw)
}

// OrbitListener places the listener at radiusMeters from the piano at azimuthDeg
// while facing directly toward the piano (or offset by headYawOffsetDeg).
func (s *Session) OrbitListener(azimuthDeg, radiusMeters, headYawOffsetDeg float64) {
	az := azimuthDeg * (math.Pi / 180.0)
	emPos, _, ok := s.coord.EmitterWorldState(PianoEmitterTarget)
	if !ok {
		emPos = s.emitter.WorldPos
	}
	px, py := emPos[0], emPos[1]
	eyeX := px + radiusMeters*math.Sin(az)
	eyeY := py - radiusMeters*math.Cos(az)
	dx := px - eyeX
	dy := py - eyeY
	lookYawDeg := math.Atan2(dx, dy)*(180.0/math.Pi) + headYawOffsetDeg
	s.SetListenerWalk(eyeX, eyeY, 1.55, lookYawDeg)
}

// StepFrame advances the NT3D scene + audible-time visual taps for one display
// tick and returns a complete VisualSnapshot.
func (s *Session) StepFrame(clk ntaudio.Clock) VisualSnapshot {
	metrics := s.coord.StepFrameWithClock(clk, nil)
	kb := s.coord.VisualKeyboardState()
	meters := s.eng.MasterMeter().Snapshot()
	if s.emitterNode != nil && s.emitterNode.Meter != nil {
		// In ExternalSpatial mode Master is head-locked only, so fall back to emitter meter if Master is silent:
		if meters.PeakL == 0 && meters.PeakR == 0 {
			emM := s.emitterNode.Meter.Snapshot()
			meters = emM
		}
	}

	var clkSnap ntaudio.ClockSnapshot
	if clk != nil {
		clkSnap = clk.Snapshot()
	}
	sq := s.Sequencer()
	tr := sq.Transport().Snapshot()
	pos := tr.PositionAtFrame(clkSnap.AudibleFrame)

	var durSec float64
	if s.song != nil {
		durSec = s.song.Duration().Seconds()
	}

	pose := s.coord.ListenerPose()
	emPos, emGain, ok := s.coord.EmitterWorldState(PianoEmitterTarget)
	if !ok {
		emPos = s.emitter.WorldPos
		emGain = s.emitter.Gain
	}

	var snap VisualSnapshot
	snap.Playing = tr.ActiveSegmentAtFrame(clkSnap.AudibleFrame).Playing
	snap.PositionSec = pos.Seconds()
	snap.DurationSec = durSec
	snap.AudibleSec = clkSnap.AudibleTime().Seconds()
	snap.PedalSoft = float32(kb.SoftCC67) / 127.0
	snap.PedalSostenuto = float32(kb.Sostenuto66) / 127.0
	snap.PedalSustain = float32(kb.SustainCC64) / 127.0
	snap.ListenerPos = pose.WorldEye
	snap.ListenerForward = pose.Forward
	snap.PianoPos = emPos
	snap.EmitterGain = emGain
	snap.PeakL = meters.PeakL
	snap.PeakR = meters.PeakR
	snap.RMSL = meters.RMSL
	snap.RMSR = meters.RMSR
	snap.EventsSynced = metrics.EventsDelivered
	snap.MaxSyncDelta = metrics.MaxSyncDelta
	snap.MaxSyncErrorMs = float64(metrics.MaxSyncDelta.Microseconds()) / 1000.0

	for i := 0; i < PianoKeyCount; i++ {
		vel := kb.KeyVelocity[PianoFirstMIDIKey+i]
		if vel > 0 {
			snap.ActiveKeyCount++
			norm := float32(0.35 + 0.65*(float64(vel)/127.0))
			snap.KeyAnglesRad[i] = s.keys[i].MaxAngle * norm
		}
	}
	return snap
}

// RenderASCIIKeyboard renders a compact terminal visualization of the 88 keys,
// 3 pedals, spatial L/R meters, and A/V sync delta for the desktop CLI demo.
func RenderASCIIKeyboard(v VisualSnapshot) string {
	var sb strings.Builder
	sb.WriteString("\x1b[H")
	sb.WriteString("ntaudio Phase 4 — 3D Spatial Piano Scene (WASD: walk | Q/E: turn head | Space: play/pause | X: quit)\r\n")
	fmt.Fprintf(&sb, "Pos: %6.2fs / %6.2fs | EmitterGain: %.2f | ActiveKeys: %2d | SyncMax: %5.2f ms (%d evs)\r\n",
		v.PositionSec, v.DurationSec, v.EmitterGain, v.ActiveKeyCount, v.MaxSyncErrorMs, v.EventsSynced)
	fmt.Fprintf(&sb, "Stereo L Peak: %.4f  R Peak: %.4f  | Pedals [Soft:%.0f%%  Sost:%.0f%%  Sust:%.0f%%]\r\n",
		v.PeakL, v.PeakR, v.PedalSoft*100, v.PedalSostenuto*100, v.PedalSustain*100)
	sb.WriteString("┌" + strings.Repeat("─", 88) + "┐\r\n│")
	for i := 0; i < PianoKeyCount; i++ {
		if v.KeyAnglesRad[i] > 0 {
			sb.WriteString("\x1b[46;30m█\x1b[0m")
		} else {
			midiNote := PianoFirstMIDIKey + i
			pc := midiNote % 12
			if pc == 1 || pc == 3 || pc == 6 || pc == 8 || pc == 10 {
				sb.WriteString("▀")
			} else {
				sb.WriteString(" ")
			}
		}
	}
	sb.WriteString("│\r\n└" + strings.Repeat("─", 88) + "┘\r\n")
	return sb.String()
}
