// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

// Dedicated Web Worker hosting Go cmd/ntaudio-wasm off the page's main thread
// so synthesis and Go GC never contend with layout, DOM, or NT3D rendering.

let wasmApi = null;
let workletPort = null;
let micPort = null;
let msgQueue = Promise.resolve();

async function loadGoRuntime(wasmExecUrl, wasmUrl) {
  // Execute Go's wasm_exec.js shim in Worker global scope:
  const execResp = await fetch(wasmExecUrl);
  if (!execResp.ok) {
    throw new Error(`Failed to fetch wasm_exec.js (${execResp.status})`);
  }
  const execCode = await execResp.text();
  (0, eval)(execCode);

  const go = new globalThis.Go();
  const readyPromise = new Promise((resolve) => {
    globalThis.__ntaudioOnWasmReady = (api) => resolve(api);
  });

  let result;
  if (WebAssembly.instantiateStreaming) {
    try {
      result = await WebAssembly.instantiateStreaming(fetch(wasmUrl), go.importObject);
    } catch {
      const wasmBytes = await (await fetch(wasmUrl)).arrayBuffer();
      result = await WebAssembly.instantiate(wasmBytes, go.importObject);
    }
  } else {
    const wasmBytes = await (await fetch(wasmUrl)).arrayBuffer();
    result = await WebAssembly.instantiate(wasmBytes, go.importObject);
  }

  // Run Go main() asynchronously (it blocks on `select {}` after registering __ntaudioWasm):
  go.run(result.instance);
  return await readyPromise;
}

self.onmessage = (ev) => {
  const msg = ev.data;
  if (!msg || typeof msg !== "object") return;
  msgQueue = msgQueue.then(() => handleWorkerMessage(msg)).catch(() => {});
};

async function handleWorkerMessage(msg) {
  const { id, cmd, payload } = msg;

  const reply = (res, err) => {
    if (err) {
      self.postMessage({ id, ok: false, error: String(err && err.message ? err.message : err) });
    } else {
      self.postMessage({ id, ok: true, result: res });
    }
  };

  try {
    if (cmd !== "boot" && cmd !== "dispose" && !wasmApi) {
      if (cmd === "setContextState" || cmd === "notifyVisibility") {
        reply(false);
        return;
      }
      throw new Error("WASM runtime not initialized");
    }
    switch (cmd) {
      case "boot": {
        wasmApi = await loadGoRuntime(payload.wasmExecUrl, payload.wasmUrl);
        if (payload.workletPort) {
          workletPort = payload.workletPort;
          workletPort.onmessage = (pev) => {
            const d = pev.data;
            if (!d || !wasmApi) return;
            if (d.t === "clk") {
              wasmApi.reportWorkletClock(d.r, d.u);
            } else if (d.t === "mic-chunk" && d.buf) {
              const ch = d.channels === 2 ? 2 : 1;
              const byteLen = d.frames ? Math.min(d.frames * ch * 4, d.buf.byteLength) : d.buf.byteLength;
              wasmApi.injectMicBytes(new Uint8Array(d.buf, 0, byteLen), ch);
              workletPort.postMessage({ t: "mic-recycle", buf: d.buf }, [d.buf]);
            } else if (d.t === "mic-drop" && d.dropped > 0 && wasmApi.reportMicDroppedFrames) {
              wasmApi.reportMicDroppedFrames(d.dropped);
            }
          };
        }

        const initOpts = {
          mode: payload.mode,
          sampleRate: payload.sampleRate,
          initialState: payload.initialState,
          outputLatencySec: payload.outputLatencySec || 0,
          capacityFrames: payload.capacityFrames || 16384,
          onRequestState: (wantState) => {
            self.postMessage({ event: "request-context-state", state: wantState });
          },
        };
        if (payload.mode === "sab") {
          initOpts.controlInt32 = new Int32Array(payload.controlSAB);
          initOpts.sampleBytes = new Uint8Array(payload.sampleSAB);
        } else {
          initOpts.postChunk = (arrayBuf, frames) => {
            if (workletPort) {
              workletPort.postMessage({ t: "chunk", buf: arrayBuf, frames }, [arrayBuf]);
            }
          };
        }
        const res = wasmApi.init(initOpts);
        if (!res || !res.ok) {
          throw new Error((res && res.error) || "wasm init failed");
        }
        reply(res);
        break;
      }

      case "loadSoundFont": {
        const u8 = new Uint8Array(payload.bytes);
        const res = wasmApi.loadSoundFont(u8, payload.maxPolyphony || 192);
        if (!res || !res.ok) throw new Error((res && res.error) || "loadSoundFont failed");
        reply(res);
        break;
      }

      case "loadMIDI": {
        const u8 = new Uint8Array(payload.bytes);
        const res = wasmApi.loadMIDI(u8, Boolean(payload.trimSilence));
        if (!res || !res.ok) throw new Error((res && res.error) || "loadMIDI failed");
        reply(res);
        break;
      }

      case "loadBuiltinDemo": {
        const res = wasmApi.loadBuiltinDemo();
        if (!res || !res.ok) throw new Error((res && res.error) || "loadBuiltinDemo failed");
        reply(res);
        break;
      }

      case "play":
        reply(wasmApi.play());
        break;
      case "pause":
        reply(wasmApi.pause());
        break;
      case "stop":
        reply(wasmApi.stop());
        break;
      case "seek":
        reply(wasmApi.seek(payload.seconds));
        break;
      case "setLoop":
        reply(wasmApi.setLoop(payload.startSec, payload.endSec, payload.enabled));
        break;
      case "setRate":
        reply(wasmApi.setRate(payload.rate));
        break;
      case "noteOn":
        reply(wasmApi.noteOn(payload.channel || 0, payload.key, payload.velocity));
        break;
      case "noteOff":
        reply(wasmApi.noteOff(payload.channel || 0, payload.key));
        break;
      case "cc":
        reply(wasmApi.cc(payload.channel || 0, payload.controller, payload.value));
        break;
      case "injectMidiBytes": {
        const u8 = new Uint8Array(payload.bytes);
        reply(wasmApi.injectMidiBytes(u8));
        break;
      }
      case "connectOsc": {
        await wasmApi.connectOsc(payload.wsUrl);
        reply(true);
        break;
      }
      case "disconnectOsc":
        reply(wasmApi.disconnectOsc());
        break;
      case "sendOscBytes": {
        const u8 = new Uint8Array(payload.bytes);
        reply(wasmApi.sendOscBytes(u8));
        break;
      }
      case "setContextState":
        reply(wasmApi.setContextState(payload.state, payload.outputLatencySec || 0));
        break;
      case "notifyVisibility":
        reply(wasmApi.notifyVisibility(Boolean(payload.hidden)));
        break;
      case "status":
        reply(wasmApi.status());
        break;
      case "attachMicPort": {
        if (micPort) {
          try {
            micPort.close();
          } catch {}
        }
        micPort = payload.port || null;
        if (micPort) {
          micPort.onmessage = (pev) => {
            const d = pev.data;
            if (d && d.t === "mic-chunk" && d.buf && wasmApi) {
              const ch = d.channels === 2 ? 2 : 1;
              const byteLen = d.frames ? Math.min(d.frames * ch * 4, d.buf.byteLength) : d.buf.byteLength;
              wasmApi.injectMicBytes(new Uint8Array(d.buf, 0, byteLen), ch);
              micPort.postMessage({ t: "mic-recycle", buf: d.buf }, [d.buf]);
            } else if (d && d.t === "mic-drop" && d.dropped > 0 && wasmApi && wasmApi.reportMicDroppedFrames) {
              wasmApi.reportMicDroppedFrames(d.dropped);
            }
          };
        }
        reply(true);
        break;
      }
      case "configureMic": {
        const res = wasmApi.configureMic(
          Boolean(payload.enabled),
          Number(payload.sampleRate || 48000),
          Number(payload.channels || 1),
          Number(payload.monitorGain || 0),
          Number(payload.sessionGen || 0)
        );
        if (!res || !res.ok) throw new Error((res && res.error) || "configureMic failed");
        reply(res);
        break;
      }
      case "setMicMonitorGain":
        reply(wasmApi.setMicMonitorGain(Number(payload.gain || 0), Number(payload.sessionGen || 0)));
        break;
      case "enablePianoScene": {
        const res = wasmApi.enablePianoScene();
        if (!res || !res.ok) throw new Error((res && res.error) || "enablePianoScene failed");
        reply(res);
        break;
      }
      case "stepPianoScene": {
        const res = wasmApi.stepPianoScene(
          Number(payload.azimuthDeg || 0),
          Number(payload.radiusM || 2.8),
          Number(payload.headYawDeg || 0)
        );
        if (!res || !res.ok) throw new Error((res && res.error) || "stepPianoScene failed");
        reply(res);
        break;
      }
      case "dispose":
        if (micPort) {
          try {
            micPort.close();
          } catch {}
          micPort = null;
        }
        if (workletPort) {
          try {
            workletPort.close();
          } catch {}
          workletPort = null;
        }
        if (wasmApi) wasmApi.stopEngine();
        reply(true);
        break;
      default:
        throw new Error(`Unknown worker command: ${cmd}`);
    }
  } catch (err) {
    reply(null, err);
  }
}
