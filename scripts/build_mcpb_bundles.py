#!/usr/bin/env python3
"""Build MCPB (.mcpb) bundles wrapping GoReleaser binaries."""

from __future__ import annotations

import argparse
import hashlib
import io
import json
import os
import re
import stat
import tarfile
import urllib.request
import zipfile
from pathlib import Path

PACKAGE_NAME = "gographctx"
REPO = "roshankumar0036singh/gographctx"
AUTHOR_NAME = "Roshan Kumar Singh"
DESCRIPTION = (
    "Single-binary, zero-dependency code graph indexer & confidence-aware MCP "
    "server (Go, Python, TypeScript/TSX, JavaScript/JSX, Rust, Java)."
)
SERVER_DESCRIPTION = (
    "Code graph indexer & confidence-aware MCP server for Go, Python, TS/JS, Rust, and Java."
)

TARGETS = [
    ("linux", "amd64", "tar.gz", "gographctx"),
    ("linux", "arm64", "tar.gz", "gographctx"),
    ("darwin", "amd64", "tar.gz", "gographctx"),
    ("darwin", "arm64", "tar.gz", "gographctx"),
    ("windows", "amd64", "zip", "gographctx.exe"),
    ("windows", "arm64", "zip", "gographctx.exe"),
]

TOOL_PATTERN = re.compile(
    r'Name:\s+"([^"]+)",\s+(?:Title:\s+"[^"]+",\s+)?Description:\s+"((?:[^"\\]|\\.)+)"',
    re.DOTALL,
)


def extract_binary(archive_bytes: bytes, ext: str, binary_name: str) -> bytes:
    if ext == "tar.gz":
        with tarfile.open(fileobj=io.BytesIO(archive_bytes), mode="r:gz") as tf:
            for member in tf.getmembers():
                if member.isfile() and os.path.basename(member.name) == binary_name:
                    f = tf.extractfile(member)
                    if f is not None:
                        return f.read()
    elif ext == "zip":
        with zipfile.ZipFile(io.BytesIO(archive_bytes)) as zf:
            for name in zf.namelist():
                if os.path.basename(name) == binary_name:
                    return zf.read(name)
    raise FileNotFoundError(f"Binary {binary_name!r} not found in archive")


def load_tools_metadata(repo_root: Path) -> list[dict[str, str]]:
    tools_go = repo_root / "internal" / "mcp" / "tools.go"
    if not tools_go.is_file():
        return []
    src = tools_go.read_text(encoding="utf-8")
    tools: list[dict[str, str]] = []
    for name, raw_desc in TOOL_PATTERN.findall(src):
        desc = json.loads(f'"{raw_desc}"')
        tools.append({"name": name, "description": desc})
    if not tools:
        raise ValueError(f"Failed to parse MCP tool definitions from {tools_go}")
    return tools


def build_manifest(
    version: str,
    binary_name: str,
    tools: list[dict[str, str]],
) -> bytes:
    manifest: dict[str, object] = {
        "manifest_version": "0.3",
        "name": PACKAGE_NAME,
        "display_name": "GoGraphCtx",
        "version": version,
        "description": DESCRIPTION,
        "author": {"name": AUTHOR_NAME},
        "repository": {
            "type": "git",
            "url": f"https://github.com/{REPO}",
        },
        "server": {
            "type": "binary",
            "entry_point": binary_name,
            "mcp_config": {
                "command": f"${{__dirname}}/{binary_name}",
                "args": ["serve", "."],
            },
        },
    }
    if tools:
        manifest["tools"] = tools
    return (json.dumps(manifest, indent=2) + "\n").encode("utf-8")


def build_mcpb(
    version: str,
    goos: str,
    goarch: str,
    binary_name: str,
    binary_bytes: bytes,
    manifest_bytes: bytes,
    license_bytes: bytes,
    readme_bytes: bytes,
    out_dir: Path,
) -> tuple[Path, str]:
    filename = f"{PACKAGE_NAME}_{version}_{goos}_{goarch}.mcpb"
    bundle_path = out_dir / filename

    with zipfile.ZipFile(bundle_path, "w", compression=zipfile.ZIP_DEFLATED) as zf:
        zf.writestr("manifest.json", manifest_bytes)

        bin_info = zipfile.ZipInfo(binary_name)
        bin_info.create_system = 3
        bin_info.external_attr = (stat.S_IFREG | 0o755) << 16
        zf.writestr(bin_info, binary_bytes)

        zf.writestr("LICENSE", license_bytes)
        zf.writestr("README.md", readme_bytes)

    sha256 = hashlib.sha256(bundle_path.read_bytes()).hexdigest()
    return bundle_path, sha256


def parse_targets(raw: str) -> list[tuple[str, str, str, str]]:
    if raw.strip().lower() == "all":
        return TARGETS
    wanted = {part.strip().lower() for part in raw.split(",") if part.strip()}
    selected = [t for t in TARGETS if f"{t[0]}/{t[1]}" in wanted]
    if not selected:
        raise ValueError(f"No matching targets for --targets={raw!r}")
    return selected


def update_server_json(server_json_path: Path, version: str, filename: str, sha256: str) -> None:
    data = json.loads(server_json_path.read_text(encoding="utf-8"))
    data["version"] = version
    data["description"] = SERVER_DESCRIPTION
    packages = data.get("packages", [])
    updated = False
    for pkg in packages:
        if pkg.get("registryType") == "mcpb":
            pkg["identifier"] = f"https://github.com/{REPO}/releases/download/v{version}/{filename}"
            pkg["fileSha256"] = sha256
            updated = True
    if not updated:
        packages.append(
            {
                "registryType": "mcpb",
                "identifier": f"https://github.com/{REPO}/releases/download/v{version}/{filename}",
                "fileSha256": sha256,
                "transport": {"type": "stdio"},
            }
        )
        data["packages"] = packages
    server_json_path.write_text(json.dumps(data, indent=2) + "\n", encoding="utf-8")


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--version", required=True, help="Release version (e.g. 0.2.0 or v0.2.0)")
    parser.add_argument("--out-dir", default="dist/mcpb", help="Output directory for .mcpb bundles")
    parser.add_argument(
        "--archives-dir",
        default="",
        help="Local directory with GoReleaser archives (downloads from GitHub if omitted)",
    )
    parser.add_argument(
        "--targets",
        default="all",
        help="Comma-separated os/arch list (e.g. linux/amd64) or 'all'",
    )
    parser.add_argument(
        "--update-server-json",
        default="",
        help="Optional path to server.json to update version, identifier, and fileSha256",
    )
    args = parser.parse_args()

    version = args.version.lstrip("v")
    tag = f"v{version}"
    out_dir = Path(args.out_dir)
    out_dir.mkdir(parents=True, exist_ok=True)

    repo_root = Path(__file__).resolve().parent.parent
    license_bytes = (repo_root / "LICENSE").read_bytes()
    readme_bytes = (repo_root / "README.md").read_bytes()
    tools = load_tools_metadata(repo_root)
    print(f"Loaded {len(tools)} MCP tool definitions for manifest.json")

    selected_targets = parse_targets(args.targets)
    built: list[tuple[str, str, Path, str]] = []

    for goos, goarch, ext, binary_name in selected_targets:
        archive_name = f"{PACKAGE_NAME}_{version}_{goos}_{goarch}.{ext}"
        if args.archives_dir:
            archive_path = Path(args.archives_dir) / archive_name
            print(f"Reading {archive_path}...")
            archive_bytes = archive_path.read_bytes()
        else:
            url = f"https://github.com/{REPO}/releases/download/{tag}/{archive_name}"
            print(f"Downloading {url}...")
            with urllib.request.urlopen(url) as resp:
                archive_bytes = resp.read()

        binary_bytes = extract_binary(archive_bytes, ext, binary_name)
        manifest_bytes = build_manifest(version, binary_name, tools)
        bundle_path, sha256 = build_mcpb(
            version,
            goos,
            goarch,
            binary_name,
            binary_bytes,
            manifest_bytes,
            license_bytes,
            readme_bytes,
            out_dir,
        )
        built.append((goos, goarch, bundle_path, sha256))
        print(f"Built {bundle_path} (sha256={sha256})")

    if args.update_server_json:
        preferred = next((b for b in built if b[0] == "linux" and b[1] == "amd64"), built[0])
        update_server_json(Path(args.update_server_json), version, preferred[2].name, preferred[3])
        print(f"Updated {args.update_server_json} -> {preferred[2].name}")


if __name__ == "__main__":
    main()
