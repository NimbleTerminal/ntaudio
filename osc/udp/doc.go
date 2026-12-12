// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

// Package udp implements the UDP transport for Open Sound Control (OSC 1.0) on
// desktop and Apple devices.
//
// Security & Capability Boundary:
//   - Default bind address is 127.0.0.1:9000 (loopback only).
//   - Binding to 0.0.0.0, ::, or a non-loopback LAN interface requires setting
//     Config.AllowLAN = true explicitly (mapped to a network capability grant
//     inside Nebula patches).
//
// Apple visionOS / iOS Local Network Requirements:
//   - When Config.AllowLAN = true is used inside a visionOS or iOS application
//     so an external controller (TouchOSC, Max, Lemur) on the Wi-Fi LAN can
//     drive transport or emitters, the host app's Info.plist MUST declare:
//     <key>NSLocalNetworkUsageDescription</key>
//     <string>Allows external OSC controllers on your local network to control audio playback and spatial parameters.</string>
//   - If Bonjour discovery (_osc._udp) is also advertised by the host app, add
//     "_osc._udp" to NSBonjourServices in Info.plist. Without
//     NSLocalNetworkUsageDescription, xros/iOS blocks non-loopback UDP traffic
//     until the user approves the system Local Network prompt.
package udp

import (
	"errors"

	"nimbleterminal.dev/ntaudio/osc"
)

const DefaultAddr = "127.0.0.1:9000"

var (
	ErrLANNotPermitted    = errors.New("osc/udp: binding non-loopback address requires Config.AllowLAN = true")
	ErrUnsupportedSurface = errors.New("osc/udp: raw UDP sockets are unavailable in browser WASM; use osc/ws")
)

// RawHandler receives raw validated OSC datagrams (used by osc-bridge and osc-monitor).
type RawHandler func(raw []byte, pkt osc.Packet, fromAddr string, reply osc.ReplyFunc)

// Config configures a UDP OSC Server.
type Config struct {
	Addr     string // defaults to DefaultAddr ("127.0.0.1:9000")
	AllowLAN bool   // required to bind 0.0.0.0, ::, or non-loopback interfaces
	Limits   osc.Limits
	Router   *osc.Router
	OnPacket RawHandler
}

// Stats reports UDP server packet counters.
type Stats struct {
	PacketsReceived uint64
	PacketsInvalid  uint64
	PacketsSent     uint64
}
