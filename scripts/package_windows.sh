#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT_DIR"

VERSION="${VERSION:-0.2.0}"
if [[ ! "$VERSION" =~ ^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?$ ]]; then
  echo "FAIL: VERSION '$VERSION' must match semver X.Y.Z[-prerelease]" >&2
  exit 1
fi
BASE_VER="${VERSION%%-*}"
IFS='.' read -r v1 v2 v3 <<<"$BASE_VER"
for seg in "$v1" "$v2" "$v3"; do
  if (( seg < 0 || seg > 65535 )); then
    echo "FAIL: version component '$seg' out of MSIX uint16 range (0..65535)" >&2
    exit 1
  fi
done
MSIX_VERSION="${v1}.${v2}.${v3}.0"

ARCH="${ARCH:-${1:-amd64}}"
case "$ARCH" in
  amd64|x64|x86_64) ARCH="amd64"; MSIX_ARCH="x64" ;;
  arm64|aarch64)    ARCH="arm64"; MSIX_ARCH="arm64" ;;
  *)
    echo "FAIL: unsupported Windows ARCH '$ARCH' (expected amd64 or arm64)" >&2
    exit 1
    ;;
esac

if [[ -n "${GO_BIN:-}" ]]; then
  GO="$GO_BIN"
elif [[ -x "${HOME}/.local/go1.27.5/bin/go" ]]; then
  GO="${HOME}/.local/go1.27.5/bin/go"
else
  GO="$(command -v go)"
fi
if ! command -v "$GO" >/dev/null 2>&1; then
  echo "FAIL: Go binary not found" >&2
  exit 1
fi

export GOTOOLCHAIN=local
if [[ "${GOFLAGS:-}" == *"qa_visible_for_blackbox"* ]]; then
  echo "FAIL: qa_visible_for_blackbox build tag is forbidden in release packages" >&2
  exit 1
fi
OUT_DIR="${OUT_DIR:-dist}"
mkdir -p "$OUT_DIR"
# Handle both relative and absolute OUT_DIR safely (Codex 7.3 P2).
OUT_ABS="$(cd "$OUT_DIR" && pwd)"
PUBLISHER="${MSIX_PUBLISHER:-CN=WebCasa}"
BUNDLE_MODE="${BUNDLE_MODE:-thin}"
case "$BUNDLE_MODE" in
  thin|bundled) ;;
  *)
    echo "FAIL: unsupported BUNDLE_MODE '$BUNDLE_MODE' (expected thin or bundled)" >&2
    exit 1
    ;;
esac
LOCAL_LLM_DIR="${LOCAL_LLM_DIR:-}"
FLAVOR_SUFFIX=""
if [[ "$BUNDLE_MODE" == "bundled" ]]; then
  FLAVOR_SUFFIX="-bundled"
fi

WORK_DIR="$(mktemp -d)"
trap 'rm -rf -- "$WORK_DIR"' EXIT

STAGE_NAME="DiveMakeup-${VERSION}-windows-${ARCH}${FLAVOR_SUFFIX}"
STAGE_DIR="${WORK_DIR}/${STAGE_NAME}"
mkdir -p "${STAGE_DIR}/Assets"

echo "=== Packaging Dive Makeup ${VERSION} (${BUNDLE_MODE}, MSIX=${MSIX_VERSION}) for windows/${ARCH} (CGO_ENABLED=0) ==="

if [[ ! -f packaging/assets/StoreLogo.png || ! -f packaging/assets/AppIcon.ico \
   || ! -f "cmd/dive/rsrc_windows_${ARCH}.syso" \
   || ! -f "cmd/dive-launcher/rsrc_windows_${ARCH}.syso" \
   || ! -f "cmd/dive-approval/rsrc_windows_${ARCH}.syso" ]]; then
  "$GO" run ./scripts/gen_icons.go
fi
cp packaging/assets/StoreLogo.png \
   packaging/assets/Square44x44Logo.png \
   packaging/assets/Square150x150Logo.png \
   packaging/assets/Wide310x150Logo.png \
   packaging/assets/AppIcon.ico \
   "${STAGE_DIR}/Assets/"

if [[ "$BUNDLE_MODE" == "bundled" ]]; then
  if [[ -z "$LOCAL_LLM_DIR" || ! -d "$LOCAL_LLM_DIR" ]]; then
    echo "FAIL: BUNDLE_MODE=bundled requires LOCAL_LLM_DIR containing bin/llama-server.exe and models/*.gguf" >&2
    exit 1
  fi
  if [[ ! -f "${LOCAL_LLM_DIR}/bin/llama-server.exe" ]] || ! compgen -G "${LOCAL_LLM_DIR}/models/*.gguf" >/dev/null; then
    echo "FAIL: LOCAL_LLM_DIR (${LOCAL_LLM_DIR}) must contain bin/llama-server.exe and models/*.gguf" >&2
    exit 1
  fi
  echo "  -> Staging bundled local LLM runtime & preloaded models into local-llm/"
  mkdir -p "${STAGE_DIR}/local-llm/bin" "${STAGE_DIR}/local-llm/models"
  cp -R "${LOCAL_LLM_DIR}/bin/." "${STAGE_DIR}/local-llm/bin/"
  cp -R "${LOCAL_LLM_DIR}/models/." "${STAGE_DIR}/local-llm/models/"
  if [[ -d "${LOCAL_LLM_DIR}/licenses" ]]; then
    mkdir -p "${STAGE_DIR}/local-llm/licenses"
    cp -R "${LOCAL_LLM_DIR}/licenses/." "${STAGE_DIR}/local-llm/licenses/"
  fi
  printf '{"flavor":"bundled","version":"%s","os":"windows","arch":"%s"}\n' "$VERSION" "$ARCH" > "${STAGE_DIR}/local-llm/local-llm-manifest.json"
fi

# Render AppxManifest.xml via XML DOM (safe against special characters in Publisher; Codex 7.3 P1).
python3 - packaging/windows/AppxManifest.xml.tmpl "${STAGE_DIR}/AppxManifest.xml" "$PUBLISHER" "$MSIX_VERSION" "$MSIX_ARCH" <<'PY'
import sys, xml.etree.ElementTree as ET
src, dst, pub, ver, arch = sys.argv[1:6]
ET.register_namespace("", "http://schemas.microsoft.com/appx/manifest/foundation/windows10")
ET.register_namespace("uap", "http://schemas.microsoft.com/appx/manifest/uap/windows10")
ET.register_namespace("rescap", "http://schemas.microsoft.com/appx/manifest/foundation/windows10/restrictedcapabilities")
tree = ET.parse(src)
root = tree.getroot()
ident = root.find("{http://schemas.microsoft.com/appx/manifest/foundation/windows10}Identity")
if ident is None:
    raise SystemExit("AppxManifest missing Identity element")
ident.set("Publisher", pub)
ident.set("Version", ver)
ident.set("ProcessorArchitecture", arch)
tree.write(dst, encoding="utf-8", xml_declaration=True)
PY

if [[ -f LICENSE ]]; then cp LICENSE "${STAGE_DIR}/LICENSE"; fi
if [[ -f THIRD_PARTY_NOTICES.md ]]; then cp THIRD_PARTY_NOTICES.md "${STAGE_DIR}/THIRD_PARTY_NOTICES.md"; fi
if [[ -f README.md ]]; then cp README.md "${STAGE_DIR}/README.md"; fi

GUI_LDFLAGS="-s -w -H=windowsgui -X github.com/web-casa/divemakeup/internal/launcher.Version=${VERSION} -X github.com/web-casa/divemakeup/internal/ui.AppVersion=${VERSION}"
CLI_LDFLAGS="-s -w -X github.com/web-casa/divemakeup/internal/launcher.Version=${VERSION} -X github.com/web-casa/divemakeup/internal/ui.AppVersion=${VERSION}"

for bin in dive dive-approval dive-launcher; do
  echo "  -> building ./cmd/${bin} (windows/${ARCH}, windowsgui)"
  CGO_ENABLED=0 GOOS=windows GOARCH="$ARCH" "$GO" build \
    -trimpath \
    -ldflags="$GUI_LDFLAGS" \
    -o "${STAGE_DIR}/${bin}.exe" \
    "./cmd/${bin}"
done
for bin in dive-broker dive-supervisor dive-runtime dive-mcp dive-claude-bridge; do
  echo "  -> building ./cmd/${bin} (windows/${ARCH})"
  CGO_ENABLED=0 GOOS=windows GOARCH="$ARCH" "$GO" build \
    -trimpath \
    -ldflags="$CLI_LDFLAGS" \
    -o "${STAGE_DIR}/${bin}.exe" \
    "./cmd/${bin}"
done

ZIP_NAME="${STAGE_NAME}-portable.zip"
ZIP_PATH="${OUT_ABS}/${ZIP_NAME}"
rm -f "$ZIP_PATH"

if command -v zip >/dev/null 2>&1; then
  (cd "$WORK_DIR" && zip -q -r "$ZIP_PATH" "$STAGE_NAME")
elif command -v python3 >/dev/null 2>&1; then
  python3 - "$WORK_DIR" "$STAGE_NAME" "$ZIP_PATH" <<'PY'
import os, sys, zipfile
work_dir, stage_name, zip_path = sys.argv[1], sys.argv[2], sys.argv[3]
base = os.path.join(work_dir, stage_name)
with zipfile.ZipFile(zip_path, "w", compression=zipfile.ZIP_DEFLATED) as zf:
    for root, _, files in os.walk(base):
        for fn in sorted(files):
            full = os.path.join(root, fn)
            rel = os.path.relpath(full, work_dir)
            zf.write(full, rel)
PY
else
  echo "FAIL: neither zip nor python3 available to build portable zip" >&2
  exit 1
fi

echo "  -> Wrote ${ZIP_PATH}"
SUM_NAME="SHA256SUMS-windows-${ARCH}${FLAVOR_SUFFIX}.txt"
SUM_FILE="${OUT_ABS}/${SUM_NAME}"
: > "$SUM_FILE"
(
  cd "$OUT_ABS"
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$ZIP_NAME" > "$SUM_NAME"
  else
    LC_ALL=C shasum -a 256 "$ZIP_NAME" > "$SUM_NAME"
  fi
)
cat "$SUM_FILE"
