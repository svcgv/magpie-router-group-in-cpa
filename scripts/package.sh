#!/usr/bin/env bash
# Package the magpie-router-group CPA plugin for a target platform.
# Default target: linux amd64. Output goes to dist/ and is not committed.
#
# Usage: scripts/package.sh [goos] [goarch]
#   ZIG=/path/to/zig scripts/package.sh linux amd64
set -euo pipefail

REPO_ROOT="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$REPO_ROOT"

PLUGIN_ID="magpie-router-group"
GOOS_TARGET="${1:-${PKG_GOOS:-linux}}"
GOARCH_TARGET="${2:-${PKG_GOARCH:-amd64}}"

VERSION="$(sed -nE 's/.*Version: "([^"]+)".*/\1/p' cmd/plugin/main.go | head -n 1)"
[[ -n "$VERSION" ]] || { echo "error: could not read Version from cmd/plugin/main.go" >&2; exit 1; }

case "$GOOS_TARGET" in
  linux|freebsd) EXT="so" ;;
  darwin)        EXT="dylib" ;;
  windows)       EXT="dll" ;;
  *) echo "error: unsupported target os: $GOOS_TARGET" >&2; exit 1 ;;
esac

ZIG_TARGET=""
case "$GOOS_TARGET/$GOARCH_TARGET" in
  linux/amd64)   ZIG_TARGET="x86_64-linux-gnu" ;;
  linux/arm64)   ZIG_TARGET="aarch64-linux-gnu" ;;
  darwin/amd64)  ZIG_TARGET="x86_64-macos" ;;
  darwin/arm64)  ZIG_TARGET="aarch64-macos" ;;
  windows/amd64) ZIG_TARGET="x86_64-windows-gnu" ;;
  windows/arm64) ZIG_TARGET="aarch64-windows-gnu" ;;
  *) echo "error: unsupported cross target: $GOOS_TARGET/$GOARCH_TARGET" >&2; exit 1 ;;
esac

TMP="$(mktemp -d "${TMPDIR:-/tmp}/magpie-package.XXXXXX")"
trap 'rm -rf "$TMP"' EXIT

HOST_OS="$(go env GOOS)"
HOST_ARCH="$(go env GOARCH)"
CC_BIN="${CC:-}"
CXX_BIN="${CXX:-}"

if [[ "$GOOS_TARGET" != "$HOST_OS" || "$GOARCH_TARGET" != "$HOST_ARCH" ]]; then
  ZIG_BIN="${ZIG:-}"
  if [[ -z "$ZIG_BIN" ]]; then
    if command -v zig >/dev/null 2>&1; then
      ZIG_BIN="$(command -v zig)"
    else
      for candidate in "$REPO_ROOT/../cpa-plugin/tools/zig/zig" "$HOME/code/cpa-plugin/tools/zig/zig" "$REPO_ROOT/tools/zig/zig"; do
        if [[ -x "$candidate" ]]; then ZIG_BIN="$candidate"; break; fi
      done
    fi
  fi
  [[ -n "$ZIG_BIN" && -x "$ZIG_BIN" ]] || {
    echo "error: cross-compiling $GOOS_TARGET/$GOARCH_TARGET needs zig (set ZIG=/path/to/zig)" >&2
    exit 1
  }
  CC_BIN="$TMP/zigcc"
  CXX_BIN="$TMP/zigcxx"
  printf '#!/usr/bin/env bash\nexec %q cc -target %q "$@"\n' "$ZIG_BIN" "$ZIG_TARGET" > "$CC_BIN"
  printf '#!/usr/bin/env bash\nexec %q c++ -target %q "$@"\n' "$ZIG_BIN" "$ZIG_TARGET" > "$CXX_BIN"
  chmod +x "$CC_BIN" "$CXX_BIN"
  echo "==> cross-compiling with zig ($ZIG_TARGET): $ZIG_BIN"
fi

mkdir -p "$TMP/out" dist
LIB="$TMP/out/${PLUGIN_ID}.${EXT}"

BUILD_ENV=(CGO_ENABLED=1 GOOS="$GOOS_TARGET" GOARCH="$GOARCH_TARGET")
[[ -n "$CC_BIN" ]] && BUILD_ENV+=(CC="$CC_BIN")
[[ -n "$CXX_BIN" ]] && BUILD_ENV+=(CXX="$CXX_BIN")

echo "==> building ${PLUGIN_ID} ${VERSION} for ${GOOS_TARGET}/${GOARCH_TARGET}"
env "${BUILD_ENV[@]}" go build -trimpath -buildmode=c-shared -ldflags "-s -w" -o "$LIB" ./cmd/plugin

if command -v file >/dev/null 2>&1; then
  LIB_TYPE="$(file -b "$LIB")"
  echo "==> $LIB_TYPE"
  if [[ "$GOOS_TARGET/$GOARCH_TARGET" == "linux/amd64" ]]; then
    [[ "$LIB_TYPE" == *"ELF 64-bit LSB shared object, x86-64"* ]] || {
      echo "error: built library is not an ELF x86-64 shared object" >&2
      exit 1
    }
  fi
fi

cp "$LIB" "dist/${PLUGIN_ID}.${EXT}"
ARCHIVE_NAME="${PLUGIN_ID}_${VERSION}_${GOOS_TARGET}_${GOARCH_TARGET}.zip"
ARCHIVE="dist/${ARCHIVE_NAME}"

python3 - "$LIB" "$ARCHIVE" "${PLUGIN_ID}.${EXT}" <<'PY'
import os, sys, zipfile
lib, archive, entry_name = sys.argv[1:4]
with open(lib, "rb") as f:
    data = f.read()
with zipfile.ZipFile(archive, "w", zipfile.ZIP_DEFLATED) as z:
    info = zipfile.ZipInfo(entry_name, date_time=(2020, 1, 1, 0, 0, 0))
    info.compress_type = zipfile.ZIP_DEFLATED
    info.external_attr = 0o100755 << 16
    z.writestr(info, data)
with zipfile.ZipFile(archive) as z:
    names = z.namelist()
    if names != [entry_name]:
        sys.exit("zip root must contain only %s, got %r" % (entry_name, names))
PY

DIGEST="$(shasum -a 256 "$ARCHIVE" | awk '{print $1}')"
printf '%s  %s\n' "$DIGEST" "$ARCHIVE_NAME" > "dist/${ARCHIVE_NAME}.sha256"

echo "==> package:  $ARCHIVE"
echo "==> checksum: dist/${ARCHIVE_NAME}.sha256"
echo "==> sha256:   $DIGEST"
echo "==> entries:  ${PLUGIN_ID}.${EXT}"
