// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

//go:build ntaudio_rtmidi && cgo && !js && !ios

package rtmidi

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gitlab.com/gomidi/midi/v2/drivers"
	"gitlab.com/gomidi/midi/v2/drivers/rtmididrv"

	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/midi"
)

// Enabled reports whether the ntaudio_rtmidi build tag and cgo are active.
const Enabled = true

// Driver wraps rtmididrv.Driver behind midi.Driver with hot-plug port monitoring
// and concurrency-safe port lifecycles.
type Driver struct {
	mu       sync.Mutex
	drv      *rtmididrv.Driver
	clk      ntaudio.Clock
	opts     Options
	changes  []midi.PortChangeHandler
	openIns  []*rtInPort
	openOuts []*rtOutPort
	stopPoll chan struct{}
	pollOnce sync.Once
	pollWG   sync.WaitGroup
	closed   bool
}

// New initializes the native OS MIDI backend (CoreMIDI on macOS, ALSA on Linux, WinMM on Windows).
func New(clk ntaudio.Clock, opts Options) (*Driver, error) {
	if err := preflightOSMIDI(); err != nil {
		return nil, err
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = 750 * time.Millisecond
	}
	raw, err := rtmididrv.New()
	if err != nil {
		return nil, err
	}
	return &Driver{
		drv:      raw,
		clk:      clk,
		opts:     opts,
		stopPoll: make(chan struct{}),
	}, nil
}

func (d *Driver) Inputs() ([]midi.PortInfo, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil, midi.ErrPortClosed
	}
	ins, err := d.drv.Ins()
	if err != nil {
		return nil, err
	}
	out := make([]midi.PortInfo, 0, len(ins))
	for _, p := range ins {
		out = append(out, portInfoFromDriver("in", p))
	}
	return out, nil
}

func (d *Driver) Outputs() ([]midi.PortInfo, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil, midi.ErrPortClosed
	}
	outs, err := d.drv.Outs()
	if err != nil {
		return nil, err
	}
	res := make([]midi.PortInfo, 0, len(outs))
	for _, p := range outs {
		res = append(res, portInfoFromDriver("out", p))
	}
	return res, nil
}

func (d *Driver) OpenInput(id string, target ntaudio.TargetID, fn midi.InputHandler) (midi.InputPort, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil, midi.ErrPortClosed
	}
	ins, err := d.drv.Ins()
	if err != nil {
		return nil, err
	}
	infos := make([]midi.PortInfo, len(ins))
	nums := make([]int, len(ins))
	for i, p := range ins {
		infos[i] = portInfoFromDriver("in", p)
		nums[i] = p.Number()
	}
	idx, ok := midi.MatchPortIndex(infos, nums, id)
	if !ok {
		return nil, fmt.Errorf("%w: %q", midi.ErrPortNotFound, id)
	}
	chosen := ins[idx]
	info := infos[idx]
	if err := chosen.Open(); err != nil {
		return nil, err
	}

	ip := &rtInPort{
		info: info,
		port: chosen,
	}
	stopFn, err := chosen.Listen(func(msg []byte, _ int32) {
		if ip.closed.Load() || fn == nil {
			return
		}
		frame := midi.LiveFrameForClock(d.clk, d.opts.DirectPeriodFrames)
		ev, sx, ok := midi.ParseLiveBytes(msg, target, frame)
		if !ok {
			return
		}
		fn(ev, sx)
	}, drivers.ListenConfig{
		SysEx:           true,
		SysExBufferSize: midi.DefaultMaxLiveSysExBytes,
		OnErr: func(_ error) {
			// Survive transient hardware disconnects cleanly without panicking.
		},
	})
	if err != nil {
		_ = chosen.Close()
		return nil, err
	}
	ip.stopFn = stopFn
	d.openIns = append(d.openIns, ip)
	return ip, nil
}

func (d *Driver) OpenOutput(id string) (midi.OutputPort, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil, midi.ErrPortClosed
	}
	outs, err := d.drv.Outs()
	if err != nil {
		return nil, err
	}
	infos := make([]midi.PortInfo, len(outs))
	nums := make([]int, len(outs))
	for i, p := range outs {
		infos[i] = portInfoFromDriver("out", p)
		nums[i] = p.Number()
	}
	idx, ok := midi.MatchPortIndex(infos, nums, id)
	if !ok {
		return nil, fmt.Errorf("%w: %q", midi.ErrPortNotFound, id)
	}
	chosen := outs[idx]
	info := infos[idx]
	if err := chosen.Open(); err != nil {
		return nil, err
	}
	op := &rtOutPort{
		info: info,
		port: chosen,
	}
	d.openOuts = append(d.openOuts, op)
	return op, nil
}

func (d *Driver) OnPortChange(fn midi.PortChangeHandler) {
	if fn == nil {
		return
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return
	}
	d.changes = append(d.changes, fn)
	d.mu.Unlock()

	d.pollOnce.Do(func() {
		d.pollWG.Add(1)
		go d.pollHotPlug()
	})
}

func (d *Driver) Close() error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil
	}
	d.closed = true
	close(d.stopPoll)
	ins := d.openIns
	outs := d.openOuts
	d.openIns = nil
	d.openOuts = nil
	drv := d.drv
	d.mu.Unlock()

	d.pollWG.Wait()
	for _, ip := range ins {
		_ = ip.Close()
	}
	for _, op := range outs {
		_ = op.Close()
	}
	return drv.Close()
}

func (d *Driver) pollHotPlug() {
	defer d.pollWG.Done()
	prevSig, prevValid, _, _ := d.snapshotPorts()
	t := time.NewTicker(d.opts.PollInterval)
	defer t.Stop()
	for {
		select {
		case <-d.stopPoll:
			return
		case <-t.C:
			sig, ok, ins, outs := d.snapshotPorts()
			if !ok {
				continue
			}
			if prevValid && sig == prevSig {
				continue
			}
			prevSig = sig
			prevValid = true
			d.mu.Lock()
			cbs := append([]midi.PortChangeHandler(nil), d.changes...)
			d.mu.Unlock()
			for _, cb := range cbs {
				cb(ins, outs)
			}
		}
	}
}

func (d *Driver) snapshotPorts() (string, bool, []midi.PortInfo, []midi.PortInfo) {
	ins, err1 := d.Inputs()
	outs, err2 := d.Outputs()
	if err1 != nil || err2 != nil {
		return "", false, nil, nil
	}
	var sb strings.Builder
	for _, p := range ins {
		sb.WriteString("I:")
		sb.WriteString(p.ID)
		sb.WriteByte('|')
	}
	for _, p := range outs {
		sb.WriteString("O:")
		sb.WriteString(p.ID)
		sb.WriteByte('|')
	}
	return sb.String(), true, ins, outs
}

func portInfoFromDriver(dir string, p drivers.Port) midi.PortInfo {
	name := strings.TrimSpace(p.String())
	return midi.PortInfo{
		ID:   fmt.Sprintf("%s:%d:%s", dir, p.Number(), name),
		Name: name,
	}
}

type rtInPort struct {
	mu     sync.Mutex
	info   midi.PortInfo
	port   drivers.In
	stopFn func()
	closed atomic.Bool
}

func (p *rtInPort) Info() midi.PortInfo { return p.info }

func (p *rtInPort) Close() error {
	if p.closed.Swap(true) {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopFn != nil {
		p.stopFn()
		p.stopFn = nil
	}
	return p.port.Close()
}

type rtOutPort struct {
	mu     sync.Mutex
	info   midi.PortInfo
	port   drivers.Out
	closed bool
}

func (p *rtOutPort) Info() midi.PortInfo { return p.info }

func (p *rtOutPort) Send(ev ntaudio.Event) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return midi.ErrPortClosed
	}
	return midi.EncodeLiveEventMessages(ev, func(msg []byte) error {
		if err := p.port.Send(msg); err != nil {
			return midi.ErrPortClosed
		}
		return nil
	})
}

func (p *rtOutPort) SendSysEx(payload []byte) error {
	framed, err := midi.FrameSysEx(payload)
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return midi.ErrPortClosed
	}
	if err := p.port.Send(framed); err != nil {
		return midi.ErrPortClosed
	}
	return nil
}

func (p *rtOutPort) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}
	p.closed = true
	return p.port.Close()
}
