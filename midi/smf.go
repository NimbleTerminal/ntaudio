// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package midi

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"sort"
	"time"

	"gitlab.com/gomidi/midi/v2/smf"
	"nimbleterminal.dev/ntaudio"
)

// TimedEvent pairs a render-side Event with its resolved SMF tick, track, and media timestamp.
type TimedEvent struct {
	Tick  uint64
	Time  time.Duration
	Track uint16
	Event ntaudio.Event
}

// File is an immutable, validated Standard MIDI File with merged tracks and a resolved TempoMap.
type File struct {
	format          uint16
	trackCount      int
	trackNames      []string
	tempoMap        *TempoMap
	events          []TimedEvent
	controlMessages []ntaudio.Message
	duration        time.Duration
	firstEventTick  uint64
	firstNoteTick   uint64
	hasNotes        bool
}

// Option customizes SMF loading.
type Option func(*loadConfig)

type loadConfig struct {
	limits Limits
	target ntaudio.TargetID
}

// WithLimits overrides default SMF resource limits.
func WithLimits(l Limits) Option {
	return func(c *loadConfig) { c.limits = l.withDefaults() }
}

// WithTarget assigns a default TargetID to parsed MIDI channel events.
func WithTarget(target ntaudio.TargetID) Option {
	return func(c *loadConfig) { c.target = target }
}

// Read reads and parses an SMF from r under configured limits.
func Read(r io.Reader, opts ...Option) (*File, error) {
	cfg := loadConfig{limits: DefaultLimits()}
	for _, opt := range opts {
		opt(&cfg)
	}
	lim := cfg.limits.withDefaults()
	lr := io.LimitReader(r, int64(lim.MaxFileBytes)+1)
	data, err := io.ReadAll(lr)
	if err != nil {
		return nil, err
	}
	if len(data) > lim.MaxFileBytes {
		return nil, ErrFileTooLarge
	}
	return Parse(data, opts...)
}

// Parse validates and parses raw SMF bytes under configured limits.
func Parse(data []byte, opts ...Option) (parsedFile *File, retErr error) {
	cfg := loadConfig{limits: DefaultLimits()}
	for _, opt := range opts {
		opt(&cfg)
	}
	lim := cfg.limits.withDefaults()

	if len(data) > lim.MaxFileBytes {
		return nil, ErrFileTooLarge
	}
	if err := prevalidateSMFContainer(data, lim); err != nil {
		return nil, err
	}

	// Recover any upstream parser panic on malformed SMF payloads.
	defer func() {
		if r := recover(); r != nil {
			parsedFile = nil
			retErr = fmt.Errorf("%w: parser panic recovered", ErrMalformedSMF)
		}
	}()

	s, err := smf.ReadFrom(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrMalformedSMF, err)
	}
	if len(s.Tracks) > lim.MaxTracks {
		return nil, ErrTooManyTracks
	}

	tm, err := extractTempoMap(s, lim)
	if err != nil {
		return nil, err
	}

	type rawEntry struct {
		tick  uint64
		track uint16
		order int
		msg   smf.Message
	}

	var entries []rawEntry
	trackNames := make([]string, len(s.Tracks))
	totalEvents := 0
	totalSysExBytes := 0
	var maxEndTick uint64
	order := 0

	for ti, tr := range s.Tracks {
		var absTick uint64
		for _, ev := range tr {
			totalEvents++
			if totalEvents > lim.MaxEvents {
				return nil, ErrTooManyEvents
			}
			// Guard uint64 overflow on pathological delta ticks.
			delta := uint64(ev.Delta)
			if absTick > math.MaxUint64-delta {
				return nil, ErrDurationTooLarge
			}
			absTick += delta
			if absTick > maxEndTick {
				maxEndTick = absTick
			}

			var name string
			if ev.Message.GetMetaTrackName(&name) && trackNames[ti] == "" {
				trackNames[ti] = name
			}

			var sysex []byte
			if ev.Message.GetSysEx(&sysex) {
				if len(sysex) > lim.MaxSysExBytes {
					return nil, ErrSysExTooLarge
				}
				totalSysExBytes += len(sysex)
				if totalSysExBytes > lim.MaxTotalSysExBytes {
					return nil, ErrSysExTooLarge
				}
			}

			entries = append(entries, rawEntry{
				tick:  absTick,
				track: uint16(ti),
				order: order,
				msg:   ev.Message,
			})
			order++
		}
	}

	sort.Slice(entries, func(i, j int) bool {
		if entries[i].tick != entries[j].tick {
			return entries[i].tick < entries[j].tick
		}
		if entries[i].track != entries[j].track {
			return entries[i].track < entries[j].track
		}
		return entries[i].order < entries[j].order
	})

	endDur, ok := tm.TicksToDuration(maxEndTick)
	if !ok || endDur > lim.MaxDuration {
		return nil, ErrDurationTooLarge
	}

	var timed []TimedEvent
	var controlMsgs []ntaudio.Message
	var bankMSB [16]uint8
	var bankLSB [16]uint8

	firstEventTick := uint64(0)
	hasAnyEvent := false
	firstNoteTick := uint64(0)
	hasNotes := false

	for _, ent := range entries {
		evTime, ok := tm.TicksToDuration(ent.tick)
		if !ok || evTime > lim.MaxDuration {
			return nil, ErrDurationTooLarge
		}
		if !hasAnyEvent && !ent.msg.IsMeta() {
			firstEventTick = ent.tick
			hasAnyEvent = true
		}
		if !hasAnyEvent && ent.tick > 0 && ent.msg.IsMeta() {
			// Track initial region meta offset when no earlier events exist.
			var bpm float64
			if ent.msg.GetMetaTempo(&bpm) {
				firstEventTick = ent.tick
				hasAnyEvent = true
			}
		}

		m := ent.msg
		var ch, k, v, cc, val, prog uint8
		var relPB int16
		var absPB uint16
		var sysex []byte

		switch {
		case m.GetNoteOn(&ch, &k, &v):
			ev := ntaudio.NoteOnEvent(0, cfg.target, ch, k, v)
			if v > 0 && !hasNotes {
				firstNoteTick = ent.tick
				hasNotes = true
			}
			timed = append(timed, TimedEvent{Tick: ent.tick, Time: evTime, Track: ent.track, Event: ev})
			controlMsgs = append(controlMsgs, ntaudio.MIDIMessage{Time: evTime, Track: ent.track, Event: ev})

		case m.GetNoteOff(&ch, &k, &v):
			ev := ntaudio.NoteOffEvent(0, cfg.target, ch, k, v)
			timed = append(timed, TimedEvent{Tick: ent.tick, Time: evTime, Track: ent.track, Event: ev})
			controlMsgs = append(controlMsgs, ntaudio.MIDIMessage{Time: evTime, Track: ent.track, Event: ev})

		case m.GetControlChange(&ch, &cc, &val):
			c := ch & 0x0F
			if cc == ntaudio.CCBankSelectMSB {
				bankMSB[c] = val & 0x7F
			} else if cc == ntaudio.CCBankSelectLSB {
				bankLSB[c] = val & 0x7F
			}
			ev := ntaudio.CCEvent(0, cfg.target, c, cc, val)
			timed = append(timed, TimedEvent{Tick: ent.tick, Time: evTime, Track: ent.track, Event: ev})
			controlMsgs = append(controlMsgs, ntaudio.MIDIMessage{Time: evTime, Track: ent.track, Event: ev})

		case m.GetProgramChange(&ch, &prog):
			c := ch & 0x0F
			ev := ntaudio.ProgramBankEvent(0, cfg.target, c, bankMSB[c], bankLSB[c], prog)
			timed = append(timed, TimedEvent{Tick: ent.tick, Time: evTime, Track: ent.track, Event: ev})
			controlMsgs = append(controlMsgs, ntaudio.MIDIMessage{Time: evTime, Track: ent.track, Event: ev})

		case m.GetPitchBend(&ch, &relPB, &absPB):
			ev := ntaudio.PitchBendEvent(0, cfg.target, ch, absPB)
			timed = append(timed, TimedEvent{Tick: ent.tick, Time: evTime, Track: ent.track, Event: ev})
			controlMsgs = append(controlMsgs, ntaudio.MIDIMessage{Time: evTime, Track: ent.track, Event: ev})

		case m.GetAfterTouch(&ch, &val):
			ev := ntaudio.ChannelPressureEvent(0, cfg.target, ch, val)
			timed = append(timed, TimedEvent{Tick: ent.tick, Time: evTime, Track: ent.track, Event: ev})
			controlMsgs = append(controlMsgs, ntaudio.MIDIMessage{Time: evTime, Track: ent.track, Event: ev})

		case m.GetPolyAfterTouch(&ch, &k, &val):
			ev := ntaudio.PolyPressureEvent(0, cfg.target, ch, k, val)
			timed = append(timed, TimedEvent{Tick: ent.tick, Time: evTime, Track: ent.track, Event: ev})
			controlMsgs = append(controlMsgs, ntaudio.MIDIMessage{Time: evTime, Track: ent.track, Event: ev})

		case m.GetSysEx(&sysex):
			cp := make([]byte, len(sysex))
			copy(cp, sysex)
			controlMsgs = append(controlMsgs, ntaudio.MIDIMessage{
				Time:  evTime,
				Track: ent.track,
				SysEx: cp,
			})
			if isSystemResetSysEx(cp) {
				bankMSB = [16]uint8{}
				bankLSB = [16]uint8{}
				rst := ntaudio.SystemResetEvent(0, cfg.target)
				off := ntaudio.AllNotesOffEvent(0, cfg.target, 0, true)
				timed = append(timed,
					TimedEvent{Tick: ent.tick, Time: evTime, Track: ent.track, Event: rst},
					TimedEvent{Tick: ent.tick, Time: evTime, Track: ent.track, Event: off},
				)
			}
		}
		if len(timed) > lim.MaxEvents {
			return nil, ErrTooManyEvents
		}
	}

	return &File{
		format:          s.Format(),
		trackCount:      len(s.Tracks),
		trackNames:      trackNames,
		tempoMap:        tm,
		events:          timed,
		controlMessages: controlMsgs,
		duration:        endDur,
		firstEventTick:  firstEventTick,
		firstNoteTick:   firstNoteTick,
		hasNotes:        hasNotes,
	}, nil
}

func prevalidateSMFContainer(data []byte, lim Limits) error {
	// Minimum valid SMF header: "MThd" (4) + len (4, >=6) + format(2) + ntrks(2) + division(2) = 14 bytes
	if len(data) < 14 {
		return ErrMalformedSMF
	}
	if string(data[0:4]) != "MThd" {
		return ErrMalformedSMF
	}
	hdrLen := binary.BigEndian.Uint32(data[4:8])
	if hdrLen < 6 || uint64(8)+uint64(hdrLen) > uint64(len(data)) {
		return ErrMalformedSMF
	}
	format := binary.BigEndian.Uint16(data[8:10])
	if format > 2 {
		return ErrMalformedSMF
	}
	numTracks := int(binary.BigEndian.Uint16(data[10:12]))
	if numTracks > lim.MaxTracks {
		return ErrTooManyTracks
	}
	division := binary.BigEndian.Uint16(data[12:14])
	if division == 0 {
		return ErrMalformedSMF
	}
	if (division & 0x8000) != 0 {
		fpsByte := int8(division >> 8)
		tpf := division & 0x00FF
		if tpf == 0 || (fpsByte != -24 && fpsByte != -25 && fpsByte != -29 && fpsByte != -30) {
			return ErrMalformedSMF
		}
	}

	// Bound actual MTrk count before handing bytes to gomidi/smf, without rejecting
	// real-world files that carry trailing padding bytes or mismatched header ntrks.
	off := int(8 + hdrLen)
	seenTracks := 0
	for off+8 <= len(data) {
		chunkID := string(data[off : off+4])
		chunkLen := binary.BigEndian.Uint32(data[off+4 : off+8])
		if uint64(chunkLen) > uint64(len(data)-(off+8)) {
			break
		}
		if chunkID == "MTrk" {
			seenTracks++
			if seenTracks > lim.MaxTracks {
				return ErrTooManyTracks
			}
		}
		off += 8 + int(chunkLen)
	}
	return nil
}

func extractTempoMap(s *smf.SMF, lim Limits) (*TempoMap, error) {
	if ppq, ok := s.TimeFormat.(smf.MetricTicks); ok {
		var raw []rawTempo
		order := 0
		total := 0
		for _, tr := range s.Tracks {
			var absTick uint64
			for _, ev := range tr {
				total++
				if total > lim.MaxEvents {
					return nil, ErrTooManyEvents
				}
				delta := uint64(ev.Delta)
				if absTick > math.MaxUint64-delta {
					return nil, ErrDurationTooLarge
				}
				absTick += delta
				var bpm float64
				if ev.Message.GetMetaTempo(&bpm) && bpm > 0 && !math.IsNaN(bpm) && !math.IsInf(bpm, 0) {
					us := uint64(math.Round(60_000_000.0 / bpm))
					if us < 1 {
						us = 1
					}
					if us > math.MaxUint32 {
						us = math.MaxUint32
					}
					raw = append(raw, rawTempo{
						tick:        absTick,
						order:       order,
						microsPerQN: uint32(us),
					})
				}
				order++
			}
		}
		return buildMetricTempoMap(uint16(ppq), raw)
	}

	if tc, ok := s.TimeFormat.(smf.TimeCode); ok {
		fps := float64(tc.FramesPerSecond)
		if tc.FramesPerSecond == 29 {
			fps = 29.97
		}
		return buildSMPTETempoMap(fps, uint16(tc.SubFrames))
	}

	return nil, ErrMalformedSMF
}

// isSystemResetSysEx checks for standard Universal GM/GM2, Yamaha XG, or Roland GS System On messages.
func isSystemResetSysEx(payload []byte) bool {
	// Universal Non-Realtime GM System On: 7E <dev> 09 01 (or GM2: 09 03)
	if len(payload) == 4 && payload[0] == 0x7E && payload[2] == 0x09 && (payload[3] == 0x01 || payload[3] == 0x03) {
		return true
	}
	// Yamaha XG System On: 43 1n 4C 00 00 7E 00
	if len(payload) == 7 && payload[0] == 0x43 && (payload[1]&0xF0) == 0x10 &&
		payload[2] == 0x4C && payload[3] == 0x00 && payload[4] == 0x00 && payload[5] == 0x7E && payload[6] == 0x00 {
		return true
	}
	// Roland GS Reset: 41 1n 42 12 40 00 7F 00 41
	if len(payload) == 9 && payload[0] == 0x41 && (payload[1]&0xF0) == 0x10 &&
		payload[2] == 0x42 && payload[3] == 0x12 && payload[4] == 0x40 && payload[5] == 0x00 && payload[6] == 0x7F && payload[7] == 0x00 {
		return true
	}
	return false
}

// Format returns the SMF format (0, 1, or 2).
func (f *File) Format() uint16 { return f.format }

// TrackCount returns the number of SMF tracks.
func (f *File) TrackCount() int { return f.trackCount }

// TrackNames returns a copy of the per-track name strings.
func (f *File) TrackNames() []string {
	out := make([]string, len(f.trackNames))
	copy(out, f.trackNames)
	return out
}

// TempoMap returns the resolved TempoMap.
func (f *File) TempoMap() *TempoMap { return f.tempoMap }

// Duration returns the total timeline duration of the SMF through EndOfTrack.
func (f *File) Duration() time.Duration { return f.duration }

// FirstNoteTime returns the timestamp of the first NoteOn(vel>0), or 0 if none.
func (f *File) FirstNoteTime() time.Duration {
	if !f.hasNotes {
		return 0
	}
	d, _ := f.tempoMap.TicksToDuration(f.firstNoteTick)
	return d
}

// Events returns the merged, chronologically sorted slice of render-side TimedEvents.
// Callers must treat the returned slice as read-only.
func (f *File) Events() []TimedEvent { return f.events }

// ControlMessages returns the merged control-side Message stream (including SysEx).
func (f *File) ControlMessages() []ntaudio.Message { return f.controlMessages }

// WithoutLeadingSilence returns a new File shifted so the first NoteOn occurs at
// tick 0 / time 0 while preserving any preceding tempo, program, bank, pitch-bend,
// and controller setup events clamped to tick 0. Useful for DAW region exports
// that carry multi-minute timeline bar offsets.
func (f *File) WithoutLeadingSilence() *File {
	offsetTick := f.firstNoteTick
	if !f.hasNotes {
		offsetTick = f.firstEventTick
	}
	if offsetTick == 0 {
		return f
	}
	offsetDur, _ := f.tempoMap.TicksToDuration(offsetTick)
	shiftedTM := f.tempoMap.shiftedFromTick(offsetTick)

	evs := make([]TimedEvent, len(f.events))
	for i, te := range f.events {
		var newTick uint64
		if te.Tick > offsetTick {
			newTick = te.Tick - offsetTick
		}
		newTime, _ := shiftedTM.TicksToDuration(newTick)
		evs[i] = TimedEvent{
			Tick:  newTick,
			Time:  newTime,
			Track: te.Track,
			Event: te.Event,
		}
	}

	msgs := make([]ntaudio.Message, len(f.controlMessages))
	for i, m := range f.controlMessages {
		if mm, ok := m.(ntaudio.MIDIMessage); ok {
			if mm.Time > offsetDur {
				mm.Time -= offsetDur
			} else {
				mm.Time = 0
			}
			msgs[i] = mm
		} else {
			msgs[i] = m
		}
	}

	newDur := time.Duration(0)
	if f.duration > offsetDur {
		newDur = f.duration - offsetDur
	}
	if len(evs) > 0 && evs[len(evs)-1].Time > newDur {
		newDur = evs[len(evs)-1].Time
	}

	return &File{
		format:          f.format,
		trackCount:      f.trackCount,
		trackNames:      f.TrackNames(),
		tempoMap:        shiftedTM,
		events:          evs,
		controlMessages: msgs,
		duration:        newDur,
		firstEventTick:  0,
		firstNoteTick:   0,
		hasNotes:        f.hasNotes,
	}
}
