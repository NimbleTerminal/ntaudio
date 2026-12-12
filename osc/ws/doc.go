// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

// Package ws implements binary Open Sound Control (OSC 1.0) over WebSocket
// (one binary OSC packet per WebSocket binary message) with zero third-party
// dependencies:
//   - On native targets (!js), Hub implements net/http.Handler via RFC 6455
//     upgrade and Client dials ws:// endpoints over net.Conn.
//   - On browser WebAssembly (GOOS=js GOARCH=wasm), Client wraps the browser's
//     WebSocket API (binaryType = "arraybuffer") via syscall/js.
package ws

import (
	"errors"

	"nimbleterminal.dev/ntaudio/osc"
)

var (
	ErrNotConnected   = errors.New("osc/ws: websocket not connected")
	ErrUpgradeFailed  = errors.New("osc/ws: invalid HTTP WebSocket upgrade")
	ErrTextFrame      = errors.New("osc/ws: text frames unsupported; expected binary OSC packet")
	ErrProtocol       = errors.New("osc/ws: RFC 6455 framing violation")
	ErrUnsupportedHub = errors.New("osc/ws: server Hub is unavailable inside browser WASM")
)

// RawHandler receives validated incoming binary OSC messages over WebSocket.
type RawHandler func(raw []byte, pkt osc.Packet, reply osc.ReplyFunc)

// HubConfig configures a WebSocket OSC server Hub.
type HubConfig struct {
	Limits   osc.Limits
	Router   *osc.Router
	OnPacket RawHandler
	// CheckOrigin validates the HTTP Origin header on browser WebSocket upgrades.
	// When nil, DefaultCheckOrigin is enforced: requests without an Origin header
	// (native non-browser clients) are permitted, while browser requests must
	// originate from a loopback host (localhost, 127.0.0.1, ::1) or match the
	// request Host header.
	CheckOrigin func(origin string) bool
}
