// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package midi

import (
	"bytes"
	"errors"
	"testing"
	"time"

	"gitlab.com/gomidi/midi/v2/smf"
	"nimbleterminal.dev/ntaudio"
)

// buildTestSMF constructs a multi-track SMF in memory for deterministic unit tests.
func buildTestSMF(t *testing.T, nonZeroTempoOffset uint32) []byte {
	t.Helper()
	s := smf.NewSMF1()
	s.TimeFormat = smf.MetricTicks(480)

	var tr0 smf.Track
	tr0.Add(0, smf.MetaTrackSequenceName("Conductor"))
	// Place first tempo at nonZeroTempoOffset to exercise D9 (120 BPM default prior to first MetaTempo).
	tr0.Add(nonZeroTempoOffset, smf.MetaTempo(60.0)) // 1,000,000 us/QN = 1s per 480 ticks
	tr0.Close(0)
	if err := s.Add(tr0); err != nil {
		t.Fatal(err)
	}

	var tr1 smf.Track
	tr1.Add(0, smf.MetaTrackSequenceName("Piano"))
	// GM System On SysEx
	tr1.Add(0, smf.Message{0xF0, 0x7E, 0x7F, 0x09, 0x01, 0xF7})
	// Sustain down at tick nonZeroTempoOffset
	tr1.Add(nonZeroTempoOffset, smf.Message{0xB0, ntaudio.CCSustainPedal, 127})
	// NoteOn C4 vel=96 at nonZeroTempoOffset + 480
	tr1.Add(480, smf.Message{0x90, 60, 96})
	// NoteOn C4 vel=0 (running-status release) 480 ticks later
	tr1.Add(480, smf.Message{0x90, 60, 0})
	// Sustain up
	tr1.Add(0, smf.Message{0xB0, ntaudio.CCSustainPedal, 0})
	tr1.Close(0)
	if err := s.Add(tr1); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	if _, err := s.WriteTo(&buf); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestParseMultiTrackTempoOffsetAndTrimSilence(t *testing.T) {
	// First 960 ticks @ implicit 120 BPM = 1.0s; then 60 BPM from tick 960.
	// NoteOn at tick 960+480 = 1440 -> 1.0s + 1.0s = 2.0s.
	// NoteOff(vel=0) at tick 1920 -> 1.0s + 2.0s = 3.0s.
	raw := buildTestSMF(t, 960)
	f, err := Parse(raw, WithTarget(3))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if f.Format() != 1 || f.TrackCount() != 2 {
		t.Fatalf("Format=%d TrackCount=%d, want 1, 2", f.Format(), f.TrackCount())
	}
	if f.FirstNoteTime() != 2*time.Second {
		t.Fatalf("FirstNoteTime = %v, want 2s", f.FirstNoteTime())
	}
	if f.Duration() != 3*time.Second {
		t.Fatalf("Duration = %v, want 3s", f.Duration())
	}

	// Verify GM SysEx stayed on ControlMessages AND produced reset events.
	foundSysEx := false
	for _, cm := range f.ControlMessages() {
		if mm, ok := cm.(ntaudio.MIDIMessage); ok && len(mm.SysEx) > 0 {
			foundSysEx = true
		}
	}
	if !foundSysEx {
		t.Fatal("expected SysEx in ControlMessages")
	}

	var sawNoteOn, sawNoteOff bool
	for _, te := range f.Events() {
		if te.Event.Target != 3 {
			t.Fatalf("event target = %d, want 3", te.Event.Target)
		}
		if te.Event.Kind == ntaudio.EventNoteOn && te.Event.A == 60 {
			sawNoteOn = true
			if te.Time != 2*time.Second {
				t.Fatalf("NoteOn time = %v, want 2s", te.Time)
			}
		}
		if te.Event.Kind == ntaudio.EventNoteOff && te.Event.A == 60 {
			sawNoteOff = true
			if te.Time != 3*time.Second {
				t.Fatalf("NoteOff time = %v, want 3s", te.Time)
			}
		}
	}
	if !sawNoteOn || !sawNoteOff {
		t.Fatalf("sawNoteOn=%v sawNoteOff=%v, want both true", sawNoteOn, sawNoteOff)
	}

	// Verify WithoutLeadingSilence shifts NoteOn to t=0 while keeping 60 BPM tempo (1s note length) and CC64=127 at t=0.
	trimmed := f.WithoutLeadingSilence()
	if trimmed.FirstNoteTime() != 0 {
		t.Fatalf("trimmed FirstNoteTime = %v, want 0", trimmed.FirstNoteTime())
	}
	if trimmed.Duration() != time.Second {
		t.Fatalf("trimmed Duration = %v, want 1s", trimmed.Duration())
	}
	var sawPedalAtZero, sawTrimmedNoteOffAt1s bool
	for _, te := range trimmed.Events() {
		if te.Event.Kind == ntaudio.EventCC && te.Event.A == ntaudio.CCSustainPedal && te.Event.B == 127 && te.Time == 0 {
			sawPedalAtZero = true
		}
		if te.Event.Kind == ntaudio.EventNoteOff && te.Event.A == 60 && te.Time == time.Second {
			sawTrimmedNoteOffAt1s = true
		}
	}
	if !sawPedalAtZero || !sawTrimmedNoteOffAt1s {
		t.Fatalf("trimmed events missing pedal@0 (%v) or noteOff@1s (%v)", sawPedalAtZero, sawTrimmedNoteOffAt1s)
	}
}

func TestLimitsEnforced(t *testing.T) {
	raw := buildTestSMF(t, 0)

	if _, err := Parse(raw, WithLimits(Limits{MaxFileBytes: 10})); !errors.Is(err, ErrFileTooLarge) {
		t.Fatalf("expected ErrFileTooLarge, got %v", err)
	}
	if _, err := Parse(raw, WithLimits(Limits{MaxTracks: 1})); !errors.Is(err, ErrTooManyTracks) {
		t.Fatalf("expected ErrTooManyTracks, got %v", err)
	}
	if _, err := Parse(raw, WithLimits(Limits{MaxEvents: 3})); !errors.Is(err, ErrTooManyEvents) {
		t.Fatalf("expected ErrTooManyEvents, got %v", err)
	}
	if _, err := Parse(raw, WithLimits(Limits{MaxSysExBytes: 2})); !errors.Is(err, ErrSysExTooLarge) {
		t.Fatalf("expected ErrSysExTooLarge, got %v", err)
	}
	if _, err := Parse(raw, WithLimits(Limits{MaxDuration: 500 * time.Millisecond})); !errors.Is(err, ErrDurationTooLarge) {
		t.Fatalf("expected ErrDurationTooLarge, got %v", err)
	}

	// Hostile header claiming 50,000 tracks in 14 bytes must fail prevalidation without allocating.
	hostile := []byte{'M', 'T', 'h', 'd', 0, 0, 0, 6, 0, 1, 0xC3, 0x50, 0x01, 0xE0}
	if _, err := Parse(hostile); !errors.Is(err, ErrTooManyTracks) {
		t.Fatalf("expected ErrTooManyTracks on hostile MThd, got %v", err)
	}

	// Pass 3 Nit 1 regression: real-world SMF files with trailing padding bytes after
	// the last MTrk must not be rejected by prevalidation.
	withTrailing := append(append([]byte(nil), raw...), 0x00, 0x00, 0x00)
	if _, err := Parse(withTrailing); err != nil {
		t.Fatalf("expected SMF with trailing padding bytes to parse, got %v", err)
	}
}

func TestGMSystemResetSysExClearsTrackedBank(t *testing.T) {
	// Pass 4 Finding 2 regression: CC0=8 -> PC 4 -> GM System On SysEx -> PC 0
	// must stamp bankMSB=0 (not stale bank 8) onto the post-reset ProgramBankEvent!
	s := smf.New()
	s.TimeFormat = smf.MetricTicks(480)
	var tr smf.Track
	tr.Add(0, smf.Message{0xB0, ntaudio.CCBankSelectMSB, 8})
	tr.Add(0, smf.Message{0xB0, ntaudio.CCBankSelectLSB, 3})
	tr.Add(0, smf.Message{0xC0, 4})                              // PC 4 in Bank 8:3
	tr.Add(480, smf.Message{0xF0, 0x7E, 0x7F, 0x09, 0x01, 0xF7}) // GM System On
	tr.Add(480, smf.Message{0xC0, 0})                            // PC 0 must be in GM Bank 0:0!
	tr.Close(0)
	_ = s.Add(tr)

	var buf bytes.Buffer
	_, _ = s.WriteTo(&buf)
	f, err := Parse(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}

	var progs []ntaudio.Event
	for _, te := range f.Events() {
		if te.Event.Kind == ntaudio.EventProgram {
			progs = append(progs, te.Event)
		}
	}
	if len(progs) != 2 {
		t.Fatalf("expected 2 Program events, got %d", len(progs))
	}
	if progs[0].B != 8 || (progs[0].Aux&0x7F) != 3 {
		t.Fatalf("pre-reset PC bank = %d:%d, want 8:3", progs[0].B, progs[0].Aux&0x7F)
	}
	if progs[1].B != 0 || (progs[1].Aux&0x7F) != 0 {
		t.Fatalf("post-GM-reset PC carried stale bank %d:%d, want 0:0", progs[1].B, progs[1].Aux&0x7F)
	}
}

func TestSystemResetSysExExpansionRespectsMaxEvents(t *testing.T) {
	// Each GM System On SysEx expands into 2 TimedEvents (SystemReset + AllNotesOff).
	// 3 GM System On SysEx messages + EndOfTrack = 4 raw SMF events, but 6 TimedEvents;
	// WithLimits(MaxEvents: 5) must reject with ErrTooManyEvents so len(Events()) <= MaxEvents always holds.
	var trk bytes.Buffer
	gmSysOn := []byte{0x00, 0xF0, 0x05, 0x7E, 0x7F, 0x09, 0x01, 0xF7}
	for i := 0; i < 3; i++ {
		trk.Write(gmSysOn)
	}
	trk.Write([]byte{0x00, 0xFF, 0x2F, 0x00})

	var raw bytes.Buffer
	raw.Write([]byte{'M', 'T', 'h', 'd', 0, 0, 0, 6, 0, 0, 0, 1, 0x01, 0xE0})
	raw.Write([]byte{'M', 'T', 'r', 'k', 0, 0, 0, byte(trk.Len())})
	raw.Write(trk.Bytes())

	_, err := Parse(raw.Bytes(), WithLimits(Limits{MaxEvents: 5}))
	if !errors.Is(err, ErrTooManyEvents) {
		t.Fatalf("expected ErrTooManyEvents for 6 expanded TimedEvents under MaxEvents=5, got %v", err)
	}
	f, err := Parse(raw.Bytes(), WithLimits(Limits{MaxEvents: 6}))
	if err != nil {
		t.Fatalf("expected Parse success under MaxEvents=6, got %v", err)
	}
	if len(f.Events()) != 6 {
		t.Fatalf("expected 6 TimedEvents, got %d", len(f.Events()))
	}
}
