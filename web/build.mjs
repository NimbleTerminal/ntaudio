// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { copyFileSync, existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { stripTypeScriptTypes } from "node:module";
import { tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";

const root = dirname(fileURLToPath(import.meta.url));
const repoRoot = resolve(root, "..");
const srcPath = resolve(root, "src/index.ts");
const outDir = resolve(root, "dist");

/**
 * Advances past strings, template literals, and comments starting at `i`,
 * returning the index of the last character of the token (or `i` if plain code).
 */
function skipNonCodeToken(src, i) {
  const c = src[i];
  const next = src[i + 1];
  if (c === "/" && next === "/") {
    let j = i + 2;
    while (j < src.length && src[j] !== "\n") j++;
    return j - 1;
  }
  if (c === "/" && next === "*") {
    let j = i + 2;
    while (j + 1 < src.length && !(src[j] === "*" && src[j + 1] === "/")) j++;
    return Math.min(src.length - 1, j + 1);
  }
  if (c === '"' || c === "'" || c === "`") {
    const quote = c;
    let j = i + 1;
    while (j < src.length) {
      if (src[j] === "\\") {
        j += 2;
        continue;
      }
      if (quote === "`" && src[j] === "$" && src[j + 1] === "{") {
        let depth = 1;
        j += 2;
        while (j < src.length && depth > 0) {
          j = skipNonCodeToken(src, j);
          if (src[j] === "{") depth++;
          else if (src[j] === "}") depth--;
          j++;
        }
        continue;
      }
      if (src[j] === quote) return j;
      j++;
    }
    return src.length - 1;
  }
  return i;
}

function skipBalancedBlock(src, openBraceIdx) {
  assert.equal(src[openBraceIdx], "{", `Expected '{' at offset ${openBraceIdx}`);
  let depth = 1;
  let i = openBraceIdx + 1;
  while (i < src.length && depth > 0) {
    const jumped = skipNonCodeToken(src, i);
    if (jumped !== i) {
      i = jumped + 1;
      continue;
    }
    if (src[i] === "{") depth++;
    else if (src[i] === "}") depth--;
    i++;
  }
  assert.equal(depth, 0, "Unbalanced '{' in TypeScript source");
  return i;
}

function skipStatementToSemicolon(src, startIdx) {
  let brace = 0;
  let paren = 0;
  let bracket = 0;
  let i = startIdx;
  while (i < src.length) {
    const jumped = skipNonCodeToken(src, i);
    if (jumped !== i) {
      i = jumped + 1;
      continue;
    }
    const ch = src[i];
    if (ch === "{") brace++;
    else if (ch === "}") brace = Math.max(0, brace - 1);
    else if (ch === "(") paren++;
    else if (ch === ")") paren = Math.max(0, paren - 1);
    else if (ch === "[") bracket++;
    else if (ch === "]") bracket = Math.max(0, bracket - 1);
    else if (ch === ";" && brace === 0 && paren === 0 && bracket === 0) {
      return i + 1;
    }
    i++;
  }
  return src.length;
}

/**
 * Emits an isolatedDeclarations-compliant `.d.ts` surface from `src/index.ts`
 * without external npm dependencies, skipping all private implementation code
 * and function bodies.
 */
export function emitTypeDeclarations(tsSource) {
  const headerLines = [];
  for (const line of tsSource.split("\n")) {
    if (line.startsWith("//")) headerLines.push(line);
    else break;
  }

  const declarations = [];
  const exportedNames = new Set();
  const recordExport = (name) => {
    assert.ok(name, "Missing identifier in export declaration");
    assert.ok(!exportedNames.has(name), `Duplicate exported declaration in index.d.ts: ${name}`);
    exportedNames.add(name);
  };

  let i = 0;
  while (i < tsSource.length) {
    if (/\s/.test(tsSource[i])) {
      i++;
      continue;
    }
    const jumped = skipNonCodeToken(tsSource, i);
    if (jumped !== i) {
      i = jumped + 1;
      continue;
    }

    const rest = tsSource.slice(i);
    if (!/^export\b/.test(rest)) {
      // Skip non-exported top-level function / statement:
      const fnMatch = rest.match(/^(?:async\s+)?function\s+[A-Za-z0-9_$]+/);
      if (fnMatch) {
        let j = i + fnMatch[0].length;
        let paren = 0;
        while (j < tsSource.length) {
          const jj = skipNonCodeToken(tsSource, j);
          if (jj !== j) {
            j = jj + 1;
            continue;
          }
          if (tsSource[j] === "(") paren++;
          else if (tsSource[j] === ")") paren--;
          else if (tsSource[j] === "{" && paren === 0) break;
          j++;
        }
        i = skipBalancedBlock(tsSource, j);
        continue;
      }
      i = skipStatementToSemicolon(tsSource, i);
      continue;
    }

    const typeMatch = rest.match(/^export\s+type\s+([A-Za-z0-9_$]+)\b/);
    if (typeMatch) {
      recordExport(typeMatch[1]);
      const end = skipStatementToSemicolon(tsSource, i);
      declarations.push(tsSource.slice(i, end).trim());
      i = end;
      continue;
    }

    const ifaceMatch = rest.match(/^export\s+interface\s+([A-Za-z0-9_$]+)\b/);
    if (ifaceMatch) {
      recordExport(ifaceMatch[1]);
      let j = i + ifaceMatch[0].length;
      while (j < tsSource.length && tsSource[j] !== "{") {
        const jj = skipNonCodeToken(tsSource, j);
        j = jj !== j ? jj + 1 : j + 1;
      }
      const end = skipBalancedBlock(tsSource, j);
      declarations.push(tsSource.slice(i, end).trim());
      i = end;
      continue;
    }

    const fnExportMatch = rest.match(/^export\s+(async\s+)?function\s+([A-Za-z0-9_$]+)\s*/);
    if (fnExportMatch) {
      const fnName = fnExportMatch[2];
      recordExport(fnName);
      const sigStart = i + fnExportMatch[0].length;
      assert.equal(tsSource[sigStart], "(", `Expected '(' after exported function ${fnName}`);
      let j = sigStart;
      let paren = 0;
      let closeParenIdx = -1;
      while (j < tsSource.length) {
        const jj = skipNonCodeToken(tsSource, j);
        if (jj !== j) {
          j = jj + 1;
          continue;
        }
        if (tsSource[j] === "(") paren++;
        else if (tsSource[j] === ")") {
          paren--;
          if (paren === 0 && closeParenIdx < 0) {
            closeParenIdx = j;
          }
        } else if (tsSource[j] === "{" && paren === 0 && closeParenIdx >= 0) {
          break;
        }
        j++;
      }
      assert.ok(closeParenIdx > sigStart && tsSource[j] === "{", `Malformed signature on exported function ${fnName}`);
      const paramsText = tsSource.slice(sigStart, closeParenIdx + 1);
      const retText = tsSource.slice(closeParenIdx + 1, j).trim();
      assert.ok(retText.startsWith(":"), `Exported function ${fnName} must declare an explicit return type for isolatedDeclarations`);
      declarations.push(`export declare function ${fnName}${paramsText}${retText};`);
      i = skipBalancedBlock(tsSource, j);
      continue;
    }

    throw new Error(`Unsupported top-level export form in ${srcPath} near: ${rest.slice(0, 80)}`);
  }

  const dts = [...headerLines, "", ...declarations, ""].join("\n");

  // Structural verification: stripping TypeScript types from a valid .d.ts must
  // leave zero executable JavaScript statements!
  const strippedDts = stripTypeScriptTypes(dts, { mode: "strip" })
    .replace(/\/\*[\s\S]*?\*\//g, "")
    .replace(/\/\/[^\n]*/g, "")
    .trim();
  assert.equal(
    strippedDts,
    "",
    `Generated index.d.ts leaked executable runtime code:\n${strippedDts.slice(0, 200)}`
  );

  return dts;
}

function typeCheckGeneratedPackage(dtsPath) {
  const probeDir = mkdtempSync(join(tmpdir(), "ntaudio-dts-check-"));
  try {
    const consumerTs = join(probeDir, "consumer.ts");
    copyFileSync(resolve(outDir, "index.js"), join(probeDir, "index.js"));
    copyFileSync(dtsPath, join(probeDir, "index.d.ts"));
    writeFileSync(
      consumerTs,
      [
        '/* @ts-types="./index.d.ts" */',
        "import {",
        "  createNtAudio,",
        "  fetchWithCacheAndProgress,",
        "  type AudioState,",
        "  type CreateNtAudioOptions,",
        "  type LoadedMidiInfo,",
        "  type MicrophoneOptions,",
        "  type MicrophoneSession,",
        "  type NtAudioInstance,",
        "  type NtAudioStatus,",
        "  type SoundFontProgress,",
        "  type TransportMode,",
        "  type WebMidiSession,",
        "  type WorkletTapCapture,",
        '} from "./index.js";',
        "",
        "export async function verifyConsumerTypes(opts: CreateNtAudioOptions, micOpts: MicrophoneOptions): Promise<void> {",
        "  const buf: ArrayBuffer = await fetchWithCacheAndProgress('test.sf2', 'cache', (p: SoundFontProgress) => {",
        "    const _n: number = p.loaded + p.total + (p.cached ? 1 : 0);",
        "    void _n;",
        "  });",
        "  void buf;",
        "  const inst: NtAudioInstance = await createNtAudio(opts);",
        "  const instDefault: NtAudioInstance = await createNtAudio();",
        "  void instDefault;",
        "  const mode: TransportMode = inst.mode;",
        "  const st: AudioState = await inst.resume();",
        "  const info: LoadedMidiInfo = await inst.loadBuiltinDemo();",
        "  const mic: MicrophoneSession = await inst.enableMicrophone(micOpts);",
        "  const midi: WebMidiSession = await inst.enableWebMidi();",
        "  const tap: WorkletTapCapture = await inst.captureWorkletTap(50);",
        "  const status: NtAudioStatus = await inst.getStatus();",
        "  void [mode, st, info, mic, midi, tap, status];",
        "}",
        "",
      ].join("\n"),
      "utf8"
    );

    const hasTsc = spawnSync("which", ["tsc"], { stdio: "ignore" }).status === 0;
    if (hasTsc) {
      const r1 = spawnSync("tsc", ["-p", resolve(root, "tsconfig.json"), "--noEmit"], { encoding: "utf8" });
      if (r1.status !== 0) {
        throw new Error(`tsc check failed on web/src/index.ts:\n${r1.stdout}\n${r1.stderr}`);
      }
      writeFileSync(
        join(probeDir, "tsconfig.json"),
        JSON.stringify({
          compilerOptions: {
            target: "ES2022",
            module: "NodeNext",
            moduleResolution: "NodeNext",
            lib: ["ES2022", "DOM", "DOM.Iterable"],
            strict: true,
            noEmit: true,
            skipLibCheck: false,
          },
          include: ["consumer.ts", "index.d.ts"],
        }),
        "utf8"
      );
      const r2 = spawnSync("tsc", ["-p", join(probeDir, "tsconfig.json")], { encoding: "utf8" });
      if (r2.status !== 0) {
        throw new Error(`tsc check failed on generated web/dist/index.d.ts:\n${r2.stdout}\n${r2.stderr}`);
      }
      return;
    }

    const hasDeno = spawnSync("which", ["deno"], { stdio: "ignore" }).status === 0;
    if (hasDeno) {
      const denoDir = join(probeDir, "deno-cache");
      const env = { ...process.env, DENO_DIR: denoDir };
      const r1 = spawnSync("deno", ["check", "--quiet", "--config", resolve(root, "tsconfig.json"), srcPath], {
        encoding: "utf8",
        env,
      });
      if (r1.status !== 0) {
        throw new Error(`TypeScript check failed on web/src/index.ts:\n${r1.stdout}\n${r1.stderr}`);
      }
      const consumerConfig = join(probeDir, "deno-tsconfig.json");
      writeFileSync(
        consumerConfig,
        JSON.stringify({
          compilerOptions: {
            lib: ["esnext", "dom", "dom.iterable"],
            strict: true,
          },
        }),
        "utf8"
      );
      const r2 = spawnSync("deno", ["check", "--quiet", "--config", consumerConfig, consumerTs], {
        encoding: "utf8",
        env,
      });
      if (r2.status !== 0) {
        throw new Error(`TypeScript check failed on generated web/dist/index.d.ts:\n${r2.stdout}\n${r2.stderr}`);
      }
    }
  } finally {
    rmSync(probeDir, { recursive: true, force: true });
  }
}

mkdirSync(outDir, { recursive: true });
const tsSource = readFileSync(srcPath, "utf8");
const jsOutput = stripTypeScriptTypes(tsSource, { mode: "strip" });
writeFileSync(resolve(outDir, "index.js"), jsOutput, "utf8");

const dtsPath = resolve(outDir, "index.d.ts");
const dtsOutput = emitTypeDeclarations(tsSource);
writeFileSync(dtsPath, dtsOutput, "utf8");

// Bundle companion worklet, worker, and compiled WASM assets alongside index.js
// so web/dist (and static gallery deployments copying web/dist) resolve relative
// URLs under any deployment prefix (e.g. "/" or "/ntaudio/"):
copyFileSync(resolve(root, "src/ntaudio-worker.js"), resolve(outDir, "ntaudio-worker.js"));
copyFileSync(resolve(root, "src/ntaudio-worklet.js"), resolve(outDir, "ntaudio-worklet.js"));
const builtWasm = resolve(repoRoot, "dist/wasm/ntaudio.wasm");
const builtWasmExec = resolve(repoRoot, "dist/wasm/wasm_exec.js");
if (existsSync(builtWasm)) {
  copyFileSync(builtWasm, resolve(outDir, "ntaudio.wasm"));
}
if (existsSync(builtWasmExec)) {
  copyFileSync(builtWasmExec, resolve(outDir, "wasm_exec.js"));
}

// Stage root LICENSE and THIRD_PARTY_NOTICES.md into web/ (git-ignored) so
// `npm pack` includes them at the root of the published npm / GitHub Packages tarball:
for (const docName of ["LICENSE", "THIRD_PARTY_NOTICES.md"]) {
  const srcDoc = resolve(repoRoot, docName);
  if (existsSync(srcDoc)) {
    copyFileSync(srcDoc, resolve(root, docName));
  }
}

typeCheckGeneratedPackage(dtsPath);
