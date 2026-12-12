// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

//go:build !js

package udp

import (
	"errors"
	"syscall"
	"testing"
	"time"

	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/osc"
	"nimbleterminal.dev/ntaudio/seq"
)

func TestUDPServerCapabilityGuardAndRoundTrip(t *testing.T) {
	if _, err := Listen(Config{Addr: "0.0.0.0:0", AllowLAN: false}); !errors.Is(err, ErrLANNotPermitted) {
		t.Fatalf("expected ErrLANNotPermitted on 0.0.0.0 without AllowLAN, got %v", err)
	}

	clk := ntaudio.NewVirtualClock(48000)
	sq := seq.New(nil, seq.Config{SampleRate: 48000})
	router := osc.NewRouter(osc.RouterConfig{Clock: clk, Transport: sq})
	router.RegisterInstrument("piano", 0)

	srv, err := Listen(Config{
		Addr:   "127.0.0.1:0",
		Router: router,
	})
	if err != nil {
		if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
			t.Skipf("loopback UDP sockets blocked by OS sandbox: %v", err)
		}
		t.Fatalf("Listen loopback: %v", err)
	}
	defer srv.Close()

	cli, err := Dial(srv.Addr().String())
	if err != nil {
		if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
			t.Skipf("loopback UDP dial blocked by OS sandbox: %v", err)
		}
		t.Fatalf("Dial: %v", err)
	}
	defer cli.Close()

	if err := cli.Send(osc.NewMessage("/inst/piano/note", osc.Int32(64), osc.Int32(110))); err != nil {
		t.Fatalf("Send note: %v", err)
	}
	if err := cli.Send(osc.NewMessage(osc.DescribeRequestAddress)); err != nil {
		t.Fatalf("Send describe: %v", err)
	}

	_ = cli.Conn().SetReadDeadline(time.Now().Add(2 * time.Second))
	reply, err := cli.ReadPacket()
	if err != nil {
		t.Fatalf("ReadPacket describe reply: %v", err)
	}
	docs, err := osc.ParseDescribeReply(reply)
	if err != nil || len(docs) == 0 {
		t.Fatalf("ParseDescribeReply: len=%d err=%v", len(docs), err)
	}

	ev, ok := router.Events().TryPop()
	if !ok || ev.Kind != ntaudio.EventNoteOn || ev.A != 64 || ev.B != 110 {
		t.Fatalf("expected NoteOn(64,110) in router ring, got (%+v, %v)", ev, ok)
	}
}
