#!/usr/bin/env python3
"""Build a single consolidated npm package for gographctx."""

from __future__ import annotations

import argparse
import json
import os
import stat
from pathlib import Path

PACKAGE_NAME = "gographctx"
REPO = "roshankumar0036singh/gographctx"
MCP_NAME = "io.github.roshankumar0036singh/gographctx"

INSTALLER_JS = r'''"use strict";

const fs = require("node:fs");
const https = require("node:https");
const os = require("node:os");
const path = require("node:path");
const { execFileSync } = require("node:child_process");

const pkg = require("../package.json");
const VERSION = pkg.version;
const REPO = "roshankumar0036singh/gographctx";

const TARGETS = {
  "linux-x64": { os: "linux", arch: "amd64", ext: "tar.gz", bin: "gographctx" },
  "linux-arm64": { os: "linux", arch: "arm64", ext: "tar.gz", bin: "gographctx" },
  "darwin-x64": { os: "darwin", arch: "amd64", ext: "tar.gz", bin: "gographctx" },
  "darwin-arm64": { os: "darwin", arch: "arm64", ext: "tar.gz", bin: "gographctx" },
  "win32-x64": { os: "windows", arch: "amd64", ext: "zip", bin: "gographctx.exe" },
  "win32-arm64": { os: "windows", arch: "arm64", ext: "zip", bin: "gographctx.exe" },
};

function getCacheDir() {
  const base =
    process.platform === "win32"
      ? process.env.LOCALAPPDATA || path.join(os.homedir(), "AppData", "Local")
      : process.env.XDG_CACHE_HOME || path.join(os.homedir(), ".cache");
  return path.join(base, "gographctx", `v${VERSION}`);
}

function getBinaryPath() {
  const key = `${process.platform}-${process.arch}`;
  const target = TARGETS[key];
  if (!target) {
    throw new Error(`Unsupported platform for gographctx: ${key}`);
  }
  return { target, binPath: path.join(getCacheDir(), target.bin) };
}

function downloadFile(url, dest, redirects = 5) {
  return new Promise((resolve, reject) => {
    if (redirects <= 0) {
      reject(new Error("Too many redirects"));
      return;
    }
    https
      .get(url, { headers: { "User-Agent": "gographctx-npm" } }, (res) => {
        if (res.statusCode >= 300 && res.statusCode < 400 && res.headers.location) {
          res.resume();
          downloadFile(res.headers.location, dest, redirects - 1).then(resolve, reject);
          return;
        }
        if (res.statusCode !== 200) {
          res.resume();
          reject(new Error(`HTTP ${res.statusCode} downloading ${url}`));
          return;
        }
        const file = fs.createWriteStream(dest);
        res.pipe(file);
        file.on("finish", () => file.close(resolve));
        file.on("error", reject);
      })
      .on("error", reject);
  });
}

async function ensureBinary() {
  const { target, binPath } = getBinaryPath();
  if (fs.existsSync(binPath)) {
    return binPath;
  }

  const cacheDir = path.dirname(binPath);
  fs.mkdirSync(cacheDir, { recursive: true });

  const archiveName = `gographctx_${VERSION}_${target.os}_${target.arch}.${target.ext}`;
  const url = `https://github.com/${REPO}/releases/download/v${VERSION}/${archiveName}`;
  const archivePath = path.join(cacheDir, archiveName);

  await downloadFile(url, archivePath);

  try {
    if (target.ext === "tar.gz") {
      execFileSync("tar", ["-xzf", archivePath, "-C", cacheDir, target.bin], { stdio: "ignore" });
      fs.chmodSync(binPath, 0o755);
    } else {
      execFileSync(
        "powershell",
        [
          "-NoProfile",
          "-Command",
          `Expand-Archive -Path '${archivePath}' -DestinationPath '${cacheDir}' -Force`,
        ],
        { stdio: "ignore" }
      );
    }
  } finally {
    fs.rmSync(archivePath, { force: true });
  }

  if (!fs.existsSync(binPath)) {
    throw new Error(`Failed to extract ${target.bin} from ${archiveName}`);
  }
  return binPath;
}

if (require.main === module) {
  ensureBinary().catch((err) => {
    console.warn(`gographctx postinstall warning: ${err.message}`);
  });
}

module.exports = { ensureBinary };
'''

LAUNCHER_JS = r'''#!/usr/bin/env node
"use strict";

const { spawnSync } = require("node:child_process");
const { ensureBinary } = require("../scripts/install");

ensureBinary()
  .then((binPath) => {
    const res = spawnSync(binPath, process.argv.slice(2), { stdio: "inherit" });
    if (res.error) {
      console.error(res.error.message);
      process.exit(1);
    }
    process.exit(res.status === null ? 1 : res.status);
  })
  .catch((err) => {
    console.error(`Failed to start gographctx: ${err.message}`);
    process.exit(1);
  });
'''


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--version", required=True, help="Package version (e.g. 0.1.0 or v0.1.0)")
    parser.add_argument("--out-dir", default="dist/npm", help="Output directory for the npm package")
    parser.add_argument("--scope", default="", help="Optional npm scope (e.g. @roshankumar0036singh)")
    parser.add_argument("--registry", default="", help="Optional publishConfig.registry URL")
    args = parser.parse_args()

    version = args.version.lstrip("v")
    scope = args.scope.strip().rstrip("/")
    if scope and not scope.startswith("@"):
        scope = f"@{scope}"
    pkg_name = f"{scope}/{PACKAGE_NAME}" if scope else PACKAGE_NAME

    out_dir = Path(args.out_dir)
    bin_dir = out_dir / "bin"
    scripts_dir = out_dir / "scripts"
    bin_dir.mkdir(parents=True, exist_ok=True)
    scripts_dir.mkdir(parents=True, exist_ok=True)

    repo_root = Path(__file__).resolve().parent.parent
    (out_dir / "README.md").write_text((repo_root / "README.md").read_text(encoding="utf-8"), encoding="utf-8")
    (out_dir / "LICENSE").write_text((repo_root / "LICENSE").read_text(encoding="utf-8"), encoding="utf-8")

    (scripts_dir / "install.js").write_text(INSTALLER_JS, encoding="utf-8")
    launcher_path = bin_dir / "gographctx.js"
    launcher_path.write_text(LAUNCHER_JS, encoding="utf-8")
    os.chmod(launcher_path, stat.S_IRWXU | stat.S_IRGRP | stat.S_IXGRP | stat.S_IROTH | stat.S_IXOTH)

    pkg_json: dict = {
        "name": pkg_name,
        "version": version,
        "description": "AST call graph & blast radius intelligence MCP server for Python, TypeScript, and Go.",
        "mcpName": MCP_NAME,
        "license": "MIT",
        "repository": {
            "type": "git",
            "url": f"git+https://github.com/{REPO}.git",
        },
        "homepage": f"https://github.com/{REPO}",
        "bugs": {
            "url": f"https://github.com/{REPO}/issues",
        },
        "keywords": [
            "mcp",
            "model-context-protocol",
            "ast",
            "call-graph",
            "code-graph",
            "blast-radius",
            "gographctx",
        ],
        "bin": {
            "gographctx": "bin/gographctx.js",
        },
        "scripts": {
            "postinstall": "node scripts/install.js",
        },
        "engines": {
            "node": ">=18",
        },
    }
    if args.registry:
        pkg_json["publishConfig"] = {"registry": args.registry}

    (out_dir / "package.json").write_text(json.dumps(pkg_json, indent=2) + "\n", encoding="utf-8")
    print(f"Prepared single package {pkg_name}@{version} in {out_dir}")


if __name__ == "__main__":
    main()
