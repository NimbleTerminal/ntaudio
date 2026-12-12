// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

// Local HTTP server for the ntaudio Booba demo gallery, web player, 3D piano
// scene, and Playwright integration suite.
// Supports both cross-origin isolated mode (COOP/COEP -> SharedArrayBuffer)
// and non-isolated mode (--no-isolated -> MessagePort fallback).

import { createServer } from "node:http";
import { existsSync, readFileSync, statSync } from "node:fs";
import { dirname, extname, join, normalize, resolve } from "node:path";
import { fileURLToPath } from "node:url";

const webDir = dirname(fileURLToPath(import.meta.url));
const repoRoot = resolve(webDir, "..");
const galleryRoot = join(repoRoot, "dist", "web");

const MIME = {
  ".html": "text/html; charset=utf-8",
  ".js": "text/javascript; charset=utf-8",
  ".mjs": "text/javascript; charset=utf-8",
  ".css": "text/css; charset=utf-8",
  ".svg": "image/svg+xml",
  ".png": "image/png",
  ".json": "application/json; charset=utf-8",
  ".wasm": "application/wasm",
  ".sf2": "application/octet-stream",
  ".mid": "audio/midi",
};

function resolveCandidate(pathname, staticOnly = false) {
  const rel = normalize(pathname).replace(/^(\.\.(\/|\\|$))+/, "").replace(/^[/\\]+/, "");
  const bases = staticOnly ? [galleryRoot] : [galleryRoot, repoRoot, webDir];
  for (const base of bases) {
    const candidate = join(base, rel);
    if (!existsSync(candidate)) continue;
    const st = statSync(candidate);
    if (st.isDirectory()) {
      const idx = join(candidate, "index.html");
      if (existsSync(idx) && statSync(idx).isFile()) {
        return { filePath: idx, isDirIndex: true };
      }
      continue;
    }
    return { filePath: candidate, isDirIndex: false };
  }
  return null;
}

export function createNtAudioStaticServer({ isolated = true, extraRoutes = {}, staticOnly = false, mountPrefix = "" } = {}) {
  const cleanPrefix = mountPrefix ? "/" + mountPrefix.replace(/^\/+|\/+$/g, "") : "";
  return createServer((req, res) => {
    const u = new URL(req.url || "/", "http://127.0.0.1");
    const rawPathname = decodeURIComponent(u.pathname);
    let pathname = rawPathname;

    if (cleanPrefix) {
      if (rawPathname === cleanPrefix) {
        res.writeHead(302, { Location: `${cleanPrefix}/${u.search}` });
        res.end();
        return;
      }
      if (!rawPathname.startsWith(`${cleanPrefix}/`)) {
        res.writeHead(404, { "Content-Type": "text/plain" });
        res.end("Not found");
        return;
      }
      pathname = rawPathname.slice(cleanPrefix.length) || "/";
    } else if (!staticOnly && pathname === "/" && !existsSync(join(galleryRoot, "index.html"))) {
      pathname = "/web/player/index.html";
    }

    let filePath = extraRoutes[pathname] || extraRoutes[rawPathname] || "";
    if (!filePath) {
      const resolved = resolveCandidate(pathname, staticOnly);
      if (resolved) {
        if (resolved.isDirIndex && !rawPathname.endsWith("/")) {
          res.writeHead(302, { Location: `${rawPathname}/${u.search}` });
          res.end();
          return;
        }
        filePath = resolved.filePath;
      }
    }

    if (!filePath || !existsSync(filePath) || statSync(filePath).isDirectory()) {
      res.writeHead(404, { "Content-Type": "text/plain" });
      res.end("Not found");
      return;
    }

    const headers = {
      "Content-Type": MIME[extname(filePath)] || "application/octet-stream",
      "Cache-Control": "no-store",
    };
    if (isolated) {
      headers["Cross-Origin-Opener-Policy"] = "same-origin";
      headers["Cross-Origin-Embedder-Policy"] = "require-corp";
      headers["Cross-Origin-Resource-Policy"] = "same-origin";
    }

    const body = readFileSync(filePath);
    res.writeHead(200, headers);
    res.end(body);
  });
}

if (import.meta.url === `file://${process.argv[1]}`) {
  const args = process.argv.slice(2);
  const isolated = !args.includes("--no-isolated");
  const portIdx = args.indexOf("--port");
  const port = portIdx >= 0 && args[portIdx + 1] ? Number(args[portIdx + 1]) : 8090;

  const srv = createNtAudioStaticServer({ isolated });
  srv.listen(port, "127.0.0.1", () => {
    console.log(`ntaudio gallery listening on http://127.0.0.1:${port}/ (crossOriginIsolated=${isolated})`);
    console.log(`  Guide:          http://127.0.0.1:${port}/docs/`);
    console.log(`  01 Sequencer:   http://127.0.0.1:${port}/sequencer/`);
    console.log(`  02 Spatial:     http://127.0.0.1:${port}/spatial/`);
    console.log(`  03 Live Mixer:  http://127.0.0.1:${port}/mixer/`);
    console.log(`  04 Synth Lab:   http://127.0.0.1:${port}/synth/`);
    console.log(`  05 Mic Lab:     http://127.0.0.1:${port}/mic/`);
    console.log(`  06 Web Player:  http://127.0.0.1:${port}/player/`);
    console.log(`  07 3D Piano:    http://127.0.0.1:${port}/piano/`);
  });
}
