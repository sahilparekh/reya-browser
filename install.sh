#!/bin/sh
# Reya Browser installer for macOS and Linux.
#
#   curl -fsSL https://raw.githubusercontent.com/sahilparekh/reya-browser/main/install.sh | sh
#   curl -fsSL .../install.sh | sh -s -- --version v0.1.0 --dir ~/bin
#
# Downloads the release archive for this OS/arch from GitHub Releases, verifies its SHA-256
# against checksums.txt, and installs the binary. Nothing else on the system is changed.
set -eu

REPO="${REYA_BROWSER_REPO:-sahilparekh/reya-browser}"
VERSION="${REYA_BROWSER_VERSION:-latest}"
INSTALL_DIR="${REYA_BROWSER_INSTALL_DIR:-}"
BIN="reya-browser"

say() { printf '%s\n' "$*"; }
err() { printf 'install.sh: error: %s\n' "$*" >&2; exit 1; }

usage() {
	cat <<USAGE
Install Reya Browser.

Options:
  --version VERSION   release tag to install (default: latest), e.g. v0.1.0
  --dir DIR           install directory (default: ~/.local/bin, else /usr/local/bin)
  -h, --help          show this help

Environment: REYA_BROWSER_VERSION, REYA_BROWSER_INSTALL_DIR, REYA_BROWSER_REPO
USAGE
}

while [ $# -gt 0 ]; do
	case "$1" in
		--version) [ $# -ge 2 ] || err "--version needs a value"; VERSION="$2"; shift 2 ;;
		--dir) [ $# -ge 2 ] || err "--dir needs a value"; INSTALL_DIR="$2"; shift 2 ;;
		-h|--help) usage; exit 0 ;;
		*) err "unknown option: $1 (see --help)" ;;
	esac
done

need() { command -v "$1" >/dev/null 2>&1 || err "'$1' is required but not installed"; }
need curl
need tar
need uname

case "$(uname -s)" in
	Darwin) OS=darwin ;;
	Linux) OS=linux ;;
	*) err "unsupported OS $(uname -s): Reya Browser supports macOS and Linux" ;;
esac

case "$(uname -m)" in
	x86_64|amd64) ARCH=amd64 ;;
	arm64|aarch64) ARCH=arm64 ;;
	*) err "unsupported architecture $(uname -m)" ;;
esac

# On Apple Silicon a shell running under Rosetta reports x86_64; prefer the native build.
if [ "$OS" = darwin ] && [ "$ARCH" = amd64 ] && [ "$(sysctl -n sysctl.proc_translated 2>/dev/null || echo 0)" = 1 ]; then
	ARCH=arm64
fi

if command -v sha256sum >/dev/null 2>&1; then
	sha256() { sha256sum "$1" | awk '{print $1}'; }
elif command -v shasum >/dev/null 2>&1; then
	sha256() { shasum -a 256 "$1" | awk '{print $1}'; }
else
	err "need sha256sum or shasum to verify the download"
fi

if [ "$VERSION" = latest ]; then
	url=$(curl -fsSL -o /dev/null -w '%{url_effective}' "https://github.com/$REPO/releases/latest") \
		|| err "could not reach GitHub to find the latest release"
	VERSION="${url##*/}"
	case "$VERSION" in v*) ;; *) err "no published release found for $REPO" ;; esac
fi
case "$VERSION" in v*) ;; *) VERSION="v$VERSION" ;; esac
NUM="${VERSION#v}"

ARCHIVE="${BIN}_${NUM}_${OS}_${ARCH}.tar.gz"
BASE="https://github.com/$REPO/releases/download/$VERSION"

TMP=$(mktemp -d 2>/dev/null || mktemp -d -t reya-browser)
trap 'rm -rf "$TMP"' EXIT INT TERM

say "Downloading $BIN $VERSION for $OS/$ARCH..."
curl -fsSL -o "$TMP/$ARCHIVE" "$BASE/$ARCHIVE" || err "download failed: $BASE/$ARCHIVE"
curl -fsSL -o "$TMP/checksums.txt" "$BASE/checksums.txt" || err "download failed: $BASE/checksums.txt"

want=$(awk -v f="$ARCHIVE" '$2 == f || $2 == "*"f {print $1}' "$TMP/checksums.txt")
[ -n "$want" ] || err "$ARCHIVE is not listed in checksums.txt"
got=$(sha256 "$TMP/$ARCHIVE")
[ "$want" = "$got" ] || err "checksum mismatch for $ARCHIVE (expected $want, got $got)"

tar -xzf "$TMP/$ARCHIVE" -C "$TMP" "$BIN" || err "could not extract $BIN from $ARCHIVE"

if [ -z "$INSTALL_DIR" ]; then
	INSTALL_DIR="$HOME/.local/bin"
	if ! mkdir -p "$INSTALL_DIR" 2>/dev/null || [ ! -w "$INSTALL_DIR" ]; then
		INSTALL_DIR=/usr/local/bin
	fi
fi
mkdir -p "$INSTALL_DIR" 2>/dev/null || true

SUDO=""
if [ ! -w "$INSTALL_DIR" ]; then
	command -v sudo >/dev/null 2>&1 || err "$INSTALL_DIR is not writable; rerun with --dir DIR"
	say "Installing to $INSTALL_DIR requires sudo."
	SUDO=sudo
fi

$SUDO install -m 0755 "$TMP/$BIN" "$INSTALL_DIR/$BIN" 2>/dev/null \
	|| { $SUDO cp "$TMP/$BIN" "$INSTALL_DIR/$BIN" && $SUDO chmod 0755 "$INSTALL_DIR/$BIN"; } \
	|| err "could not write $INSTALL_DIR/$BIN"

say "Installed $("$INSTALL_DIR/$BIN" version 2>/dev/null || echo "$BIN $VERSION") to $INSTALL_DIR/$BIN"

case ":$PATH:" in
	*":$INSTALL_DIR:"*) ;;
	*) say ""; say "Add $INSTALL_DIR to your PATH, e.g.:"; say "  echo 'export PATH=\"$INSTALL_DIR:\$PATH\"' >> ~/.profile" ;;
esac

say ""
say "Next steps:"
say "  $BIN doctor"
say "  claude mcp add $BIN -- $BIN mcp"
say ""
say "To add it to every MCP client on this machine (Claude, Codex, Cursor, VS Code...), run:"
say "  $INSTALL_DIR/$BIN setup"
