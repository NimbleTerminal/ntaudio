// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

//go:build !js

package ws

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"nimbleterminal.dev/ntaudio/osc"
)

const wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

const (
	opContinuation = 0x0
	opText         = 0x1
	opBinary       = 0x2
	opClose        = 0x8
	opPing         = 0x9
	opPong         = 0xA
)

// wsConn wraps a framed RFC 6455 connection.
type wsConn struct {
	conn       net.Conn
	br         *bufio.Reader
	writeMu    sync.Mutex
	maskClient bool
	maxBytes   int
	closed     atomic.Bool
	connOnce   sync.Once
	connErr    error
}

func newWSConn(c net.Conn, br *bufio.Reader, maskClient bool, maxBytes int) *wsConn {
	if br == nil {
		br = bufio.NewReaderSize(c, 8192)
	}
	if maxBytes <= 0 {
		maxBytes = osc.DefaultMaxPacketBytes
	}
	return &wsConn{
		conn:       c,
		br:         br,
		maskClient: maskClient,
		maxBytes:   maxBytes,
	}
}

func (w *wsConn) closeUnderlying() error {
	w.connOnce.Do(func() {
		w.connErr = w.conn.Close()
	})
	return w.connErr
}

func (w *wsConn) writeFrame(opcode byte, payload []byte) error {
	if w.closed.Load() {
		return ErrNotConnected
	}
	w.writeMu.Lock()
	defer w.writeMu.Unlock()
	return w.writeFrameUnderLock(opcode, payload)
}

func (w *wsConn) writeFrameUnderLock(opcode byte, payload []byte) error {
	_ = w.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	defer func() { _ = w.conn.SetWriteDeadline(time.Time{}) }()

	var hdr [14]byte
	hdr[0] = 0x80 | (opcode & 0x0F)
	maskBit := byte(0)
	if w.maskClient {
		maskBit = 0x80
	}
	n := len(payload)
	hdrLen := 2
	switch {
	case n < 126:
		hdr[1] = maskBit | byte(n)
	case n <= 65535:
		hdr[1] = maskBit | 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(n))
		hdrLen = 4
	default:
		hdr[1] = maskBit | 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(n))
		hdrLen = 10
	}

	var maskKey [4]byte
	if w.maskClient {
		_, _ = rand.Read(maskKey[:])
		copy(hdr[hdrLen:hdrLen+4], maskKey[:])
		hdrLen += 4
	}
	if _, err := w.conn.Write(hdr[:hdrLen]); err != nil {
		return err
	}
	if n == 0 {
		return nil
	}
	if !w.maskClient {
		_, err := w.conn.Write(payload)
		return err
	}
	masked := make([]byte, n)
	for i := 0; i < n; i++ {
		masked[i] = payload[i] ^ maskKey[i&3]
	}
	_, err := w.conn.Write(masked)
	return err
}

// readBinaryMessage reads the next complete binary WebSocket message, auto-responding
// to control frames (Ping/Close) and enforcing maxBytes before allocating buffers.
func (w *wsConn) readBinaryMessage() ([]byte, error) {
	var msgBuf []byte
	inBinary := false

	for {
		var b2 [2]byte
		if _, err := io.ReadFull(w.br, b2[:]); err != nil {
			return nil, err
		}
		fin := (b2[0] & 0x80) != 0
		rsv := b2[0] & 0x70
		if rsv != 0 {
			return nil, ErrProtocol
		}
		opcode := b2[0] & 0x0F
		masked := (b2[1] & 0x80) != 0
		// RFC 6455 §5.1: client->server frames MUST be masked; server->client MUST NOT.
		if (!w.maskClient && !masked) || (w.maskClient && masked) {
			return nil, ErrProtocol
		}

		length64 := uint64(b2[1] & 0x7F)
		switch length64 {
		case 126:
			var ext [2]byte
			if _, err := io.ReadFull(w.br, ext[:]); err != nil {
				return nil, err
			}
			length64 = uint64(binary.BigEndian.Uint16(ext[:]))
		case 127:
			var ext [8]byte
			if _, err := io.ReadFull(w.br, ext[:]); err != nil {
				return nil, err
			}
			length64 = binary.BigEndian.Uint64(ext[:])
		}

		// Control frames MUST NOT be fragmented or exceed 125 bytes.
		if opcode >= 0x8 && (!fin || length64 > 125) {
			return nil, ErrProtocol
		}
		if length64 > uint64(w.maxBytes) || uint64(len(msgBuf))+length64 > uint64(w.maxBytes) {
			if !w.closed.Swap(true) {
				_ = w.writeCloseFrameLocked([]byte{0x03, 0xF1}) // 1009 Message Too Big
			}
			_ = w.closeUnderlying()
			return nil, osc.ErrPacketTooLarge
		}

		var maskKey [4]byte
		if masked {
			if _, err := io.ReadFull(w.br, maskKey[:]); err != nil {
				return nil, err
			}
		}

		frameData := make([]byte, int(length64))
		if length64 > 0 {
			if _, err := io.ReadFull(w.br, frameData); err != nil {
				return nil, err
			}
			if masked {
				for i := range frameData {
					frameData[i] ^= maskKey[i&3]
				}
			}
		}

		switch opcode {
		case opPing:
			_ = w.writeFrame(opPong, frameData)
			continue
		case opPong:
			continue
		case opClose:
			if !w.closed.Swap(true) {
				_ = w.writeCloseFrameLocked(nil)
			}
			_ = w.closeUnderlying()
			return nil, io.EOF
		case opText:
			if !w.closed.Swap(true) {
				_ = w.writeCloseFrameLocked([]byte{0x03, 0xEB}) // 1003 Unsupported Data
			}
			_ = w.closeUnderlying()
			return nil, ErrTextFrame
		case opBinary:
			if inBinary {
				return nil, ErrProtocol
			}
			if fin {
				return frameData, nil
			}
			inBinary = true
			msgBuf = append(msgBuf[:0], frameData...)
		case opContinuation:
			if !inBinary {
				return nil, ErrProtocol
			}
			msgBuf = append(msgBuf, frameData...)
			if fin {
				return msgBuf, nil
			}
		default:
			return nil, ErrProtocol
		}
	}
}

func (w *wsConn) writeCloseFrameLocked(payload []byte) error {
	w.writeMu.Lock()
	defer w.writeMu.Unlock()
	return w.writeFrameUnderLock(opClose, payload)
}

func (w *wsConn) Close() error {
	if !w.closed.Swap(true) {
		_ = w.writeCloseFrameLocked(nil)
	}
	return w.closeUnderlying()
}

// Hub is an http.Handler accepting binary OSC WebSocket connections, routing
// incoming packets to an *osc.Router / RawHandler, and broadcasting outbound
// OSC packets to connected browser/remote peers.
type Hub struct {
	cfg     HubConfig
	lim     osc.Limits
	mu      sync.Mutex
	clients map[*wsConn]struct{}
	closed  atomic.Bool

	rxCount  atomic.Uint64
	badCount atomic.Uint64
	txCount  atomic.Uint64
}

// NewHub constructs a WebSocket OSC Hub.
func NewHub(cfg HubConfig) *Hub {
	return &Hub{
		cfg:     cfg,
		lim:     cfg.Limits.WithDefaults(),
		clients: make(map[*wsConn]struct{}),
	}
}

// DefaultCheckOrigin validates the HTTP Origin header for local/dev WebSocket
// servers: requests omitting Origin (native non-browser clients) are permitted
// only when the HTTP Host header itself is loopback or an IP literal (defeating
// DNS-rebinding requests), while browser requests carrying an Origin header must
// originate from a loopback host (localhost, *.localhost, 127.0.0.1, ::1) or a
// literal IP address matching the request Host header. Non-loopback DNS domain
// origins (e.g. evil.example:9080 rebinding to 127.0.0.1), sandboxed "null"
// origins, and multiple Origin headers are rejected unless a custom CheckOrigin
// callback is configured on HubConfig.
func DefaultCheckOrigin(r *http.Request) bool {
	reqHostname := extractHostPortName(r.Host)
	origins := r.Header.Values("Origin")
	if len(origins) == 0 {
		return reqHostname == "" || isLoopbackOrLiteralIP(reqHostname)
	}
	if len(origins) > 1 {
		return false
	}
	origin := strings.TrimSpace(origins[0])
	if origin == "" || strings.EqualFold(origin, "null") {
		return false
	}
	u, err := url.Parse(origin)
	if err != nil || (!strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https")) || u.Host == "" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return reqHostname == "" || isLoopbackHost(reqHostname)
	}
	if ip := net.ParseIP(host); ip != nil {
		if ip.IsLoopback() {
			return reqHostname == "" || isLoopbackHost(reqHostname)
		}
		// Literal IP origin (no DNS resolution -> immune to DNS rebinding) is allowed
		// only when connecting to the exact same literal IP:port Host:
		return strings.EqualFold(u.Host, r.Host)
	}
	return false
}

// LoopbackCheckOrigin validates an Origin header string strictly for loopback-only
// listeners (permitting native empty Origin or http/https on localhost / 127.0.0.0/8 / ::1).
func LoopbackCheckOrigin(origin string) bool {
	origin = strings.TrimSpace(origin)
	if origin == "" {
		return true
	}
	if strings.EqualFold(origin, "null") {
		return false
	}
	u, err := url.Parse(origin)
	if err != nil || (!strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https")) || u.Host == "" {
		return false
	}
	return isLoopbackHost(u.Hostname())
}

func extractHostPortName(hostport string) string {
	h := strings.TrimSpace(hostport)
	if h == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(h); err == nil {
		return strings.Trim(host, "[]")
	}
	return strings.Trim(h, "[]")
}

func isLoopbackHost(host string) bool {
	h := strings.ToLower(strings.Trim(host, "[]"))
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func isLoopbackOrLiteralIP(host string) bool {
	if isLoopbackHost(host) {
		return true
	}
	return net.ParseIP(strings.Trim(host, "[]")) != nil
}

// ServeHTTP upgrades an HTTP GET request to RFC 6455 WebSocket and processes
// binary OSC packets until disconnect.
func (h *Hub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.closed.Load() {
		http.Error(w, "websocket hub closed", http.StatusServiceUnavailable)
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if len(r.Header.Values("Origin")) > 1 {
		http.Error(w, "origin not permitted", http.StatusForbidden)
		return
	}
	if h.cfg.CheckOrigin != nil {
		if !h.cfg.CheckOrigin(r.Header.Get("Origin")) {
			http.Error(w, "origin not permitted", http.StatusForbidden)
			return
		}
	} else if !DefaultCheckOrigin(r) {
		http.Error(w, "origin not permitted", http.StatusForbidden)
		return
	}
	if !headerContainsToken(r.Header, "Connection", "upgrade") ||
		!strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), "websocket") ||
		strings.TrimSpace(r.Header.Get("Sec-WebSocket-Version")) != "13" {
		http.Error(w, "bad websocket upgrade headers", http.StatusBadRequest)
		return
	}
	key := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
	if key == "" {
		http.Error(w, "missing Sec-WebSocket-Key", http.StatusBadRequest)
		return
	}

	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijacking unsupported", http.StatusInternalServerError)
		return
	}
	netConn, rw, err := hj.Hijack()
	if err != nil {
		return
	}
	// Clear any ReadTimeout/WriteTimeout inherited from the HTTP server before WebSocket streaming:
	_ = netConn.SetDeadline(time.Time{})

	accept := computeAcceptKey(key)
	resp := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + accept + "\r\n\r\n"
	if _, err := rw.WriteString(resp); err != nil {
		_ = netConn.Close()
		return
	}
	if err := rw.Flush(); err != nil {
		_ = netConn.Close()
		return
	}

	wc := newWSConn(netConn, rw.Reader, false, h.lim.MaxPacketBytes)
	h.mu.Lock()
	if h.closed.Load() {
		h.mu.Unlock()
		_ = wc.Close()
		return
	}
	h.clients[wc] = struct{}{}
	h.mu.Unlock()

	defer func() {
		h.mu.Lock()
		delete(h.clients, wc)
		h.mu.Unlock()
		_ = wc.Close()
	}()

	reply := func(pkt osc.Packet) error {
		if pkt == nil {
			return nil
		}
		enc, err := pkt.Encode()
		if err != nil {
			return err
		}
		if err := wc.writeFrame(opBinary, enc); err != nil {
			return err
		}
		h.txCount.Add(1)
		return nil
	}

	for {
		raw, err := wc.readBinaryMessage()
		if err != nil {
			if errors.Is(err, osc.ErrPacketTooLarge) || errors.Is(err, ErrTextFrame) || errors.Is(err, ErrProtocol) {
				h.badCount.Add(1)
			}
			return
		}
		pkt, err := osc.ParsePacketWithLimits(raw, h.lim)
		if err != nil {
			h.badCount.Add(1)
			continue
		}
		h.rxCount.Add(1)
		if h.cfg.Router != nil {
			_ = h.cfg.Router.DispatchPacket(pkt, reply)
		}
		if h.cfg.OnPacket != nil {
			h.cfg.OnPacket(raw, pkt, reply)
		}
	}
}

// Send broadcasts pkt to all currently connected WebSocket clients (satisfies osc.Sender).
func (h *Hub) Send(pkt osc.Packet) error {
	if pkt == nil {
		return nil
	}
	raw, err := pkt.Encode()
	if err != nil {
		return err
	}
	return h.BroadcastRaw(raw)
}

// BroadcastRaw sends a validated binary OSC packet to all connected WebSocket clients.
func (h *Hub) BroadcastRaw(raw []byte) error {
	if len(raw) == 0 {
		return nil
	}
	h.mu.Lock()
	snapshot := make([]*wsConn, 0, len(h.clients))
	for c := range h.clients {
		snapshot = append(snapshot, c)
	}
	h.mu.Unlock()

	var firstErr error
	for _, c := range snapshot {
		if err := c.writeFrame(opBinary, raw); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			_ = c.Close()
		} else {
			h.txCount.Add(1)
		}
	}
	return firstErr
}

// ClientCount returns the number of active WebSocket peers.
func (h *Hub) ClientCount() int {
	h.mu.Lock()
	n := len(h.clients)
	h.mu.Unlock()
	return n
}

// Close disconnects all active WebSocket clients.
func (h *Hub) Close() error {
	h.closed.Store(true)
	h.mu.Lock()
	snapshot := make([]*wsConn, 0, len(h.clients))
	for c := range h.clients {
		snapshot = append(snapshot, c)
	}
	clear(h.clients)
	h.mu.Unlock()
	for _, c := range snapshot {
		_ = c.Close()
	}
	return nil
}

// Client is a native WebSocket OSC client.
type Client struct {
	wc     *wsConn
	lim    osc.Limits
	router *osc.Router
	onRaw  RawHandler
	wg     sync.WaitGroup
}

// Dial connects to wsURL (ws:// or wss://) and optionally dispatches incoming
// server OSC packets to router and/or onRaw.
func Dial(ctx context.Context, wsURL string, router *osc.Router, onRaw RawHandler) (*Client, error) {
	u, err := url.Parse(wsURL)
	if err != nil {
		return nil, err
	}
	var isTLS bool
	switch strings.ToLower(u.Scheme) {
	case "ws":
		isTLS = false
	case "wss":
		isTLS = true
	default:
		return nil, fmt.Errorf("%w: scheme %q", ErrUpgradeFailed, u.Scheme)
	}
	host := u.Host
	if _, _, splitErr := net.SplitHostPort(host); splitErr != nil {
		defPort := "80"
		if isTLS {
			defPort = "443"
		}
		host = net.JoinHostPort(u.Hostname(), defPort)
	}

	var d net.Dialer
	netConn, err := d.DialContext(ctx, "tcp", host)
	if err != nil {
		return nil, err
	}
	if isTLS {
		serverName := u.Hostname()
		tlsConn := tls.Client(netConn, &tls.Config{ServerName: serverName, MinVersion: tls.VersionTLS12})
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			_ = netConn.Close()
			return nil, err
		}
		netConn = tlsConn
	}
	return dialWithConn(ctx, u, netConn, router, onRaw)
}

func dialWithConn(ctx context.Context, u *url.URL, netConn net.Conn, router *osc.Router, onRaw RawHandler) (*Client, error) {

	// Propagate ctx cancellation/deadline across the HTTP upgrade exchange,
	// joining the watcher goroutine before clearing the deadline so a subsequent
	// defer cancel() by the caller can never set an expired deadline post-upgrade:
	handshakeDone := make(chan struct{})
	var watcherWG sync.WaitGroup
	watcherWG.Add(1)
	go func() {
		defer watcherWG.Done()
		select {
		case <-handshakeDone:
			return
		case <-ctx.Done():
			select {
			case <-handshakeDone:
				return
			default:
				_ = netConn.SetDeadline(time.Now())
			}
		}
	}()
	var finishOnce sync.Once
	finishHandshake := func() {
		finishOnce.Do(func() {
			close(handshakeDone)
			watcherWG.Wait()
			_ = netConn.SetDeadline(time.Time{})
		})
	}

	var keyBytes [16]byte
	_, _ = rand.Read(keyBytes[:])
	secKey := base64.StdEncoding.EncodeToString(keyBytes[:])
	reqURI := u.RequestURI()
	if reqURI == "" {
		reqURI = "/"
	}
	reqStr := fmt.Sprintf("GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: %s\r\n\r\n",
		reqURI, u.Host, secKey)
	if _, err := netConn.Write([]byte(reqStr)); err != nil {
		finishHandshake()
		_ = netConn.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}

	br := bufio.NewReaderSize(netConn, 8192)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	finishHandshake()
	if err != nil {
		_ = netConn.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols ||
		resp.Header.Get("Sec-WebSocket-Accept") != computeAcceptKey(secKey) {
		_ = netConn.Close()
		return nil, ErrUpgradeFailed
	}

	lim := osc.DefaultLimits()
	c := &Client{
		wc:     newWSConn(netConn, br, true, lim.MaxPacketBytes),
		lim:    lim,
		router: router,
		onRaw:  onRaw,
	}
	if router != nil || onRaw != nil {
		c.wg.Add(1)
		go c.readLoop()
	}
	return c, nil
}

func (c *Client) readLoop() {
	defer c.wg.Done()
	reply := func(pkt osc.Packet) error {
		return c.Send(pkt)
	}
	for {
		raw, err := c.wc.readBinaryMessage()
		if err != nil {
			return
		}
		pkt, err := osc.ParsePacketWithLimits(raw, c.lim)
		if err != nil {
			continue
		}
		if c.router != nil {
			_ = c.router.DispatchPacket(pkt, reply)
		}
		if c.onRaw != nil {
			c.onRaw(raw, pkt, reply)
		}
	}
}

// ReadPacket reads a single incoming OSC Packet synchronously (when Dial was
// called with router == nil && onRaw == nil).
func (c *Client) ReadPacket() (osc.Packet, error) {
	raw, err := c.wc.readBinaryMessage()
	if err != nil {
		return nil, err
	}
	return osc.ParsePacketWithLimits(raw, c.lim)
}

// Send encodes pkt and sends it as one binary WebSocket message.
func (c *Client) Send(pkt osc.Packet) error {
	if pkt == nil {
		return nil
	}
	raw, err := pkt.Encode()
	if err != nil {
		return err
	}
	return c.SendRaw(raw)
}

// SendRaw sends pre-encoded OSC bytes as one binary WebSocket message.
func (c *Client) SendRaw(raw []byte) error {
	return c.wc.writeFrame(opBinary, raw)
}

// Close closes the WebSocket client connection.
func (c *Client) Close() error {
	err := c.wc.Close()
	c.wg.Wait()
	return err
}

func computeAcceptKey(secKey string) string {
	h := sha1.New()
	_, _ = io.WriteString(h, secKey)
	_, _ = io.WriteString(h, wsGUID)
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

func headerContainsToken(h http.Header, key, wantLower string) bool {
	for _, v := range h.Values(key) {
		for _, tok := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(tok), wantLower) {
				return true
			}
		}
	}
	return false
}
