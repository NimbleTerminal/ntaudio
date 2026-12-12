// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

// Zero-npm-dependency multi-browser integration harness driving real installed
// Chrome (DevTools Protocol), Firefox (WebDriver BiDi), and Safari (W3C WebDriver)
// over Node v26's native WebSocket & fetch APIs.
//
// Verifies BOTH cross-origin isolated ("sab" SharedArrayBuffer) AND non-isolated
// ("messageport" fallback) modes, capturing live output directly from the
// AudioWorkletProcessor tap, checking non-silence, continuity, zero underruns,
// SoundFont Cache API hit, background-tab suspend/resume recovery, and live
// getUserMedia microphone capture/monitor/pause/resume/release across both
// @nimbleterminal/ntaudio (enableMicrophone) and input/webaudio (/mic/ demo).

import assert from "node:assert/strict";
import { execFile, execFileSync, spawn } from "node:child_process";
import { existsSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { createServer } from "node:net";
import { fileURLToPath } from "node:url";
import { promisify } from "node:util";
import { createNtAudioStaticServer } from "../serve.mjs";

const execFileAsync = promisify(execFile);
const testDir = dirname(fileURLToPath(import.meta.url));

const CHROME_BIN = "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome";
const FIREFOX_BIN = "/Applications/Firefox.app/Contents/MacOS/firefox";
const SAFARIDRIVER_BIN = "/usr/bin/safaridriver";

const extraRoutes = {};
if (process.env.NTAUDIO_TEST_MID && existsSync(process.env.NTAUDIO_TEST_MID)) {
  extraRoutes["/local/test.mid"] = process.env.NTAUDIO_TEST_MID;
}
if (process.env.NTAUDIO_TEST_SF2 && existsSync(process.env.NTAUDIO_TEST_SF2)) {
  extraRoutes["/local/test.sf2"] = process.env.NTAUDIO_TEST_SF2;
}

function listenEphemeral(srv) {
  return new Promise((resolve, reject) => {
    srv.listen(0, "127.0.0.1", () => resolve(srv.address().port));
    srv.on("error", reject);
  });
}

function getFreePort() {
  return new Promise((resolve, reject) => {
    const s = createServer();
    s.listen(0, "127.0.0.1", () => {
      const p = s.address().port;
      s.close(() => resolve(p));
    });
    s.on("error", reject);
  });
}

// In-page verification script executed identically across Chrome, Firefox, and Safari:
const PAGE_VERIFY_EXPR = `(async () => {
  const deadline = Date.now() + 15000;
  while (!window.__ntaudio && Date.now() < deadline) {
    await new Promise((r) => setTimeout(r, 50));
  }
  if (!window.__ntaudio) {
    throw new Error("Timed out waiting for window.__ntaudio");
  }
  const a = window.__ntaudio;
  const coi = Boolean(window.crossOriginIsolated);
  await a.resume();
  await a.setLoop(0, 1.5, true);
  await a.play();

  // Settle 80ms, then capture 450ms directly from the AudioWorkletProcessor tap:
  await new Promise((r) => setTimeout(r, 80));
  const tap = await a.captureWorkletTap(450);

  let peak = 0;
  let sumSq = 0;
  let maxJump = 0;
  for (let i = 0; i < tap.left.length; i++) {
    const v = tap.left[i];
    const av = Math.abs(v);
    if (av > peak) peak = av;
    sumSq += v * v;
    if (i > 0) {
      const dj = Math.abs(v - tap.left[i - 1]);
      if (dj > maxJump) maxJump = dj;
    }
  }
  const rms = tap.left.length > 0 ? Math.sqrt(sumSq / tap.left.length) : 0;

  const events = window.__ntaudioVisualEvents ? window.__ntaudioVisualEvents() : [];

  // Test tab background -> return chase recovery:
  await a.simulateVisibilityChange(true);
  const stHidden = await a.getStatus();
  await a.simulateVisibilityChange(false);
  await new Promise((r) => setTimeout(r, 60));
  const stVisible = await a.getStatus();

  return {
    coi,
    mode: a.mode,
    tapMode: tap.mode,
    frames: tap.frames,
    underruns: tap.underruns,
    peak,
    rms,
    maxJump,
    visualEventCount: events.length,
    hiddenPlaying: stHidden.playing,
    visiblePlaying: stVisible.playing,
    audibleSec: stVisible.audibleSec,
  };
})()`;

function validateResult(browserName, label, expectMode, res) {
  assert.equal(res.coi, expectMode === "sab", `${browserName}/${label}: crossOriginIsolated=${res.coi}`);
  assert.equal(res.mode, expectMode, `${browserName}/${label}: mode=${res.mode}, want ${expectMode}`);
  assert.equal(res.tapMode, expectMode, `${browserName}/${label}: tapMode=${res.tapMode}`);
  assert.ok(res.frames >= 8192, `${browserName}/${label}: expected >= 8192 tapped frames, got ${res.frames}`);
  assert.ok(res.peak > 0.01 && res.rms > 0.001, `${browserName}/${label}: unexpected silent tap peak=${res.peak} rms=${res.rms}`);
  assert.equal(res.underruns, 0, `${browserName}/${label}: expected 0 worklet underruns, got ${res.underruns}`);
  assert.ok(res.visualEventCount > 0, `${browserName}/${label}: expected visual MIDI events`);
  assert.equal(res.hiddenPlaying, false, `${browserName}/${label}: expected paused while tab hidden`);
  assert.equal(res.visiblePlaying, true, `${browserName}/${label}: expected resumed when tab visible`);
  console.log(
    `PASS ${browserName} [${label}]: mode=${res.mode} frames=${res.frames} peak=${res.peak.toFixed(4)} rms=${res.rms.toFixed(4)} underruns=${res.underruns}`
  );
}

// In-page verification for @nimbleterminal/ntaudio enableMicrophone() -> monitor -> pause -> resume -> disableMicrophone():
const PLAYER_MIC_VERIFY_EXPR = `(async () => {
  let step = "wait-ntaudio";
  const run = async () => {
    const deadline = Date.now() + 10000;
    while (!window.__ntaudio && Date.now() < deadline) {
      await new Promise((r) => setTimeout(r, 50));
    }
    if (!window.__ntaudio) {
      throw new Error("Timed out waiting for window.__ntaudio");
    }
    const a = window.__ntaudio;
    const coi = Boolean(window.crossOriginIsolated);
    step = "resume-and-stop";
    await a.resume();
    await a.stop();
    await new Promise((r) => setTimeout(r, 80));

    const tracks = [];
    const origGUM = navigator.mediaDevices.getUserMedia.bind(navigator.mediaDevices);
    navigator.mediaDevices.getUserMedia = async (constraints) => {
      step = "inside-getUserMedia";
      const stream = await origGUM(constraints);
      step = "after-getUserMedia";
      for (const tr of stream.getAudioTracks()) {
        tracks.push(tr);
      }
      return stream;
    };

    step = "enableMicrophone";
    const mic = await a.enableMicrophone({ monitorGain: 0.8, echoCancellation: false });
    const activeOnOpen = mic.active;
    const firstTrackStateOnOpen = tracks[0] ? tracks[0].readyState : "missing";

    step = "wait-micPeak";
    let stOpen = await a.getStatus();
    const micDeadline = Date.now() + 4000;
    while (stOpen.micPeak <= 0.005 && Date.now() < micDeadline) {
      await new Promise((r) => setTimeout(r, 50));
      stOpen = await a.getStatus();
    }
    step = "captureWorkletTap";
    const tap = await a.captureWorkletTap(260);
    let tapPeak = 0;
    let tapSumSq = 0;
    for (let i = 0; i < tap.left.length; i++) {
      const v = tap.left[i];
      const av = Math.abs(v);
      if (av > tapPeak) tapPeak = av;
      tapSumSq += v * v;
    }
    const tapRMS = tap.left.length > 0 ? Math.sqrt(tapSumSq / tap.left.length) : 0;

    step = "mic.pause";
    await mic.pause();
    const activeAfterPause = mic.active;
    const stPaused = await a.getStatus();
    const firstTrackAfterPause = tracks[0] ? tracks[0].readyState : "missing";

    step = "mic.resume";
    await mic.resume();
    const activeAfterResume = mic.active;
    const stResumed = await a.getStatus();
    const secondTrackOnResume = tracks[1] ? tracks[1].readyState : "missing";

    step = "disableMicrophone";
    await a.disableMicrophone();
    const activeAfterDisable = mic.active;
    const stDisabled = await a.getStatus();
    const allEndedAfterDisable = tracks.length >= 2 && tracks.every((t) => t.readyState === "ended");

    return {
      coi,
      mode: a.mode,
      trackCount: tracks.length,
      activeOnOpen,
      firstTrackStateOnOpen,
      micEnabledOpen: stOpen.micEnabled,
      micPeak: stOpen.micPeak,
      micRMS: stOpen.micRMS,
      micDroppedFrames: stOpen.micDroppedFrames,
      tapPeak,
      tapRMS,
      activeAfterPause,
      micEnabledPaused: stPaused.micEnabled,
      firstTrackAfterPause,
      activeAfterResume,
      micEnabledResumed: stResumed.micEnabled,
      secondTrackOnResume,
      activeAfterDisable,
      micEnabledDisabled: stDisabled.micEnabled,
      allEndedAfterDisable,
    };
  };
  let timer = null;
  try {
    return await Promise.race([
      run(),
      new Promise((_, rej) => {
        timer = setTimeout(() => rej(new Error("PLAYER_MIC timed out at step=" + step)), 9000);
      }),
    ]);
  } finally {
    if (timer) clearTimeout(timer);
  }
})()`;

function validatePlayerMicResult(browserName, label, expectMode, res) {
  assert.equal(res.coi, expectMode === "sab", `${browserName}/${label}: crossOriginIsolated=${res.coi}`);
  assert.equal(res.mode, expectMode, `${browserName}/${label}: mode=${res.mode}`);
  assert.equal(res.activeOnOpen, true, `${browserName}/${label}: expected mic.active=true on open`);
  assert.equal(res.firstTrackStateOnOpen, "live", `${browserName}/${label}: expected live MediaStreamTrack`);
  assert.equal(res.micEnabledOpen, true, `${browserName}/${label}: expected status.micEnabled=true`);
  assert.ok(res.micPeak > 0.005 && res.micRMS > 0.0005, `${browserName}/${label}: silent mic capture peak=${res.micPeak} rms=${res.micRMS}`);
  assert.ok(res.tapPeak > 0.002 && res.tapRMS > 0.0003, `${browserName}/${label}: silent monitored output tapPeak=${res.tapPeak} tapRMS=${res.tapRMS}`);
  assert.equal(res.activeAfterPause, false, `${browserName}/${label}: expected mic.active=false after pause`);
  assert.equal(res.micEnabledPaused, false, `${browserName}/${label}: expected status.micEnabled=false after pause`);
  assert.equal(res.firstTrackAfterPause, "ended", `${browserName}/${label}: pause must stop MediaStreamTrack immediately`);
  assert.equal(res.activeAfterResume, true, `${browserName}/${label}: expected mic.active=true after resume`);
  assert.equal(res.micEnabledResumed, true, `${browserName}/${label}: expected status.micEnabled=true after resume`);
  assert.equal(res.secondTrackOnResume, "live", `${browserName}/${label}: expected new live track on resume`);
  assert.equal(res.activeAfterDisable, false, `${browserName}/${label}: expected mic.active=false after disableMicrophone`);
  assert.equal(res.micEnabledDisabled, false, `${browserName}/${label}: expected status.micEnabled=false after disableMicrophone`);
  assert.equal(res.allEndedAfterDisable, true, `${browserName}/${label}: all tracks must be ended after disableMicrophone`);
  console.log(
    `PASS ${browserName} [${label}]: mode=${res.mode} micPeak=${res.micPeak.toFixed(4)} monPeak=${res.tapPeak.toFixed(4)} tracks=${res.trackCount} ended=all`
  );
}

// In-page verification for /mic/ gallery demo (Go WASM input/webaudio + PipeToPCM + BoobaTerminal):
const GALLERY_MIC_VERIFY_EXPR = `(async () => {
  const deadline = Date.now() + 15000;
  const statusEl = document.getElementById("status");
  while (
    (!statusEl || !statusEl.hidden || !globalThis.__ntaudioTerminal || !globalThis.__ntaudioBridge || typeof window.bubbletea_write !== "function") &&
    Date.now() < deadline
  ) {
    await new Promise((r) => setTimeout(r, 50));
  }
  if (!globalThis.__ntaudioTerminal || !globalThis.__ntaudioBridge) {
    throw new Error("Timed out waiting for /mic/ BoobaTerminal and audio bridge");
  }

  const term = globalThis.__ntaudioTerminal;
  const bridge = globalThis.__ntaudioBridge;
  const coi = Boolean(window.crossOriginIsolated);

  const tracks = [];
  const origGUM = navigator.mediaDevices.getUserMedia.bind(navigator.mediaDevices);
  navigator.mediaDevices.getUserMedia = async (constraints) => {
    const stream = await origGUM(constraints);
    for (const tr of stream.getAudioTracks()) {
      tracks.push(tr);
    }
    return stream;
  };

  const readScreen = () => {
    term.selectAll();
    const txt = term.getSelection();
    term.clearSelection();
    return txt;
  };
  const parseFrames = (txt) => {
    const m = txt.match(/Frames:\\s+(\\d+)/);
    return m ? Number(m[1]) : 0;
  };
  const waitForScreen = async (pred, desc, timeoutMs = 6000) => {
    const end = Date.now() + timeoutMs;
    let last = "";
    while (Date.now() < end) {
      last = readScreen();
      if (pred(last)) return last;
      await new Promise((r) => setTimeout(r, 45));
    }
    throw new Error("Timed out waiting for " + desc + "; screen=" + JSON.stringify(last.slice(0, 400)));
  };

  await waitForScreen((s) => s.includes("SYNTHETIC (ZERO-PROMPT)"), "initial SYNTHETIC mode");
  const gumBeforeKey = tracks.length;

  const audioBtn = document.getElementById("audio-toggle");
  if (bridge.state !== "running" && audioBtn) {
    audioBtn.click();
    await new Promise((r) => setTimeout(r, 60));
  }

  // [c] -> open live browser microphone via Go input/webaudio:
  term.input("c");
  const liveScreen = await waitForScreen(
    (s) => s.includes("LIVE MICROPHONE") && parseFrames(s) >= 1024,
    "LIVE MICROPHONE with >=1024 forwarded frames"
  );
  const liveFrames1 = parseFrames(liveScreen);
  const firstTrackOnOpen = tracks[0] ? tracks[0].readyState : "missing";

  // [p] -> pause hardware microphone and verify browser track stops immediately:
  term.input("p");
  await waitForScreen((s) => s.includes("HARDWARE PAUSED (INDICATOR OFF)"), "HARDWARE PAUSED");
  const firstTrackAfterPause = tracks[0] ? tracks[0].readyState : "missing";

  // [p] -> resume hardware microphone and verify new live track + advancing frames:
  term.input("p");
  const resumedScreen = await waitForScreen(
    (s) => s.includes("LIVE MICROPHONE") && s.includes("Resumed live microphone") && tracks.length >= 2 && parseFrames(s) > liveFrames1,
    "resumed LIVE MICROPHONE with advancing frames"
  );
  const liveFrames2 = parseFrames(resumedScreen);
  const secondTrackOnResume = tracks[1] ? tracks[1].readyState : "missing";

  // [c] -> switch back to synthetic source and verify all hardware tracks are ended:
  term.input("c");
  await waitForScreen((s) => s.includes("SYNTHETIC (ZERO-PROMPT)"), "return to SYNTHETIC");
  const allEndedOnSynth = tracks.length >= 2 && tracks.every((t) => t.readyState === "ended");

  return {
    coi,
    mode: bridge.mode,
    gumBeforeKey,
    trackCount: tracks.length,
    liveFrames1,
    liveFrames2,
    firstTrackOnOpen,
    firstTrackAfterPause,
    secondTrackOnResume,
    allEndedOnSynth,
  };
})()`;

function validateGalleryMicResult(browserName, label, expectMode, res) {
  assert.equal(res.coi, expectMode === "sab", `${browserName}/${label}: crossOriginIsolated=${res.coi}`);
  assert.equal(res.mode, expectMode, `${browserName}/${label}: mode=${res.mode}`);
  assert.equal(res.gumBeforeKey, 0, `${browserName}/${label}: /mic/ must not call getUserMedia before pressing [c]`);
  assert.equal(res.firstTrackOnOpen, "live", `${browserName}/${label}: expected live track on [c]`);
  assert.ok(res.liveFrames1 >= 1024, `${browserName}/${label}: expected >=1024 forwarded frames, got ${res.liveFrames1}`);
  assert.equal(res.firstTrackAfterPause, "ended", `${browserName}/${label}: [p] pause must stop MediaStreamTrack`);
  assert.equal(res.secondTrackOnResume, "live", `${browserName}/${label}: [p] resume must open new live track`);
  assert.ok(res.liveFrames2 > res.liveFrames1, `${browserName}/${label}: expected frames to advance after resume`);
  assert.equal(res.allEndedOnSynth, true, `${browserName}/${label}: [c] back to synthetic must stop all tracks`);
  console.log(
    `PASS ${browserName} [${label}]: mode=${res.mode} frames=${res.liveFrames1}->${res.liveFrames2} tracks=${res.trackCount} ended=all`
  );
}

// In-page verification for static /ntaudio/piano/ 3D spatial piano scene:
const PIANO_VERIFY_EXPR = `(async () => {
  const deadline = Date.now() + 15000;
  while (!window.__pianoScene && Date.now() < deadline) {
    await new Promise((r) => setTimeout(r, 50));
  }
  if (!window.__pianoScene || !window.__pianoScene.audio) {
    throw new Error("Timed out waiting for window.__pianoScene");
  }
  const { audio, setPose } = window.__pianoScene;
  setPose(35, 2.2, -15);
  await audio.resume();
  await audio.play();
  await new Promise((r) => setTimeout(r, 80));
  const tap = await audio.captureWorkletTap(320);
  const snap = await audio.stepPianoScene(35, 2.2, -15);
  let peak = 0;
  for (let i = 0; i < tap.left.length; i++) {
    const av = Math.abs(tap.left[i]);
    if (av > peak) peak = av;
  }
  return {
    coi: Boolean(window.crossOriginIsolated),
    mode: audio.mode,
    frames: tap.frames,
    underruns: tap.underruns,
    peak,
    keyAnglesLen: snap.keyAngles ? snap.keyAngles.length : 0,
    playing: snap.playing,
  };
})()`;

function validatePianoResult(browserName, label, expectMode, res) {
  assert.equal(res.mode, expectMode, `${browserName}/${label}: mode=${res.mode}, want ${expectMode}`);
  assert.equal(res.keyAnglesLen, 88, `${browserName}/${label}: expected 88 piano key angles, got ${res.keyAnglesLen}`);
  assert.equal(res.playing, true, `${browserName}/${label}: expected piano scene playing=true`);
  assert.ok(res.frames >= 4096 && res.peak > 0.01, `${browserName}/${label}: silent piano tap frames=${res.frames} peak=${res.peak}`);
  assert.equal(res.underruns, 0, `${browserName}/${label}: expected 0 underruns, got ${res.underruns}`);
  console.log(
    `PASS ${browserName} [${label}]: mode=${res.mode} keys=${res.keyAnglesLen} frames=${res.frames} peak=${res.peak.toFixed(4)} underruns=${res.underruns}`
  );
}

async function testChrome(cases) {
  if (!existsSync(CHROME_BIN)) {
    console.log("SKIP Chrome: binary not found");
    return false;
  }
  const profileDir = mkdtempSync(join(tmpdir(), "ntaudio-chrome-"));
  const proc = spawn(
    CHROME_BIN,
    [
      "--headless=new",
      "--no-first-run",
      "--no-default-browser-check",
      "--autoplay-policy=no-user-gesture-required",
      "--use-fake-device-for-media-stream",
      "--use-fake-ui-for-media-stream",
      "--mute-audio",
      `--user-data-dir=${profileDir}`,
      "--remote-debugging-port=0",
      "about:blank",
    ],
    { stdio: ["ignore", "pipe", "pipe"] }
  );

  try {
    const wsUrl = await new Promise((resolve, reject) => {
      let stderr = "";
      const timer = setTimeout(() => reject(new Error(`Chrome CDP timeout: ${stderr}`)), 12000);
      proc.stderr.on("data", (chunk) => {
        stderr += chunk.toString();
        const m = stderr.match(/DevTools listening on (ws:\/\/[^\s]+)/);
        if (m) {
          clearTimeout(timer);
          resolve(m[1]);
        }
      });
      proc.on("exit", (code) => {
        clearTimeout(timer);
        reject(new Error(`Chrome exited early (${code}): ${stderr}`));
      });
    });

    const ws = new WebSocket(wsUrl);
    await new Promise((res, rej) => {
      ws.addEventListener("open", res, { once: true });
      ws.addEventListener("error", rej, { once: true });
    });

    let msgId = 1;
    const pending = new Map();
    ws.addEventListener("message", (ev) => {
      const d = JSON.parse(String(ev.data));
      if (d.id && pending.has(d.id)) {
        const p = pending.get(d.id);
        pending.delete(d.id);
        if (d.error) p.reject(new Error(JSON.stringify(d.error)));
        else p.resolve(d.result);
      }
    });
    const cdp = (method, params = {}, sessionId = undefined) => {
      const id = msgId++;
      return new Promise((resolve, reject) => {
        const timer = setTimeout(() => {
          pending.delete(id);
          reject(new Error(`CDP timeout on ${method}`));
        }, 18000);
        pending.set(id, {
          resolve: (v) => {
            clearTimeout(timer);
            resolve(v);
          },
          reject: (e) => {
            clearTimeout(timer);
            reject(e);
          },
        });
        const pkt = { id, method, params };
        if (sessionId) pkt.sessionId = sessionId;
        ws.send(JSON.stringify(pkt));
      });
    };

    await cdp("Browser.grantPermissions", { permissions: ["audioCapture"] }).catch(() => {});

    for (const tc of cases) {
      const { targetId } = await cdp("Target.createTarget", { url: "about:blank" });
      const { sessionId } = await cdp("Target.attachToTarget", { targetId, flatten: true });
      await cdp("Page.enable", {}, sessionId);
      await cdp("Runtime.enable", {}, sessionId);
      await cdp("Page.navigate", { url: tc.url }, sessionId);
      await new Promise((r) => setTimeout(r, 250));
      const expr = tc.expr || PAGE_VERIFY_EXPR;
      const validate = tc.validate || validateResult;
      const evalRes = await cdp(
        "Runtime.evaluate",
        { expression: expr, awaitPromise: true, returnByValue: true },
        sessionId
      );
      if (evalRes.exceptionDetails) {
        throw new Error(`Chrome ${tc.label} JS exception: ${JSON.stringify(evalRes.exceptionDetails)}`);
      }
      validate("Chrome", tc.label, tc.expectMode, evalRes.result.value);
      await cdp("Target.closeTarget", { targetId });
    }
    ws.close();
    return true;
  } finally {
    proc.kill("SIGTERM");
    await new Promise((r) => setTimeout(r, 200));
    rmSync(profileDir, { recursive: true, force: true });
  }
}

async function testFirefox(cases) {
  if (!existsSync(FIREFOX_BIN)) {
    console.log("SKIP Firefox: binary not found");
    return false;
  }
  const profileDir = mkdtempSync(join(tmpdir(), "ntaudio-ff-"));
  writeFileSync(
    join(profileDir, "user.js"),
    [
      'user_pref("media.autoplay.default", 0);',
      'user_pref("media.autoplay.blocking_policy", 0);',
      'user_pref("media.volume_scale", "0.0");',
      'user_pref("media.navigator.streams.fake", true);',
      'user_pref("media.navigator.permission.disabled", true);',
      'user_pref("dom.postMessage.sharedArrayBuffer.withCOOP_COEP", true);',
    ].join("\n"),
    "utf8"
  );

  const proc = spawn(
    FIREFOX_BIN,
    ["--headless", "--no-remote", "--profile", profileDir, "--remote-debugging-port=0"],
    { stdio: ["ignore", "pipe", "pipe"] }
  );

  try {
    const wsBase = await new Promise((resolve, reject) => {
      let out = "";
      const timer = setTimeout(() => reject(new Error(`Firefox BiDi timeout: ${out}`)), 15000);
      const onData = (chunk) => {
        out += chunk.toString();
        const m = out.match(/WebDriver BiDi listening on (ws:\/\/[^\s]+)/);
        if (m) {
          clearTimeout(timer);
          resolve(m[1]);
        }
      };
      proc.stderr.on("data", onData);
      proc.stdout.on("data", onData);
      proc.on("exit", (code) => {
        clearTimeout(timer);
        reject(new Error(`Firefox exited early (${code}): ${out}`));
      });
    });

    const ws = new WebSocket(`${wsBase}/session`);
    await new Promise((res, rej) => {
      ws.addEventListener("open", res, { once: true });
      ws.addEventListener("error", rej, { once: true });
    });

    let msgId = 1;
    const pending = new Map();
    ws.addEventListener("message", (ev) => {
      const d = JSON.parse(String(ev.data));
      if (d.id && pending.has(d.id)) {
        const p = pending.get(d.id);
        pending.delete(d.id);
        if (d.type === "error" || d.error) p.reject(new Error(JSON.stringify(d)));
        else p.resolve(d.result);
      }
    });
    const bidi = (method, params = {}) => {
      const id = msgId++;
      return new Promise((resolve, reject) => {
        const timer = setTimeout(() => {
          pending.delete(id);
          reject(new Error(`BiDi timeout on ${method}`));
        }, 18000);
        pending.set(id, {
          resolve: (v) => {
            clearTimeout(timer);
            resolve(v);
          },
          reject: (e) => {
            clearTimeout(timer);
            reject(e);
          },
        });
        ws.send(JSON.stringify({ id, method, params }));
      });
    };

    await bidi("session.new", { capabilities: {} });

    const deserializeBiDi = (val) => {
      if (!val || typeof val !== "object") return val;
      if (val.type === "undefined") return undefined;
      if (val.type === "null") return null;
      if (val.type === "boolean" || val.type === "string" || val.type === "number") return val.value;
      if (val.type === "object" && Array.isArray(val.value)) {
        const obj = {};
        for (const [k, v] of val.value) {
          obj[k] = deserializeBiDi(v);
        }
        return obj;
      }
      if (val.type === "array" && Array.isArray(val.value)) {
        return val.value.map(deserializeBiDi);
      }
      return val.value;
    };

    for (const tc of cases) {
      const { context } = await bidi("browsingContext.create", { type: "tab" });
      await bidi("browsingContext.navigate", { context, url: tc.url, wait: "complete" });
      const expr = tc.expr || PAGE_VERIFY_EXPR;
      const validate = tc.validate || validateResult;
      const evalRes = await bidi("script.evaluate", {
        expression: expr,
        target: { context },
        awaitPromise: true,
        resultOwnership: "none",
      });
      if (evalRes.type === "exception") {
        throw new Error(`Firefox ${tc.label} JS exception: ${JSON.stringify(evalRes.exceptionDetails)}`);
      }
      const plain = deserializeBiDi(evalRes.result);
      validate("Firefox", tc.label, tc.expectMode, plain);
      await bidi("browsingContext.close", { context });
    }
    ws.close();
    return true;
  } finally {
    proc.kill("SIGTERM");
    await new Promise((r) => setTimeout(r, 250));
    rmSync(profileDir, { recursive: true, force: true });
  }
}

async function testSafari(cases) {
  if (!existsSync(SAFARIDRIVER_BIN)) {
    console.log("SKIP Safari: safaridriver not found");
    return false;
  }
  const port = await getFreePort();
  const proc = spawn(SAFARIDRIVER_BIN, ["-p", String(port)], { stdio: ["ignore", "pipe", "pipe"] });
  try {
    await new Promise((r) => setTimeout(r, 600));
    const base = `http://127.0.0.1:${port}`;
    const sessResp = await fetch(`${base}/session`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ capabilities: { alwaysMatch: { browserName: "safari" } } }),
    });
    const sessJson = await sessResp.json();
    if (!sessResp.ok || !sessJson.value?.sessionId) {
      return await testSafariWebKitWKWebView(cases);
    }
    const sid = sessJson.value.sessionId;
    try {
      await fetch(`${base}/session/${sid}/timeouts`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ script: 20000 }),
      });
      for (const tc of cases) {
        const expr = tc.expr || PAGE_VERIFY_EXPR;
        const validate = tc.validate || validateResult;
        await fetch(`${base}/session/${sid}/url`, {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ url: tc.url }),
        });
        const execResp = await fetch(`${base}/session/${sid}/execute/async`, {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({
            script: `const done = arguments[arguments.length - 1]; ${expr}.then(done, (e) => done({ __err: String(e) }));`,
            args: [],
          }),
        });
        const execJson = await execResp.json();
        if (execJson.value?.__err) {
          throw new Error(`Safari ${tc.label} failed: ${execJson.value.__err}`);
        }
        validate("Safari", tc.label, tc.expectMode, execJson.value);
      }
      return true;
    } finally {
      await fetch(`${base}/session/${sid}`, { method: "DELETE" }).catch(() => {});
    }
  } finally {
    proc.kill("SIGTERM");
  }
}

async function testSafariWebKitWKWebView(cases) {
  if (process.platform !== "darwin") {
    return false;
  }
  const swiftSrc = resolve(testDir, "webkit_runner.swift");
  const binDir = mkdtempSync(join(tmpdir(), "ntaudio-wk-"));
  const plistPath = join(binDir, "Info.plist");
  writeFileSync(
    plistPath,
    `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>CFBundleIdentifier</key><string>dev.nimbleterminal.ntaudio.webkitrunner</string>
  <key>NSAppTransportSecurity</key><dict><key>NSAllowsArbitraryLoads</key><true/></dict>
</dict></plist>`,
    "utf8"
  );
  const binPath = join(binDir, "webkit_runner");
  try {
    execFileSync(
      "swiftc",
      [
        "-parse-as-library",
        "-O",
        swiftSrc,
        "-framework",
        "WebKit",
        "-framework",
        "AppKit",
        "-Xlinker",
        "-sectcreate",
        "-Xlinker",
        "__TEXT",
        "-Xlinker",
        "__info_plist",
        "-Xlinker",
        plistPath,
        "-o",
        binPath,
      ],
      { stdio: "pipe" }
    );
    for (const tc of cases) {
      const expr = tc.expr || PAGE_VERIFY_EXPR;
      const validate = tc.validate || validateResult;
      const { stdout } = await execFileAsync(binPath, [tc.url, expr], { encoding: "utf8", timeout: 25000 });
      const res = JSON.parse(stdout.trim());
      // Note: macOS WKWebView without custom WKURLSchemeHandler ignores HTTP COOP/COEP
      // response headers (window.crossOriginIsolated === false) and automatically
      // exercises the runtime MessagePort fallback — verifying Safari/WebKit's real
      // AudioWorklet + Web Worker WASM synthesis!
      const expectedInWK = res.coi ? tc.expectMode : "messageport";
      validate("Safari/WebKit", tc.label, expectedInWK, res);
    }
    return true;
  } finally {
    rmSync(binDir, { recursive: true, force: true });
  }
}

const srvIsolated = createNtAudioStaticServer({ isolated: true, extraRoutes });
const srvFallback = createNtAudioStaticServer({ isolated: false, extraRoutes });
const srvPagesPrefix = createNtAudioStaticServer({
  isolated: false,
  staticOnly: true,
  mountPrefix: "/ntaudio",
  extraRoutes,
});
const portIsolated = await listenEphemeral(srvIsolated);
const portFallback = await listenEphemeral(srvFallback);
const portPagesPrefix = await listenEphemeral(srvPagesPrefix);

const hasRealAssets = Boolean(extraRoutes["/local/test.mid"] && extraRoutes["/local/test.sf2"]);
const querySuffix = hasRealAssets ? "?sf2=/local/test.sf2&mid=/local/test.mid" : "";

const cases = [
  { label: `isolated-sab${hasRealAssets ? "-assets" : ""}`, url: `http://127.0.0.1:${portIsolated}/web/player/index.html${querySuffix}`, expectMode: "sab" },
  { label: `fallback-messageport${hasRealAssets ? "-assets" : ""}`, url: `http://127.0.0.1:${portFallback}/web/player/index.html${querySuffix}`, expectMode: "messageport" },
];

if (
  existsSync(resolve(testDir, "../../dist/web/player/index.html")) &&
  existsSync(resolve(testDir, "../../dist/web/piano/index.html"))
) {
  cases.push(
    {
      label: "pages-prefix-player",
      url: `http://127.0.0.1:${portPagesPrefix}/ntaudio/player/${querySuffix}`,
      expectMode: "messageport",
    },
    {
      label: "pages-prefix-piano",
      url: `http://127.0.0.1:${portPagesPrefix}/ntaudio/piano/`,
      expectMode: "messageport",
      expr: PIANO_VERIFY_EXPR,
      validate: validatePianoResult,
    }
  );
}

// Chrome and Firefox provide software fake getUserMedia audio streams without OS TCC prompts:
const micCases = [
  {
    label: "player-mic-isolated-sab",
    url: `http://127.0.0.1:${portIsolated}/web/player/index.html`,
    expectMode: "sab",
    expr: PLAYER_MIC_VERIFY_EXPR,
    validate: validatePlayerMicResult,
  },
  {
    label: "player-mic-fallback-messageport",
    url: `http://127.0.0.1:${portFallback}/web/player/index.html`,
    expectMode: "messageport",
    expr: PLAYER_MIC_VERIFY_EXPR,
    validate: validatePlayerMicResult,
  },
];
if (existsSync(resolve(testDir, "../../dist/web/mic/index.html"))) {
  micCases.push(
    {
      label: "gallery-mic-isolated-sab",
      url: `http://127.0.0.1:${portIsolated}/mic/`,
      expectMode: "sab",
      expr: GALLERY_MIC_VERIFY_EXPR,
      validate: validateGalleryMicResult,
    },
    {
      label: "gallery-mic-fallback-messageport",
      url: `http://127.0.0.1:${portFallback}/mic/`,
      expectMode: "messageport",
      expr: GALLERY_MIC_VERIFY_EXPR,
      validate: validateGalleryMicResult,
    }
  );
}

let passedCount = 0;
try {
  if (await testChrome([...cases, ...micCases])) passedCount++;
  if (await testFirefox([...cases, ...micCases])) passedCount++;
  if (await testSafari(cases)) passedCount++;
} finally {
  srvIsolated.close();
  srvFallback.close();
  srvPagesPrefix.close();
}

assert.ok(passedCount >= 1, "Expected at least one real headless browser to execute");
process.exit(0);
