// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

// Package scene provides surface-neutral 3D scene audio coordination
// (Coordinator, AudioListener, AudioEmitter, NodePositioner), geographic
// float64 camera-relative pose emission, ENU-to-Metal emitter
// snapshots, and audible-time control event taps (SongTap, LiveTapQueue).
//
// This package never imports an Output backend or a specific 3D renderer;
// applications select output/miniaudio, output/webaudio, output/apple, or
// output/offline for their target surface.
package scene

import (
	"math"
	"sync"

	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/engine/spatial"
	"nimbleterminal.dev/ntaudio/internal/ring"
	"nimbleterminal.dev/ntaudio/midi"
)

// NodePositioner matches nimbleterminal.dev/nt3d.Scene.NodeWorldPosition without
// coupling standalone builds to unpublished workspace repositories.
type NodePositioner interface {
	NodeWorldPosition(nodeID uint64) ([3]float64, bool)
}

// CameraPose represents the active 3D camera pose in Z-up ENU world space
// (+X east/right, +Y north/forward, +Z up), matching NT3D Camera.WorldEye() and Camera.Basis().
type CameraPose struct {
	WorldEye [3]float64
	Right    [3]float32
	Forward  [3]float32
	Up       [3]float32
}

// DefaultCameraPose returns a camera at the world origin facing +Y (north/into-scene) with +X right and +Z up.
func DefaultCameraPose() CameraPose {
	return CameraPose{
		WorldEye: [3]float64{0, 0, 0},
		Right:    [3]float32{1, 0, 0},
		Forward:  [3]float32{0, 1, 0},
		Up:       [3]float32{0, 0, 1},
	}
}

// AudioListener tracks the active camera pose on the control/scene thread.
type AudioListener struct {
	Pose    CameraPose
	NodeID  uint64
	UseNode bool
}

// AudioEmitter is a scene component attachable to a 3D scene node (e.g. via
// NT3D Scene.SetNodeData) and bound to an engine TargetID / StreamID.
type AudioEmitter struct {
	ID       string
	NodeID   uint64
	HasNode  bool
	Target   ntaudio.TargetID
	StreamID ntaudio.StreamID
	WorldPos [3]float64 // Z-up ENU scene coordinates (meters)
	Gain     float32
	RefDist  float32
	MaxDist  float32
	Rolloff  float32
	Flags    uint32
}

// NewAudioEmitter constructs an AudioEmitter with default distance parameters (RefDist=1m, MaxDist=100m, Rolloff=1).
func NewAudioEmitter(id string, target ntaudio.TargetID, streamID ntaudio.StreamID, worldPos [3]float64) *AudioEmitter {
	return &AudioEmitter{
		ID:       id,
		Target:   target,
		StreamID: streamID,
		WorldPos: worldPos,
		Gain:     1.0,
		RefDist:  spatial.DefaultRefDistance,
		MaxDist:  spatial.DefaultMaxDistance,
		Rolloff:  spatial.DefaultRolloff,
	}
}

// MetalEmitterSnapshot holds emitter parameters with Pos already converted from
// Z-up ENU (X, Y, Z) into Metal/ARKit/AVFoundation Y-up (X, Z, -Y),
// matching output/apple's EmitterState table field-for-field.
type MetalEmitterSnapshot struct {
	Pos      [3]float32
	Gain     float32
	RefDist  float32
	MaxDist  float32
	Rolloff  float32
	StreamID ntaudio.StreamID
	Flags    uint32
}

// Coordinator synchronizes 3D scene poses to an Engine's SPSC Event ring and
// dispatches control-side visual EventTaps aligned to Clock.AudibleNow().
type Coordinator struct {
	mu          sync.Mutex
	clk         ntaudio.Clock
	events      *ring.SPSC[ntaudio.Event]
	listener    AudioListener
	emitters    []*AudioEmitter
	subscribers []TapHandler
	songTap     *SongTap
	liveTaps    *LiveTapQueue

	lastListenerSent spatial.Listener
	hasSentListener  bool
	lastPlayedFrames uint64
}

// CoordinatorConfig configures a scene audio Coordinator.
type CoordinatorConfig struct {
	Clock         ntaudio.Clock
	Song          *midi.File
	Transport     *ntaudio.Transport
	EventCapacity int
}

// NewCoordinator constructs a scene audio Coordinator with its own SPSC producer ring.
func NewCoordinator(cfg CoordinatorConfig) *Coordinator {
	capEv := cfg.EventCapacity
	if capEv <= 0 {
		capEv = 4096
	}
	c := &Coordinator{
		clk:      cfg.Clock,
		events:   ring.New[ntaudio.Event](capEv),
		listener: AudioListener{Pose: DefaultCameraPose()},
		liveTaps: NewLiveTapQueue(),
	}
	if cfg.Song != nil || cfg.Transport != nil {
		c.songTap = NewSongTap(cfg.Song, cfg.Transport)
	}
	return c
}

// Events returns the Coordinator's SPSC producer ring to attach to engine.Engine.
func (c *Coordinator) Events() *ring.SPSC[ntaudio.Event] {
	return c.events
}

// SetClock updates the master sample Clock used for AudibleNow() sync.
func (c *Coordinator) SetClock(clk ntaudio.Clock) {
	c.mu.Lock()
	c.clk = clk
	c.hasSentListener = false
	c.mu.Unlock()
}

// SetSong replaces the sequenced *midi.File tracked by the audible-time visual tap,
// releasing any held visual keys and preserving all registered TapHandler subscribers.
func (c *Coordinator) SetSong(song *midi.File, tr *ntaudio.Transport) {
	var fired []AudibleEvent
	c.mu.Lock()
	if c.songTap != nil {
		c.songTap.clearActiveVisualsCollect(0, &fired)
	}
	c.songTap = NewSongTap(song, tr)
	var subs []TapHandler
	if len(fired) > 0 && len(c.subscribers) > 0 {
		subs = append([]TapHandler(nil), c.subscribers...)
	}
	c.mu.Unlock()

	for _, ae := range fired {
		for _, sub := range subs {
			sub(ae)
		}
	}
}

// AddEmitter registers an *AudioEmitter component with the Coordinator.
func (c *Coordinator) AddEmitter(em *AudioEmitter) {
	if em == nil {
		return
	}
	c.mu.Lock()
	c.emitters = append(c.emitters, em)
	c.mu.Unlock()
}

// SetEmitterWorldPos updates the world position of the first registered emitter
// matching target (or id) under Coordinator's lock and queues a camera-relative
// update into Events().
func (c *Coordinator) SetEmitterWorldPos(target ntaudio.TargetID, worldPos [3]float64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	eye := sanitizeWorldEye(c.listener.Pose.WorldEye)
	frame := uint64(0)
	if c.clk != nil {
		snap := c.clk.Snapshot()
		frame = snap.NowFrames + snap.RenderAheadFrames
	}
	for _, em := range c.emitters {
		if em.Target == target {
			em.WorldPos = worldPos
			relX := clampFiniteFloat32(em.WorldPos[0] - eye[0])
			relY := clampFiniteFloat32(em.WorldPos[1] - eye[1])
			relZ := clampFiniteFloat32(em.WorldPos[2] - eye[2])
			c.events.TryPush(ntaudio.ParamEvent(frame, em.Target, ntaudio.ParamPosX, relX))
			c.events.TryPush(ntaudio.ParamEvent(frame, em.Target, ntaudio.ParamPosY, relY))
			c.events.TryPush(ntaudio.ParamEvent(frame, em.Target, ntaudio.ParamPosZ, relZ))
		}
	}
}

// SetEmitterGain updates the linear gain of the first registered emitter matching
// target under Coordinator's lock and queues ParamGain into Events().
func (c *Coordinator) SetEmitterGain(target ntaudio.TargetID, gain float32) {
	c.mu.Lock()
	defer c.mu.Unlock()
	frame := uint64(0)
	if c.clk != nil {
		snap := c.clk.Snapshot()
		frame = snap.NowFrames + snap.RenderAheadFrames
	}
	for _, em := range c.emitters {
		if em.Target == target {
			em.Gain = gain
			c.events.TryPush(ntaudio.ParamEvent(frame, em.Target, ntaudio.ParamGain, clampFiniteFloat32(float64(gain))))
		}
	}
}

// EmitterWorldState returns a thread-safe copy of the first emitter matching target.
func (c *Coordinator) EmitterWorldState(target ntaudio.TargetID) (worldPos [3]float64, gain float32, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, em := range c.emitters {
		if em.Target == target {
			return em.WorldPos, em.Gain, true
		}
	}
	return [3]float64{}, 0, false
}

// Listener returns a thread-safe snapshot of the Coordinator's AudioListener.
func (c *Coordinator) Listener() AudioListener {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.listener
}

// ListenerPose returns a thread-safe snapshot of the active CameraPose.
func (c *Coordinator) ListenerPose() CameraPose {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.listener.Pose
}

// SetListenerPose updates the active camera pose in Z-up ENU world coordinates.
func (c *Coordinator) SetListenerPose(pose CameraPose) {
	c.mu.Lock()
	c.listener.Pose = pose
	c.mu.Unlock()
}

// SetListenerNode binds the listener's WorldEye position to scene nodeID on
// subsequent StepFrame(scene) calls while preserving the listener's basis vectors.
func (c *Coordinator) SetListenerNode(nodeID uint64) {
	c.mu.Lock()
	c.listener.NodeID = nodeID
	c.listener.UseNode = true
	c.mu.Unlock()
}

// ClearListenerNode detaches the listener from any bound scene node so WorldEye
// uses SetListenerPose directly.
func (c *Coordinator) ClearListenerNode() {
	c.mu.Lock()
	c.listener.UseNode = false
	c.mu.Unlock()
}

// EnqueueLiveVisualEvent records a live MIDI/OSC event stamped with its target
// render frame so OnAudibleEvent subscribers receive it on the display frame
// when Clock.AudibleFrame() reaches ev.Frame.
func (c *Coordinator) EnqueueLiveVisualEvent(ev ntaudio.Event, sysex []byte) {
	c.liveTaps.Enqueue(ev, sysex)
}

// Subscribe registers a visual EventTap callback invoked during StepFrame for
// each event whose audible time has arrived. Callbacks run outside Coordinator's
// mutex so handlers may safely read Coordinator state (e.g. VisualKeyboardState).
func (c *Coordinator) Subscribe(fn TapHandler) {
	if fn == nil {
		return
	}
	c.mu.Lock()
	c.subscribers = append(c.subscribers, fn)
	c.mu.Unlock()
}

// VisualKeyboardState returns a snapshot of the 128 keys and 3 piano pedals
// currently depressed at the speakers (combining sequenced playback + live taps).
func (c *Coordinator) VisualKeyboardState() KeyboardVisualState {
	c.mu.Lock()
	defer c.mu.Unlock()
	var st KeyboardVisualState
	if c.songTap != nil {
		st = c.songTap.State()
	}
	c.liveTaps.OverlayState(&st)
	return st
}

// StepFrame updates node-bound emitter positions from scene (if non-nil), emits
// float64 camera-origin-subtracted spatial EventParams into Events(), and fires
// all audible-time visual taps up to Clock.AudibleFrame().
func (c *Coordinator) StepFrame(scene NodePositioner) SyncMetrics {
	return c.StepFrameWithClock(nil, scene)
}

// StepFrameWithClock is like StepFrame, using clkOverride when non-nil (and
// binding c.clk if c.clk was nil).
func (c *Coordinator) StepFrameWithClock(clkOverride ntaudio.Clock, scene NodePositioner) SyncMetrics {
	var fired []AudibleEvent
	c.mu.Lock()

	if clkOverride != nil && c.clk == nil {
		c.clk = clkOverride
	}
	activeClk := clkOverride
	if activeClk == nil {
		activeClk = c.clk
	}

	var snap ntaudio.ClockSnapshot
	if activeClk != nil {
		snap = activeClk.Snapshot()
	}
	if snap.PlayedFrames < c.lastPlayedFrames {
		// Sample clock restarted at a new session (e.g. Output.Stop + Start):
		c.hasSentListener = false
		_ = c.liveTaps.resetCollect(&fired)
	}
	c.lastPlayedFrames = snap.PlayedFrames
	targetFrame := snap.NowFrames + snap.RenderAheadFrames

	if scene != nil {
		if c.listener.UseNode {
			if wp, ok := scene.NodeWorldPosition(c.listener.NodeID); ok {
				c.listener.Pose.WorldEye = wp
			}
		}
		for _, em := range c.emitters {
			if em.HasNode {
				if wp, ok := scene.NodeWorldPosition(em.NodeID); ok {
					em.WorldPos = wp
				}
			}
		}
	}

	// Emit listener basis at listener-relative origin [0, 0, 0] (subtracting WorldEye
	// in float64 on each emitter eliminates float32 precision loss at city/UTM scales!):
	lis := spatial.Listener{
		Pos:     [3]float32{0, 0, 0},
		Right:   c.listener.Pose.Right,
		Forward: c.listener.Pose.Forward,
		Up:      c.listener.Pose.Up,
	}.Normalized()
	if !c.hasSentListener || lis != c.lastListenerSent {
		if c.pushListenerEventsLocked(targetFrame, lis) {
			c.lastListenerSent = lis
			c.hasSentListener = true
		}
	}

	eye := sanitizeWorldEye(c.listener.Pose.WorldEye)
	for _, em := range c.emitters {
		relX := clampFiniteFloat32(em.WorldPos[0] - eye[0])
		relY := clampFiniteFloat32(em.WorldPos[1] - eye[1])
		relZ := clampFiniteFloat32(em.WorldPos[2] - eye[2])
		c.events.TryPush(ntaudio.ParamEvent(targetFrame, em.Target, ntaudio.ParamPosX, relX))
		c.events.TryPush(ntaudio.ParamEvent(targetFrame, em.Target, ntaudio.ParamPosY, relY))
		c.events.TryPush(ntaudio.ParamEvent(targetFrame, em.Target, ntaudio.ParamPosZ, relZ))
		c.events.TryPush(ntaudio.ParamEvent(targetFrame, em.Target, ntaudio.ParamGain, clampFiniteFloat32(float64(em.Gain))))
		c.events.TryPush(ntaudio.ParamEvent(targetFrame, em.Target, ntaudio.ParamRefDist, clampFiniteFloat32(float64(em.RefDist))))
		c.events.TryPush(ntaudio.ParamEvent(targetFrame, em.Target, ntaudio.ParamMaxDist, clampFiniteFloat32(float64(em.MaxDist))))
		c.events.TryPush(ntaudio.ParamEvent(targetFrame, em.Target, ntaudio.ParamRolloff, clampFiniteFloat32(float64(em.Rolloff))))
	}

	sr := snap.SampleRate
	if sr <= 0 {
		sr = ntaudio.SampleRate
	}
	var metrics SyncMetrics
	if c.songTap != nil {
		metrics = c.songTap.stepCollect(snap.AudibleFrame, sr, &fired)
	}
	_ = c.liveTaps.stepCollect(snap.AudibleFrame, sr, &metrics, &fired)

	var subs []TapHandler
	if len(fired) > 0 && len(c.subscribers) > 0 {
		subs = append([]TapHandler(nil), c.subscribers...)
	}
	c.mu.Unlock()

	for _, ae := range fired {
		for _, sub := range subs {
			sub(ae)
		}
	}
	return metrics
}

// MetalEmitters returns all registered AudioEmitters converted into Metal/ARKit
// Y-up world coordinates (X_city, Z_city, -Y_city) ready for output/apple.PublishEmitters.
func (c *Coordinator) MetalEmitters() []MetalEmitterSnapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]MetalEmitterSnapshot, len(c.emitters))
	for i, em := range c.emitters {
		cityPos := [3]float32{
			clampFiniteFloat32(em.WorldPos[0]),
			clampFiniteFloat32(em.WorldPos[1]),
			clampFiniteFloat32(em.WorldPos[2]),
		}
		out[i] = MetalEmitterSnapshot{
			Pos:      spatial.CityToMetal(cityPos),
			Gain:     em.Gain,
			RefDist:  em.RefDist,
			MaxDist:  em.MaxDist,
			Rolloff:  em.Rolloff,
			StreamID: em.StreamID,
			Flags:    em.Flags,
		}
	}
	return out
}

func (c *Coordinator) pushListenerEventsLocked(frame uint64, lis spatial.Listener) bool {
	t := ntaudio.ListenerTarget
	ok := true
	ok = c.events.TryPush(ntaudio.ParamEvent(frame, t, ntaudio.ParamPosX, lis.Pos[0])) && ok
	ok = c.events.TryPush(ntaudio.ParamEvent(frame, t, ntaudio.ParamPosY, lis.Pos[1])) && ok
	ok = c.events.TryPush(ntaudio.ParamEvent(frame, t, ntaudio.ParamPosZ, lis.Pos[2])) && ok
	ok = c.events.TryPush(ntaudio.ParamEvent(frame, t, ntaudio.ParamRightX, lis.Right[0])) && ok
	ok = c.events.TryPush(ntaudio.ParamEvent(frame, t, ntaudio.ParamRightY, lis.Right[1])) && ok
	ok = c.events.TryPush(ntaudio.ParamEvent(frame, t, ntaudio.ParamRightZ, lis.Right[2])) && ok
	ok = c.events.TryPush(ntaudio.ParamEvent(frame, t, ntaudio.ParamForwardX, lis.Forward[0])) && ok
	ok = c.events.TryPush(ntaudio.ParamEvent(frame, t, ntaudio.ParamForwardY, lis.Forward[1])) && ok
	ok = c.events.TryPush(ntaudio.ParamEvent(frame, t, ntaudio.ParamForwardZ, lis.Forward[2])) && ok
	ok = c.events.TryPush(ntaudio.ParamEvent(frame, t, ntaudio.ParamUpX, lis.Up[0])) && ok
	ok = c.events.TryPush(ntaudio.ParamEvent(frame, t, ntaudio.ParamUpY, lis.Up[1])) && ok
	ok = c.events.TryPush(ntaudio.ParamEvent(frame, t, ntaudio.ParamUpZ, lis.Up[2])) && ok
	return ok
}

func sanitizeWorldEye(eye [3]float64) [3]float64 {
	for i := range eye {
		if math.IsNaN(eye[i]) || math.IsInf(eye[i], 0) {
			eye[i] = 0
		}
	}
	return eye
}

func clampFiniteFloat32(v float64) float32 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	if v > math.MaxFloat32 {
		return math.MaxFloat32
	}
	if v < -math.MaxFloat32 {
		return -math.MaxFloat32
	}
	return float32(v)
}
