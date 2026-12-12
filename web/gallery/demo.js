// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

const status = document.getElementById('status');
const audioBtn = document.getElementById('audio-toggle');
let activeTerminal = null;

function focusTerminal() {
  if (activeTerminal && typeof activeTerminal.focus === 'function') {
    activeTerminal.focus();
  }
}

function fail(error) {
  status.hidden = false;
  status.textContent = `Unable to start the demo: ${error.message || error}. Reload to retry.`;
  console.error(error);
}

async function setupAudioBridge(base) {
  const useSAB =
    typeof crossOriginIsolated !== 'undefined' &&
    crossOriginIsolated &&
    typeof SharedArrayBuffer !== 'undefined';

  const capacityFrames = 32768;
  const controlSAB = useSAB ? new SharedArrayBuffer(16) : null;
  const sampleSAB = useSAB ? new SharedArrayBuffer(capacityFrames * 2 * 4) : null;
  const controlInt32 = controlSAB ? new Int32Array(controlSAB) : null;
  const sampleBytes = sampleSAB ? new Uint8Array(sampleSAB) : null;

  const AudioCtx = window.AudioContext || window.webkitAudioContext;
  const ctx = new AudioCtx({ sampleRate: 48000, latencyHint: 'interactive' });

  await ctx.audioWorklet.addModule(new URL('../ntaudio-worklet.js', base).href);
  const workletNode = new AudioWorkletNode(ctx, 'ntaudio-worklet-processor', {
    numberOfInputs: 0,
    numberOfOutputs: 1,
    outputChannelCount: [2],
    processorOptions: {
      mode: useSAB ? 'sab' : 'messageport',
      capacityFrames,
      controlSAB,
      sampleSAB,
    },
  });
  workletNode.connect(ctx.destination);

  let onStateCb = null;
  let onClockCb = null;
  let userPaused = false;
  let wasRunningBeforeHide = false;

  // Attach the dedicated worklet MessageChannel in both SAB and MessagePort
  // modes so 5.33 ms real-time worklet clock ticks drive Pump.Step() even when
  // main-thread setTimeout timers are coalesced or throttled.
  const ch = new MessageChannel();
  const workerPort = ch.port1;
  workerPort.onmessage = (ev) => {
    if (ev.data && ev.data.t === 'clk' && onClockCb) {
      onClockCb(ev.data.r, ev.data.u);
    }
  };
  workletNode.port.postMessage({ t: 'attach-worker-port', port: ch.port2 }, [ch.port2]);

  const currentOutputLatencySec = () => (ctx.baseLatency || 0) + (ctx.outputLatency || 0);

  const updateAudioButton = () => {
    if (!audioBtn) return;
    const running = ctx.state === 'running';
    audioBtn.dataset.running = running ? 'true' : 'false';
    const modeTag = useSAB ? 'SAB' : 'Port';
    audioBtn.textContent = running ? `Audio: ON (${modeTag})` : 'Click to Enable Audio';
  };

  const notifyGoState = () => {
    updateAudioButton();
    if (onStateCb) {
      onStateCb(ctx.state, currentOutputLatencySec());
    }
  };
  ctx.addEventListener('statechange', notifyGoState);
  updateAudioButton();

  const ensureRunning = (ev) => {
    if (
      audioBtn &&
      ev &&
      typeof Node !== 'undefined' &&
      ev.target instanceof Node &&
      audioBtn.contains(ev.target)
    ) {
      return;
    }
    if (!userPaused && ctx.state === 'suspended') {
      ctx.resume().then(notifyGoState).catch(() => {});
    }
  };

  // Unlock WebAudio on the very first click, touch, or keypress outside #audio-toggle:
  window.addEventListener('pointerdown', ensureRunning, { capture: true });
  window.addEventListener('keydown', ensureRunning, { capture: true });

  if (audioBtn) {
    audioBtn.addEventListener('click', () => {
      if (ctx.state === 'running') {
        userPaused = true;
        wasRunningBeforeHide = false;
        if (onStateCb) {
          onStateCb('suspended', currentOutputLatencySec());
        }
        ctx.suspend().then(notifyGoState).catch(() => {});
      } else {
        userPaused = false;
        ctx.resume().then(notifyGoState).catch(() => {});
      }
      audioBtn.blur();
      focusTerminal();
    });
  }

  // Suspend AudioContext and pause the Go pump while backgrounded so 1 Hz
  // background-tab timer throttling never accrues underruns or inflates
  // AdaptiveDepth to maximum render-ahead latency.
  document.addEventListener('visibilitychange', () => {
    if (document.visibilityState === 'hidden') {
      if (ctx.state === 'running') {
        wasRunningBeforeHide = true;
        if (onStateCb) {
          onStateCb('suspended', currentOutputLatencySec());
        }
        ctx.suspend().then(notifyGoState).catch(() => {});
      }
    } else if (wasRunningBeforeHide && !userPaused) {
      wasRunningBeforeHide = false;
      ctx.resume().then(notifyGoState).catch(() => {});
    }
  });

  globalThis.__ntaudioBridge = {
    mode: useSAB ? 'sab' : 'messageport',
    sampleRate: ctx.sampleRate || 48000,
    get state() {
      return ctx.state;
    },
    get outputLatencySec() {
      return currentOutputLatencySec();
    },
    capacityFrames,
    controlInt32,
    sampleBytes,
    bindCallbacks(stateFn, clockFn) {
      onStateCb = stateFn;
      onClockCb = clockFn;
      notifyGoState();
    },
    postChunk(u8) {
      if (!workerPort) return;
      const copy = new Uint8Array(u8.byteLength);
      copy.set(u8);
      workerPort.postMessage({ t: 'chunk', buf: copy.buffer }, [copy.buffer]);
    },
  };
}

async function main() {
  const base = new URL('./', location.href);
  const wasmBytesPromise = fetch(new URL('app.wasm', base)).then((response) => {
    if (!response.ok) throw new Error(`WASM download returned ${response.status}`);
    return response.arrayBuffer();
  });

  const { BoobaTerminal, installActionBar } = await import(new URL('booba/booba.js', base).href);
  const terminal = new BoobaTerminal('terminal-container', { allowOSC7501Actions: true });
  await terminal.init();
  activeTerminal = terminal;
  globalThis.__ntaudioTerminal = terminal;

  const bar = document.getElementById('actions');
  if (bar) {
    terminal.setActionKeyEncoder({
      canEncode: (gesture) => terminal.encodeKey(gesture) !== null,
      encode: (gesture) => terminal.encodeKey(gesture),
    });
    const fit = () => terminal.fitAddon?.fit();
    installActionBar(terminal.actions, {
      parent: bar,
      openKeyboard: () => terminal.focus(),
      onLayout: () => {
        fit();
        setTimeout(fit, 150);
      },
    });
  }

  const go = new Go();
  const { instance } = await WebAssembly.instantiate(await wasmBytesPromise, go.importObject);
  await setupAudioBridge(base);
  go.run(instance).catch(fail);

  terminal.connectWasm();
  terminal.focus();
  status.hidden = true;
}

main().catch(fail);
