// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package sf2

import (
	"errors"
	"math/bits"

	"github.com/sinshu/go-meltysynth/meltysynth"
	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/inst"
)

const (
	// DefaultMaxPolyphony is the default voice cap (256 voices = 128 stereo piano notes).
	DefaultMaxPolyphony = 256
	// CompactMaxPolyphony is recommended for browser Workers and mobile/headset builds.
	CompactMaxPolyphony = 192
	// MinSynthSampleRate and MaxSynthSampleRate bound synthesizer sample rates.
	MinSynthSampleRate = 22050
	MaxSynthSampleRate = 192000

	// MinPolyphony and MaxPolyphony bound per-Synth voice counts (matching go-meltysynth's hard ceiling of 256).
	MinPolyphony = 8
	MaxPolyphony = 256

	minPolyphony = MinPolyphony
	maxPolyphony = MaxPolyphony

	// softPedalVelocityNumerator / 100 scales NoteOn velocity when CC67 >= 64 (~-1.7 dB + softer velocity layer).
	softPedalVelocityNumerator = 82

	// Channel RPN bounds matching validatePairLoopStep's maxChanShift budget:
	maxRPNPitchBendSemitones = 24 // RPN 0 coarse [0..24] st (+ up to 1.27 st fine)
	minRPNCoarseTuneCC       = 52 // RPN 2 coarse [52..76] -> [-12..+12] st
	maxRPNCoarseTuneCC       = 76
)

// ErrNilSoundFont is returned when creating a Synth with a nil *SoundFont.
var ErrNilSoundFont = errors.New("sf2: nil SoundFont")

// SynthConfig configures a SoundFont Synth instance.
type SynthConfig struct {
	SampleRate            int
	MaxPolyphony          int
	EnableReverbAndChorus bool
	MasterVolume          float32 // <= 0 uses meltysynth's default 0.50 headroom
}

// DefaultSynthConfig returns standard desktop/WASM/headset synthesizer settings at 48 kHz.
func DefaultSynthConfig() SynthConfig {
	return SynthConfig{
		SampleRate:            ntaudio.SampleRate,
		MaxPolyphony:          DefaultMaxPolyphony,
		EnableReverbAndChorus: true,
	}
}

func (c SynthConfig) withDefaults() SynthConfig {
	if c.SampleRate <= 0 {
		c.SampleRate = ntaudio.SampleRate
	}
	if c.SampleRate < MinSynthSampleRate {
		c.SampleRate = MinSynthSampleRate
	}
	if c.SampleRate > MaxSynthSampleRate {
		c.SampleRate = MaxSynthSampleRate
	}
	if c.MaxPolyphony <= 0 {
		c.MaxPolyphony = DefaultMaxPolyphony
	}
	if c.MaxPolyphony < minPolyphony {
		c.MaxPolyphony = minPolyphony
	}
	if c.MaxPolyphony > maxPolyphony {
		c.MaxPolyphony = maxPolyphony
	}
	return c
}

// Synth adapts go-meltysynth to inst.Instrument with zero render-path allocations.
//
// Pedal behaviour:
//   - CC64 (Damper/Sustain): handled natively by meltysynth, which thresholds at
//     value >= 64 (0..63 = damper down/off, 64..127 = full sustain hold).
//   - CC66 (Sostenuto): implemented in Synth; transitioning <64 -> >=64 latches
//     all physically held keys on that channel and defers their NoteOff until CC66 < 64.
//   - CC67 (Soft / Una Corda): implemented in Synth; value >= 64 attenuates
//     incoming NoteOn velocities smoothly (~0.82x).
type Synth struct {
	sy              *meltysynth.Synthesizer
	filteredRaw     *meltysynth.SoundFont
	cfg             SynthConfig
	disabledRegions int

	// Pointer-free per-channel key/pedal/bank/RPN/controller state:
	physHeld       [16][2]uint64
	sostenutoHeld  [16][2]uint64
	sostenutoDown  [16]bool
	softPedal      [16]uint8
	pendingBankMSB [16]uint8
	pendingBankLSB [16]uint8
	activeBankMSB  [16]uint8
	activeBankLSB  [16]uint8
	activeProgram  [16]uint8
	ccValues       [16][128]uint8
	ccSetMask      [16][2]uint64
	pitchBendRaw   [16]uint16
	chanPressure   [16]uint8
	rpnMSB         [16]uint8
	rpnLSB         [16]uint8
	rpnPBRange     [16][2]uint8
	rpnFineTune    [16][2]uint8
	rpnCoarseTune  [16]uint8
	rpnDirty       [16]bool
}

// NewSynth instantiates a ready-to-render Synth from a validated *SoundFont.
// Any region whose oscillator step could overflow or overshoot at cfg.SampleRate
// is disabled on a shallow bank copy so ordinary presets remain playable without
// risk of panic. Preallocates all voice and FX buffers up front; Handle and
// Render perform zero heap allocations, while Reset restores exact power-on
// state from the control thread before starting or restarting a session.
func NewSynth(sf *SoundFont, cfg SynthConfig) (*Synth, error) {
	if sf == nil || sf.raw == nil {
		return nil, ErrNilSoundFont
	}
	cfg = cfg.withDefaults()
	filteredRaw, rateDisabled := filterSoundFontForRate(sf.raw, cfg.SampleRate)

	msy, err := newMeltySynthesizer(filteredRaw, cfg)
	if err != nil {
		return nil, err
	}
	s := &Synth{
		sy:              msy,
		filteredRaw:     filteredRaw,
		cfg:             cfg,
		disabledRegions: sf.disabledRegions + rateDisabled,
	}
	for ch := 0; ch < 16; ch++ {
		s.initChannelTrackingGM(uint8(ch))
	}
	return s, nil
}

func (s *Synth) initChannelTrackingGM(ch uint8) {
	s.pendingBankMSB[ch] = 0
	s.pendingBankLSB[ch] = 0
	s.activeBankMSB[ch] = 0
	s.activeBankLSB[ch] = 0
	s.activeProgram[ch] = 0
	s.ccValues[ch] = [128]uint8{}
	s.ccSetMask[ch] = [2]uint64{}
	s.pitchBendRaw[ch] = 8192
	s.chanPressure[ch] = 0
	s.rpnMSB[ch] = 127
	s.rpnLSB[ch] = 127
	s.rpnPBRange[ch] = [2]uint8{2, 0}
	s.rpnFineTune[ch] = [2]uint8{64, 0}
	s.rpnCoarseTune[ch] = 64
	s.rpnDirty[ch] = false
}

func newMeltySynthesizer(filteredRaw *meltysynth.SoundFont, cfg SynthConfig) (*meltysynth.Synthesizer, error) {
	st := meltysynth.NewSynthesizerSettings(int32(cfg.SampleRate))
	st.MaximumPolyphony = int32(cfg.MaxPolyphony)
	st.EnableReverbAndChorus = cfg.EnableReverbAndChorus
	msy, err := meltysynth.NewSynthesizer(filteredRaw, st)
	if err != nil {
		return nil, err
	}
	if cfg.MasterVolume > 0 {
		msy.MasterVolume = cfg.MasterVolume
	}
	return msy, nil
}

// SampleRate returns the configured synthesis sample rate in Hz.
func (s *Synth) SampleRate() int {
	return s.cfg.SampleRate
}

// DisabledRegions returns the total count of regions disabled during SoundFont
// parsing or at NewSynth's sample-rate check.
func (s *Synth) DisabledRegions() int {
	return s.disabledRegions
}

func filterSoundFontForRate(raw *meltysynth.SoundFont, sampleRate int) (*meltysynth.SoundFont, int) {
	hasUnsafe := false
	for _, p := range raw.Presets {
		for _, pr := range p.Regions {
			for _, ir := range pr.Instrument.Regions {
				if !pairSafeForSynthRate(pr, ir, sampleRate) {
					hasUnsafe = true
					break
				}
			}
			if hasUnsafe {
				break
			}
		}
		if hasUnsafe {
			break
		}
	}
	if !hasUnsafe {
		return raw, 0
	}

	disabled := 0
	cloned := *raw
	cloned.Presets = make([]*meltysynth.Preset, len(raw.Presets))
	for pi, p := range raw.Presets {
		pCopy := *p
		pCopy.Regions = make([]*meltysynth.PresetRegion, 0, len(p.Regions))
		for _, pr := range p.Regions {
			allSafe := true
			for _, ir := range pr.Instrument.Regions {
				if !pairSafeForSynthRate(pr, ir, sampleRate) {
					allSafe = false
					break
				}
			}
			if allSafe {
				pCopy.Regions = append(pCopy.Regions, pr)
				continue
			}
			prCopy := *pr
			instCopy := *pr.Instrument
			instCopy.Regions = make([]*meltysynth.InstrumentRegion, 0, len(pr.Instrument.Regions))
			for _, ir := range pr.Instrument.Regions {
				if pairSafeForSynthRate(pr, ir, sampleRate) {
					instCopy.Regions = append(instCopy.Regions, ir)
				} else {
					disabled++
				}
			}
			prCopy.Instrument = &instCopy
			if len(instCopy.Regions) > 0 {
				pCopy.Regions = append(pCopy.Regions, &prCopy)
			}
		}
		cloned.Presets[pi] = &pCopy
	}
	return &cloned, disabled
}

// MaxPolyphony returns the configured voice limit.
func (s *Synth) MaxPolyphony() int {
	return int(s.sy.MaximumPolyphony)
}

// Handle applies a single render-side Event to the synthesizer with zero allocations.
func (s *Synth) Handle(e ntaudio.Event) {
	ch := e.Chan & 0x0F
	ch32 := int32(ch)

	switch e.Kind {
	case ntaudio.EventNoteOn:
		key := e.A & 0x7F
		vel := e.B & 0x7F
		if vel == 0 {
			s.handleNoteOff(ch, key)
			return
		}
		if s.softPedal[ch] >= 64 {
			scaled := (int(vel)*softPedalVelocityNumerator + 50) / 100
			if scaled < 1 {
				scaled = 1
			}
			vel = uint8(scaled)
		}
		s.physHeld[ch][key>>6] |= uint64(1) << (key & 63)
		s.sy.NoteOn(ch32, int32(key), int32(vel))

	case ntaudio.EventNoteOff:
		s.handleNoteOff(ch, e.A&0x7F)

	case ntaudio.EventCC:
		cc := e.A & 0x7F
		val := e.B & 0x7F
		switch cc {
		case ntaudio.CCBankSelectMSB:
			// Per MIDI 1.0, Bank Select latches a pending bank and never changes the
			// active sound until a subsequent Program Change arrives.
			s.pendingBankMSB[ch] = val
		case ntaudio.CCBankSelectLSB:
			s.pendingBankLSB[ch] = val
		case ntaudio.CCNRPNLSB, ntaudio.CCNRPNMSB:
			// Selecting an NRPN deselects any active RPN; meltysynth ignores CC98/99,
			// so send RPN Null (127, 127) to prevent subsequent CC6/38 NRPN data entry
			// from mutating the previously selected RPN.
			s.rpnMSB[ch] = 127
			s.rpnLSB[ch] = 127
			s.sy.ProcessMidiMessage(ch32, 0xB0, int32(ntaudio.CCRPNMSB), 127)
			s.sy.ProcessMidiMessage(ch32, 0xB0, int32(ntaudio.CCRPNLSB), 127)
		case ntaudio.CCRPNMSB:
			s.rpnMSB[ch] = val
			s.sy.ProcessMidiMessage(ch32, 0xB0, int32(cc), int32(val))
		case ntaudio.CCRPNLSB:
			s.rpnLSB[ch] = val
			s.sy.ProcessMidiMessage(ch32, 0xB0, int32(cc), int32(val))
		case ntaudio.CCDataEntryMSB:
			if s.rpnMSB[ch] == 0 {
				switch s.rpnLSB[ch] {
				case 0: // Pitch Bend Sensitivity
					if val > maxRPNPitchBendSemitones {
						val = maxRPNPitchBendSemitones
					}
					s.rpnPBRange[ch][0] = val
					s.rpnDirty[ch] = true
				case 1: // Fine Tune MSB
					s.rpnFineTune[ch][0] = val
					s.rpnDirty[ch] = true
				case 2: // Coarse Tune
					if val < minRPNCoarseTuneCC {
						val = minRPNCoarseTuneCC
					} else if val > maxRPNCoarseTuneCC {
						val = maxRPNCoarseTuneCC
					}
					s.rpnCoarseTune[ch] = val
					s.rpnDirty[ch] = true
				}
			}
			s.sy.ProcessMidiMessage(ch32, 0xB0, int32(cc), int32(val))
		case ntaudio.CCDataEntryLSB:
			if s.rpnMSB[ch] == 0 {
				switch s.rpnLSB[ch] {
				case 0:
					s.rpnPBRange[ch][1] = val
					s.rpnDirty[ch] = true
				case 1:
					s.rpnFineTune[ch][1] = val
					s.rpnDirty[ch] = true
				}
			}
			s.sy.ProcessMidiMessage(ch32, 0xB0, int32(cc), int32(val))
		case ntaudio.CCSostenuto:
			nowDown := val >= 64
			if !s.sostenutoDown[ch] && nowDown {
				s.sostenutoHeld[ch][0] |= s.physHeld[ch][0]
				s.sostenutoHeld[ch][1] |= s.physHeld[ch][1]
			} else if s.sostenutoDown[ch] && !nowDown {
				s.releaseSostenuto(ch)
			}
			s.sostenutoDown[ch] = nowDown
			s.ccValues[ch][cc] = val
			s.ccSetMask[ch][cc>>6] |= uint64(1) << (cc & 63)
		case ntaudio.CCSoftPedal:
			s.softPedal[ch] = val
			s.ccValues[ch][cc] = val
			s.ccSetMask[ch][cc>>6] |= uint64(1) << (cc & 63)
		case ntaudio.CCAllSoundOff:
			s.physHeld[ch] = [2]uint64{}
			s.sostenutoHeld[ch] = [2]uint64{}
			s.sy.NoteOffAllChannel(ch32, true)
		case ntaudio.CCResetAllCtrl:
			// MIDI RP-015 Reset All Controllers: resets modulation, expression,
			// pedals, pitch bend, pressure, and RPN selection while preserving
			// volume, pan, reverb, chorus, bank, and program.
			s.resetControllersRP015(ch)
		case ntaudio.CCAllNotesOff:
			s.releaseSostenuto(ch)
			s.physHeld[ch] = [2]uint64{}
			s.sy.NoteOffAllChannel(ch32, false)
		default:
			s.ccValues[ch][cc] = val
			s.ccSetMask[ch][cc>>6] |= uint64(1) << (cc & 63)
			s.sy.ProcessMidiMessage(ch32, 0xB0, int32(cc), int32(val))
		}

	case ntaudio.EventProgram:
		prog := e.A & 0x7F
		bankMSB := s.pendingBankMSB[ch]
		bankLSB := s.pendingBankLSB[ch]
		if (e.Aux & ntaudio.EventProgramHasBankFlag) != 0 {
			bankMSB = e.B & 0x7F
			bankLSB = uint8(e.Aux & 0x7F)
			s.pendingBankMSB[ch] = bankMSB
			s.pendingBankLSB[ch] = bankLSB
		}
		s.activeBankMSB[ch] = bankMSB
		s.activeBankLSB[ch] = bankLSB
		s.activeProgram[ch] = prog
		s.sy.ProcessMidiMessage(ch32, 0xB0, int32(ntaudio.CCBankSelectMSB), int32(bankMSB))
		s.sy.ProcessMidiMessage(ch32, 0xC0, int32(prog), 0)

	case ntaudio.EventPitchBend:
		raw14 := e.PitchBendRaw14()
		s.pitchBendRaw[ch] = raw14
		s.sy.ProcessMidiMessage(ch32, 0xE0, int32(raw14&0x7F), int32((raw14>>7)&0x7F))

	case ntaudio.EventChannelPressure:
		s.chanPressure[ch] = e.A & 0x7F
		s.sy.ProcessMidiMessage(ch32, 0xD0, int32(e.A&0x7F), 0)

	case ntaudio.EventPolyPressure:
		s.sy.ProcessMidiMessage(ch32, 0xA0, int32(e.A&0x7F), int32(e.B&0x7F))

	case ntaudio.EventAllNotesOff:
		if (e.B & ntaudio.EventAllChannelsFlag) != 0 {
			for c := uint8(0); c < 16; c++ {
				s.releaseSostenuto(c)
			}
			s.physHeld = [16][2]uint64{}
			s.sy.NoteOffAll(false)
		} else {
			s.releaseSostenuto(ch)
			s.physHeld[ch] = [2]uint64{}
			s.sy.NoteOffAllChannel(ch32, false)
		}

	case ntaudio.EventAllSoundOff:
		if (e.B & ntaudio.EventAllChannelsFlag) != 0 {
			s.physHeld = [16][2]uint64{}
			s.sostenutoHeld = [16][2]uint64{}
			s.sy.NoteOffAll(true)
		} else {
			s.physHeld[ch] = [2]uint64{}
			s.sostenutoHeld[ch] = [2]uint64{}
			s.sy.NoteOffAllChannel(ch32, true)
		}

	case ntaudio.EventResetControllers:
		// MIDI RP-015 Reset All Controllers (CC 121): preserves program, bank,
		// volume, pan, reverb, chorus, and RPN 0/1/2 values.
		if (e.B & ntaudio.EventAllChannelsFlag) != 0 {
			for c := uint8(0); c < 16; c++ {
				s.resetControllersRP015(c)
			}
		} else {
			s.resetControllersRP015(ch)
		}

	case ntaudio.EventSystemReset:
		// Full GM/GS/XG power-on system reset across all 16 channels.
		if (e.B & ntaudio.EventAllChannelsFlag) != 0 {
			for c := uint8(0); c < 16; c++ {
				s.resetChannelToGMDefaults(c)
			}
		} else {
			s.resetChannelToGMDefaults(ch)
		}
	}
}

func (s *Synth) resetControllersRP015(ch uint8) {
	s.releaseSostenuto(ch)
	s.sostenutoDown[ch] = false
	s.softPedal[ch] = 0
	s.rpnMSB[ch] = 127
	s.rpnLSB[ch] = 127
	s.pitchBendRaw[ch] = 8192
	s.chanPressure[ch] = 0
	// Clear RP-015 reset controllers (modulation 1/33, expression 11/43, pedals 64/66/67)
	// while keeping volume (7/39), pan (10/42), reverb (91), chorus (93), bank, and program:
	for _, rc := range [...]uint8{1, 33, 11, 43, 64, 65, 66, 67, 68, 69} {
		s.ccValues[ch][rc] = 0
		s.ccSetMask[ch][rc>>6] &^= uint64(1) << (rc & 63)
	}
	ch32 := int32(ch)
	s.sy.ResetAllControllersChannel(ch32)
	s.sy.ProcessMidiMessage(ch32, 0xD0, 0, 0)
}

func (s *Synth) resetChannelToGMDefaults(ch uint8) {
	s.releaseSostenuto(ch)
	s.sostenutoDown[ch] = false
	s.softPedal[ch] = 0
	s.initChannelTrackingGM(ch)

	ch32 := int32(ch)
	// Reset modulation, expression (127<<7), hold pedal (false), rpn (-1), pitchBend (0)
	s.sy.ResetAllControllersChannel(ch32)
	// Restore bank (0 -> 128 on percussion ch 9 inside meltysynth) and program (0)
	s.sy.ProcessMidiMessage(ch32, 0xB0, int32(ntaudio.CCBankSelectMSB), 0)
	s.sy.ProcessMidiMessage(ch32, 0xC0, 0, 0)
	// Restore Volume (100<<7), Pan (64<<7), Reverb (40), Chorus (0)
	s.sy.ProcessMidiMessage(ch32, 0xB0, int32(ntaudio.CCVolume), 100)
	s.sy.ProcessMidiMessage(ch32, 0xB0, int32(ntaudio.CCVolumeLSB), 0)
	s.sy.ProcessMidiMessage(ch32, 0xB0, int32(ntaudio.CCPan), 64)
	s.sy.ProcessMidiMessage(ch32, 0xB0, int32(ntaudio.CCPanLSB), 0)
	s.sy.ProcessMidiMessage(ch32, 0xB0, int32(ntaudio.CCReverbSend), 40)
	s.sy.ProcessMidiMessage(ch32, 0xB0, int32(ntaudio.CCChorusSend), 0)
	// Restore RPN 0 (Pitch Bend Range = 2 st, 0 ct), RPN 1 (Fine Tune = 0), RPN 2 (Coarse Tune = 0), then Null RPN
	s.sy.ProcessMidiMessage(ch32, 0xB0, int32(ntaudio.CCRPNMSB), 0)
	s.sy.ProcessMidiMessage(ch32, 0xB0, int32(ntaudio.CCRPNLSB), 0)
	s.sy.ProcessMidiMessage(ch32, 0xB0, int32(ntaudio.CCDataEntryMSB), 2)
	s.sy.ProcessMidiMessage(ch32, 0xB0, int32(ntaudio.CCDataEntryLSB), 0)
	s.sy.ProcessMidiMessage(ch32, 0xB0, int32(ntaudio.CCRPNLSB), 1)
	s.sy.ProcessMidiMessage(ch32, 0xB0, int32(ntaudio.CCDataEntryMSB), 64)
	s.sy.ProcessMidiMessage(ch32, 0xB0, int32(ntaudio.CCDataEntryLSB), 0)
	s.sy.ProcessMidiMessage(ch32, 0xB0, int32(ntaudio.CCRPNLSB), 2)
	s.sy.ProcessMidiMessage(ch32, 0xB0, int32(ntaudio.CCDataEntryMSB), 64)
	s.sy.ProcessMidiMessage(ch32, 0xB0, int32(ntaudio.CCRPNMSB), 127)
	s.sy.ProcessMidiMessage(ch32, 0xB0, int32(ntaudio.CCRPNLSB), 127)
}

func (s *Synth) handleNoteOff(ch, key uint8) {
	mask := uint64(1) << (key & 63)
	word := key >> 6
	s.physHeld[ch][word] &^= mask
	if (s.sostenutoHeld[ch][word] & mask) != 0 {
		// Key damper is held up by the sostenuto blade until CC66 < 64.
		return
	}
	s.sy.NoteOff(int32(ch), int32(key))
}

func (s *Synth) releaseSostenuto(ch uint8) {
	for word := 0; word < 2; word++ {
		toRelease := s.sostenutoHeld[ch][word] &^ s.physHeld[ch][word]
		for toRelease != 0 {
			tz := bits.TrailingZeros64(toRelease)
			key := int32(word*64 + tz)
			s.sy.NoteOff(int32(ch), key)
			toRelease &^= uint64(1) << tz
		}
		s.sostenutoHeld[ch][word] = 0
	}
}

// Render synthesizes stereo float32 samples into left and right with zero allocations.
func (s *Synth) Render(left, right []float32) {
	if len(left) == 0 || len(right) == 0 {
		return
	}
	n := len(left)
	if len(right) < n {
		n = len(right)
	}
	s.sy.Render(left[:n], right[:n])
}

// TransferChannelStateTo copies all 16 MIDI channels' active bank, program,
// continuous controllers, pedals, RPNs, pitch bend, and channel pressure into
// dst with zero heap allocations (used on the render thread during live synth
// hot-swap in Nebula).
func (s *Synth) TransferChannelStateTo(dst inst.Instrument) {
	if dst == nil {
		return
	}
	for ch := uint8(0); ch < 16; ch++ {
		if s.activeBankMSB[ch] != 0 || s.activeBankLSB[ch] != 0 || s.activeProgram[ch] != 0 {
			dst.Handle(ntaudio.ProgramBankEvent(0, 0, ch, s.activeBankMSB[ch], s.activeBankLSB[ch], s.activeProgram[ch]))
		}
		if s.pendingBankMSB[ch] != s.activeBankMSB[ch] {
			dst.Handle(ntaudio.CCEvent(0, 0, ch, ntaudio.CCBankSelectMSB, s.pendingBankMSB[ch]))
		}
		if s.pendingBankLSB[ch] != s.activeBankLSB[ch] {
			dst.Handle(ntaudio.CCEvent(0, 0, ch, ntaudio.CCBankSelectLSB, s.pendingBankLSB[ch]))
		}
		for word := 0; word < 2; word++ {
			m := s.ccSetMask[ch][word]
			for m != 0 {
				tz := bits.TrailingZeros64(m)
				cc := uint8(word*64 + tz)
				m &^= uint64(1) << tz
				dst.Handle(ntaudio.CCEvent(0, 0, ch, cc, s.ccValues[ch][cc]))
			}
		}
		if s.rpnDirty[ch] {
			dst.Handle(ntaudio.CCEvent(0, 0, ch, ntaudio.CCRPNMSB, 0))
			dst.Handle(ntaudio.CCEvent(0, 0, ch, ntaudio.CCRPNLSB, 0))
			dst.Handle(ntaudio.CCEvent(0, 0, ch, ntaudio.CCDataEntryMSB, s.rpnPBRange[ch][0]))
			dst.Handle(ntaudio.CCEvent(0, 0, ch, ntaudio.CCDataEntryLSB, s.rpnPBRange[ch][1]))
			dst.Handle(ntaudio.CCEvent(0, 0, ch, ntaudio.CCRPNLSB, 1))
			dst.Handle(ntaudio.CCEvent(0, 0, ch, ntaudio.CCDataEntryMSB, s.rpnFineTune[ch][0]))
			dst.Handle(ntaudio.CCEvent(0, 0, ch, ntaudio.CCDataEntryLSB, s.rpnFineTune[ch][1]))
			dst.Handle(ntaudio.CCEvent(0, 0, ch, ntaudio.CCRPNLSB, 2))
			dst.Handle(ntaudio.CCEvent(0, 0, ch, ntaudio.CCDataEntryMSB, s.rpnCoarseTune[ch]))
		}
		if s.rpnMSB[ch] != 127 || s.rpnLSB[ch] != 127 || s.rpnDirty[ch] {
			dst.Handle(ntaudio.CCEvent(0, 0, ch, ntaudio.CCRPNMSB, s.rpnMSB[ch]))
			dst.Handle(ntaudio.CCEvent(0, 0, ch, ntaudio.CCRPNLSB, s.rpnLSB[ch]))
		}
		if s.pitchBendRaw[ch] != 8192 {
			dst.Handle(ntaudio.PitchBendEvent(0, 0, ch, s.pitchBendRaw[ch]))
		}
		if s.chanPressure[ch] != 0 {
			dst.Handle(ntaudio.ChannelPressureEvent(0, 0, ch, s.chanPressure[ch]))
		}
	}
}

// Reset restores exact deterministic power-on voice, controller, reverb, and
// chorus state. Control-thread only (never call on the real-time audio thread;
// use EventAllSoundOff and EventSystemReset via Handle instead).
func (s *Synth) Reset() {
	s.physHeld = [16][2]uint64{}
	s.sostenutoHeld = [16][2]uint64{}
	s.sostenutoDown = [16]bool{}
	s.softPedal = [16]uint8{}
	for ch := 0; ch < 16; ch++ {
		s.initChannelTrackingGM(uint8(ch))
	}
	masterVol := s.sy.MasterVolume
	if msy, err := newMeltySynthesizer(s.filteredRaw, s.cfg); err == nil {
		msy.MasterVolume = masterVol
		s.sy = msy
	} else {
		s.sy.Reset()
	}
}
