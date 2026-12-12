// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

//go:build !js || !wasm

// Command ntaudio-wasm is the dedicated Web Worker WebAssembly entrypoint for
// browser playback (compiled with GOOS=js GOARCH=wasm).
package main

func main() {}
