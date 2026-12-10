#!/usr/bin/env sh
set -eu

REPO="roshankumar0036singh/gographctx"
BIN_NAME="gographctx"
INSTALL_DIR="${GGCTX_INSTALL_DIR:-$HOME/.local/bin}"
VERSION="${GGCTX_VERSION:-}"

usage() {
  cat <<EOF
Install gographctx static binary from GitHub Releases.

Usage:
  sh install.sh [--version v0.1.0] [--dir /path/to/bin]

Environment variables:
  GGCTX_VERSION      Release tag (defaults to latest release)
  GGCTX_INSTALL_DIR  Destination directory (defaults to ~/.local/bin)
EOF
}

while [ "$#" -gt 0 ]; do
  case "$1" in
    --version)
      VERSION="${2:?--version requires a tag}"
      shift 2
      ;;
    --dir)
      INSTALL_DIR="${2:?--dir requires a path}"
      shift 2
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "unknown argument: $1" >&2
      usage >&2
      exit 2
      ;;
  esac
done

detect_os() {
  case "$(uname -s)" in
    Linux*) echo "linux" ;;
    Darwin*) echo "darwin" ;;
    *)
      echo "unsupported OS: $(uname -s) (use install.ps1 on Windows)" >&2
      exit 1
      ;;
  esac
}

detect_arch() {
  case "$(uname -m)" in
    x86_64|amd64) echo "amd64" ;;
    arm64|aarch64) echo "arm64" ;;
    *)
      echo "unsupported CPU architecture: $(uname -m)" >&2
      exit 1
      ;;
  esac
}

sha256_verify() {
  file="$1"
  checksum_file="$2"
  expected="$(grep -E "[[:space:]]+$(basename "$file")\$" "$checksum_file" | awk '{print $1}' | head -n 1)"
  if [ -z "$expected" ]; then
    echo "missing checksum entry for $(basename "$file")" >&2
    exit 1
  fi
  if command -v sha256sum >/dev/null 2>&1; then
    actual="$(sha256sum "$file" | awk '{print $1}')"
  elif command -v shasum >/dev/null 2>&1; then
    actual="$(shasum -a 256 "$file" | awk '{print $1}')"
  else
    echo "sha256sum or shasum is required to verify release checksums" >&2
    exit 1
  fi
  if [ "$actual" != "$expected" ]; then
    echo "checksum mismatch for $(basename "$file"): expected $expected, got $actual" >&2
    exit 1
  fi
}

OS="$(detect_os)"
ARCH="$(detect_arch)"

if [ -z "$VERSION" ]; then
  API_URL="https://api.github.com/repos/${REPO}/releases/latest"
  VERSION="$(curl -fsSL "$API_URL" | sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n 1)"
  if [ -z "$VERSION" ]; then
    echo "could not resolve latest release tag for ${REPO}; install via 'go install github.com/${REPO}/cmd/gographctx@latest' or pass --version" >&2
    exit 1
  fi
fi

CLEAN_VER="${VERSION#v}"
ARCHIVE="${BIN_NAME}_${CLEAN_VER}_${OS}_${ARCH}.tar.gz"
BASE_URL="https://github.com/${REPO}/releases/download/${VERSION}"

TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT

echo "Downloading ${ARCHIVE} (${VERSION})..."
curl -fsSL "${BASE_URL}/${ARCHIVE}" -o "${TMP_DIR}/${ARCHIVE}"
curl -fsSL "${BASE_URL}/checksums.txt" -o "${TMP_DIR}/checksums.txt"

sha256_verify "${TMP_DIR}/${ARCHIVE}" "${TMP_DIR}/checksums.txt"
tar -xzf "${TMP_DIR}/${ARCHIVE}" -C "${TMP_DIR}"

mkdir -p "$INSTALL_DIR"
install -m 0755 "${TMP_DIR}/${BIN_NAME}" "${INSTALL_DIR}/${BIN_NAME}"

echo "Installed ${BIN_NAME} to ${INSTALL_DIR}/${BIN_NAME}"
case ":${PATH}:" in
  *":${INSTALL_DIR}:"*) ;;
  *)
    echo ""
    echo "Add ${INSTALL_DIR} to your PATH:"
    echo "  export PATH=\"${INSTALL_DIR}:\$PATH\""
    ;;
esac

"${INSTALL_DIR}/${BIN_NAME}" version || true
