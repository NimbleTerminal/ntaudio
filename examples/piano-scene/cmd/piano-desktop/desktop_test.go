// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"nimbleterminal.dev/ntaudio/internal/testutil"
	"nimbleterminal.dev/ntaudio/osc"
	"nimbleterminal.dev/ntaudio/osc/udp"
	"nimbleterminal.dev/ntaudio/output/miniaudio"
)

func TestDesktopPianoSceneFullRecordingSyncAndOSC(t *testing.T) {
	dir := t.TempDir()
	midiPath := filepath.Join(dir, "song.mid")
	sf2Path := filepath.Join(dir, "piano.sf2")
	if err := os.WriteFile(midiPath, testutil.MinimalFixtureSMF(), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sf2Path, testutil.MinimalPianoSF2(), 0o644); err != nil {
		t.Fatal(err)
	}

	var oscAddr string
	if probe, err := net.ListenPacket("udp", "127.0.0.1:0"); err == nil {
		oscAddr = probe.LocalAddr().String()
		_ = probe.Close()
	}

	var out bytes.Buffer
	args := []string{
		"--midi", midiPath,
		"--sf2", sf2Path,
		"--null",
		"--headless",
		"--fps", "90",
		"--json",
	}
	useOSC := oscAddr != ""
	if useOSC {
		args = append(args, "--osc", oscAddr, "--duration", "900ms")
	}

	doneCh := make(chan error, 1)
	go func() {
		doneCh <- run(args, &out)
	}()

	if useOSC {
		time.Sleep(80 * time.Millisecond)
		if cli, err := udp.Dial(oscAddr); err == nil {
			_ = cli.Send(osc.NewMessage("/emitter/piano/gain", osc.Float32(0.85)))
			_ = cli.Close()
		} else if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
			useOSC = false
		}
	}

	if err := <-doneCh; err != nil {
		if errors.Is(err, miniaudio.ErrUnsupportedPlatform) {
			t.Skipf("skipping under CGO_ENABLED=0: %v", err)
		}
		t.Fatalf("piano-desktop run: %v", err)
	}

	var rep DesktopDemoReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("unmarshal DesktopDemoReport: %v\nraw:\n%s", err, out.String())
	}
	if rep.Underruns != 0 {
		t.Fatalf("expected 0 underruns, got %+v", rep)
	}
	if rep.EventsSynced == 0 {
		t.Fatalf("expected synced musical events, got %+v", rep)
	}
	// The reported error grows with the time between two steps, which on a busy
	// machine is the scheduler's doing. The test in ../../scene holds it to
	// one display frame on a clock it steps itself; here, only catch a stall.
	if rep.MaxSyncErrorMs >= 150 {
		t.Fatalf("MaxSyncErrorMs = %.2f ms; want < 150 ms", rep.MaxSyncErrorMs)
	}
	if !rep.SawRightDominance || !rep.SawLeftDominance {
		t.Fatalf("expected spatial L/R localization during auto-orbit, got %+v", rep)
	}
	if useOSC && rep.OSCPackets == 0 {
		t.Fatalf("expected external OSC packet to be processed, got %+v", rep)
	}
}

func TestDesktopInteractiveWASDQESpaceAndQuitKeys(t *testing.T) {
	dir := t.TempDir()
	midiPath := filepath.Join(dir, "song.mid")
	sf2Path := filepath.Join(dir, "piano.sf2")
	if err := os.WriteFile(midiPath, testutil.MinimalFixtureSMF(), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sf2Path, testutil.MinimalPianoSF2(), 0o644); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	args := []string{
		"--midi", midiPath,
		"--sf2", sf2Path,
		"--null",
		"--headless",
		"--fps", "90",
		"--duration", "5s",
		"--json",
	}
	// Feed WASD walk, Q/E head turn, Space pause/play, and X quit:
	keys := bytes.NewReader([]byte("wdaeq  x"))
	t0 := time.Now()
	if err := runWithStdin(args, keys, &out); err != nil {
		if errors.Is(err, miniaudio.ErrUnsupportedPlatform) {
			t.Skipf("skipping under CGO_ENABLED=0: %v", err)
		}
		t.Fatalf("runWithStdin failed: %v", err)
	}
	if elapsed := time.Since(t0); elapsed > 2*time.Second {
		t.Fatalf("expected 'x' quit key to exit promptly (< 2s vs 5s duration), took %v", elapsed)
	}
}

func TestDesktopExtremeFPSClampedWithoutTickerPanic(t *testing.T) {
	dir := t.TempDir()
	midiPath := filepath.Join(dir, "song.mid")
	sf2Path := filepath.Join(dir, "piano.sf2")
	if err := os.WriteFile(midiPath, testutil.MinimalFixtureSMF(), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sf2Path, testutil.MinimalPianoSF2(), 0o644); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	args := []string{
		"--midi", midiPath,
		"--sf2", sf2Path,
		"--null",
		"--headless",
		"--fps", "2000000000",
		"--duration", "35ms",
		"--json",
	}
	if err := run(args, &out); err != nil {
		if errors.Is(err, miniaudio.ErrUnsupportedPlatform) {
			t.Skipf("skipping under CGO_ENABLED=0: %v", err)
		}
		t.Fatalf("run with extreme --fps failed: %v", err)
	}
	var rep DesktopDemoReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("unmarshal report: %v", err)
	}
	if rep.DisplayHz != 1000 {
		t.Fatalf("expected DisplayHz clamped to 1000, got %d", rep.DisplayHz)
	}
}
