// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

// Package apple implements the Go capture ring and C ABI bridge for Apple
// platforms (visionOS, iOS, and macOS), paired with Swift's NTAudioMicrophone
// in apple/NTAudio.
//
// Threading & Session Isolation Invariants:
//   - Playback-only apps importing output/apple without input/apple never
//     switch AVAudioSession away from .playback or trigger TCC microphone
//     permission prompts.
//   - Realtime AVAudioInputNode tap callbacks write into a C-allocated SPSC
//     ntaudio_ring via pure-C ntaudio_capture_write_planar_f32 /
//     ntaudio_capture_write_f32 without ever entering the Go runtime.
//   - Pause() and Close() drain in-flight C writers before resetting or freeing
//     ring memory and notify optional Swift platform hooks so AVAudioEngine
//     stops capturing and clears the system microphone indicator immediately.
package apple
