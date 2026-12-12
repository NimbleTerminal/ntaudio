// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

// Phase 3 end-to-end browser verification:
//   External UDP OSC Client -> `ntaudio osc-bridge` -> WebSocket -> Chrome Web Worker (ntaudio.wasm)
//   + Virtual Web MIDI Keyboard (`navigator.requestMIDIAccess`) -> AudioWorklet output tap.

import http from "node:http";
import dgram from "node:dgram";
import fs from "node:fs";
import path from "node:path";
import { spawn } from "node:child_process";
import { fileURLToPath } from "node:url";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const repoRoot = path.resolve(__dirname, "..", "..");

function encodeOSCString(str) {
  const raw = Buffer.from(str, "utf8");
  const pad = 4 - (raw.length % 4);
  return Buffer.concat([raw, Buffer.alloc(pad)]);
}

function encodeOSCMessage(addr, args = []) {
  let tags = ",";
  const parts = [];
  for (const a of args) {
    if (a.t === "i") {
      tags += "i";
      const b = Buffer.alloc(4);
      b.writeInt32BE(a.v, 0);
      parts.push(b);
    } else if (a.t === "f") {
      tags += "f";
      const b = Buffer.alloc(4);
      b.writeFloatBE(a.v, 0);
      parts.push(b);
    }
  }
  return Buffer.concat([encodeOSCString(addr), encodeOSCString(tags), ...parts]);
}

function startStaticServer() {
  const mime = {
    ".html": "text/html; charset=utf-8",
    ".js": "text/javascript; charset=utf-8",
    ".mjs": "text/javascript; charset=utf-8",
    ".wasm": "application/wasm",
    ".sf2": "application/octet-stream",
    ".mid": "audio/midi",
  };
  const srv = http.createServer((req, res) => {
    const u = new URL(req.url, "http://127.0.0.1");
    res.setHeader("Cross-Origin-Opener-Policy", "same-origin");
    res.setHeader("Cross-Origin-Embedder-Policy", "require-corp");
    res.setHeader("Cross-Origin-Resource-Policy", "same-origin");

    if (u.pathname === "/phase3.html") {
      res.writeHead(200, { "Content-Type": "text/html; charset=utf-8" });
      res.end(`<!doctype html><html><body><script type="module">
        import { createNtAudio } from "/web/dist/index.js";
        window.__runPhase3 = async (wsUrl) => {
          // Install virtual Web MIDI keyboard before calling enableWebMidi:
          const inputs = new Map();
          const outputs = new Map();
          const sentOut = [];
          const vIn = { id: "v-yamaha", name: "Virtual Yamaha P-515", manufacturer: "Yamaha", state: "connected", onmidimessage: null };
          const vOut = { id: "v-yamaha-out", name: "Virtual Yamaha Out", manufacturer: "Yamaha", state: "connected", send: (d) => sentOut.push(Array.from(d)) };
          inputs.set(vIn.id, vIn);
          outputs.set(vOut.id, vOut);
          Object.defineProperty(navigator, "requestMIDIAccess", {
            configurable: true,
            value: async () => ({ inputs, outputs, onstatechange: null }),
          });

          const audio = await createNtAudio({
            wasmUrl: "/dist/wasm/ntaudio.wasm",
          });
          await audio.loadBuiltinDemo();
          await audio.stop();
          await audio.resume();
          await audio.connectOsc(wsUrl);

          const midiSession = await audio.enableWebMidi();
          midiSession.send("v-yamaha-out", new Uint8Array([0x90, 64, 100]));

          window.__triggerWebMidiChord = () => {
            vIn.onmidimessage?.({ data: new Uint8Array([0xB0, 64, 127]) }); // Sustain ON
            vIn.onmidimessage?.({ data: new Uint8Array([0x90, 60, 118]) });
            vIn.onmidimessage?.({ data: new Uint8Array([0x90, 67, 112]) });
          };
          window.__audio = audio;
          window.__midiOutSent = sentOut;
          return { mode: audio.mode, midiInputs: midiSession.inputs.length };
        };
      </script></body></html>`);
      return;
    }

    const fsPath = path.join(repoRoot, u.pathname.replace(/^\/+/, ""));
    if (!fsPath.startsWith(repoRoot) || !fs.existsSync(fsPath) || fs.statSync(fsPath).isDirectory()) {
      res.writeHead(404);
      res.end("not found");
      return;
    }
    res.writeHead(200, { "Content-Type": mime[path.extname(fsPath)] || "application/octet-stream" });
    fs.createReadStream(fsPath).pipe(res);
  });
  return new Promise((resolve) => {
    srv.listen(0, "127.0.0.1", () => resolve(srv));
  });
}

async function connectCDP(wsUrl) {
  const ws = new WebSocket(wsUrl);
  await new Promise((resolve, reject) => {
    ws.onopen = resolve;
    ws.onerror = reject;
  });
  let seq = 1;
  const pending = new Map();
  ws.onmessage = (ev) => {
    const msg = JSON.parse(String(ev.data));
    if (msg.id && pending.has(msg.id)) {
      const p = pending.get(msg.id);
      pending.delete(msg.id);
      if (msg.error) p.reject(new Error(msg.error.message));
      else p.resolve(msg.result);
    }
  };
  return {
    send(method, params = {}) {
      const id = seq++;
      ws.send(JSON.stringify({ id, method, params }));
      return new Promise((resolve, reject) => pending.set(id, { resolve, reject }));
    },
    close() {
      ws.close();
    },
  };
}

async function main() {
  const srv = await startStaticServer();
  const httpPort = srv.address().port;

  // Start ntaudio osc-bridge on ephemeral ports:
  const bridgeProc = spawn(path.join(repoRoot, "dist", "ntaudio"), ["osc-bridge", "--udp", "127.0.0.1:0", "--ws", "127.0.0.1:0"], {
    stdio: ["ignore", "pipe", "pipe"],
  });
  const bridgeLine = await new Promise((resolve, reject) => {
    let acc = "";
    bridgeProc.stdout.on("data", (chunk) => {
      acc += chunk.toString();
      if (acc.includes("\n")) resolve(acc.trim());
    });
    bridgeProc.on("exit", (code) => reject(new Error(`osc-bridge exited early: ${code}`)));
  });
  const m = bridgeLine.match(/udp=127\.0\.0\.1:(\d+)\s+<->\s+ws=(ws:\/\/[^\s]+)/);
  if (!m) throw new Error(`Unexpected osc-bridge banner: ${bridgeLine}`);
  const udpPort = Number(m[1]);
  const wsUrl = m[2];

  const chromeBin = "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome";
  const userDataDir = fs.mkdtempSync("/tmp/ntaudio-phase3-chrome-");
  const chrome = spawn(
    chromeBin,
    [
      "--headless=new",
      "--autoplay-policy=no-user-gesture-required",
      "--remote-debugging-port=0",
      `--user-data-dir=${userDataDir}`,
      "about:blank",
    ],
    { stdio: ["ignore", "pipe", "pipe"] }
  );

  let cdpPort = 0;
  await new Promise((resolve, reject) => {
    let stderr = "";
    chrome.stderr.on("data", (d) => {
      stderr += d.toString();
      const match = stderr.match(/DevTools listening on ws:\/\/127\.0\.0\.1:(\d+)\//);
      if (match) {
        cdpPort = Number(match[1]);
        resolve();
      }
    });
    chrome.on("exit", (c) => reject(new Error(`Chrome exited (${c}): ${stderr}`)));
  });

  try {
    const targets = await (await fetch(`http://127.0.0.1:${cdpPort}/json/list`)).json();
    const pageTarget = targets.find((t) => t.type === "page");
    const cdp = await connectCDP(pageTarget.webSocketDebuggerUrl);
    await cdp.send("Page.enable");
    await cdp.send("Runtime.enable");
    await cdp.send("Page.navigate", { url: `http://127.0.0.1:${httpPort}/phase3.html` });
    await new Promise((r) => setTimeout(r, 400));

    const initEval = await cdp.send("Runtime.evaluate", {
      expression: `window.__runPhase3(${JSON.stringify(wsUrl)})`,
      awaitPromise: true,
      returnByValue: true,
    });
    if (initEval.exceptionDetails) {
      throw new Error("Browser init failed: " + JSON.stringify(initEval.exceptionDetails));
    }

    // Start Worklet audio capture tap while external UDP OSC client + Web MIDI drive the synth!
    const tapPromise = cdp.send("Runtime.evaluate", {
      expression: `(async () => {
        const capPromise = window.__audio.captureWorkletTap(450);
        setTimeout(() => window.__triggerWebMidiChord(), 60);
        const tap = await capPromise;
        let peak = 0;
        for (let i = 0; i < tap.left.length; i++) {
          const a = Math.max(Math.abs(tap.left[i]), Math.abs(tap.right[i]));
          if (a > peak) peak = a;
        }
        const st = await window.__audio.getStatus();
        return {
          mode: tap.mode,
          frames: tap.frames,
          underruns: tap.underruns,
          peak,
          playing: st.playing,
          oscPackets: st.oscPackets,
          midiOutCount: window.__midiOutSent.length,
        };
      })()`,
      awaitPromise: true,
      returnByValue: true,
    });

    // External UDP OSC client sends /transport/play, /inst/piano/note, and /ntaudio/describe!
    const udpSock = dgram.createSocket("udp4");
    const descReplyPromise = new Promise((resolve, reject) => {
      const t = setTimeout(() => reject(new Error("Timed out waiting for /ntaudio/describe UDP reply via osc-bridge")), 3000);
      udpSock.once("message", (msg) => {
        clearTimeout(t);
        resolve(msg);
      });
    });

    await new Promise((r) => setTimeout(r, 40));
    udpSock.send(encodeOSCMessage("/transport/play"), udpPort, "127.0.0.1");
    udpSock.send(encodeOSCMessage("/inst/piano/note", [{ t: "i", v: 72 }, { t: "i", v: 120 }, { t: "f", v: 0.2 }]), udpPort, "127.0.0.1");
    udpSock.send(encodeOSCMessage("/emitter/piano/gain", [{ t: "f", v: 0.9 }]), udpPort, "127.0.0.1");
    udpSock.send(encodeOSCMessage("/ntaudio/describe"), udpPort, "127.0.0.1");

    const descBuf = await descReplyPromise;
    udpSock.close();
    if (!descBuf.toString("latin1").includes("#bundle") || !descBuf.toString("latin1").includes("/ntaudio/address")) {
      throw new Error("Invalid /ntaudio/describe reply relayed from browser Worker");
    }

    const tapRes = (await tapPromise).result.value;
    cdp.close();

    if (!tapRes.playing || tapRes.oscPackets < 4 || tapRes.peak <= 0.01 || tapRes.underruns !== 0 || tapRes.midiOutCount !== 1) {
      throw new Error(`Unexpected Phase 3 browser result: ${JSON.stringify(tapRes)}`);
    }
    console.log(
      `PASS Chrome Phase 3 [osc-bridge + WebSocket OSC + Web MIDI]: mode=${tapRes.mode} oscPackets=${tapRes.oscPackets} frames=${tapRes.frames} peak=${tapRes.peak.toFixed(4)} underruns=${tapRes.underruns}`
    );
  } finally {
    chrome.kill("SIGTERM");
    bridgeProc.kill("SIGTERM");
    srv.close();
    await new Promise((r) => chrome.once("exit", r));
    try {
      fs.rmSync(userDataDir, { recursive: true, force: true });
    } catch {
      // Ignore transient Chrome Crashpad cleanup race.
    }
  }
}

main().catch((err) => {
  console.error(err);
  process.exit(1);
});
