// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

//go:build !js

package ws

import (
	"bufio"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/osc"
	"nimbleterminal.dev/ntaudio/seq"
)

func TestRFC6455FramingOverPipe(t *testing.T) {
	cSide, sSide := net.Pipe()
	defer cSide.Close()
	defer sSide.Close()

	// Drain server->client Pong replies on the unbuffered net.Pipe so Ping auto-reply cannot deadlock.
	go func() {
		buf := make([]byte, 256)
		for {
			if _, err := cSide.Read(buf); err != nil {
				return
			}
		}
	}()

	clientWC := newWSConn(cSide, nil, true, 1024)
	serverWC := newWSConn(sSide, nil, false, 1024)

	want, err := osc.NewMessage("/inst/0/note", osc.Int32(60), osc.Int32(100)).Encode()
	if err != nil {
		t.Fatal(err)
	}
	errCh := make(chan error, 1)
	go func() {
		// Send Ping followed by masked Binary OSC packet.
		if err := clientWC.writeFrame(opPing, []byte("ping")); err != nil {
			errCh <- err
			return
		}
		errCh <- clientWC.writeFrame(opBinary, want)
	}()

	got, err := serverWC.readBinaryMessage()
	if err != nil {
		t.Fatalf("readBinaryMessage: %v", err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("writeFrame: %v", err)
	}
	pkt, err := osc.ParsePacket(got)
	if err != nil {
		t.Fatalf("ParsePacket: %v", err)
	}
	if msg, ok := pkt.(*osc.Message); !ok || msg.Address != "/inst/0/note" {
		t.Fatalf("unexpected decoded packet: %+v", pkt)
	}
}

func TestWebSocketHubClientRoundTripAndBounds(t *testing.T) {
	clk := ntaudio.NewVirtualClock(48000)
	sq := seq.New(nil, seq.Config{SampleRate: 48000})
	router := osc.NewRouter(osc.RouterConfig{
		Clock:     clk,
		Transport: sq,
		Limits: osc.Limits{
			MaxPacketBytes: 1024,
		},
	})
	router.RegisterInstrument("piano", 0)

	hub := NewHub(HubConfig{
		Router: router,
		Limits: osc.Limits{MaxPacketBytes: 1024},
	})
	defer hub.Close()

	defer func() {
		if r := recover(); r != nil {
			t.Skipf("httptest loopback listener unavailable in sandbox: %v", r)
		}
	}()
	srv := httptest.NewServer(hub)
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	cli, err := Dial(ctx, wsURL, nil, nil)
	if err != nil {
		if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
			t.Skipf("loopback TCP dial blocked by OS sandbox: %v", err)
		}
		t.Fatalf("Dial: %v", err)
	}
	defer cli.Close()

	if err := cli.Send(osc.NewMessage("/inst/piano/note", osc.Int32(67), osc.Int32(95))); err != nil {
		t.Fatalf("Send note: %v", err)
	}
	if err := cli.Send(osc.NewMessage(osc.DescribeRequestAddress)); err != nil {
		t.Fatalf("Send describe: %v", err)
	}

	reply, err := cli.ReadPacket()
	if err != nil {
		t.Fatalf("ReadPacket describe reply: %v", err)
	}
	docs, err := osc.ParseDescribeReply(reply)
	if err != nil || len(docs) == 0 {
		t.Fatalf("ParseDescribeReply: len=%d err=%v", len(docs), err)
	}

	ev, ok := router.Events().TryPop()
	if !ok || ev.Kind != ntaudio.EventNoteOn || ev.A != 67 || ev.B != 95 {
		t.Fatalf("expected NoteOn(67,95), got (%+v, %v)", ev, ok)
	}

	// Test Hub.Send broadcast to connected client:
	if err := hub.Send(osc.NewMessage("/master/meter", osc.Float32(0.5), osc.Float32(0.4), osc.Float32(0.1), osc.Float32(0.1))); err != nil {
		t.Fatalf("hub.Send: %v", err)
	}
	bcast, err := cli.ReadPacket()
	if err != nil {
		t.Fatalf("ReadPacket broadcast: %v", err)
	}
	msg, ok := bcast.(*osc.Message)
	if !ok || msg.Address != "/master/meter" {
		t.Fatalf("unexpected broadcast packet: %+v", bcast)
	}

	// Test oversized binary frame closes connection cleanly without crashing Hub:
	_ = cli.SendRaw(make([]byte, 2048))
	if _, err := cli.ReadPacket(); err == nil {
		t.Fatal("expected connection close after oversized WebSocket frame")
	}
}

type trackingConn struct {
	net.Conn
	closed atomic.Bool
}

func (c *trackingConn) Close() error {
	c.closed.Store(true)
	return c.Conn.Close()
}

func TestDefaultCheckOriginBlocksCrossSiteAndNullOrigins(t *testing.T) {
	hub := NewHub(HubConfig{})
	defer hub.Close()

	makeUpgradeReq := func(host string, origins ...string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "http://"+host+"/osc", nil)
		r.Host = host
		r.Header.Set("Connection", "Upgrade")
		r.Header.Set("Upgrade", "websocket")
		r.Header.Set("Sec-WebSocket-Version", "13")
		r.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
		for _, o := range origins {
			r.Header.Add("Origin", o)
		}
		return r
	}

	// Cross-site web origins, DNS-rebinding Host==Origin domains, "null" sandboxed iframe origins,
	// and duplicate Origin headers MUST get 403:
	blocked := []*http.Request{
		makeUpgradeReq("127.0.0.1:9080", "https://evil.example"),
		makeUpgradeReq("127.0.0.1:9080", "http://attacker.com:9080"),
		makeUpgradeReq("evil.example:9080", "http://evil.example:9080"), // DNS rebinding attack against 127.0.0.1!
		makeUpgradeReq("evil.example:9080", "http://localhost:5173"),    // Rebound Host header with localhost Origin!
		makeUpgradeReq("127.0.0.1:9080", "null"),
		makeUpgradeReq("127.0.0.1:9080", "file://"),
		makeUpgradeReq("127.0.0.1:9080", "http://localhost:5173", "https://evil.example"),
	}
	for i, req := range blocked {
		rec := httptest.NewRecorder()
		hub.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("blocked case #%d (%v, host=%s): status = %d, want 403 Forbidden", i, req.Header["Origin"], req.Host, rec.Code)
		}
	}

	// Loopback dev origins, literal-IP LAN matches (zero DNS rebinding surface), and native clients MUST pass DefaultCheckOrigin:
	allowed := []*http.Request{
		makeUpgradeReq("127.0.0.1:9080"), // native non-browser client
		makeUpgradeReq("127.0.0.1:9080", "http://localhost:5173"),
		makeUpgradeReq("localhost:9080", "http://app.localhost:5173"),
		makeUpgradeReq("127.0.0.1:9080", "http://127.0.0.1:3000"),
		makeUpgradeReq("127.0.0.1:9080", "http://[::1]:8080"),
		makeUpgradeReq("192.168.1.25:9080", "http://192.168.1.25:9080"),
	}
	for i, req := range allowed {
		if !DefaultCheckOrigin(req) {
			t.Fatalf("allowed case #%d (%v, host=%s): DefaultCheckOrigin returned false", i, req.Header["Origin"], req.Host)
		}
	}

	// LoopbackCheckOrigin (used when !allowLAN) rejects non-loopback literal IPs while allowing loopback:
	if LoopbackCheckOrigin("http://192.168.1.25:9080") {
		t.Fatal("LoopbackCheckOrigin unexpectedly accepted LAN IP origin")
	}
	if !LoopbackCheckOrigin("http://localhost:5173") {
		t.Fatal("LoopbackCheckOrigin rejected valid loopback origin")
	}
}

func TestCleanCloseFrameClosesUnderlyingNetConnWithoutSocketLeak(t *testing.T) {
	// 1. Client initiates clean Close -> server's underlying net.Conn must close:
	cRaw1, sRaw1 := net.Pipe()
	cTrack1 := &trackingConn{Conn: cRaw1}
	sTrack1 := &trackingConn{Conn: sRaw1}

	clientWC1 := newWSConn(cTrack1, bufio.NewReader(cTrack1), true, 1024)
	serverWC1 := newWSConn(sTrack1, bufio.NewReader(sTrack1), false, 1024)

	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		defer serverWC1.Close()
		_, _ = serverWC1.readBinaryMessage()
	}()
	// Drain server's echoed opClose on client side:
	go func() {
		_, _ = clientWC1.readBinaryMessage()
	}()
	if err := clientWC1.Close(); err != nil {
		t.Fatalf("clientWC1.Close: %v", err)
	}
	<-serverDone
	if !sTrack1.closed.Load() {
		t.Fatal("server net.Conn leaked (Close() was never called after clean opClose frame)")
	}
	if !cTrack1.closed.Load() {
		t.Fatal("client net.Conn was not closed")
	}

	// 2. Server initiates clean Close -> Client's underlying net.Conn must close immediately:
	cRaw2, sRaw2 := net.Pipe()
	cTrack2 := &trackingConn{Conn: cRaw2}
	sTrack2 := &trackingConn{Conn: sRaw2}

	cli := &Client{
		wc:  newWSConn(cTrack2, bufio.NewReader(cTrack2), true, 1024),
		lim: osc.DefaultLimits(),
	}
	serverWC2 := newWSConn(sTrack2, bufio.NewReader(sTrack2), false, 1024)
	go func() {
		_, _ = serverWC2.readBinaryMessage()
	}()
	go func() {
		_ = serverWC2.Close()
	}()
	_, _ = cli.ReadPacket()
	if !cTrack2.closed.Load() {
		t.Fatal("ws.Client net.Conn leaked when server closed first")
	}
}

func TestDialWithImmediateCancelNeverSetsExpiredDeadline(t *testing.T) {
	u, err := url.Parse("ws://127.0.0.1:9080/osc")
	if err != nil {
		t.Fatal(err)
	}
	pingPayload, err := osc.NewMessage("/ntaudio/ping").Encode()
	if err != nil {
		t.Fatal(err)
	}

	dialScoped := func(cSide net.Conn) (*Client, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		return dialWithConn(ctx, u, cSide, nil, nil)
	}

	for iter := 0; iter < 50; iter++ {
		cSide, sSide := net.Pipe()
		srvReady := make(chan *wsConn, 1)
		go func() {
			br := bufio.NewReader(sSide)
			req, rerr := http.ReadRequest(br)
			if rerr != nil {
				_ = sSide.Close()
				srvReady <- nil
				return
			}
			accept := computeAcceptKey(req.Header.Get("Sec-WebSocket-Key"))
			resp := "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + accept + "\r\n\r\n"
			if _, werr := sSide.Write([]byte(resp)); werr != nil {
				_ = sSide.Close()
				srvReady <- nil
				return
			}
			srvReady <- newWSConn(sSide, br, false, 1024)
		}()

		cli, derr := dialScoped(cSide)
		if derr != nil {
			_ = cSide.Close()
			_ = sSide.Close()
			t.Fatalf("iter %d dialWithConn: %v", iter, derr)
		}
		swc := <-srvReady
		if swc == nil {
			_ = cli.Close()
			t.Fatalf("iter %d server handshake failed", iter)
		}

		// Allow any improperly synchronized watcher goroutine to fire SetDeadline(now) after defer cancel():
		time.Sleep(time.Millisecond)

		go func() {
			_ = swc.writeFrame(opBinary, pingPayload)
		}()

		rxDone := make(chan error, 1)
		go func() {
			_, rerr := cli.ReadPacket()
			rxDone <- rerr
		}()
		select {
		case rerr := <-rxDone:
			if rerr != nil {
				_ = cli.Close()
				_ = swc.Close()
				t.Fatalf("iter %d ReadPacket failed after Dial defer cancel(): %v", iter, rerr)
			}
		case <-time.After(2 * time.Second):
			_ = cli.Close()
			_ = swc.Close()
			t.Fatalf("iter %d timed out waiting for packet", iter)
		}
		// Drain client's close frame on unbuffered net.Pipe so cli.Close() completes cleanly:
		go func() {
			_, _ = swc.readBinaryMessage()
		}()
		_ = cli.Close()
		_ = swc.Close()
	}
}
