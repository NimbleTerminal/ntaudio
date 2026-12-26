// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

//go:build (darwin || linux || windows) && !ios && cgo

// Package miniaudioc wraps the single vendored miniaudio v0.11.26 C translation
// unit shared between output/miniaudio and input/miniaudio so binaries linking
// both playback and capture compile miniaudio once without duplicate symbols.
package miniaudioc

/*
#cgo CFLAGS: -O2
#cgo darwin LDFLAGS: -framework CoreAudio -framework AudioToolbox -framework CoreFoundation -lm -lpthread
#cgo linux LDFLAGS: -ldl -lm -lpthread
#cgo windows LDFLAGS: -lole32 -lwinmm -lavrt

#include <stdlib.h>
#include "bridge.h"
*/
import "C"

import (
	"errors"
	"math"
	"sync/atomic"
	"time"
	"unsafe"

	"nimbleterminal.dev/ntaudio/internal/cring"
)

const MaxDirectSlots = 64

var (
	ErrDeviceNotFound  = errors.New("miniaudioc: capture device not found")
	ErrNoDevice        = errors.New("miniaudioc: no capture device available")
	ErrAccessDenied    = errors.New("miniaudioc: microphone access denied")
	ErrDeviceInUse     = errors.New("miniaudioc: capture device in use")
	ErrUnsupported     = errors.New("miniaudioc: audio backend unsupported")
	ErrInitFailed      = errors.New("miniaudioc: device initialization failed")
	ErrStartFailed     = errors.New("miniaudioc: device start failed")
	ErrContextFailed   = errors.New("miniaudioc: audio context initialization failed")
	ErrNoDirectSlots   = errors.New("miniaudioc: maximum direct slots exceeded")
	directCallbacksTbl [MaxDirectSlots]atomic.Pointer[func([]float32, int)]
)

func mapCaptureErrCode(code C.int, fallback error) error {
	switch code {
	case -2:
		return ErrDeviceNotFound
	case -4:
		return ErrNoDevice
	case -5:
		return ErrAccessDenied
	case -6:
		return ErrDeviceInUse
	case -7:
		return ErrUnsupported
	default:
		return fallback
	}
}

func RegisterDirectCallback(fn func(dstInterleaved []float32, frames int)) (uint32, bool) {
	box := &fn
	for i := uint32(0); i < MaxDirectSlots; i++ {
		if directCallbacksTbl[i].CompareAndSwap(nil, box) {
			return i, true
		}
	}
	return 0, false
}

func RefreshDirectBarrier(slot uint32) {
	if slot < MaxDirectSlots {
		if cur := directCallbacksTbl[slot].Load(); cur != nil {
			directCallbacksTbl[slot].Store(cur)
		}
	}
}

func ReleaseDirectCallback(slot uint32) {
	if slot < MaxDirectSlots {
		directCallbacksTbl[slot].Store(nil)
	}
}

//export ntaudioGoDirectCallback
func ntaudioGoDirectCallback(slot C.uint32_t, out *C.float, frames C.uint32_t) {
	idx := uint32(slot)
	n := int(frames)
	if n <= 0 || out == nil {
		return
	}
	dst := unsafe.Slice((*float32)(unsafe.Pointer(out)), n*2)
	if idx >= MaxDirectSlots {
		clear(dst)
		return
	}
	fnPtr := directCallbacksTbl[idx].Load()
	if fnPtr == nil || *fnPtr == nil {
		clear(dst)
		return
	}
	(*fnPtr)(dst, n)
}

/* ---------------- Playback ---------------- */

type PlaybackHandle struct {
	ptr *C.ntaudio_ma_handle
}

func OpenPlayback(useNull, direct bool, directSlot uint32, ring *cring.Ring, sampleRate, periodFrames int) (*PlaybackHandle, error) {
	cNull := C.int(0)
	if useNull {
		cNull = 1
	}
	cDirect := C.int(0)
	if direct {
		cDirect = 1
	}
	var rawRing *C.ntaudio_ring
	if ring != nil && ring.Ptr() != nil {
		rawRing = (*C.ntaudio_ring)(ring.Ptr())
	}
	ptr := C.ntaudio_ma_open(cNull, cDirect, C.uint32_t(directSlot), rawRing, C.uint32_t(sampleRate), C.uint32_t(periodFrames))
	if ptr == nil {
		return nil, ErrInitFailed
	}
	return &PlaybackHandle{ptr: ptr}, nil
}

func (h *PlaybackHandle) Start() error {
	if h == nil || h.ptr == nil || C.ntaudio_ma_start(h.ptr) != 0 {
		return ErrStartFailed
	}
	return nil
}

func (h *PlaybackHandle) Close() {
	if h == nil || h.ptr == nil {
		return
	}
	C.ntaudio_ma_close(h.ptr)
	h.ptr = nil
}

func (h *PlaybackHandle) BackendName() string {
	if h == nil || h.ptr == nil {
		return ""
	}
	return C.GoString(C.ntaudio_ma_backend_name(h.ptr))
}

// IsNull reports whether playback runs on miniaudio's timer-driven null
// backend, which plays nothing. The default backend list falls back to it on a
// machine with no audio library to load.
func (h *PlaybackHandle) IsNull() bool {
	return h == nil || h.ptr == nil || C.ntaudio_ma_is_null(h.ptr) != 0
}

func (h *PlaybackHandle) SampleRate() int {
	if h == nil || h.ptr == nil {
		return 0
	}
	return int(C.ntaudio_ma_sample_rate(h.ptr))
}

func (h *PlaybackHandle) PeriodFrames() int {
	if h == nil || h.ptr == nil {
		return 0
	}
	return int(C.ntaudio_ma_period_frames(h.ptr))
}

func (h *PlaybackHandle) OutputLatencyFrames() int {
	if h == nil || h.ptr == nil {
		return 0
	}
	return int(C.ntaudio_ma_output_latency_frames(h.ptr))
}

func (h *PlaybackHandle) Callbacks() uint64 {
	if h == nil || h.ptr == nil {
		return 0
	}
	return uint64(C.ntaudio_ma_callbacks(h.ptr))
}

func (h *PlaybackHandle) PlayedFrames() uint64 {
	if h == nil || h.ptr == nil {
		return 0
	}
	return uint64(C.ntaudio_ma_played_frames(h.ptr))
}

func (h *PlaybackHandle) MaxCallbackDuration() time.Duration {
	if h == nil || h.ptr == nil {
		return 0
	}
	return time.Duration(C.ntaudio_ma_max_cb_ns(h.ptr))
}

func (h *PlaybackHandle) TakeRouteDirty() bool {
	if h == nil || h.ptr == nil {
		return false
	}
	return C.ntaudio_ma_take_route_dirty(h.ptr) != 0
}

func (h *PlaybackHandle) TriggerRouteDirty() {
	if h != nil && h.ptr != nil {
		C.ntaudio_ma_trigger_route_dirty(h.ptr)
	}
}

/* ---------------- Capture ---------------- */

type CaptureDeviceInfo struct {
	ID          string
	Name        string
	IsDefault   bool
	MinChannels int
	MaxChannels int
}

func ListCaptureDevices(useNull bool) ([]CaptureDeviceInfo, error) {
	cNull := C.int(0)
	if useNull {
		cNull = 1
	}
	const maxDevs = 64
	var raw [maxDevs]C.ntaudio_ma_cap_dev_info
	n := int(C.ntaudio_ma_list_capture_devices(cNull, &raw[0], maxDevs))
	if n < 0 {
		return nil, ErrContextFailed
	}
	if n > maxDevs {
		n = maxDevs
	}
	out := make([]CaptureDeviceInfo, n)
	for i := 0; i < n; i++ {
		out[i] = CaptureDeviceInfo{
			ID:          C.GoString(&raw[i].id_hex[0]),
			Name:        C.GoString(&raw[i].name[0]),
			IsDefault:   raw[i].is_default != 0,
			MinChannels: int(raw[i].min_channels),
			MaxChannels: int(raw[i].max_channels),
		}
	}
	return out, nil
}

type CaptureHandle struct {
	ptr *C.ntaudio_ma_cap_handle
}

func OpenCapture(useNull bool, deviceID string, ring *cring.Ring, sampleRate, channels, periodFrames int, nullSynthHz float64) (*CaptureHandle, error) {
	cNull := C.int(0)
	if useNull {
		cNull = 1
	}
	var cDev *C.char
	if deviceID != "" {
		cDev = C.CString(deviceID)
		defer C.free(unsafe.Pointer(cDev))
	}
	var rawRing *C.ntaudio_ring
	if ring != nil && ring.Ptr() != nil {
		rawRing = (*C.ntaudio_ring)(ring.Ptr())
	}
	var errCode C.int
	ptr := C.ntaudio_ma_cap_open(
		cNull,
		cDev,
		rawRing,
		C.uint32_t(sampleRate),
		C.uint32_t(channels),
		C.uint32_t(periodFrames),
		C.double(nullSynthHz),
		&errCode,
	)
	if ptr == nil {
		return nil, mapCaptureErrCode(errCode, ErrInitFailed)
	}
	return &CaptureHandle{ptr: ptr}, nil
}

func (h *CaptureHandle) Start() error {
	if h == nil || h.ptr == nil {
		return ErrStartFailed
	}
	if rc := C.ntaudio_ma_cap_start(h.ptr); rc != 0 {
		return mapCaptureErrCode(rc, ErrStartFailed)
	}
	return nil
}

func ActiveCaptureHandles() int {
	return int(C.ntaudio_ma_active_capture_handles())
}

func (h *CaptureHandle) Close() {
	if h == nil || h.ptr == nil {
		return
	}
	C.ntaudio_ma_cap_close(h.ptr)
	h.ptr = nil
}

func (h *CaptureHandle) BackendName() string {
	if h == nil || h.ptr == nil {
		return ""
	}
	return C.GoString(C.ntaudio_ma_cap_backend_name(h.ptr))
}

func (h *CaptureHandle) DeviceName() string {
	if h == nil || h.ptr == nil {
		return ""
	}
	return C.GoString(C.ntaudio_ma_cap_device_name(h.ptr))
}

func (h *CaptureHandle) SampleRate() int {
	if h == nil || h.ptr == nil {
		return 0
	}
	return int(C.ntaudio_ma_cap_sample_rate(h.ptr))
}

func (h *CaptureHandle) Channels() int {
	if h == nil || h.ptr == nil {
		return 0
	}
	return int(C.ntaudio_ma_cap_channels(h.ptr))
}

func (h *CaptureHandle) PeriodFrames() int {
	if h == nil || h.ptr == nil {
		return 0
	}
	return int(C.ntaudio_ma_cap_period_frames(h.ptr))
}

func (h *CaptureHandle) Callbacks() uint64 {
	if h == nil || h.ptr == nil {
		return 0
	}
	return uint64(C.ntaudio_ma_cap_callbacks(h.ptr))
}

func (h *CaptureHandle) CapturedFrames() uint64 {
	if h == nil || h.ptr == nil {
		return 0
	}
	return uint64(C.ntaudio_ma_cap_captured_frames(h.ptr))
}

func (h *CaptureHandle) Levels() (peakL, peakR, rmsL, rmsR float32) {
	if h == nil || h.ptr == nil {
		return 0, 0, 0, 0
	}
	var pkL, pkR, rmL, rmR C.uint32_t
	C.ntaudio_ma_cap_levels(h.ptr, &pkL, &pkR, &rmL, &rmR)
	return math.Float32frombits(uint32(pkL)),
		math.Float32frombits(uint32(pkR)),
		math.Float32frombits(uint32(rmL)),
		math.Float32frombits(uint32(rmR))
}

func (h *CaptureHandle) TakeRouteDirty() bool {
	if h == nil || h.ptr == nil {
		return false
	}
	return C.ntaudio_ma_cap_take_route_dirty(h.ptr) != 0
}

func (h *CaptureHandle) TriggerRouteDirty() {
	if h != nil && h.ptr != nil {
		C.ntaudio_ma_cap_trigger_route_dirty(h.ptr)
	}
}
