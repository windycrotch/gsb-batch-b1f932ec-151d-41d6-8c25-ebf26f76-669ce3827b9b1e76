#!/usr/bin/env python3
"""Build PEP 427 platform-specific PyPI wheels wrapping GoReleaser binaries."""

from __future__ import annotations

import argparse
import base64
import hashlib
import io
import os
import stat
import tarfile
import urllib.request
import zipfile
from pathlib import Path

PACKAGE_NAME = "gographctx"
REPO = "roshankumar0036singh/gographctx"

TARGETS = [
    ("linux", "amd64", "tar.gz", "gographctx", "manylinux_2_17_x86_64.manylinux2014_x86_64"),
    ("linux", "arm64", "tar.gz", "gographctx", "manylinux_2_17_aarch64.manylinux2014_aarch64"),
    ("darwin", "amd64", "tar.gz", "gographctx", "macosx_10_9_x86_64"),
    ("darwin", "arm64", "tar.gz", "gographctx", "macosx_11_0_arm64"),
    ("windows", "amd64", "zip", "gographctx.exe", "win_amd64"),
    ("windows", "arm64", "zip", "gographctx.exe", "win_arm64"),
]


def record_entry(path: str, data: bytes) -> str:
    digest = hashlib.sha256(data).digest()
    b64 = base64.urlsafe_b64encode(digest).rstrip(b"=").decode("ascii")
    return f"{path},sha256={b64},{len(data)}"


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


def build_wheel(
    version: str,
    plat_tag: str,
    binary_name: str,
    binary_bytes: bytes,
    readme_text: str,
    out_dir: Path,
) -> Path:
    wheel_filename = f"{PACKAGE_NAME}-{version}-py3-none-{plat_tag}.whl"
    wheel_path = out_dir / wheel_filename
    dist_info = f"{PACKAGE_NAME}-{version}.dist-info"
    script_path = f"{PACKAGE_NAME}-{version}.data/scripts/{binary_name}"

    metadata_text = (
        f"Metadata-Version: 2.1\n"
        f"Name: {PACKAGE_NAME}\n"
        f"Version: {version}\n"
        f"Summary: AST call graph & blast radius intelligence MCP server for Python, TypeScript, and Go.\n"
        f"Home-page: https://github.com/{REPO}\n"
        f"Project-URL: Repository, https://github.com/{REPO}\n"
        f"Project-URL: Issues, https://github.com/{REPO}/issues\n"
        f"License: MIT\n"
        f"Requires-Python: >=3.8\n"
        f"Description-Content-Type: text/markdown\n"
        f"\n"
        f"{readme_text}\n"
    )
    metadata_bytes = metadata_text.encode("utf-8")

    tag_lines = "".join(f"Tag: py3-none-{t}\n" for t in plat_tag.split("."))
    wheel_text = (
        f"Wheel-Version: 1.0\n"
        f"Generator: gographctx-build-pypi-wheels\n"
        f"Root-Is-Purelib: false\n"
        f"{tag_lines}"
    )
    wheel_bytes = wheel_text.encode("utf-8")

    records = [
        record_entry(script_path, binary_bytes),
        record_entry(f"{dist_info}/METADATA", metadata_bytes),
        record_entry(f"{dist_info}/WHEEL", wheel_bytes),
        f"{dist_info}/RECORD,,",
    ]
    record_bytes = ("\n".join(records) + "\n").encode("utf-8")

    with zipfile.ZipFile(wheel_path, "w", compression=zipfile.ZIP_DEFLATED) as zf:
        zi = zipfile.ZipInfo(script_path)
        zi.create_system = 3  # Unix permissions
        zi.external_attr = (stat.S_IFREG | 0o755) << 16
        zf.writestr(zi, binary_bytes)
        zf.writestr(f"{dist_info}/METADATA", metadata_bytes)
        zf.writestr(f"{dist_info}/WHEEL", wheel_bytes)
        zf.writestr(f"{dist_info}/RECORD", record_bytes)

    return wheel_path


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--version", required=True, help="Package version (e.g. 0.1.0 or v0.1.0)")
    parser.add_argument("--out-dir", default="dist/pypi", help="Output directory for .whl files")
    parser.add_argument("--archives-dir", default="", help="Local directory with GoReleaser archives (downloads from GitHub if omitted)")
    args = parser.parse_args()

    version = args.version.lstrip("v")
    tag = f"v{version}"
    out_dir = Path(args.out_dir)
    out_dir.mkdir(parents=True, exist_ok=True)

    readme_path = Path(__file__).resolve().parent.parent / "README.md"
    readme_text = readme_path.read_text(encoding="utf-8")

    for goos, goarch, ext, binary_name, plat_tag in TARGETS:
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
        wheel_path = build_wheel(version, plat_tag, binary_name, binary_bytes, readme_text, out_dir)
        print(f"Built {wheel_path}")


if __name__ == "__main__":
    main()
