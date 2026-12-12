---
title: "Microphone capture"
weight: 75
---

# Microphone capture

`ntaudio` provides opt-in, cross-surface audio capture through the pure-Go `input` package (`nimbleterminal.dev/ntaudio/input`) and leaf platform subpackages (`input/miniaudio`, `input/webaudio`, and `input/apple`).

## Privacy & session isolation

1. **Opt-in leaf subpackages:** Go `output/*` packages (`output/miniaudio`, `output/webaudio`, `output/apple`, `output/offline`) never import `input` or `input/*`. While `internal/miniaudioc` and `NTAudioBridge.xcframework` compile shared playback/capture C bridges once so full-duplex apps avoid duplicate symbols, playback-only sessions never open capture hardware, never prompt for OS or browser microphone permissions, and never switch Apple's `AVAudioSession` away from `.playback` (preserving stereo Bluetooth A2DP output).
2. **Non-intrusive enumeration:** `ListDevices` enumerates capture hardware without opening streams or triggering permission dialogs.
3. **Immediate privacy indicator release:** Calling `Stream.Pause()` or `Stream.Close()` immediately uninitializes the underlying OS capture handle (`input/miniaudio`), stops every browser `MediaStreamTrack` (`input/webaudio`), or stops `AVAudioInputNode` and restores `.playback` (`NTAudioMicrophone`), turning off OS menu-bar, taskbar, and browser-tab microphone indicators right away.
4. **Zero-prompt synthetic source:** `input.OpenSynthetic(cfg, input.SynthVoiceFormant)` provides a wall-clock-paced formant voice or `440 Hz` reference tone for demos, simulators, and headless CI without touching hardware.

## Capture backends

| Backend | Surface | Threading model | Notes |
| --- | --- | --- | --- |
| `input/miniaudio` | macOS, Linux, Windows | Pure-C `ma_device_type_capture` callback → C SPSC `ntaudio_ring` | Shares `internal/miniaudioc` with `output/miniaudio` (compiled once, zero Go on capture thread) |
| `input/webaudio` | Browser (`GOOS=js GOARCH=wasm`) | `getUserMedia` → `AudioWorkletProcessor` → Go ring | Maps `NotAllowedError` → `ErrPermissionDenied`, `NotFoundError` → `ErrNoDevice`, HTTP → `ErrInsecureContext` |
| `input/apple` + `NTAudioMicrophone` | `visionOS`, `iOS`, `macOS` | `AVAudioInputNode` tap → pure-C `ntaudio_capture_write_planar_f32` | Coordinates `.playAndRecord` / `.playback` via shared `NTAudioSessionCoordinator` and C host callbacks; requires `NSMicrophoneUsageDescription` in `Info.plist` (verify real route/interruption transitions on physical `iOS`/`visionOS` hardware) |
| `input.OpenSynthetic` | Any (`CGO_ENABLED=0`) | Monotonic wall-clock generator | `SynthVoiceFormant` or `SynthSine440` |

## Bridging capture into `engine.Engine` (`PipeToPCM`)

`input.PipeToPCM(stream, pcmSource)` drains `Stream.ReadFloat32` on a lightweight control goroutine into a `*pcm.Source`, handling mono↔stereo adaptation, 4-point cubic Hermite sample-rate conversion when capture hardware negotiates a different rate than the `pcm.Source` (for example `8 kHz–192 kHz` into `48 kHz`), discontinuity flushes across `Pause` / `Resume` or device route changes, and bounded PI micro-resampling (`<= 2500 ppm`) so separate capture and playback hardware clocks never drift or click—while keeping `Engine.Render` at **`0 B/op`, `0 allocs/op`**:

```go
capStream, err := miniaudio.Open(ctx, input.Config{
	SampleRate: ntaudio.SampleRate,
	Channels:   1,
})
if err != nil {
	// Fall back to synthetic formant if permission was denied or no mic is attached:
	capStream, err = input.OpenSynthetic(input.Config{}, input.SynthVoiceFormant)
}
defer capStream.Close()

pcmSrc, _ := pcm.New(pcm.Config{
	SampleRate:   capStream.SampleRate(),
	Channels:     capStream.Channels(),
	EngineRate:   ntaudio.SampleRate,
	JitterBuffer: 25 * time.Millisecond,
})
defer pcmSrc.Close()

pipe, _ := input.PipeToPCM(capStream, pcmSrc)
defer pipe.Close()

gb := engine.NewGraphBuilder(engine.DefaultMaxBlockFrames)
gb.AddEmitter(10, 1, engine.NewPCMSourceNode(1, pcmSrc), 0, spatial.DefaultEmitterParams(), nil)
eng.SwapGraph(gb.Build())
```

## Browser TypeScript ESM (`enableMicrophone`)

When hosting `cmd/ntaudio-wasm` via `@nimbleterminal/ntaudio` (`createNtAudio`), opt into microphone capture and monitoring from a user gesture:

```ts
const mic = await audio.enableMicrophone({
  echoCancellation: false,
  monitorGain: 0.0, // default 0.0 prevents speaker feedback; raise when wearing headphones
});

const status = await audio.getStatus();
console.log(status.micPeak, status.micRMS);

await mic.pause();  // stops MediaStreamTracks immediately (browser mic indicator off)
await mic.resume(); // re-acquires microphone
await mic.close();
```

## CLI recording & level metering (`ntaudio mic`)

```sh
# List available capture devices without opening hardware:
./dist/ntaudio mic --list

# Show live terminal Peak/RMS dBFS meter and record 5 seconds to 16-bit WAV:
./dist/ntaudio mic -o take.wav --duration 5s
```
