#!/usr/bin/env sh
set -eu

REPO="${AGENT_LEND_REPO:-Mahmoud-Alshinawy/agent-lend}"
INSTALL_DIR="${AGENT_LEND_INSTALL_DIR:-$HOME/.local/bin}"
VERSION="${AGENT_LEND_VERSION:-}"

need() {
  if ! command -v "$1" >/dev/null 2>&1; then
    echo "error: required command '$1' not found" >&2
    exit 1
  fi
}

need curl
need tar

OS="$(uname -s | tr '[:upper:]' '[:lower:]')"
case "$OS" in
  linux|darwin) ;;
  *)
    echo "error: unsupported OS '$OS' (use install.ps1 on Windows)" >&2
    exit 1
    ;;
esac

ARCH="$(uname -m)"
case "$ARCH" in
  x86_64|amd64) ARCH="amd64" ;;
  arm64|aarch64) ARCH="arm64" ;;
  *)
    echo "error: unsupported architecture '$ARCH'" >&2
    exit 1
    ;;
esac

if [ -z "$VERSION" ]; then
  VERSION="$(curl -fsSL "https://api.github.com/repos/${REPO}/releases/latest" \
    | sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' \
    | head -n 1)"
  if [ -z "$VERSION" ]; then
    echo "error: could not determine latest release for ${REPO}" >&2
    exit 1
  fi
fi

# GoReleaser strips the leading 'v' in archive filenames.
VER_NO_V="${VERSION#v}"
ARCHIVE="agent-lend_${VER_NO_V}_${OS}_${ARCH}.tar.gz"
BASE_URL="https://github.com/${REPO}/releases/download/${VERSION}"

TMPDIR="$(mktemp -d)"
trap 'rm -rf "$TMPDIR"' EXIT

echo "Downloading agent-lend ${VERSION} (${OS}/${ARCH})..."
curl -fsSL "${BASE_URL}/${ARCHIVE}" -o "${TMPDIR}/${ARCHIVE}"
curl -fsSL "${BASE_URL}/checksums.txt" -o "${TMPDIR}/checksums.txt"

EXPECTED="$(awk -v f="$ARCHIVE" '$2 == f { print $1; exit }' "${TMPDIR}/checksums.txt")"
if [ -z "$EXPECTED" ]; then
  echo "error: checksum entry for ${ARCHIVE} not found" >&2
  exit 1
fi

if command -v sha256sum >/dev/null 2>&1; then
  ACTUAL="$(sha256sum "${TMPDIR}/${ARCHIVE}" | awk '{print $1}')"
elif command -v shasum >/dev/null 2>&1; then
  ACTUAL="$(shasum -a 256 "${TMPDIR}/${ARCHIVE}" | awk '{print $1}')"
else
  echo "error: neither sha256sum nor shasum found to verify download" >&2
  exit 1
fi

if [ "$ACTUAL" != "$EXPECTED" ]; then
  echo "error: checksum mismatch for ${ARCHIVE}" >&2
  echo "  expected: ${EXPECTED}" >&2
  echo "  actual:   ${ACTUAL}" >&2
  exit 1
fi

tar -xzf "${TMPDIR}/${ARCHIVE}" -C "${TMPDIR}"
mkdir -p "${INSTALL_DIR}"
# Copy into the destination directory first and rename atomically so upgrading
# while the lender daemon is running does not fail with ETXTBSY ("Text file busy").
STAGE="${INSTALL_DIR}/.agent-lend.tmp.$$"
cp "${TMPDIR}/agent-lend" "$STAGE"
chmod 0755 "$STAGE"
mv -f "$STAGE" "${INSTALL_DIR}/agent-lend"

PATH_UPDATED=0
case ":${PATH}:" in
  *":${INSTALL_DIR}:"*) ;;
  *)
    ESCAPED_DIR="$(printf '%s' "${INSTALL_DIR}" | sed "s/'/'\\\\''/g")"
    LINE="export PATH='${ESCAPED_DIR}':\"\$PATH\""
    SHELL_NAME="$(basename "${SHELL:-sh}")"
    case "$SHELL_NAME" in
      zsh)  RC_FILE="$HOME/.zshrc" ;;
      bash) RC_FILE="$HOME/.bashrc" ;;
      *)    RC_FILE="$HOME/.profile" ;;
    esac
    if [ ! -f "$RC_FILE" ] || ! grep -Fq -- "${INSTALL_DIR}" "$RC_FILE"; then
      printf '\n# Added by agent-lend installer\n%s\n' "$LINE" >> "$RC_FILE"
      PATH_UPDATED=1
    fi
    ;;
esac

echo ""
echo "Installed agent-lend ${VERSION} to ${INSTALL_DIR}/agent-lend"
if [ "$PATH_UPDATED" -eq 1 ]; then
  echo "Added ${INSTALL_DIR} to PATH in ${RC_FILE}."
  echo "Run: export PATH=\"${INSTALL_DIR}:\$PATH\" (or open a new terminal)"
fi
echo ""
echo "Get started:"
echo "  Borrower: agent-lend join   (then: agent-lend use)"
echo "  Lender:   agent-lend init   (then: agent-lend invite)"
