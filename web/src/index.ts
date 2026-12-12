// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

export type TransportMode = "sab" | "messageport";
export type AudioState = "suspended" | "running" | "closed";

export interface SoundFontProgress {
  loaded: number;
  total: number;
  cached: boolean;
}

export interface CreateNtAudioOptions {
  wasmUrl?: string;
  wasmExecUrl?: string;
  workerUrl?: string;
  workletUrl?: string;
  soundfontUrl?: string;
  cacheName?: string;
  maxPolyphony?: number;
  forceMessagePort?: boolean;
  ringCapacityFrames?: number;
  onProgress?: (p: SoundFontProgress) => void;
  onStateChange?: (state: AudioState) => void;
}

export interface MidiNoteVisualEvent {
  t: number;
  on: boolean;
  ch: number;
  key: number;
  vel: number;
}

export interface LoadedMidiInfo {
  durationSec: number;
  eventCount: number;
  noteCount: number;
  events: MidiNoteVisualEvent[];
}

export interface NtAudioStatus {
  state: AudioState;
  mode: TransportMode;
  playing: boolean;
  loopEnabled: boolean;
  rate: number;
  positionSec: number;
  durationSec: number;
  audibleSec: number;
  playedFrames: number;
  renderAheadMs: number;
  latencyMs: number;
  underruns: number;
  oscPackets?: number;
  peakL: number;
  peakR: number;
  rmsL: number;
  rmsR: number;
  micEnabled?: boolean;
  micPeak?: number;
  micRMS?: number;
  micDroppedFrames?: number;
}

export interface MicrophoneOptions {
  deviceId?: string;
  channels?: 1 | 2;
  echoCancellation?: boolean;
  noiseSuppression?: boolean;
  autoGainControl?: boolean;
  monitorGain?: number;
}

export interface MicrophoneSession {
  readonly deviceId: string;
  readonly label: string;
  readonly sampleRate: number;
  readonly active: boolean;
  setMonitorGain(gain: number): Promise<void>;
  pause(): Promise<void>;
  resume(): Promise<void>;
  close(): Promise<void>;
}

export interface WebMidiPortSummary {
  id: string;
  name: string;
  manufacturer: string;
  state: string;
}

export interface WebMidiSession {
  inputs: WebMidiPortSummary[];
  outputs: WebMidiPortSummary[];
  send(portId: string, bytes: Uint8Array): void;
  close(): void;
}

export interface WorkletTapCapture {
  mode: TransportMode;
  startFrame: number;
  frames: number;
  totalPlayedFrames: number;
  underruns: number;
  left: Float32Array;
  right: Float32Array;
}

export interface NtAudioInstance {
  readonly mode: TransportMode;
  readonly state: AudioState;
  readonly sampleRate: number;
  readonly needsUserGesture: boolean;

  resume(): Promise<AudioState>;
  suspend(): Promise<AudioState>;
  loadSoundFont(source: string | ArrayBuffer | Uint8Array): Promise<{ name: string; presetCount: number }>;
  loadMidi(source: string | ArrayBuffer | Uint8Array, opts?: { trimSilence?: boolean }): Promise<LoadedMidiInfo>;
  loadBuiltinDemo(): Promise<LoadedMidiInfo>;

  play(): Promise<void>;
  pause(): Promise<void>;
  stop(): Promise<void>;
  seek(seconds: number): Promise<void>;
  setLoop(startSec: number, endSec: number, enabled: boolean): Promise<boolean>;
  setRate(rate: number): Promise<void>;

  noteOn(key: number, velocity?: number, channel?: number): Promise<void>;
  noteOff(key: number, channel?: number): Promise<void>;
  cc(controller: number, value: number, channel?: number): Promise<void>;
  injectMidiBytes(bytes: Uint8Array): Promise<boolean>;
  enableWebMidi(opts?: { sysex?: boolean; onPortsChange?: (inputs: WebMidiPortSummary[], outputs: WebMidiPortSummary[]) => void }): Promise<WebMidiSession>;
  enableMicrophone(opts?: MicrophoneOptions): Promise<MicrophoneSession>;
  disableMicrophone(): Promise<void>;

  connectOsc(wsUrl: string): Promise<void>;
  disconnectOsc(): Promise<void>;
  sendOsc(packet: Uint8Array | ArrayBuffer): Promise<boolean>;

  enablePianoScene(): Promise<{ keys: Array<{ midi: number; black: boolean; x: number; w: number; l: number; h: number }> }>;
  stepPianoScene(azimuthDeg: number, radiusM: number, headYawDeg: number): Promise<{
    playing: boolean;
    positionSec: number;
    durationSec: number;
    audibleSec: number;
    activeKeyCount: number;
    keyAngles: Float32Array;
    pedalSoft: number;
    pedalSostenuto: number;
    pedalSustain: number;
    emitterGain: number;
    peakL: number;
    peakR: number;
    eventsSynced: number;
    maxSyncErrorMs: number;
  }>;

  getStatus(): Promise<NtAudioStatus>;
  captureWorkletTap(durationMs: number): Promise<WorkletTapCapture>;
  simulateVisibilityChange(hidden: boolean): Promise<void>;
  dispose(): Promise<void>;
}

async function computeOpfsCacheKey(absUrl: string): Promise<string> {
  const bytes = new TextEncoder().encode(absUrl);
  if (globalThis.crypto?.subtle?.digest) {
    try {
      const digest = new Uint8Array(await globalThis.crypto.subtle.digest("SHA-256", bytes));
      let hex = "";
      for (let i = 0; i < digest.length; i++) {
        hex += digest[i].toString(16).padStart(2, "0");
      }
      return "ntaudio_sf2_" + hex;
    } catch {
      // Fall back to deterministic full-URL hash if SubtleCrypto rejects.
    }
  }
  let h1 = 0x811c9dc5 >>> 0;
  let h2 = 0x01000193 >>> 0;
  for (let i = 0; i < bytes.length; i++) {
    const b = bytes[i];
    h1 = Math.imul(h1 ^ b, 0x01000193) >>> 0;
    h2 = Math.imul(h2 ^ ((b + i) & 0xff), 0x85ebca6b) >>> 0;
  }
  return (
    "ntaudio_sf2_" +
    h1.toString(16).padStart(8, "0") +
    h2.toString(16).padStart(8, "0") +
    "_" +
    bytes.length.toString(16)
  );
}

export async function fetchWithCacheAndProgress(
  url: string,
  cacheName: string,
  onProgress?: (p: SoundFontProgress) => void
): Promise<ArrayBuffer> {
  const absUrl = new URL(url, globalThis.location?.href || "http://localhost/").href;

  // 1. Check Cache API first (separate from WASM module caching):
  if (typeof caches !== "undefined") {
    try {
      const cache = await caches.open(cacheName);
      const hit = await cache.match(absUrl);
      if (hit) {
        const buf = await hit.arrayBuffer();
        onProgress?.({ loaded: buf.byteLength, total: buf.byteLength, cached: true });
        return buf;
      }
    } catch {
      // Cache API unavailable (e.g. non-secure origin); fall back to OPFS / network.
    }
  }

  // 2. Check Origin Private File System (OPFS) fallback cache:
  const opfsKey = await computeOpfsCacheKey(absUrl);
  if (navigator?.storage?.getDirectory) {
    try {
      const root = await navigator.storage.getDirectory();
      const fh = await root.getFileHandle(opfsKey);
      const file = await fh.getFile();
      if (file.size > 0) {
        const buf = await file.arrayBuffer();
        onProgress?.({ loaded: buf.byteLength, total: buf.byteLength, cached: true });
        return buf;
      }
    } catch {
      // Miss in OPFS.
    }
  }

  // 3. Stream from network with byte-level progress reporting:
  const resp = await fetch(absUrl);
  if (!resp.ok) {
    throw new Error(`Failed to fetch SoundFont ${url}: HTTP ${resp.status}`);
  }
  const total = Number(resp.headers.get("content-length") || 0);
  let fullBytes: Uint8Array;

  if (resp.body && typeof resp.body.getReader === "function") {
    const reader = resp.body.getReader();
    const chunks: Uint8Array[] = [];
    let loaded = 0;
    while (true) {
      const { done, value } = await reader.read();
      if (done) break;
      if (value) {
        chunks.push(value);
        loaded += value.byteLength;
        onProgress?.({ loaded, total, cached: false });
      }
    }
    fullBytes = new Uint8Array(loaded);
    let off = 0;
    for (const c of chunks) {
      fullBytes.set(c, off);
      off += c.byteLength;
    }
  } else {
    fullBytes = new Uint8Array(await resp.arrayBuffer());
    onProgress?.({ loaded: fullBytes.byteLength, total: fullBytes.byteLength, cached: false });
  }

  // Persist into Cache API, falling back to OPFS if Cache API is unavailable or throws:
  let cachedInStorage = false;
  if (typeof caches !== "undefined") {
    try {
      const cache = await caches.open(cacheName);
      await cache.put(absUrl, new Response(fullBytes.slice(), { headers: { "Content-Type": "application/octet-stream" } }));
      cachedInStorage = true;
    } catch {
      // Fall back to OPFS when Cache API throws (e.g. quota, opaque origin, or restricted context).
    }
  }
  if (!cachedInStorage && navigator?.storage?.getDirectory) {
    try {
      const root = await navigator.storage.getDirectory();
      const fh = await root.getFileHandle(opfsKey, { create: true });
      const writable = await (fh as unknown as { createWritable: () => Promise<{ write: (b: Uint8Array) => Promise<void>; close: () => Promise<void> }> }).createWritable();
      await writable.write(fullBytes);
      await writable.close();
    } catch {
      // Ignore OPFS write errors.
    }
  }

  return fullBytes.buffer as ArrayBuffer;
}

function toArrayBuffer(input: ArrayBuffer | Uint8Array): ArrayBuffer {
  if (input instanceof ArrayBuffer) {
    return input.slice(0);
  }
  return input.buffer.slice(input.byteOffset, input.byteOffset + input.byteLength) as ArrayBuffer;
}

export async function createNtAudio(opts?: CreateNtAudioOptions): Promise<NtAudioInstance> {
  const cfg = opts ?? {};
  const baseUrl = new URL(import.meta.url);
  const wasmUrl = cfg.wasmUrl
    ? new URL(cfg.wasmUrl, globalThis.location?.href || baseUrl.href).href
    : new URL("./ntaudio.wasm", baseUrl).href;
  const wasmExecUrl = cfg.wasmExecUrl
    ? new URL(cfg.wasmExecUrl, globalThis.location?.href || baseUrl.href).href
    : new URL("wasm_exec.js", wasmUrl).href;
  const workerUrl = cfg.workerUrl
    ? new URL(cfg.workerUrl, globalThis.location?.href || baseUrl.href).href
    : new URL("./ntaudio-worker.js", baseUrl).href;
  const workletUrl = cfg.workletUrl
    ? new URL(cfg.workletUrl, globalThis.location?.href || baseUrl.href).href
    : new URL("./ntaudio-worklet.js", baseUrl).href;

  const canUseSAB =
    !cfg.forceMessagePort &&
    Boolean(globalThis.crossOriginIsolated) &&
    typeof SharedArrayBuffer !== "undefined" &&
    typeof Atomics !== "undefined";

  const mode: TransportMode = canUseSAB ? "sab" : "messageport";
  const MAX_RING_CAPACITY_FRAMES = 262144; // ~5.46s stereo float32 (~2 MiB)
  const rawCap = Number(cfg.ringCapacityFrames);
  const targetCap =
    Number.isFinite(rawCap) && rawCap > 0
      ? Math.min(MAX_RING_CAPACITY_FRAMES, Math.max(256, Math.floor(rawCap)))
      : 16384;
  let ringCapacityFrames = 256;
  while (ringCapacityFrames < targetCap) {
    ringCapacityFrames *= 2;
  }

  const AudioCtx = globalThis.AudioContext || (globalThis as unknown as { webkitAudioContext: typeof AudioContext }).webkitAudioContext;
  const ctx = new AudioCtx({ sampleRate: 48000, latencyHint: "interactive" });
  let worker: Worker | undefined;
  let onVisChange: (() => void) | undefined;
  let disposed = false;
  let disposing = false;
  let disposePromise: Promise<void> | undefined;
  let midiReqGen = 0;
  let latestSucceededMidiGen = 0;
  const midiSessions: Array<{ close(): void }> = [];
  interface InternalMicSession {
    stopLocalAndMarkClosed(disableWorkletCapture: boolean): void;
    restoreWorkerState(): Promise<void>;
  }
  let nextMicAttemptId = 0;
  let latestSucceededMicAttemptId = 0;
  let cancelMicWatermarkId = 0;
  let workerMicConfigGen = 0;
  let lastAcceptedWorkerMicGen = 0;
  let currentMicSession: InternalMicSession | undefined;
  let micPortInitPromise: Promise<void> | undefined;
  const inFlightMicStreams = new Set<MediaStream>();
  const postGrantInitialAttempts = new Map<number, Promise<boolean>>();
  const activeTaps = new Set<(err: Error) => void>();

  const stopMediaStreamTracks = (ms: MediaStream | undefined) => {
    if (!ms) return;
    for (const tr of ms.getTracks()) {
      try {
        (tr as unknown as { onended: null }).onended = null;
      } catch {}
      try {
        tr.stop();
      } catch {}
    }
  };

  const stopAllInFlightMicStreams = () => {
    for (const ms of Array.from(inFlightMicStreams)) {
      inFlightMicStreams.delete(ms);
      stopMediaStreamTracks(ms);
    }
  };

  const closeAllMidiSessions = () => {
    for (const ms of midiSessions.splice(0, midiSessions.length)) {
      try {
        ms.close();
      } catch {
        // Ignore close errors.
      }
    }
  };

  const abortAllTaps = (reason: string) => {
    const err = new Error(reason);
    for (const cancel of Array.from(activeTaps)) {
      activeTaps.delete(cancel);
      cancel(err);
    }
  };

  try {
    await ctx.audioWorklet.addModule(workletUrl);

    let controlSAB: SharedArrayBuffer | undefined;
    let sampleSAB: SharedArrayBuffer | undefined;
    let msgChannel: MessageChannel | undefined;

    if (mode === "sab") {
      controlSAB = new SharedArrayBuffer(16);
      sampleSAB = new SharedArrayBuffer(ringCapacityFrames * 2 * 4);
    } else {
      msgChannel = new MessageChannel();
    }

    const workletNode = new AudioWorkletNode(ctx, "ntaudio-worklet-processor", {
      numberOfInputs: 1,
      numberOfOutputs: 1,
      outputChannelCount: [2],
      processorOptions: {
        mode,
        capacityFrames: ringCapacityFrames,
        controlSAB,
        sampleSAB,
      },
    });

    if (msgChannel) {
      workletNode.port.postMessage({ t: "attach-worker-port", port: msgChannel.port1 }, [msgChannel.port1]);
    }

    const activeWorker = new Worker(workerUrl, { type: "module" });
    worker = activeWorker;
    let nextId = 1;
    const pending = new Map<number, { resolve: (v: unknown) => void; reject: (e: Error) => void }>();

    const rejectAllPending = (reason: string) => {
      const err = new Error(reason);
      for (const [, entry] of pending) {
        entry.reject(err);
      }
      pending.clear();
    };

    const callWorker = <T = unknown>(cmd: string, payload: Record<string, unknown> = {}, transfer: Transferable[] = []): Promise<T> => {
      if (disposed || (disposing && cmd !== "dispose")) {
        return Promise.reject(new Error("NtAudioInstance is disposed"));
      }
      const id = nextId++;
      return new Promise<T>((resolve, reject) => {
        pending.set(id, { resolve: resolve as (v: unknown) => void, reject });
        activeWorker.postMessage({ id, cmd, payload }, transfer);
      });
    };

    const mapState = (s: string): AudioState => {
      if (s === "running") return "running";
      if (s === "closed") return "closed";
      return "suspended";
    };

    const getOutputLatencySec = (): number => {
      const base = (ctx as unknown as { baseLatency?: number }).baseLatency || 0;
      const out = (ctx as unknown as { outputLatency?: number }).outputLatency || 0;
      return base + out;
    };

    activeWorker.onmessage = (ev) => {
      const data = ev.data;
      if (!data) return;
      if (data.event === "request-context-state") {
        if (data.state === "running" && ctx.state === "suspended") {
          ctx.resume().catch(() => {});
        } else if (data.state === "suspended" && ctx.state === "running") {
          ctx.suspend().catch(() => {});
        }
        return;
      }
      const entry = pending.get(data.id);
      if (!entry) return;
      pending.delete(data.id);
      if (data.ok) {
        entry.resolve(data.result);
      } else {
        entry.reject(new Error(data.error || "Worker error"));
      }
    };

    activeWorker.onerror = (ev) => {
      rejectAllPending(ev.message || "Worker runtime error");
    };

    let curState: AudioState = mapState(ctx.state);
    let lastNotifiedState: AudioState = curState;
    const notifyStateTransition = (next: AudioState) => {
      curState = next;
      if (next !== lastNotifiedState) {
        lastNotifiedState = next;
        cfg.onStateChange?.(next);
      }
    };
    ctx.onstatechange = () => {
      const next = mapState(ctx.state);
      curState = next;
      if (!disposed) {
        callWorker("setContextState", { state: next, outputLatencySec: getOutputLatencySec() }).catch(() => {});
      }
      notifyStateTransition(next);
    };

    const bootTransfer: Transferable[] = [];
    if (msgChannel) {
      bootTransfer.push(msgChannel.port2);
    }
    await callWorker(
      "boot",
      {
        wasmUrl,
        wasmExecUrl,
        mode,
        sampleRate: ctx.sampleRate,
        initialState: curState,
        outputLatencySec: getOutputLatencySec(),
        capacityFrames: ringCapacityFrames,
        controlSAB,
        sampleSAB,
        workletPort: msgChannel?.port2,
      },
      bootTransfer
    );

    onVisChange = () => {
      if (!disposed && typeof document !== "undefined") {
        callWorker("notifyVisibility", { hidden: document.visibilityState === "hidden" }).catch(() => {});
      }
    };
    if (typeof document !== "undefined") {
      document.addEventListener("visibilitychange", onVisChange);
    }

    const cacheName = cfg.cacheName || "ntaudio-soundfonts-v1";
    const maxPolyphony = cfg.maxPolyphony || 192;

    const loadSoundFont = async (source: string | ArrayBuffer | Uint8Array): Promise<{ name: string; presetCount: number }> => {
      const ab = typeof source === "string"
        ? await fetchWithCacheAndProgress(source, cacheName, cfg.onProgress)
        : toArrayBuffer(source);
      const wasRunning = ctx.state === "running";
      if (wasRunning) {
        await ctx.suspend().catch(() => {});
      }
      try {
        return await callWorker<{ name: string; presetCount: number }>("loadSoundFont", { bytes: ab, maxPolyphony }, [ab]);
      } finally {
        if (wasRunning && !disposed && (ctx.state as string) !== "closed") {
          await callWorker("setContextState", { state: "running", outputLatencySec: getOutputLatencySec() }).catch(() => {});
          await ctx.resume().catch(() => {});
        }
      }
    };

    if (cfg.soundfontUrl) {
      await loadSoundFont(cfg.soundfontUrl);
    }

    // Connect workletNode to destination only AFTER the Worker + SoundFont + initial
    // ring prefill are ready so autoplaying browsers (Firefox) never pull dry quanta.
    workletNode.connect(ctx.destination);
    if (ctx.state === "running") {
      curState = "running";
      lastNotifiedState = "running";
      await callWorker("setContextState", { state: "running", outputLatencySec: getOutputLatencySec() });
    }

  const instance: NtAudioInstance = {
    get mode() {
      return mode;
    },
    get state() {
      return curState;
    },
    get sampleRate() {
      return ctx.sampleRate;
    },
    get needsUserGesture() {
      return curState !== "running";
    },
    async resume() {
      if (ctx.state !== "running") {
        await ctx.resume();
      }
      const next = mapState(ctx.state);
      curState = next;
      await callWorker("setContextState", { state: next, outputLatencySec: getOutputLatencySec() });
      notifyStateTransition(next);
      return curState;
    },
    async suspend() {
      if (ctx.state === "running") {
        await ctx.suspend();
      }
      const next = mapState(ctx.state);
      curState = next;
      await callWorker("setContextState", { state: next, outputLatencySec: getOutputLatencySec() });
      notifyStateTransition(next);
      return curState;
    },
    loadSoundFont,
    async loadMidi(source, midiOpts) {
      let ab: ArrayBuffer;
      if (typeof source === "string") {
        const r = await fetch(source);
        if (!r.ok) throw new Error(`Failed to fetch MIDI ${source}: HTTP ${r.status}`);
        ab = await r.arrayBuffer();
      } else {
        ab = toArrayBuffer(source);
      }
      return await callWorker<LoadedMidiInfo>("loadMIDI", { bytes: ab, trimSilence: Boolean(midiOpts?.trimSilence) }, [ab]);
    },
    async loadBuiltinDemo() {
      return await callWorker<LoadedMidiInfo>("loadBuiltinDemo");
    },
    async play() {
      await callWorker("play");
    },
    async pause() {
      await callWorker("pause");
    },
    async stop() {
      await callWorker("stop");
    },
    async seek(seconds: number) {
      await callWorker("seek", { seconds });
    },
    async setLoop(startSec: number, endSec: number, enabled: boolean) {
      return await callWorker<boolean>("setLoop", { startSec, endSec, enabled });
    },
    async setRate(rate: number) {
      await callWorker("setRate", { rate });
    },
    async noteOn(key: number, velocity = 100, channel = 0) {
      await callWorker("noteOn", { key, velocity, channel });
    },
    async noteOff(key: number, channel = 0) {
      await callWorker("noteOff", { key, channel });
    },
    async cc(controller: number, value: number, channel = 0) {
      await callWorker("cc", { controller, value, channel });
    },
    async injectMidiBytes(bytes: Uint8Array) {
      const ab = toArrayBuffer(bytes);
      return await callWorker<boolean>("injectMidiBytes", { bytes: ab }, [ab]);
    },
    async enableWebMidi(midiOpts) {
      if (disposed || disposing) {
        throw new Error("NtAudioInstance is disposed");
      }
      const nav = globalThis.navigator as unknown as {
        requestMIDIAccess?: (o?: { sysex?: boolean }) => Promise<{
          inputs: Map<string, { id: string; name?: string; manufacturer?: string; state?: string; onmidimessage: ((e: { data: Uint8Array }) => void) | null }>;
          outputs: Map<string, { id: string; name?: string; manufacturer?: string; state?: string; send: (d: Uint8Array) => void }>;
          onstatechange: (() => void) | null;
        }>;
      };
      if (!nav || typeof nav.requestMIDIAccess !== "function") {
        throw new Error("Web MIDI API unavailable in this browser");
      }
      const myGen = ++midiReqGen;
      const access = await nav.requestMIDIAccess({ sysex: Boolean(midiOpts?.sysex) });
      if (disposed || disposing) {
        throw new Error("NtAudioInstance is disposed");
      }
      if (myGen < latestSucceededMidiGen) {
        // A newer enableWebMidi() call has already resolved and installed an active session.
        return {
          inputs: [],
          outputs: [],
          send(portId: string) {
            throw new Error(`MIDI output port ${portId} closed or disconnected`);
          },
          close() {},
        };
      }
      latestSucceededMidiGen = myGen;
      closeAllMidiSessions();
      let sessionClosed = false;
      const summarize = () => {
        const inputs: WebMidiPortSummary[] = [];
        const outputs: WebMidiPortSummary[] = [];
        access.inputs.forEach((p) => {
          if (!p.state || p.state === "connected") {
            inputs.push({ id: p.id, name: p.name || p.id, manufacturer: p.manufacturer || "", state: p.state || "connected" });
          }
        });
        access.outputs.forEach((p) => {
          if (!p.state || p.state === "connected") {
            outputs.push({ id: p.id, name: p.name || p.id, manufacturer: p.manufacturer || "", state: p.state || "connected" });
          }
        });
        return { inputs, outputs };
      };
      const handler = (ev: { data: Uint8Array }) => {
        if (!sessionClosed && !disposed && ev.data && ev.data.byteLength > 0) {
          const ab = toArrayBuffer(ev.data);
          callWorker("injectMidiBytes", { bytes: ab }, [ab]).catch(() => {});
        }
      };
      const bindInputs = () => {
        if (sessionClosed || disposed) return;
        access.inputs.forEach((p) => {
          if (!p.state || p.state === "connected") {
            p.onmidimessage = handler;
          }
        });
      };
      bindInputs();
      const stateHandler = () => {
        if (sessionClosed || disposed) return;
        bindInputs();
        const cur = summarize();
        midiOpts?.onPortsChange?.(cur.inputs, cur.outputs);
      };
      access.onstatechange = stateHandler;
      const session: WebMidiSession = {
        get inputs() {
          return summarize().inputs;
        },
        get outputs() {
          return summarize().outputs;
        },
        send(portId: string, bytes: Uint8Array) {
          if (sessionClosed || disposed) {
            throw new Error(`MIDI output port ${portId} closed or disconnected`);
          }
          const out = access.outputs.get(portId);
          if (!out || (out.state && out.state !== "connected")) {
            throw new Error(`MIDI output port ${portId} closed or disconnected`);
          }
          out.send(bytes);
        },
        close() {
          if (sessionClosed) return;
          sessionClosed = true;
          if (access.onstatechange === stateHandler) {
            access.onstatechange = null;
          }
          access.inputs.forEach((p) => {
            if (p.onmidimessage === handler) {
              p.onmidimessage = null;
            }
          });
          const idx = midiSessions.indexOf(session);
          if (idx >= 0) {
            midiSessions.splice(idx, 1);
          }
        },
      };
      midiSessions.push(session);
      return session;
    },
    async enableMicrophone(micOpts) {
      if (disposed || disposing) {
        throw new Error("NtAudioInstance is disposed");
      }
      if (globalThis.isSecureContext === false) {
        throw new Error("Microphone capture requires HTTPS or localhost");
      }
      const md = globalThis.navigator?.mediaDevices;
      if (!md || typeof md.getUserMedia !== "function") {
        throw new Error("navigator.mediaDevices.getUserMedia unavailable in this browser");
      }

      // Track this enableMicrophone() attempt without tearing down an already-working
      // currentMicSession or cancelling earlier prompts until a newer attempt actually succeeds:
      const myAttemptId = ++nextMicAttemptId;
      const isAttemptSuperseded = () =>
        disposed || disposing || myAttemptId <= cancelMicWatermarkId || myAttemptId < latestSucceededMicAttemptId;

      const channels: 1 | 2 = micOpts?.channels === 2 ? 2 : 1;
      let monitorGain = Number.isFinite(micOpts?.monitorGain) ? Math.max(0, Math.min(1, Number(micOpts?.monitorGain))) : 0;

      const buildConstraints = (): MediaStreamConstraints => ({
        audio: {
          channelCount: channels,
          echoCancellation: Boolean(micOpts?.echoCancellation),
          noiseSuppression: Boolean(micOpts?.noiseSuppression),
          autoGainControl: Boolean(micOpts?.autoGainControl),
          ...(micOpts?.deviceId ? { deviceId: { exact: micOpts.deviceId } } : {}),
        },
      });

      const ensureMicPort = async () => {
        if (!micPortInitPromise) {
          micPortInitPromise = (async () => {
            const micCh = new MessageChannel();
            workletNode.port.postMessage({ t: "attach-mic-port", port: micCh.port1 }, [micCh.port1]);
            await callWorker("attachMicPort", { port: micCh.port2 }, [micCh.port2]);
          })().catch((err) => {
            micPortInitPromise = undefined;
            throw err;
          });
        }
        await micPortInitPromise;
      };

      let stream: MediaStream | undefined;
      let srcNode: MediaStreamAudioSourceNode | undefined;
      let closed = false;
      let isActive = false;
      let sessionOpGen = 0;
      let activeWorkerGen = 0;
      let label = "Microphone";
      let resolvedDevId = micOpts?.deviceId || "default";
      const sessionInFlightStreams = new Set<MediaStream>();

      const hasEndedAudioTrack = (ms: MediaStream): boolean => {
        const tracks = ms.getAudioTracks();
        if (tracks.length === 0) return true;
        return tracks.some((tr) => (tr as unknown as { readyState?: string }).readyState === "ended");
      };

      const stopSessionInFlightStreams = () => {
        for (const ms of Array.from(sessionInFlightStreams)) {
          sessionInFlightStreams.delete(ms);
          inFlightMicStreams.delete(ms);
          stopMediaStreamTracks(ms);
        }
      };

      const stopStreamAndDisconnect = (disableWorkletCapture: boolean) => {
        stopSessionInFlightStreams();
        if (disableWorkletCapture) {
          try {
            workletNode.port.postMessage({ t: "set-capture", enabled: false, channels });
          } catch {}
        }
        if (srcNode) {
          try {
            srcNode.disconnect();
          } catch {}
          srcNode = undefined;
        }
        if (stream) {
          stopMediaStreamTracks(stream);
          stream = undefined;
        }
        isActive = false;
      };

      const internalSess: InternalMicSession = {
        stopLocalAndMarkClosed(disableWorkletCapture: boolean) {
          sessionOpGen++;
          activeWorkerGen = 0;
          closed = true;
          stopStreamAndDisconnect(disableWorkletCapture);
        },
        async restoreWorkerState() {
          if (closed || disposed || disposing || currentMicSession !== internalSess) {
            return;
          }
          const wantGain = monitorGain;
          const restoreGen = ++workerMicConfigGen;
          if (isActive && stream && !hasEndedAudioTrack(stream)) {
            activeWorkerGen = restoreGen;
            await callWorker("configureMic", {
              enabled: true,
              sampleRate: ctx.sampleRate,
              channels,
              monitorGain: wantGain,
              sessionGen: restoreGen,
            })
              .then(() => {
                lastAcceptedWorkerMicGen = Math.max(lastAcceptedWorkerMicGen, restoreGen);
              })
              .catch(() => {});
          } else {
            activeWorkerGen = 0;
            lastAcceptedWorkerMicGen = Math.max(lastAcceptedWorkerMicGen, restoreGen);
            await callWorker("configureMic", {
              enabled: false,
              sessionGen: restoreGen,
            }).catch(() => {});
          }
        },
      };

      const closeSession = async () => {
        sessionOpGen++;
        activeWorkerGen = 0;
        const wasCurrent = currentMicSession === internalSess;
        if (wasCurrent) {
          currentMicSession = undefined;
        }
        closed = true;
        stopStreamAndDisconnect(wasCurrent);
        if (wasCurrent && !disposed && !disposing) {
          const closeGen = ++workerMicConfigGen;
          lastAcceptedWorkerMicGen = Math.max(lastAcceptedWorkerMicGen, closeGen);
          await callWorker("configureMic", { enabled: false, sessionGen: closeGen }).catch(() => {});
        }
      };

      const startStream = async (isInitialEnable: boolean) => {
        const myOpGen = ++sessionOpGen;
        const isStale = () =>
          disposed ||
          disposing ||
          closed ||
          sessionOpGen !== myOpGen ||
          (isInitialEnable ? isAttemptSuperseded() : currentMicSession !== internalSess);

        // Invoke getUserMedia synchronously on the caller's user-gesture frame:
        const nextStream = await md.getUserMedia(buildConstraints());
        inFlightMicStreams.add(nextStream);
        sessionInFlightStreams.add(nextStream);
        let settleInitialAttempt: ((ok: boolean) => void) | undefined;
        if (isInitialEnable) {
          postGrantInitialAttempts.set(
            myAttemptId,
            new Promise<boolean>((resolve) => {
              settleInitialAttempt = resolve;
            })
          );
        }

        let workerConfigured = false;
        let myWorkerGen = 0;
        let nextSrcNode: MediaStreamAudioSourceNode | undefined;
        let committed = false;

        // Every single post-grant step executes inside this unified cleanup guard so
        // any rejection (setContextState, configureMic, ensureMicPort, dispose, etc.)
        // stops nextStream's tracks immediately without disturbing an existing session.
        try {
          if (isStale()) {
            throw new Error("Microphone session closed or superseded");
          }
          if (hasEndedAudioTrack(nextStream)) {
            throw new Error("Microphone track ended before activation");
          }

          await ensureMicPort();
          if (isStale() || hasEndedAudioTrack(nextStream)) {
            throw new Error("Microphone session closed or superseded");
          }

          // Ensure AudioContext is actively running before reporting capture active:
          if ((ctx.state as string) !== "running") {
            try {
              await ctx.resume();
            } catch {
              // Inspect ctx.state below.
            }
            if (isStale() || hasEndedAudioTrack(nextStream)) {
              throw new Error("Microphone session closed or superseded");
            }
            if ((ctx.state as string) !== "running") {
              throw new Error(`AudioContext is ${ctx.state} (user gesture required)`);
            }
            await callWorker("setContextState", { state: "running", outputLatencySec: getOutputLatencySec() });
            curState = "running";
            notifyStateTransition("running");
            if (isStale() || hasEndedAudioTrack(nextStream)) {
              throw new Error("Microphone session closed or superseded");
            }
          }

          // Validate MediaStreamAudioSourceNode creation, track liveness, AND worker
          // configureMic acceptance BEFORE displacing an already-working currentMicSession:
          nextSrcNode = ctx.createMediaStreamSource(nextStream);
          if (hasEndedAudioTrack(nextStream)) {
            throw new Error("Microphone track ended before activation");
          }

          const tracks = nextStream.getAudioTracks();
          if (tracks.length > 0) {
            label = tracks[0].label || label;
            const settings = tracks[0].getSettings?.();
            if (settings?.deviceId) resolvedDevId = settings.deviceId;
          }

          let configuredMonitorGain = monitorGain;
          myWorkerGen = ++workerMicConfigGen;
          await callWorker("configureMic", {
            enabled: true,
            sampleRate: ctx.sampleRate,
            channels,
            monitorGain: configuredMonitorGain,
            sessionGen: myWorkerGen,
          });
          workerConfigured = true;
          lastAcceptedWorkerMicGen = Math.max(lastAcceptedWorkerMicGen, myWorkerGen);

          // Converge before committing: wait for any newer concurrent post-grant attempt to
          // settle, and reapply configureMic whenever any other operation (rollback, pause/close
          // of an older session, overlapping switch, or concurrent gain edit) touched worker state.
          for (;;) {
            if (isStale()) {
              throw new Error("Microphone session closed or superseded");
            }
            if (hasEndedAudioTrack(nextStream)) {
              throw new Error("Microphone track ended during setup");
            }
            if (isInitialEnable) {
              let newerPending: Promise<boolean> | undefined;
              for (const [otherId, otherDone] of postGrantInitialAttempts) {
                if (otherId > myAttemptId) {
                  newerPending = otherDone;
                  break;
                }
              }
              if (newerPending) {
                const newerSucceeded = await newerPending;
                if (newerSucceeded || isStale()) {
                  throw new Error("Microphone session closed or superseded");
                }
                continue;
              }
            }
            if (workerMicConfigGen === myWorkerGen && configuredMonitorGain === monitorGain) {
              break;
            }
            configuredMonitorGain = monitorGain;
            myWorkerGen = ++workerMicConfigGen;
            await callWorker("configureMic", {
              enabled: true,
              sampleRate: ctx.sampleRate,
              channels,
              monitorGain: configuredMonitorGain,
              sessionGen: myWorkerGen,
            });
            lastAcceptedWorkerMicGen = Math.max(lastAcceptedWorkerMicGen, myWorkerGen);
          }

          nextSrcNode.connect(workletNode, 0, 0);

          // Commit point: worker accepted this exact configuration and WebAudio source node is connected.
          // Retire any previous session (or previous stream on resume) before installing nextStream.
          if (isInitialEnable) {
            latestSucceededMicAttemptId = Math.max(latestSucceededMicAttemptId, myAttemptId);
            if (currentMicSession && currentMicSession !== internalSess) {
              currentMicSession.stopLocalAndMarkClosed(false);
            }
            currentMicSession = internalSess;
          } else {
            sessionInFlightStreams.delete(nextStream);
            stopStreamAndDisconnect(false);
          }

          sessionInFlightStreams.delete(nextStream);
          activeWorkerGen = myWorkerGen;
          stream = nextStream;
          srcNode = nextSrcNode;
          isActive = true;
          committed = true;

          for (const tr of tracks) {
            (tr as unknown as { onended: (() => void) | null }).onended = () => {
              if (stream !== nextStream) return;
              const isCurrent = currentMicSession === internalSess;
              activeWorkerGen = 0;
              stopStreamAndDisconnect(isCurrent);
              if (!disposed && !disposing && isCurrent) {
                const endedGen = ++workerMicConfigGen;
                lastAcceptedWorkerMicGen = Math.max(lastAcceptedWorkerMicGen, endedGen);
                callWorker("configureMic", { enabled: false, sessionGen: endedGen }).catch(() => {});
              }
            };
          }

          workletNode.port.postMessage({ t: "set-capture", enabled: true, channels });
        } catch (err) {
          if (nextSrcNode) {
            try {
              nextSrcNode.disconnect();
            } catch {}
          }
          stopMediaStreamTracks(nextStream);
          if (committed || stream === nextStream) {
            stream = undefined;
            srcNode = undefined;
            isActive = false;
            activeWorkerGen = 0;
            if (isInitialEnable && currentMicSession === internalSess) {
              currentMicSession = undefined;
            }
          }
          if (workerConfigured && !disposed && !disposing && myWorkerGen >= lastAcceptedWorkerMicGen) {
            if (currentMicSession) {
              await currentMicSession.restoreWorkerState();
            } else {
              const disableGen = ++workerMicConfigGen;
              lastAcceptedWorkerMicGen = Math.max(lastAcceptedWorkerMicGen, disableGen);
              await callWorker("configureMic", { enabled: false, sessionGen: disableGen }).catch(() => {});
            }
          }
          throw err;
        } finally {
          inFlightMicStreams.delete(nextStream);
          sessionInFlightStreams.delete(nextStream);
          if (isInitialEnable) {
            postGrantInitialAttempts.delete(myAttemptId);
            settleInitialAttempt?.(committed);
          }
        }
      };

      try {
        await startStream(true);
      } catch (err) {
        closed = true;
        throw err;
      }

      return {
        get deviceId() {
          return resolvedDevId;
        },
        get label() {
          return label;
        },
        get sampleRate() {
          return ctx.sampleRate;
        },
        get active() {
          return isActive && !closed && !disposed && !disposing && currentMicSession === internalSess;
        },
        async setMonitorGain(gain: number) {
          monitorGain = Number.isFinite(gain) ? Math.max(0, Math.min(1, gain)) : 0;
          const gen = activeWorkerGen;
          if (!closed && !disposed && !disposing && isActive && gen > 0 && currentMicSession === internalSess) {
            await callWorker("setMicMonitorGain", { gain: monitorGain, sessionGen: gen });
          }
        },
        async pause() {
          sessionOpGen++;
          activeWorkerGen = 0;
          if (closed) {
            stopSessionInFlightStreams();
            return;
          }
          const isCurrent = currentMicSession === internalSess;
          stopStreamAndDisconnect(isCurrent);
          if (!disposed && !disposing && isCurrent) {
            const pauseGen = ++workerMicConfigGen;
            lastAcceptedWorkerMicGen = Math.max(lastAcceptedWorkerMicGen, pauseGen);
            await callWorker("configureMic", { enabled: false, sessionGen: pauseGen });
          }
        },
        async resume() {
          if (closed || disposed || disposing || currentMicSession !== internalSess) {
            throw new Error("Microphone session is closed");
          }
          if (isActive) return;
          await startStream(false);
        },
        async close() {
          await closeSession();
        },
      };
    },
    async disableMicrophone() {
      cancelMicWatermarkId = ++nextMicAttemptId;
      const disableGen = ++workerMicConfigGen;
      lastAcceptedWorkerMicGen = Math.max(lastAcceptedWorkerMicGen, disableGen);
      stopAllInFlightMicStreams();
      if (currentMicSession) {
        const prev = currentMicSession;
        currentMicSession = undefined;
        prev.stopLocalAndMarkClosed(true);
      }
      if (!disposed && !disposing) {
        await callWorker("configureMic", { enabled: false, sessionGen: disableGen }).catch(() => {});
      }
    },
    async connectOsc(wsUrl: string) {
      await callWorker("connectOsc", { wsUrl });
    },
    async disconnectOsc() {
      await callWorker("disconnectOsc");
    },
    async sendOsc(packet: Uint8Array | ArrayBuffer) {
      const ab = toArrayBuffer(packet);
      return await callWorker<boolean>("sendOscBytes", { bytes: ab }, [ab]);
    },
    async enablePianoScene() {
      return await callWorker("enablePianoScene");
    },
    async stepPianoScene(azimuthDeg: number, radiusM: number, headYawDeg: number) {
      return await callWorker("stepPianoScene", { azimuthDeg, radiusM, headYawDeg });
    },
    async getStatus() {
      return await callWorker<NtAudioStatus>("status");
    },
    async captureWorkletTap(durationMs: number) {
      if (disposed || disposing) {
        throw new Error("NtAudioInstance is disposed");
      }
      const waitMs = Math.max(0, Number.isFinite(durationMs) ? durationMs : 0);
      const handshakeTimeoutMs = Math.max(5000, waitMs + 5000);
      const maxFrames = Math.ceil((waitMs / 1000) * ctx.sampleRate) + 1024;

      const waitPortReply = <T>(
        expectedType: string,
        request: Record<string, unknown>,
        extract: (data: Record<string, unknown>) => T
      ): Promise<T> =>
        new Promise<T>((resolve, reject) => {
          if (disposed) {
            reject(new Error("NtAudioInstance is disposed"));
            return;
          }
          let settled = false;
          const cleanup = () => {
            workletNode.port.removeEventListener("message", handler);
            clearTimeout(timer);
            activeTaps.delete(onAbort);
          };
          const onAbort = (err: Error) => {
            if (settled) return;
            settled = true;
            cleanup();
            reject(err);
          };
          const handler = (ev: MessageEvent) => {
            if (ev.data && ev.data.t === expectedType && !settled) {
              settled = true;
              cleanup();
              resolve(extract(ev.data as Record<string, unknown>));
            }
          };
          const timer = setTimeout(() => {
            onAbort(new Error(`Timed out waiting for worklet ${expectedType}`));
          }, handshakeTimeoutMs);
          activeTaps.add(onAbort);
          workletNode.port.addEventListener("message", handler);
          workletNode.port.start?.();
          workletNode.port.postMessage(request);
        });

      await waitPortReply<void>("tap-started", { t: "tap-start", maxFrames }, () => undefined);
      await new Promise<void>((resolve, reject) => {
        if (disposed) {
          reject(new Error("NtAudioInstance is disposed"));
          return;
        }
        const onAbort = (err: Error) => {
          clearTimeout(timer);
          activeTaps.delete(onAbort);
          reject(err);
        };
        const timer = setTimeout(() => {
          activeTaps.delete(onAbort);
          resolve();
        }, waitMs);
        activeTaps.add(onAbort);
      });
      return await waitPortReply<WorkletTapCapture>("tap-data", { t: "tap-read" }, (d) => ({
        mode: d.mode as TransportMode,
        startFrame: d.startFrame as number,
        frames: d.frames as number,
        totalPlayedFrames: d.totalPlayedFrames as number,
        underruns: d.underruns as number,
        left: d.left as Float32Array,
        right: d.right as Float32Array,
      }));
    },
    async simulateVisibilityChange(hidden: boolean) {
      await callWorker("notifyVisibility", { hidden });
    },
    async dispose() {
      if (disposed) return;
      if (disposePromise) return disposePromise;
      disposing = true;
      const awaitBounded = (p: Promise<unknown>, ms: number): Promise<void> =>
        new Promise<void>((resolve) => {
          let timer: ReturnType<typeof setTimeout> | undefined = setTimeout(() => {
            timer = undefined;
            resolve();
          }, ms);
          p.then(
            () => {
              if (timer !== undefined) clearTimeout(timer);
              resolve();
            },
            () => {
              if (timer !== undefined) clearTimeout(timer);
              resolve();
            }
          );
        });
      disposePromise = (async () => {
        if (onVisChange && typeof document !== "undefined") {
          document.removeEventListener("visibilitychange", onVisChange);
        }
        cancelMicWatermarkId = ++nextMicAttemptId;
        const dispMicGen = ++workerMicConfigGen;
        lastAcceptedWorkerMicGen = Math.max(lastAcceptedWorkerMicGen, dispMicGen);
        stopAllInFlightMicStreams();
        if (currentMicSession) {
          const prev = currentMicSession;
          currentMicSession = undefined;
          prev.stopLocalAndMarkClosed(true);
        }
        closeAllMidiSessions();
        abortAllTaps("NtAudioInstance disposed");
        await awaitBounded(callWorker("dispose"), 250);
        disposed = true;
        abortAllTaps("NtAudioInstance disposed");
        rejectAllPending("NtAudioInstance disposed");
        activeWorker.terminate();
        workletNode.disconnect();
        await awaitBounded(ctx.close(), 250);
        curState = "closed";
        lastNotifiedState = "closed";
      })();
      return disposePromise;
    },
  };

  return instance;
  } catch (err) {
    disposed = true;
    if (onVisChange && typeof document !== "undefined") {
      document.removeEventListener("visibilitychange", onVisChange);
    }
    worker?.terminate();
    await ctx.close().catch(() => {});
    throw err;
  }
}
