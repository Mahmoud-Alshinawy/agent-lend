#!/usr/bin/env node
"use strict";

const { spawn } = require("child_process");
const fs = require("fs");
const os = require("os");
const path = require("path");

const pkg = require("../package.json");

const SUPPORTED = {
  "linux:x64": { suffix: "linux-x64", bin: "agent-lend" },
  "linux:arm64": { suffix: "linux-arm64", bin: "agent-lend" },
  "darwin:x64": { suffix: "darwin-x64", bin: "agent-lend" },
  "darwin:arm64": { suffix: "darwin-arm64", bin: "agent-lend" },
  "win32:x64": { suffix: "win32-x64", bin: "agent-lend.exe" },
  "win32:arm64": { suffix: "win32-arm64", bin: "agent-lend.exe" },
};

const key = `${process.platform}:${process.arch}`;
const target = SUPPORTED[key];
if (!target) {
  console.error(
    `agent-lend does not publish a prebuilt npm binary for ${process.platform}/${process.arch}.\n` +
      `Download a release or build from source: https://github.com/Mahmoud-Alshinawy/agent-lend`
  );
  process.exit(1);
}

// Derive the platform package name from optionalDependencies so both unscoped
// (agent-lend-linux-x64) and scoped (@scope/agent-lend-linux-x64) builds work.
const optDeps = Object.keys(pkg.optionalDependencies || {});
const platformPkg =
  optDeps.find((name) => name.endsWith(`-${target.suffix}`)) ||
  `agent-lend-${target.suffix}`;

let binPath;
try {
  const pkgJsonPath = require.resolve(`${platformPkg}/package.json`);
  binPath = path.join(path.dirname(pkgJsonPath), "bin", target.bin);
} catch {
  console.error(
    `Could not locate platform package "${platformPkg}" for ${process.platform}/${process.arch}.\n` +
      `If you installed with --no-optional / --omit=optional, reinstall without that flag:\n` +
      `  npm install -g ${pkg.name}`
  );
  process.exit(1);
}

if (!fs.existsSync(binPath)) {
  console.error(
    `Expected binary not found at ${binPath}.\n` +
      `Try reinstalling: npm install -g ${pkg.name}`
  );
  process.exit(1);
}

const child = spawn(binPath, process.argv.slice(2), {
  stdio: "inherit",
});

// In a foreground terminal process group, SIGINT is delivered directly to the
// child by the OS. Ignore it in the Node wrapper so interactive TUIs exit cleanly.
process.on("SIGINT", () => {});

for (const sig of ["SIGTERM", "SIGHUP"]) {
  process.on(sig, () => {
    try {
      child.kill(sig);
    } catch {
      // Child already exited.
    }
  });
}

child.on("error", (err) => {
  console.error(`Failed to launch ${binPath}: ${err.message}`);
  process.exit(1);
});

child.on("exit", (code, signal) => {
  if (signal) {
    // Report it the way a shell does. Sending the signal to this process
    // instead would only reach the handlers above. Windows has no such status.
    const number = os.constants.signals[signal];
    process.exit(process.platform !== "win32" && number ? 128 + number : 1);
  }
  process.exit(code === null ? 1 : code);
});
