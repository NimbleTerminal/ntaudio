// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

//go:build !(js && wasm)

package webmidi

import (
	"context"
	"errors"
	"testing"
	"time"

	"nimbleterminal.dev/ntaudio/midi"
)

func TestWebMIDIStubExportsAsyncAndSentinelOffWASM(t *testing.T) {
	if ErrSyncJSCallback == nil {
		t.Fatal("ErrSyncJSCallback must be non-nil on non-WASM builds")
	}

	if _, err := RequestAccess(context.Background(), nil, Options{SysEx: true}); !errors.Is(err, midi.ErrPortsUnavailable) {
		t.Fatalf("RequestAccess err = %v; want midi.ErrPortsUnavailable", err)
	}

	done := make(chan error, 1)
	RequestAccessAsync(context.Background(), nil, Options{}, func(drv *Driver, err error) {
		if drv != nil {
			t.Errorf("expected nil Driver on stub, got %v", drv)
		}
		done <- err
	})
	select {
	case err := <-done:
		if !errors.Is(err, midi.ErrPortsUnavailable) {
			t.Fatalf("RequestAccessAsync err = %v; want midi.ErrPortsUnavailable", err)
		}
	case <-time.After(time.Second):
		t.Fatal("RequestAccessAsync callback did not fire")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	doneCancel := make(chan error, 1)
	RequestAccessAsync(ctx, nil, Options{}, func(_ *Driver, err error) {
		doneCancel <- err
	})
	select {
	case err := <-doneCancel:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled RequestAccessAsync err = %v; want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("cancelled RequestAccessAsync callback did not fire")
	}
}
