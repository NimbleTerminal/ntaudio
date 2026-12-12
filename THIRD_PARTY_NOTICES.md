<!-- Copyright (c) 2026 Neomantra Corp. -->
<!-- SPDX-License-Identifier: MIT -->

# Third-Party Notices

`ntaudio` incorporates or fetches the following third-party software and sample libraries.

---

## 1. Go Dependencies

### `github.com/sinshu/go-meltysynth`
- **Version:** `v0.0.0-20230205031334-05d311382fc4`
- **License:** MIT License
- **Copyright:** Copyright (c) 2021 Nobuaki Tanaka
- **Usage:** Wrapped behind `nimbleterminal.dev/ntaudio/inst/sf2` with pre-parse RIFF and sample-loop bounds validation. Unmodified upstream module.

```text
MIT License

Copyright (c) 2021 Nobuaki Tanaka

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.
```

---

### `gitlab.com/gomidi/midi/v2`
- **Version:** `v2.3.24`
- **License:** MIT License
- **Copyright:** Copyright (c) 2017 Marc Rene Arns
- **Usage:** `smf` package wrapped behind `nimbleterminal.dev/ntaudio/midi` for Standard MIDI File parsing; `drivers/rtmididrv` optionally linked behind the `ntaudio_rtmidi` build tag in `midi/rtmidi`.

```text
MIT License

Copyright (c) 2017 Marc Rene Arns

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.
```

---

### `nimbleterminal.dev/ntmediabox/pkg/mediabox` (`source/mediabox` only)
- **Version:** `v0.2.0`
- **License:** MIT License
- **Copyright:** Copyright (c) 2026 Neomantra Corp.
- **Usage:** Wire protocol and `AudioSink`/`AudioClock` interfaces imported solely by `source/mediabox`. `ntaudio` never imports root `nimbleterminal.dev/ntmediabox` or `nimbleterminal.dev/ntconfine`.

---

## 2. Vendored C Headers (`internal/miniaudioc`)

### `miniaudio` (`mackron/miniaudio`)
- **Version:** `v0.11.26` (`2026-10-31`, SHA-256 `6b376c7fbb1352ba1e0e432ab66069b335ea9405e45cb6c30b97ef0f3c9c3e0e`)
- **License:** Dual-licensed under Public Domain (Unlicense) or MIT No Attribution (`MIT-0`), chosen as MIT-0 / Public Domain.
- **Author:** David Reid (`mackron@gmail.com`)
- **Usage:** Device I/O only (`internal/miniaudioc`, shared by `output/miniaudio` and `input/miniaudio`), compiled with `MA_NO_DECODING`, `MA_NO_ENCODING`, `MA_NO_ENGINE`, `MA_NO_NODE_GRAPH`, `MA_NO_RESOURCE_MANAGER`, and `MA_NO_GENERATION`.

---

## 3. SoundFont Sample Libraries (Fetched via `tools/fetch-soundfont`, Not Committed)

### FreePats Upright Piano KW (`UprightPianoKW-small-20190703.sf2` & `UprightPianoKW-20220221.sf2`)
- **Source:** FreePats Project (`https://freepats.zenvoid.org/Piano/acoustic-grand-piano.html`)
- **Authors:** Recorded by Gonzalo (`2019`), edited and packaged by Roberto Gordo Saez (`FreePats`)
- **License:** **Creative Commons CC0 1.0 Universal (Public Domain Dedication)**
- **Checksums (`.sf2`):**
  - `UprightPianoKW-small-20190703.sf2`: `cf2a98eb38a32c4954b4b6e2caae4112d62dd8e892eceefdd7942b0e7d01ac2f`
  - `UprightPianoKW-20220221.sf2`: `d9f5157720963671906727ca2e12b3293fd822c831bb0de477dd1c5f3ad37108`

### Salamander Grand Piano V3 (`SalamanderGrandPiano-SF2-V3+20200602`)
- **Original Samples:** Recorded from a Yamaha C5 grand piano by **Alexander Holm** (`https://github.com/sfzinstruments/SalamanderGrandPiano`)
- **SF2 Conversion:** Roberto Gordo Saez (FreePats Project)
- **License & Attribution:** Distributed under **Creative Commons Attribution 3.0 Unported (`CC-BY-3.0`)**. Attribute **Alexander Holm** (Salamander Grand Piano V3) and **Roberto Gordo Saez** (SF2 conversion) whenever bundling or publishing renders/applications that ship Salamander Grand Piano V3.
- **Archive SHA-256 (`.tar.xz`):** `15edb061d7ba60d58332f72dba8f8ce40988048cc703f935e6320f37d650e213`

### YDP Grand Piano (`YDP-GrandPiano-20160804.sf2`)
- **Author:** Roberto Gordo Saez (recorded from a digital grand piano)
- **License & Attribution:** **Creative Commons Attribution 3.0 Unported (`CC-BY-3.0`)**.
- **Checksums:**
  - `YDP-GrandPiano-SF2-20160804.tar.bz2`: `d243dc3e182a60df2a16e92828c1821cf3eb5748b45e2e2bdcfa9cf7af056026`
  - `YDP-GrandPiano-20160804.sf2`: `8757076aecf80abdad1e8f8f6168370399b06f94481796986e6e75ceca09ad21`
