# Working on ntaudio

Rules and architectural invariants for agents and humans changing this repository. To *use* `ntaudio`, read the package documentation (`go doc nimbleterminal.dev/ntaudio`) and the guide in [`docs/hugo/content/guide/`](./docs/hugo/content/guide/). To change it, read the guide's [Architecture and testing](./docs/hugo/content/guide/architecture-and-testing.md) page first.

## The shape to keep

- **Zero-allocation render path.** Inside `Render` and `RenderStream`, Layers 1–3 (`seq`, `inst`, `inst/sf2`, `source/pcm`, `source/mediabox`, `engine`, `engine/spatial`) must perform **zero heap allocations** (`0 B/op`, `0 allocs/op` enforced by `testing.AllocsPerRun`), zero mutex locks, zero channel operations, zero syscalls, and zero `unsafe`.
- **Go stays off the platform audio thread by default.** `output/internal/pump` renders ahead on a dedicated Go goroutine into lock-free SPSC rings (`internal/cring` in C memory for `miniaudio` and `apple`, `SharedArrayBuffer` with automatic `MessagePort` fallback for `webaudio`). Tiny non-Go callbacks copy frames, count underruns, and advance the master sample clock. `Config.Direct` on `output/miniaudio` remains an explicit desktop opt-in.
- **Pure domain boundaries.** Core packages (`ntaudio`, `midi`, `osc`, `seq`, `inst`, `source`, `input`, `engine`, `scene`) build with `CGO_ENABLED=0` across native targets and `GOOS=js GOARCH=wasm`, and never import an `output/*` or `input/*` backend, `booba`, `nt3d`, or `nebula`. Go `output/*` packages never import `input` or `input/*` capture packages, and playback-only apps never open capture hardware, trigger microphone permission prompts, or switch Apple `AVAudioSession` away from `.playback` unless capture is explicitly started (`TestCorePackagesDomainIsolationAndModuleConsistency`, `TestScenePackageNeverImportsOutputBackends`, and `TestCoreInputPackageNeverImportsBackendsOrUI` enforce backend isolation).
- **Minimal root `go.mod`.** The root module depends only on `github.com/sinshu/go-meltysynth`, `gitlab.com/gomidi/midi/v2`, and the MIT wire package `nimbleterminal.dev/ntmediabox/pkg/mediabox`. Never import root `nimbleterminal.dev/ntmediabox` or `nimbleterminal.dev/ntconfine` into `ntaudio`.
- **Separate `examples/demos` module.** Interactive Bubble Tea / `BoobaTerminal` demos live in `examples/demos/go.mod` with a local `replace` pointing at `../..`, keeping UI and browser terminal dependencies out of root `go.mod`. Keep both modules consistent.
- **One master sample clock.** The output backend's sample counter is the single master clock. Use `ClockSnapshot.AudibleFrame` / `Clock.AudibleNow()` (never raw `NowFrames`) for visual taps (`scene.SongTap`, `scene.LiveTapQueue`), UI transport readouts, and `pcm.Source.AudibleMediaTimeGen`. Use `ntaudio.ClampRate` for external user/OSC rate inputs and `ntaudio.StoredTransportRate` when reading `TransportSnapshot` or `TransportSegment` rates.
- **Untrusted inputs never panic and never exceed bounds.** `midi`, `inst/sf2`, `osc`, and `source/pcm` / `source/mediabox` treat files, network packets, and confined worker streams as hostile: validate sizes, RIFF chunks, sample loop indices, OSC patterns (linear-time, never `regexp`), and PCM chunk framing before allocating or rendering, and cap `source/pcm` gain at unity (`<= 1.0`). Every parser and wire codec has a fuzz target.

## Workflow

- `task ci` is the gate: `fmt-check`, `vet` (native and `js/wasm`), `CGO_ENABLED=0` unit tests, `-race` tests, `test-wasm` (Go `js/wasm` packages plus the Node `AudioWorklet` SAB / `MessagePort` / WebMIDI / OPFS / `@nimbleterminal/ntaudio` package-surface suite in `web/test/node_worker_test.mjs`), `test-demos` (`examples/demos` native + `js/wasm` vet and `-race` tests), and `build-apple-xcframework` (`macos`, `iphoneos`, `iphonesimulator`, `xros`, `xrsimulator` with `-trimpath`, `examples/ios-sample`, and `iphoneos`/`xros` Swift typechecks).
- When touching `examples/demos`, `web/`, `examples/piano-scene/web`, or `docs/hugo`, also run:
  ```sh
  task build-site
  task docs:clean
  ```
  (`task build-site` runs `web/test/verify_site_prefix.mjs` to ensure every gallery, demo, and `/docs/` route resolves under the `/ntaudio/` GitHub Pages prefix deployed by `.github/workflows/pages.yml`.)
- When touching `Package.swift`, `output/apple`, `input/apple`, `internal/carchivecheck`, or `apple/NTAudio`, keep root [`Package.swift`](./Package.swift) and [`apple/NTAudio/Package.swift`](./apple/NTAudio/Package.swift) synchronized and run:
  ```sh
  task build-apple-xcframework
  swift test --package-path apple/NTAudio
  task verify-swiftpm
  ```
- Run live-audio test suites (`task ci`, `swift test`, and `node web/test/browser_test.mjs`) sequentially on macOS rather than in parallel to avoid CoreAudio HAL callback contention.
- `task fuzz-smoke` runs every fuzz target briefly (`FuzzDecodeEvent`, `FuzzDecodeEventsInto`, `FuzzParseSMF`, `FuzzParseLiveMIDI`, `FuzzParseAndRenderSF2`, `FuzzParseOSC`, `FuzzMatchOSC`, `FuzzParseAndWriteWireAudio`, `FuzzPCMChunkFraming`). Keep seed inputs compact.
- **Releases (`vX.Y.Z`).** All release artifacts are built and attested in GitHub Actions (never uploaded from a local machine):
  1. Dispatch `.github/workflows/prepare-release.yml` (`gh workflow run prepare-release.yml -f version=vX.Y.Z`) on `main` to build and attest the 5-slice `NTAudioBridge.xcframework.zip` on GitHub's macOS runner, upload it as a checksum-keyed workflow artifact, and commit the stamped [`web/package.json`](./web/package.json) and `Package.swift` manifests to `main`.
  2. Pull, tag `vX.Y.Z` (used by both Go modules and SwiftPM), and push the tag (`git pull --ff-only && git tag vX.Y.Z && git push origin vX.Y.Z`); `.github/workflows/release.yml` verifies and fetches the attested CI `NTAudioBridge.xcframework.zip` artifact, builds CLI binaries (signing and notarizing the macOS one on Linux with [`scripts/sign-macos.sh`](./scripts/sign-macos.sh) and the organization's `MACOS_*` secrets, then checking it with [`scripts/verify-macos.sh`](./scripts/verify-macos.sh) on a Mac without secrets) and `nimbleterminal-ntaudio-<version>.tgz`, signs `refs/tags/vX.Y.Z` provenance attestations, and publishes the immutable GitHub Release with `SHA256SUMS`.
  3. Dispatch `.github/workflows/publish.yml` twice (`gh workflow run publish.yml -f tag=vX.Y.Z`): Run 1 verifies provenance and stages `@nimbleterminal/ntaudio` on `npmjs.com` (`npm stage publish --provenance` via OIDC Trusted Publishing with `--allow-stage-publish`); after maintainer 2FA approval on `npmjs.com`, Run 2 verifies SHA-512 integrity on `npmjs.com` and publishes the mirror to GitHub Packages.
- **Never commit binary SoundFonts.** Fetch SHA-256-verified open SoundFonts into git-ignored `testdata/soundfonts/` via `task fetch-soundfont` (compact CC0 upright, requires `7z`/`7zz`) or `go run ./tools/fetch-soundfont --font ydp --dir testdata/soundfonts` (pure-Go `.tar.bz2`). Tests that run in CI generate minimal in-memory SF2/SMF fixtures via `internal/testutil`.
- Build and test against published modules (`GOWORK=off` in archive builds). A local `go.work` is git-ignored and only for trying sibling checkouts; nothing committed may depend on it.

## Conventions

- Every Go, C, Swift, and JS/TS source file starts with:
  ```go
  // Copyright (c) 2026 Neomantra Corp.
  // SPDX-License-Identifier: MIT
  ```
- Keep [README.md](./README.md), [web/README.md](./web/README.md), [THIRD_PARTY_NOTICES.md](./THIRD_PARTY_NOTICES.md), and the Hugo guide in [`docs/hugo/content/guide/`](./docs/hugo/content/guide/) aligned with public API, dependency, and behavior changes.
