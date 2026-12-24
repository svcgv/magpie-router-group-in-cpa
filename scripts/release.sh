#!/usr/bin/env bash
# Bump the plugin version, verify the repository, package the default target,
# and validate the generated archive and checksum.
#
# Usage: scripts/release.sh [version]
#   version: X.Y.Z (default: bump the patch component of the current version)
#   Target overrides: PKG_GOOS=linux PKG_GOARCH=amd64 scripts/release.sh 0.1.1
set -euo pipefail

REPO_ROOT="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$REPO_ROOT"

if [[ $# -gt 1 ]]; then
  echo "usage: scripts/release.sh [version]" >&2
  exit 2
fi

PLUGIN_ID="magpie-router-group"
MAIN_GO="cmd/plugin/main.go"
GOOS_TARGET="${PKG_GOOS:-linux}"
GOARCH_TARGET="${PKG_GOARCH:-amd64}"

CURRENT_VERSION="$(sed -nE 's/.*Version: "([^"]+)".*/\1/p' "$MAIN_GO" | head -n 1)"
[[ -n "$CURRENT_VERSION" ]] || { echo "error: could not read Version from $MAIN_GO" >&2; exit 1; }

if [[ $# -eq 1 ]]; then
  VERSION="$1"
else
  VERSION="$(python3 - "$CURRENT_VERSION" <<'PY'
import re, sys
m = re.fullmatch(r"(\d+)\.(\d+)\.(\d+)", sys.argv[1])
if not m:
    sys.exit("current version is not X.Y.Z: " + sys.argv[1])
print(f"{m.group(1)}.{m.group(2)}.{int(m.group(3)) + 1}")
PY
)"
fi

python3 - "$CURRENT_VERSION" "$VERSION" <<'PY'
import re, sys
old, new = sys.argv[1:3]
pattern = re.compile(r"^\d+\.\d+\.\d+$")
if not pattern.fullmatch(new):
    sys.exit("version must be X.Y.Z, got: " + new)
if tuple(map(int, new.split("."))) <= tuple(map(int, old.split("."))):
    sys.exit(f"new version {new} must be greater than current version {old}")
PY

TMP="$(mktemp -d "${TMPDIR:-/tmp}/magpie-release.XXXXXX")"
cp "$MAIN_GO" "$TMP/main.go"
cleanup() {
  status=$?
  if [[ $status -ne 0 ]]; then
    cp "$TMP/main.go" "$MAIN_GO"
    echo "error: release failed; restored $MAIN_GO to $CURRENT_VERSION" >&2
  fi
  rm -rf "$TMP"
  exit "$status"
}
trap cleanup EXIT

python3 - "$MAIN_GO" "$CURRENT_VERSION" "$VERSION" <<'PY'
import pathlib, re, sys
path = pathlib.Path(sys.argv[1])
old, new = sys.argv[2:4]
text = path.read_text()
pattern = re.compile(r'(Version:\s*")' + re.escape(old) + r'(")')
updated, count = pattern.subn(r'\g<1>' + new + r'\g<2>', text)
if count != 1:
    sys.exit(f"expected exactly one Version: {old!r} in {path}, found {count}")
path.write_text(updated)
PY

echo "==> version: $CURRENT_VERSION -> $VERSION"
echo "==> running tests, vet and build"
make test
go vet ./...
make build

echo "==> packaging $GOOS_TARGET/$GOARCH_TARGET"
make package

EXT="so"
case "$GOOS_TARGET" in
  linux|freebsd) EXT="so" ;;
  darwin)        EXT="dylib" ;;
  windows)       EXT="dll" ;;
esac
ARCHIVE="dist/${PLUGIN_ID}_${VERSION}_${GOOS_TARGET}_${GOARCH_TARGET}.zip"
CHECKSUM="${ARCHIVE}.sha256"

python3 - "$ARCHIVE" "$CHECKSUM" "$PLUGIN_ID.$EXT" "$GOOS_TARGET" "$GOARCH_TARGET" <<'PY'
import hashlib, pathlib, struct, sys, zipfile

archive = pathlib.Path(sys.argv[1])
checksum = pathlib.Path(sys.argv[2])
entry_name = sys.argv[3]
goos, goarch = sys.argv[4:6]
if not archive.is_file():
    sys.exit(f"missing release archive: {archive}")
if not checksum.is_file():
    sys.exit(f"missing checksum file: {checksum}")

with zipfile.ZipFile(archive) as z:
    names = z.namelist()
    if names != [entry_name]:
        sys.exit(f"zip root must contain only {entry_name}, got {names!r}")
    payload = z.read(entry_name)

if goos == "linux":
    if len(payload) < 64 or payload[:4] != b"\x7fELF":
        sys.exit("packaged library is not an ELF file")
    ei_class, ei_data = payload[4], payload[5]
    if ei_class != 2 or ei_data != 1:
        sys.exit("packaged library is not a 64-bit little-endian ELF")
    machine = struct.unpack_from("<H", payload, 18)[0]
    want = {"amd64": 0x3E, "arm64": 0xB7}.get(goarch)
    if want is None or machine != want:
        sys.exit(f"unexpected ELF machine 0x{machine:x} for {goos}/{goarch}")

digest = hashlib.sha256(archive.read_bytes()).hexdigest()
expected_line = f"{digest}  {archive.name}\n"
actual_line = checksum.read_text()
if actual_line != expected_line:
    sys.exit(f"checksum mismatch: expected {expected_line!r}, got {actual_line!r}")

print(f"==> verified zip entries: {entry_name}")
if goos == "linux":
    print(f"==> verified ELF architecture: {goos}/{goarch}")
print(f"==> verified sha256: {digest}")
PY

echo "==> release ready"
echo "    $ARCHIVE"
echo "    $CHECKSUM"
echo "note: version and release script changes are left uncommitted for review."
