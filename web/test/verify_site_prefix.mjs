// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

// Verifies that dist/web (built via `task build-site`) resolves every HTML page,
// stylesheet, poster SVG, Hugo guide asset, Booba WASM bundle, and Web Worker /
// AudioWorklet runtime asset cleanly under the GitHub Pages subpath (`/ntaudio/`
// by default, or PAGES_BASE_URL when configured).

import assert from "node:assert/strict";
import { existsSync, readdirSync, statSync } from "node:fs";
import { dirname, join, relative, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { createNtAudioStaticServer } from "../serve.mjs";

const testDir = dirname(fileURLToPath(import.meta.url));
const repoRoot = resolve(testDir, "../..");
const distWeb = join(repoRoot, "dist", "web");

assert.ok(existsSync(distWeb), `dist/web does not exist at ${distWeb}; run 'task build-site' first`);
assert.ok(existsSync(join(distWeb, ".nojekyll")), "dist/web/.nojekyll must exist for GitHub Pages");

const baseUrlStr = process.env.PAGES_BASE_URL || "https://nimbleterminal.github.io/ntaudio";
const baseOriginUrl = new URL(baseUrlStr);
const origin = baseOriginUrl.origin;
const mountPrefix = baseOriginUrl.pathname.replace(/\/+$/, ""); // e.g. "/ntaudio" or ""

const srv = createNtAudioStaticServer({
  isolated: false,
  staticOnly: true,
  mountPrefix,
});
const requestHandler = srv.listeners("request")[0];
assert.equal(typeof requestHandler, "function", "expected HTTP request listener");

function requestPath(urlPath, maxRedirects = 3) {
  let current = urlPath;
  for (let hop = 0; hop <= maxRedirects; hop++) {
    let statusCode = 200;
    let headers = {};
    const chunks = [];
    const req = { url: current, method: "GET", headers: {} };
    const res = {
      writeHead(code, hdrs = {}) {
        statusCode = code;
        headers = hdrs;
      },
      end(body) {
        if (body !== undefined) {
          chunks.push(Buffer.isBuffer(body) ? body : Buffer.from(String(body)));
        }
      },
    };
    requestHandler(req, res);
    if ((statusCode === 301 || statusCode === 302) && headers.Location && hop < maxRedirects) {
      current = headers.Location;
      continue;
    }
    return {
      statusCode,
      finalPath: current,
      headers,
      body: Buffer.concat(chunks),
    };
  }
  throw new Error(`Too many redirects starting at ${urlPath}`);
}

const pfx = mountPrefix; // e.g. "/ntaudio"

// 1. Root outside mountPrefix must 404 when mountPrefix is non-empty, and bare prefix must 302 -> prefix + "/":
if (pfx) {
  const outside = requestPath("/player/index.html", 0);
  assert.equal(outside.statusCode, 404, "requests outside mountPrefix must 404 in staticOnly mode");
  const bare = requestPath(pfx, 0);
  assert.equal(bare.statusCode, 302, `bare ${pfx} must redirect to ${pfx}/`);
  assert.equal(bare.headers.Location, `${pfx}/`);
}

// 2. Verify all required runtime entrypoints & dynamic JS/WASM assets under mountPrefix:
const requiredAssets = [
  `${pfx}/`,
  `${pfx}/gallery.css`,
  `${pfx}/demo.css`,
  `${pfx}/demo.js`,
  `${pfx}/ntaudio-worklet.js`,
  `${pfx}/player/`,
  `${pfx}/piano/`,
  `${pfx}/dist/index.js`,
  `${pfx}/dist/index.d.ts`,
  `${pfx}/dist/ntaudio-worker.js`,
  `${pfx}/dist/ntaudio-worklet.js`,
  `${pfx}/dist/ntaudio.wasm`,
  `${pfx}/dist/wasm_exec.js`,
  `${pfx}/docs/`,
  `${pfx}/docs/guide/`,
  `${pfx}/docs/guide/getting-started/`,
  `${pfx}/docs/guide/demos/`,
];
for (const demo of ["sequencer", "spatial", "mixer", "synth", "mic"]) {
  requiredAssets.push(
    `${pfx}/${demo}/`,
    `${pfx}/${demo}/app.wasm`,
    `${pfx}/${demo}/wasm_exec.js`,
    `${pfx}/${demo}/booba/booba.js`
  );
}

for (const assetPath of requiredAssets) {
  const res = requestPath(assetPath);
  assert.equal(res.statusCode, 200, `missing required Pages route ${assetPath} (got ${res.statusCode})`);
  assert.ok(res.body.length > 0, `empty response body for ${assetPath}`);
  if (assetPath.endsWith(".wasm")) {
    assert.equal(res.headers["Content-Type"], "application/wasm", `wrong MIME for ${assetPath}`);
  }
}

// 3. Crawl every HTML file in dist/web and verify all local href/src references stay within mountPrefix and return 200:
function collectHtmlFiles(dir, out = []) {
  for (const ent of readdirSync(dir)) {
    const full = join(dir, ent);
    const st = statSync(full);
    if (st.isDirectory()) {
      collectHtmlFiles(full, out);
    } else if (ent.endsWith(".html")) {
      out.push(full);
    }
  }
  return out;
}

const htmlFiles = collectHtmlFiles(distWeb);
assert.ok(htmlFiles.length >= 15, `expected gallery + demos + Hugo HTML pages, found ${htmlFiles.length}`);

const attrRe = /\b(?:href|src)\s*=\s*(?:"([^"]*)"|'([^']*)')/gi;
let checkedRefs = 0;

for (const htmlFile of htmlFiles) {
  const relPosix = relative(distWeb, htmlFile).split("\\").join("/");
  const pageRoute = relPosix === "index.html"
    ? `${pfx}/`
    : relPosix.endsWith("/index.html")
      ? `${pfx}/${relPosix.slice(0, -"index.html".length)}`
      : `${pfx}/${relPosix}`;
  const pageUrl = `${origin}${pageRoute}`;

  const pageRes = requestPath(pageRoute);
  assert.equal(pageRes.statusCode, 200, `failed serving HTML page ${pageRoute}`);
  const html = pageRes.body.toString("utf8");

  let m;
  while ((m = attrRe.exec(html)) !== null) {
    const rawRef = (m[1] ?? m[2] ?? "").trim();
    if (
      !rawRef ||
      rawRef.startsWith("#") ||
      rawRef.startsWith("mailto:") ||
      rawRef.startsWith("javascript:") ||
      rawRef.startsWith("data:")
    ) {
      continue;
    }
    const resolved = new URL(rawRef, pageUrl);
    if (resolved.origin !== origin) {
      continue; // External link (e.g. github.com, pkg.go.dev)
    }
    if (pfx) {
      assert.ok(
        resolved.pathname === pfx || resolved.pathname.startsWith(`${pfx}/`),
        `link '${rawRef}' in ${pageRoute} escaped mountPrefix '${pfx}' -> '${resolved.pathname}'`
      );
    }
    const targetRes = requestPath(resolved.pathname);
    assert.equal(
      targetRes.statusCode,
      200,
      `broken internal link/asset '${rawRef}' in ${pageRoute} -> '${resolved.pathname}' (status ${targetRes.statusCode})`
    );
    checkedRefs++;
  }
}

console.log(
  `PASS verify_site_prefix (${htmlFiles.length} HTML pages, ${requiredAssets.length} required routes, ${checkedRefs} internal refs verified under '${pfx || "/"}')`
);
