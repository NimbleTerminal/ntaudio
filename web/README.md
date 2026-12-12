# @nimbleterminal/ntaudio — Real-time SoundFont synthesis, MIDI/OSC sequencing & 3D spatial audio for the browser

[![Live Demos](https://img.shields.io/badge/Live%20Demos-E24F36)](https://nimbleterminal.github.io/ntaudio/)
[![User Guide](https://img.shields.io/badge/User%20Guide-6B2DAD)](https://nimbleterminal.github.io/ntaudio/docs/)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](https://github.com/NimbleTerminal/ntaudio/blob/main/LICENSE)

TypeScript / ESM browser package hosting [`nimbleterminal.dev/ntaudio`](https://github.com/NimbleTerminal/ntaudio)'s zero-allocation WebAssembly synthesis and mixing engine in a dedicated **Web Worker** feeding an **`AudioWorkletProcessor`**.

- **Two automatic browser transports:** Streams lock-free over `SharedArrayBuffer` + `Atomics` (`60 ms` initial render-ahead) when `Cross-Origin-Opener-Policy: same-origin` and `Cross-Origin-Embedder-Policy: require-corp` headers are present, and falls back automatically to a transferred `MessagePort` (`100 ms` initial render-ahead) on static hosts such as GitHub Pages.
- **SoundFont 2 synthesis & SMF sequencing:** Bounded `.sf2` and `.mid` parsing, OPFS / Cache API asset caching with download progress callbacks, Sustain (`CC64`), Sostenuto chord latching (`CC66`), Soft / Una Corda (`CC67`), controller/pedal chase on seek, and loop-start chase snapshots.
- **3D spatial mixing & visual key sync:** Right-handed ENU world-space emitters and listener orientation with audible-frame (`Clock.AudibleNow()`) visual synchronization.
- **Opt-in microphone, Web MIDI & WebSocket OSC:** Zero-prompt startup; `enableMicrophone()` captures live audio with immediate track/indicator teardown on `pause()` and `close()`, `enableWebMidi()` routes hardware MIDI controllers into the Worker, and `connectOsc()` connects to RFC 6455 WebSocket OSC bridges.

**[Try the live demos →](https://nimbleterminal.github.io/ntaudio/)** · **[Web Worker Player ↗](https://nimbleterminal.github.io/ntaudio/player/)** · **[3D Spatial Piano ↗](https://nimbleterminal.github.io/ntaudio/piano/)** · **[User Guide →](https://nimbleterminal.github.io/ntaudio/docs/)**

## Installation

```bash
npm install @nimbleterminal/ntaudio
```

The same `@nimbleterminal/ntaudio` package is mirrored on GitHub Packages. GitHub's npm registry requires a token with `read:packages` even for public packages:

```ini
# .npmrc
@nimbleterminal:registry=https://npm.pkg.github.com
//npm.pkg.github.com/:_authToken=${GITHUB_TOKEN}
```

Each GitHub Release carries `nimbleterminal-ntaudio-<version>.tgz`, `SHA256SUMS`, and a [build provenance attestation](https://docs.github.com/en/actions/security-for-github-actions/using-artifact-attestations) signed by `.github/workflows/release.yml`:

```bash
gh attestation verify nimbleterminal-ntaudio-<version>.tgz \
  --repo NimbleTerminal/ntaudio \
  --signer-workflow NimbleTerminal/ntaudio/.github/workflows/release.yml \
  --source-ref refs/tags/v<version>
```

All companion runtime files (`index.js`, `index.d.ts`, `ntaudio-worker.js`, `ntaudio-worklet.js`, `ntaudio.wasm`, and `wasm_exec.js`) are bundled inside `dist/` and resolved automatically via `import.meta.url` (or overridden explicitly via `CreateNtAudioOptions`).

## Quickstart

```ts
import { createNtAudio } from "@nimbleterminal/ntaudio";

const audio = await createNtAudio({
  soundfontUrl: "/assets/piano.sf2",
  onProgress: ({ loaded, total, cached }) => {
    console.log(cached ? "Cached SF2" : `Loading SF2: ${loaded}/${total}`);
  },
});

const song = await audio.loadMidi("/assets/piece.mid", { trimSilence: true });
console.log(`Loaded ${song.noteCount} notes (${song.durationSec.toFixed(2)}s), transport=${audio.mode}`);

// Resume AudioContext inside a user gesture (click / keydown / pointerdown):
document.getElementById("play")!.addEventListener("click", async () => {
  await audio.resume();
  await audio.play();
});
```

### Live notes, spatial pose & microphone capture

```ts
// Trigger live MIDI notes & pedals:
audio.noteOn(60, 100);
audio.noteOff(60);

// Opt-in live microphone capture with immediate indicator release on pause():
const mic = await audio.enableMicrophone({
  echoCancellation: false,
  monitorGain: 0.0, // default 0.0 avoids speaker feedback; raise when wearing headphones
});
await mic.pause();  // stops MediaStreamTracks immediately (browser mic indicator turns off)
await mic.resume();
await mic.close();

// Clean teardown:
await audio.dispose();
```

## License

[MIT](https://github.com/NimbleTerminal/ntaudio/blob/main/LICENSE) — Copyright (c) 2026 Neomantra Corp.
