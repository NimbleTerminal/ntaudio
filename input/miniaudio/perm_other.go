// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

//go:build (linux || windows) && cgo

package miniaudio

import "context"

func platformCheckMicPermission(_ context.Context) error {
	return nil
}
