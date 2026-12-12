<!-- Copyright (c) 2026 Neomantra Corp. -->
<!-- SPDX-License-Identifier: MIT -->

# `examples/piano-scene` — `visionOS` (`CompositorServices` + `ARKit`) Integration Guide

The shared Go 3D piano scene (`nimbleterminal.dev/ntaudio/examples/piano-scene/scene`) runs inside a native `visionOS` app (`xrsimulator` and physical `xros`) in **`.systemSpatialized`** mode:

1. **Go `bridge.go` hookup (minimal):**
   - Import `"nimbleterminal.dev/ntaudio/output/apple"` and `"nimbleterminal.dev/ntaudio/examples/piano-scene/scene"`.
   - Construct `scene.NewSession(scene.Config{Song: song, Font: font, ExternalSpatial: true})`.
   - Start `apple.Output` on `sess.Engine()` (dedicated pump goroutine — never on the scene loader queue).
   - Convert `sess.Coordinator().MetalEmitters()` (already in ENU-to-Metal `(X_east, Z_up, -Y_north)` coordinates) into `apple.EmitterState` and call `appleOut.PublishEmitters(...)`.
2. **Swift `CompositorServices` frame loop hookup:**
   - Start `NTAudioEngine(mode: .systemSpatialized, preferredSampleRate: 48_000)`.
   - Each 90 Hz `CompositorServices` frame (`renderFrame`), pass ARKit's predicted head pose (`deviceAnchor.originFromAnchorTransform`, premultiplied by `simd_inverse(modelToWorld)` when the city origin moves) to `audioEngine.updateListenerHeadPose(...)`, and step `sess.StepFrame(appleOut.Clock())` so the 88 3D piano keys depress on the exact frame each note reaches the wearer's ears (`< 11.11 ms`).
3. **LAN OSC control (`Info.plist`):**
   - Add `NSLocalNetworkUsageDescription` to `Info.plist` so external OSC controllers (`TouchOSC`, `Max`) on Wi-Fi can drive `/transport/*` and `/emitter/piano/gain`.
