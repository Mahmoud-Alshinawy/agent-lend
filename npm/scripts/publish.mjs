#!/usr/bin/env node
// Publish staged npm packages in dependency order (platform packages first,
// then main wrapper). Idempotent on retries: already-published versions are skipped.
//
// Usage:
//   node npm/scripts/publish.mjs --dir dist/npm [--tag auto|latest|beta|next] [--dry-run]

import { execFileSync } from "node:child_process";
import fs from "node:fs";
import path from "node:path";

function parseArgs(argv) {
  const opts = { dir: "dist/npm", tag: "auto", dryRun: false };
  for (let i = 0; i < argv.length; i++) {
    const arg = argv[i];
    switch (arg) {
      case "--dir":
        if (i + 1 >= argv.length) throw new Error("missing value for --dir");
        opts.dir = argv[++i];
        break;
      case "--tag":
        if (i + 1 >= argv.length) throw new Error("missing value for --tag");
        opts.tag = argv[++i];
        break;
      case "--dry-run":
        opts.dryRun = true;
        break;
      default:
        throw new Error(`unknown argument: ${arg}`);
    }
  }
  return opts;
}

function resolveDistTag(version, requested) {
  if (requested && requested !== "auto") return requested;
  const preMatch = version.match(/-([0-9A-Za-z]+)/);
  if (!preMatch) return "latest";
  const id = preMatch[1].toLowerCase();
  if (id === "beta" || id === "alpha" || id === "rc") return id;
  return "next";
}

function alreadyPublished(pkgName, version) {
  try {
    const out = execFileSync("npm", ["view", `${pkgName}@${version}`, "version"], {
      stdio: ["ignore", "pipe", "pipe"],
      encoding: "utf8",
    }).trim();
    return out === version;
  } catch {
    return false;
  }
}

function main() {
  const opts = parseArgs(process.argv.slice(2));
  const stageDir = path.resolve(opts.dir);
  const manifestPath = path.join(stageDir, "manifest.json");
  if (!fs.existsSync(manifestPath)) {
    throw new Error(`missing manifest.json in ${stageDir}; run stage.mjs first`);
  }

  const manifest = JSON.parse(fs.readFileSync(manifestPath, "utf8"));
  const distTag = resolveDistTag(manifest.version, opts.tag);
  const useProvenance = Boolean(process.env.ACTIONS_ID_TOKEN_REQUEST_URL) && !opts.dryRun;

  console.log(
    `Publishing ${manifest.packages.length} packages for ${manifest.version} (tag: ${distTag}, dryRun: ${opts.dryRun}, provenance: ${useProvenance})`
  );

  for (const entry of manifest.packages) {
    const pkgDir = path.join(stageDir, entry.dir);
    if (!opts.dryRun && alreadyPublished(entry.name, manifest.version)) {
      console.log(`Skipping ${entry.name}@${manifest.version} (already published)`);
      continue;
    }

    const args = ["publish", "--access", "public", "--tag", distTag];
    if (useProvenance) {
      args.push("--provenance");
    }
    if (opts.dryRun) {
      args.push("--dry-run");
    }

    console.log(`> (${entry.dir}) npm ${args.join(" ")}`);
    execFileSync("npm", args, { cwd: pkgDir, stdio: "inherit" });
    if (!opts.dryRun && entry.kind === "platform") {
      // Brief pause between new-package publishes to avoid registry burst limits.
      Atomics.wait(new Int32Array(new SharedArrayBuffer(4)), 0, 0, 2000);
    }
  }
}

main();
