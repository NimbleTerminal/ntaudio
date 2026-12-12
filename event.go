// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

// Package ntaudio defines the core zero-dependency event, wire, clock, and
// transport primitives shared across native desktop, WebAssembly, Apple
// devices, and offline rendering.
package ntaudio

import (
	"fmt"
	"math"
	"time"
)

const (
	// SampleRate is the canonical internal engine sample rate in Hz across all surfaces.
	SampleRate = 48000

	// SynthBlockFrames is the sub-block quantization quantum (1.33 ms at 48 kHz)
	// used when applying scheduled events inside SoundFont synthesis.
	SynthBlockFrames = 64
)

// TargetID identifies an instrument, emitter, or engine node targeted by an Event.
// GlobalTarget (0) addresses the default or broadcast target.
type TargetID uint32

// GlobalTarget addresses all instruments or the default single-instrument target.
const GlobalTarget TargetID = 0

// ListenerTarget addresses the engine's 3D AudioListener pose via EventParam.
const ListenerTarget TargetID = 0xFFFFFFFF

// StreamID identifies a rendered audio stream (0 for stereo master mix; non-zero
// for per-emitter mono streams before spatialization).
type StreamID uint32

// MasterStream identifies the stereo master mix.
const MasterStream StreamID = 0

// EventKind identifies the operation carried by a render-side Event.
type EventKind uint8

const (
	EventInvalid EventKind = iota
	EventNoteOn
	EventNoteOff
	EventCC
	EventPitchBend
	EventProgram
	EventChannelPressure
	EventPolyPressure
	EventParam
	EventAllNotesOff
	EventAllSoundOff
	EventResetControllers
	EventDiscontinuity
	EventSystemReset
)

func (k EventKind) String() string {
	switch k {
	case EventInvalid:
		return "Invalid"
	case EventNoteOn:
		return "NoteOn"
	case EventNoteOff:
		return "NoteOff"
	case EventCC:
		return "CC"
	case EventPitchBend:
		return "PitchBend"
	case EventProgram:
		return "Program"
	case EventChannelPressure:
		return "ChannelPressure"
	case EventPolyPressure:
		return "PolyPressure"
	case EventParam:
		return "Param"
	case EventAllNotesOff:
		return "AllNotesOff"
	case EventAllSoundOff:
		return "AllSoundOff"
	case EventResetControllers:
		return "ResetControllers"
	case EventDiscontinuity:
		return "Discontinuity"
	case EventSystemReset:
		return "SystemReset"
	default:
		return fmt.Sprintf("EventKind(%d)", uint8(k))
	}
}

// Common MIDI Continuous Controller numbers.
const (
	CCBankSelectMSB uint8 = 0
	CCModWheel      uint8 = 1
	CCDataEntryMSB  uint8 = 6
	CCVolume        uint8 = 7
	CCPan           uint8 = 10
	CCExpression    uint8 = 11
	CCBankSelectLSB uint8 = 32
	CCDataEntryLSB  uint8 = 38
	CCVolumeLSB     uint8 = 39
	CCPanLSB        uint8 = 42
	CCExpressionLSB uint8 = 43
	CCSustainPedal  uint8 = 64 // Damper pedal (>= 64 on, < 64 off in GM/SF2)
	CCSostenuto     uint8 = 66 // Latches currently held keys at transition >= 64
	CCSoftPedal     uint8 = 67 // Una corda attenuation
	CCReverbSend    uint8 = 91
	CCChorusSend    uint8 = 93
	CCNRPNLSB       uint8 = 98
	CCNRPNMSB       uint8 = 99
	CCRPNLSB        uint8 = 100
	CCRPNMSB        uint8 = 101
	CCAllSoundOff   uint8 = 120
	CCResetAllCtrl  uint8 = 121
	CCAllNotesOff   uint8 = 123
)

// EventAllChannelsFlag in Event.B marks channel-wide resets across all 16 MIDI channels.
const EventAllChannelsFlag uint8 = 1

// EventProgramHasBankFlag in Event.Aux indicates that an EventProgram carries
// an explicit Bank MSB in Event.B and Bank LSB in uint8(Event.Aux & 0x7F).
const EventProgramHasBankFlag uint32 = 1 << 8

// Event is the fixed-size (24-byte), pointer-free render-side event structure.
// It is safe in lock-free SPSC rings without GC scanning overhead and has an
// identical 24-byte little-endian wire encoding (see wire.go).
type Event struct {
	Frame  uint64    // absolute engine sample frame at which the event applies
	Target TargetID  // instrument, emitter, or node ID (0 = default/broadcast)
	Kind   EventKind // NoteOn, NoteOff, CC, PitchBend, Program, Param, ...
	Chan   uint8     // MIDI channel (0..15) or sub-channel slot
	A      uint8     // key, controller number, or program number (0..127)
	B      uint8     // velocity, CC value, or flags
	Value  float32   // normalized [-1,+1] pitch bend or float32 parameter value
	Aux    uint32    // parameter ID, 14-bit raw value, or secondary index
}

// NoteOnEvent constructs an EventNoteOn. A zero velocity is normalized to EventNoteOff.
func NoteOnEvent(frame uint64, target TargetID, ch, key, vel uint8) Event {
	if vel == 0 {
		return NoteOffEvent(frame, target, ch, key, 0)
	}
	return Event{
		Frame:  frame,
		Target: target,
		Kind:   EventNoteOn,
		Chan:   ch & 0x0F,
		A:      key & 0x7F,
		B:      vel & 0x7F,
	}
}

// NoteOffEvent constructs an EventNoteOff.
func NoteOffEvent(frame uint64, target TargetID, ch, key, relVel uint8) Event {
	return Event{
		Frame:  frame,
		Target: target,
		Kind:   EventNoteOff,
		Chan:   ch & 0x0F,
		A:      key & 0x7F,
		B:      relVel & 0x7F,
	}
}

// CCEvent constructs a Continuous Controller EventCC.
func CCEvent(frame uint64, target TargetID, ch, controller, value uint8) Event {
	return Event{
		Frame:  frame,
		Target: target,
		Kind:   EventCC,
		Chan:   ch & 0x0F,
		A:      controller & 0x7F,
		B:      value & 0x7F,
	}
}

// PitchBendCentre is the neutral 14-bit MIDI pitch bend value.
const PitchBendCentre uint16 = 8192

// PitchBendEvent constructs an EventPitchBend from a 14-bit MIDI value [0..16383].
func PitchBendEvent(frame uint64, target TargetID, ch uint8, raw14 uint16) Event {
	if raw14 > 16383 {
		raw14 = 16383
	}
	norm := float32(int32(raw14)-int32(PitchBendCentre)) / float32(PitchBendCentre)
	return Event{
		Frame:  frame,
		Target: target,
		Kind:   EventPitchBend,
		Chan:   ch & 0x0F,
		A:      uint8(raw14 & 0x7F),
		B:      uint8((raw14 >> 7) & 0x7F),
		Value:  norm,
		Aux:    uint32(raw14),
	}
}

// PitchBendRaw14 extracts the 14-bit MIDI pitch bend [0..16383] from an EventPitchBend.
func (e Event) PitchBendRaw14() uint16 {
	if e.Aux <= 16383 && (e.Aux != 0 || (e.A == 0 && e.B == 0 && e.Value < -0.99)) {
		return uint16(e.Aux)
	}
	if e.A != 0 || e.B != 0 {
		return (uint16(e.B&0x7F) << 7) | uint16(e.A&0x7F)
	}
	v := float64(e.Value)
	if math.IsNaN(v) {
		return PitchBendCentre
	}
	if v < -1 {
		v = -1
	} else if v > 1 {
		v = 1
	}
	raw := int(math.Round(v*float64(PitchBendCentre))) + int(PitchBendCentre)
	if raw < 0 {
		return 0
	}
	if raw > 16383 {
		return 16383
	}
	return uint16(raw)
}

// ProgramEvent constructs an EventProgram change without altering the channel's active bank.
func ProgramEvent(frame uint64, target TargetID, ch, program uint8) Event {
	return Event{
		Frame:  frame,
		Target: target,
		Kind:   EventProgram,
		Chan:   ch & 0x0F,
		A:      program & 0x7F,
	}
}

// ProgramBankEvent constructs an EventProgram that also explicitly selects bankMSB and bankLSB.
func ProgramBankEvent(frame uint64, target TargetID, ch, bankMSB, bankLSB, program uint8) Event {
	return Event{
		Frame:  frame,
		Target: target,
		Kind:   EventProgram,
		Chan:   ch & 0x0F,
		A:      program & 0x7F,
		B:      bankMSB & 0x7F,
		Aux:    EventProgramHasBankFlag | uint32(bankLSB&0x7F),
	}
}

// ChannelPressureEvent constructs an EventChannelPressure (aftertouch).
func ChannelPressureEvent(frame uint64, target TargetID, ch, pressure uint8) Event {
	return Event{
		Frame:  frame,
		Target: target,
		Kind:   EventChannelPressure,
		Chan:   ch & 0x0F,
		A:      pressure & 0x7F,
	}
}

// PolyPressureEvent constructs an EventPolyPressure (polyphonic key pressure).
func PolyPressureEvent(frame uint64, target TargetID, ch, key, pressure uint8) Event {
	return Event{
		Frame:  frame,
		Target: target,
		Kind:   EventPolyPressure,
		Chan:   ch & 0x0F,
		A:      key & 0x7F,
		B:      pressure & 0x7F,
	}
}

// Canonical engine, spatial emitter, and 3D listener parameter IDs carried in Event.Aux for EventParam.
const (
	ParamGain     uint32 = 1
	ParamPan      uint32 = 2
	ParamPosX     uint32 = 3
	ParamPosY     uint32 = 4
	ParamPosZ     uint32 = 5
	ParamRefDist  uint32 = 6
	ParamMaxDist  uint32 = 7
	ParamRolloff  uint32 = 8
	ParamMute     uint32 = 9
	ParamRightX   uint32 = 10
	ParamRightY   uint32 = 11
	ParamRightZ   uint32 = 12
	ParamForwardX uint32 = 13
	ParamForwardY uint32 = 14
	ParamForwardZ uint32 = 15
	ParamUpX      uint32 = 16
	ParamUpY      uint32 = 17
	ParamUpZ      uint32 = 18
)

// ParamEvent constructs an engine/node parameter update EventParam.
func ParamEvent(frame uint64, target TargetID, paramID uint32, value float32) Event {
	return Event{
		Frame:  frame,
		Target: target,
		Kind:   EventParam,
		Value:  value,
		Aux:    paramID,
	}
}

// AllNotesOffEvent constructs an EventAllNotesOff for a single channel or all channels.
func AllNotesOffEvent(frame uint64, target TargetID, ch uint8, allChannels bool) Event {
	var flags uint8
	if allChannels {
		flags = EventAllChannelsFlag
	}
	return Event{
		Frame:  frame,
		Target: target,
		Kind:   EventAllNotesOff,
		Chan:   ch & 0x0F,
		B:      flags,
	}
}

// AllSoundOffEvent constructs an EventAllSoundOff (immediate silence).
func AllSoundOffEvent(frame uint64, target TargetID, ch uint8, allChannels bool) Event {
	var flags uint8
	if allChannels {
		flags = EventAllChannelsFlag
	}
	return Event{
		Frame:  frame,
		Target: target,
		Kind:   EventAllSoundOff,
		Chan:   ch & 0x0F,
		B:      flags,
	}
}

// ResetControllersEvent constructs a MIDI RP-015 Reset All Controllers (CC 121)
// event that resets modulation, expression, pedals, pitch bend, pressure, and
// RPN selection while preserving program, bank, volume, pan, reverb, and chorus.
func ResetControllersEvent(frame uint64, target TargetID, ch uint8, allChannels bool) Event {
	var flags uint8
	if allChannels {
		flags = EventAllChannelsFlag
	}
	return Event{
		Frame:  frame,
		Target: target,
		Kind:   EventResetControllers,
		Chan:   ch & 0x0F,
		B:      flags,
	}
}

// SystemResetEvent constructs a full GM/GS/XG power-on system reset across all
// 16 MIDI channels (restoring program 0, bank 0, volume 100, pan 64, reverb 40,
// chorus 0, RPN defaults, and controller defaults).
func SystemResetEvent(frame uint64, target TargetID) Event {
	return Event{
		Frame:  frame,
		Target: target,
		Kind:   EventSystemReset,
		B:      EventAllChannelsFlag,
	}
}

// Message is the rich control-side message representation. Control-side
// messages may allocate (e.g., SysEx slices, OSC addresses and arguments) and
// never cross onto the audio render path; they feed visual taps, OSC output,
// and control routers that emit fixed-size Events.
type Message interface {
	MessageTime() time.Duration
	isControlMessage()
}

// MIDIMessage represents a control-side MIDI event (including variable-length SysEx).
type MIDIMessage struct {
	Time  time.Duration
	Track uint16
	Event Event  // populated for channel voice messages; Event.Kind == EventInvalid for pure SysEx
	SysEx []byte // raw SysEx payload (excluding F0/F7 framing), nil for channel messages
}

func (m MIDIMessage) MessageTime() time.Duration { return m.Time }
func (MIDIMessage) isControlMessage()            {}

// OSCMessage represents a control-side Open Sound Control message before
// resolution to a render-side Event.
type OSCMessage struct {
	Time    time.Duration
	Address string
	Args    []any
}

func (m OSCMessage) MessageTime() time.Duration { return m.Time }
func (OSCMessage) isControlMessage()            {}

// TransportAction identifies a control-side transport state transition.
type TransportAction uint8

const (
	TransportPlay TransportAction = iota + 1
	TransportStop
	TransportSeek
	TransportLoop
	TransportRate
)

// TransportMessage notifies control-side subscribers of transport transitions.
type TransportMessage struct {
	Time        time.Duration
	Action      TransportAction
	Position    time.Duration
	LoopStart   time.Duration
	LoopEnd     time.Duration
	LoopEnabled bool
	Rate        float64
}

func (m TransportMessage) MessageTime() time.Duration { return m.Time }
func (TransportMessage) isControlMessage()            {}

// FramesToDuration converts a sample frame count at sampleRate Hz to a
// time.Duration without overflowing uint64, saturating at math.MaxInt64.
func FramesToDuration(frames uint64, sampleRate int) time.Duration {
	if sampleRate <= 0 {
		return 0
	}
	sr := uint64(sampleRate)
	sec := frames / sr
	rem := frames % sr
	const maxSec = uint64(math.MaxInt64) / uint64(time.Second)
	if sec > maxSec {
		return time.Duration(math.MaxInt64)
	}
	var remNs uint64
	if rem <= (math.MaxUint64-sr/2)/uint64(time.Second) {
		remNs = (rem*uint64(time.Second) + sr/2) / sr
	} else {
		remNs = uint64(math.Round(float64(rem) * float64(time.Second) / float64(sr)))
	}
	secNs := sec * uint64(time.Second)
	if secNs > uint64(math.MaxInt64)-remNs {
		return time.Duration(math.MaxInt64)
	}
	return time.Duration(secNs + remNs)
}

// DurationToFrames converts a non-negative time.Duration to the nearest sample
// frame at sampleRate Hz without intermediate overflow.
func DurationToFrames(d time.Duration, sampleRate int) uint64 {
	if d <= 0 || sampleRate <= 0 {
		return 0
	}
	sr := uint64(sampleRate)
	ns := uint64(d)
	sec := ns / uint64(time.Second)
	rem := ns % uint64(time.Second)
	return sec*sr + (rem*sr+uint64(time.Second)/2)/uint64(time.Second)
}

// FramesToSeconds converts a sample frame count to seconds.
func FramesToSeconds(frames uint64, sampleRate int) float64 {
	if sampleRate <= 0 {
		return 0
	}
	return float64(frames) / float64(sampleRate)
}

// SecondsToFrames converts non-negative seconds to the nearest sample frame.
func SecondsToFrames(seconds float64, sampleRate int) uint64 {
	if seconds <= 0 || sampleRate <= 0 || math.IsNaN(seconds) {
		return 0
	}
	if math.IsInf(seconds, 1) {
		return math.MaxUint64
	}
	return uint64(math.Round(seconds * float64(sampleRate)))
}
