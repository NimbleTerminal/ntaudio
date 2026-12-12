// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package scene

import (
	"sort"
	"sync"
	"time"

	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/midi"
)

// AudibleEvent is delivered to control-side visual subscribers when its note/CC
// reaches the listener's ears according to Clock.AudibleNow().
type AudibleEvent struct {
	Event       ntaudio.Event
	SysEx       []byte
	ScheduledAt time.Duration // event's musical or frame timestamp
	AudibleAt   time.Duration // current Clock.AudibleNow() / audible song position at delivery
	SyncDelta   time.Duration // |AudibleAt - ScheduledAt|
}

// TapHandler receives control-side events aligned to audible presentation time.
type TapHandler func(ev AudibleEvent)

// KeyboardVisualState holds the instantaneous visual state of all 128 MIDI keys
// (velocity 0 = released, 1..127 = depressed) and 3 piano pedals (0..127).
type KeyboardVisualState struct {
	KeyVelocity [128]uint8
	SustainCC64 uint8
	Sostenuto66 uint8
	SoftCC67    uint8
}

// SyncMetrics summarizes audio-to-visual synchronization accuracy across a session.
type SyncMetrics struct {
	EventsDelivered uint64
	MaxSyncDelta    time.Duration
	LastAudiblePos  time.Duration
}

// SongTap drives visual key/pedal state and TapHandlers from an immutable
// *midi.File evaluated against TransportSnapshot.PositionAtFrame(audibleFrame).
// Survives seeks, stops, rate changes, and loop wraps without stuck visual keys.
type SongTap struct {
	song        *midi.File
	msgs        []ntaudio.MIDIMessage
	transport   *ntaudio.Transport
	subscribers []TapHandler

	hasStepped        bool
	wasPlaying        bool
	lastFrame         uint64
	lastPos           time.Duration
	lastRate          float64
	lastSegStartFrame uint64
	lastSegStartPos   time.Duration
	cursor            int
	state             KeyboardVisualState
	metrics           SyncMetrics
}

// NewSongTap constructs a SongTap for song and transport.
func NewSongTap(song *midi.File, transport *ntaudio.Transport) *SongTap {
	var msgs []ntaudio.MIDIMessage
	if song != nil {
		raw := song.ControlMessages()
		msgs = make([]ntaudio.MIDIMessage, 0, len(raw))
		for _, m := range raw {
			if mm, ok := m.(ntaudio.MIDIMessage); ok {
				msgs = append(msgs, mm)
			}
		}
	}
	return &SongTap{
		song:      song,
		msgs:      msgs,
		transport: transport,
	}
}

func (t *SongTap) Subscribe(fn TapHandler) {
	if fn != nil {
		t.subscribers = append(t.subscribers, fn)
	}
}

func (t *SongTap) State() KeyboardVisualState { return t.state }
func (t *SongTap) Metrics() SyncMetrics       { return t.metrics }

// Step advances visual playback to audibleFrame and returns cumulative SyncMetrics.
func (t *SongTap) Step(audibleFrame uint64, sampleRate int) SyncMetrics {
	var fired []AudibleEvent
	m := t.stepCollect(audibleFrame, sampleRate, &fired)
	if len(fired) > 0 && len(t.subscribers) > 0 {
		subs := append([]TapHandler(nil), t.subscribers...)
		for _, ae := range fired {
			for _, sub := range subs {
				sub(ae)
			}
		}
	}
	return m
}

func (t *SongTap) stepCollect(audibleFrame uint64, sampleRate int, out *[]AudibleEvent) SyncMetrics {
	if t.transport == nil || len(t.msgs) == 0 {
		return t.metrics
	}
	snap := t.transport.Snapshot()
	seg := snap.ActiveSegmentAtFrame(audibleFrame)
	pos := snap.PositionAtFrame(audibleFrame)
	t.metrics.LastAudiblePos = pos

	sr := sampleRate
	if sr <= 0 {
		sr = snap.SampleRate
	}
	if sr <= 0 {
		sr = ntaudio.SampleRate
	}

	rate := ntaudio.StoredTransportRate(seg.Rate)
	maxRate := max(rate, t.lastRate)
	if maxRate < 1.0 {
		maxRate = 1.0
	}
	var dtWall time.Duration
	if t.hasStepped && audibleFrame > t.lastFrame {
		dtWall = ntaudio.FramesToDuration(audibleFrame-t.lastFrame, sr)
	}
	seekThresh := time.Duration(float64(dtWall)*maxRate) + time.Duration(float64(250*time.Millisecond)*maxRate)

	if !seg.Playing {
		if t.wasPlaying {
			if pos >= t.lastPos && (pos-t.lastPos) <= seekThresh {
				for t.cursor < len(t.msgs) && t.msgs[t.cursor].Time <= pos {
					te := t.msgs[t.cursor]
					t.cursor++
					t.applyVisualEvent(te.Event)
					musicalDelta := pos - te.Time
					if musicalDelta < 0 {
						musicalDelta = -musicalDelta
					}
					wallDelta := time.Duration(float64(musicalDelta) / maxRate)
					t.metrics.EventsDelivered++
					if out != nil {
						*out = append(*out, AudibleEvent{
							Event:       te.Event,
							SysEx:       te.SysEx,
							ScheduledAt: te.Time,
							AudibleAt:   pos,
							SyncDelta:   wallDelta,
						})
					}
				}
			}
			t.clearActiveVisualsCollect(pos, out)
			t.wasPlaying = false
		}
		t.hasStepped = true
		t.lastFrame = audibleFrame
		t.lastPos = pos
		t.lastRate = rate
		t.lastSegStartFrame = seg.StartFrame
		t.lastSegStartPos = seg.StartPos
		t.cursor = sort.Search(len(t.msgs), func(i int) bool {
			return t.msgs[i].Time >= pos
		})
		return t.metrics
	}

	trackSyncMax := t.hasStepped
	segChanged := seg.StartFrame != t.lastSegStartFrame || seg.StartPos != t.lastSegStartPos

	recordStepState := func() {
		t.hasStepped = true
		t.wasPlaying = true
		t.lastFrame = audibleFrame
		t.lastPos = pos
		t.lastRate = rate
		t.lastSegStartFrame = seg.StartFrame
		t.lastSegStartPos = seg.StartPos
	}

	if !t.wasPlaying || audibleFrame < t.lastFrame {
		if pos >= seg.StartPos && (pos-seg.StartPos) <= seekThresh {
			// Playback started recently at seg.StartPos (e.g. Play() at 0 ms first polled
			// at 25 ms): chase controllers strictly prior to seg.StartPos and fall through
			// so all events in [seg.StartPos, pos] are delivered instead of skipped!
			t.clearActiveVisualsCollect(seg.StartPos, out)
			t.chaseControllersBefore(seg.StartPos)
			t.cursor = sort.Search(len(t.msgs), func(i int) bool {
				return t.msgs[i].Time >= seg.StartPos
			})
			trackSyncMax = t.hasStepped && seg.StartFrame >= t.lastFrame && audibleFrame >= seg.StartFrame &&
				ntaudio.FramesToDuration(audibleFrame-seg.StartFrame, sr) <= 20*time.Millisecond
		} else {
			t.chaseVisualStateAtCollect(pos, out)
			recordStepState()
			return t.metrics
		}
	} else if pos < t.lastPos {
		if !segChanged && seg.LoopEnabled && seg.LoopEnd-seg.LoopStart >= ntaudio.MinLoopDuration &&
			pos >= seg.LoopStart && t.lastPos < seg.LoopEnd {
			// Natural loop wrap within the same TransportSegment: first flush any pre-wrap
			// events in (lastPos, LoopEnd), then release pre-wrap held keys, chase controllers
			// before LoopStart, and deliver post-wrap events in [LoopStart, pos].
			if (seg.LoopEnd - t.lastPos) <= seekThresh {
				for t.cursor < len(t.msgs) && t.msgs[t.cursor].Time < seg.LoopEnd {
					te := t.msgs[t.cursor]
					t.cursor++
					t.applyVisualEvent(te.Event)
					musicalDelta := seg.LoopEnd - te.Time
					if musicalDelta < 0 {
						musicalDelta = -musicalDelta
					}
					wallDelta := time.Duration(float64(musicalDelta) / rate)
					t.metrics.EventsDelivered++
					if out != nil {
						*out = append(*out, AudibleEvent{
							Event:       te.Event,
							SysEx:       te.SysEx,
							ScheduledAt: te.Time,
							AudibleAt:   seg.LoopEnd,
							SyncDelta:   wallDelta,
						})
					}
				}
			}
			t.clearActiveVisualsCollect(seg.LoopStart, out)
			t.chaseControllersBefore(seg.LoopStart)
			t.cursor = sort.Search(len(t.msgs), func(i int) bool {
				return t.msgs[i].Time >= seg.LoopStart
			})
		} else if segChanged && pos >= seg.StartPos && (pos-seg.StartPos) <= seekThresh {
			// Backward seek (including inside an active loop!): rebase at seg.StartPos so we
			// deliver [seg.StartPos, pos] without replaying [LoopStart, seg.StartPos).
			t.clearActiveVisualsCollect(seg.StartPos, out)
			t.chaseControllersBefore(seg.StartPos)
			t.cursor = sort.Search(len(t.msgs), func(i int) bool {
				return t.msgs[i].Time >= seg.StartPos
			})
		} else {
			t.chaseVisualStateAtCollect(pos, out)
			recordStepState()
			return t.metrics
		}
	} else {
		isDiscontinuousSeek := false
		if segChanged && seg.StartFrame >= t.lastFrame {
			prevRate := t.lastRate
			if prevRate <= 0 {
				prevRate = rate
			}
			expectedAtSegStart := t.lastPos + time.Duration(float64(ntaudio.FramesToDuration(seg.StartFrame-t.lastFrame, sr))*prevRate)
			diff := seg.StartPos - expectedAtSegStart
			if diff < 0 {
				diff = -diff
			}
			if diff > 5*time.Millisecond {
				isDiscontinuousSeek = true
			}
		}
		if isDiscontinuousSeek {
			if pos >= seg.StartPos && (pos-seg.StartPos) <= seekThresh {
				t.clearActiveVisualsCollect(seg.StartPos, out)
				t.chaseControllersBefore(seg.StartPos)
				t.cursor = sort.Search(len(t.msgs), func(i int) bool {
					return t.msgs[i].Time >= seg.StartPos
				})
			} else {
				t.chaseVisualStateAtCollect(pos, out)
				recordStepState()
				return t.metrics
			}
		} else if (pos - t.lastPos) > seekThresh {
			t.chaseVisualStateAtCollect(pos, out)
			recordStepState()
			return t.metrics
		}
	}

	for t.cursor < len(t.msgs) && t.msgs[t.cursor].Time <= pos {
		te := t.msgs[t.cursor]
		t.cursor++
		t.applyVisualEvent(te.Event)

		// Convert musical time delta into real wall-clock sync delta via playback rate:
		musicalDelta := pos - te.Time
		if musicalDelta < 0 {
			musicalDelta = -musicalDelta
		}
		wallDelta := time.Duration(float64(musicalDelta) / rate)
		t.metrics.EventsDelivered++
		if trackSyncMax && wallDelta > t.metrics.MaxSyncDelta {
			t.metrics.MaxSyncDelta = wallDelta
		}

		if out != nil {
			*out = append(*out, AudibleEvent{
				Event:       te.Event,
				SysEx:       te.SysEx,
				ScheduledAt: te.Time,
				AudibleAt:   pos,
				SyncDelta:   wallDelta,
			})
		}
	}
	recordStepState()
	return t.metrics
}

func (t *SongTap) clearActiveVisualsCollect(pos time.Duration, out *[]AudibleEvent) {
	for k := 0; k < 128; k++ {
		if t.state.KeyVelocity[k] != 0 {
			t.state.KeyVelocity[k] = 0
			if out != nil {
				*out = append(*out, AudibleEvent{
					Event:       ntaudio.NoteOffEvent(0, 0, 0, uint8(k), 0),
					ScheduledAt: pos,
					AudibleAt:   pos,
				})
			}
		}
	}
	t.state.SustainCC64 = 0
	t.state.Sostenuto66 = 0
	t.state.SoftCC67 = 0
}

func (t *SongTap) chaseControllersBefore(pos time.Duration) {
	t.state = KeyboardVisualState{}
	idx := sort.Search(len(t.msgs), func(i int) bool {
		return t.msgs[i].Time >= pos
	})
	for i := 0; i < idx; i++ {
		ev := t.msgs[i].Event
		switch ev.Kind {
		case ntaudio.EventCC:
			switch ev.A {
			case ntaudio.CCSustainPedal:
				t.state.SustainCC64 = ev.B
			case ntaudio.CCSostenuto:
				t.state.Sostenuto66 = ev.B
			case ntaudio.CCSoftPedal:
				t.state.SoftCC67 = ev.B
			case ntaudio.CCResetAllCtrl:
				t.state.SustainCC64 = 0
				t.state.Sostenuto66 = 0
				t.state.SoftCC67 = 0
			}
		case ntaudio.EventResetControllers, ntaudio.EventSystemReset:
			t.state.SustainCC64 = 0
			t.state.Sostenuto66 = 0
			t.state.SoftCC67 = 0
		}
	}
}

func (t *SongTap) chaseVisualStateAtCollect(pos time.Duration, out *[]AudibleEvent) {
	t.clearActiveVisualsCollect(pos, out)
	t.chaseControllersBefore(pos)
	// Fire events stamped at exact pos via Step's normal path:
	startIdx := sort.Search(len(t.msgs), func(i int) bool {
		return t.msgs[i].Time >= pos
	})
	t.cursor = startIdx
	for t.cursor < len(t.msgs) && t.msgs[t.cursor].Time <= pos {
		te := t.msgs[t.cursor]
		t.cursor++
		t.applyVisualEvent(te.Event)
		t.metrics.EventsDelivered++
		if out != nil {
			*out = append(*out, AudibleEvent{
				Event:       te.Event,
				SysEx:       te.SysEx,
				ScheduledAt: te.Time,
				AudibleAt:   pos,
				SyncDelta:   0,
			})
		}
	}
}

func applyKeyboardVisualEvent(st *KeyboardVisualState, ev ntaudio.Event) {
	switch ev.Kind {
	case ntaudio.EventNoteOn:
		if ev.B > 0 {
			st.KeyVelocity[ev.A&0x7F] = ev.B
		} else {
			st.KeyVelocity[ev.A&0x7F] = 0
		}
	case ntaudio.EventNoteOff:
		st.KeyVelocity[ev.A&0x7F] = 0
	case ntaudio.EventCC:
		switch ev.A {
		case ntaudio.CCSustainPedal:
			st.SustainCC64 = ev.B
		case ntaudio.CCSostenuto:
			st.Sostenuto66 = ev.B
		case ntaudio.CCSoftPedal:
			st.SoftCC67 = ev.B
		case ntaudio.CCAllNotesOff, ntaudio.CCAllSoundOff:
			st.KeyVelocity = [128]uint8{}
		case ntaudio.CCResetAllCtrl:
			st.SustainCC64 = 0
			st.Sostenuto66 = 0
			st.SoftCC67 = 0
		}
	case ntaudio.EventAllNotesOff, ntaudio.EventAllSoundOff:
		st.KeyVelocity = [128]uint8{}
	case ntaudio.EventResetControllers:
		st.SustainCC64 = 0
		st.Sostenuto66 = 0
		st.SoftCC67 = 0
	case ntaudio.EventSystemReset:
		st.KeyVelocity = [128]uint8{}
		st.SustainCC64 = 0
		st.Sostenuto66 = 0
		st.SoftCC67 = 0
	}
}

func (t *SongTap) applyVisualEvent(ev ntaudio.Event) {
	applyKeyboardVisualEvent(&t.state, ev)
}

type queuedLiveTap struct {
	ev    ntaudio.Event
	sysex []byte
}

// LiveTapQueue buffers live MIDI/OSC visual events on the control side and
// delivers them to TapHandlers when Clock.AudibleFrame() reaches ev.Frame.
type LiveTapQueue struct {
	mu          sync.Mutex
	queue       []queuedLiveTap
	subscribers []TapHandler
	state       KeyboardVisualState
	metrics     SyncMetrics
}

func NewLiveTapQueue() *LiveTapQueue {
	return &LiveTapQueue{}
}

func (q *LiveTapQueue) Subscribe(fn TapHandler) {
	if fn == nil {
		return
	}
	q.mu.Lock()
	q.subscribers = append(q.subscribers, fn)
	q.mu.Unlock()
}

const maxLiveReleaseSigs = 2208

func liveReleaseSig(ev ntaudio.Event) (uint16, bool) {
	ch := uint16(ev.Chan & 0x0F)
	switch ev.Kind {
	case ntaudio.EventNoteOff:
		return 1 + ch*128 + uint16(ev.A&0x7F), true
	case ntaudio.EventNoteOn:
		if ev.B == 0 {
			return 1 + ch*128 + uint16(ev.A&0x7F), true
		}
		return 0, false
	case ntaudio.EventCC:
		switch ev.A {
		case ntaudio.CCSustainPedal:
			if ev.B == 0 {
				return 2049 + ch, true
			}
		case ntaudio.CCSostenuto:
			if ev.B == 0 {
				return 2065 + ch, true
			}
		case ntaudio.CCSoftPedal:
			if ev.B == 0 {
				return 2081 + ch, true
			}
		case ntaudio.CCAllSoundOff:
			return 2097 + ch, true
		case ntaudio.CCResetAllCtrl:
			return 2113 + ch, true
		case ntaudio.CCAllNotesOff:
			return 2129 + ch, true
		}
		return 0, false
	case ntaudio.EventAllSoundOff:
		if (ev.B & ntaudio.EventAllChannelsFlag) != 0 {
			return 2200, true
		}
		return 2097 + ch, true
	case ntaudio.EventResetControllers:
		if (ev.B & ntaudio.EventAllChannelsFlag) != 0 {
			return 2201, true
		}
		return 2113 + ch, true
	case ntaudio.EventAllNotesOff:
		if (ev.B & ntaudio.EventAllChannelsFlag) != 0 {
			return 2202, true
		}
		return 2129 + ch, true
	case ntaudio.EventSystemReset:
		return 2203, true
	default:
		return 0, false
	}
}

func (q *LiveTapQueue) Reset() {
	var fired []AudibleEvent
	subs := q.resetCollect(&fired)
	for _, ae := range fired {
		for _, sub := range subs {
			sub(ae)
		}
	}
}

func (q *LiveTapQueue) resetCollect(out *[]AudibleEvent) []TapHandler {
	q.mu.Lock()
	q.queue = q.queue[:0]
	for k := 0; k < 128; k++ {
		if q.state.KeyVelocity[k] != 0 {
			q.state.KeyVelocity[k] = 0
			if out != nil {
				*out = append(*out, AudibleEvent{
					Event: ntaudio.NoteOffEvent(0, 0, 0, uint8(k), 0),
				})
			}
		}
	}
	q.state = KeyboardVisualState{}
	q.metrics = SyncMetrics{}
	var subs []TapHandler
	if len(q.subscribers) > 0 {
		subs = append([]TapHandler(nil), q.subscribers...)
	}
	q.mu.Unlock()
	return subs
}

func (q *LiveTapQueue) Enqueue(ev ntaudio.Event, sysex []byte) {
	q.mu.Lock()
	if len(q.queue) < 4096 {
		q.queue = append(q.queue, queuedLiveTap{ev: ev, sysex: sysex})
	} else if newSig, isRel := liveReleaseSig(ev); isRel {
		// Never drop distinct key/pedal releases on overflow so keys/pedals cannot stick.
		// 1. Prefer evicting a non-release event or an older duplicate of newSig:
		evictIdx := -1
		for i, item := range q.queue {
			itemSig, itemRel := liveReleaseSig(item.ev)
			if !itemRel || itemSig == newSig {
				evictIdx = i
				break
			}
		}
		// 2. If all 4,096 items are releases != newSig, at least one signature repeats
		//    (4,096 > maxLiveReleaseSigs = 2,208); evict the older duplicate:
		if evictIdx < 0 {
			var seen [maxLiveReleaseSigs]int16
			for i := range seen {
				seen[i] = -1
			}
			for i, item := range q.queue {
				itemSig, _ := liveReleaseSig(item.ev)
				if prev := seen[itemSig]; prev >= 0 {
					evictIdx = int(prev)
					break
				}
				seen[itemSig] = int16(i)
			}
		}
		if evictIdx >= 0 {
			copy(q.queue[evictIdx:], q.queue[evictIdx+1:])
			q.queue[len(q.queue)-1] = queuedLiveTap{ev: ev, sysex: sysex}
		}
	}
	q.mu.Unlock()
}

func (q *LiveTapQueue) OverlayState(dst *KeyboardVisualState) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for k := 0; k < 128; k++ {
		if q.state.KeyVelocity[k] > dst.KeyVelocity[k] {
			dst.KeyVelocity[k] = q.state.KeyVelocity[k]
		}
	}
	if q.state.SustainCC64 > dst.SustainCC64 {
		dst.SustainCC64 = q.state.SustainCC64
	}
	if q.state.Sostenuto66 > dst.Sostenuto66 {
		dst.Sostenuto66 = q.state.Sostenuto66
	}
	if q.state.SoftCC67 > dst.SoftCC67 {
		dst.SoftCC67 = q.state.SoftCC67
	}
}

func (q *LiveTapQueue) Step(audibleFrame uint64, sampleRate int, metrics *SyncMetrics) {
	var fired []AudibleEvent
	subs := q.stepCollect(audibleFrame, sampleRate, metrics, &fired)
	for _, ae := range fired {
		for _, sub := range subs {
			sub(ae)
		}
	}
}

func (q *LiveTapQueue) stepCollect(audibleFrame uint64, sampleRate int, metrics *SyncMetrics, out *[]AudibleEvent) []TapHandler {
	audibleDur := ntaudio.FramesToDuration(audibleFrame, sampleRate)

	q.mu.Lock()
	if len(q.queue) == 0 {
		liveSnap := q.metrics
		q.mu.Unlock()
		if metrics != nil {
			metrics.EventsDelivered += liveSnap.EventsDelivered
			if liveSnap.MaxSyncDelta > metrics.MaxSyncDelta {
				metrics.MaxSyncDelta = liveSnap.MaxSyncDelta
			}
		}
		return nil
	}
	var ready []queuedLiveTap
	rem := q.queue[:0]
	for _, item := range q.queue {
		if item.ev.Frame <= audibleFrame {
			ready = append(ready, item)
		} else {
			rem = append(rem, item)
		}
	}
	q.queue = rem
	sort.SliceStable(ready, func(i, j int) bool {
		return ready[i].ev.Frame < ready[j].ev.Frame
	})
	var subs []TapHandler
	if len(q.subscribers) > 0 {
		subs = append([]TapHandler(nil), q.subscribers...)
	}
	for _, item := range ready {
		applyKeyboardVisualEvent(&q.state, item.ev)
		schedDur := ntaudio.FramesToDuration(item.ev.Frame, sampleRate)
		delta := audibleDur - schedDur
		if delta < 0 {
			delta = -delta
		}
		q.metrics.EventsDelivered++
		if delta > q.metrics.MaxSyncDelta {
			q.metrics.MaxSyncDelta = delta
		}
	}
	q.metrics.LastAudiblePos = audibleDur
	liveSnap := q.metrics
	q.mu.Unlock()

	if metrics != nil {
		metrics.EventsDelivered += liveSnap.EventsDelivered
		if liveSnap.MaxSyncDelta > metrics.MaxSyncDelta {
			metrics.MaxSyncDelta = liveSnap.MaxSyncDelta
		}
	}

	for _, item := range ready {
		schedDur := ntaudio.FramesToDuration(item.ev.Frame, sampleRate)
		delta := audibleDur - schedDur
		if delta < 0 {
			delta = -delta
		}
		if out != nil {
			*out = append(*out, AudibleEvent{
				Event:       item.ev,
				SysEx:       item.sysex,
				ScheduledAt: schedDur,
				AudibleAt:   audibleDur,
				SyncDelta:   delta,
			})
		}
	}
	return subs
}
