// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

// Hand-written AudioWorkletProcessor (no Go in AudioWorkletGlobalScope).
// Mirrors internal/cring/ntaudio_ring.h in JavaScript:
//   - "sab" mode: reads stereo float32 from SharedArrayBuffer with Atomics.
//   - "messageport" mode: reads from a preallocated circular Float32Array fed
//     directly by a transferred Worker <-> Worklet MessagePort.
// Zero allocations inside process().

const IDX_WRITE = 0;
const IDX_READ = 1;
const IDX_UNDERRUNS = 2;
const IDX_CAPACITY = 3;

class NtAudioWorkletProcessor extends AudioWorkletProcessor {
  constructor(options) {
    super();
    const procOpts = (options && options.processorOptions) || {};
    this.mode = procOpts.mode === "sab" ? "sab" : "messageport";

    // SAB state:
    this.ctrl = null;
    this.sabSamples = null;
    this.sabCap = 0;
    this.sabMask = 0;
    if (this.mode === "sab" && procOpts.controlSAB && procOpts.sampleSAB) {
      this.ctrl = new Int32Array(procOpts.controlSAB);
      this.sabSamples = new Float32Array(procOpts.sampleSAB);
      this.sabCap = procOpts.capacityFrames >>> 0;
      this.sabMask = (this.sabCap - 1) >>> 0;
    }

    // MessagePort fallback ring (sized from processorOptions.capacityFrames in [4096, 262144]):
    let rawPortCap = (procOpts.capacityFrames | 0) > 0 ? (procOpts.capacityFrames | 0) : 65536;
    if (rawPortCap < 4096) rawPortCap = 4096;
    if (rawPortCap > 262144) rawPortCap = 262144;
    let pow2PortCap = 4096;
    while (pow2PortCap < rawPortCap && pow2PortCap < 262144) {
      pow2PortCap <<= 1;
    }
    this.portCap = pow2PortCap;
    this.portMask = this.portCap - 1;
    this.portRing = new Float32Array(this.portCap * 2);
    this.portWrite = 0;
    this.portRead = 0;
    this.portUnderruns = 0;
    this.portOverruns = 0;
    this.workerPort = null;
    this.quantaSinceReport = 0;
    this.clkMsg = { t: "clk", r: 0, u: 0 };

    // Optional microphone capture forwarding (opt-in via set-capture, zero-alloc buffer pool):
    // 192 * 256 = 49,152 frames (> 1.02 s at 48 kHz) absorbs Worker / main-thread GC stalls
    // without allocating inside process(); exhaustion reports exact dropped frame counts.
    this.capEnabled = false;
    this.capChannels = 1;
    this.capBatchFrames = 256;
    const capPoolSize = procOpts.capturePoolSize > 0 ? (procOpts.capturePoolSize | 0) : 192;
    this.capPool = [];
    for (let i = 0; i < capPoolSize; i++) {
      this.capPool.push(new Float32Array(this.capBatchFrames * 2));
    }
    this.capCur = this.capPool.pop() || null;
    this.capWrite = 0;
    this.capDroppedBatches = 0;
    this.capDroppedFrames = 0;
    this.capPendingDroppedFrames = 0;
    this.micPort = null;

    // Optional test tap buffer (for automated Playwright continuity/alignment checks):
    this.tapActive = false;
    this.tapStartFrame = 0;
    this.tapWriteIdx = 0;
    this.tapMaxFrames = 0;
    this.tapLeft = null;
    this.tapRight = null;
    this.totalRenderedFrames = 0;

    this.port.onmessage = (ev) => this._handleControlMessage(ev.data);
  }

  _recycleMicBuffer(buf) {
    if (!(buf instanceof ArrayBuffer) || buf.byteLength < this.capBatchFrames * 2 * 4) return;
    this.capPool.push(new Float32Array(buf));
    if (!this.capCur) {
      this.capCur = this.capPool.pop() || null;
    }
    if (this.capPendingDroppedFrames > 0) {
      const dropped = this.capPendingDroppedFrames;
      this.capPendingDroppedFrames = 0;
      const targetPort = this.micPort || this.workerPort || this.port;
      targetPort.postMessage({ t: "mic-drop", dropped });
    }
  }

  _handleControlMessage(msg) {
    if (!msg || typeof msg !== "object") return;
    if (msg.t === "attach-worker-port" && msg.port) {
      this.workerPort = msg.port;
      this.workerPort.onmessage = (ev) => this._handleWorkerMessage(ev.data);
      return;
    }
    if (msg.t === "attach-mic-port" && msg.port) {
      this.micPort = msg.port;
      this.micPort.onmessage = (ev) => {
        const d = ev.data;
        if (d && d.t === "mic-recycle") {
          this._recycleMicBuffer(d.buf);
        }
      };
      return;
    }
    if (msg.t === "mic-recycle") {
      this._recycleMicBuffer(msg.buf);
      return;
    }
    if (msg.t === "set-capture") {
      this.capEnabled = Boolean(msg.enabled);
      this.capChannels = msg.channels === 2 ? 2 : 1;
      this.capWrite = 0;
      this.capPendingDroppedFrames = 0;
      return;
    }
    if (msg.t === "tap-start") {
      const maxF = Math.max(128, Math.min(240000, msg.maxFrames || 24000));
      this.tapMaxFrames = maxF;
      this.tapLeft = new Float32Array(maxF);
      this.tapRight = new Float32Array(maxF);
      this.tapWriteIdx = 0;
      this.tapStartFrame = this.totalRenderedFrames;
      this.tapActive = true;
      this.port.postMessage({ t: "tap-started", startFrame: this.tapStartFrame });
      return;
    }
    if (msg.t === "tap-read") {
      this.tapActive = false;
      const count = this.tapWriteIdx;
      const outL = this.tapLeft ? this.tapLeft.slice(0, count) : new Float32Array(0);
      const outR = this.tapRight ? this.tapRight.slice(0, count) : new Float32Array(0);
      const underruns =
        this.mode === "sab" && this.ctrl
          ? Atomics.load(this.ctrl, IDX_UNDERRUNS) >>> 0
          : this.portUnderruns;
      this.port.postMessage(
        {
          t: "tap-data",
          mode: this.mode,
          startFrame: this.tapStartFrame,
          frames: count,
          totalPlayedFrames: this.totalRenderedFrames,
          underruns,
          left: outL,
          right: outR,
        },
        [outL.buffer, outR.buffer]
      );
    }
  }

  _handleWorkerMessage(msg) {
    if (!msg) return;
    if (msg.t === "chunk" && msg.buf) {
      const src = new Float32Array(msg.buf);
      const frames = (src.length / 2) | 0;
      const avail = this.portCap - (this.portWrite - this.portRead);
      const take = frames <= avail ? frames : avail;
      if (take < frames) {
        this.portOverruns += frames - take;
      }
      const ring = this.portRing;
      const mask = this.portMask;
      let w = this.portWrite;
      for (let i = 0; i < take; i++) {
        const base = ((w + i) & mask) * 2;
        ring[base] = src[i * 2];
        ring[base + 1] = src[i * 2 + 1];
      }
      this.portWrite = w + take;
    } else if (msg.t === "reset") {
      this.portWrite = 0;
      this.portRead = 0;
    } else if (msg.t === "mic-recycle") {
      this._recycleMicBuffer(msg.buf);
    }
  }

  process(inputs, outputs) {
    if (this.capEnabled && inputs && inputs.length > 0) {
      const inp = inputs[0];
      if (inp && inp.length > 0 && inp[0]) {
        const ch0 = inp[0];
        const ch1 = inp.length > 1 && inp[1] ? inp[1] : ch0;
        const inFrames = ch0.length;
        const ch = this.capChannels;
        const targetPort = this.micPort || this.workerPort || this.port;
        for (let i = 0; i < inFrames; i++) {
          if (!this.capCur) {
            const rem = inFrames - i;
            this.capDroppedFrames += rem;
            this.capPendingDroppedFrames += rem;
            this.capDroppedBatches++;
            this.capWrite = 0;
            break;
          }
          if (ch === 1) {
            this.capCur[this.capWrite] = inp.length > 1 ? 0.5 * (ch0[i] + ch1[i]) : ch0[i];
          } else {
            const base = this.capWrite * 2;
            this.capCur[base] = ch0[i];
            this.capCur[base + 1] = ch1[i];
          }
          this.capWrite++;
          if (this.capWrite >= this.capBatchFrames) {
            const ab = this.capCur.buffer;
            targetPort.postMessage(
              { t: "mic-chunk", buf: ab, frames: this.capWrite, channels: ch },
              [ab]
            );
            this.capCur = this.capPool.length > 0 ? this.capPool.pop() : null;
            this.capWrite = 0;
          }
        }
      }
    }

    const out = outputs[0];
    if (!out || out.length === 0) return true;
    const left = out[0];
    const right = out.length > 1 ? out[1] : null;
    const frames = left.length;

    if (this.mode === "sab" && this.ctrl && this.sabSamples) {
      const w = Atomics.load(this.ctrl, IDX_WRITE) >>> 0;
      const r = Atomics.load(this.ctrl, IDX_READ) >>> 0;
      const avail = (w - r) >>> 0;
      const take = avail < frames ? avail : frames;
      const src = this.sabSamples;
      const mask = this.sabMask;

      for (let i = 0; i < take; i++) {
        const base = ((r + i) & mask) * 2;
        const lv = src[base];
        const rv = src[base + 1];
        left[i] = lv;
        if (right) right[i] = rv;
      }
      if (take > 0) {
        Atomics.store(this.ctrl, IDX_READ, (r + take) | 0);
      }
      if (take < frames) {
        for (let i = take; i < frames; i++) {
          left[i] = 0;
          if (right) right[i] = 0;
        }
        // Ignore initial startup quantum before Go Worker publishes first write:
        if (w !== 0 || this.totalRenderedFrames > 0) {
          Atomics.add(this.ctrl, IDX_UNDERRUNS, 1);
        }
      }
      if (this.workerPort) {
        this.quantaSinceReport++;
        if (this.quantaSinceReport >= 2) {
          this.quantaSinceReport = 0;
          this.clkMsg.r = (r + take) >>> 0;
          this.clkMsg.u = 0;
          this.workerPort.postMessage(this.clkMsg);
        }
      }
    } else {
      const avail = this.portWrite - this.portRead;
      const take = avail < frames ? avail : frames;
      const src = this.portRing;
      const mask = this.portMask;
      const r = this.portRead;

      for (let i = 0; i < take; i++) {
        const base = ((r + i) & mask) * 2;
        left[i] = src[base];
        if (right) right[i] = src[base + 1];
      }
      this.portRead = r + take;
      if (take < frames) {
        for (let i = take; i < frames; i++) {
          left[i] = 0;
          if (right) right[i] = 0;
        }
        if (this.portWrite > 0) {
          this.portUnderruns++;
        }
      }
      if (this.workerPort) {
        this.quantaSinceReport++;
        if (this.quantaSinceReport >= 2) {
          this.quantaSinceReport = 0;
          this.clkMsg.r = this.portRead;
          this.clkMsg.u = this.portUnderruns;
          this.workerPort.postMessage(this.clkMsg);
        }
      }
    }

    if (this.tapActive && this.tapLeft && this.tapRight) {
      const rem = this.tapMaxFrames - this.tapWriteIdx;
      const copyN = frames < rem ? frames : rem;
      for (let i = 0; i < copyN; i++) {
        this.tapLeft[this.tapWriteIdx + i] = left[i];
        this.tapRight[this.tapWriteIdx + i] = right ? right[i] : left[i];
      }
      this.tapWriteIdx += copyN;
      if (this.tapWriteIdx >= this.tapMaxFrames) {
        this.tapActive = false;
      }
    }

    this.totalRenderedFrames += frames;
    return true;
  }
}

registerProcessor("ntaudio-worklet-processor", NtAudioWorkletProcessor);
