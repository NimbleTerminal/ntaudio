// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

// Deterministic in-process test of hand-written ntaudio-worklet.js + Go WASM
// worker module in BOTH SharedArrayBuffer ("sab") and MessagePort ("messageport")
// modes, plus background-tab visibility suspend/resume recovery. Runs inside
// the network-isolated sandbox with zero external npm dependencies.

import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { stripTypeScriptTypes } from "node:module";
import { MessageChannel } from "node:worker_threads";
import { dirname, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import vm from "node:vm";

const testDir = dirname(fileURLToPath(import.meta.url));
const repoRoot = resolve(testDir, "../..");

// Minimal AudioWorkletGlobalScope polyfill to execute the exact ntaudio-worklet.js processor class:
let RegisteredProcessor = null;
globalThis.AudioWorkletProcessor = class {
  constructor() {
    const ch = new MessageChannel();
    this.port = ch.port1;
    this._hostPort = ch.port2;
  }
};
globalThis.registerProcessor = (_name, cls) => {
  RegisteredProcessor = cls;
};

await import("../src/ntaudio-worklet.js");
assert.ok(RegisteredProcessor, "ntaudio-worklet.js must call registerProcessor");

// Boot Go WASM runtime once:
const wasmExecCode = readFileSync(resolve(repoRoot, "dist/wasm/wasm_exec.js"), "utf8");
(0, eval)(wasmExecCode);

async function bootWasmInstance() {
  const go = new globalThis.Go();
  const ready = new Promise((res) => {
    globalThis.__ntaudioOnWasmReady = (api) => res(api);
  });
  const wasmBytes = readFileSync(resolve(repoRoot, "dist/wasm/ntaudio.wasm"));
  const { instance } = await WebAssembly.instantiate(wasmBytes, go.importObject);
  go.run(instance);
  return await ready;
}

const wasmApi = await bootWasmInstance();

async function runModeTest(mode) {
  const capFrames = 16384;
  let controlSAB = null;
  let sampleSAB = null;
  let workerMsgCh = null;

  if (mode === "sab") {
    controlSAB = new SharedArrayBuffer(16);
    sampleSAB = new SharedArrayBuffer(capFrames * 2 * 4);
  } else {
    workerMsgCh = new MessageChannel();
  }

  const proc = new RegisteredProcessor({
    processorOptions: {
      mode,
      capacityFrames: capFrames,
      controlSAB,
      sampleSAB,
    },
  });

  const initOpts = {
    mode,
    sampleRate: 48000,
    initialState: "running",
    outputLatencySec: 128 / 48000,
    capacityFrames: capFrames,
    onRequestState: () => {},
  };

  if (mode === "sab") {
    initOpts.controlInt32 = new Int32Array(controlSAB);
    initOpts.sampleBytes = new Uint8Array(sampleSAB);
  } else {
    proc._hostPort.postMessage({ t: "attach-worker-port", port: workerMsgCh.port1 }, [workerMsgCh.port1]);
    workerMsgCh.port2.on("message", (d) => {
      if (d && d.t === "clk") {
        wasmApi.reportWorkletClock(d.r, d.u);
      }
    });
    initOpts.postChunk = (ab, frames) => {
      workerMsgCh.port2.postMessage({ t: "chunk", buf: ab, frames }, [ab]);
    };
  }

  const initRes = wasmApi.init(initOpts);
  assert.equal(initRes.ok, true, `init(${mode}) failed: ${initRes.error}`);

  const demoInfo = wasmApi.loadBuiltinDemo();
  assert.equal(demoInfo.ok, true);
  assert.ok(demoInfo.noteCount > 0, "expected notes in builtin demo");
  wasmApi.play();

  // Give async MessagePort deliveries + Go pump ticker a moment to prefill:
  await new Promise((r) => setTimeout(r, 30));

  // Enable worklet tap and pump 120 quanta (15,360 frames = 320 ms) at real-time pace:
  proc._hostPort.postMessage({ t: "tap-start", maxFrames: 16000 });
  await new Promise((r) => setTimeout(r, 10));

  const outL = new Float32Array(128);
  const outR = new Float32Array(128);
  for (let q = 0; q < 120; q++) {
    proc.process([], [[outL, outR]]);
    if (q % 4 === 0) {
      await new Promise((r) => setTimeout(r, 8));
    }
  }

  const tapData = await new Promise((resolve) => {
    proc._hostPort.on("message", function onMsg(d) {
      if (d && d.t === "tap-data") {
        proc._hostPort.off("message", onMsg);
        resolve(d);
      }
    });
    proc._hostPort.postMessage({ t: "tap-read" });
  });

  assert.equal(tapData.frames, 120 * 128);
  assert.equal(tapData.underruns, 0, `${mode}: expected 0 worklet underruns, got ${tapData.underruns}`);

  let maxAbs = 0;
  for (let i = 0; i < tapData.left.length; i++) {
    const a = Math.abs(tapData.left[i]);
    if (a > maxAbs) maxAbs = a;
  }
  assert.ok(maxAbs > 0.01, `${mode}: expected non-silent piano audio, peak=${maxAbs}`);

  // Test background tab visibility suspend -> resume recovery:
  wasmApi.notifyVisibility(true);
  const stHidden = wasmApi.status();
  assert.equal(stHidden.state, "suspended");
  assert.equal(stHidden.playing, false);

  wasmApi.notifyVisibility(false);
  await new Promise((r) => setTimeout(r, 20));
  const stResumed = wasmApi.status();
  assert.equal(stResumed.state, "running");
  assert.equal(stResumed.playing, true);

  wasmApi.stopEngine();
  if (workerMsgCh) {
    workerMsgCh.port1.close();
    workerMsgCh.port2.close();
  }
  proc.port.close();
  proc._hostPort.close();
  console.log(`PASS webaudio worklet+wasm ${mode}: frames=${tapData.frames} peak=${maxAbs.toFixed(4)} underruns=${tapData.underruns}`);
}

await runModeTest("sab");
await runModeTest("messageport");

// Verify Finding 7 regression: loading a new MIDI file while notes + sustain pedal
// (CC64=127) are actively held releases all notes & pedals cleanly without stuck audio:
{
  const controlSAB = new SharedArrayBuffer(16);
  const sampleSAB = new SharedArrayBuffer(16384 * 2 * 4);
  const proc = new RegisteredProcessor({
    processorOptions: { mode: "sab", capacityFrames: 16384, controlSAB, sampleSAB },
  });
  assert.equal(
    wasmApi.init({
      mode: "sab",
      sampleRate: 48000,
      initialState: "running",
      outputLatencySec: 128 / 48000,
      capacityFrames: 16384,
      controlInt32: new Int32Array(controlSAB),
      sampleBytes: new Uint8Array(sampleSAB),
      onRequestState: () => {},
    }).ok,
    true
  );
  wasmApi.loadBuiltinDemo(); // installs builtin piano SoundFont

  // SMF 1: CC64=127 (sustain on) + NoteOn C4 vel=120 at t=0, end of track at delta=9600 (5s), NO NoteOff!
  const sustainedMidi = new Uint8Array([
    0x4d, 0x54, 0x68, 0x64, 0x00, 0x00, 0x00, 0x06, 0x00, 0x00, 0x00, 0x01, 0x01, 0xe0,
    0x4d, 0x54, 0x72, 0x6b, 0x00, 0x00, 0x00, 0x0d,
    0x00, 0xb0, 0x40, 0x7f, // CC64 = 127
    0x00, 0x90, 0x3c, 0x78, // NoteOn 60 vel 120
    0xcb, 0x00, 0xff, 0x2f, 0x00, // delta 9600 ticks, EndOfTrack
  ]);
  // SMF 2: completely empty/silent SMF:
  const silentMidi = new Uint8Array([
    0x4d, 0x54, 0x68, 0x64, 0x00, 0x00, 0x00, 0x06, 0x00, 0x00, 0x00, 0x01, 0x01, 0xe0,
    0x4d, 0x54, 0x72, 0x6b, 0x00, 0x00, 0x00, 0x04,
    0x00, 0xff, 0x2f, 0x00,
  ]);

  assert.equal(wasmApi.loadMIDI(sustainedMidi, false).ok, true);
  wasmApi.play();
  await new Promise((r) => setTimeout(r, 25));

  const outL = new Float32Array(128);
  const outR = new Float32Array(128);
  let ringingPeak = 0;
  for (let q = 0; q < 50; q++) {
    proc.process([], [[outL, outR]]);
    for (let i = 0; i < 128; i++) {
      const a = Math.abs(outL[i]);
      if (a > ringingPeak) ringingPeak = a;
    }
    if (q % 4 === 0) await new Promise((r) => setTimeout(r, 6));
  }
  assert.ok(ringingPeak > 0.01, `expected sustained note to ring before MIDI swap, got ${ringingPeak}`);

  // Hot-swap to silentMidi WITHOUT calling stop(): old note + sustain pedal MUST release!
  assert.equal(wasmApi.loadMIDI(silentMidi, false).ok, true);
  await new Promise((r) => setTimeout(r, 25));

  let tailPeak = 0;
  for (let q = 0; q < 500; q++) {
    proc.process([], [[outL, outR]]);
    if (q >= 480) {
      for (let i = 0; i < 128; i++) {
        const a = Math.max(Math.abs(outL[i]), Math.abs(outR[i]));
        if (a > tailPeak) tailPeak = a;
      }
    }
    if (q % 5 === 0) await new Promise((r) => setTimeout(r, 6));
  }
  assert.ok(tailPeak < 1e-4, `expected old sustained note & pedal to release after loadMIDI swap, got tailPeak=${tailPeak}`);
  wasmApi.stopEngine();
  proc.port.close();
  proc._hostPort.close();
  console.log(`PASS webaudio loadMIDI hot-swap releases held notes & sustain pedal: tailPeak=${tailPeak.toExponential(2)}`);
}

// Verify Finding 4 regression: OSC control continues working across WASM scene switches
// (standalone -> enablePianoScene -> loadBuiltinDemo):
{
  function encodeOscEmpty(addr) {
    const raw = new TextEncoder().encode(addr);
    const padA = 4 - (raw.length % 4);
    const out = new Uint8Array(raw.length + padA + 4);
    out.set(raw, 0);
    out[raw.length + padA] = 0x2c; // ','
    return out;
  }

  const controlSAB = new SharedArrayBuffer(16);
  const sampleSAB = new SharedArrayBuffer(16384 * 2 * 4);
  const proc = new RegisteredProcessor({
    processorOptions: { mode: "sab", capacityFrames: 16384, controlSAB, sampleSAB },
  });
  assert.equal(
    wasmApi.init({
      mode: "sab",
      sampleRate: 48000,
      initialState: "running",
      outputLatencySec: 128 / 48000,
      capacityFrames: 16384,
      controlInt32: new Int32Array(controlSAB),
      sampleBytes: new Uint8Array(sampleSAB),
      onRequestState: () => {},
    }).ok,
    true
  );

  const outL = new Float32Array(128);
  const outR = new Float32Array(128);
  const pumpSome = async () => {
    await new Promise((r) => setTimeout(r, 12));
    for (let i = 0; i < 20; i++) proc.process([], [[outL, outR]]);
    await new Promise((r) => setTimeout(r, 12));
    for (let i = 0; i < 20; i++) proc.process([], [[outL, outR]]);
    await new Promise((r) => setTimeout(r, 12));
  };

  // 1. Standalone player:
  wasmApi.loadBuiltinDemo();
  assert.equal(wasmApi.status().playing, false);
  assert.equal(wasmApi.injectOscBytes(encodeOscEmpty("/transport/play")), true);
  await pumpSome();
  assert.equal(wasmApi.status().playing, true, "expected /transport/play OSC to start standalone player");

  // 2. Switch to 3D Piano Scene:
  assert.equal(wasmApi.enablePianoScene().ok, true);
  assert.equal(wasmApi.injectOscBytes(encodeOscEmpty("/transport/play")), true);
  await pumpSome();
  assert.equal(wasmApi.stepPianoScene(0, 2.8, 0).playing, true, "expected /transport/play OSC to drive pianoScene");

  // 3. Switch back to Standalone Demo — OSC /transport/play MUST still drive standalone!
  wasmApi.loadBuiltinDemo();
  assert.equal(wasmApi.status().playing, false);
  assert.equal(wasmApi.injectOscBytes(encodeOscEmpty("/transport/play")), true);
  await pumpSome();
  assert.equal(wasmApi.status().playing, true, "Finding 4: OSC control broke after switching away from pianoScene!");
  assert.equal(wasmApi.injectOscBytes(encodeOscEmpty("/transport/stop")), true);
  await pumpSome();
  assert.equal(wasmApi.status().playing, false, "Finding 4: OSC /transport/stop ignored after scene switch!");

  wasmApi.stopEngine();
  proc.port.close();
  proc._hostPort.close();
  console.log("PASS webaudio OSC control survives standalone <-> pianoScene switches");
}

// Verify OPFS fallback cache is populated and hit when Cache API exists but throws:
{
  const { fetchWithCacheAndProgress } = await import("../dist/index.js");
  const opfsFiles = new Map();
  const prevCaches = globalThis.caches;
  const prevNav = globalThis.navigator;
  const prevFetch = globalThis.fetch;
  let fetchCount = 0;

  try {
    globalThis.caches = {
      open: async () => {
        throw new Error("SecurityError: Cache API blocked in restricted context");
      },
    };
    Object.defineProperty(globalThis, "navigator", {
      configurable: true,
      value: {
        storage: {
          getDirectory: async () => ({
            getFileHandle: async (name, opts) => {
              if (!opfsFiles.has(name)) {
                if (!opts?.create) throw new Error("NotFoundError");
                opfsFiles.set(name, new Uint8Array(0));
              }
              return {
                getFile: async () => {
                  const b = opfsFiles.get(name);
                  return { size: b.byteLength, arrayBuffer: async () => b.buffer.slice(b.byteOffset, b.byteOffset + b.byteLength) };
                },
                createWritable: async () => {
                  let pending = new Uint8Array(0);
                  return {
                    write: async (chunk) => { pending = new Uint8Array(chunk); },
                    close: async () => { opfsFiles.set(name, pending); },
                  };
                },
              };
            },
          }),
        },
      },
    });
    globalThis.fetch = async () => {
      fetchCount++;
      const payload = new Uint8Array([1, 2, 3, 4, 5, 6, 7, 8]);
      return new Response(payload, { status: 200, headers: { "Content-Length": "8" } });
    };

    let lastCachedFlag = null;
    const b1 = await fetchWithCacheAndProgress("http://localhost/test.sf2", "ntaudio-sf2", (p) => { lastCachedFlag = p.cached; });
    assert.equal(b1.byteLength, 8);
    assert.equal(fetchCount, 1);
    assert.equal(lastCachedFlag, false);

    // Second fetch MUST hit OPFS without calling fetch() again:
    const b2 = await fetchWithCacheAndProgress("http://localhost/test.sf2", "ntaudio-sf2", (p) => { lastCachedFlag = p.cached; });
    assert.equal(b2.byteLength, 8);
    assert.equal(fetchCount, 1, "expected OPFS fallback cache hit when Cache API throws");
    assert.equal(lastCachedFlag, true);

    // Nit 3 regression: two URLs sharing a >96-char suffix must NOT collide in OPFS:
    const sharedSuffix = "/" + "x".repeat(110) + "/grand-piano.sf2";
    const urlAlpha = "http://localhost/bank-alpha" + sharedSuffix;
    const urlBeta = "http://localhost/bank-beta" + sharedSuffix;
    globalThis.fetch = async (u) => {
      fetchCount++;
      const payload = String(u).includes("bank-alpha")
        ? new Uint8Array([10, 20, 30])
        : new Uint8Array([1, 2, 3, 4, 5, 6, 7, 8, 9]);
      return new Response(payload, { status: 200, headers: { "Content-Length": String(payload.byteLength) } });
    };
    const bAlpha = await fetchWithCacheAndProgress(urlAlpha, "ntaudio-sf2");
    const bBeta = await fetchWithCacheAndProgress(urlBeta, "ntaudio-sf2");
    assert.equal(bAlpha.byteLength, 3);
    assert.equal(bBeta.byteLength, 9, "long URLs sharing >96-char suffix collided in OPFS cache!");
    assert.equal(fetchCount, 3);
    console.log("PASS web fetchWithCacheAndProgress falls back to OPFS without long-URL suffix collisions");
  } finally {
    globalThis.caches = prevCaches;
    if (prevNav === undefined) {
      delete globalThis.navigator;
    } else {
      Object.defineProperty(globalThis, "navigator", { configurable: true, value: prevNav });
    }
    globalThis.fetch = prevFetch;
  }
}

// Verify createNtAudio regressions:
//   - Finding 7: calling enableWebMidi() twice (sequentially or concurrently) never doubles MIDI messages
//   - Nit 2: onStateChange fires once per resume() and once per suspend()
//   - Cut 6: captureWorkletTap rejects promptly when dispose() is called
{
  const { createNtAudio } = await import("../dist/index.js");
  const prevAudioCtx = globalThis.AudioContext;
  const prevWorkletNode = globalThis.AudioWorkletNode;
  const prevWorker = globalThis.Worker;
  const prevNav = globalThis.navigator;

  let injectedMidiCount = 0;
  const createdPorts = [];

  try {
    globalThis.AudioContext = class MockAudioContext {
      constructor() {
        this.sampleRate = 48000;
        this.state = "suspended";
        this.destination = {};
        this.onstatechange = null;
        this.audioWorklet = { addModule: async () => {} };
      }
      async resume() {
        if (this.state !== "running") {
          this.state = "running";
          this.onstatechange?.();
        }
      }
      async suspend() {
        if (this.state !== "suspended") {
          this.state = "suspended";
          this.onstatechange?.();
        }
      }
      async close() {
        this.state = "closed";
      }
    };
    globalThis.AudioWorkletNode = class MockAudioWorkletNode {
      constructor() {
        const listeners = new Set();
        this.port = {
          addEventListener: (_t, fn) => listeners.add(fn),
          removeEventListener: (_t, fn) => listeners.delete(fn),
          start: () => {},
          postMessage: () => {
            // Deliberately never reply to "tap-start" so captureWorkletTap awaits dispose/timeout!
          },
        };
      }
      connect() {}
      disconnect() {}
    };
    globalThis.Worker = class MockWorker {
      constructor() {
        this.onmessage = null;
        this.onerror = null;
      }
      postMessage(msg) {
        if (msg.cmd === "injectMidiBytes") {
          injectedMidiCount++;
        }
        queueMicrotask(() => {
          this.onmessage?.({ data: { id: msg.id, ok: true, result: true } });
        });
      }
      terminate() {}
    };
    Object.defineProperty(globalThis, "navigator", {
      configurable: true,
      value: {
        requestMIDIAccess: async () => {
          // Each requestMIDIAccess returns a fresh MIDIAccess + distinct port wrapper on the hardware bus:
          const p = { id: "kbd-1", name: "Keys", manufacturer: "Test", state: "connected", onmidimessage: null };
          createdPorts.push(p);
          return {
            inputs: new Map([[p.id, p]]),
            outputs: new Map(),
            onstatechange: null,
          };
        },
      },
    });

    const stateChanges = [];
    const inst = await createNtAudio({
      wasmUrl: "http://localhost/ntaudio.wasm",
      forceMessagePort: true,
      onStateChange: (st) => stateChanges.push(st),
    });

    // Nit 2: resume() and suspend() must each emit onStateChange ONCE (not twice):
    await inst.resume();
    await inst.suspend();
    assert.deepEqual(stateChanges, ["running", "suspended"], `onStateChange fired duplicate events: ${JSON.stringify(stateChanges)}`);

    // Finding 7: call enableWebMidi() sequentially AND concurrently via Promise.all:
    await inst.enableWebMidi();
    await Promise.all([inst.enableWebMidi(), inst.enableWebMidi()]);
    // Simulate hardware MIDI bus delivering NoteOn to every created port wrapper whose onmidimessage is still live:
    for (const p of createdPorts) {
      p.onmidimessage?.({ data: new Uint8Array([0x90, 60, 100]) });
    }
    await new Promise((r) => setTimeout(r, 10));
    assert.equal(injectedMidiCount, 1, `enableWebMidi() called multiple times delivered ${injectedMidiCount} messages; want 1`);

    // Nit 11: if a subsequent enableWebMidi({ sysex: true }) is rejected by the user/browser,
    // the already-working MIDI session MUST remain alive!
    const prevReq = globalThis.navigator.requestMIDIAccess;
    globalThis.navigator.requestMIDIAccess = async () => {
      throw new Error("NotAllowedError: SysEx permission denied");
    };
    await assert.rejects(inst.enableWebMidi({ sysex: true }), /NotAllowedError/);
    globalThis.navigator.requestMIDIAccess = prevReq;
    for (const p of createdPorts) {
      p.onmidimessage?.({ data: new Uint8Array([0x90, 64, 100]) });
    }
    await new Promise((r) => setTimeout(r, 10));
    assert.equal(injectedMidiCount, 2, "Nit 11: failed enableWebMidi({ sysex: true }) killed the working MIDI session!");

    // Overlapping enableWebMidi calls where the newer call rejects MUST NOT leave the older
    // successful call returning an inert session with zero working MIDI sessions:
    {
      let resolveOlder;
      let rejectNewer;
      let overlapCall = 0;
      const overlapPort = { id: "in-overlap", name: "Overlap Kbd", manufacturer: "Test", state: "connected", onmidimessage: null };
      globalThis.navigator.requestMIDIAccess = () => {
        overlapCall++;
        if (overlapCall === 1) {
          return new Promise((res) => {
            resolveOlder = () => res({ inputs: new Map([[overlapPort.id, overlapPort]]), outputs: new Map(), onstatechange: null });
          });
        }
        return new Promise((_, rej) => {
          rejectNewer = () => rej(new Error("NotAllowedError: SysEx denied on newer call"));
        });
      };

      const pOlder = inst.enableWebMidi();
      const pNewer = inst.enableWebMidi({ sysex: true });
      // Resolve older call FIRST while newer call is still pending, then reject newer call:
      resolveOlder();
      const sessOlder = await pOlder;
      rejectNewer();
      await assert.rejects(pNewer, /NotAllowedError/);
      globalThis.navigator.requestMIDIAccess = prevReq;

      assert.equal(sessOlder.inputs.length, 1, "Overlapping enableWebMidi returned inert session before newer call succeeded!");
      overlapPort.onmidimessage?.({ data: new Uint8Array([0x90, 67, 100]) });
      await new Promise((r) => setTimeout(r, 10));
      assert.equal(injectedMidiCount, 3, "Expected older overlapping WebMIDI session to remain active after newer call rejected");
    }

    // Cut 6: captureWorkletTap must reject immediately when dispose() is called:
    const tapPromise = inst.captureWorkletTap(10000);
    const t0 = Date.now();
    await inst.dispose();
    await assert.rejects(tapPromise, /disposed/i);
    assert.ok(Date.now() - t0 < 500, "captureWorkletTap did not abort promptly on dispose()");

    // Nit 2 & Nit 3:
    //   - ringCapacityFrames: 2_000_000_000 must clamp cleanly to 262,144 without overflowing 32-bit <<= 1
    //   - dispose() must resolve within <600ms and terminate worker even if worker drops "dispose" without replying
    let bootedCapFrames = 0;
    let workerTerminated = false;
    globalThis.Worker = class WedgedDisposeWorker {
      constructor() {
        this.onmessage = null;
        this.onerror = null;
      }
      postMessage(msg) {
        if (msg.cmd === "boot") {
          bootedCapFrames = msg.payload.capacityFrames;
        }
        if (msg.cmd === "dispose") {
          // Simulate wedged/crashed worker that never replies to "dispose"!
          return;
        }
        queueMicrotask(() => {
          this.onmessage?.({ data: { id: msg.id, ok: true, result: true } });
        });
      }
      terminate() {
        workerTerminated = true;
      }
    };

    const inst2 = await createNtAudio({
      wasmUrl: "http://localhost/ntaudio.wasm",
      forceMessagePort: true,
      ringCapacityFrames: 2_000_000_000,
    });
    assert.equal(bootedCapFrames, 262144, `expected huge ringCapacityFrames to clamp to 262144, got ${bootedCapFrames}`);

    const tDispose = Date.now();
    await inst2.dispose();
    const dtDispose = Date.now() - tDispose;
    assert.ok(dtDispose < 600, `dispose() hung for ${dtDispose}ms on wedged worker`);
    assert.equal(workerTerminated, true, "expected wedged worker to be terminated on dispose()");

    console.log("PASS web createNtAudio regressions (single WebMIDI session, deduplicated onStateChange, tap dispose guard, ring clamp, wedged dispose timeout)");
  } finally {
    globalThis.AudioContext = prevAudioCtx;
    globalThis.AudioWorkletNode = prevWorkletNode;
    globalThis.Worker = prevWorker;
    if (prevNav === undefined) {
      delete globalThis.navigator;
    } else {
      Object.defineProperty(globalThis, "navigator", { configurable: true, value: prevNav });
    }
  }
}

// Microphone capture & monitor integration (Worklet inputs[0] -> micPort -> WASM pcm.Source -> output):
{
  const controlSAB = new SharedArrayBuffer(16);
  const sampleSAB = new SharedArrayBuffer(16384 * 2 * 4);
  const proc = new RegisteredProcessor({
    processorOptions: { mode: "sab", capacityFrames: 16384, controlSAB, sampleSAB },
  });
  assert.equal(
    wasmApi.init({
      mode: "sab",
      sampleRate: 48000,
      initialState: "running",
      outputLatencySec: 128 / 48000,
      capacityFrames: 16384,
      controlInt32: new Int32Array(controlSAB),
      sampleBytes: new Uint8Array(sampleSAB),
      onRequestState: () => {},
    }).ok,
    true
  );

  const micCh = new MessageChannel();
  proc._hostPort.postMessage({ t: "attach-mic-port", port: micCh.port1 }, [micCh.port1]);
  proc._hostPort.postMessage({ t: "set-capture", enabled: true, channels: 1 });
  micCh.port2.on("message", (d) => {
    if (d && d.t === "mic-chunk" && d.buf) {
      const ch = d.channels === 2 ? 2 : 1;
      const byteLen = d.frames ? d.frames * ch * 4 : d.buf.byteLength;
      wasmApi.injectMicBytes(new Uint8Array(d.buf, 0, byteLen), ch);
      micCh.port2.postMessage({ t: "mic-recycle", buf: d.buf }, [d.buf]);
    }
  });

  const cfgRes = wasmApi.configureMic(true, 48000, 1, 0.8);
  assert.equal(cfgRes.ok, true);
  await new Promise((r) => setTimeout(r, 10));

  const inQuantum = new Float32Array(128);
  const outL = new Float32Array(128);
  const outR = new Float32Array(128);
  let maxMonOut = 0;

  for (let q = 0; q < 60; q++) {
    for (let i = 0; i < 128; i++) {
      inQuantum[i] = 0.5 * Math.sin((2 * Math.PI * 440 * (q * 128 + i)) / 48000);
    }
    proc.process([[inQuantum]], [[outL, outR]]);
    for (let i = 0; i < 128; i++) {
      const a = Math.abs(outL[i]);
      if (a > maxMonOut) maxMonOut = a;
    }
    if (q % 2 === 0) {
      await new Promise((r) => setTimeout(r, 6));
    }
  }

  const stMic = wasmApi.status();
  assert.equal(stMic.micEnabled, true);
  assert.equal(proc.capDroppedBatches, 0, "expected 0 dropped batches with recycled zero-alloc pool");
  assert.ok(stMic.micPeak > 0.4, `expected micPeak > 0.4, got ${stMic.micPeak}`);
  assert.ok(stMic.micRMS > 0.2, `expected micRMS > 0.2, got ${stMic.micRMS}`);
  assert.ok(maxMonOut > 0.1, `expected monitored mic signal on output > 0.1, got ${maxMonOut}`);

  wasmApi.configureMic(false);
  const stDisabled = wasmApi.status();
  assert.equal(stDisabled.micEnabled, false);
  assert.equal(stDisabled.micPeak, 0);
  await new Promise((r) => setTimeout(r, 15));

  // Regression 3a: 125 ms receiver stall (48 quanta * 128 = 6,144 frames = 24 batches of 256)
  // must lose 0 frames with the 192-buffer pool:
  const heldBuffers = [];
  let stalledFramesReceived = 0;
  micCh.port2.removeAllListeners("message");
  micCh.port2.on("message", (d) => {
    if (d && d.t === "mic-chunk" && d.buf) {
      stalledFramesReceived += d.frames;
      heldBuffers.push(d.buf); // stall recycling!
    }
  });
  wasmApi.configureMic(true, 48000, 1, 0.0);
  for (let q = 0; q < 48; q++) {
    proc.process([[inQuantum]], [[outL, outR]]);
  }
  await new Promise((r) => setTimeout(r, 20));
  assert.equal(stalledFramesReceived, 48 * 128, `Regression 3: 125ms receiver stall lost frames! got ${stalledFramesReceived}, want 6144`);
  assert.equal(proc.capDroppedFrames, 0, `expected 0 capDroppedFrames during 125ms stall, got ${proc.capDroppedFrames}`);
  for (const ab of heldBuffers.splice(0)) {
    micCh.port2.postMessage({ t: "mic-recycle", buf: ab }, [ab]);
  }
  await new Promise((r) => setTimeout(r, 10));

  // Regression 3b: When capturePoolSize=4 is exhausted across 10 batches (20 quanta * 128 = 2,560 frames),
  // exact dropped frames (6 * 256 = 1,536) MUST be reported to wasmApi.status().micDroppedFrames!
  const smallProc = new RegisteredProcessor({
    processorOptions: { mode: "sab", capacityFrames: 16384, controlSAB, sampleSAB, capturePoolSize: 4 },
  });
  const smallMicCh = new MessageChannel();
  const smallHeld = [];
  smallProc._hostPort.postMessage({ t: "attach-mic-port", port: smallMicCh.port1 }, [smallMicCh.port1]);
  smallProc._hostPort.postMessage({ t: "set-capture", enabled: true, channels: 1 });
  smallMicCh.port2.on("message", (d) => {
    if (d && d.t === "mic-chunk" && d.buf) {
      smallHeld.push(d.buf);
    } else if (d && d.t === "mic-drop" && d.dropped > 0) {
      wasmApi.reportMicDroppedFrames(d.dropped);
    }
  });
  await new Promise((r) => setTimeout(r, 10));
  for (let q = 0; q < 20; q++) {
    smallProc.process([[inQuantum]], [[outL, outR]]);
  }
  await new Promise((r) => setTimeout(r, 15));
  assert.equal(smallHeld.length, 4, "capturePoolSize=4 should post 4 batches before exhausting");
  assert.equal(smallProc.capDroppedFrames, 6 * 256, `expected 1536 capDroppedFrames, got ${smallProc.capDroppedFrames}`);
  // Recycle one buffer -> flushes mic-drop report to worker / wasmApi:
  const firstSmall = smallHeld.shift();
  smallMicCh.port2.postMessage({ t: "mic-recycle", buf: firstSmall }, [firstSmall]);
  await new Promise((r) => setTimeout(r, 15));
  assert.equal(wasmApi.status().micDroppedFrames, 1536, `Regression 3: status().micDroppedFrames=${wasmApi.status().micDroppedFrames}, want 1536`);
  smallMicCh.port1.close();
  smallMicCh.port2.close();
  smallProc.port.close();
  smallProc._hostPort.close();

  // Regression 4: Direct worklet capture over fallback workerPort (WITHOUT attach-mic-port!)
  // must recycle buffers on workerPort and sustain > 32 batches (8,192 frames) without stopping after 8!
  const fbProc = new RegisteredProcessor({
    processorOptions: { mode: "messageport", capturePoolSize: 8 },
  });
  const fbWorkerCh = new MessageChannel();
  let fbBatches = 0;
  fbProc._hostPort.postMessage({ t: "attach-worker-port", port: fbWorkerCh.port1 }, [fbWorkerCh.port1]);
  fbProc._hostPort.postMessage({ t: "set-capture", enabled: true, channels: 1 });
  fbWorkerCh.port2.on("message", (d) => {
    if (d && d.t === "mic-chunk" && d.buf) {
      fbBatches++;
      fbWorkerCh.port2.postMessage({ t: "mic-recycle", buf: d.buf }, [d.buf]);
    }
  });
  await new Promise((r) => setTimeout(r, 10));
  for (let q = 0; q < 64; q++) {
    fbProc.process([[inQuantum]], [[outL, outR]]);
    if (q % 4 === 3) {
      await new Promise((r) => setTimeout(r, 4));
    }
  }
  await new Promise((r) => setTimeout(r, 15));
  assert.equal(fbBatches, 32, `Regression 4: fallback workerPort capture stopped at ${fbBatches} batches, want 32`);
  assert.equal(fbProc.capDroppedFrames, 0);
  fbWorkerCh.port1.close();
  fbWorkerCh.port2.close();
  fbProc.port.close();
  fbProc._hostPort.close();

  wasmApi.configureMic(false);
  wasmApi.stopEngine();
  micCh.port1.close();
  micCh.port2.close();
  proc.port.close();
  proc._hostPort.close();
  console.log(`PASS web microphone capture & monitor: micPeak=${stMic.micPeak.toFixed(3)} monOut=${maxMonOut.toFixed(3)}`);
}

// Verify enableMicrophone / disableMicrophone lifecycle, post-grant errors, concurrency, and track.onended:
{
  const { createNtAudio } = await import("../dist/index.js");
  const prevAudioCtx = globalThis.AudioContext;
  const prevWorkletNode = globalThis.AudioWorkletNode;
  const prevWorker = globalThis.Worker;
  const prevNav = globalThis.navigator;

  let liveTracks = 0;
  let connectedSrcNodes = 0;
  let lastSetCaptureMsg = null;
  let lastMonitorGainSent = -1;
  let failAttachMicPort = false;
  let delayDispose = false;
  let makePreEndedTrack = false;
  let throwCreateSource = false;
  let throwConnectSource = false;
  let throwConnectSourceOnce = false;
  let failConfigureMic = false;
  let failConfigureMicChannels2Only = false;
  let failSetContextState = false;
  let delaySetContextState = false;
  const pendingSetContextStateResolvers = [];
  let rejectGUM = false;
  let ctxInitialState = "running";
  let ctxResumeStaysSuspended = false;
  let delayConfigureMicTrue = false;
  let delayNextConfigureMicTrueOnce = false;
  const pendingConfigureResolvers = [];
  let lastCreatedTrack = null;
  const pendingGUMResolvers = [];
  let manualGUM = false;
  let workerMicEnabled = false;
  let workerMicChannels = 0;
  let workerMicMonitorGain = 0;

  const makeMockStream = (id) => {
    let stopped = false;
    liveTracks++;
    const tr = {
      label: `Mic ${id}`,
      readyState: makePreEndedTrack ? "ended" : "live",
      onended: null,
      getSettings: () => ({ deviceId: `dev-${id}` }),
      stop() {
        if (!stopped) {
          stopped = true;
          this.readyState = "ended";
          liveTracks--;
        }
      },
    };
    lastCreatedTrack = tr;
    return {
      getTracks: () => [tr],
      getAudioTracks: () => [tr],
    };
  };

  try {
    globalThis.AudioContext = class MockMicAudioContext {
      constructor() {
        this.sampleRate = 48000;
        this.state = ctxInitialState;
        this.destination = {};
        this.audioWorklet = { addModule: async () => {} };
      }
      createMediaStreamSource() {
        if (throwCreateSource) {
          throw new Error("createMediaStreamSource sampleRate mismatch");
        }
        let isConn = false;
        return {
          connect() {
            if (throwConnectSource || throwConnectSourceOnce) {
              throwConnectSourceOnce = false;
              throw new Error("connect boom");
            }
            if (!isConn) {
              isConn = true;
              connectedSrcNodes++;
            }
          },
          disconnect() {
            if (isConn) {
              isConn = false;
              connectedSrcNodes--;
            }
          },
        };
      }
      async resume() {
        if (!ctxResumeStaysSuspended) {
          this.state = "running";
        }
      }
      async suspend() {
        this.state = "suspended";
      }
      async close() {
        this.state = "closed";
      }
    };
    globalThis.AudioWorkletNode = class MockMicWorkletNode {
      constructor() {
        this.port = {
          postMessage(msg) {
            if (msg && msg.t === "set-capture") {
              lastSetCaptureMsg = msg;
            }
          },
          addEventListener() {},
          removeEventListener() {},
        };
      }
      connect() {}
      disconnect() {}
    };
    globalThis.Worker = class MockMicWorker {
      constructor() {
        this.onmessage = null;
        this.onerror = null;
        this.activeWorkerSessionGen = 0;
      }
      postMessage(msg) {
        if (msg.cmd === "boot") {
          this.activeWorkerSessionGen = 0;
        }
        if (msg.cmd === "dispose") {
          workerMicEnabled = false;
          if (delayDispose) {
            // Hold dispose pending to test the 250ms bounded dispose window!
            return;
          }
        }
        if (msg.cmd === "attachMicPort" && failAttachMicPort) {
          queueMicrotask(() => {
            this.onmessage?.({ data: { id: msg.id, ok: false, error: "attachMicPort boom" } });
          });
          return;
        }
        if (msg.cmd === "setContextState") {
          if (failSetContextState) {
            queueMicrotask(() => {
              this.onmessage?.({ data: { id: msg.id, ok: false, error: "setContextState boom" } });
            });
            return;
          }
          if (delaySetContextState) {
            pendingSetContextStateResolvers.push(() => {
              this.onmessage?.({ data: { id: msg.id, ok: true, result: { ok: true } } });
            });
            return;
          }
        }
        if (msg.cmd === "setMicMonitorGain") {
          const reqGen = Number(msg.payload.sessionGen || 0);
          if (reqGen === 0 || (this.activeWorkerSessionGen === reqGen && workerMicEnabled)) {
            lastMonitorGainSent = msg.payload.gain;
            workerMicMonitorGain = msg.payload.gain;
          }
        }
        if (msg.cmd === "configureMic") {
          if (
            msg.payload.enabled &&
            (failConfigureMic || (failConfigureMicChannels2Only && Number(msg.payload.channels) === 2))
          ) {
            queueMicrotask(() => {
              this.onmessage?.({ data: { id: msg.id, ok: false, error: "configureMic boom" } });
            });
            return;
          }
          const reqGen = Number(msg.payload.sessionGen || 0);
          if (msg.payload.enabled) {
            if (reqGen > 0 && reqGen < this.activeWorkerSessionGen) {
              queueMicrotask(() => {
                this.onmessage?.({ data: { id: msg.id, ok: false, error: "microphone session superseded" } });
              });
              return;
            }
            this.activeWorkerSessionGen = reqGen;
            workerMicEnabled = true;
            workerMicChannels = Number(msg.payload.channels || 1);
            workerMicMonitorGain = Number(msg.payload.monitorGain || 0);
          } else if (reqGen === 0 || reqGen >= this.activeWorkerSessionGen) {
            if (reqGen > 0) this.activeWorkerSessionGen = reqGen;
            workerMicEnabled = false;
            workerMicMonitorGain = 0;
          }
          if (msg.payload.enabled && (delayConfigureMicTrue || delayNextConfigureMicTrueOnce)) {
            delayNextConfigureMicTrueOnce = false;
            pendingConfigureResolvers.push(() => {
              this.onmessage?.({ data: { id: msg.id, ok: true, result: { ok: true } } });
            });
            return;
          }
        }
        queueMicrotask(() => {
          this.onmessage?.({ data: { id: msg.id, ok: true, result: { ok: true } } });
        });
      }
      terminate() {}
    };

    let streamCounter = 0;
    Object.defineProperty(globalThis, "navigator", {
      configurable: true,
      value: {
        mediaDevices: {
          getUserMedia: () => {
            if (rejectGUM) {
              return Promise.reject(new Error("OverconstrainedError: requested device not found"));
            }
            const id = ++streamCounter;
            if (manualGUM) {
              return new Promise((res) => {
                pendingGUMResolvers.push(() => res(makeMockStream(id)));
              });
            }
            return Promise.resolve(makeMockStream(id));
          },
        },
      },
    });

    const inst = await createNtAudio({
      wasmUrl: "http://localhost/ntaudio.wasm",
      forceMessagePort: true,
    });

    // 1. Finding 2a: createMediaStreamSource throwing after grant MUST stop tracks & reset worker:
    throwCreateSource = true;
    await assert.rejects(inst.enableMicrophone(), /sampleRate mismatch/);
    throwCreateSource = false;
    assert.equal(liveTracks, 0, "createMediaStreamSource failure leaked live track!");
    assert.equal(workerMicEnabled, false, "createMediaStreamSource failure left worker mic enabled!");

    // 2. Finding 2b: configureMic failing after grant MUST stop tracks:
    failConfigureMic = true;
    await assert.rejects(inst.enableMicrophone(), /configureMic boom/);
    failConfigureMic = false;
    assert.equal(liveTracks, 0, "configureMic failure leaked live track!");

    // 3. Finding 3a: Two concurrent enableMicrophone() calls MUST NOT orphan a live track:
    manualGUM = true;
    const p1 = inst.enableMicrophone();
    const p2 = inst.enableMicrophone();
    await new Promise((r) => setTimeout(r, 10));
    while (pendingGUMResolvers.length > 0) {
      pendingGUMResolvers.shift()();
    }
    const [r1, r2] = await Promise.allSettled([p1, p2]);
    assert.equal(r1.status, "rejected", "older concurrent enableMicrophone must reject as superseded");
    assert.equal(r2.status, "fulfilled", "newer concurrent enableMicrophone must succeed");
    assert.equal(liveTracks, 1, `concurrent enableMicrophone leaked tracks: liveTracks=${liveTracks}`);
    await r2.value.close();
    assert.equal(liveTracks, 0);

    // 3a-bis: Concurrent p1 + p2 where p2 passes getUserMedia and THEN fails configureMic MUST let p1 succeed!
    failConfigureMicChannels2Only = true;
    const p1Ok = inst.enableMicrophone({ channels: 1 });
    const p2Fail = inst.enableMicrophone({ channels: 2 });
    await new Promise((r) => setTimeout(r, 10));
    while (pendingGUMResolvers.length > 0) {
      pendingGUMResolvers.shift()();
    }
    const [r1Ok, r2Fail] = await Promise.allSettled([p1Ok, p2Fail]);
    failConfigureMicChannels2Only = false;
    assert.equal(r2Fail.status, "rejected", "p2 with failing configureMic must reject");
    assert.equal(r1Ok.status, "fulfilled", "p1 must NOT be superseded by a newer attempt whose configureMic rejected!");
    assert.equal(r1Ok.value.active, true);
    assert.equal(liveTracks, 1);
    assert.equal(workerMicEnabled, true);
    await r1Ok.value.close();
    assert.equal(liveTracks, 0);
    assert.equal(workerMicEnabled, false);

    // 4. Finding 3b: disableMicrophone() during a pending getUserMedia prompt MUST stop tracks on late grant:
    const pPending = inst.enableMicrophone();
    await new Promise((r) => setTimeout(r, 10));
    await inst.disableMicrophone();
    assert.equal(pendingGUMResolvers.length, 1);
    pendingGUMResolvers.shift()();
    await assert.rejects(pPending, /superseded|closed/i);
    assert.equal(liveTracks, 0, "disableMicrophone() during pending prompt left mic live!");

    // 5. Finding 3c: Double session.resume() followed by close() MUST leave 0 live tracks:
    manualGUM = false;
    const sess = await inst.enableMicrophone();
    assert.equal(liveTracks, 1);
    await sess.pause();
    assert.equal(liveTracks, 0);
    manualGUM = true;
    const rA = sess.resume();
    const rB = sess.resume();
    await new Promise((r) => setTimeout(r, 10));
    await sess.close();
    while (pendingGUMResolvers.length > 0) {
      pendingGUMResolvers.shift()();
    }
    await Promise.allSettled([rA, rB]);
    assert.equal(liveTracks, 0, `double resume() + close() leaked tracks: liveTracks=${liveTracks}`);

    // 6. Nit 2: Hardware track.onended() transitions session.active -> false and disables worker mic:
    manualGUM = false;
    const sessLive = await inst.enableMicrophone();
    assert.equal(sessLive.active, true);
    assert.equal(workerMicEnabled, true);
    lastCreatedTrack.stop(); // simulate OS stopping hardware track
    lastCreatedTrack.onended?.();
    await new Promise((r) => setTimeout(r, 10));
    assert.equal(sessLive.active, false, "track.onended did not mark session inactive");
    assert.equal(workerMicEnabled, false, "track.onended did not disable worker mic meters");

    // 7. Regression 2a: disableMicrophone() on an active session MUST disable the worker mic!
    const sessForDisable = await inst.enableMicrophone();
    assert.equal(sessForDisable.active, true);
    assert.equal(workerMicEnabled, true);
    await inst.disableMicrophone();
    assert.equal(sessForDisable.active, false);
    assert.equal(liveTracks, 0);
    assert.equal(workerMicEnabled, false, "Regression 2a: disableMicrophone() left worker mic enabled!");

    // 8. Regression 2b: session.pause() during a pending session.resume() (even after configureMic(true) was sent!)
    // MUST leave workerMicEnabled === false and liveTracks === 0!
    const sessPauseRace = await inst.enableMicrophone();
    await sessPauseRace.pause();
    assert.equal(workerMicEnabled, false);
    delayConfigureMicTrue = true;
    const pendingResume = sessPauseRace.resume();
    await new Promise((r) => setTimeout(r, 10));
    assert.equal(workerMicEnabled, true, "expected in-flight resume() to have reached configureMic(true)");
    const pausePromise = sessPauseRace.pause();
    while (pendingConfigureResolvers.length > 0) {
      pendingConfigureResolvers.shift()();
    }
    delayConfigureMicTrue = false;
    await pausePromise;
    await assert.rejects(pendingResume, /closed|superseded/i);
    assert.equal(sessPauseRace.active, false);
    assert.equal(liveTracks, 0);
    assert.equal(workerMicEnabled, false, "Regression 2b: pause() during pending resume() left worker mic enabled!");
    await sessPauseRace.close();

    // 9. Item 14c: A failed second enableMicrophone() MUST NOT kill an already-working session!
    const workingSess = await inst.enableMicrophone();
    assert.equal(workingSess.active, true);
    assert.equal(liveTracks, 1);
    assert.equal(workerMicEnabled, true);

    // 14c(i): getUserMedia rejects on second enableMicrophone:
    rejectGUM = true;
    await assert.rejects(inst.enableMicrophone({ deviceId: "bad-id" }), /OverconstrainedError/);
    rejectGUM = false;
    assert.equal(workingSess.active, true, "Item 14c: rejected second enableMicrophone killed working session!");
    assert.equal(liveTracks, 1);
    assert.equal(workerMicEnabled, true);

    // 14c(ii): createMediaStreamSource throws on second enableMicrophone:
    const workingTrack = lastCreatedTrack;
    await workingSess.setMonitorGain(0.35);
    throwCreateSource = true;
    await assert.rejects(inst.enableMicrophone(), /sampleRate mismatch/);
    throwCreateSource = false;
    assert.equal(workingSess.active, true, "Item 14c: post-grant failure on second enableMicrophone killed working session!");
    assert.equal(liveTracks, 1);
    assert.equal(workerMicEnabled, true);

    // 14c(iii): configureMic rejects on second enableMicrophone — workingSess AND its track stay live & consistent!
    failConfigureMic = true;
    await assert.rejects(inst.enableMicrophone({ channels: 2, monitorGain: 0.9 }), /configureMic boom/);
    failConfigureMic = false;
    assert.equal(workingSess.active, true, "configureMic rejection on mic switch shut down working session!");
    assert.equal(workingTrack.readyState, "live", "configureMic rejection on mic switch stopped original track!");
    assert.equal(liveTracks, 1, "configureMic rejection on mic switch must keep original track and stop replacement track!");
    assert.equal(connectedSrcNodes, 1, "original MediaStreamAudioSourceNode must remain connected!");
    assert.equal(workerMicEnabled, true, "worker mic capture state must remain enabled for workingSess!");
    assert.equal(workerMicChannels, 1);
    assert.ok(Math.abs(workerMicMonitorGain - 0.35) < 1e-6);
    assert.equal(lastSetCaptureMsg.enabled, true, "worklet capture must remain enabled for workingSess!");

    // 14c(iv): post-configureMic failure (srcNode.connect throws) on mic switch restores workingSess worker state!
    throwConnectSource = true;
    await assert.rejects(inst.enableMicrophone({ channels: 2, monitorGain: 0.9 }), /connect boom/);
    throwConnectSource = false;
    assert.equal(workingSess.active, true, "post-configureMic failure on mic switch shut down working session!");
    assert.equal(workingTrack.readyState, "live");
    assert.equal(liveTracks, 1);
    assert.equal(connectedSrcNodes, 1);
    assert.equal(workerMicEnabled, true, "post-configureMic failure must restore workingSess worker enabled state!");
    assert.equal(workerMicChannels, 1, "post-configureMic failure must restore workingSess channel count!");
    assert.ok(Math.abs(workerMicMonitorGain - 0.35) < 1e-6, "post-configureMic failure must restore workingSess monitorGain!");

    // Succeeding second enableMicrophone replaces workingSess cleanly (stereo + setMonitorGain):
    const replacementSess = await inst.enableMicrophone({ channels: 2, monitorGain: 1.5 });
    assert.equal(workingSess.active, false, "replaced first session should become inactive");
    assert.equal(workingTrack.readyState, "ended", "replaced first session's track must be stopped on commit");
    assert.equal(replacementSess.active, true);
    assert.equal(liveTracks, 1);
    assert.equal(connectedSrcNodes, 1, "expected replacement MediaStreamAudioSourceNode connected to worklet");
    assert.deepEqual(lastSetCaptureMsg, { t: "set-capture", enabled: true, channels: 2 });
    await replacementSess.setMonitorGain(0.65);
    assert.ok(Math.abs(lastMonitorGainSent - 0.65) < 1e-6, `expected setMonitorGain(0.65), got ${lastMonitorGainSent}`);
    // Old workingSess.close() MUST NOT disable replacementSess's worker mic (sessionGen guard!):
    await workingSess.close();
    assert.equal(workerMicEnabled, true, "stale workingSess.close() disabled replacementSess!");
    await replacementSess.close();
    assert.equal(liveTracks, 0);
    assert.equal(connectedSrcNodes, 0, "expected MediaStreamAudioSourceNode disconnected on close");
    assert.equal(lastSetCaptureMsg.enabled, false);
    assert.equal(workerMicEnabled, false);

    // 14c(v): failed mic switch while current session is PAUSED keeps worker disabled & session resumable,
    // and track.onended still disables worker even after restoreWorkerState() bumps workerMicConfigGen:
    const pausedSwitchSess = await inst.enableMicrophone();
    await pausedSwitchSess.pause();
    assert.equal(pausedSwitchSess.active, false);
    assert.equal(liveTracks, 0);
    assert.equal(workerMicEnabled, false);
    failConfigureMic = true;
    await assert.rejects(inst.enableMicrophone({ channels: 2 }), /configureMic boom/);
    failConfigureMic = false;
    assert.equal(liveTracks, 0);
    assert.equal(workerMicEnabled, false);
    throwConnectSource = true;
    await assert.rejects(inst.enableMicrophone({ channels: 2 }), /connect boom/);
    throwConnectSource = false;
    assert.equal(pausedSwitchSess.active, false);
    assert.equal(liveTracks, 0);
    assert.equal(workerMicEnabled, false, "failed switch while current session is paused must restore workerMicEnabled=false!");
    await pausedSwitchSess.resume();
    const resumedTrack = lastCreatedTrack;
    assert.equal(pausedSwitchSess.active, true);
    assert.equal(liveTracks, 1);
    assert.equal(workerMicEnabled, true);
    throwConnectSource = true;
    await assert.rejects(inst.enableMicrophone({ channels: 2 }), /connect boom/);
    throwConnectSource = false;
    assert.equal(workerMicEnabled, true);
    resumedTrack.stop();
    resumedTrack.onended?.();
    await new Promise((r) => setTimeout(r, 10));
    assert.equal(pausedSwitchSess.active, false);
    assert.equal(workerMicEnabled, false, "track.onended must disable worker even after restoreWorkerState()!");
    await pausedSwitchSess.close();

    // 14c(vi): oldSess.close() while replacement configureMic(true) is in flight MUST NOT leave replacement worker disabled:
    const oldInFlightSess = await inst.enableMicrophone({ channels: 1 });
    assert.equal(liveTracks, 1);
    delayConfigureMicTrue = true;
    const repInFlightP = inst.enableMicrophone({ channels: 2 });
    await new Promise((r) => setTimeout(r, 10));
    const oldCloseP = oldInFlightSess.close();
    delayConfigureMicTrue = false;
    while (pendingConfigureResolvers.length > 0) {
      pendingConfigureResolvers.shift()();
    }
    await oldCloseP;
    const repInFlightSess = await repInFlightP;
    assert.equal(oldInFlightSess.active, false);
    assert.equal(repInFlightSess.active, true);
    assert.equal(liveTracks, 1);
    assert.equal(workerMicEnabled, true, "oldSess.close() during in-flight replacement configureMic left worker disabled!");
    assert.equal(workerMicChannels, 2);
    await repInFlightSess.close();
    assert.equal(liveTracks, 0);
    assert.equal(workerMicEnabled, false);

    // 10b. Round-3: failed concurrent p2 MUST NOT cancel pending p1; pre-ended track rejects cleanly;
    // isSecureContext === false rejects upfront; attachMicPort failure stops track; dispose() tears down active mic
    // AND blocks enableMicrophone() during the 250ms worker shutdown window!
    manualGUM = true;
    const pendingP1 = inst.enableMicrophone();
    manualGUM = false;
    rejectGUM = true;
    await assert.rejects(inst.enableMicrophone({ deviceId: "missing" }), /OverconstrainedError/);
    rejectGUM = false;
    while (pendingGUMResolvers.length > 0) pendingGUMResolvers.shift()();
    const p1Sess = await pendingP1;
    assert.equal(p1Sess.active, true, "failed concurrent p2 must not cancel pending p1!");
    await p1Sess.close();

    makePreEndedTrack = true;
    await assert.rejects(inst.enableMicrophone(), /ended before activation/);
    makePreEndedTrack = false;
    assert.equal(liveTracks, 0);

    const prevSecure = globalThis.isSecureContext;
    globalThis.isSecureContext = false;
    await assert.rejects(inst.enableMicrophone(), /HTTPS or localhost/);
    if (prevSecure === undefined) delete globalThis.isSecureContext;
    else globalThis.isSecureContext = prevSecure;

    const freshInst = await createNtAudio({ wasmUrl: "http://localhost/ntaudio.wasm", forceMessagePort: true });
    failAttachMicPort = true;
    await assert.rejects(freshInst.enableMicrophone(), /attachMicPort boom/);
    failAttachMicPort = false;
    assert.equal(liveTracks, 0, "attachMicPort failure leaked live track!");

    // Successful resume on suspended AudioContext + active mic teardown during wedged dispose():
    ctxInitialState = "suspended";
    ctxResumeStaysSuspended = false;
    const wakeInst = await createNtAudio({ wasmUrl: "http://localhost/ntaudio.wasm", forceMessagePort: true });
    const wakeSess = await wakeInst.enableMicrophone();
    assert.equal(wakeSess.active, true);
    assert.equal(liveTracks, 1);
    delayDispose = true;
    const dispP = wakeInst.dispose();
    assert.equal(liveTracks, 0, "dispose() must immediately stop active microphone tracks!");
    assert.equal(wakeSess.active, false);
    // Calling enableMicrophone() WHILE dispose() is in its 250ms bounded worker shutdown window MUST reject immediately!
    await assert.rejects(wakeInst.enableMicrophone(), /disposed/);
    await dispP;
    delayDispose = false;
    await freshInst.dispose();

    // 10. Item 14b: enableMicrophone() on a suspended AudioContext whose resume() stays suspended
    // MUST reject and stop the granted MediaStreamTrack!
    await inst.dispose();
    ctxInitialState = "suspended";
    ctxResumeStaysSuspended = true;
    const suspendedInst = await createNtAudio({
      wasmUrl: "http://localhost/ntaudio.wasm",
      forceMessagePort: true,
    });
    await assert.rejects(suspendedInst.enableMicrophone(), /AudioContext is suspended/);
    assert.equal(liveTracks, 0, "Item 14b: suspended AudioContext enableMicrophone leaked live track!");
    assert.equal(workerMicEnabled, false, "Item 14b: suspended AudioContext enableMicrophone enabled worker mic!");
    await suspendedInst.dispose();

    // 11. Post-grant setContextState rejection OR dispose() during pending setContextState MUST leave 0 live tracks:
    ctxInitialState = "suspended";
    ctxResumeStaysSuspended = false;
    failSetContextState = true;
    const setCtxFailInst = await createNtAudio({
      wasmUrl: "http://localhost/ntaudio.wasm",
      forceMessagePort: true,
    });
    await assert.rejects(setCtxFailInst.enableMicrophone(), /setContextState boom/);
    failSetContextState = false;
    assert.equal(liveTracks, 0, "setContextState rejection after getUserMedia leaked live track before dispose()!");
    assert.equal(workerMicEnabled, false);
    await setCtxFailInst.dispose();
    assert.equal(liveTracks, 0, "setContextState rejection after getUserMedia left live track after dispose()!");

    delaySetContextState = true;
    const setCtxHangInst = await createNtAudio({
      wasmUrl: "http://localhost/ntaudio.wasm",
      forceMessagePort: true,
    });
    const pendingSetCtxMic = setCtxHangInst.enableMicrophone();
    await new Promise((r) => setTimeout(r, 10));
    assert.equal(liveTracks, 1, "expected granted track live while setContextState is awaiting worker reply");
    const setCtxDispP = setCtxHangInst.dispose();
    assert.equal(liveTracks, 0, "dispose() during pending setContextState must immediately stop in-flight track!");
    delaySetContextState = false;
    while (pendingSetContextStateResolvers.length > 0) {
      pendingSetContextStateResolvers.shift()();
    }
    await setCtxDispP;
    await assert.rejects(pendingSetCtxMic, /disposed|closed|superseded/i);
    assert.equal(liveTracks, 0, "dispose() during pending setContextState left live track!");

    // 12. Remaining races:
    //   12a/12b [P1]: close() and pause() during a stalled resume() MUST stop the newly granted track immediately
    //                 WITHOUT waiting for the stalled worker reply to settle!
    //   12c [P2]: oldSess.setMonitorGain() during an in-flight replacement switch MUST NOT unmute the replacement!
    //   12d [P2]: Overlapping switches where another attempt rolls back worker settings MUST reapply the winning
    //             switch's channels & monitorGain before committing!
    ctxInitialState = "running";
    const raceInst = await createNtAudio({
      wasmUrl: "http://localhost/ntaudio.wasm",
      forceMessagePort: true,
    });

    // 12a: close() during stalled resume() stops track before worker replies:
    const stallCloseSess = await raceInst.enableMicrophone();
    await stallCloseSess.pause();
    assert.equal(liveTracks, 0);
    delayConfigureMicTrue = true;
    const stalledResumeForClose = stallCloseSess.resume();
    await new Promise((r) => setTimeout(r, 10));
    assert.equal(liveTracks, 1, "expected resume() to have obtained a new live track while worker reply is stalled");
    await stallCloseSess.close();
    assert.equal(
      liveTracks,
      0,
      "session.close() returned with live track still active while pending resume() worker reply was stalled!"
    );
    assert.equal(workerMicEnabled, false);
    delayConfigureMicTrue = false;
    while (pendingConfigureResolvers.length > 0) {
      pendingConfigureResolvers.shift()();
    }
    await assert.rejects(stalledResumeForClose, /closed|superseded/i);
    assert.equal(liveTracks, 0);
    assert.equal(workerMicEnabled, false);

    // 12b: pause() during stalled resume() also stops track before worker replies:
    const stallPauseSess = await raceInst.enableMicrophone();
    await stallPauseSess.pause();
    assert.equal(liveTracks, 0);
    delayConfigureMicTrue = true;
    const stalledResumeForPause = stallPauseSess.resume();
    await new Promise((r) => setTimeout(r, 10));
    assert.equal(liveTracks, 1);
    await stallPauseSess.pause();
    assert.equal(
      liveTracks,
      0,
      "session.pause() returned with live track still active while pending resume() worker reply was stalled!"
    );
    assert.equal(workerMicEnabled, false);
    delayConfigureMicTrue = false;
    while (pendingConfigureResolvers.length > 0) {
      pendingConfigureResolvers.shift()();
    }
    await assert.rejects(stalledResumeForPause, /closed|superseded/i);
    assert.equal(liveTracks, 0);
    assert.equal(workerMicEnabled, false);
    await stallPauseSess.close();

    // 12c: oldSess.setMonitorGain(0.8) while replacement enableMicrophone({ monitorGain: 0 }) awaits worker ack:
    const oldGainSess = await raceInst.enableMicrophone({ monitorGain: 0.5 });
    assert.ok(Math.abs(workerMicMonitorGain - 0.5) < 1e-6);
    delayConfigureMicTrue = true;
    const mutedSwitchP = raceInst.enableMicrophone({ monitorGain: 0 });
    await new Promise((r) => setTimeout(r, 10));
    await oldGainSess.setMonitorGain(0.8);
    delayConfigureMicTrue = false;
    while (pendingConfigureResolvers.length > 0) {
      pendingConfigureResolvers.shift()();
    }
    const mutedSess = await mutedSwitchP;
    assert.equal(oldGainSess.active, false);
    assert.equal(mutedSess.active, true);
    assert.equal(liveTracks, 1);
    assert.equal(
      workerMicMonitorGain,
      0,
      `old session setMonitorGain(0.8) unmuted replacement session (got ${workerMicMonitorGain})!`
    );

    // 12c-bis: If replacement fails post-configureMic, old session's concurrent setMonitorGain(0.65) IS preserved on rollback,
    // and setMonitorGain(0.9) during an in-flight resume() converges cleanly:
    delayConfigureMicTrue = true;
    throwConnectSource = true;
    const failedSwitchDuringGainP = raceInst.enableMicrophone({ monitorGain: 0 });
    await new Promise((r) => setTimeout(r, 10));
    await mutedSess.setMonitorGain(0.65);
    delayConfigureMicTrue = false;
    while (pendingConfigureResolvers.length > 0) {
      pendingConfigureResolvers.shift()();
    }
    await assert.rejects(failedSwitchDuringGainP, /connect boom/);
    throwConnectSource = false;
    assert.equal(mutedSess.active, true);
    assert.ok(
      Math.abs(workerMicMonitorGain - 0.65) < 1e-6,
      `rollback after failed switch should preserve active session's updated gain 0.65, got ${workerMicMonitorGain}`
    );

    await mutedSess.pause();
    delayConfigureMicTrue = true;
    const resumeWithGainEditP = mutedSess.resume();
    await new Promise((r) => setTimeout(r, 10));
    await mutedSess.setMonitorGain(0.9);
    delayConfigureMicTrue = false;
    while (pendingConfigureResolvers.length > 0) {
      pendingConfigureResolvers.shift()();
    }
    await resumeWithGainEditP;
    assert.equal(mutedSess.active, true);
    assert.ok(Math.abs(workerMicMonitorGain - 0.9) < 1e-6, `concurrent setMonitorGain during resume lost: got ${workerMicMonitorGain}`);
    await mutedSess.close();

    // 12d(i): Overlapping switches — mono (gain 0.7) active -> muted stereo switch delayed at worker reply ->
    // third switch fails connect() and restores mono (1ch, gain 0.7) -> stereo switch commits and MUST reapply (2ch, gain 0):
    const monoOrig = await raceInst.enableMicrophone({ channels: 1, monitorGain: 0.7 });
    assert.equal(workerMicChannels, 1);
    assert.ok(Math.abs(workerMicMonitorGain - 0.7) < 1e-6);

    delayNextConfigureMicTrueOnce = true;
    const stereoSwitchP = raceInst.enableMicrophone({ channels: 2, monitorGain: 0 });
    await new Promise((r) => setTimeout(r, 10));
    assert.equal(pendingConfigureResolvers.length, 1);

    throwConnectSource = true;
    await assert.rejects(raceInst.enableMicrophone({ channels: 1, monitorGain: 0.2 }), /connect boom/);
    throwConnectSource = false;
    assert.equal(workerMicChannels, 1, "expected failed third switch to have restored monoOrig before stereo settles");
    assert.ok(Math.abs(workerMicMonitorGain - 0.7) < 1e-6);

    while (pendingConfigureResolvers.length > 0) {
      pendingConfigureResolvers.shift()();
    }
    const stereoSess = await stereoSwitchP;
    assert.equal(monoOrig.active, false);
    assert.equal(stereoSess.active, true);
    assert.equal(liveTracks, 1);
    assert.deepEqual(lastSetCaptureMsg, { t: "set-capture", enabled: true, channels: 2 });
    assert.equal(workerMicEnabled, true);
    assert.equal(workerMicChannels, 2, "overlapping rollback left worker on 1 channel while worklet uses 2 channels!");
    assert.equal(workerMicMonitorGain, 0, `overlapping rollback left worker monitorGain=${workerMicMonitorGain}, want 0!`);
    await stereoSess.close();

    // 12d(ii): Same overlapping switch race when stereoSwitch finishes initial configureMic first and awaits newerPending:
    const monoOrig2 = await raceInst.enableMicrophone({ channels: 1, monitorGain: 0.7 });
    manualGUM = true;
    const stereoSwitch2P = raceInst.enableMicrophone({ channels: 2, monitorGain: 0 });
    const thirdSwitch2P = raceInst.enableMicrophone({ channels: 1, monitorGain: 0.3 });
    await new Promise((r) => setTimeout(r, 10));
    // Resolve stereo GUM first and third GUM second, holding both at configureMic:
    delayConfigureMicTrue = true;
    pendingGUMResolvers.shift()();
    pendingGUMResolvers.shift()();
    manualGUM = false;
    await new Promise((r) => setTimeout(r, 10));
    assert.equal(pendingConfigureResolvers.length, 2);
    delayConfigureMicTrue = false;
    // Release stereo's initial configureMic first (so stereo enters newerPending wait), then fail third's connect():
    pendingConfigureResolvers.shift()?.();
    await new Promise((r) => setTimeout(r, 5));
    throwConnectSourceOnce = true;
    while (pendingConfigureResolvers.length > 0) {
      pendingConfigureResolvers.shift()();
    }
    await assert.rejects(thirdSwitch2P, /connect boom/);
    const stereoSess2 = await stereoSwitch2P;
    assert.equal(monoOrig2.active, false);
    assert.equal(stereoSess2.active, true);
    assert.equal(liveTracks, 1);
    assert.deepEqual(lastSetCaptureMsg, { t: "set-capture", enabled: true, channels: 2 });
    assert.equal(workerMicChannels, 2, "newerPending rollback left worker on 1 channel while worklet uses 2 channels!");
    assert.equal(workerMicMonitorGain, 0, `newerPending rollback left worker monitorGain=${workerMicMonitorGain}, want 0!`);
    await stereoSess2.close();
    await raceInst.dispose();

    console.log("PASS web enableMicrophone regressions (post-grant setContextState/configureMic errors, concurrent calls, disableMicrophone worker reset, pause-during-resume, failed mic switch preservation, suspended context, track.onended)");
  } finally {
    globalThis.AudioContext = prevAudioCtx;
    globalThis.AudioWorkletNode = prevWorkletNode;
    globalThis.Worker = prevWorker;
    if (prevNav === undefined) {
      delete globalThis.navigator;
    } else {
      Object.defineProperty(globalThis, "navigator", { configurable: true, value: prevNav });
    }
  }
}

// Verify NtAudioWorkletProcessor posts 2-quantum (256-frame = 5.33 ms) clock wakeups
// in BOTH "sab" and "messageport" modes whenever workerPort is attached:
for (const mode of ["sab", "messageport"]) {
  const capFrames = 4096;
  const controlSAB = mode === "sab" ? new SharedArrayBuffer(16) : null;
  const sampleSAB = mode === "sab" ? new SharedArrayBuffer(capFrames * 2 * 4) : null;
  if (controlSAB) {
    const ctrl = new Int32Array(controlSAB);
    Atomics.store(ctrl, 0, 1024); // writePos = 1024
    Atomics.store(ctrl, 3, capFrames);
  }
  const proc = new RegisteredProcessor({
    processorOptions: { mode, capacityFrames: capFrames, controlSAB, sampleSAB },
  });
  if (mode === "messageport") {
    assert.equal(proc.portCap, capFrames, "MessagePort worklet ring must honor processorOptions.capacityFrames");
    const bigProc = new RegisteredProcessor({
      processorOptions: { mode: "messageport", capacityFrames: 131072 },
    });
    assert.equal(bigProc.portCap, 131072);
    bigProc.port.close();
    bigProc._hostPort.close();
  }
  const ch = new MessageChannel();
  const clkReports = [];
  ch.port2.on("message", (d) => {
    if (d && d.t === "clk") clkReports.push(d);
  });
  proc._hostPort.postMessage({ t: "attach-worker-port", port: ch.port1 }, [ch.port1]);
  await new Promise((r) => setTimeout(r, 10));
  if (mode === "messageport") {
    const buf = new Float32Array(1024 * 2).buffer;
    ch.port2.postMessage({ t: "chunk", buf }, [buf]);
    await new Promise((r) => setTimeout(r, 10));
  }
  const outL = new Float32Array(128);
  const outR = new Float32Array(128);
  for (let q = 0; q < 6; q++) {
    proc.process([], [[outL, outR]]);
  }
  await new Promise((r) => setTimeout(r, 15));
  assert.equal(clkReports.length, 3, `${mode}: expected 3 clk reports across 6 quanta (every 2 quanta), got ${clkReports.length}`);
  assert.equal(clkReports[0].r, 256);
  assert.equal(clkReports[1].r, 512);
  assert.equal(clkReports[2].r, 768);
  assert.equal(clkReports[2].u, 0);
  ch.port1.close();
  ch.port2.close();
  proc.port.close();
  proc._hostPort.close();
  console.log(`PASS worklet 2-quantum (5.33ms) clock wakeups [${mode}]: reports=${clkReports.length}`);
}

// Round-3 regressions:
// 1. NtAudioWorkletProcessor mid-batch (1-quantum = 128-frame) pool exhaustion + recycle
//    must NOT splice stale samples, must report exact 128 dropped frames, must handle
//    stereo channels=2 & stereo->mono downmix, set-capture=false, and direct this.port fallback:
{
  const proc = new RegisteredProcessor({
    processorOptions: { mode: "messageport", capturePoolSize: 1 },
  });
  const hostMsgs = [];
  proc._hostPort.on("message", (d) => hostMsgs.push(d));
  proc._hostPort.postMessage({ t: "set-capture", enabled: true, channels: 2 });
  await new Promise((r) => setTimeout(r, 10));

  const outL = new Float32Array(128);
  const outR = new Float32Array(128);
  const staleL = new Float32Array(128).fill(0.85);
  const staleR = new Float32Array(128).fill(-0.85);
  proc.process([[staleL, staleR]], [[outL, outR]]);
  proc.process([[staleL, staleR]], [[outL, outR]]);
  await new Promise((r) => setTimeout(r, 10));
  assert.equal(hostMsgs.length, 1);
  assert.equal(hostMsgs[0].t, "mic-chunk");
  assert.equal(hostMsgs[0].channels, 2);
  const usedBuf = hostMsgs.shift().buf;

  // Exhausted for 1 quantum (128 frames):
  const dropQ = new Float32Array(128).fill(0.5);
  proc.process([[dropQ, dropQ]], [[outL, outR]]);
  assert.equal(proc.capDroppedFrames, 128, "expected exact 128 dropped frames on 1-quantum exhaustion");

  // Undersized buffer ignored; valid recycle on direct _hostPort reports 128 drops:
  proc._hostPort.postMessage({ t: "mic-recycle", buf: new ArrayBuffer(32) });
  proc._hostPort.postMessage({ t: "mic-recycle", buf: usedBuf }, [usedBuf]);
  await new Promise((r) => setTimeout(r, 10));
  assert.equal(hostMsgs.length, 1);
  assert.deepEqual(hostMsgs.shift(), { t: "mic-drop", dropped: 128 });

  // Next 2 quanta (0.25 L, -0.50 R) must contain ZERO stale 0.85/-0.85 samples:
  const freshL = new Float32Array(128).fill(0.25);
  const freshR = new Float32Array(128).fill(-0.50);
  proc.process([[freshL, freshR]], [[outL, outR]]);
  proc.process([[freshL, freshR]], [[outL, outR]]);
  await new Promise((r) => setTimeout(r, 10));
  assert.equal(hostMsgs.length, 1);
  const f32 = new Float32Array(hostMsgs[0].buf);
  for (let i = 0; i < 256; i++) {
    assert.ok(Math.abs(f32[i * 2] - 0.25) < 1e-5, `stale L sample at ${i}: ${f32[i * 2]}`);
    assert.ok(Math.abs(f32[i * 2 + 1] + 0.50) < 1e-5, `stale R sample at ${i}: ${f32[i * 2 + 1]}`);
  }
  const bufBack = hostMsgs.shift().buf;
  proc._hostPort.postMessage({ t: "mic-recycle", buf: bufBack }, [bufBack]);
  proc._hostPort.postMessage({ t: "set-capture", enabled: false, channels: 1 });
  await new Promise((r) => setTimeout(r, 10));
  proc.process([[freshL, freshR]], [[outL, outR]]);
  proc.process([[freshL, freshR]], [[outL, outR]]);
  await new Promise((r) => setTimeout(r, 10));
  assert.equal(hostMsgs.length, 0, "set-capture enabled=false must stop posting mic-chunks");
  proc.port.close();
  proc._hostPort.close();
  console.log("PASS worklet mid-batch recycle zero-stale-splice, stereo, direct-port fallback, and set-capture=false");
}

// 2. cmd/ntaudio-wasm non-48 kHz (96 kHz) configureMic EngineRate resampling + sessionGen guard + stopEngine reset:
{
  const controlSAB = new SharedArrayBuffer(16);
  const sampleSAB = new SharedArrayBuffer(16384 * 2 * 4);
  const proc96 = new RegisteredProcessor({
    processorOptions: { mode: "sab", capacityFrames: 16384, controlSAB, sampleSAB },
  });
  assert.equal(
    wasmApi.init({
      mode: "sab",
      sampleRate: 96000,
      initialState: "running",
      outputLatencySec: 128 / 96000,
      capacityFrames: 16384,
      controlInt32: new Int32Array(controlSAB),
      sampleBytes: new Uint8Array(sampleSAB),
      onRequestState: () => {},
    }).ok,
    true
  );

  // Configure mic at 96 kHz with sessionGen=2; verify stale sessionGen=1 configureMic(false) is ignored,
  // while disableMicrophone() with newer sessionGen=3 disables the mic and blocks late sessionGen=2 enable!
  assert.equal(wasmApi.configureMic(true, 96000, 1, 1.0, 2).ok, true);
  const staleRes = wasmApi.configureMic(false, 0, 1, 0, 1);
  assert.equal(staleRes.ignored, true, "stale sessionGen configureMic(false) must be ignored!");
  assert.equal(wasmApi.status().micEnabled, true, "stale sessionGen configureMic(false) disabled active mic!");

  assert.equal(wasmApi.configureMic(false, 0, 1, 0, 3).ok, true, "newer disableGen configureMic(false) must succeed!");
  assert.equal(wasmApi.status().micEnabled, false, "newer disableGen configureMic(false) failed to disable mic!");
  assert.equal(wasmApi.configureMic(true, 96000, 1, 1.0, 2).ok, false, "superseded sessionGen=2 enable must be rejected after disableGen=3!");
  assert.equal(wasmApi.configureMic(true, 96000, 1, 1.0, 4).ok, true, "fresh sessionGen=4 enable must succeed!");
  // Stale sessionGen=2 setMicMonitorGain(0) MUST NOT mute active sessionGen=4 (monitorGain=1.0):
  assert.equal(wasmApi.setMicMonitorGain(0, 2), false, "stale sessionGen setMicMonitorGain must be ignored!");
  assert.equal(wasmApi.setMicMonitorGain(1.0, 4), true, "matching sessionGen setMicMonitorGain must succeed!");

  // Inject 200 ms of 440 Hz sine sampled at 96 kHz (19,200 frames) and verify 96 kHz output plays at 440 Hz (not 220 Hz!):
  const mic96 = new Float32Array(480);
  let ph = 0;
  for (let b = 0; b < 40; b++) {
    for (let i = 0; i < 480; i++) {
      mic96[i] = 0.5 * Math.sin((2 * Math.PI * 440 * ph) / 96000);
      ph++;
    }
    wasmApi.injectMicBytes(new Uint8Array(mic96.buffer), 1);
  }
  const outL = new Float32Array(128);
  const outR = new Float32Array(128);
  // Drain initial prefill, then capture 8,192 device frames @ 96 kHz:
  for (let q = 0; q < 30; q++) {
    proc96.process([], [[outL, outR]]);
    wasmApi.reportWorkletClock(q * 128, 0);
  }
  const captured = new Float32Array(8192);
  for (let q = 0; q < 64; q++) {
    proc96.process([], [[outL, outR]]);
    captured.set(outL, q * 128);
    wasmApi.reportWorkletClock((30 + q) * 128, 0);
  }
  let crossings = 0;
  let firstC = -1;
  let lastC = -1;
  for (let i = 1; i < captured.length; i++) {
    if (captured[i - 1] <= 0 && captured[i] > 0) {
      if (firstC < 0) firstC = i;
      else {
        lastC = i;
        crossings++;
      }
    }
  }
  const measuredHz = (crossings * 96000) / (lastC - firstC);
  assert.ok(Math.abs(measuredHz - 440) < 12, `96 kHz mic monitor pitch-shifted to ${measuredHz.toFixed(1)} Hz, want ~440 Hz!`);

  wasmApi.stopEngine();
  const stAfterStop = wasmApi.status();
  assert.equal(stAfterStop.micEnabled, false);
  assert.equal(stAfterStop.micPeak, 0, "stopEngine failed to reset micPeak!");
  assert.equal(stAfterStop.micRMS, 0, "stopEngine failed to reset micRMS!");
  assert.equal(stAfterStop.micDroppedFrames, 0, "stopEngine failed to reset micDroppedFrames!");
  proc96.port.close();
  proc96._hostPort.close();
  console.log(`PASS 96 kHz WASM mic monitor pitch (${measuredHz.toFixed(1)} Hz), sessionGen guard, and stopEngine reset`);
}

// 3. Direct execution of web/src/ntaudio-worker.js message & micPort handlers:
{
  const workerSrc = readFileSync(resolve(repoRoot, "web/src/ntaudio-worker.js"), "utf8");
  const replies = [];
  const spyCalls = [];
  let stopCount = 0;
  const fakeWasmApi = {
    init(opts) {
      spyCalls.push({ fn: "init", mode: opts.mode, sr: opts.sampleRate });
      return { ok: true };
    },
    configureMic(enabled, sampleRate, channels, monitorGain, sessionGen) {
      spyCalls.push({ fn: "configureMic", enabled, sampleRate, channels, monitorGain, sessionGen });
      return { ok: true };
    },
    setMicMonitorGain(gain, sessionGen) {
      spyCalls.push({ fn: "setMicMonitorGain", gain, sessionGen });
      return true;
    },
    injectMicBytes(u8, channels) {
      spyCalls.push({ fn: "injectMicBytes", byteLength: u8.byteLength, firstFloat: new Float32Array(u8.buffer, u8.byteOffset, 1)[0], channels });
    },
    reportMicDroppedFrames(dropped) {
      spyCalls.push({ fn: "reportMicDroppedFrames", dropped });
    },
    reportWorkletClock(r, u) {
      spyCalls.push({ fn: "reportWorkletClock", r, u });
    },
    stopEngine() {
      stopCount++;
    },
  };

  const selfScope = {
    onmessage: null,
    postMessage(msg) {
      replies.push(msg);
    },
  };
  const ctx = vm.createContext({
    self: selfScope,
    Uint8Array,
    Int32Array,
    Float32Array,
    ArrayBuffer,
    SharedArrayBuffer,
    Promise,
    Number,
    Boolean,
    String,
    Error,
    Math,
    WebAssembly: {
      instantiateStreaming: null,
      async instantiate() {
        return { instance: {} };
      },
    },
    async fetch(url) {
      if (String(url).includes("wasm_exec")) {
        return {
          ok: true,
          status: 200,
          async text() {
            return `globalThis.Go = class { constructor() { this.importObject = {}; } run() { globalThis.__ntaudioOnWasmReady(__injectedWasmApi); } };`;
          },
        };
      }
      return {
        ok: true,
        status: 200,
        async arrayBuffer() {
          return new ArrayBuffer(8);
        },
      };
    },
  });
  ctx.globalThis = ctx;
  ctx.__injectedWasmApi = fakeWasmApi;
  vm.runInContext(workerSrc, ctx);

  let nextId = 1;
  const sendCmd = async (cmd, payload) => {
    const id = nextId++;
    selfScope.onmessage({ data: { id, cmd, payload } });
    for (let i = 0; i < 50; i++) {
      const hit = replies.find((m) => m.id === id);
      if (hit) return hit;
      await new Promise((r) => setTimeout(r, 2));
    }
    throw new Error(`Timed out waiting for worker reply to ${cmd}`);
  };

  const wklCh = new MessageChannel();
  const bootReply = await sendCmd("boot", {
    wasmExecUrl: "wasm_exec.js",
    wasmUrl: "ntaudio.wasm",
    mode: "messageport",
    sampleRate: 48000,
    initialState: "running",
    workletPort: wklCh.port2,
  });
  assert.equal(bootReply.ok, true);

  const micCh = new MessageChannel();
  const recycled = [];
  micCh.port1.onmessage = (ev) => {
    if (ev.data && ev.data.t === "mic-recycle") recycled.push(ev.data.buf);
  };
  assert.equal((await sendCmd("attachMicPort", { port: micCh.port2 })).ok, true);

  const cfgReply = await sendCmd("configureMic", {
    enabled: true,
    sampleRate: 44100,
    channels: 2,
    monitorGain: 0.75,
    sessionGen: 7,
  });
  assert.equal(cfgReply.ok, true);
  assert.deepEqual(spyCalls.find((c) => c.fn === "configureMic"), {
    fn: "configureMic",
    enabled: true,
    sampleRate: 44100,
    channels: 2,
    monitorGain: 0.75,
    sessionGen: 7,
  });

  assert.equal((await sendCmd("setMicMonitorGain", { gain: 0.35, sessionGen: 7 })).ok, true);
  assert.deepEqual(spyCalls.find((c) => c.fn === "setMicMonitorGain"), {
    fn: "setMicMonitorGain",
    gain: 0.35,
    sessionGen: 7,
  });

  // Send stereo mic-chunk with oversized frames field to verify Math.min clamping + recycling:
  const testBuf = new Float32Array([0.25, -0.25, 0.5, -0.5]).buffer;
  micCh.port1.postMessage({ t: "mic-chunk", buf: testBuf, frames: 9999, channels: 2 }, [testBuf]);
  micCh.port1.postMessage({ t: "mic-drop", dropped: 384 });
  for (let i = 0; i < 40 && (recycled.length < 1 || !spyCalls.some((c) => c.fn === "reportMicDroppedFrames")); i++) {
    await new Promise((r) => setTimeout(r, 5));
  }
  assert.equal(recycled.length, 1, "ntaudio-worker.js must recycle mic-chunk ArrayBuffer back to micPort");
  assert.equal(recycled[0].byteLength, 16);
  const injCall = spyCalls.find((c) => c.fn === "injectMicBytes");
  assert.ok(injCall, "ntaudio-worker.js must forward mic-chunk to wasmApi.injectMicBytes");
  assert.equal(injCall.byteLength, 16, "ntaudio-worker.js must clamp frames*ch*4 to buf.byteLength");
  assert.equal(injCall.channels, 2);
  assert.equal(injCall.firstFloat, 0.25);
  assert.deepEqual(spyCalls.find((c) => c.fn === "reportMicDroppedFrames"), {
    fn: "reportMicDroppedFrames",
    dropped: 384,
  });

  assert.equal((await sendCmd("dispose", {})).ok, true);
  assert.equal(stopCount, 1, "dispose must call wasmApi.stopEngine()");
  micCh.port1.close();
  wklCh.port1.close();
  console.log("PASS ntaudio-worker.js direct message, micPort recycle, drop reporting, sessionGen, and dispose");
}

// 4. Verify generated web/dist/index.d.ts is pure declarations (zero runtime bodies, zero duplicate exports):
{
  const dts = readFileSync(resolve(repoRoot, "web/dist/index.d.ts"), "utf8");
  const stripped = stripTypeScriptTypes(dts, { mode: "strip" })
    .replace(/\/\*[\s\S]*?\*\//g, "")
    .replace(/\/\/[^\n]*/g, "")
    .trim();
  assert.equal(stripped, "", `web/dist/index.d.ts leaked executable JS:\n${stripped.slice(0, 200)}`);
  assert.match(dts, /export declare function fetchWithCacheAndProgress\(/);
  assert.match(dts, /export declare function createNtAudio\(opts\?: CreateNtAudioOptions\): Promise<NtAudioInstance>;/);
  const createMatches = dts.match(/\bcreateNtAudio\b/g) || [];
  assert.equal(createMatches.length, 1, `expected exactly 1 createNtAudio declaration in index.d.ts, got ${createMatches.length}`);
  assert.equal(dts.includes("computeOpfsCacheKey"), false, "private helper computeOpfsCacheKey leaked into index.d.ts");
  assert.equal(dts.includes("toArrayBuffer"), false, "private helper toArrayBuffer leaked into index.d.ts");
  console.log("PASS web/dist/index.d.ts pure declaration surface");
}

// 5. Verify web/package.json public npm / GitHub Packages distribution surface:
{
  const pkgJson = JSON.parse(readFileSync(resolve(repoRoot, "web/package.json"), "utf8"));
  assert.equal(pkgJson.name, "@nimbleterminal/ntaudio", "web/package.json must use '@nimbleterminal/ntaudio' name");
  assert.equal(Boolean(pkgJson.private), false, "web/package.json must not set private: true");
  assert.equal(pkgJson.license, "MIT");
  assert.equal(pkgJson.publishConfig?.access, "public");
  const expectedFiles = [
    pkgJson.main,
    pkgJson.module,
    pkgJson.types,
    pkgJson.exports?.["."]?.types,
    pkgJson.exports?.["."]?.import,
    pkgJson.exports?.["."]?.default,
    pkgJson.exports?.["./worklet"],
    pkgJson.exports?.["./worker"],
    pkgJson.exports?.["./ntaudio.wasm"],
    pkgJson.exports?.["./wasm_exec.js"],
    "./README.md",
    "./LICENSE",
    "./THIRD_PARTY_NOTICES.md",
  ];
  for (const rel of expectedFiles) {
    assert.equal(typeof rel, "string", "missing export path in web/package.json");
    const abs = resolve(repoRoot, "web", rel);
    const buf = readFileSync(abs);
    assert.ok(buf.length > 0, `expected non-empty packaged file ${abs}`);
  }
  console.log("PASS web/package.json public npm distribution surface");
}

process.exit(0);
