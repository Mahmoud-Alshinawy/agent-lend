#!/usr/bin/env node
// Stage publishable npm packages (6 platform packages + main wrapper) from
// GoReleaser archives in --dist.
//
// Usage:
//   node npm/scripts/stage.mjs --version v0.2.0-beta.5 --dist dist --out dist/npm [--scope @myorg]

import { execFileSync } from "node:child_process";
import crypto from "node:crypto";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const templateDir = path.resolve(__dirname, "..", "agent-lend");

const TARGETS = [
  {
    suffix: "linux-x64",
    goos: "linux",
    goarch: "amd64",
    npmOs: "linux",
    npmCpu: "x64",
    archiveExt: "tar.gz",
    binaries: ["agent-lend"],
  },
  {
    suffix: "linux-arm64",
    goos: "linux",
    goarch: "arm64",
    npmOs: "linux",
    npmCpu: "arm64",
    archiveExt: "tar.gz",
    binaries: ["agent-lend"],
  },
  {
    suffix: "darwin-x64",
    goos: "darwin",
    goarch: "amd64",
    npmOs: "darwin",
    npmCpu: "x64",
    archiveExt: "tar.gz",
    binaries: ["agent-lend"],
  },
  {
    suffix: "darwin-arm64",
    goos: "darwin",
    goarch: "arm64",
    npmOs: "darwin",
    npmCpu: "arm64",
    archiveExt: "tar.gz",
    binaries: ["agent-lend"],
  },
  {
    suffix: "win32-x64",
    goos: "windows",
    goarch: "amd64",
    npmOs: "win32",
    npmCpu: "x64",
    archiveExt: "zip",
    binaries: ["agent-lend.exe", "agent-lendd.exe"],
  },
  {
    suffix: "win32-arm64",
    goos: "windows",
    goarch: "arm64",
    npmOs: "win32",
    npmCpu: "arm64",
    archiveExt: "zip",
    binaries: ["agent-lend.exe", "agent-lendd.exe"],
  },
];

function parseArgs(argv) {
  const opts = { version: "", dist: "dist", out: "dist/npm", scope: "", platformScope: "@mahmoud-alshinawy" };
  for (let i = 0; i < argv.length; i++) {
    const arg = argv[i];
    const next = () => {
      if (i + 1 >= argv.length) throw new Error(`missing value for ${arg}`);
      return argv[++i];
    };
    switch (arg) {
      case "--version":
        opts.version = next();
        break;
      case "--dist":
        opts.dist = next();
        break;
      case "--out":
        opts.out = next();
        break;
      case "--scope":
        opts.scope = next();
        break;
      case "--platform-scope":
        opts.platformScope = next();
        break;
      default:
        throw new Error(`unknown argument: ${arg}`);
    }
  }
  opts.version = opts.version.trim().replace(/^v/, "");
  if (!/^\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?$/.test(opts.version)) {
    throw new Error(`invalid semver --version: "${opts.version}"`);
  }
  const validateScope = (val, flag) => {
    const s = val.trim().replace(/\/$/, "");
    if (!s || s === "none") return "";
    if (!/^@[a-z0-9][a-z0-9._-]*$/.test(s)) {
      throw new Error(`invalid ${flag} "${val}" (expected e.g. @myorg or none)`);
    }
    return s;
  };
  opts.scope = validateScope(opts.scope, "--scope");
  opts.platformScope = opts.scope || validateScope(opts.platformScope, "--platform-scope");
  return opts;
}

function loadChecksums(distDir) {
  const p = path.join(distDir, "checksums.txt");
  if (!fs.existsSync(p)) return null;
  const map = new Map();
  for (const line of fs.readFileSync(p, "utf8").split(/\r?\n/)) {
    const trimmed = line.trim();
    if (!trimmed) continue;
    const match = trimmed.match(/^([0-9a-fA-F]{64})\s+(.+)$/);
    if (match) {
      map.set(match[2].trim(), match[1].toLowerCase());
    }
  }
  return map;
}

function verifyChecksum(filePath, expected) {
  const actual = crypto.createHash("sha256").update(fs.readFileSync(filePath)).digest("hex");
  if (actual !== expected) {
    throw new Error(`checksum mismatch for ${path.basename(filePath)}: got ${actual}, want ${expected}`);
  }
}

function extractArchive(archivePath, ext, destDir) {
  if (ext === "tar.gz") {
    execFileSync("tar", ["-xzf", archivePath, "-C", destDir], { stdio: "pipe" });
    return;
  }
  if (ext === "zip") {
    try {
      execFileSync("unzip", ["-qo", archivePath, "-d", destDir], { stdio: "pipe" });
    } catch (err) {
      if (err && err.code === "ENOENT") {
        execFileSync("python3", ["-m", "zipfile", "-e", archivePath, destDir], { stdio: "pipe" });
      } else {
        throw err;
      }
    }
    return;
  }
  throw new Error(`unsupported archive extension: ${ext}`);
}

function pkgName(scope, base) {
  return scope ? `${scope}/${base}` : base;
}

function main() {
  const opts = parseArgs(process.argv.slice(2));
  const distDir = path.resolve(opts.dist);
  const outDir = path.resolve(opts.out);
  const templatePkg = JSON.parse(fs.readFileSync(path.join(templateDir, "package.json"), "utf8"));
  const checksums = loadChecksums(distDir);

  fs.rmSync(outDir, { recursive: true, force: true });
  fs.mkdirSync(outDir, { recursive: true });

  const optionalDependencies = {};
  const manifest = { version: opts.version, scope: opts.scope, packages: [] };

  for (const t of TARGETS) {
    const archiveName = `agent-lend_${opts.version}_${t.goos}_${t.goarch}.${t.archiveExt}`;
    const archivePath = path.join(distDir, archiveName);
    if (!fs.existsSync(archivePath)) {
      throw new Error(`missing GoReleaser archive: ${archivePath}`);
    }
    if (checksums) {
      const expected = checksums.get(archiveName);
      if (!expected) {
        throw new Error(`checksums.txt missing entry for ${archiveName}`);
      }
      verifyChecksum(archivePath, expected);
    }

    const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "agent-lend-npm-"));
    try {
      extractArchive(archivePath, t.archiveExt, tmpDir);

      const dirName = `agent-lend-${t.suffix}`;
      const name = pkgName(opts.platformScope, dirName);
      const pkgDir = path.join(outDir, dirName);
      const binDir = path.join(pkgDir, "bin");
      fs.mkdirSync(binDir, { recursive: true });

      for (const binName of t.binaries) {
        const src = path.join(tmpDir, binName);
        if (!fs.existsSync(src)) {
          throw new Error(`expected binary "${binName}" missing inside ${archiveName}`);
        }
        const stat = fs.statSync(src);
        if (!stat.isFile() || stat.size === 0) {
          throw new Error(`invalid binary "${binName}" inside ${archiveName}`);
        }
        const dst = path.join(binDir, binName);
        fs.copyFileSync(src, dst);
        if (!binName.endsWith(".exe")) {
          fs.chmodSync(dst, 0o755);
        }
      }

      const platformPkgJson = {
        name,
        version: opts.version,
        description: `${templatePkg.description} (${t.npmOs}/${t.npmCpu} binary)`,
        repository: templatePkg.repository,
        homepage: templatePkg.homepage,
        bugs: templatePkg.bugs,
        os: [t.npmOs],
        cpu: [t.npmCpu],
        files: ["bin/"],
        preferUnplugged: true,
      };
      fs.writeFileSync(
        path.join(pkgDir, "package.json"),
        JSON.stringify(platformPkgJson, null, 2) + "\n"
      );

      optionalDependencies[name] = opts.version;
      manifest.packages.push({ name, dir: dirName, kind: "platform" });
    } finally {
      fs.rmSync(tmpDir, { recursive: true, force: true });
    }
  }

  // Stage the main wrapper package last (and record it last in manifest so it
  // publishes only after all platform packages are live on npm).
  const mainDirName = "agent-lend";
  const mainName = pkgName(opts.scope, "agent-lend");
  const mainDir = path.join(outDir, mainDirName);
  fs.mkdirSync(path.join(mainDir, "bin"), { recursive: true });

  const shimDst = path.join(mainDir, "bin", "agent-lend.js");
  fs.copyFileSync(path.join(templateDir, "bin", "agent-lend.js"), shimDst);
  fs.chmodSync(shimDst, 0o755);
  fs.copyFileSync(path.join(templateDir, "README.md"), path.join(mainDir, "README.md"));

  const mainPkgJson = {
    ...templatePkg,
    name: mainName,
    version: opts.version,
    optionalDependencies,
  };
  fs.writeFileSync(
    path.join(mainDir, "package.json"),
    JSON.stringify(mainPkgJson, null, 2) + "\n"
  );

  manifest.packages.push({ name: mainName, dir: mainDirName, kind: "main" });
  fs.writeFileSync(path.join(outDir, "manifest.json"), JSON.stringify(manifest, null, 2) + "\n");

  console.log(`Staged ${manifest.packages.length} npm packages for v${opts.version} in ${outDir}`);
}

main();
