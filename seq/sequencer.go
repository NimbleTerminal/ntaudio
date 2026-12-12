// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

// Package seq implements a frame-driven, zero-allocation MIDI lookahead
// sequencer with controller chase on seek, O(1) cached loop-start chase,
// backpressure-safe pending event delivery, audible-safe segment retention,
// and stall recovery.
package seq

import (
	"math"
	"math/bits"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/internal/ring"
	"nimbleterminal.dev/ntaudio/midi"
)

const (
	// DefaultLookahead is the default scheduling horizon ahead of the current render block.
	DefaultLookahead = 100 * time.Millisecond
	// DefaultStallMargin is the additional jump past the scheduled horizon that triggers chase recovery.
	DefaultStallMargin = 250 * time.Millisecond
	// DefaultCommandCapacity is the SPSC queue depth for control-side TransportCmds.
	DefaultCommandCapacity = 64
	// maxLoopWrapsPerAdvance bounds rapid loops in a single Advance call (4096 covers
	// a 1 ms loop at MaxTransportRate 8x across >500 ms).
	maxLoopWrapsPerAdvance = 4096
	// pendingBufferCap exceeds the strict worst-case burst from silenceActive + Discontinuity + chaseAt
	// across all 16 channels (16*128 NoteOffs + 48 pedals + 16*132 CCs/RPNs/Prog/PB/CP < 4608).
	pendingBufferCap = 4608
	// minAudibleRetention is the minimum history window behind blockStart protected
	// from segment eviction during rapid rate/loop automation.
	minAudibleRetention = 2 * time.Second
)

// Config configures a Sequencer instance.
type Config struct {
	SampleRate        int
	Target            ntaudio.TargetID
	LookaheadFrames   uint64
	DisableLookahead  bool
	StallMarginFrames uint64
	CommandCapacity   int
	Transport         *ntaudio.Transport
}

func (c Config) withDefaults() Config {
	if c.SampleRate <= 0 {
		c.SampleRate = ntaudio.SampleRate
	}
	if c.DisableLookahead {
		c.LookaheadFrames = 0
	} else if c.LookaheadFrames == 0 {
		c.LookaheadFrames = ntaudio.DurationToFrames(DefaultLookahead, c.SampleRate)
	}
	if c.StallMarginFrames == 0 {
		c.StallMarginFrames = ntaudio.DurationToFrames(DefaultStallMargin, c.SampleRate)
	}
	if c.CommandCapacity <= 0 {
		c.CommandCapacity = DefaultCommandCapacity
	}
	if c.Transport == nil {
		c.Transport = ntaudio.NewTransport(c.SampleRate)
	}
	return c
}

type rpnChaseState struct {
	curMSB        uint8
	curLSB        uint8
	hasPBRange    bool
	pbCoarse      uint8
	pbFine        uint8
	hasFineTune   bool
	ftCoarse      uint8
	ftFine        uint8
	hasCoarseTune bool
	ctCoarse      uint8
}

// chaseSnapshot caches the resolved 16-channel controller/program/RPN/PB/CP
// state prior to a media timestamp (used to make repeated loop-start wraps O(1)).
type chaseSnapshot struct {
	nextIdx     int
	hasCC       [16][2]uint64
	ccVal       [16][120]uint8
	hasProg     [16]bool
	progVal     [16]uint8
	progBankMSB [16]uint8
	progBankLSB [16]uint8
	hasPB       [16]bool
	pbRaw       [16]uint16
	hasCP       [16]bool
	cpVal       [16]uint8
	rpn         [16]rpnChaseState
}

const (
	rpnMaskPBRange    uint8 = 1 << 0
	rpnMaskFineTune   uint8 = 1 << 1
	rpnMaskCoarseTune uint8 = 1 << 2
)

// Sequencer schedules MIDI events from an immutable *midi.File into a render-side
// SPSC Event ring or slice driven explicitly by the output frame horizon.
type Sequencer struct {
	cfg                 Config
	events              []midi.TimedEvent
	duration            time.Duration
	hasSong             bool
	retentionFrames     uint64
	target              ntaudio.TargetID
	transport           *ntaudio.Transport
	ctrlTransport       atomic.Pointer[ntaudio.Transport]
	ctrlSessionEpoch    atomic.Uint64
	latestCtrlCmdID     atomic.Uint64
	appliedCtrlCmdIDAtm atomic.Uint64
	sessionEpoch        atomic.Uint64
	syncSource          atomic.Pointer[ntaudio.Transport]
	renderedEnd         atomic.Uint64
	lastEmittedAtm      atomic.Uint64
	scheduledUntilAtm   atomic.Uint64
	cmdMu               sync.Mutex // serializes control-side TryPush, TryPublishControl, and session resets
	cmds                *ring.SPSC[ntaudio.TransportCmd]

	// Immutable masks of channels/controllers touched anywhere in events so
	// chase restores GM defaults for song-automated parameters on backward seek
	// without clobbering live-selected program/bank/volume/pan on untouched ones:
	songProgMask uint16
	songCCMask   [16][2]uint64
	songRPNMask  [16]uint8

	// Render-owner state (mutated exclusively inside Advance* methods):
	playing               bool
	finished              bool
	hasScheduled          bool
	hasCommittedInit      bool
	needsSessionChase     bool
	hasPausedIdx          bool
	pausedIdx             int
	pausedPosNs           int64
	pausedEpoch           uint64
	passMinMediaNs        int64
	passAtStartIdx        int
	passFloorIdx          int
	appliedCtrlCmdID      uint64
	curBlockStart         uint64
	curBlockEnd           uint64
	segStartFrame         uint64
	segStartPosNs         int64
	anchorPosNs           int64
	elapsedBeforeAnchorNs int64
	rate                  float64
	loopEnabled           bool
	loopStartNs           int64
	loopEndNs             int64
	nextIdx               int
	scheduledUntilFrame   uint64
	lastEmittedFrame      uint64

	// Cached chase state for loopStartNs so rapid loop wraps late in large files run in O(1):
	loopChase      chaseSnapshot
	loopChasePosNs int64
	loopChaseValid bool

	// Preallocated staging buffer guaranteeing Stop/Seek/Loop/Stall bursts never
	// drop NoteOff or chase events when the destination SPSC ring is temporarily full:
	pending     []ntaudio.Event
	pendingHead int

	// Multi-segment timeline history published to Transport:
	segments        [ntaudio.MaxTransportSegments]ntaudio.TransportSegment
	segCount        int
	seekEpoch       uint64
	epochStartPosNs int64
	epochProgressNs int64
	epochLoopPass   uint64

	// Sounding note and pedal trackers for clean stop/seek/loop release:
	activeNotes [16][2]uint64
	pedalCC64   [16]uint8
	pedalCC66   [16]uint8
	pedalCC67   [16]uint8
}

// New creates a Sequencer over song (may be nil for an empty timeline).
func New(song *midi.File, cfg Config) *Sequencer {
	cfg = cfg.withDefaults()
	var evs []midi.TimedEvent
	var dur time.Duration
	hasSong := false
	if song != nil {
		evs = song.Events()
		dur = song.Duration()
		hasSong = dur > 0 || len(evs) > 0
	}
	retFrames := ntaudio.DurationToFrames(minAudibleRetention, cfg.SampleRate)
	if minFromLookahead := cfg.LookaheadFrames * 4; minFromLookahead > retFrames {
		retFrames = minFromLookahead
	}
	s := &Sequencer{
		cfg:             cfg,
		events:          evs,
		duration:        dur,
		hasSong:         hasSong,
		retentionFrames: retFrames,
		target:          cfg.Target,
		transport:       cfg.Transport,
		cmds:            ring.New[ntaudio.TransportCmd](cfg.CommandCapacity),
		rate:            1.0,
		pending:         make([]ntaudio.Event, 0, pendingBufferCap),
		seekEpoch:       1,
	}
	s.indexSongControllers()
	s.recordSegment(0, false)
	s.publishTransport()
	return s
}

func (s *Sequencer) indexSongControllers() {
	var curMSB, curLSB [16]uint8
	for ch := 0; ch < 16; ch++ {
		curMSB[ch] = 127
		curLSB[ch] = 127
	}
	for i := range s.events {
		ev := s.events[i].Event
		ch := ev.Chan & 0x0F
		switch ev.Kind {
		case ntaudio.EventProgram:
			s.songProgMask |= uint16(1) << ch
			if (ev.Aux & ntaudio.EventProgramHasBankFlag) != 0 {
				s.songCCMask[ch][0] |= (uint64(1) << ntaudio.CCBankSelectMSB) | (uint64(1) << ntaudio.CCBankSelectLSB)
			}
		case ntaudio.EventCC:
			cc := ev.A & 0x7F
			val := ev.B & 0x7F
			switch {
			case cc == ntaudio.CCNRPNLSB || cc == ntaudio.CCNRPNMSB:
				curMSB[ch] = 127
				curLSB[ch] = 127
				s.songCCMask[ch][cc>>6] |= uint64(1) << (cc & 63)
			case cc == ntaudio.CCRPNMSB:
				curMSB[ch] = val
			case cc == ntaudio.CCRPNLSB:
				curLSB[ch] = val
			case cc == ntaudio.CCDataEntryMSB || cc == ntaudio.CCDataEntryLSB:
				if curMSB[ch] == 0 {
					switch curLSB[ch] {
					case 0:
						s.songRPNMask[ch] |= rpnMaskPBRange
					case 1:
						s.songRPNMask[ch] |= rpnMaskFineTune
					case 2:
						if cc == ntaudio.CCDataEntryMSB {
							s.songRPNMask[ch] |= rpnMaskCoarseTune
						}
					}
				}
			case cc < 120:
				s.songCCMask[ch][cc>>6] |= uint64(1) << (cc & 63)
			case cc == ntaudio.CCResetAllCtrl:
				curMSB[ch] = 127
				curLSB[ch] = 127
			}
		case ntaudio.EventResetControllers:
			if (ev.B & ntaudio.EventAllChannelsFlag) != 0 {
				for c := 0; c < 16; c++ {
					curMSB[c] = 127
					curLSB[c] = 127
				}
			} else {
				curMSB[ch] = 127
				curLSB[ch] = 127
			}
		case ntaudio.EventSystemReset:
			for c := 0; c < 16; c++ {
				curMSB[c] = 127
				curLSB[c] = 127
			}
		}
	}
}

// Transport returns the lock-free Transport state publisher associated with s.
func (s *Sequencer) Transport() *ntaudio.Transport {
	return s.transport
}

// SetControlTransport associates an optional control-plane Transport timeline
// publisher (used by Nebula's multi-segment transport coordinator) for sessionEpoch.
func (s *Sequencer) SetControlTransport(tr *ntaudio.Transport, sessionEpoch, latestCmdID uint64) {
	_ = s.TryPublishControl(tr, sessionEpoch, latestCmdID)
}

// TryPublishControl atomically publishes tr and latestCmdID if and only if s is
// still in expectedEpoch, coordinating under cmdMu with ResetSession and
// InitCommittedSnapshot so a control command racing an output restart is either
// drained before the rebase or rejected so the caller republishes in the new session.
func (s *Sequencer) TryPublishControl(tr *ntaudio.Transport, expectedEpoch, latestCmdID uint64) bool {
	s.cmdMu.Lock()
	defer s.cmdMu.Unlock()
	if s.sessionEpoch.Load() != expectedEpoch {
		return false
	}
	s.ctrlSessionEpoch.Store(expectedEpoch)
	s.ctrlTransport.Store(tr)
	s.latestCtrlCmdID.Store(latestCmdID)
	return true
}

// ClearControlTransport detaches any pending control-plane Transport timeline.
func (s *Sequencer) ClearControlTransport() {
	s.cmdMu.Lock()
	defer s.cmdMu.Unlock()
	s.latestCtrlCmdID.Store(0)
	s.ctrlTransport.Store(nil)
}

// SessionEpoch returns the monotonic session epoch incremented by ResetSession
// and InitCommittedSnapshot.
func (s *Sequencer) SessionEpoch() uint64 { return s.sessionEpoch.Load() }

// LookaheadFrames returns s's configured lookahead window in frames.
func (s *Sequencer) LookaheadFrames() uint64 { return s.cfg.LookaheadFrames }

// PausedCursor returns any exact event-index cursor recorded when s paused or
// rebased on an event boundary, read lock-free from the published Transport.
func (s *Sequencer) PausedCursor() (idx int, posNs int64, seekEpoch uint64, ok bool) {
	if len(s.events) == 0 {
		return 0, 0, 0, false
	}
	snap := s.Transport().Snapshot()
	st := snap.StateAtFrame(snap.AnchorFrame)
	if st.Segment.Playing || st.Segment.Finished || !st.Segment.HasBoundaryIdx {
		return 0, 0, 0, false
	}
	pos := max(int64(st.Segment.StartPos), 0)
	if st.Segment.BoundaryIdx < 0 || st.Segment.BoundaryIdx > len(s.events) {
		return 0, 0, 0, false
	}
	return st.Segment.BoundaryIdx, pos, max(st.Segment.SeekEpoch, 1), true
}

// BoundaryCursorAtFrame computes the exact event-index boundary at frame on s's
// current timeline (preserving both paused cursors and active-playback exact-frame
// boundaries across external snapshot re-anchoring). Safe to call concurrently
// with Advance* because it reads only immutable song events and lock-free snapshots.
func (s *Sequencer) BoundaryCursorAtFrame(frame uint64) (idx int, posNs int64, seekEpoch uint64, ok bool) {
	if len(s.events) == 0 {
		return 0, 0, 0, false
	}
	snap := s.EffectiveTransport().Snapshot()
	st := snap.StateAtFrame(frame)
	if st.Segment.Finished {
		return 0, 0, 0, false
	}
	ep := max(st.Segment.SeekEpoch, 1)
	pos := max(int64(st.Position), 0)
	if st.Segment.Playing {
		bIdx := s.segmentBoundaryIdxAt(st.Segment, st.LoopPass, frame, pos)
		if bIdx == s.indexForMediaNs(pos) {
			return 0, 0, 0, false
		}
		return bIdx, pos, ep, true
	}
	if st.Segment.HasBoundaryIdx && pos == max(int64(st.Segment.StartPos), 0) &&
		st.Segment.BoundaryIdx >= 0 && st.Segment.BoundaryIdx <= len(s.events) &&
		st.Segment.BoundaryIdx != s.indexForMediaNs(pos) {
		return st.Segment.BoundaryIdx, pos, ep, true
	}
	if frame == st.Segment.StartFrame && !st.Segment.ExplicitSeek {
		n := min(max(snap.SegmentCount, 0), ntaudio.MaxTransportSegments)
		for i := 1; i < n; i++ {
			if snap.Segments[i].StartFrame == frame && snap.Segments[i].CmdID == st.Segment.CmdID {
				prev := snap.Segments[i-1]
				if prev.Playing && !prev.Finished && max(prev.SeekEpoch, 1) == ep {
					prevSnap := snap
					prevSnap.SegmentCount = i
					prevSt := prevSnap.StateAtFrame(frame)
					bIdx := s.segmentBoundaryIdxAt(prevSt.Segment, prevSt.LoopPass, frame, pos)
					if bIdx != s.indexForMediaNs(pos) {
						return bIdx, pos, ep, true
					}
				}
				break
			}
		}
	}
	return 0, 0, 0, false
}

// RestorePausedCursor restores a paused event-index cursor across a mode-switching
// sequencer replacement when SeekEpoch and media position match. Must only be
// called when Advance* is not running.
func (s *Sequencer) RestorePausedCursor(idx int, posNs int64, seekEpoch uint64) {
	s.cmdMu.Lock()
	defer s.cmdMu.Unlock()
	if s.finished || s.seekEpoch != seekEpoch || s.anchorPosNs != posNs || idx < 0 || idx > len(s.events) {
		return
	}
	s.nextIdx = idx
	s.passAtStartIdx = idx
	s.passFloorIdx = idx
	if idx < len(s.events) {
		if evNs := int64(s.events[idx].Time); evNs < s.passMinMediaNs {
			s.passMinMediaNs = evNs
		}
	}
	if idx != s.indexForMediaNs(posNs) {
		s.hasPausedIdx = true
		s.pausedIdx = idx
		s.pausedPosNs = posNs
		s.pausedEpoch = seekEpoch
	} else {
		s.hasPausedIdx = false
	}
	if s.segCount > 0 {
		last := &s.segments[s.segCount-1]
		last.HasBoundaryIdx = s.hasPausedIdx
		if s.hasPausedIdx {
			last.BoundaryIdx = idx
		} else {
			last.BoundaryIdx = 0
		}
		s.publishTransport()
	}
}

// AppliedCtrlCmdID returns the most recent TransportSegment.CmdID committed to s.transport.
func (s *Sequencer) AppliedCtrlCmdID() uint64 { return s.appliedCtrlCmdIDAtm.Load() }

// RenderedEnd returns the end frame of the most recent Advance* call.
func (s *Sequencer) RenderedEnd() uint64 { return s.renderedEnd.Load() }

// LastEmittedFrame returns the frame of the most recent emitted MIDI event.
func (s *Sequencer) LastEmittedFrame() uint64 { return s.lastEmittedAtm.Load() }

// ScheduledUntilFrame returns the lookahead frame scheduled through the most recent Advance* call.
func (s *Sequencer) ScheduledUntilFrame() uint64 { return s.scheduledUntilAtm.Load() }

// EffectiveTransport returns the control-plane Transport while an unapplied
// control segment is pending in the current session, any pending SyncOnceFrom peer,
// or s.Transport().
func (s *Sequencer) EffectiveTransport() *ntaudio.Transport {
	latestID := s.latestCtrlCmdID.Load()
	if ct := s.ctrlTransport.Load(); ct != nil &&
		s.ctrlSessionEpoch.Load() == s.sessionEpoch.Load() &&
		s.appliedCtrlCmdIDAtm.Load() < latestID {
		return ct
	}
	if peer := s.syncSource.Load(); peer != nil {
		return peer
	}
	return s.transport
}

// CommandHorizonFrame returns the minimum future engine frame at which a shared
// transport state can be applied synchronously without falling behind events
// already emitted into lookahead by s.
func (s *Sequencer) CommandHorizonFrame(anchorFrame, engineRenderedFrames, concurrentSlackFrames uint64, playing bool) uint64 {
	re := max(engineRenderedFrames, s.renderedEnd.Load())
	su := s.scheduledUntilAtm.Load()
	le := s.lastEmittedAtm.Load()
	h := max(anchorFrame, max(re, max(su, le)))
	if playing {
		if look := re + concurrentSlackFrames + s.cfg.LookaheadFrames; look > h {
			h = look
		}
	} else {
		if base := re + concurrentSlackFrames; base > h {
			h = base
		}
	}
	return h
}

// SampleRate returns the Sequencer's configured sample rate in Hz.
func (s *Sequencer) SampleRate() int {
	return s.cfg.SampleRate
}

// Duration returns the underlying song duration.
func (s *Sequencer) Duration() time.Duration {
	return s.duration
}

// SyncOnceFrom configures s to adopt peer's exact frame-synchronized position,
// playback state, rate, and loop configuration (with full MIDI controller chase)
// at the start of s's next Advance* block. Safe for concurrent control-side callers.
func (s *Sequencer) SyncOnceFrom(peer *ntaudio.Transport) {
	s.syncSource.Store(peer)
}

func (s *Sequencer) setScheduledUntil(frame uint64) {
	s.scheduledUntilFrame = frame
	s.scheduledUntilAtm.Store(frame)
}

func (s *Sequencer) applyInitialSync(snap ntaudio.TransportSnapshot, blockStart uint64) {
	syncFrame := max(blockStart, snap.AnchorFrame)
	st := snap.StateAtFrame(syncFrame)
	posNs := int64(st.Position)
	if posNs < 0 {
		posNs = 0
	}
	s.seekEpoch = max(st.Segment.SeekEpoch, 1)
	s.epochStartPosNs = int64(st.Segment.EpochStartPos)
	s.epochProgressNs = int64(st.EpochProgress)
	s.epochLoopPass = st.LoopPass
	s.rate = ntaudio.StoredTransportRate(snap.Rate)
	s.loopStartNs = int64(snap.LoopStart)
	s.loopEndNs = int64(snap.LoopEnd)
	s.loopEnabled = snap.LoopEnabled && (s.loopEndNs-s.loopStartNs >= int64(ntaudio.MinLoopDuration))
	s.playing = snap.Playing
	s.finished = snap.Finished
	if s.playing && syncFrame > snap.AnchorFrame && s.hasSong && !s.loopActiveFrom(posNs) && posNs >= int64(s.duration) {
		posNs = int64(s.duration)
		s.playing = false
		s.finished = true
	}
	s.hasScheduled = false
	s.needsSessionChase = false
	s.hasPausedIdx = false
	s.setScheduledUntil(syncFrame)
	if syncFrame > s.lastEmittedFrame {
		s.lastEmittedFrame = syncFrame
		s.lastEmittedAtm.Store(syncFrame)
	}
	s.setSegmentBase(syncFrame, posNs)
	if s.playing {
		s.queueChaseAt(posNs, syncFrame)
	} else {
		s.nextIdx = s.indexForMediaNs(posNs)
	}
	s.segCount = 0
	nSegs := min(max(snap.SegmentCount, 0), ntaudio.MaxTransportSegments)
	for i := 0; i < nSegs; i++ {
		if snap.Segments[i].StartFrame < syncFrame {
			s.recordCustomSegment(snap.Segments[i], false)
		}
	}
	s.recordSegment(syncFrame, true)
	s.publishTransport()
}

// InitCommittedSnapshot initializes a Sequencer synchronously at anchorFrame
// from snap and discards any queued commands or pending control timeline. Must
// only be called when Advance* is not concurrently running.
func (s *Sequencer) InitCommittedSnapshot(snap ntaudio.TransportSnapshot, anchorFrame uint64) {
	s.cmdMu.Lock()
	defer s.cmdMu.Unlock()

	prevHasPaused := s.hasPausedIdx && !s.finished
	prevPausedIdx := s.pausedIdx
	prevPausedPos := s.pausedPosNs
	prevPausedEpoch := s.pausedEpoch

	s.cmds.Reset()
	s.latestCtrlCmdID.Store(0)
	s.ctrlTransport.Store(nil)
	s.syncSource.Store(nil)
	s.appliedCtrlCmdID = 0
	s.appliedCtrlCmdIDAtm.Store(0)
	s.hasPausedIdx = false
	s.hasCommittedInit = true
	s.sessionEpoch.Add(1)

	syncFrame := anchorFrame
	st := snap.StateAtFrame(syncFrame)
	posNs := int64(st.Position)
	if posNs < 0 {
		posNs = 0
	}
	s.seekEpoch = max(st.Segment.SeekEpoch, 1)
	s.epochStartPosNs = int64(st.Segment.EpochStartPos)
	s.epochProgressNs = int64(st.EpochProgress)
	s.epochLoopPass = st.LoopPass
	s.rate = ntaudio.StoredTransportRate(snap.Rate)
	s.loopStartNs = int64(snap.LoopStart)
	s.loopEndNs = int64(snap.LoopEnd)
	s.loopEnabled = snap.LoopEnabled && (s.loopEndNs-s.loopStartNs >= int64(ntaudio.MinLoopDuration))
	s.playing = snap.Playing
	s.finished = snap.Finished
	if s.playing && syncFrame > snap.AnchorFrame && s.hasSong && !s.loopActiveFrom(posNs) && posNs >= int64(s.duration) {
		posNs = int64(s.duration)
		s.playing = false
		s.finished = true
	}
	s.curBlockStart = syncFrame
	s.curBlockEnd = syncFrame
	s.renderedEnd.Store(syncFrame)
	s.lastEmittedFrame = syncFrame
	s.lastEmittedAtm.Store(syncFrame)
	s.setScheduledUntil(syncFrame)
	s.hasScheduled = false
	s.setSegmentBase(syncFrame, posNs)

	targetIdx := s.indexForMediaNs(posNs)
	if !s.finished {
		if st.Segment.Playing && syncFrame >= st.Segment.StartFrame {
			targetIdx = s.segmentBoundaryIdxAt(st.Segment, st.LoopPass, syncFrame, posNs)
		} else if !st.Segment.Playing && st.Segment.HasBoundaryIdx && posNs == max(int64(st.Segment.StartPos), 0) &&
			st.Segment.BoundaryIdx >= 0 && st.Segment.BoundaryIdx <= len(s.events) {
			targetIdx = st.Segment.BoundaryIdx
		} else if prevHasPaused && prevPausedEpoch == s.seekEpoch && prevPausedPos == posNs && prevPausedIdx >= 0 && prevPausedIdx <= len(s.events) {
			targetIdx = prevPausedIdx
		}
	}
	s.nextIdx = targetIdx
	s.passAtStartIdx = targetIdx
	s.passFloorIdx = targetIdx
	if targetIdx >= 0 && targetIdx < len(s.events) {
		if evNs := int64(s.events[targetIdx].Time); evNs < s.passMinMediaNs {
			s.passMinMediaNs = evNs
		}
	}
	if !s.finished && targetIdx != s.indexForMediaNs(posNs) {
		s.hasPausedIdx = true
		s.pausedIdx = targetIdx
		s.pausedPosNs = posNs
		s.pausedEpoch = s.seekEpoch
	}
	s.needsSessionChase = s.playing
	s.segCount = 0
	nSegs := min(max(snap.SegmentCount, 0), ntaudio.MaxTransportSegments)
	for i := 0; i < nSegs; i++ {
		if snap.Segments[i].StartFrame < syncFrame {
			s.recordCustomSegment(snap.Segments[i], false)
		}
	}
	s.recordSegment(syncFrame, true)
	s.publishTransport()
}

// EmitChaseAtFrame emits a stateless MIDI controller chase snapshot for the
// song's media position at atFrame directly into out (tagged with target)
// without mutating s's lookahead scheduling cursor. Used when a new synth
// attaches mid-playback to a shared SequencerDriver. Must only be called on
// the render thread.
func (s *Sequencer) EmitChaseAtFrame(atFrame uint64, target ntaudio.TargetID, out *ring.SPSC[ntaudio.Event]) {
	if out == nil || !s.playing {
		return
	}
	posNs := s.mediaNsAtFrame(atFrame)
	if posNs < 0 {
		posNs = 0
	}
	var cs chaseSnapshot
	s.buildChaseSnapshot(posNs, &cs)
	s.emitChaseSnapshotTo(&cs, atFrame, target, out)
}

type collapsedSegState struct {
	posNs           int64
	segOriginPosNs  int64
	playing         bool
	finished        bool
	autoHalted      bool
	rate            float64
	loopStartNs     int64
	loopEndNs       int64
	loopEnabled     bool
	seekEpoch       uint64
	epochStartPosNs int64
	epochProgressNs int64
	epochLoopPass   uint64
}

func (s *Sequencer) foldFutureSegmentOntoState(st *collapsedSegState, fseg ntaudio.TransportSegment) {
	prevEpoch := st.seekEpoch
	fEpoch := max(fseg.SeekEpoch, 1)
	fLoopStart := int64(fseg.LoopStart)
	fLoopEnd := int64(fseg.LoopEnd)
	fLoopValid := fseg.LoopEnabled && (fLoopEnd-fLoopStart >= int64(ntaudio.MinLoopDuration))
	fRate := ntaudio.StoredTransportRate(fseg.Rate)
	wantPlaying := fseg.Playing || fseg.AutoHalted

	rewoundOrSought := false
	if fseg.ExplicitSeek {
		st.posNs = max(int64(fseg.StartPos), 0)
		st.segOriginPosNs = st.posNs
		st.seekEpoch = max(fEpoch, prevEpoch+1)
		st.epochStartPosNs = int64(fseg.EpochStartPos)
		st.epochProgressNs = int64(fseg.EpochProgress)
		st.epochLoopPass = fseg.EpochLoopPass
		rewoundOrSought = true
	} else if fEpoch != prevEpoch {
		atEnd := st.finished || (s.hasSong && !(st.loopEnabled && st.posNs < st.loopEndNs) && st.posNs >= int64(s.duration))
		if atEnd {
			st.posNs = max(int64(fseg.StartPos), 0)
			st.segOriginPosNs = st.posNs
			st.seekEpoch = max(fEpoch, prevEpoch+1)
			st.epochStartPosNs = int64(fseg.EpochStartPos)
			st.epochProgressNs = int64(fseg.EpochProgress)
			st.epochLoopPass = fseg.EpochLoopPass
			rewoundOrSought = true
		}
	}
	if !rewoundOrSought && st.playing && wantPlaying && fLoopValid && st.posNs >= fLoopEnd && st.segOriginPosNs < fLoopEnd {
		span := fLoopEnd - fLoopStart
		st.epochLoopPass += max(uint64(1), uint64((st.posNs-fLoopStart)/span))
		st.posNs = fLoopStart + (st.posNs-fLoopStart)%span
		st.segOriginPosNs = st.posNs
	}

	st.playing = wantPlaying
	st.autoHalted = false
	st.rate = fRate
	st.loopStartNs = fLoopStart
	st.loopEndNs = fLoopEnd
	st.loopEnabled = fLoopValid
	if st.playing {
		if s.hasSong && !(fLoopValid && st.posNs < fLoopEnd) && st.posNs >= int64(s.duration) {
			st.posNs = int64(s.duration)
			st.playing = false
			st.finished = true
			st.autoHalted = true
		} else {
			st.finished = false
		}
	} else {
		st.finished = s.hasSong && !(fLoopValid && st.posNs < fLoopEnd) && st.posNs >= int64(s.duration)
	}
}

// collapseLookaheadToEndFrame folds any already-applied lookahead segments with
// StartFrame > endFrame back onto endFrame so a session restart preserves the
// rendered position at endFrame rather than skipping ahead to an unrendered
// lookahead segment start.
func (s *Sequencer) collapseLookaheadToEndFrame(endFrame uint64) {
	if s.segStartFrame <= endFrame {
		s.advanceEpochProgressTo(endFrame)
		return
	}
	snap := s.currentSnapshot()
	n := min(max(snap.SegmentCount, 0), ntaudio.MaxTransportSegments)
	firstFuture := -1
	for i := 0; i < n; i++ {
		if snap.Segments[i].StartFrame > endFrame {
			firstFuture = i
			break
		}
	}
	if firstFuture < 0 {
		s.advanceEpochProgressTo(endFrame)
		return
	}
	stEnd := snap.StateAtFrame(endFrame)
	cs := collapsedSegState{
		posNs:           max(int64(stEnd.Position), 0),
		segOriginPosNs:  int64(stEnd.Segment.StartPos),
		playing:         stEnd.Segment.Playing,
		finished:        stEnd.Segment.Finished,
		rate:            ntaudio.StoredTransportRate(stEnd.Segment.Rate),
		loopStartNs:     int64(stEnd.Segment.LoopStart),
		loopEndNs:       int64(stEnd.Segment.LoopEnd),
		loopEnabled:     stEnd.Segment.LoopEnabled && (int64(stEnd.Segment.LoopEnd)-int64(stEnd.Segment.LoopStart) >= int64(ntaudio.MinLoopDuration)),
		seekEpoch:       max(stEnd.Segment.SeekEpoch, 1),
		epochStartPosNs: int64(stEnd.Segment.EpochStartPos),
		epochProgressNs: int64(stEnd.EpochProgress),
		epochLoopPass:   stEnd.LoopPass,
	}
	if cs.playing && s.hasSong && !(cs.loopEnabled && cs.posNs < cs.loopEndNs) && cs.posNs >= int64(s.duration) {
		cs.posNs = int64(s.duration)
		cs.playing = false
		cs.finished = true
	}
	for i := firstFuture; i < n; i++ {
		s.foldFutureSegmentOntoState(&cs, snap.Segments[i])
	}

	s.playing = cs.playing
	s.finished = cs.finished
	s.rate = cs.rate
	s.loopStartNs = cs.loopStartNs
	s.loopEndNs = cs.loopEndNs
	s.loopEnabled = cs.loopEnabled
	s.seekEpoch = cs.seekEpoch
	s.epochStartPosNs = cs.epochStartPosNs
	s.epochProgressNs = cs.epochProgressNs
	s.epochLoopPass = cs.epochLoopPass
	s.setSegmentBase(endFrame, cs.posNs)
	s.segCount = firstFuture
	s.recordSegmentWithCmd(endFrame, true, 0, false, cs.autoHalted)
}

func (s *Sequencer) segEventFrame(seg ntaudio.TransportSegment, loopPass uint64, evNs int64) uint64 {
	wraps := uint64(0)
	if loopPass > seg.EpochLoopPass {
		wraps = loopPass - seg.EpochLoopPass
	}
	passOriginNs := int64(seg.StartPos)
	elapsedBeforeNs := int64(0)
	if wraps > 0 {
		passOriginNs = int64(seg.LoopStart)
		span := int64(seg.LoopEnd - seg.LoopStart)
		elapsedBeforeNs = (int64(seg.LoopEnd) - int64(seg.StartPos)) + int64(wraps-1)*span
	}
	deltaInPass := int64(0)
	if evNs > passOriginNs {
		deltaInPass = evNs - passOriginNs
	}
	totalElapsedNs := float64(elapsedBeforeNs + deltaInPass)
	rate := ntaudio.StoredTransportRate(seg.Rate)
	df := uint64(math.Round(totalElapsedNs * float64(s.cfg.SampleRate) / (1e9 * rate)))
	return seg.StartFrame + df
}

func (s *Sequencer) segmentBoundaryIdxAt(seg ntaudio.TransportSegment, loopPass uint64, frame uint64, posNs int64) int {
	if len(s.events) == 0 || !seg.Playing || frame < seg.StartFrame {
		return s.indexForMediaNs(posNs)
	}
	if frame == seg.StartFrame {
		if loopPass == seg.EpochLoopPass && seg.HasBoundaryIdx && seg.BoundaryIdx >= 0 && seg.BoundaryIdx <= len(s.events) {
			return seg.BoundaryIdx
		}
		return s.indexForMediaNs(posNs)
	}
	segLoopValid := seg.LoopEnabled && (seg.LoopEnd-seg.LoopStart >= ntaudio.MinLoopDuration)
	loopAct := segLoopValid && int64(seg.StartPos) < int64(seg.LoopEnd)
	passOriginNs := int64(seg.StartPos)
	if loopPass > seg.EpochLoopPass {
		passOriginNs = int64(seg.LoopStart)
	}
	floor := s.indexForMediaNs(passOriginNs)
	idx := max(s.indexForMediaNs(posNs), floor)
	for idx > floor {
		evNs := int64(s.events[idx-1].Time)
		if evNs < passOriginNs {
			break
		}
		if loopAct && evNs >= int64(seg.LoopEnd) {
			idx--
			continue
		}
		if s.segEventFrame(seg, loopPass, evNs) < frame {
			break
		}
		idx--
	}
	for idx < len(s.events) {
		evNs := int64(s.events[idx].Time)
		if loopAct && evNs >= int64(seg.LoopEnd) {
			break
		}
		if evNs < passOriginNs || s.segEventFrame(seg, loopPass, evNs) < frame {
			idx++
			continue
		}
		break
	}
	return idx
}

func (s *Sequencer) captureEndFrameBoundary(endFrame uint64) (ok bool, idx int, posNs int64, epoch uint64) {
	if len(s.events) == 0 {
		return false, 0, 0, 0
	}
	if s.segStartFrame <= endFrame {
		if !s.playing {
			if s.hasPausedIdx && !s.finished {
				return true, s.pausedIdx, s.pausedPosNs, s.pausedEpoch
			}
			return false, 0, 0, 0
		}
		if s.finished {
			return false, 0, 0, 0
		}
		posAtEnd, wrappedAtEnd := s.scheduledPassPosAt(endFrame)
		if !wrappedAtEnd && s.elapsedBeforeAnchorNs == 0 {
			bIdx := s.rewindIdxAt(endFrame, posAtEnd)
			loopAct := s.validLoop() && s.segStartPosNs < s.loopEndNs && s.anchorPosNs < s.loopEndNs
			for bIdx < len(s.events) {
				evNs := int64(s.events[bIdx].Time)
				if loopAct && evNs >= s.loopEndNs {
					break
				}
				if evNs >= s.passMinMediaNs && s.mediaNsToFrame(evNs) >= endFrame {
					break
				}
				bIdx++
			}
			return true, bIdx, posAtEnd, s.seekEpoch
		}
		stEnd := s.currentSnapshot().StateAtFrame(endFrame)
		posAtEnd = max(int64(stEnd.Position), 0)
		bIdx := s.segmentBoundaryIdxAt(stEnd.Segment, stEnd.LoopPass, endFrame, posAtEnd)
		return true, bIdx, posAtEnd, s.seekEpoch
	}
	stEnd := s.currentSnapshot().StateAtFrame(endFrame)
	ep := max(stEnd.Segment.SeekEpoch, 1)
	posAtEnd := max(int64(stEnd.Position), 0)
	if stEnd.Segment.Playing {
		if stEnd.Segment.Finished {
			return false, 0, 0, 0
		}
		bIdx := s.segmentBoundaryIdxAt(stEnd.Segment, stEnd.LoopPass, endFrame, posAtEnd)
		return true, bIdx, posAtEnd, ep
	}
	if stEnd.Segment.HasBoundaryIdx && posAtEnd == max(int64(stEnd.Segment.StartPos), 0) &&
		stEnd.Segment.BoundaryIdx >= 0 && stEnd.Segment.BoundaryIdx <= len(s.events) {
		return true, stEnd.Segment.BoundaryIdx, posAtEnd, ep
	}
	if s.hasPausedIdx && !s.finished && s.pausedEpoch == ep && s.pausedPosNs == posAtEnd {
		return true, s.pausedIdx, s.pausedPosNs, s.pausedEpoch
	}
	return false, 0, 0, 0
}

func (s *Sequencer) drainPendingCtrlBeforeRebase(endFrame uint64, expectedSessionEpoch uint64) uint64 {
	latestID := s.latestCtrlCmdID.Load()
	if latestID <= s.appliedCtrlCmdID {
		return endFrame
	}
	ct := s.ctrlTransport.Load()
	if ct == nil || s.ctrlSessionEpoch.Load() != expectedSessionEpoch {
		return endFrame
	}
	snap := ct.Snapshot()
	n := min(max(snap.SegmentCount, 0), ntaudio.MaxTransportSegments)
	for i := 0; i < n; i++ {
		seg := snap.Segments[i]
		if seg.CmdID <= s.appliedCtrlCmdID {
			continue
		}
		effAt := seg.StartFrame
		if effAt > endFrame {
			s.advanceEpochProgressTo(endFrame)
			preResetPosNs := s.anchorPosNs
			if s.playing {
				preResetPosNs = s.mediaNsAtFrame(endFrame)
			}
			cs := collapsedSegState{
				posNs:           preResetPosNs,
				segOriginPosNs:  s.segStartPosNs,
				playing:         s.playing,
				finished:        s.finished,
				rate:            s.rate,
				loopStartNs:     s.loopStartNs,
				loopEndNs:       s.loopEndNs,
				loopEnabled:     s.validLoop(),
				seekEpoch:       max(s.seekEpoch, 1),
				epochStartPosNs: s.epochStartPosNs,
				epochProgressNs: s.epochProgressNs,
				epochLoopPass:   s.epochLoopPass,
			}
			if cs.playing && s.hasSong && !(cs.loopEnabled && cs.posNs < cs.loopEndNs) && cs.posNs >= int64(s.duration) {
				cs.posNs = int64(s.duration)
				cs.playing = false
				cs.finished = true
				cs.autoHalted = true
			}
			s.foldFutureSegmentOntoState(&cs, seg)
			seg.Playing = cs.playing
			seg.Finished = cs.finished
			seg.AutoHalted = cs.autoHalted
			seg.StartPos = time.Duration(cs.posNs)
			seg.Rate = cs.rate
			seg.LoopStart = time.Duration(cs.loopStartNs)
			seg.LoopEnd = time.Duration(cs.loopEndNs)
			seg.LoopEnabled = cs.loopEnabled
			seg.SeekEpoch = cs.seekEpoch
			seg.EpochStartPos = time.Duration(cs.epochStartPosNs)
			seg.EpochProgress = time.Duration(cs.epochProgressNs)
			seg.EpochLoopPass = cs.epochLoopPass
			effAt = endFrame
		}
		if s.lastEmittedFrame > effAt {
			s.lastEmittedFrame = effAt
			s.lastEmittedAtm.Store(effAt)
		}
		s.applyControlSegment(seg, effAt, effAt)
		s.advanceEpochProgressTo(endFrame)
	}
	return endFrame
}

// ResetSession rebases all frame-domain state back to frame 0 when an Output
// restarts its sample clock for a new session, while preserving media position,
// rate, loop configuration, and any unread TransportCmds queued from the
// control side. Must only be called when Advance* is not concurrently running.
func (s *Sequencer) ResetSession() {
	s.ResetSessionAt(0)
}

// ResetSessionAt rebases all frame-domain state back to frame 0 like ResetSession,
// advancing any sequencer already initialized in the ending session to at least
// sessionEndFrame so newly reloaded synth sequencers stay aligned with peers even
// when a session restarts before their first rendered block.
func (s *Sequencer) ResetSessionAt(sessionEndFrame uint64) {
	s.cmdMu.Lock()
	defer s.cmdMu.Unlock()

	oldEpoch := s.sessionEpoch.Add(1) - 1
	if srcTr := s.syncSource.Swap(nil); srcTr != nil {
		s.applyInitialSync(srcTr.Snapshot(), 0)
	}
	endFrame := s.curBlockEnd
	advancedToSessionEnd := false
	if s.hasCommittedInit && sessionEndFrame > endFrame {
		endFrame = sessionEndFrame
		advancedToSessionEnd = true
	}
	s.hasCommittedInit = false

	hadBound, boundIdx, boundPos, boundEpoch := s.captureEndFrameBoundary(endFrame)
	wasCollapsed := s.segStartFrame > endFrame
	s.collapseLookaheadToEndFrame(endFrame)
	if hadBound && !s.finished && s.seekEpoch == boundEpoch && s.anchorPosNs == boundPos {
		if s.playing {
			s.nextIdx = boundIdx
			s.setSegmentBaseContinuous(endFrame, boundPos, boundIdx)
		} else {
			s.nextIdx = boundIdx
			if boundIdx != s.indexForMediaNs(boundPos) {
				s.hasPausedIdx = true
				s.pausedIdx = boundIdx
				s.pausedPosNs = boundPos
				s.pausedEpoch = boundEpoch
			}
		}
	}
	endFrame = s.drainPendingCtrlBeforeRebase(endFrame, oldEpoch)
	if s.hasPausedIdx && !s.finished {
		hadBound = true
		boundIdx = s.pausedIdx
		boundPos = s.pausedPosNs
		boundEpoch = s.pausedEpoch
	}
	posNs := s.anchorPosNs
	if s.playing {
		if advancedToSessionEnd || wasCollapsed || s.segStartFrame == endFrame || s.elapsedBeforeAnchorNs > 0 {
			posNs = s.mediaNsAtFrame(endFrame)
		} else {
			var wrappedEnd bool
			posNs, wrappedEnd = s.scheduledPassPosAt(endFrame)
			if wrappedEnd {
				posNs = s.mediaNsAtFrame(endFrame)
			}
		}
		if s.hasSong && !s.loopActiveFrom(posNs) && posNs >= int64(s.duration) {
			posNs = int64(s.duration)
			s.playing = false
			s.finished = true
			hadBound = false
		}
	}
	s.curBlockStart = 0
	s.curBlockEnd = 0
	s.renderedEnd.Store(0)
	s.lastEmittedFrame = 0
	s.lastEmittedAtm.Store(0)
	s.setScheduledUntil(0)
	s.hasScheduled = false
	s.setSegmentBase(0, posNs)
	targetIdx := s.indexForMediaNs(posNs)
	if !s.finished && hadBound && boundEpoch == s.seekEpoch && boundPos == posNs && boundIdx >= 0 && boundIdx <= len(s.events) {
		targetIdx = boundIdx
	}
	s.nextIdx = targetIdx
	s.passAtStartIdx = targetIdx
	s.passFloorIdx = targetIdx
	if targetIdx >= 0 && targetIdx < len(s.events) {
		if evNs := int64(s.events[targetIdx].Time); evNs < s.passMinMediaNs {
			s.passMinMediaNs = evNs
		}
	}
	if !s.finished && targetIdx != s.indexForMediaNs(posNs) {
		s.hasPausedIdx = true
		s.pausedIdx = targetIdx
		s.pausedPosNs = posNs
		s.pausedEpoch = s.seekEpoch
	} else {
		s.hasPausedIdx = false
	}
	s.needsSessionChase = s.playing
	s.pending = s.pending[:0]
	s.pendingHead = 0
	s.activeNotes = [16][2]uint64{}
	s.pedalCC64 = [16]uint8{}
	s.pedalCC66 = [16]uint8{}
	s.pedalCC67 = [16]uint8{}
	s.segCount = 0
	s.recordSegment(0, false)
	s.publishTransport()
}

func (s *Sequencer) pushCmd(cmd ntaudio.TransportCmd) bool {
	s.cmdMu.Lock()
	ok := s.cmds.TryPush(cmd)
	s.cmdMu.Unlock()
	return ok
}

// Play enqueues a non-blocking Play command from the control side.
// Safe for concurrent callers (e.g. OSC router, timetagged timers, TUI keys).
func (s *Sequencer) Play() bool {
	return s.pushCmd(ntaudio.TransportCmd{Action: ntaudio.TransportPlay})
}

// Stop enqueues a non-blocking Stop command from the control side.
// Safe for concurrent callers.
func (s *Sequencer) Stop() bool {
	return s.pushCmd(ntaudio.TransportCmd{Action: ntaudio.TransportStop})
}

// Seek enqueues a non-blocking Seek command (with controller chase) from the control side.
// Safe for concurrent callers.
func (s *Sequencer) Seek(pos time.Duration) bool {
	if pos < 0 {
		pos = 0
	}
	return s.pushCmd(ntaudio.TransportCmd{
		Action:     ntaudio.TransportSeek,
		PositionNs: int64(pos),
	})
}

// SetLoop configures loop points [start, end) from the control side.
// When enabled is true, end - start must be at least ntaudio.MinLoopDuration (1 ms).
// Safe for concurrent callers.
func (s *Sequencer) SetLoop(start, end time.Duration, enabled bool) bool {
	if start < 0 {
		start = 0
	}
	if end < start {
		end = start
	}
	if enabled && end-start < ntaudio.MinLoopDuration {
		return false
	}
	return s.pushCmd(ntaudio.TransportCmd{
		Action:      ntaudio.TransportLoop,
		LoopStartNs: int64(start),
		LoopEndNs:   int64(end),
		LoopEnabled: enabled,
	})
}

// SetRate enqueues a playback rate multiplier change from the control side.
// Safe for concurrent callers.
func (s *Sequencer) SetRate(rate float64) bool {
	return s.pushCmd(ntaudio.TransportCmd{
		Action: ntaudio.TransportRate,
		Rate:   ntaudio.ClampRate(rate),
	})
}

// IsFinished reports whether non-looping playback has reached the song's Duration.
// Must only be read by the Advance owner.
func (s *Sequencer) IsFinished() bool {
	return s.finished
}

// AdvanceToRing drains pending transport commands and schedules events through
// blockEnd + LookaheadFrames into out with zero heap allocations.
func (s *Sequencer) AdvanceToRing(blockStart, blockEnd uint64, out *ring.SPSC[ntaudio.Event]) {
	var sink ringSink
	sink.r = out
	s.advance(blockStart, blockEnd, &sink)
}

// AdvanceSlice drains pending transport commands and appends scheduled events
// through blockEnd + LookaheadFrames to dst (zero allocations when cap(dst) suffices).
func (s *Sequencer) AdvanceSlice(blockStart, blockEnd uint64, dst []ntaudio.Event) []ntaudio.Event {
	sink := sliceSink{buf: dst}
	s.advanceSlice(blockStart, blockEnd, &sink)
	return sink.buf
}

type ringSink struct {
	r *ring.SPSC[ntaudio.Event]
}

func (s *ringSink) emit(ev ntaudio.Event) bool {
	return s.r.TryPush(ev)
}

type sliceSink struct {
	buf []ntaudio.Event
}

func (s *sliceSink) emit(ev ntaudio.Event) bool {
	s.buf = append(s.buf, ev)
	return true
}

func (s *Sequencer) advance(blockStart, blockEnd uint64, sink *ringSink) {
	if blockStart < s.curBlockStart {
		blockStart = s.curBlockStart
	}
	if blockEnd < blockStart {
		blockEnd = blockStart
	}
	s.hasCommittedInit = true
	s.curBlockStart = blockStart
	s.curBlockEnd = blockEnd
	defer s.renderedEnd.Store(blockEnd)
	if srcTr := s.syncSource.Load(); srcTr != nil {
		if snap, ok := srcTr.TrySnapshot(); ok {
			s.applyInitialSync(snap, blockStart)
			s.syncSource.CompareAndSwap(srcTr, nil)
		}
	}
	if !s.flushPending(sink, nil) {
		return
	}
	if !s.processCommands(blockStart, blockEnd, sink, nil) {
		return
	}
	if s.needsSessionChase {
		s.needsSessionChase = false
		if s.playing {
			s.queueResumeChaseAt(s.anchorPosNs, max(blockStart, s.segStartFrame))
			if !s.flushPending(sink, nil) {
				return
			}
		}
	}
	if !s.playing {
		return
	}
	if !s.checkStall(blockStart, sink, nil) {
		return
	}
	horizon := blockEnd + s.cfg.LookaheadFrames
	_ = s.scheduleHorizon(blockStart, blockEnd, horizon, sink, nil)
}

func (s *Sequencer) advanceSlice(blockStart, blockEnd uint64, sink *sliceSink) {
	if blockStart < s.curBlockStart {
		blockStart = s.curBlockStart
	}
	if blockEnd < blockStart {
		blockEnd = blockStart
	}
	s.hasCommittedInit = true
	s.curBlockStart = blockStart
	s.curBlockEnd = blockEnd
	defer s.renderedEnd.Store(blockEnd)
	if srcTr := s.syncSource.Load(); srcTr != nil {
		if snap, ok := srcTr.TrySnapshot(); ok {
			s.applyInitialSync(snap, blockStart)
			s.syncSource.CompareAndSwap(srcTr, nil)
		}
	}
	if !s.flushPending(nil, sink) {
		return
	}
	if !s.processCommands(blockStart, blockEnd, nil, sink) {
		return
	}
	if s.needsSessionChase {
		s.needsSessionChase = false
		if s.playing {
			s.queueResumeChaseAt(s.anchorPosNs, max(blockStart, s.segStartFrame))
			if !s.flushPending(nil, sink) {
				return
			}
		}
	}
	if !s.playing {
		return
	}
	if !s.checkStall(blockStart, nil, sink) {
		return
	}
	horizon := blockEnd + s.cfg.LookaheadFrames
	_ = s.scheduleHorizon(blockStart, blockEnd, horizon, nil, sink)
}

func (s *Sequencer) enqueuePending(ev ntaudio.Event) {
	s.pending = append(s.pending, ev)
}

func (s *Sequencer) flushPending(rs *ringSink, ss *sliceSink) bool {
	for s.pendingHead < len(s.pending) {
		ev := s.pending[s.pendingHead]
		if !s.emitEither(ev, rs, ss) {
			return false
		}
		s.pendingHead++
	}
	if len(s.pending) > 0 {
		s.pending = s.pending[:0]
		s.pendingHead = 0
	}
	return true
}

func (s *Sequencer) emitTrackedRing(ev ntaudio.Event, sink *ringSink) bool {
	if ev.Frame < s.lastEmittedFrame {
		ev.Frame = s.lastEmittedFrame
	}
	if !sink.emit(ev) {
		return false
	}
	s.lastEmittedFrame = ev.Frame
	s.lastEmittedAtm.Store(ev.Frame)
	s.trackEvent(ev)
	return true
}

func (s *Sequencer) emitTrackedSlice(ev ntaudio.Event, sink *sliceSink) bool {
	if ev.Frame < s.lastEmittedFrame {
		ev.Frame = s.lastEmittedFrame
	}
	sink.emit(ev)
	s.lastEmittedFrame = ev.Frame
	s.lastEmittedAtm.Store(ev.Frame)
	s.trackEvent(ev)
	return true
}

func (s *Sequencer) emitEither(ev ntaudio.Event, rs *ringSink, ss *sliceSink) bool {
	if rs != nil {
		return s.emitTrackedRing(ev, rs)
	}
	return s.emitTrackedSlice(ev, ss)
}

func (s *Sequencer) trackEvent(ev ntaudio.Event) {
	ch := ev.Chan & 0x0F
	switch ev.Kind {
	case ntaudio.EventNoteOn:
		k := ev.A & 0x7F
		s.activeNotes[ch][k>>6] |= uint64(1) << (k & 63)
	case ntaudio.EventNoteOff:
		k := ev.A & 0x7F
		s.activeNotes[ch][k>>6] &^= uint64(1) << (k & 63)
	case ntaudio.EventCC:
		switch ev.A {
		case ntaudio.CCSustainPedal:
			s.pedalCC64[ch] = ev.B
		case ntaudio.CCSostenuto:
			s.pedalCC66[ch] = ev.B
		case ntaudio.CCSoftPedal:
			s.pedalCC67[ch] = ev.B
		case ntaudio.CCAllSoundOff, ntaudio.CCAllNotesOff:
			s.activeNotes[ch] = [2]uint64{}
		case ntaudio.CCResetAllCtrl:
			s.pedalCC64[ch] = 0
			s.pedalCC66[ch] = 0
			s.pedalCC67[ch] = 0
		}
	case ntaudio.EventAllNotesOff, ntaudio.EventAllSoundOff:
		if (ev.B & ntaudio.EventAllChannelsFlag) != 0 {
			s.activeNotes = [16][2]uint64{}
		} else {
			s.activeNotes[ch] = [2]uint64{}
		}
	case ntaudio.EventResetControllers:
		if (ev.B & ntaudio.EventAllChannelsFlag) != 0 {
			s.pedalCC64 = [16]uint8{}
			s.pedalCC66 = [16]uint8{}
			s.pedalCC67 = [16]uint8{}
		} else {
			s.pedalCC64[ch] = 0
			s.pedalCC66[ch] = 0
			s.pedalCC67[ch] = 0
		}
	case ntaudio.EventSystemReset:
		s.activeNotes = [16][2]uint64{}
		s.pedalCC64 = [16]uint8{}
		s.pedalCC66 = [16]uint8{}
		s.pedalCC67 = [16]uint8{}
	}
}

func (s *Sequencer) advancePreCommandTo(blockStart, blockEnd, applyAtFrame uint64, rs *ringSink, ss *sliceSink) bool {
	if applyAtFrame <= max(blockStart, s.lastEmittedFrame) {
		return true
	}
	if s.needsSessionChase {
		s.needsSessionChase = false
		if s.playing {
			s.queueResumeChaseAt(s.anchorPosNs, max(blockStart, s.segStartFrame))
			if !s.flushPending(rs, ss) {
				return false
			}
		}
	}
	if !s.playing {
		return true
	}
	if !s.checkStall(blockStart, rs, ss) {
		return false
	}
	preHorizon := applyAtFrame - 1
	preBlockEnd := max(blockEnd, preHorizon)
	if !s.hasScheduled || preHorizon > s.scheduledUntilFrame ||
		(!s.loopActiveFrom(s.anchorPosNs) && s.hasSong && s.nextIdx >= len(s.events)) {
		return s.scheduleHorizon(blockStart, preBlockEnd, preHorizon, rs, ss)
	}
	return true
}

func (s *Sequencer) rewindIdxAt(frame uint64, posNs int64) int {
	if len(s.events) == 0 {
		return 0
	}
	floor := s.passFloorIdx
	if frame <= s.segStartFrame {
		floor = s.passAtStartIdx
	}
	if floor < 0 {
		floor = 0
	} else if floor > len(s.events) {
		floor = len(s.events)
	}
	idx := s.nextIdx
	if !s.hasScheduled && idx == s.passFloorIdx && s.segStartFrame < frame {
		if posIdx := s.indexForMediaNs(posNs); posIdx > idx {
			idx = posIdx
		}
	}
	if idx > len(s.events) {
		idx = len(s.events)
	}
	if idx < floor {
		return floor
	}
	for idx > floor {
		evNs := int64(s.events[idx-1].Time)
		if evNs < s.passMinMediaNs || s.mediaNsToFrame(evNs) < frame {
			break
		}
		idx--
	}
	return idx
}

func (s *Sequencer) recordPausedBoundary(atFrame uint64, stopPos int64, wrapped bool) {
	if s.finished || len(s.events) == 0 {
		s.hasPausedIdx = false
		s.nextIdx = s.indexForMediaNs(stopPos)
		return
	}
	resumeIdx := s.indexForMediaNs(stopPos)
	if !wrapped {
		resumeIdx = s.rewindIdxAt(atFrame, stopPos)
	} else if s.validLoop() {
		lIdx := s.indexForMediaNs(s.loopStartNs)
		loopEndFrame := s.mediaNsToFrame(s.loopEndNs)
		for resumeIdx > lIdx {
			evNs := int64(s.events[resumeIdx-1].Time)
			df := uint64(math.Round(float64(evNs-s.loopStartNs) * float64(s.cfg.SampleRate) / (1e9 * s.rate)))
			if loopEndFrame+df < atFrame {
				break
			}
			resumeIdx--
		}
	}
	s.nextIdx = resumeIdx
	if resumeIdx != s.indexForMediaNs(stopPos) {
		s.hasPausedIdx = true
		s.pausedIdx = resumeIdx
		s.pausedPosNs = stopPos
		s.pausedEpoch = s.seekEpoch
	} else {
		s.hasPausedIdx = false
	}
}

func (s *Sequencer) queueResumeChaseAt(posNs int64, atFrame uint64) {
	if s.hasPausedIdx && s.seekEpoch == s.pausedEpoch && posNs == s.pausedPosNs && s.pausedIdx <= len(s.events) {
		pIdx := s.pausedIdx
		s.hasPausedIdx = false
		if pIdx < len(s.events) {
			evNs := int64(s.events[pIdx].Time)
			if evNs < s.passMinMediaNs {
				s.passMinMediaNs = evNs
			}
		}
		var cs chaseSnapshot
		s.buildChaseSnapshotUntilIdx(pIdx, &cs)
		s.nextIdx = pIdx
		s.passAtStartIdx = pIdx
		s.passFloorIdx = pIdx
		s.emitChaseSnapshot(&cs, atFrame)
		return
	}
	s.hasPausedIdx = false
	s.queueChaseAt(posNs, atFrame)
}

func (s *Sequencer) applyControlSegment(seg ntaudio.TransportSegment, blockStart, effAt uint64) {
	atFrame := max(effAt, max(blockStart, s.lastEmittedFrame))
	segEpoch := max(seg.SeekEpoch, 1)
	explicitSeek := seg.ExplicitSeek
	epochChanged := segEpoch != s.seekEpoch
	wasPlaying := s.playing
	prevPosAtEmit, wrappedOld := s.scheduledPassPosAt(atFrame)
	prevRewindIdx := s.rewindIdxAt(atFrame, prevPosAtEmit)
	hadGap := s.hasScheduled && blockStart > s.scheduledUntilFrame

	newLoopStartNs := int64(seg.LoopStart)
	newLoopEndNs := int64(seg.LoopEnd)
	newLoopValid := seg.LoopEnabled && (newLoopEndNs-newLoopStartNs >= int64(ntaudio.MinLoopDuration))
	newRate := ntaudio.StoredTransportRate(seg.Rate)
	newPlaying := seg.Playing
	newFinished := seg.Finished
	newAutoHalted := seg.AutoHalted && !newPlaying
	wrappedNewLoop := false

	posNs := max(int64(seg.StartPos), int64(0))
	if effAt < atFrame {
		evalSeg := seg
		evalSeg.StartFrame = effAt
		evalSeg.LoopEnabled = newLoopValid
		evalSeg.Rate = newRate
		if s.hasSong && evalSeg.EndPos <= 0 {
			evalSeg.EndPos = s.duration
		}
		evalSnap := ntaudio.TransportSnapshot{
			Playing:      seg.Playing,
			Finished:     seg.Finished,
			AnchorFrame:  effAt,
			AnchorPos:    seg.StartPos,
			LoopStart:    seg.LoopStart,
			LoopEnd:      seg.LoopEnd,
			LoopEnabled:  newLoopValid,
			Rate:         newRate,
			SampleRate:   s.cfg.SampleRate,
			SegmentCount: 1,
		}
		evalSnap.Segments[0] = evalSeg
		stLate := evalSnap.StateAtFrame(atFrame)
		posNs = max(int64(stLate.Position), int64(0))
		s.epochProgressNs = int64(stLate.EpochProgress)
		s.epochLoopPass = stLate.LoopPass
		wrappedNewLoop = stLate.LoopPass > seg.EpochLoopPass
		if seg.Playing {
			s.hasPausedIdx = false
			loopActFromStart := newLoopValid && int64(seg.StartPos) < newLoopEndNs
			if s.hasSong && !loopActFromStart && posNs >= int64(s.duration) {
				posNs = int64(s.duration)
				newPlaying = false
				newFinished = true
				newAutoHalted = true
			} else {
				newFinished = false
			}
		} else {
			loopActAtStop := newLoopValid && posNs < newLoopEndNs
			if s.hasSong && !loopActAtStop && posNs >= int64(s.duration) {
				posNs = int64(s.duration)
				newFinished = true
			} else {
				newFinished = false
			}
		}
	} else {
		s.epochProgressNs = int64(seg.EpochProgress)
		s.epochLoopPass = seg.EpochLoopPass
	}
	s.seekEpoch = segEpoch
	s.epochStartPosNs = int64(seg.EpochStartPos)

	if wasPlaying && !newPlaying && !explicitSeek && !epochChanged {
		s.finished = newFinished
		if effAt < atFrame || wrappedOld {
			if s.finished || len(s.events) == 0 {
				s.hasPausedIdx = false
				s.nextIdx = s.indexForMediaNs(posNs)
			} else {
				stEff := s.currentSnapshot().StateAtFrame(effAt)
				resumeIdx := s.segmentBoundaryIdxAt(stEff.Segment, stEff.LoopPass, effAt, posNs)
				s.nextIdx = resumeIdx
				if resumeIdx != s.indexForMediaNs(posNs) {
					s.hasPausedIdx = true
					s.pausedIdx = resumeIdx
					s.pausedPosNs = posNs
					s.pausedEpoch = segEpoch
				} else {
					s.hasPausedIdx = false
				}
			}
		} else {
			s.recordPausedBoundary(atFrame, posNs, false)
		}
	} else if explicitSeek || epochChanged {
		s.hasPausedIdx = false
	}

	if !s.loopChaseValid || s.loopChasePosNs != newLoopStartNs {
		s.loopChaseValid = false
	}
	s.loopStartNs = newLoopStartNs
	s.loopEndNs = newLoopEndNs
	s.loopEnabled = newLoopValid
	s.rate = newRate
	s.playing = newPlaying
	s.finished = newFinished
	s.hasScheduled = false
	hadSessionChase := s.needsSessionChase
	s.needsSessionChase = false

	switch {
	case explicitSeek:
		s.queueSilenceActive(atFrame)
		s.enqueuePending(ntaudio.Event{
			Frame:  atFrame,
			Target: s.target,
			Kind:   ntaudio.EventDiscontinuity,
		})
		s.setScheduledUntil(atFrame)
		s.setSegmentBase(atFrame, posNs)
		if s.playing {
			s.queueChaseAt(posNs, atFrame)
		} else {
			s.nextIdx = s.indexForMediaNs(posNs)
			s.passAtStartIdx = s.nextIdx
			s.passFloorIdx = s.nextIdx
		}
	case !wasPlaying && s.playing:
		s.setScheduledUntil(atFrame)
		s.setSegmentBase(atFrame, posNs)
		s.queueResumeChaseAt(posNs, atFrame)
	case wasPlaying && !s.playing:
		if explicitSeek || epochChanged {
			s.nextIdx = s.indexForMediaNs(posNs)
		}
		s.setSegmentBase(atFrame, posNs)
		s.passAtStartIdx = s.nextIdx
		s.passFloorIdx = s.nextIdx
		s.queueSilenceActive(atFrame)
	case wasPlaying && s.playing:
		posJumped := posNs > prevPosAtEmit+int64(time.Millisecond) || prevPosAtEmit > posNs+int64(time.Millisecond)
		if epochChanged || wrappedOld || wrappedNewLoop || hadGap || posJumped {
			s.hasPausedIdx = false
			s.queueSilenceActive(atFrame)
			s.setSegmentBase(atFrame, posNs)
			s.setScheduledUntil(atFrame)
			s.queueChaseAt(posNs, atFrame)
		} else {
			s.needsSessionChase = hadSessionChase
			s.setSegmentBaseContinuous(atFrame, posNs, prevRewindIdx)
			s.setScheduledUntil(atFrame)
		}
	default:
		if epochChanged {
			s.queueSilenceActive(atFrame)
			s.nextIdx = s.indexForMediaNs(posNs)
		} else if !s.hasPausedIdx {
			s.nextIdx = s.indexForMediaNs(posNs)
		}
		s.setSegmentBase(atFrame, posNs)
		s.passAtStartIdx = s.nextIdx
		s.passFloorIdx = s.nextIdx
	}

	s.recordSegmentWithCmd(atFrame, true, seg.CmdID, explicitSeek, newAutoHalted)
	s.publishTransport()
	if seg.CmdID > s.appliedCtrlCmdID {
		s.appliedCtrlCmdID = seg.CmdID
		s.appliedCtrlCmdIDAtm.Store(seg.CmdID)
	}
}

func (s *Sequencer) processCommands(blockStart, blockEnd uint64, rs *ringSink, ss *sliceSink) bool {
	for {
		cmd, ok := s.cmds.TryPop()
		if !ok {
			break
		}
		s.applyCmd(cmd, blockStart)
		if !s.flushPending(rs, ss) {
			return false
		}
	}

	horizon := blockEnd + s.cfg.LookaheadFrames
	for {
		latestID := s.latestCtrlCmdID.Load()
		if latestID <= s.appliedCtrlCmdID {
			return true
		}
		ct := s.ctrlTransport.Load()
		curSess := s.sessionEpoch.Load()
		if ct == nil || s.ctrlSessionEpoch.Load() != curSess {
			return true
		}
		snap, ok := ct.TrySnapshot()
		if !ok {
			return true
		}
		n := min(max(snap.SegmentCount, 0), ntaudio.MaxTransportSegments)
		foundIdx := -1
		for i := 0; i < n; i++ {
			if snap.Segments[i].CmdID > s.appliedCtrlCmdID {
				foundIdx = i
				break
			}
		}
		if foundIdx < 0 {
			return true
		}
		seg := snap.Segments[foundIdx]
		effAt := seg.StartFrame
		if effAt > horizon {
			return true
		}
		if !s.advancePreCommandTo(blockStart, blockEnd, effAt, rs, ss) {
			return false
		}
		if snap2, ok2 := ct.TrySnapshot(); ok2 && s.ctrlSessionEpoch.Load() == curSess {
			n2 := min(max(snap2.SegmentCount, 0), ntaudio.MaxTransportSegments)
			for i := 0; i < n2; i++ {
				if snap2.Segments[i].CmdID > s.appliedCtrlCmdID {
					cand := snap2.Segments[i]
					candEff := cand.StartFrame
					if candEff > horizon {
						return true
					}
					if candEff > effAt {
						if !s.advancePreCommandTo(blockStart, blockEnd, candEff, rs, ss) {
							return false
						}
					}
					seg = cand
					effAt = candEff
					break
				}
			}
		}
		s.applyControlSegment(seg, blockStart, effAt)
		if !s.flushPending(rs, ss) {
			return false
		}
	}
}

func (s *Sequencer) validLoop() bool {
	return s.loopEnabled && (s.loopEndNs-s.loopStartNs >= int64(ntaudio.MinLoopDuration))
}

func (s *Sequencer) loopActiveFrom(posNs int64) bool {
	return s.validLoop() && posNs < s.loopEndNs
}

func (s *Sequencer) setSegmentBase(startFrame uint64, startPosNs int64) {
	s.segStartFrame = startFrame
	s.segStartPosNs = startPosNs
	s.anchorPosNs = startPosNs
	s.passMinMediaNs = startPosNs
	s.passAtStartIdx = 0
	s.passFloorIdx = 0
	s.elapsedBeforeAnchorNs = 0
}

func (s *Sequencer) setSegmentBaseContinuous(startFrame uint64, startPosNs int64, prevRewindIdx int) {
	floorAfterAt := max(s.nextIdx, prevRewindIdx)
	s.setSegmentBase(startFrame, startPosNs)
	s.passAtStartIdx = prevRewindIdx
	s.passFloorIdx = floorAfterAt
	if prevRewindIdx >= 0 && prevRewindIdx < len(s.events) {
		if evNs := int64(s.events[prevRewindIdx].Time); evNs < s.passMinMediaNs {
			s.passMinMediaNs = evNs
		}
	}
}

// applyCmd applies every transport command at a single unified effective frame:
// atFrame = max(blockStart, s.lastEmittedFrame).
func (s *Sequencer) applyCmd(cmd ntaudio.TransportCmd, blockStart uint64) {
	atFrame := max(blockStart, s.lastEmittedFrame)

	switch cmd.Action {
	case ntaudio.TransportPlay:
		if s.playing {
			return
		}
		startPos := s.anchorPosNs
		rewound := false
		// Replaying when finished or parked at/past song Duration starts back at 0.
		if s.finished || (s.hasSong && !s.loopActiveFrom(startPos) && startPos >= int64(s.duration)) {
			startPos = 0
			s.seekEpoch++
			s.epochStartPosNs = 0
			s.epochProgressNs = 0
			s.epochLoopPass = 0
			s.hasPausedIdx = false
			rewound = true
		} else {
			s.advanceEpochProgressTo(atFrame)
		}
		s.playing = true
		s.finished = false
		s.hasScheduled = false
		s.needsSessionChase = false
		s.setScheduledUntil(atFrame)
		s.setSegmentBase(atFrame, startPos)
		if rewound {
			s.queueChaseAt(startPos, atFrame)
		} else {
			s.queueResumeChaseAt(startPos, atFrame)
		}
		s.recordSegmentWithCmd(atFrame, true, 0, false, false)
		s.publishTransport()

	case ntaudio.TransportStop:
		s.advanceEpochProgressTo(atFrame)
		stopPos := s.anchorPosNs
		wrappedStop := false
		wasPlaying := s.playing
		if s.playing {
			stopPos, wrappedStop = s.scheduledPassPosAt(atFrame)
		}
		if s.hasSong && !s.loopActiveFrom(stopPos) && stopPos >= int64(s.duration) {
			s.finished = true
		}
		if wasPlaying {
			s.recordPausedBoundary(atFrame, stopPos, wrappedStop)
		}
		s.playing = false
		s.hasScheduled = false
		s.needsSessionChase = false
		s.setSegmentBase(atFrame, stopPos)
		s.passAtStartIdx = s.nextIdx
		s.passFloorIdx = s.nextIdx
		s.queueSilenceActive(atFrame)
		s.recordSegmentWithCmd(atFrame, true, 0, false, false)
		s.publishTransport()

	case ntaudio.TransportSeek:
		posNs := cmd.PositionNs
		if posNs < 0 {
			posNs = 0
		}
		s.seekEpoch++
		s.epochStartPosNs = posNs
		s.epochProgressNs = 0
		s.epochLoopPass = 0
		s.hasPausedIdx = false
		wasPlaying := s.playing
		s.finished = false
		s.needsSessionChase = false
		s.queueSilenceActive(atFrame)
		s.enqueuePending(ntaudio.Event{
			Frame:  atFrame,
			Target: s.target,
			Kind:   ntaudio.EventDiscontinuity,
		})
		s.setScheduledUntil(atFrame)
		s.setSegmentBase(atFrame, posNs)
		if wasPlaying {
			s.queueChaseAt(posNs, atFrame)
		} else {
			s.nextIdx = s.indexForMediaNs(posNs)
			s.passAtStartIdx = s.nextIdx
			s.passFloorIdx = s.nextIdx
		}
		// Preserve segments strictly before atFrame even when stopped so audio
		// still draining through output render-ahead buffers reports true audible time.
		s.recordSegmentWithCmd(atFrame, true, 0, true, false)
		s.publishTransport()

	case ntaudio.TransportLoop:
		s.advanceEpochProgressTo(atFrame)
		posAtEmit, wrappedOld := s.scheduledPassPosAt(atFrame)
		prevRewindIdx := s.rewindIdxAt(atFrame, posAtEmit)
		passStartFrame := s.mediaNsToFrame(s.anchorPosNs)
		var posAtBlockStart int64
		if s.segStartFrame >= atFrame {
			posAtBlockStart = posAtEmit
		} else if s.playing && blockStart >= passStartFrame {
			posAtBlockStart, _ = s.scheduledPassPosAt(blockStart)
		} else {
			posAtBlockStart = s.mediaNsAtFrame(blockStart)
		}
		hadGap := s.hasScheduled && blockStart > s.scheduledUntilFrame

		if !s.loopChaseValid || s.loopChasePosNs != cmd.LoopStartNs {
			s.loopChaseValid = false
		}
		s.loopStartNs = cmd.LoopStartNs
		s.loopEndNs = cmd.LoopEndNs
		s.loopEnabled = cmd.LoopEnabled && (cmd.LoopEndNs-cmd.LoopStartNs >= int64(ntaudio.MinLoopDuration))

		if s.playing {
			s.finished = false
			if s.validLoop() && (posAtBlockStart < s.loopEndNs || wrappedOld) && posAtEmit >= s.loopEndNs {
				// Lookahead already emitted an event >= loopEnd before SetLoop arrived:
				// wrap cleanly at atFrame so the loop takes effect instead of missing loopEnd.
				span := s.loopEndNs - s.loopStartNs
				if !wrappedOld {
					s.epochLoopPass += max(uint64(1), uint64((posAtEmit-s.loopStartNs)/span))
				}
				wrappedPos := s.loopStartNs + (posAtEmit-s.loopStartNs)%span
				s.needsSessionChase = false
				s.queueSilenceActive(atFrame)
				s.setSegmentBase(atFrame, wrappedPos)
				s.setScheduledUntil(atFrame)
				s.queueChaseAt(wrappedPos, atFrame)
			} else if wrappedOld || hadGap {
				s.needsSessionChase = false
				s.queueSilenceActive(atFrame)
				s.setSegmentBase(atFrame, posAtEmit)
				s.setScheduledUntil(atFrame)
				s.queueChaseAt(posAtEmit, atFrame)
			} else {
				s.setSegmentBaseContinuous(atFrame, posAtEmit, prevRewindIdx)
				s.setScheduledUntil(atFrame)
			}
			s.recordSegmentWithCmd(atFrame, true, 0, false, false)
		} else {
			if s.loopActiveFrom(s.anchorPosNs) {
				s.finished = false
			}
			s.recordSegmentWithCmd(atFrame, true, 0, false, false)
		}
		s.publishTransport()

	case ntaudio.TransportRate:
		s.advanceEpochProgressTo(atFrame)
		newRate := ntaudio.ClampRate(cmd.Rate)
		if s.playing {
			pivotPos, wrapped := s.scheduledPassPosAt(atFrame)
			prevRewindIdx := s.rewindIdxAt(atFrame, pivotPos)
			hadGap := s.hasScheduled && blockStart > s.scheduledUntilFrame
			if wrapped || hadGap {
				s.needsSessionChase = false
				s.queueSilenceActive(atFrame)
				s.setSegmentBase(atFrame, pivotPos)
				s.setScheduledUntil(atFrame)
				s.rate = newRate
				s.queueChaseAt(pivotPos, atFrame)
			} else {
				s.setSegmentBaseContinuous(atFrame, pivotPos, prevRewindIdx)
				s.setScheduledUntil(atFrame)
				s.rate = newRate
			}
			s.recordSegmentWithCmd(atFrame, true, 0, false, false)
		} else {
			s.rate = newRate
			s.recordSegmentWithCmd(atFrame, true, 0, false, false)
		}
		s.publishTransport()
	}
}

func (s *Sequencer) checkStall(blockStart uint64, rs *ringSink, ss *sliceSink) bool {
	if !s.hasScheduled || blockStart <= s.scheduledUntilFrame+s.cfg.StallMarginFrames {
		return true
	}
	s.advanceEpochProgressTo(blockStart)
	resumedNs, _ := s.scheduledPassPosAt(blockStart)
	atFrame := blockStart
	if s.lastEmittedFrame > atFrame {
		atFrame = s.lastEmittedFrame
	}
	s.hasPausedIdx = false
	s.queueSilenceActive(atFrame)
	s.setScheduledUntil(atFrame)
	s.setSegmentBase(atFrame, resumedNs)
	s.queueChaseAt(resumedNs, atFrame)
	s.recordSegment(atFrame, true)
	s.publishTransport()
	return s.flushPending(rs, ss)
}

func (s *Sequencer) queueSilenceActive(atFrame uint64) {
	for ch := uint8(0); ch < 16; ch++ {
		if s.pedalCC64[ch] != 0 {
			s.enqueuePending(ntaudio.CCEvent(atFrame, s.target, ch, ntaudio.CCSustainPedal, 0))
		}
		if s.pedalCC66[ch] != 0 {
			s.enqueuePending(ntaudio.CCEvent(atFrame, s.target, ch, ntaudio.CCSostenuto, 0))
		}
		if s.pedalCC67[ch] != 0 {
			s.enqueuePending(ntaudio.CCEvent(atFrame, s.target, ch, ntaudio.CCSoftPedal, 0))
		}
		for word := 0; word < 2; word++ {
			bitsWord := s.activeNotes[ch][word]
			for bitsWord != 0 {
				tz := bits.TrailingZeros64(bitsWord)
				key := uint8(word*64 + tz)
				s.enqueuePending(ntaudio.NoteOffEvent(atFrame, s.target, ch, key, 0))
				bitsWord &^= uint64(1) << tz
			}
		}
	}
	s.enqueuePending(ntaudio.AllNotesOffEvent(atFrame, s.target, 0, true))
}

func (s *Sequencer) indexForMediaNs(mediaNs int64) int {
	d := time.Duration(mediaNs)
	return sort.Search(len(s.events), func(i int) bool {
		return s.events[i].Time >= d
	})
}

func (s *Sequencer) queueChaseAt(mediaNs int64, atFrame uint64) {
	if s.validLoop() && mediaNs == s.loopStartNs {
		if !s.loopChaseValid || s.loopChasePosNs != mediaNs {
			s.buildChaseSnapshot(mediaNs, &s.loopChase)
			s.loopChasePosNs = mediaNs
			s.loopChaseValid = true
		}
		s.nextIdx = s.loopChase.nextIdx
		s.passAtStartIdx = s.nextIdx
		s.passFloorIdx = s.nextIdx
		s.emitChaseSnapshot(&s.loopChase, atFrame)
		return
	}
	var cs chaseSnapshot
	s.buildChaseSnapshot(mediaNs, &cs)
	s.nextIdx = cs.nextIdx
	s.passAtStartIdx = s.nextIdx
	s.passFloorIdx = s.nextIdx
	s.emitChaseSnapshot(&cs, atFrame)
}

// buildChaseSnapshot scans events strictly prior to mediaNs into dst with zero heap allocations.
func (s *Sequencer) buildChaseSnapshot(mediaNs int64, dst *chaseSnapshot) {
	s.buildChaseSnapshotUntilIdx(s.indexForMediaNs(mediaNs), dst)
}

func (s *Sequencer) buildChaseSnapshotUntilIdx(idx int, dst *chaseSnapshot) {
	*dst = chaseSnapshot{}
	if idx < 0 {
		idx = 0
	} else if idx > len(s.events) {
		idx = len(s.events)
	}
	dst.nextIdx = idx
	for ch := 0; ch < 16; ch++ {
		dst.rpn[ch].curMSB = 127
		dst.rpn[ch].curLSB = 127
	}

	for i := 0; i < idx; i++ {
		ev := s.events[i].Event
		ch := ev.Chan & 0x0F
		switch ev.Kind {
		case ntaudio.EventCC:
			cc := ev.A & 0x7F
			val := ev.B & 0x7F
			switch {
			case cc == ntaudio.CCNRPNLSB || cc == ntaudio.CCNRPNMSB:
				// Selecting an NRPN deselects any active RPN so subsequent CC6/CC38
				// NRPN data entry is not misapplied to RPN 0/1/2 on chase.
				dst.rpn[ch].curMSB = 127
				dst.rpn[ch].curLSB = 127
				dst.hasCC[ch][cc>>6] |= uint64(1) << (cc & 63)
				dst.ccVal[ch][cc] = val
			case cc == ntaudio.CCRPNMSB:
				dst.rpn[ch].curMSB = val
			case cc == ntaudio.CCRPNLSB:
				dst.rpn[ch].curLSB = val
			case cc == ntaudio.CCDataEntryMSB:
				if dst.rpn[ch].curMSB == 0 {
					switch dst.rpn[ch].curLSB {
					case 0:
						dst.rpn[ch].hasPBRange = true
						dst.rpn[ch].pbCoarse = val
					case 1:
						dst.rpn[ch].hasFineTune = true
						dst.rpn[ch].ftCoarse = val
					case 2:
						dst.rpn[ch].hasCoarseTune = true
						dst.rpn[ch].ctCoarse = val
					}
				}
			case cc == ntaudio.CCDataEntryLSB:
				if dst.rpn[ch].curMSB == 0 {
					switch dst.rpn[ch].curLSB {
					case 0:
						if !dst.rpn[ch].hasPBRange {
							dst.rpn[ch].hasPBRange = true
							dst.rpn[ch].pbCoarse = 2
						}
						dst.rpn[ch].pbFine = val
					case 1:
						if !dst.rpn[ch].hasFineTune {
							dst.rpn[ch].hasFineTune = true
							dst.rpn[ch].ftCoarse = 64
						}
						dst.rpn[ch].ftFine = val
					}
				}
			case cc < 120:
				dst.hasCC[ch][cc>>6] |= uint64(1) << (cc & 63)
				dst.ccVal[ch][cc] = val
			case cc == ntaudio.CCResetAllCtrl:
				clearRP015CC(&dst.hasCC[ch])
				dst.hasPB[ch] = false
				dst.hasCP[ch] = false
				dst.rpn[ch].curMSB = 127
				dst.rpn[ch].curLSB = 127
			}
		case ntaudio.EventProgram:
			dst.hasProg[ch] = true
			dst.progVal[ch] = ev.A & 0x7F
			if (ev.Aux & ntaudio.EventProgramHasBankFlag) != 0 {
				dst.progBankMSB[ch] = ev.B & 0x7F
				dst.progBankLSB[ch] = uint8(ev.Aux & 0x7F)
			} else {
				dst.progBankMSB[ch] = dst.ccVal[ch][ntaudio.CCBankSelectMSB]
				dst.progBankLSB[ch] = dst.ccVal[ch][ntaudio.CCBankSelectLSB]
			}
		case ntaudio.EventPitchBend:
			dst.hasPB[ch] = true
			dst.pbRaw[ch] = ev.PitchBendRaw14()
		case ntaudio.EventChannelPressure:
			dst.hasCP[ch] = true
			dst.cpVal[ch] = ev.A & 0x7F
		case ntaudio.EventResetControllers:
			if (ev.B & ntaudio.EventAllChannelsFlag) != 0 {
				for c := 0; c < 16; c++ {
					clearRP015CC(&dst.hasCC[c])
					dst.hasPB[c] = false
					dst.hasCP[c] = false
					dst.rpn[c].curMSB = 127
					dst.rpn[c].curLSB = 127
				}
			} else {
				clearRP015CC(&dst.hasCC[ch])
				dst.hasPB[ch] = false
				dst.hasCP[ch] = false
				dst.rpn[ch].curMSB = 127
				dst.rpn[ch].curLSB = 127
			}
		case ntaudio.EventSystemReset:
			if (ev.B & ntaudio.EventAllChannelsFlag) != 0 {
				dst.hasCC = [16][2]uint64{}
				dst.hasProg = [16]bool{}
				dst.hasPB = [16]bool{}
				dst.hasCP = [16]bool{}
				for c := 0; c < 16; c++ {
					dst.rpn[c] = rpnChaseState{curMSB: 127, curLSB: 127}
				}
			} else {
				dst.hasCC[ch] = [2]uint64{}
				dst.hasProg[ch] = false
				dst.hasPB[ch] = false
				dst.hasCP[ch] = false
				dst.rpn[ch] = rpnChaseState{curMSB: 127, curLSB: 127}
			}
		}
	}
}

func (s *Sequencer) emitChaseSnapshot(cs *chaseSnapshot, atFrame uint64) {
	s.emitChaseSnapshotTo(cs, atFrame, s.target, nil)
}

func (s *Sequencer) emitChaseEvent(ev ntaudio.Event, out *ring.SPSC[ntaudio.Event]) {
	if out != nil {
		_ = out.TryPush(ev)
	} else {
		s.enqueuePending(ev)
	}
}

func (s *Sequencer) emitChaseSnapshotTo(cs *chaseSnapshot, atFrame uint64, target ntaudio.TargetID, out *ring.SPSC[ntaudio.Event]) {
	// Emit RP-015 Reset All Controllers across all 16 channels so live-selected
	// program, bank, volume, pan, reverb, chorus, and RPN values on channels/CCs
	// untouched by the song survive Play, Seek, and loop wraps.
	s.emitChaseEvent(ntaudio.ResetControllersEvent(atFrame, target, 0, true), out)

	for ch := uint8(0); ch < 16; ch++ {
		if cs.hasProg[ch] {
			s.emitChaseEvent(ntaudio.ProgramBankEvent(atFrame, target, ch, cs.progBankMSB[ch], cs.progBankLSB[ch], cs.progVal[ch]), out)
		} else if (s.songProgMask & (uint16(1) << ch)) != 0 {
			s.emitChaseEvent(ntaudio.ProgramBankEvent(atFrame, target, ch, 0, 0, 0), out)
		}
		// Latch latest pending CC0/CC32 bank selection (takes effect only on a future ProgramChange per MIDI 1.0).
		if (cs.hasCC[ch][0] & (uint64(1) << ntaudio.CCBankSelectMSB)) != 0 {
			s.emitChaseEvent(ntaudio.CCEvent(atFrame, target, ch, ntaudio.CCBankSelectMSB, cs.ccVal[ch][ntaudio.CCBankSelectMSB]), out)
		} else if (s.songCCMask[ch][0] & (uint64(1) << ntaudio.CCBankSelectMSB)) != 0 {
			s.emitChaseEvent(ntaudio.CCEvent(atFrame, target, ch, ntaudio.CCBankSelectMSB, 0), out)
		}
		if (cs.hasCC[ch][0] & (uint64(1) << ntaudio.CCBankSelectLSB)) != 0 {
			s.emitChaseEvent(ntaudio.CCEvent(atFrame, target, ch, ntaudio.CCBankSelectLSB, cs.ccVal[ch][ntaudio.CCBankSelectLSB]), out)
		} else if (s.songCCMask[ch][0] & (uint64(1) << ntaudio.CCBankSelectLSB)) != 0 {
			s.emitChaseEvent(ntaudio.CCEvent(atFrame, target, ch, ntaudio.CCBankSelectLSB, 0), out)
		}
		for cc := uint8(1); cc < 120; cc++ {
			if cc == ntaudio.CCBankSelectLSB || cc == ntaudio.CCDataEntryMSB || cc == ntaudio.CCDataEntryLSB ||
				cc == ntaudio.CCRPNLSB || cc == ntaudio.CCRPNMSB {
				continue
			}
			bit := uint64(1) << (cc & 63)
			if (cs.hasCC[ch][cc>>6] & bit) != 0 {
				s.emitChaseEvent(ntaudio.CCEvent(atFrame, target, ch, cc, cs.ccVal[ch][cc]), out)
			} else if (s.songCCMask[ch][cc>>6] & bit) != 0 {
				if cc == ntaudio.CCNRPNLSB || cc == ntaudio.CCNRPNMSB || isRP015ResetCC(cc) {
					continue
				}
				s.emitChaseEvent(ntaudio.CCEvent(atFrame, target, ch, cc, gmDefaultCC(cc)), out)
			}
		}
		emittedRPN := false
		if cs.rpn[ch].hasPBRange {
			s.emitChaseEvent(ntaudio.CCEvent(atFrame, target, ch, ntaudio.CCRPNMSB, 0), out)
			s.emitChaseEvent(ntaudio.CCEvent(atFrame, target, ch, ntaudio.CCRPNLSB, 0), out)
			s.emitChaseEvent(ntaudio.CCEvent(atFrame, target, ch, ntaudio.CCDataEntryMSB, cs.rpn[ch].pbCoarse), out)
			s.emitChaseEvent(ntaudio.CCEvent(atFrame, target, ch, ntaudio.CCDataEntryLSB, cs.rpn[ch].pbFine), out)
			emittedRPN = true
		} else if (s.songRPNMask[ch] & rpnMaskPBRange) != 0 {
			s.emitChaseEvent(ntaudio.CCEvent(atFrame, target, ch, ntaudio.CCRPNMSB, 0), out)
			s.emitChaseEvent(ntaudio.CCEvent(atFrame, target, ch, ntaudio.CCRPNLSB, 0), out)
			s.emitChaseEvent(ntaudio.CCEvent(atFrame, target, ch, ntaudio.CCDataEntryMSB, 2), out)
			s.emitChaseEvent(ntaudio.CCEvent(atFrame, target, ch, ntaudio.CCDataEntryLSB, 0), out)
			emittedRPN = true
		}
		if cs.rpn[ch].hasFineTune {
			s.emitChaseEvent(ntaudio.CCEvent(atFrame, target, ch, ntaudio.CCRPNMSB, 0), out)
			s.emitChaseEvent(ntaudio.CCEvent(atFrame, target, ch, ntaudio.CCRPNLSB, 1), out)
			s.emitChaseEvent(ntaudio.CCEvent(atFrame, target, ch, ntaudio.CCDataEntryMSB, cs.rpn[ch].ftCoarse), out)
			s.emitChaseEvent(ntaudio.CCEvent(atFrame, target, ch, ntaudio.CCDataEntryLSB, cs.rpn[ch].ftFine), out)
			emittedRPN = true
		} else if (s.songRPNMask[ch] & rpnMaskFineTune) != 0 {
			s.emitChaseEvent(ntaudio.CCEvent(atFrame, target, ch, ntaudio.CCRPNMSB, 0), out)
			s.emitChaseEvent(ntaudio.CCEvent(atFrame, target, ch, ntaudio.CCRPNLSB, 1), out)
			s.emitChaseEvent(ntaudio.CCEvent(atFrame, target, ch, ntaudio.CCDataEntryMSB, 64), out)
			s.emitChaseEvent(ntaudio.CCEvent(atFrame, target, ch, ntaudio.CCDataEntryLSB, 0), out)
			emittedRPN = true
		}
		if cs.rpn[ch].hasCoarseTune {
			s.emitChaseEvent(ntaudio.CCEvent(atFrame, target, ch, ntaudio.CCRPNMSB, 0), out)
			s.emitChaseEvent(ntaudio.CCEvent(atFrame, target, ch, ntaudio.CCRPNLSB, 2), out)
			s.emitChaseEvent(ntaudio.CCEvent(atFrame, target, ch, ntaudio.CCDataEntryMSB, cs.rpn[ch].ctCoarse), out)
			emittedRPN = true
		} else if (s.songRPNMask[ch] & rpnMaskCoarseTune) != 0 {
			s.emitChaseEvent(ntaudio.CCEvent(atFrame, target, ch, ntaudio.CCRPNMSB, 0), out)
			s.emitChaseEvent(ntaudio.CCEvent(atFrame, target, ch, ntaudio.CCRPNLSB, 2), out)
			s.emitChaseEvent(ntaudio.CCEvent(atFrame, target, ch, ntaudio.CCDataEntryMSB, 64), out)
			emittedRPN = true
		}
		if emittedRPN || cs.rpn[ch].curMSB != 127 || cs.rpn[ch].curLSB != 127 {
			s.emitChaseEvent(ntaudio.CCEvent(atFrame, target, ch, ntaudio.CCRPNMSB, cs.rpn[ch].curMSB), out)
			s.emitChaseEvent(ntaudio.CCEvent(atFrame, target, ch, ntaudio.CCRPNLSB, cs.rpn[ch].curLSB), out)
		}
		if cs.hasPB[ch] {
			s.emitChaseEvent(ntaudio.PitchBendEvent(atFrame, target, ch, cs.pbRaw[ch]), out)
		}
		if cs.hasCP[ch] {
			s.emitChaseEvent(ntaudio.ChannelPressureEvent(atFrame, target, ch, cs.cpVal[ch]), out)
		}
	}
}

func isRP015ResetCC(cc uint8) bool {
	switch cc {
	case ntaudio.CCModWheel, 33, ntaudio.CCExpression, ntaudio.CCExpressionLSB, 64, 65, 66, 67, 68, 69:
		return true
	default:
		return false
	}
}

func gmDefaultCC(cc uint8) uint8 {
	switch cc {
	case ntaudio.CCVolume:
		return 100
	case ntaudio.CCPan:
		return 64
	case ntaudio.CCExpression:
		return 127
	case ntaudio.CCReverbSend:
		return 40
	default:
		return 0
	}
}

func clearRP015CC(mask *[2]uint64) {
	mask[0] &^= (uint64(1) << ntaudio.CCModWheel) |
		(uint64(1) << 33) |
		(uint64(1) << ntaudio.CCExpression) |
		(uint64(1) << ntaudio.CCExpressionLSB)
	for cc := uint8(64); cc <= 69; cc++ {
		mask[1] &^= uint64(1) << (cc - 64)
	}
}

func (s *Sequencer) scheduleHorizon(blockStart, blockEnd, horizon uint64, rs *ringSink, ss *sliceSink) bool {
	wraps := 0
	for wraps < maxLoopWrapsPerAdvance {
		loopActive := s.validLoop() && s.segStartPosNs < s.loopEndNs && s.anchorPosNs < s.loopEndNs
		var loopEndFrame uint64 = math.MaxUint64
		if loopActive {
			loopEndFrame = s.mediaNsToFrame(s.loopEndNs)
		}

		for s.nextIdx < len(s.events) {
			te := s.events[s.nextIdx]
			evNs := int64(te.Time)
			if loopActive && evNs >= s.loopEndNs {
				break
			}
			evFrame := s.mediaNsToFrame(evNs)
			if evFrame > horizon {
				if horizon > s.scheduledUntilFrame {
					s.setScheduledUntil(horizon)
				}
				s.hasScheduled = true
				return true
			}
			if evFrame < blockStart {
				evFrame = blockStart
			}
			outEv := te.Event
			outEv.Frame = evFrame
			if outEv.Target == 0 && s.target != 0 {
				outEv.Target = s.target
			}
			if !s.emitEither(outEv, rs, ss) {
				s.setScheduledUntil(s.lastEmittedFrame)
				s.hasScheduled = true
				return false
			}
			s.nextIdx++
		}

		if loopActive && loopEndFrame <= horizon {
			wrapFrame := loopEndFrame
			if wrapFrame < blockStart {
				wrapFrame = blockStart
			}
			s.queueSilenceActive(wrapFrame)
			s.elapsedBeforeAnchorNs += s.loopEndNs - s.anchorPosNs
			s.anchorPosNs = s.loopStartNs
			s.passMinMediaNs = s.loopStartNs
			s.queueChaseAt(s.loopStartNs, wrapFrame)
			if !s.flushPending(rs, ss) {
				s.setScheduledUntil(s.lastEmittedFrame)
				s.hasScheduled = true
				return false
			}
			wraps++
			continue
		}

		// Complete non-looping song playback inside the actual block containing endFrame
		// (never prematurely in lookahead, so Play/Stop/Seek/SetLoop in the final 100 ms
		// see ordinary playing == true state!).
		if !loopActive && s.hasSong && s.nextIdx >= len(s.events) {
			endNs := int64(s.duration)
			if s.anchorPosNs > endNs {
				endNs = s.anchorPosNs
			}
			endFrame := s.mediaNsToFrame(endNs)
			if endFrame < blockStart {
				endFrame = blockStart
			}
			if endFrame <= blockEnd {
				s.advanceEpochProgressTo(endFrame)
				s.playing = false
				s.finished = true
				s.hasScheduled = false
				s.setScheduledUntil(endFrame)
				s.setSegmentBase(endFrame, endNs)
				s.queueSilenceActive(endFrame)
				s.recordSegmentWithCmd(endFrame, false, 0, false, true)
				s.publishTransport()
				return s.flushPending(rs, ss)
			}
		}

		if horizon > s.scheduledUntilFrame {
			s.setScheduledUntil(horizon)
		}
		s.hasScheduled = true
		return true
	}

	reachedFrame := s.mediaNsToFrame(s.anchorPosNs)
	if reachedFrame > s.scheduledUntilFrame {
		s.setScheduledUntil(reachedFrame)
	}
	s.hasScheduled = true
	return true
}

func (s *Sequencer) mediaNsToFrame(mediaNs int64) uint64 {
	deltaInPass := int64(0)
	if mediaNs > s.anchorPosNs {
		deltaInPass = mediaNs - s.anchorPosNs
	}
	totalElapsedNs := float64(s.elapsedBeforeAnchorNs + deltaInPass)
	df := uint64(math.Round(totalElapsedNs * float64(s.cfg.SampleRate) / (1e9 * s.rate)))
	return s.segStartFrame + df
}

// scheduledPassPosAt evaluates the media position at frame directly from the
// sequencer's active pass state (s.anchorPosNs and passStartFrame), avoiding
// frame<->nanosecond rounding inversions across lookahead loop wraps that would
// otherwise place pivotPos below LoopEnd after s.nextIdx has already wrapped to
// LoopStart. Returns wrapped=true if frame crossed an unscheduled loop boundary.
func (s *Sequencer) scheduledPassPosAt(frame uint64) (pos int64, wrapped bool) {
	if !s.playing {
		return s.anchorPosNs, false
	}
	passStartFrame := s.mediaNsToFrame(s.anchorPosNs)
	if frame < passStartFrame {
		return s.mediaNsAtFrame(frame), false
	}
	df := frame - passStartFrame
	deltaNs := int64(math.Round(float64(df) * 1e9 * s.rate / float64(s.cfg.SampleRate)))
	pos = s.anchorPosNs + deltaNs
	if s.validLoop() && s.segStartPosNs < s.loopEndNs && s.anchorPosNs < s.loopEndNs {
		if pos >= s.loopEndNs {
			span := s.loopEndNs - s.loopStartNs
			pos = s.loopStartNs + (pos-s.loopStartNs)%span
			return pos, true
		}
		return pos, false
	}
	if s.hasSong && s.anchorPosNs <= int64(s.duration) && pos > int64(s.duration) {
		pos = int64(s.duration)
	}
	return pos, false
}

func (s *Sequencer) mediaNsAtFrame(frame uint64) int64 {
	snap := s.currentSnapshot()
	return int64(snap.PositionAtFrame(frame))
}

func (s *Sequencer) advanceEpochProgressTo(frame uint64) {
	if s.segCount == 0 {
		return
	}
	st := s.currentSnapshot().StateAtFrame(frame)
	s.epochProgressNs = int64(st.EpochProgress)
	s.epochLoopPass = st.LoopPass
}

func (s *Sequencer) recordSegment(startFrame uint64, pruneFuture bool) {
	s.recordSegmentWithCmd(startFrame, pruneFuture, 0, false, false)
}

func (s *Sequencer) recordSegmentWithCmd(startFrame uint64, pruneFuture bool, cmdID uint64, explicitSeek bool, autoHalted bool) {
	var endPos time.Duration
	if s.hasSong {
		endPos = s.duration
	}
	hasBound := false
	boundIdx := 0
	if !s.finished && len(s.events) > 0 {
		if s.playing {
			if s.passAtStartIdx >= 0 && s.passAtStartIdx <= len(s.events) && s.passAtStartIdx != s.indexForMediaNs(s.segStartPosNs) {
				hasBound = true
				boundIdx = s.passAtStartIdx
			}
		} else if s.hasPausedIdx && s.pausedEpoch == max(s.seekEpoch, 1) && s.pausedPosNs == s.segStartPosNs &&
			s.pausedIdx >= 0 && s.pausedIdx <= len(s.events) && s.pausedIdx != s.indexForMediaNs(s.segStartPosNs) {
			hasBound = true
			boundIdx = s.pausedIdx
		}
	}
	s.recordCustomSegment(ntaudio.TransportSegment{
		Playing:        s.playing,
		LoopEnabled:    s.validLoop(),
		ExplicitSeek:   explicitSeek,
		Finished:       s.finished,
		AutoHalted:     autoHalted && !s.playing,
		HasBoundaryIdx: hasBound,
		BoundaryIdx:    boundIdx,
		CmdID:          cmdID,
		StartFrame:     startFrame,
		StartPos:       time.Duration(s.segStartPosNs),
		EndPos:         endPos,
		LoopStart:      time.Duration(s.loopStartNs),
		LoopEnd:        time.Duration(s.loopEndNs),
		Rate:           s.rate,
		SeekEpoch:      max(s.seekEpoch, 1),
		EpochStartPos:  time.Duration(s.epochStartPosNs),
		EpochProgress:  time.Duration(s.epochProgressNs),
		EpochLoopPass:  s.epochLoopPass,
	}, pruneFuture)
}

func (s *Sequencer) recordCustomSegment(seg ntaudio.TransportSegment, pruneFuture bool) {
	if pruneFuture {
		for s.segCount > 0 && s.segments[s.segCount-1].StartFrame >= seg.StartFrame {
			s.segCount--
		}
	} else if s.segCount > 0 && s.segments[s.segCount-1].StartFrame == seg.StartFrame {
		s.segments[s.segCount-1] = seg
		return
	}

	if s.segCount == ntaudio.MaxTransportSegments {
		var minProtected uint64
		if s.curBlockStart > s.retentionFrames {
			minProtected = s.curBlockStart - s.retentionFrames
		}
		if s.segments[1].StartFrame <= minProtected {
			// segments[0] is strictly older than the audible retention window; safe to evict.
			copy(s.segments[:ntaudio.MaxTransportSegments-1], s.segments[1:ntaudio.MaxTransportSegments])
			s.segCount--
		} else {
			// Protect segments[0] (covering AudibleFrame): coalesce the closest interior
			// pair in [1..segCount-2] so audible position never snaps forward or freezes!
			dropIdx := 1
			minGap := uint64(math.MaxUint64)
			for k := 1; k+1 < s.segCount; k++ {
				gap := s.segments[k+1].StartFrame - s.segments[k].StartFrame
				if gap < minGap {
					minGap = gap
					dropIdx = k
				}
			}
			copy(s.segments[dropIdx:ntaudio.MaxTransportSegments-1], s.segments[dropIdx+1:ntaudio.MaxTransportSegments])
			s.segCount--
		}
	}

	s.segments[s.segCount] = seg
	s.segCount++
}

func (s *Sequencer) currentSnapshot() ntaudio.TransportSnapshot {
	latestPlaying := s.playing
	latestAnchorFrame := s.segStartFrame
	latestAnchorPos := time.Duration(s.segStartPosNs)
	if s.segCount > 0 {
		last := s.segments[s.segCount-1]
		latestPlaying = last.Playing
		latestAnchorFrame = last.StartFrame
		latestAnchorPos = last.StartPos
	}
	return ntaudio.TransportSnapshot{
		Playing:      latestPlaying,
		Finished:     s.finished,
		AnchorFrame:  latestAnchorFrame,
		AnchorPos:    latestAnchorPos,
		LoopStart:    time.Duration(s.loopStartNs),
		LoopEnd:      time.Duration(s.loopEndNs),
		LoopEnabled:  s.validLoop(),
		Rate:         s.rate,
		SampleRate:   s.cfg.SampleRate,
		SegmentCount: s.segCount,
		Segments:     s.segments,
	}
}

func (s *Sequencer) publishTransport() {
	s.transport.Publish(s.currentSnapshot())
}
