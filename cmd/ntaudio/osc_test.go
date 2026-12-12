// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"nimbleterminal.dev/ntaudio/internal/testutil"
	"nimbleterminal.dev/ntaudio/osc"
	"nimbleterminal.dev/ntaudio/osc/udp"
	"nimbleterminal.dev/ntaudio/osc/ws"
	"nimbleterminal.dev/ntaudio/output/miniaudio"
)

func TestOSCBridgeBidirectionalRelayAndDescribe(t *testing.T) {
	bridge, err := StartOSCBridge("127.0.0.1:0", "127.0.0.1:0", "", false)
	if err != nil {
		if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
			t.Skipf("loopback sockets blocked by sandbox: %v", err)
		}
		t.Fatalf("StartOSCBridge: %v", err)
	}
	defer bridge.Close()

	router := osc.NewRouter(osc.RouterConfig{})
	router.RegisterInstrument("piano", 0)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	wsCli, err := ws.Dial(ctx, bridge.WSURL(), router, nil)
	if err != nil {
		if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
			t.Skipf("loopback dial blocked by sandbox: %v", err)
		}
		t.Fatalf("ws.Dial bridge: %v", err)
	}
	defer wsCli.Close()

	udpCli, err := udp.Dial(bridge.UDPAddr())
	if err != nil {
		t.Fatalf("udp.Dial bridge: %v", err)
	}
	defer udpCli.Close()

	// Send /inst/piano/note + /ntaudio/describe from external UDP client -> bridge -> WS client -> reply back to UDP client!
	if err := udpCli.Send(osc.NewMessage("/inst/piano/note", osc.Int32(60), osc.Int32(105))); err != nil {
		t.Fatalf("udpCli.Send note: %v", err)
	}
	if err := udpCli.Send(osc.NewMessage(osc.DescribeRequestAddress)); err != nil {
		t.Fatalf("udpCli.Send describe: %v", err)
	}

	_ = udpCli.Conn().SetReadDeadline(time.Now().Add(2 * time.Second))
	replyPkt, err := udpCli.ReadPacket()
	if err != nil {
		t.Fatalf("udpCli.ReadPacket describe reply via bridge: %v", err)
	}
	docs, err := osc.ParseDescribeReply(replyPkt)
	if err != nil || len(docs) == 0 {
		t.Fatalf("ParseDescribeReply via bridge: len=%d err=%v", len(docs), err)
	}
}

func TestDesktopPlayControlledByExternalOSCClient(t *testing.T) {
	// Reserve an ephemeral loopback UDP port first:
	probe, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
			t.Skipf("loopback UDP unavailable in sandbox: %v", err)
		}
		t.Fatal(err)
	}
	oscListenAddr := probe.LocalAddr().String()
	_ = probe.Close()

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
	doneCh := make(chan error, 1)
	go func() {
		doneCh <- runPlay([]string{
			midiPath,
			"--sf2", sf2Path,
			"--null",
			"--no-autoplay",
			"--osc", oscListenAddr,
			"--duration", "450ms",
			"--json",
		}, &out)
	}()

	time.Sleep(80 * time.Millisecond)

	cli, err := udp.Dial(oscListenAddr)
	if err != nil {
		if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
			<-doneCh
			t.Skipf("UDP dial blocked by sandbox: %v", err)
		}
		t.Fatalf("udp.Dial: %v", err)
	}
	defer cli.Close()

	_ = cli.Send(osc.NewMessage("/transport/play"))
	_ = cli.Send(osc.NewMessage("/inst/piano/note", osc.Int32(60), osc.Int32(120), osc.Float32(0.15)))
	_ = cli.Send(osc.NewMessage("/emitter/piano/gain", osc.Float32(0.95)))
	_ = cli.Send(osc.NewMessage(osc.DescribeRequestAddress))

	if err := <-doneCh; err != nil {
		if errors.Is(err, miniaudio.ErrUnsupportedPlatform) {
			t.Skipf("skipping under CGO_ENABLED=0: %v", err)
		}
		t.Fatalf("runPlay with --osc: %v", err)
	}

	var rep PlayReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("unmarshal PlayReport: %v\nraw:\n%s", err, out.String())
	}
	if rep.OSCPackets < 3 {
		t.Fatalf("expected >= 3 received OSC packets, got %+v", rep)
	}
	if rep.PeakSample <= 0.001 {
		t.Fatalf("expected audible output from OSC-triggered playback, got peak=%f", rep.PeakSample)
	}
	if rep.Underruns != 0 {
		t.Fatalf("expected 0 underruns, got %+v", rep)
	}
}

func TestOSCMonitorJSONCapture(t *testing.T) {
	probe, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
			t.Skipf("loopback UDP unavailable in sandbox: %v", err)
		}
		t.Fatal(err)
	}
	addr := probe.LocalAddr().String()
	_ = probe.Close()

	var monOut bytes.Buffer
	errCh := make(chan error, 1)
	go func() {
		errCh <- runOSCMonitor([]string{"--udp", addr, "--count", "2", "--duration", "2s", "--json"}, &monOut)
	}()
	time.Sleep(60 * time.Millisecond)

	cli, err := udp.Dial(addr)
	if err != nil {
		if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
			<-errCh
			t.Skipf("UDP dial blocked by sandbox: %v", err)
		}
		t.Fatal(err)
	}
	defer cli.Close()
	_ = cli.Send(osc.NewMessage("/transport/play"))
	_ = cli.Send(osc.NewMessage("/transport/seek", osc.Float32(1.5)))

	if err := <-errCh; err != nil {
		t.Fatalf("runOSCMonitor: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(monOut.String()), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], "/transport/play") || !strings.Contains(lines[1], "/transport/seek") {
		t.Fatalf("unexpected osc-monitor output:\n%s", monOut.String())
	}
}
