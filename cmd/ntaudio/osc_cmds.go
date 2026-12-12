// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"nimbleterminal.dev/ntaudio/osc"
	"nimbleterminal.dev/ntaudio/osc/udp"
	"nimbleterminal.dev/ntaudio/osc/ws"
)

// OSCBridge relays binary OSC packets bidirectionally between UDP (TouchOSC,
// Max/MSP, Lemur on localhost or LAN) and WebSocket clients (browser sessions).
type OSCBridge struct {
	udpSrv   *udp.Server
	wsHub    *ws.Hub
	httpLn   net.Listener
	httpSrv  *http.Server
	udpOutMu sync.Mutex
	lastPeer net.Addr
	fixedOut net.Addr
}

// StartOSCBridge launches an in-process UDP <-> WebSocket OSC relay.
func StartOSCBridge(udpAddr, wsListenAddr, udpOutAddr string, allowLAN bool) (*OSCBridge, error) {
	if udpAddr == "" {
		udpAddr = udp.DefaultAddr
	}
	if wsListenAddr == "" {
		wsListenAddr = "127.0.0.1:9080"
	}
	wsHost, _, err := net.SplitHostPort(wsListenAddr)
	if err != nil {
		return nil, err
	}
	if !allowLAN && wsHost != "127.0.0.1" && wsHost != "::1" && wsHost != "localhost" {
		return nil, udp.ErrLANNotPermitted
	}

	b := &OSCBridge{}
	if udpOutAddr != "" {
		resolved, err := net.ResolveUDPAddr("udp", udpOutAddr)
		if err != nil {
			return nil, err
		}
		b.fixedOut = resolved
	}

	var checkOrigin func(string) bool
	if !allowLAN {
		checkOrigin = ws.LoopbackCheckOrigin
	}
	b.wsHub = ws.NewHub(ws.HubConfig{
		CheckOrigin: checkOrigin,
		OnPacket: func(raw []byte, _ osc.Packet, _ osc.ReplyFunc) {
			b.udpOutMu.Lock()
			dst := b.fixedOut
			if dst == nil {
				dst = b.lastPeer
			}
			b.udpOutMu.Unlock()
			if dst != nil && b.udpSrv != nil {
				_ = b.udpSrv.SendRawTo(raw, dst)
			}
		},
	})

	b.udpSrv, err = udp.Listen(udp.Config{
		Addr:     udpAddr,
		AllowLAN: allowLAN,
		OnPacket: func(raw []byte, _ osc.Packet, fromAddr string, _ osc.ReplyFunc) {
			if addr, err := net.ResolveUDPAddr("udp", fromAddr); err == nil {
				b.udpOutMu.Lock()
				b.lastPeer = addr
				b.udpOutMu.Unlock()
			}
			_ = b.wsHub.BroadcastRaw(raw)
		},
	})
	if err != nil {
		_ = b.wsHub.Close()
		return nil, err
	}

	ln, err := net.Listen("tcp", wsListenAddr)
	if err != nil {
		_ = b.udpSrv.Close()
		_ = b.wsHub.Close()
		return nil, err
	}
	b.httpLn = ln

	mux := http.NewServeMux()
	mux.Handle("/", b.wsHub)
	mux.Handle("/osc", b.wsHub)
	b.httpSrv = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		_ = b.httpSrv.Serve(ln)
	}()
	return b, nil
}

// UDPAddr returns the bound UDP listener address.
func (b *OSCBridge) UDPAddr() string {
	return b.udpSrv.Addr().String()
}

// WSURL returns the bound ws:// URL for browser clients.
func (b *OSCBridge) WSURL() string {
	return "ws://" + b.httpLn.Addr().String() + "/osc"
}

// Close stops both the WebSocket HTTP listener and UDP server.
func (b *OSCBridge) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = b.wsHub.Close()
	_ = b.httpSrv.Shutdown(ctx)
	_ = b.httpLn.Close()
	return b.udpSrv.Close()
}

func runOSCBridge(rawArgs []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("osc-bridge", flag.ContinueOnError)
	fs.Usage = printUsage
	udpAddr := fs.String("udp", udp.DefaultAddr, "UDP listen address for OSC datagrams")
	wsAddr := fs.String("ws", "127.0.0.1:9080", "WebSocket HTTP listen address for browser OSC clients")
	udpOut := fs.String("udp-out", "", "Optional fixed UDP destination for WS->UDP packets (defaults to last UDP sender)")
	allowLAN := fs.Bool("allow-lan", false, "Allow binding non-loopback LAN interfaces")
	runDur := fs.Duration("duration", 0, "Optional duration before automatic shutdown")

	if err := fs.Parse(rawArgs); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}

	bridge, err := StartOSCBridge(*udpAddr, *wsAddr, *udpOut, *allowLAN)
	if err != nil {
		return err
	}
	defer bridge.Close()

	fmt.Fprintf(stdout, "ntaudio osc-bridge listening: udp=%s <-> ws=%s\n", bridge.UDPAddr(), bridge.WSURL())

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	if *runDur > 0 {
		select {
		case <-sigCh:
		case <-time.After(*runDur):
		}
		return nil
	}
	<-sigCh
	return nil
}

type monitorEvent struct {
	From    string `json:"from,omitempty"`
	Timetag string `json:"timetag,omitempty"`
	Address string `json:"address"`
	Args    []any  `json:"args,omitempty"`
}

func runOSCMonitor(rawArgs []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("osc-monitor", flag.ContinueOnError)
	fs.Usage = printUsage
	udpAddr := fs.String("udp", udp.DefaultAddr, "UDP listen address")
	wsURL := fs.String("ws", "", "Optional ws:// URL to monitor instead of UDP")
	allowLAN := fs.Bool("allow-lan", false, "Allow binding non-loopback LAN interfaces")
	maxCount := fs.Int("count", 0, "Exit after receiving N messages (0 = unlimited)")
	runDur := fs.Duration("duration", 0, "Optional wall-clock timeout")
	jsonOut := fs.Bool("json", false, "Format output as newline-delimited JSON")

	if err := fs.Parse(rawArgs); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}

	var seen atomic.Int64
	doneCh := make(chan struct{})
	var doneOnce sync.Once
	var writeMu sync.Mutex

	emitPacket := func(pkt osc.Packet, from string, inherited osc.Timetag) {
		var walk func(p osc.Packet, tag osc.Timetag)
		walk = func(p osc.Packet, tag osc.Timetag) {
			switch v := p.(type) {
			case *osc.Bundle:
				nextTag := v.Timetag
				if nextTag == 0 {
					nextTag = tag
				}
				for _, el := range v.Elements {
					walk(el, nextTag)
				}
			case *osc.Message:
				args := make([]any, len(v.Args))
				for i, a := range v.Args {
					args[i] = a.Value()
				}
				tagStr := "immediate"
				if !tag.IsImmediate() {
					tagStr = tag.Time().Format(time.RFC3339Nano)
				}
				writeMu.Lock()
				if *jsonOut {
					b, _ := json.Marshal(monitorEvent{
						From:    from,
						Timetag: tagStr,
						Address: v.Address,
						Args:    args,
					})
					fmt.Fprintln(stdout, string(b))
				} else {
					fmt.Fprintf(stdout, "[%s] %s %v (from %s)\n", tagStr, v.Address, args, from)
				}
				writeMu.Unlock()

				n := seen.Add(1)
				if *maxCount > 0 && int(n) >= *maxCount {
					doneOnce.Do(func() { close(doneCh) })
				}
			}
		}
		walk(pkt, inherited)
	}

	if *wsURL != "" {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		cli, err := ws.Dial(ctx, *wsURL, nil, func(_ []byte, pkt osc.Packet, _ osc.ReplyFunc) {
			emitPacket(pkt, *wsURL, osc.ImmediateTimetag)
		})
		if err != nil {
			return err
		}
		defer cli.Close()
	} else {
		srv, err := udp.Listen(udp.Config{
			Addr:     *udpAddr,
			AllowLAN: *allowLAN,
			OnPacket: func(_ []byte, pkt osc.Packet, from string, _ osc.ReplyFunc) {
				emitPacket(pkt, from, osc.ImmediateTimetag)
			},
		})
		if err != nil {
			return err
		}
		defer srv.Close()
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	if *runDur > 0 {
		select {
		case <-doneCh:
		case <-sigCh:
		case <-time.After(*runDur):
		}
		return nil
	}
	select {
	case <-doneCh:
	case <-sigCh:
	}
	return nil
}
