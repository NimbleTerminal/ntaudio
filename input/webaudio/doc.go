// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

// Package webaudio implements opt-in browser microphone capture for Go js/wasm
// targets using navigator.mediaDevices.getUserMedia and an AudioWorkletProcessor.
//
// Privacy & Lifecycle Invariants:
//   - Playback-only WASM builds that import output/webaudio without importing
//     input/webaudio never call getUserMedia or trigger browser microphone prompts.
//   - ListDevices queries enumerateDevices() without opening hardware or prompting.
//   - Stream.Pause() and Stream.Close() stop all underlying MediaStreamTracks
//     immediately (track.stop()) and close the capture AudioContext so the
//     browser tab's microphone privacy indicator clears at once.
package webaudio
