// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package midi

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"

	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/internal/ring"
)

const (
	// DefaultMaxLiveSysExBytes bounds live SysEx messages received or sent on a port.
	DefaultMaxLiveSysExBytes = 64 * 1024
	// DefaultFallbackDirectFrames is added to NowFrames when RenderAheadFrames == 0
	// (desktop low-latency Config.Direct mode) and no period override is supplied.
	DefaultFallbackDirectFrames = 256
)

var (
	ErrPortNotFound     = errors.New("midi: port not found")
	ErrPortClosed       = errors.New("midi: port closed or disconnected")
	ErrPermissionDenied = errors.New("midi: MIDI access permission denied")
	ErrInvalidMIDIBytes = errors.New("midi: invalid or unsupported MIDI message")
)

// LiveFrameForClock computes the target engine frame for an incoming live MIDI
// event: NowFrames + RenderAheadFrames on ring-buffered outputs, or
// NowFrames + directPeriodFrames when RenderAheadFrames == 0 (low-latency Direct mode).
func LiveFrameForClock(clk ntaudio.Clock, directPeriodFrames uint64) uint64 {
	if clk == nil {
		return 0
	}
	snap := clk.Snapshot()
	if snap.RenderAheadFrames > 0 {
		return snap.NowFrames + snap.RenderAheadFrames
	}
	if directPeriodFrames == 0 {
		directPeriodFrames = DefaultFallbackDirectFrames
	}
	return snap.NowFrames + directPeriodFrames
}

// ParseLiveBytes decodes a single live MIDI 1.0 packet (channel voice message or
// SysEx packet) into a fixed-size ntaudio.Event or raw SysEx payload (stripped
// of F0/F7 framing). Returns ok=false for ignored system real-time bytes or
// truncated messages.
func ParseLiveBytes(raw []byte, target ntaudio.TargetID, frame uint64) (ev ntaudio.Event, sysex []byte, ok bool) {
	if len(raw) == 0 {
		return ntaudio.Event{}, nil, false
	}
	status := raw[0]
	if status < 0x80 {
		return ntaudio.Event{}, nil, false
	}

	if status == 0xF0 {
		if len(raw) < 2 || raw[len(raw)-1] != 0xF7 {
			return ntaudio.Event{}, nil, false
		}
		end := len(raw) - 1
		if end-1 > DefaultMaxLiveSysExBytes {
			return ntaudio.Event{}, nil, false
		}
		for _, b := range raw[1:end] {
			if b >= 0x80 {
				return ntaudio.Event{}, nil, false
			}
		}
		payload := bytes.Clone(raw[1:end])
		if isSystemResetSysEx(payload) {
			return ntaudio.SystemResetEvent(frame, target), payload, true
		}
		return ntaudio.Event{Frame: frame, Target: target, Kind: ntaudio.EventInvalid}, payload, true
	}
	if status == 0xFF {
		return ntaudio.SystemResetEvent(frame, target), nil, true
	}
	if status > 0xF0 {
		// Ignore MIDI Clock (F8), Active Sensing (FE), Song Select, etc. in v1.
		return ntaudio.Event{}, nil, false
	}

	kindNibble := status & 0xF0
	ch := status & 0x0F
	switch kindNibble {
	case 0x80:
		if len(raw) < 3 {
			return ntaudio.Event{}, nil, false
		}
		return ntaudio.NoteOffEvent(frame, target, ch, raw[1]&0x7F, raw[2]&0x7F), nil, true
	case 0x90:
		if len(raw) < 3 {
			return ntaudio.Event{}, nil, false
		}
		return ntaudio.NoteOnEvent(frame, target, ch, raw[1]&0x7F, raw[2]&0x7F), nil, true
	case 0xA0:
		if len(raw) < 3 {
			return ntaudio.Event{}, nil, false
		}
		return ntaudio.PolyPressureEvent(frame, target, ch, raw[1]&0x7F, raw[2]&0x7F), nil, true
	case 0xB0:
		if len(raw) < 3 {
			return ntaudio.Event{}, nil, false
		}
		cc := raw[1] & 0x7F
		val := raw[2] & 0x7F
		switch cc {
		case ntaudio.CCAllSoundOff:
			return ntaudio.AllSoundOffEvent(frame, target, ch, false), nil, true
		case ntaudio.CCResetAllCtrl:
			return ntaudio.ResetControllersEvent(frame, target, ch, false), nil, true
		case ntaudio.CCAllNotesOff:
			return ntaudio.AllNotesOffEvent(frame, target, ch, false), nil, true
		default:
			return ntaudio.CCEvent(frame, target, ch, cc, val), nil, true
		}
	case 0xC0:
		if len(raw) < 2 {
			return ntaudio.Event{}, nil, false
		}
		return ntaudio.ProgramEvent(frame, target, ch, raw[1]&0x7F), nil, true
	case 0xD0:
		if len(raw) < 2 {
			return ntaudio.Event{}, nil, false
		}
		return ntaudio.ChannelPressureEvent(frame, target, ch, raw[1]&0x7F), nil, true
	case 0xE0:
		if len(raw) < 3 {
			return ntaudio.Event{}, nil, false
		}
		raw14 := (uint16(raw[2]&0x7F) << 7) | uint16(raw[1]&0x7F)
		return ntaudio.PitchBendEvent(frame, target, ch, raw14), nil, true
	default:
		return ntaudio.Event{}, nil, false
	}
}

// EncodeLiveEvent encodes a channel Event into 2 or 3 MIDI 1.0 wire bytes in dst
// (len(dst) >= 3). For EventProgram with EventProgramHasBankFlag set, callers
// wishing to emit Bank Select CC0/CC32 first should use EncodeLiveEventMessages.
func EncodeLiveEvent(ev ntaudio.Event, dst []byte) (int, bool) {
	if len(dst) < 3 {
		return 0, false
	}
	ch := ev.Chan & 0x0F
	switch ev.Kind {
	case ntaudio.EventNoteOn:
		dst[0] = 0x90 | ch
		dst[1] = ev.A & 0x7F
		dst[2] = ev.B & 0x7F
		return 3, true
	case ntaudio.EventNoteOff:
		dst[0] = 0x80 | ch
		dst[1] = ev.A & 0x7F
		dst[2] = ev.B & 0x7F
		return 3, true
	case ntaudio.EventPolyPressure:
		dst[0] = 0xA0 | ch
		dst[1] = ev.A & 0x7F
		dst[2] = ev.B & 0x7F
		return 3, true
	case ntaudio.EventCC:
		dst[0] = 0xB0 | ch
		dst[1] = ev.A & 0x7F
		dst[2] = ev.B & 0x7F
		return 3, true
	case ntaudio.EventProgram:
		dst[0] = 0xC0 | ch
		dst[1] = ev.A & 0x7F
		return 2, true
	case ntaudio.EventChannelPressure:
		dst[0] = 0xD0 | ch
		dst[1] = ev.A & 0x7F
		return 2, true
	case ntaudio.EventPitchBend:
		raw14 := ev.PitchBendRaw14()
		dst[0] = 0xE0 | ch
		dst[1] = byte(raw14 & 0x7F)
		dst[2] = byte((raw14 >> 7) & 0x7F)
		return 3, true
	case ntaudio.EventAllSoundOff:
		dst[0] = 0xB0 | ch
		dst[1] = ntaudio.CCAllSoundOff
		dst[2] = 0
		return 3, true
	case ntaudio.EventResetControllers:
		dst[0] = 0xB0 | ch
		dst[1] = ntaudio.CCResetAllCtrl
		dst[2] = 0
		return 3, true
	case ntaudio.EventAllNotesOff:
		dst[0] = 0xB0 | ch
		dst[1] = ntaudio.CCAllNotesOff
		dst[2] = 0
		return 3, true
	case ntaudio.EventSystemReset:
		dst[0] = 0xFF
		return 1, true
	default:
		return 0, false
	}
}

// EncodeLiveEventMessages emits the complete wire-level MIDI 1.0 message sequence
// for ev via emit, including Bank Select CC0/CC32 before a bank-stamped Program
// Change and 16-channel fan-out when EventAllChannelsFlag is set on channel-mode
// reset events (AllSoundOff, ResetControllers, AllNotesOff).
func EncodeLiveEventMessages(ev ntaudio.Event, emit func([]byte) error) error {
	switch ev.Kind {
	case ntaudio.EventAllSoundOff, ntaudio.EventResetControllers, ntaudio.EventAllNotesOff:
		if (ev.B & ntaudio.EventAllChannelsFlag) != 0 {
			var buf [3]byte
			for ch := uint8(0); ch < 16; ch++ {
				single := ev
				single.Chan = ch
				single.B = 0
				n, ok := EncodeLiveEvent(single, buf[:])
				if !ok {
					return ErrInvalidMIDIBytes
				}
				if err := emit(buf[:n]); err != nil {
					return err
				}
			}
			return nil
		}
	case ntaudio.EventProgram:
		if (ev.Aux & ntaudio.EventProgramHasBankFlag) != 0 {
			ch := ev.Chan & 0x0F
			if err := emit([]byte{0xB0 | ch, ntaudio.CCBankSelectMSB, ev.B & 0x7F}); err != nil {
				return err
			}
			if err := emit([]byte{0xB0 | ch, ntaudio.CCBankSelectLSB, byte(ev.Aux & 0x7F)}); err != nil {
				return err
			}
		}
	}
	var buf [3]byte
	n, ok := EncodeLiveEvent(ev, buf[:])
	if !ok {
		return ErrInvalidMIDIBytes
	}
	return emit(buf[:n])
}

// FrameSysEx validates and wraps a raw SysEx payload with 0xF0 ... 0xF7 framing.
func FrameSysEx(payload []byte) ([]byte, error) {
	if len(payload) == 0 {
		return nil, ErrInvalidMIDIBytes
	}
	body := payload
	if body[0] == 0xF0 {
		body = body[1:]
	}
	if len(body) > 0 && body[len(body)-1] == 0xF7 {
		body = body[:len(body)-1]
	}
	if len(body) > DefaultMaxLiveSysExBytes {
		return nil, ErrSysExTooLarge
	}
	for _, b := range body {
		if b >= 0x80 {
			return nil, fmt.Errorf("%w: SysEx data byte 0x%02x >= 0x80", ErrInvalidMIDIBytes, b)
		}
	}
	framed := make([]byte, len(body)+2)
	framed[0] = 0xF0
	copy(framed[1:], body)
	framed[len(framed)-1] = 0xF7
	return framed, nil
}

// MatchPortIndex resolves a user port query against ports (and optional driver
// portNumbers) in strict priority order across all ports so substring matches
// never shadow an exact ID, exact Name, or exact port number:
//  1. Reject empty or whitespace-only queries.
//  2. Exact PortInfo.ID match.
//  3. Exact PortInfo.Name match.
//  4. Exact port number match (portNumbers[i], or slice index i when portNumbers is nil).
//  5. Case-insensitive exact PortInfo.Name match.
//  6. Case-insensitive substring match on PortInfo.Name.
func MatchPortIndex(ports []PortInfo, portNumbers []int, query string) (int, bool) {
	if strings.TrimSpace(query) == "" {
		return -1, false
	}
	for i, p := range ports {
		if p.ID == query {
			return i, true
		}
	}
	for i, p := range ports {
		if p.Name == query {
			return i, true
		}
	}
	for i := range ports {
		num := i
		if i < len(portNumbers) {
			num = portNumbers[i]
		}
		if strconv.Itoa(num) == query {
			return i, true
		}
	}
	for i, p := range ports {
		if strings.EqualFold(p.Name, query) {
			return i, true
		}
	}
	lq := strings.ToLower(query)
	for i, p := range ports {
		if strings.Contains(strings.ToLower(p.Name), lq) {
			return i, true
		}
	}
	return -1, false
}

// InputRingHandler returns an InputHandler that stamps live incoming channel
// messages with LiveFrameForClock(clk, directPeriodFrames) and pushes them onto
// dst without blocking, forwarding optional SysEx/control messages to onSysEx.
// Safe to share across multiple InputPorts concurrently.
func InputRingHandler(clk ntaudio.Clock, directPeriodFrames uint64, dst *ring.SPSC[ntaudio.Event], onSysEx func(sysex []byte)) InputHandler {
	var pushMu sync.Mutex
	return func(ev ntaudio.Event, sysex []byte) {
		frame := LiveFrameForClock(clk, directPeriodFrames)
		if ev.Kind != ntaudio.EventInvalid && dst != nil {
			if ev.Frame == 0 {
				ev.Frame = frame
			}
			pushMu.Lock()
			dst.TryPush(ev)
			pushMu.Unlock()
		}
		if len(sysex) > 0 && onSysEx != nil {
			onSysEx(sysex)
		}
	}
}

// LoopbackDriver is an in-memory, hot-pluggable MIDI Driver for headless tests
// and virtual cross-component MIDI routing on any surface.
type LoopbackDriver struct {
	mu      sync.Mutex
	closed  bool
	nextSub uint64
	ports   map[string]*loopbackEndpoint
	order   []string
	changes []PortChangeHandler
}

type loopbackSub struct {
	id     uint64
	target ntaudio.TargetID
	fn     InputHandler
}

type loopbackEndpoint struct {
	info      PortInfo
	connected bool
	subs      []loopbackSub
	sent      [][]byte
}

// NewLoopbackDriver creates an empty LoopbackDriver.
func NewLoopbackDriver() *LoopbackDriver {
	return &LoopbackDriver{
		ports: make(map[string]*loopbackEndpoint),
	}
}

// Plug registers or reconnects a virtual input+output port and notifies OnPortChange subscribers.
func (d *LoopbackDriver) Plug(info PortInfo) {
	d.mu.Lock()
	ep, exists := d.ports[info.ID]
	if !exists {
		ep = &loopbackEndpoint{info: info, connected: true}
		d.ports[info.ID] = ep
		d.order = append(d.order, info.ID)
	} else {
		ep.info = info
		ep.connected = true
	}
	ins, outs, cbs := d.snapshotLocked()
	d.mu.Unlock()
	for _, cb := range cbs {
		cb(ins, outs)
	}
}

// Unplug simulates a hot-unplug disconnect of port id. Open handles survive
// without panicking and return ErrPortClosed on subsequent writes.
func (d *LoopbackDriver) Unplug(id string) {
	d.mu.Lock()
	ep, exists := d.ports[id]
	if !exists || !ep.connected {
		d.mu.Unlock()
		return
	}
	ep.connected = false
	ins, outs, cbs := d.snapshotLocked()
	d.mu.Unlock()
	for _, cb := range cbs {
		cb(ins, outs)
	}
}

// InjectRaw simulates incoming hardware MIDI bytes arriving on port id.
func (d *LoopbackDriver) InjectRaw(id string, raw []byte, frame uint64) bool {
	d.mu.Lock()
	ep := d.ports[id]
	if ep == nil || !ep.connected || len(ep.subs) == 0 {
		d.mu.Unlock()
		return false
	}
	subs := slices.Clone(ep.subs)
	d.mu.Unlock()

	delivered := false
	for _, s := range subs {
		ev, sx, ok := ParseLiveBytes(raw, s.target, frame)
		if !ok {
			continue
		}
		delivered = true
		if s.fn != nil {
			s.fn(ev, sx)
		}
	}
	return delivered
}

// SentPackets returns a copy of all raw MIDI packets transmitted via OutputPort on id.
func (d *LoopbackDriver) SentPackets(id string) [][]byte {
	d.mu.Lock()
	defer d.mu.Unlock()
	ep := d.ports[id]
	if ep == nil {
		return nil
	}
	out := make([][]byte, len(ep.sent))
	for i, b := range ep.sent {
		out[i] = bytes.Clone(b)
	}
	return out
}

func (d *LoopbackDriver) Inputs() ([]PortInfo, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil, ErrPortClosed
	}
	ins, _, _ := d.snapshotLocked()
	return ins, nil
}

func (d *LoopbackDriver) Outputs() ([]PortInfo, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil, ErrPortClosed
	}
	_, outs, _ := d.snapshotLocked()
	return outs, nil
}

func (d *LoopbackDriver) findEndpointLocked(query string) *loopbackEndpoint {
	if strings.TrimSpace(query) == "" {
		return nil
	}
	if ep := d.ports[query]; ep != nil && ep.connected {
		return ep
	}
	var infos []PortInfo
	var eps []*loopbackEndpoint
	for _, id := range d.order {
		if ep := d.ports[id]; ep != nil && ep.connected {
			infos = append(infos, ep.info)
			eps = append(eps, ep)
		}
	}
	idx, ok := MatchPortIndex(infos, nil, query)
	if !ok {
		return nil
	}
	return eps[idx]
}

func (d *LoopbackDriver) OpenInput(id string, target ntaudio.TargetID, fn InputHandler) (InputPort, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil, ErrPortClosed
	}
	ep := d.findEndpointLocked(id)
	if ep == nil {
		return nil, ErrPortNotFound
	}
	d.nextSub++
	subID := d.nextSub
	ep.subs = append(ep.subs, loopbackSub{id: subID, target: target, fn: fn})
	return &loopbackInPort{drv: d, id: ep.info.ID, subID: subID, info: ep.info}, nil
}

func (d *LoopbackDriver) OpenOutput(id string) (OutputPort, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil, ErrPortClosed
	}
	ep := d.findEndpointLocked(id)
	if ep == nil {
		return nil, ErrPortNotFound
	}
	return &loopbackOutPort{drv: d, id: ep.info.ID, info: ep.info}, nil
}

func (d *LoopbackDriver) OnPortChange(fn PortChangeHandler) {
	if fn == nil {
		return
	}
	d.mu.Lock()
	d.changes = append(d.changes, fn)
	d.mu.Unlock()
}

func (d *LoopbackDriver) Close() error {
	d.mu.Lock()
	d.closed = true
	for _, ep := range d.ports {
		ep.subs = nil
		ep.connected = false
	}
	d.mu.Unlock()
	return nil
}

func (d *LoopbackDriver) snapshotLocked() ([]PortInfo, []PortInfo, []PortChangeHandler) {
	var list []PortInfo
	for _, id := range d.order {
		if ep := d.ports[id]; ep != nil && ep.connected {
			list = append(list, ep.info)
		}
	}
	cbs := make([]PortChangeHandler, len(d.changes))
	copy(cbs, d.changes)
	return list, slices.Clone(list), cbs
}

type loopbackInPort struct {
	drv    *LoopbackDriver
	id     string
	subID  uint64
	info   PortInfo
	closed bool
}

func (p *loopbackInPort) Info() PortInfo { return p.info }
func (p *loopbackInPort) Close() error {
	p.drv.mu.Lock()
	if !p.closed {
		p.closed = true
		if ep := p.drv.ports[p.id]; ep != nil {
			rem := ep.subs[:0]
			for _, s := range ep.subs {
				if s.id != p.subID {
					rem = append(rem, s)
				}
			}
			ep.subs = rem
		}
	}
	p.drv.mu.Unlock()
	return nil
}

type loopbackOutPort struct {
	drv    *LoopbackDriver
	id     string
	info   PortInfo
	closed bool
}

func (p *loopbackOutPort) Info() PortInfo { return p.info }

func (p *loopbackOutPort) Send(ev ntaudio.Event) error {
	p.drv.mu.Lock()
	defer p.drv.mu.Unlock()
	if p.closed || p.drv.closed {
		return ErrPortClosed
	}
	ep := p.drv.ports[p.id]
	if ep == nil || !ep.connected {
		return ErrPortClosed
	}
	return EncodeLiveEventMessages(ev, func(msg []byte) error {
		ep.sent = append(ep.sent, bytes.Clone(msg))
		return nil
	})
}

func (p *loopbackOutPort) SendSysEx(payload []byte) error {
	framed, err := FrameSysEx(payload)
	if err != nil {
		return err
	}
	p.drv.mu.Lock()
	defer p.drv.mu.Unlock()
	if p.closed || p.drv.closed {
		return ErrPortClosed
	}
	ep := p.drv.ports[p.id]
	if ep == nil || !ep.connected {
		return ErrPortClosed
	}
	ep.sent = append(ep.sent, framed)
	return nil
}

func (p *loopbackOutPort) Close() error {
	p.drv.mu.Lock()
	p.closed = true
	p.drv.mu.Unlock()
	return nil
}
