// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

//go:build darwin && !ios && cgo

package miniaudio

/*
#cgo CFLAGS: -x objective-c -fobjc-arc
#cgo LDFLAGS: -framework AVFoundation -framework Foundation

#import <AVFoundation/AVFoundation.h>
#import <Foundation/Foundation.h>

extern void ntaudioGoMacMicPermCallback(uintptr_t reqID, int granted);

static int ntaudio_mac_mic_auth_status(void) {
    AVAuthorizationStatus st = [AVCaptureDevice authorizationStatusForMediaType:AVMediaTypeAudio];
    return (int)st;
}

static void ntaudio_mac_mic_request_access(uintptr_t reqID) {
    [AVCaptureDevice requestAccessForMediaType:AVMediaTypeAudio completionHandler:^(BOOL granted) {
        ntaudioGoMacMicPermCallback(reqID, granted ? 1 : 0);
    }];
}
*/
import "C"

import (
	"context"
	"sync"
	"sync/atomic"

	"nimbleterminal.dev/ntaudio/input"
)

var (
	macPermSeq atomic.Uintptr
	macPermMu  sync.Mutex
	macPermMap = make(map[uintptr]chan bool)
)

//export ntaudioGoMacMicPermCallback
func ntaudioGoMacMicPermCallback(reqID C.uintptr_t, granted C.int) {
	id := uintptr(reqID)
	macPermMu.Lock()
	ch, ok := macPermMap[id]
	if ok {
		delete(macPermMap, id)
	}
	macPermMu.Unlock()
	if ok {
		ch <- (granted != 0)
	}
}

// platformCheckMicPermission verifies macOS TCC microphone authorization so
// denied or restricted access returns input.ErrPermissionDenied instead of
// CoreAudio HAL's silent all-zero fallback stream.
func platformCheckMicPermission(ctx context.Context) error {
	// AVAuthorizationStatus:
	//   0 = NotDetermined, 1 = Restricted, 2 = Denied, 3 = Authorized
	switch int(C.ntaudio_mac_mic_auth_status()) {
	case 3:
		return nil
	case 1, 2:
		return input.ErrPermissionDenied
	default:
		ch := make(chan bool, 1)
		id := macPermSeq.Add(1)
		macPermMu.Lock()
		macPermMap[id] = ch
		macPermMu.Unlock()

		C.ntaudio_mac_mic_request_access(C.uintptr_t(id))

		if ctx == nil {
			if <-ch {
				return nil
			}
			return input.ErrPermissionDenied
		}
		select {
		case <-ctx.Done():
			macPermMu.Lock()
			delete(macPermMap, id)
			macPermMu.Unlock()
			return ctx.Err()
		case granted := <-ch:
			if !granted {
				return input.ErrPermissionDenied
			}
			return nil
		}
	}
}
