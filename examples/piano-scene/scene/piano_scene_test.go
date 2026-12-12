// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package scene

import (
	"testing"
	"time"

	"nimbleterminal.dev/ntaudio/inst/sf2"
	"nimbleterminal.dev/ntaudio/internal/testutil"
	"nimbleterminal.dev/ntaudio/midi"
	"nimbleterminal.dev/ntaudio/osc"
	"nimbleterminal.dev/ntaudio/output"
	"nimbleterminal.dev/ntaudio/output/offline"
)

func TestPianoSceneFullRecordingSyncSpatialWalkAndOSC(t *testing.T) {
	song, err := midi.Parse(testutil.MinimalFixtureSMF())
	if err != nil {
		t.Fatal(err)
	}
	font, err := sf2.ParseSoundFont(testutil.MinimalPianoSF2())
	if err != nil {
		t.Fatal(err)
	}

	sess, err := NewSession(Config{
		Song: song,
		Font: font,
	})
	if err != nil {
		t.Fatal(err)
	}

	out := offline.New()
	if err := out.Start(sess.Engine(), output.Config{SampleRate: 48000, PeriodFrames: 512}); err != nil {
		t.Fatal(err)
	}
	defer out.Stop()
	sess.BindClock(out.Clock())

	// Start playback and adjust emitter gain via OSC just like an external client:
	if err := sess.Router().DispatchPacket(osc.NewMessage("/transport/play"), nil); err != nil {
		t.Fatal(err)
	}
	if err := sess.Router().DispatchPacket(osc.NewMessage("/emitter/piano/gain", osc.Float32(0.9)), nil); err != nil {
		t.Fatal(err)
	}

	left := make([]float32, 512) // ~93.75 Hz display/audio cadence (10.67 ms)
	right := make([]float32, 512)

	// Walk listener around piano while stepping full recording:
	var sawActiveKey bool
	var leftEarDominated, rightEarDominated bool
	var finalSnap VisualSnapshot

	for step := 0; step < 120; step++ {
		if step < 60 {
			// Turn head -60 deg left -> piano is to listener's RIGHT (+X_listener):
			sess.OrbitListener(0, 2.5, -60)
		} else {
			// Turn head +60 deg right -> piano is to listener's LEFT (-X_listener):
			sess.OrbitListener(0, 2.5, +60)
		}
		finalSnap = sess.StepFrame(out.Clock())
		if err := out.Step(left, right); err != nil {
			t.Fatal(err)
		}
		if finalSnap.ActiveKeyCount > 0 {
			sawActiveKey = true
		}
		if step > 10 && step < 50 && finalSnap.PeakR > finalSnap.PeakL*1.5 && finalSnap.PeakR > 0.005 {
			rightEarDominated = true
		}
		if step > 70 && finalSnap.PeakL > finalSnap.PeakR*1.5 && finalSnap.PeakL > 0.005 {
			leftEarDominated = true
		}
	}

	if !sawActiveKey {
		t.Fatal("expected 3D piano keys to depress during recording playback")
	}
	if !rightEarDominated || !leftEarDominated {
		t.Fatalf("expected head rotation to localize piano to Right (%v) then Left (%v)", rightEarDominated, leftEarDominated)
	}
	if finalSnap.MaxSyncDelta >= (time.Second / 60) {
		t.Fatalf("MaxSyncDelta = %v; want < 1 display frame (16.67ms)", finalSnap.MaxSyncDelta)
	}
}
