// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package osc

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/internal/ring"
)

const (
	// DefaultRouterEventCapacity is the default SPSC ring depth for resolved OSC Events.
	DefaultRouterEventCapacity = 4096

	// maxPendingTransportTimers bounds deferred time.AfterFunc timers for future-timetagged
	// /transport/* bundles so hostile UDP floods cannot spawn unbounded timers.
	maxPendingTransportTimers = 256

	// maxTransportSeconds caps OSC seek/loop seconds (~1 year) to prevent int64 nanosecond overflow.
	maxTransportSeconds = 86400.0 * 365.0

	// DescribeRequestAddress queries a running ntaudio instance for its OSC address table.
	DescribeRequestAddress = "/ntaudio/describe"
	// DescribeEntryAddress carries one documented endpoint in a /ntaudio/describe reply bundle.
	DescribeEntryAddress = "/ntaudio/address"
	// DescribeEndAddress terminates a /ntaudio/describe reply bundle with total entry count.
	DescribeEndAddress = "/ntaudio/describe/end"
)

// TransportController is the transport control surface driven by /transport/* OSC messages.
// *seq.Sequencer satisfies this interface directly.
type TransportController interface {
	Play() bool
	Stop() bool
	Seek(pos time.Duration) bool
	SetRate(rate float64) bool
	SetLoop(start, end time.Duration, enabled bool) bool
}

// ReplyFunc transmits a response Packet (such as /ntaudio/describe) back to the requester.
type ReplyFunc func(pkt Packet) error

// Sender transmits outbound OSC Packets (used by Mirror and OSC clients).
type Sender interface {
	Send(pkt Packet) error
}

// AddressDoc describes an exposed OSC endpoint for /ntaudio/describe discovery.
type AddressDoc struct {
	Address     string
	TypeTags    string
	Min         float32
	Max         float32
	Description string
}

// ParamDescriptor binds /node/<NodeID>/<Param> to a render-side (Target, ParamID) pair.
type ParamDescriptor struct {
	NodeID      string
	Param       string
	Target      ntaudio.TargetID
	ParamID     uint32
	Min         float32
	Max         float32
	Default     float32
	Description string
}

// HandlerFunc handles custom control-side OSC messages matched by pattern.
type HandlerFunc func(msg *Message, targetFrame uint64, reply ReplyFunc)

type customHandler struct {
	pattern string
	doc     AddressDoc
	fn      HandlerFunc
}

type emitterBinding struct {
	id     string
	target ntaudio.TargetID
	onPos  func(x, y, z float32)
	onGain func(gain float32)
}

// RouterConfig configures an OSC Router.
type RouterConfig struct {
	Clock         ntaudio.Clock
	Transport     TransportController
	Limits        Limits
	EventCapacity int
	NowFunc       func() time.Time // defaults to time.Now
}

// Router parses incoming OSC packets, resolves addresses and timetags on the
// control side, and emits fixed-size pointer-free ntaudio.Event values into its
// dedicated single-producer SPSC ring.
type Router struct {
	mu            sync.Mutex
	transportMu   sync.Mutex
	pendingTimers atomic.Int32
	clk           ntaudio.Clock
	transport     TransportController
	lim           Limits
	nowFn         func() time.Time
	events        *ring.SPSC[ntaudio.Event]
	instruments   map[string]ntaudio.TargetID
	hasExplicitIn bool
	emitters      map[string]emitterBinding
	nodeParams    map[string]ParamDescriptor // key: "/node/<id>/<param>"
	custom        []customHandler
	taps          []func(ntaudio.OSCMessage)
	eventTaps     []func(ntaudio.Event)
}

// NewRouter creates a new control-side OSC Router.
func NewRouter(cfg RouterConfig) *Router {
	capEv := cfg.EventCapacity
	if capEv <= 0 {
		capEv = DefaultRouterEventCapacity
	}
	nowFn := cfg.NowFunc
	if nowFn == nil {
		nowFn = time.Now
	}
	r := &Router{
		clk:         cfg.Clock,
		transport:   cfg.Transport,
		lim:         cfg.Limits.withDefaults(),
		nowFn:       nowFn,
		events:      ring.New[ntaudio.Event](capEv),
		instruments: map[string]ntaudio.TargetID{"0": ntaudio.GlobalTarget, "default": ntaudio.GlobalTarget},
		emitters:    make(map[string]emitterBinding),
		nodeParams:  make(map[string]ParamDescriptor),
	}
	return r
}

// Events returns the Router's single-producer SPSC Event ring to attach to a
// SongRenderer or Engine.
func (r *Router) Events() *ring.SPSC[ntaudio.Event] {
	return r.events
}

// SetClock updates the Clock used to map OSC timetags onto sample frames.
func (r *Router) SetClock(clk ntaudio.Clock) {
	r.mu.Lock()
	r.clk = clk
	r.mu.Unlock()
}

// SetTransport updates the TransportController driven by /transport/*.
func (r *Router) SetTransport(tc TransportController) {
	r.mu.Lock()
	r.transport = tc
	r.mu.Unlock()
}

// RegisterInstrument maps /inst/<id>/* to target.
func (r *Router) RegisterInstrument(id string, target ntaudio.TargetID) {
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}
	r.mu.Lock()
	r.instruments[id] = target
	if target != ntaudio.GlobalTarget {
		r.hasExplicitIn = true
	}
	r.mu.Unlock()
}

// RegisterEmitter maps /emitter/<id>/pos and /emitter/<id>/gain to target, with
// optional control-side callbacks (e.g., to update an Apple shared emitter table
// or NT3D component).
func (r *Router) RegisterEmitter(id string, target ntaudio.TargetID, onPos func(x, y, z float32), onGain func(gain float32)) {
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}
	r.mu.Lock()
	r.emitters[id] = emitterBinding{
		id:     id,
		target: target,
		onPos:  onPos,
		onGain: onGain,
	}
	r.mu.Unlock()
}

// RegisterParam binds /node/<NodeID>/<Param> to (Target, ParamID) with [Min, Max] clamping.
func (r *Router) RegisterParam(desc ParamDescriptor) {
	if desc.NodeID == "" || desc.Param == "" {
		return
	}
	addr := "/node/" + desc.NodeID + "/" + desc.Param
	r.mu.Lock()
	r.nodeParams[addr] = desc
	r.mu.Unlock()
}

// Handle registers an application-level OSC pattern handler and includes doc in
// /ntaudio/describe replies.
func (r *Router) Handle(pattern string, doc AddressDoc, fn HandlerFunc) {
	if pattern == "" || fn == nil {
		return
	}
	if doc.Address == "" {
		doc.Address = pattern
	}
	r.mu.Lock()
	r.custom = append(r.custom, customHandler{pattern: pattern, doc: doc, fn: fn})
	r.mu.Unlock()
}

// OnMessage registers a control-side tap receiving parsed OSCMessages.
func (r *Router) OnMessage(fn func(ntaudio.OSCMessage)) {
	if fn == nil {
		return
	}
	r.mu.Lock()
	r.taps = append(r.taps, fn)
	r.mu.Unlock()
}

// OnInstrumentEvent registers a control-side tap receiving resolved live
// instrument Events (NoteOn, NoteOff, CC, Program, PitchBend, AllNotesOff).
func (r *Router) OnInstrumentEvent(fn func(ntaudio.Event)) {
	if fn == nil {
		return
	}
	r.mu.Lock()
	r.eventTaps = append(r.eventTaps, fn)
	r.mu.Unlock()
}

// DispatchBytes parses raw under Router's configured Limits and dispatches all
// contained messages.
func (r *Router) DispatchBytes(raw []byte, reply ReplyFunc) error {
	pkt, err := ParsePacketWithLimits(raw, r.lim)
	if err != nil {
		return err
	}
	return r.DispatchPacket(pkt, reply)
}

// DispatchPacket dispatches a decoded OSC Message or Bundle.
// User callbacks and network ReplyFunc calls execute outside r.mu so handlers
// are re-entrant and slow network peers never stall OSC routing.
func (r *Router) DispatchPacket(pkt Packet, reply ReplyFunc) error {
	if pkt == nil {
		return ErrEmptyPacket
	}
	var postActions []func()
	r.mu.Lock()
	now := r.nowFn()
	err := r.dispatchLocked(pkt, ImmediateTimetag, now, reply, &postActions)
	r.mu.Unlock()
	for _, fn := range postActions {
		fn()
	}
	return err
}

func (r *Router) dispatchLocked(pkt Packet, inheritedTag Timetag, now time.Time, reply ReplyFunc, post *[]func()) error {
	switch p := pkt.(type) {
	case *Bundle:
		tag := p.Timetag
		if tag == 0 {
			tag = inheritedTag
		}
		for _, elem := range p.Elements {
			if err := r.dispatchLocked(elem, tag, now, reply, post); err != nil {
				return err
			}
		}
		return nil
	case *Message:
		frame := ResolveFrame(inheritedTag, now, r.clk, r.lim.MaxFutureSchedule)
		r.stageTapsLocked(p, frame, post)
		return r.routeMessageLocked(p, inheritedTag, now, frame, reply, post)
	default:
		return ErrCorruptPacket
	}
}

func (r *Router) stageTapsLocked(msg *Message, frame uint64, post *[]func()) {
	if len(r.taps) == 0 {
		return
	}
	sr := ntaudio.SampleRate
	if r.clk != nil && r.clk.SampleRate() > 0 {
		sr = r.clk.SampleRate()
	}
	args := make([]any, len(msg.Args))
	for i, a := range msg.Args {
		args[i] = a.Value()
	}
	ctrl := ntaudio.OSCMessage{
		Time:    ntaudio.FramesToDuration(frame, sr),
		Address: msg.Address,
		Args:    args,
	}
	tapsCopy := make([]func(ntaudio.OSCMessage), len(r.taps))
	copy(tapsCopy, r.taps)
	*post = append(*post, func() {
		for _, tap := range tapsCopy {
			tap(ctrl)
		}
	})
}

func clampSecondsToDuration(sec float64) time.Duration {
	if math.IsNaN(sec) || sec <= 0 {
		return 0
	}
	if sec > maxTransportSeconds {
		sec = maxTransportSeconds
	}
	return time.Duration(math.Round(sec * float64(time.Second)))
}

func (r *Router) routeMessageLocked(msg *Message, tag Timetag, now time.Time, frame uint64, reply ReplyFunc, post *[]func()) error {
	pat := msg.Address

	// 1. Discovery: exact /ntaudio/describe only (never triggered by broad wildcards like //*)
	if pat == DescribeRequestAddress {
		if reply != nil {
			bundle := r.buildDescribeBundleLocked()
			*post = append(*post, func() {
				_ = reply(bundle)
			})
		}
		return nil
	}

	// 2. Transport endpoints: /transport/{play,stop,seek,rate,loop}
	if r.transport != nil {
		tc := r.transport
		delay := time.Duration(0)
		if !tag.IsImmediate() && !now.IsZero() {
			if d := tag.Time().Sub(now); d > 0 {
				if d > r.lim.MaxFutureSchedule {
					d = r.lim.MaxFutureSchedule
				}
				delay = d
			}
		}
		runTransport := func(fn func()) {
			if delay <= 0 {
				*post = append(*post, func() {
					r.transportMu.Lock()
					fn()
					r.transportMu.Unlock()
				})
				return
			}
			for {
				cur := r.pendingTimers.Load()
				if cur >= maxPendingTransportTimers {
					return
				}
				if r.pendingTimers.CompareAndSwap(cur, cur+1) {
					break
				}
			}
			time.AfterFunc(delay, func() {
				defer r.pendingTimers.Add(-1)
				r.transportMu.Lock()
				fn()
				r.transportMu.Unlock()
			})
		}
		if MatchPattern(pat, "/transport/play") {
			runTransport(func() { _ = tc.Play() })
		}
		if MatchPattern(pat, "/transport/stop") {
			runTransport(func() { _ = tc.Stop() })
		}
		if MatchPattern(pat, "/transport/seek") && len(msg.Args) >= 1 {
			if sec, ok := msg.Args[0].NumericFloat64(); ok {
				pos := clampSecondsToDuration(sec)
				runTransport(func() { _ = tc.Seek(pos) })
			}
		}
		if MatchPattern(pat, "/transport/rate") && len(msg.Args) >= 1 {
			if rate, ok := msg.Args[0].NumericFloat64(); ok {
				runTransport(func() { _ = tc.SetRate(rate) })
			}
		}
		if MatchPattern(pat, "/transport/loop") && len(msg.Args) >= 2 {
			startSec, ok1 := msg.Args[0].NumericFloat64()
			endSec, ok2 := msg.Args[1].NumericFloat64()
			if ok1 && ok2 {
				enabled := true
				if len(msg.Args) >= 3 {
					if v, ok := msg.Args[2].NumericInt64(); ok {
						enabled = v != 0
					}
				}
				sDur := clampSecondsToDuration(startSec)
				eDur := clampSecondsToDuration(endSec)
				runTransport(func() { _ = tc.SetLoop(sDur, eDur, enabled) })
			}
		}
	}

	// 3. Instrument endpoints: /inst/<id>/{note,noteoff,cc,program,bend,allnotesoff}
	r.routeInstrumentsLocked(pat, msg.Args, frame, post)

	// 4. Node parameters: /node/<id>/<param> <value>
	for addr, desc := range r.nodeParams {
		if MatchPattern(pat, addr) && len(msg.Args) >= 1 {
			if v, ok := msg.Args[0].NumericFloat64(); ok {
				fv := float32(v)
				if desc.Max > desc.Min {
					if fv < desc.Min {
						fv = desc.Min
					} else if fv > desc.Max {
						fv = desc.Max
					}
				}
				r.events.TryPush(ntaudio.ParamEvent(frame, desc.Target, desc.ParamID, fv))
			}
		}
	}

	// 5. Emitter endpoints: /emitter/<id>/pos <x> <y> <z> and /emitter/<id>/gain <f>
	r.routeEmittersLocked(pat, msg.Args, frame, post)

	// 6. Custom application handlers:
	for _, ch := range r.custom {
		if MatchPattern(ch.pattern, pat) || MatchPattern(pat, ch.pattern) {
			fn := ch.fn
			msgCopy := msg
			*post = append(*post, func() {
				fn(msgCopy, frame, reply)
			})
		}
	}
	return nil
}

func hasOSCPatternMeta(s string) bool {
	return strings.ContainsAny(s, "*?[{}#") || strings.Contains(s, "//")
}

func (r *Router) routeInstrumentsLocked(pat string, args []Arg, frame uint64, post *[]func()) {
	sr := ntaudio.SampleRate
	if r.clk != nil && r.clk.SampleRate() > 0 {
		sr = r.clk.SampleRate()
	}
	var evTapsCopy []func(ntaudio.Event)
	if len(r.eventTaps) > 0 {
		evTapsCopy = make([]func(ntaudio.Event), len(r.eventTaps))
		copy(evTapsCopy, r.eventTaps)
	}
	pushInstEv := func(ev ntaudio.Event) {
		r.events.TryPush(ev)
		if len(evTapsCopy) > 0 {
			*post = append(*post, func() {
				for _, tap := range evTapsCopy {
					tap(ev)
				}
			})
		}
	}

	isWild := hasOSCPatternMeta(pat)
	matchedTargets := make(map[ntaudio.TargetID]string)
	for id, target := range r.instruments {
		// Avoid double-triggering via pre-seeded GlobalTarget aliases ("0"/"default")
		// on wildcard patterns when explicit non-zero targets are registered:
		if isWild && r.hasExplicitIn && target == ntaudio.GlobalTarget && (id == "0" || id == "default") {
			continue
		}
		for _, suffix := range []string{"note", "noteoff", "cc", "program", "bend", "allnotesoff"} {
			if MatchPattern(pat, "/inst/"+id+"/"+suffix) {
				matchedTargets[target] = id
			}
		}
	}
	// Direct numeric fallback e.g. /inst/2/note ONLY when "2" was NOT registered in r.instruments:
	if parts := strings.Split(strings.TrimPrefix(pat, "/"), "/"); len(parts) == 3 && parts[0] == "inst" {
		if _, registered := r.instruments[parts[1]]; !registered {
			if n, err := strconv.ParseUint(parts[1], 10, 32); err == nil {
				t := ntaudio.TargetID(n)
				if _, exists := matchedTargets[t]; !exists {
					matchedTargets[t] = parts[1]
				}
			}
		}
	}

	for target, matchedID := range matchedTargets {
		matchAction := func(action string) bool {
			if matchedID != "" && MatchPattern(pat, "/inst/"+matchedID+"/"+action) {
				return true
			}
			for id, t := range r.instruments {
				if t == target && MatchPattern(pat, "/inst/"+id+"/"+action) {
					return true
				}
			}
			return false
		}

		if matchAction("note") && len(args) >= 2 {
			key, ok1 := args[0].NumericInt64()
			vel, ok2 := args[1].NumericInt64()
			if ok1 && ok2 {
				k := clampMIDI7(key)
				v := clampMIDI7(vel)
				pushInstEv(ntaudio.NoteOnEvent(frame, target, 0, k, v))
				if v > 0 && len(args) >= 3 {
					if durSec, ok := args[2].NumericFloat64(); ok && durSec > 0 {
						if durSec > r.lim.MaxFutureSchedule.Seconds() {
							durSec = r.lim.MaxFutureSchedule.Seconds()
						}
						offFrames := ntaudio.SecondsToFrames(durSec, sr)
						if offFrames == 0 {
							offFrames = 1
						}
						pushInstEv(ntaudio.NoteOffEvent(frame+offFrames, target, 0, k, 0))
					}
				}
			}
		}
		if matchAction("noteoff") && len(args) >= 1 {
			if key, ok := args[0].NumericInt64(); ok {
				relVel := uint8(0)
				if len(args) >= 2 {
					if rv, ok := args[1].NumericInt64(); ok {
						relVel = clampMIDI7(rv)
					}
				}
				pushInstEv(ntaudio.NoteOffEvent(frame, target, 0, clampMIDI7(key), relVel))
			}
		}
		if matchAction("cc") && len(args) >= 2 {
			ccNum, ok1 := args[0].NumericInt64()
			ccVal, ok2 := args[1].NumericInt64()
			if ok1 && ok2 {
				ch := uint8(0)
				if len(args) >= 3 {
					if c, ok := args[2].NumericInt64(); ok && c >= 0 && c < 16 {
						ch = uint8(c)
					}
				}
				pushInstEv(ntaudio.CCEvent(frame, target, ch, clampMIDI7(ccNum), clampMIDI7(ccVal)))
			}
		}
		if matchAction("program") && len(args) >= 1 {
			if prog, ok := args[0].NumericInt64(); ok {
				if len(args) >= 3 {
					msb, ok1 := args[1].NumericInt64()
					lsb, ok2 := args[2].NumericInt64()
					if ok1 && ok2 {
						pushInstEv(ntaudio.ProgramBankEvent(frame, target, 0, clampMIDI7(msb), clampMIDI7(lsb), clampMIDI7(prog)))
						continue
					}
				}
				pushInstEv(ntaudio.ProgramEvent(frame, target, 0, clampMIDI7(prog)))
			}
		}
		if matchAction("bend") && len(args) >= 1 {
			if v, ok := args[0].NumericFloat64(); ok {
				var raw14 uint16
				if v >= -1.0 && v <= 1.0 && (args[0].Tag == TagFloat32 || args[0].Tag == TagFloat64) {
					raw := int(math.Round(v*float64(ntaudio.PitchBendCentre))) + int(ntaudio.PitchBendCentre)
					raw14 = uint16(clampInt(raw, 0, 16383))
				} else {
					raw14 = uint16(clampInt(int(math.Round(v)), 0, 16383))
				}
				pushInstEv(ntaudio.PitchBendEvent(frame, target, 0, raw14))
			}
		}
		if matchAction("allnotesoff") {
			pushInstEv(ntaudio.AllNotesOffEvent(frame, target, 0, true))
		}
	}
}

func (r *Router) routeEmittersLocked(pat string, args []Arg, frame uint64, post *[]func()) {
	matched := make([]emitterBinding, 0, len(r.emitters)+1)
	seen := make(map[ntaudio.TargetID]bool)
	for _, eb := range r.emitters {
		if MatchPattern(pat, "/emitter/"+eb.id+"/pos") || MatchPattern(pat, "/emitter/"+eb.id+"/gain") {
			matched = append(matched, eb)
			seen[eb.target] = true
		}
	}
	if parts := strings.Split(strings.TrimPrefix(pat, "/"), "/"); len(parts) == 3 && parts[0] == "emitter" {
		if _, registered := r.emitters[parts[1]]; !registered {
			if n, err := strconv.ParseUint(parts[1], 10, 32); err == nil {
				t := ntaudio.TargetID(n)
				if !seen[t] {
					matched = append(matched, emitterBinding{id: parts[1], target: t})
				}
			}
		}
	}

	for _, eb := range matched {
		if MatchPattern(pat, "/emitter/"+eb.id+"/pos") && len(args) >= 3 {
			x, ok1 := args[0].NumericFloat64()
			y, ok2 := args[1].NumericFloat64()
			z, ok3 := args[2].NumericFloat64()
			if ok1 && ok2 && ok3 {
				fx, fy, fz := float32(x), float32(y), float32(z)
				r.events.TryPush(ntaudio.ParamEvent(frame, eb.target, ntaudio.ParamPosX, fx))
				r.events.TryPush(ntaudio.ParamEvent(frame, eb.target, ntaudio.ParamPosY, fy))
				r.events.TryPush(ntaudio.ParamEvent(frame, eb.target, ntaudio.ParamPosZ, fz))
				if eb.onPos != nil {
					cb := eb.onPos
					*post = append(*post, func() { cb(fx, fy, fz) })
				}
			}
		}
		if MatchPattern(pat, "/emitter/"+eb.id+"/gain") && len(args) >= 1 {
			if g, ok := args[0].NumericFloat64(); ok {
				fg := float32(max(0, g))
				r.events.TryPush(ntaudio.ParamEvent(frame, eb.target, ntaudio.ParamGain, fg))
				if eb.onGain != nil {
					cb := eb.onGain
					*post = append(*post, func() { cb(fg) })
				}
			}
		}
	}
}

// DescribeDocs returns the sorted list of OSC endpoints currently exposed by r.
func (r *Router) DescribeDocs() []AddressDoc {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.describeDocsLocked()
}

func (r *Router) describeDocsLocked() []AddressDoc {
	var docs []AddressDoc
	docs = append(docs, AddressDoc{
		Address:     DescribeRequestAddress,
		TypeTags:    "",
		Description: "Reply with /ntaudio/address entries and /ntaudio/describe/end",
	})
	if r.transport != nil {
		docs = append(docs,
			AddressDoc{Address: "/transport/play", TypeTags: "", Description: "Start or resume playback"},
			AddressDoc{Address: "/transport/stop", TypeTags: "", Description: "Stop playback and silence sounding notes"},
			AddressDoc{Address: "/transport/seek", TypeTags: "f", Min: 0, Max: 86400, Description: "Seek to position in seconds"},
			AddressDoc{Address: "/transport/rate", TypeTags: "f", Min: float32(ntaudio.MinTransportRate), Max: float32(ntaudio.MaxTransportRate), Description: "Set playback rate multiplier"},
			AddressDoc{Address: "/transport/loop", TypeTags: "ffi", Min: 0, Max: 86400, Description: "Set loop startSec, endSec, enabled"},
		)
	}

	instIDs := make([]string, 0, len(r.instruments))
	for id := range r.instruments {
		if id != "default" {
			instIDs = append(instIDs, id)
		}
	}
	sort.Strings(instIDs)
	for _, id := range instIDs {
		docs = append(docs,
			AddressDoc{Address: "/inst/" + id + "/note", TypeTags: "iif", Min: 0, Max: 127, Description: "Trigger note: key [0..127], vel [0..127], optional durSec"},
			AddressDoc{Address: "/inst/" + id + "/noteoff", TypeTags: "ii", Min: 0, Max: 127, Description: "Release note: key [0..127], optional relVel"},
			AddressDoc{Address: "/inst/" + id + "/cc", TypeTags: "iii", Min: 0, Max: 127, Description: "Continuous controller: cc [0..127], value [0..127], optional chan"},
			AddressDoc{Address: "/inst/" + id + "/program", TypeTags: "iii", Min: 0, Max: 127, Description: "Program change: program [0..127], optional bankMSB bankLSB"},
			AddressDoc{Address: "/inst/" + id + "/bend", TypeTags: "f", Min: -1, Max: 1, Description: "Pitch bend [-1..1] float or [0..16383] int"},
			AddressDoc{Address: "/inst/" + id + "/allnotesoff", TypeTags: "", Description: "Release all sounding notes on instrument"},
		)
	}

	nodeAddrs := make([]string, 0, len(r.nodeParams))
	for addr := range r.nodeParams {
		nodeAddrs = append(nodeAddrs, addr)
	}
	sort.Strings(nodeAddrs)
	for _, addr := range nodeAddrs {
		d := r.nodeParams[addr]
		docs = append(docs, AddressDoc{
			Address:     addr,
			TypeTags:    "f",
			Min:         d.Min,
			Max:         d.Max,
			Description: d.Description,
		})
	}

	emitIDs := make([]string, 0, len(r.emitters))
	for id := range r.emitters {
		emitIDs = append(emitIDs, id)
	}
	sort.Strings(emitIDs)
	for _, id := range emitIDs {
		docs = append(docs,
			AddressDoc{Address: "/emitter/" + id + "/pos", TypeTags: "fff", Min: -10000, Max: 10000, Description: "Emitter 3D position (x, y, z)"},
			AddressDoc{Address: "/emitter/" + id + "/gain", TypeTags: "f", Min: 0, Max: 4, Description: "Emitter linear gain"},
		)
	}

	for _, ch := range r.custom {
		docs = append(docs, ch.doc)
	}
	return docs
}

func (r *Router) buildDescribeBundleLocked() *Bundle {
	docs := r.describeDocsLocked()
	elems := make([]Packet, 0, len(docs)+1)
	for _, d := range docs {
		elems = append(elems, NewMessage(
			DescribeEntryAddress,
			String(d.Address),
			String(d.TypeTags),
			Float32(d.Min),
			Float32(d.Max),
			String(d.Description),
		))
	}
	elems = append(elems, NewMessage(DescribeEndAddress, Int32(int32(len(docs)))))
	return NewBundle(ImmediateTimetag, elems...)
}

// ParseDescribeReply decodes a /ntaudio/describe response Packet into AddressDocs.
func ParseDescribeReply(pkt Packet) ([]AddressDoc, error) {
	b, ok := pkt.(*Bundle)
	if !ok {
		return nil, fmt.Errorf("%w: expected describe reply bundle", ErrCorruptPacket)
	}
	var out []AddressDoc
	for _, el := range b.Elements {
		msg, ok := el.(*Message)
		if !ok {
			continue
		}
		if msg.Address == DescribeEntryAddress && len(msg.Args) >= 5 {
			minF, _ := msg.Args[2].NumericFloat64()
			maxF, _ := msg.Args[3].NumericFloat64()
			out = append(out, AddressDoc{
				Address:     msg.Args[0].str,
				TypeTags:    msg.Args[1].str,
				Min:         float32(minF),
				Max:         float32(maxF),
				Description: msg.Args[4].str,
			})
		}
	}
	return out, nil
}

// Mirror transmits outbound OSC messages mirroring transport state, note/CC
// events, and master audio meters to a configured Sender.
type Mirror struct {
	sender Sender
}

// NewMirror constructs an outbound OSC Mirror wrapping sender.
func NewMirror(sender Sender) *Mirror {
	return &Mirror{sender: sender}
}

// SendTransport emits /transport/state <playing:i> <posSec:f> <rate:f>.
func (m *Mirror) SendTransport(playing bool, pos time.Duration, rate float64) error {
	if m == nil || m.sender == nil {
		return nil
	}
	p := int32(0)
	if playing {
		p = 1
	}
	return m.sender.Send(NewMessage("/transport/state", Int32(p), Float32(float32(pos.Seconds())), Float32(float32(rate))))
}

// SendEvent mirrors NoteOn, NoteOff, and CC events to /inst/<target>/*.
func (m *Mirror) SendEvent(ev ntaudio.Event) error {
	if m == nil || m.sender == nil {
		return nil
	}
	prefix := fmt.Sprintf("/inst/%d", ev.Target)
	switch ev.Kind {
	case ntaudio.EventNoteOn:
		return m.sender.Send(NewMessage(prefix+"/note", Int32(int32(ev.A)), Int32(int32(ev.B))))
	case ntaudio.EventNoteOff:
		return m.sender.Send(NewMessage(prefix+"/noteoff", Int32(int32(ev.A)), Int32(int32(ev.B))))
	case ntaudio.EventCC:
		return m.sender.Send(NewMessage(prefix+"/cc", Int32(int32(ev.A)), Int32(int32(ev.B)), Int32(int32(ev.Chan))))
	default:
		return nil
	}
}

// SendMeters emits /master/meter <peakL:f> <peakR:f> <rmsL:f> <rmsR:f>.
func (m *Mirror) SendMeters(peakL, peakR, rmsL, rmsR float32) error {
	if m == nil || m.sender == nil {
		return nil
	}
	return m.sender.Send(NewMessage("/master/meter", Float32(peakL), Float32(peakR), Float32(rmsL), Float32(rmsR)))
}

func clampMIDI7(v int64) uint8 {
	if v < 0 {
		return 0
	}
	if v > 127 {
		return 127
	}
	return uint8(v)
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
