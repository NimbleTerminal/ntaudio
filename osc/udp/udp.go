// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

//go:build !js

package udp

import (
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"

	"nimbleterminal.dev/ntaudio/osc"
)

// Server listens for UDP OSC datagrams and dispatches them to an *osc.Router
// and/or RawHandler.
type Server struct {
	cfg      Config
	lim      osc.Limits
	conn     net.PacketConn
	wg       sync.WaitGroup
	closeOne sync.Once
	closed   atomic.Bool

	rxCount  atomic.Uint64
	badCount atomic.Uint64
	txCount  atomic.Uint64
}

// Listen binds and starts a UDP OSC Server.
func Listen(cfg Config) (*Server, error) {
	addr := cfg.Addr
	if addr == "" {
		addr = DefaultAddr
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	if host == "" {
		if !cfg.AllowLAN {
			return nil, ErrLANNotPermitted
		}
		addr = net.JoinHostPort("0.0.0.0", port)
	} else if host != "localhost" {
		ip := net.ParseIP(host)
		if ip == nil {
			// Resolve hostname and ensure all resolved IPs are loopback unless AllowLAN.
			ips, err := net.LookupIP(host)
			if err != nil {
				return nil, err
			}
			for _, resolved := range ips {
				if !resolved.IsLoopback() && !cfg.AllowLAN {
					return nil, ErrLANNotPermitted
				}
			}
		} else if !ip.IsLoopback() && !cfg.AllowLAN {
			return nil, ErrLANNotPermitted
		}
	}

	conn, err := net.ListenPacket("udp", addr)
	if err != nil {
		return nil, err
	}
	s := &Server{
		cfg:  cfg,
		lim:  cfg.Limits.WithDefaults(),
		conn: conn,
	}
	s.wg.Add(1)
	go s.readLoop()
	return s, nil
}

// Addr returns the bound local UDP address.
func (s *Server) Addr() net.Addr {
	return s.conn.LocalAddr()
}

// Stats returns atomic packet counters for s.
func (s *Server) Stats() Stats {
	return Stats{
		PacketsReceived: s.rxCount.Load(),
		PacketsInvalid:  s.badCount.Load(),
		PacketsSent:     s.txCount.Load(),
	}
}

// SendTo encodes pkt and writes it to dst.
func (s *Server) SendTo(pkt osc.Packet, dst net.Addr) error {
	if pkt == nil || dst == nil {
		return nil
	}
	raw, err := pkt.Encode()
	if err != nil {
		return err
	}
	return s.SendRawTo(raw, dst)
}

// SendRawTo writes pre-encoded OSC bytes raw to dst.
func (s *Server) SendRawTo(raw []byte, dst net.Addr) error {
	if len(raw) == 0 || dst == nil {
		return nil
	}
	_, err := s.conn.WriteTo(raw, dst)
	if err == nil {
		s.txCount.Add(1)
	}
	return err
}

// Close shuts down the UDP socket and waits for the read loop to exit.
func (s *Server) Close() error {
	var err error
	s.closeOne.Do(func() {
		s.closed.Store(true)
		err = s.conn.Close()
		s.wg.Wait()
	})
	return err
}

func (s *Server) readLoop() {
	defer s.wg.Done()
	maxRead := s.lim.MaxPacketBytes + 4
	if maxRead < 4096 {
		maxRead = 4096
	}
	buf := make([]byte, maxRead)
	for {
		n, remoteAddr, err := s.conn.ReadFrom(buf)
		if err != nil {
			if s.closed.Load() || errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		raw := make([]byte, n)
		copy(raw, buf[:n])

		pkt, err := osc.ParsePacketWithLimits(raw, s.lim)
		if err != nil {
			s.badCount.Add(1)
			continue
		}
		s.rxCount.Add(1)

		reply := func(resp osc.Packet) error {
			return s.SendTo(resp, remoteAddr)
		}
		if s.cfg.Router != nil {
			_ = s.cfg.Router.DispatchPacket(pkt, reply)
		}
		if s.cfg.OnPacket != nil {
			s.cfg.OnPacket(raw, pkt, remoteAddr.String(), reply)
		}
	}
}

// Client sends OSC packets over UDP to a target address and optionally receives replies.
type Client struct {
	conn *net.UDPConn
	lim  osc.Limits
}

// Dial opens a connected UDP client socket to targetAddr (e.g. "127.0.0.1:9000").
func Dial(targetAddr string) (*Client, error) {
	raddr, err := net.ResolveUDPAddr("udp", targetAddr)
	if err != nil {
		return nil, err
	}
	conn, err := net.DialUDP("udp", nil, raddr)
	if err != nil {
		return nil, err
	}
	return &Client{
		conn: conn,
		lim:  osc.DefaultLimits(),
	}, nil
}

// Send encodes and transmits pkt to the client's target UDP address.
func (c *Client) Send(pkt osc.Packet) error {
	if c == nil || c.conn == nil {
		return fmt.Errorf("osc/udp: nil client")
	}
	raw, err := pkt.Encode()
	if err != nil {
		return err
	}
	_, err = c.conn.Write(raw)
	return err
}

// SendRaw transmits pre-encoded OSC bytes.
func (c *Client) SendRaw(raw []byte) error {
	if c == nil || c.conn == nil {
		return fmt.Errorf("osc/udp: nil client")
	}
	_, err := c.conn.Write(raw)
	return err
}

// ReadPacket waits for a single reply OSC packet on the client's ephemeral UDP port.
func (c *Client) ReadPacket() (osc.Packet, error) {
	buf := make([]byte, c.lim.MaxPacketBytes+4)
	n, err := c.conn.Read(buf)
	if err != nil {
		return nil, err
	}
	return osc.ParsePacketWithLimits(buf[:n], c.lim)
}

// Conn exposes the underlying *net.UDPConn (e.g. for SetReadDeadline).
func (c *Client) Conn() *net.UDPConn {
	return c.conn
}

// Close closes the UDP client socket.
func (c *Client) Close() error {
	if c == nil || c.conn == nil {
		return nil
	}
	return c.conn.Close()
}
