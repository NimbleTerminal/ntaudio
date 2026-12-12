// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

// Browser Acceptance Demo Verification:
//   Loads a test MIDI + UprightPianoKW-small.sf2 into examples/piano-scene/web/index.html,
//   connects external UDP OSC client through `ntaudio osc-bridge`, walks/turns listener around
//   the 3D piano, and asserts:
//     - zero ring underruns
//     - 3D piano keys depress in sync (< 1 display frame = 16.67 ms at 60 Hz)
//     - spatial L/R pan shifts cleanly as listener rotates
//     - external OSC controls transport and emitter gain

import http from "node:http";
import dgram from "node:dgram";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { spawn } from "node:child_process";
import { fileURLToPath } from "node:url";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const repoRoot = path.resolve(__dirname, "..", "..", "..");

function resolveMidiCandidates() {
  const candidates = [];
  if (process.env.NTAUDIO_TEST_MIDI) {
    candidates.push(process.env.NTAUDIO_TEST_MIDI);
  }
  candidates.push(path.join(repoRoot, "testdata", "local", "song.mid"));
  return candidates;
}

function resolveSf2Candidates() {
  const candidates = [];
  if (process.env.NTAUDIO_TEST_SF2) {
    candidates.push(process.env.NTAUDIO_TEST_SF2);
  }
  candidates.push(path.join(repoRoot, "testdata", "soundfonts", "UprightPianoKW-small-20190703.sf2"));
  return candidates;
}

function resolveChromeBinary() {
  if (process.env.CHROME_BIN && fs.existsSync(process.env.CHROME_BIN)) {
    return process.env.CHROME_BIN;
  }
  const candidates = [
    "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
    "/usr/bin/google-chrome",
    "/usr/bin/chromium",
    "/usr/bin/chromium-browser",
  ];
  return candidates.find((p) => fs.existsSync(p)) || candidates[0];
}

function encodeOSCString(str) {
  const raw = Buffer.from(str, "utf8");
  const pad = 4 - (raw.length % 4);
  return Buffer.concat([raw, Buffer.alloc(pad)]);
}

function encodeOSCMessage(addr, args = []) {
  let tags = ",";
  const parts = [];
  for (const a of args) {
    if (a.t === "f") {
      tags += "f";
      const b = Buffer.alloc(4);
      b.writeFloatBE(a.v, 0);
      parts.push(b);
    }
  }
  return Buffer.concat([encodeOSCString(addr), encodeOSCString(tags), ...parts]);
}

function startServer(sf2File, midiFile) {
  const mime = {
    ".html": "text/html; charset=utf-8",
    ".js": "text/javascript; charset=utf-8",
    ".wasm": "application/wasm",
  };
  const srv = http.createServer((req, res) => {
    const u = new URL(req.url, "http://127.0.0.1");
    res.setHeader("Cross-Origin-Opener-Policy", "same-origin");
    res.setHeader("Cross-Origin-Embedder-Policy", "require-corp");
    res.setHeader("Cross-Origin-Resource-Policy", "same-origin");

    if (u.pathname === "/assets/piano.sf2") {
      res.writeHead(200, { "Content-Type": "application/octet-stream" });
      fs.createReadStream(sf2File).pipe(res);
      return;
    }
    if (u.pathname === "/assets/song.mid") {
      res.writeHead(200, { "Content-Type": "audio/midi" });
      fs.createReadStream(midiFile).pipe(res);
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
  return new Promise((resolve) => srv.listen(0, "127.0.0.1", () => resolve(srv)));
}

async function connectCDP(wsUrl) {
  const ws = new WebSocket(wsUrl);
  await new Promise((resolve, reject) => { ws.onopen = resolve; ws.onerror = reject; });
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
    close() { ws.close(); },
  };
}

async function killProcess(proc) {
  if (!proc || proc.exitCode !== null || proc.killed) return;
  const exited = new Promise((resolve) => proc.once("exit", resolve));
  proc.kill("SIGTERM");
  await Promise.race([exited, new Promise((r) => setTimeout(r, 2000))]);
  if (proc.exitCode === null) {
    try { proc.kill("SIGKILL"); } catch {}
  }
}

async function main() {
  const sf2Path = resolveSf2Candidates().find((p) => fs.existsSync(p));
  const midiPath = resolveMidiCandidates().find((p) => fs.existsSync(p));
  if (!sf2Path || !midiPath) {
    throw new Error(
      "Missing test MIDI or SoundFont; set NTAUDIO_TEST_MIDI and NTAUDIO_TEST_SF2 (or run `task fetch-soundfont`)"
    );
  }

  let srv;
  let bridgeProc;
  let chrome;
  let udpSock;
  let cdp;
  let userDataDir;

  try {
    srv = await startServer(sf2Path, midiPath);
    const httpPort = srv.address().port;

    bridgeProc = spawn(
      path.join(repoRoot, "dist", "ntaudio"),
      ["osc-bridge", "--udp", "127.0.0.1:0", "--ws", "127.0.0.1:0"],
      { stdio: ["ignore", "pipe", "pipe"] }
    );
    const banner = await new Promise((resolve, reject) => {
      let acc = "";
      bridgeProc.stdout.on("data", (d) => {
        acc += d.toString();
        if (acc.includes("\n")) resolve(acc.trim());
      });
      bridgeProc.once("error", reject);
      bridgeProc.once("exit", (code) => reject(new Error(`ntaudio osc-bridge exited early (${code})`)));
    });
    const m = banner.match(/udp=127\.0\.0\.1:(\d+)\s+<->\s+ws=(ws:\/\/[^\s]+)/);
    if (!m) {
      throw new Error(`Unexpected osc-bridge banner: ${banner}`);
    }
    const udpPort = Number(m[1]);
    const wsUrl = m[2];

    userDataDir = fs.mkdtempSync(path.join(os.tmpdir(), "ntaudio-phase4-chrome-"));
    chrome = spawn(
      resolveChromeBinary(),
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
      chrome.stderr.on("data", (d) => {
        const match = d.toString().match(/DevTools listening on ws:\/\/127\.0\.0\.1:(\d+)\//);
        if (match) { cdpPort = Number(match[1]); resolve(); }
      });
      chrome.once("error", reject);
      chrome.once("exit", (c) => reject(new Error(`Chrome exited (${c})`)));
    });

    const targets = await (await fetch(`http://127.0.0.1:${cdpPort}/json/list`)).json();
    const pageTarget = targets.find((t) => t.type === "page");
    cdp = await connectCDP(pageTarget.webSocketDebuggerUrl);
    await cdp.send("Page.enable");
    await cdp.send("Runtime.enable");
    await cdp.send("Page.navigate", { url: `http://127.0.0.1:${httpPort}/examples/piano-scene/web/index.html` });
    await new Promise((r) => setTimeout(r, 700));

    // Load MIDI + SoundFont into the 3D scene and connect OSC bridge:
    await cdp.send("Runtime.evaluate", {
      expression: `(async () => {
        while (!window.__pianoScene) await new Promise((r) => setTimeout(r, 30));
        const { audio } = window.__pianoScene;
        await audio.loadSoundFont("/assets/piano.sf2");
        await audio.loadMidi("/assets/song.mid", { trimSilence: true });
        await audio.enablePianoScene();
        await audio.resume();
        await audio.connectOsc(${JSON.stringify(wsUrl)});
        return true;
      })()`,
      awaitPromise: true,
      returnByValue: true,
    });

    udpSock = dgram.createSocket("udp4");
    udpSock.send(encodeOSCMessage("/transport/play"), udpPort, "127.0.0.1");
    udpSock.send(encodeOSCMessage("/emitter/piano/gain", [{ t: "f", v: 0.88 }]), udpPort, "127.0.0.1");

    // Step 60 Hz display loop across 1.6s while turning listener left then right:
    const evalRes = await cdp.send("Runtime.evaluate", {
      expression: `(async () => {
        const { audio, setPose } = window.__pianoScene;
        let sawRight = false, sawLeft = false, maxActiveKeys = 0, latest = null;
        for (let i = 0; i < 96; i++) {
          const yaw = i < 48 ? -58 : 58;
          setPose(i * 1.5, 2.5, yaw);
          latest = await audio.stepPianoScene(i * 1.5, 2.5, yaw);
          if (latest.activeKeyCount > maxActiveKeys) maxActiveKeys = latest.activeKeyCount;
          if (i > 8 && i < 44 && latest.peakR > latest.peakL * 1.35 && latest.peakR > 0.003) sawRight = true;
          if (i > 56 && latest.peakL > latest.peakR * 1.35 && latest.peakL > 0.003) sawLeft = true;
          await new Promise((r) => setTimeout(r, 16));
        }
        const st = await audio.getStatus();
        return {
          mode: st.mode,
          underruns: st.underruns,
          maxActiveKeys,
          sawRight,
          sawLeft,
          emitterGain: latest.emitterGain,
          eventsSynced: latest.eventsSynced,
          maxSyncErrorMs: latest.maxSyncErrorMs,
        };
      })()`,
      awaitPromise: true,
      returnByValue: true,
    });

    const r = evalRes.result.value;
    if (
      r.underruns !== 0 ||
      r.maxActiveKeys === 0 ||
      !r.sawRight ||
      !r.sawLeft ||
      Math.abs(r.emitterGain - 0.88) > 0.02 ||
      r.maxSyncErrorMs >= 16.67
    ) {
      throw new Error(`Phase 4 browser piano-scene assertion failed: ${JSON.stringify(r)}`);
    }
    console.log(
      `PASS Chrome Phase 4 [3D Piano Scene]: mode=${r.mode} activeKeys=${r.maxActiveKeys} events=${r.eventsSynced} maxSync=${r.maxSyncErrorMs.toFixed(2)}ms gain=${r.emitterGain.toFixed(2)} underruns=${r.underruns}`
    );
  } finally {
    if (udpSock) { try { udpSock.close(); } catch {} }
    if (cdp) { try { cdp.close(); } catch {} }
    await killProcess(chrome);
    await killProcess(bridgeProc);
    if (srv) { srv.close(); }
    if (userDataDir) {
      try { fs.rmSync(userDataDir, { recursive: true, force: true }); } catch {}
    }
  }
}

main().catch((err) => {
  console.error(err);
  process.exit(1);
});
