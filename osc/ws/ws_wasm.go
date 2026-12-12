// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

//go:build js && wasm

package ws

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"syscall/js"

	"nimbleterminal.dev/ntaudio/osc"
)

// Hub is not supported inside browser WASM.
type Hub struct{}

func NewHub(_ HubConfig) *Hub            { return &Hub{} }
func (*Hub) Send(_ osc.Packet) error     { return ErrUnsupportedHub }
func (*Hub) BroadcastRaw(_ []byte) error { return ErrUnsupportedHub }
func (*Hub) ClientCount() int            { return 0 }
func (*Hub) Close() error                { return nil }

// Client wraps a browser WebSocket (binaryType = "arraybuffer") for OSC I/O inside a Web Worker.
type Client struct {
	mu      sync.Mutex
	sock    js.Value
	lim     osc.Limits
	router  *osc.Router
	onRaw   RawHandler
	ready   atomic.Bool
	closed  atomic.Bool
	onOpen  js.Func
	onMsg   js.Func
	onErr   js.Func
	onClose js.Func
}

// Dial opens a browser WebSocket to wsURL and resolves once the connection opens
// (or fails/cancels via ctx).
func Dial(ctx context.Context, wsURL string, router *osc.Router, onRaw RawHandler) (*Client, error) {
	wsCtor := js.Global().Get("WebSocket")
	if wsCtor.IsUndefined() || wsCtor.IsNull() {
		return nil, fmt.Errorf("osc/ws: global WebSocket constructor unavailable")
	}

	lim := osc.DefaultLimits()
	var sock js.Value
	var ctorErr error
	func() {
		defer func() {
			if r := recover(); r != nil {
				ctorErr = fmt.Errorf("%w: %v", ErrUpgradeFailed, r)
			}
		}()
		sock = wsCtor.New(wsURL)
	}()
	if ctorErr != nil {
		return nil, ctorErr
	}
	sock.Set("binaryType", "arraybuffer")

	c := &Client{
		sock:   sock,
		lim:    lim,
		router: router,
		onRaw:  onRaw,
	}

	openCh := make(chan error, 1)
	var once sync.Once
	finishOpen := func(err error) {
		once.Do(func() { openCh <- err })
	}

	c.onOpen = js.FuncOf(func(_ js.Value, _ []js.Value) any {
		c.ready.Store(true)
		finishOpen(nil)
		return nil
	})
	c.onErr = js.FuncOf(func(_ js.Value, _ []js.Value) any {
		finishOpen(ErrNotConnected)
		return nil
	})
	c.onClose = js.FuncOf(func(_ js.Value, _ []js.Value) any {
		c.ready.Store(false)
		finishOpen(ErrNotConnected)
		return nil
	})
	c.onMsg = js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) == 0 || c.closed.Load() {
			return nil
		}
		dataVal := args[0].Get("data")
		if dataVal.IsUndefined() || dataVal.IsNull() {
			return nil
		}
		u8 := js.Global().Get("Uint8Array").New(dataVal)
		n := u8.Get("byteLength").Int()
		if n <= 0 || n > c.lim.MaxPacketBytes {
			return nil
		}
		raw := make([]byte, n)
		js.CopyBytesToGo(raw, u8)
		pkt, err := osc.ParsePacketWithLimits(raw, c.lim)
		if err != nil {
			return nil
		}
		reply := func(resp osc.Packet) error {
			return c.Send(resp)
		}
		if c.router != nil {
			_ = c.router.DispatchPacket(pkt, reply)
		}
		if c.onRaw != nil {
			c.onRaw(raw, pkt, reply)
		}
		return nil
	})

	sock.Set("onopen", c.onOpen)
	sock.Set("onerror", c.onErr)
	sock.Set("onclose", c.onClose)
	sock.Set("onmessage", c.onMsg)

	select {
	case err := <-openCh:
		if err != nil {
			_ = c.Close()
			return nil, err
		}
		return c, nil
	case <-ctx.Done():
		_ = c.Close()
		return nil, ctx.Err()
	}
}

// Send encodes pkt and sends it over the browser WebSocket.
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

// SendRaw sends pre-encoded OSC bytes over the browser WebSocket.
func (c *Client) SendRaw(raw []byte) (err error) {
	if c == nil || c.closed.Load() || !c.ready.Load() {
		return ErrNotConnected
	}
	u8 := js.Global().Get("Uint8Array").New(len(raw))
	js.CopyBytesToJS(u8, raw)
	c.mu.Lock()
	defer c.mu.Unlock()
	defer func() {
		if r := recover(); r != nil {
			err = ErrNotConnected
		}
	}()
	c.sock.Call("send", u8)
	return nil
}

// Close closes the browser WebSocket and releases all JS callbacks.
func (c *Client) Close() error {
	if c == nil || c.closed.Swap(true) {
		return nil
	}
	c.ready.Store(false)
	c.mu.Lock()
	if !c.sock.IsUndefined() && !c.sock.IsNull() {
		c.sock.Set("onopen", js.Null())
		c.sock.Set("onerror", js.Null())
		c.sock.Set("onclose", js.Null())
		c.sock.Set("onmessage", js.Null())
		c.sock.Call("close")
	}
	c.mu.Unlock()
	c.onOpen.Release()
	c.onErr.Release()
	c.onClose.Release()
	c.onMsg.Release()
	return nil
}
