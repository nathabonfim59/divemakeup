#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT_DIR"

VERSION="${VERSION:-0.2.0}"
if [[ ! "$VERSION" =~ ^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?$ ]]; then
  echo "FAIL: VERSION '$VERSION' must match semver X.Y.Z[-prerelease]" >&2
  exit 1
fi
# Apple CFBundleShortVersionString requires strict 3-part numeric X.Y.Z (Codex 7.2 P2).
SHORT_VERSION="${VERSION%%-*}"
BUILD_NUMBER="${BUILD_NUMBER:-$SHORT_VERSION}"
if [[ ! "$BUILD_NUMBER" =~ ^[0-9]+(\.[0-9]+)*$ ]]; then
  echo "FAIL: BUILD_NUMBER '$BUILD_NUMBER' must be numeric dot-separated" >&2
  exit 1
fi

ARCH="${ARCH:-${1:-$(uname -m)}}"
case "$ARCH" in
  arm64|aarch64) ARCH="arm64" ;;
  amd64|x86_64)  ARCH="amd64" ;;
  *)
    echo "FAIL: unsupported macOS ARCH '$ARCH' (expected arm64 or amd64)" >&2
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
OUT_ABS="$(cd "$OUT_DIR" && pwd)"

SIGNING_ID="${APPLE_SIGNING_IDENTITY:-}"
SIGNING_KEYCHAIN="${APPLE_SIGNING_KEYCHAIN:-}"
REQUIRE_SIGNING="${REQUIRE_SIGNING:-0}"
REQUIRE_NOTARIZATION="${REQUIRE_NOTARIZATION:-0}"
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
IS_DARWIN=0
if [[ "$(uname -s)" == "Darwin" ]]; then
  IS_DARWIN=1
fi

if [[ "$REQUIRE_SIGNING" == "1" ]]; then
  if [[ "$IS_DARWIN" -ne 1 || -z "$SIGNING_ID" ]]; then
    echo "FAIL: REQUIRE_SIGNING=1 requires running on Darwin with APPLE_SIGNING_IDENTITY set" >&2
    exit 1
  fi
fi

# Helper for codesign with optional explicit temporary keychain (prevents keychain search-list ambiguity in CI).
run_codesign() {
  if [[ -n "$SIGNING_KEYCHAIN" ]]; then
    codesign --keychain "$SIGNING_KEYCHAIN" "$@"
  else
    codesign "$@"
  fi
}

# Helper for Apple Notarization supporting 3 credential modes:
#   1. App Store Connect API Key (APPLE_NOTARY_KEY_PATH + APPLE_NOTARY_KEY_ID + APPLE_NOTARY_ISSUER_ID)
#   2. Apple ID + App-Specific Password + Team ID (APPLE_ID + APPLE_APP_SPECIFIC_PASSWORD + APPLE_TEAM_ID)
#   3. Local keychain profile (APPLE_NOTARY_PROFILE)
# Never echoes secret values; on failure fetches Apple notarization log for diagnostics.
submit_notary() {
  local artifact="$1"
  local label="$2"
  local out_json="${WORK_DIR}/notary-${label}.json"
  local auth_args=()
  if [[ "$HAS_NOTARY_KEY" -eq 1 ]]; then
    auth_args=(--key "$APPLE_NOTARY_KEY_PATH" --key-id "$APPLE_NOTARY_KEY_ID" --issuer "$APPLE_NOTARY_ISSUER_ID")
  elif [[ "$HAS_NOTARY_APPLE_ID" -eq 1 ]]; then
    auth_args=(--apple-id "$APPLE_ID" --password "$APPLE_APP_SPECIFIC_PASSWORD" --team-id "$APPLE_TEAM_ID")
  elif [[ "$HAS_NOTARY_PROFILE" -eq 1 ]]; then
    auth_args=(--keychain-profile "$APPLE_NOTARY_PROFILE")
  else
    echo "FAIL: submit_notary called without notarization credentials" >&2
    return 1
  fi

  echo "  -> Submitting ${label} for Apple notarization (xcrun notarytool)"
  set +e
  xcrun notarytool submit "$artifact" "${auth_args[@]}" --wait --output-format json > "$out_json"
  local rc=$?
  set -e

  local status=""
  local sub_id=""
  if [[ -s "$out_json" ]]; then
    status="$(python3 -c 'import json,sys; d=json.load(open(sys.argv[1])); print(d.get("status",""))' "$out_json" 2>/dev/null || true)"
    sub_id="$(python3 -c 'import json,sys; d=json.load(open(sys.argv[1])); print(d.get("id",""))' "$out_json" 2>/dev/null || true)"
  fi
  echo "  -> Notarization (${label}): exit=${rc} status=${status:-unknown} id=${sub_id:-unknown}"
  if [[ "$rc" -ne 0 || "$status" != "Accepted" ]]; then
    if [[ -n "$sub_id" ]]; then
      echo "  -> Fetching Apple notarization log for submission ${sub_id}:" >&2
      xcrun notarytool log "$sub_id" "${auth_args[@]}" >&2 || true
    else
      cat "$out_json" >&2 || true
    fi
    return 1
  fi
  return 0
}

# Artifact suffix strictly reflects ACTUAL signing state performed on Darwin (Codex 7.2 P1).
SIGNED_DEV_ID=0
SUFFIX="-dev-adhoc"
if [[ "$IS_DARWIN" -eq 1 && -n "$SIGNING_ID" ]]; then
  SIGNED_DEV_ID=1
  SUFFIX=""
elif [[ "$IS_DARWIN" -ne 1 ]]; then
  SUFFIX="-unsigned-cross"
fi

WORK_DIR="$(mktemp -d)"
trap 'rm -rf -- "$WORK_DIR"' EXIT

APP_DIR="${WORK_DIR}/DiveMakeup.app"
MACOS_DIR="${APP_DIR}/Contents/MacOS"
RES_DIR="${APP_DIR}/Contents/Resources"
mkdir -p "$MACOS_DIR" "$RES_DIR"

echo "=== Packaging Dive Makeup ${VERSION} (${BUNDLE_MODE}, CFBundleShortVersionString=${SHORT_VERSION}) for darwin/${ARCH} ==="

if [[ ! -f packaging/assets/AppIcon.icns ]]; then
  "$GO" run ./scripts/gen_icons.go
fi
cp packaging/assets/AppIcon.icns "${RES_DIR}/AppIcon.icns"
if [[ -f LICENSE ]]; then cp LICENSE "${RES_DIR}/LICENSE"; fi
if [[ -f THIRD_PARTY_NOTICES.md ]]; then cp THIRD_PARTY_NOTICES.md "${RES_DIR}/THIRD_PARTY_NOTICES.md"; fi

if [[ "$BUNDLE_MODE" == "bundled" ]]; then
  if [[ -z "$LOCAL_LLM_DIR" || ! -d "$LOCAL_LLM_DIR" ]]; then
    echo "FAIL: BUNDLE_MODE=bundled requires LOCAL_LLM_DIR containing bin/llama-server and models/*.gguf (run ./scripts/fetch_local_llm_bundle.sh first)" >&2
    exit 1
  fi
  if [[ ! -f "${LOCAL_LLM_DIR}/bin/llama-server" ]] || ! compgen -G "${LOCAL_LLM_DIR}/models/*.gguf" >/dev/null; then
    echo "FAIL: LOCAL_LLM_DIR (${LOCAL_LLM_DIR}) must contain bin/llama-server and at least one models/*.gguf file" >&2
    exit 1
  fi
  echo "  -> Staging bundled local LLM runtime & preloaded models into Contents/Resources/local-llm"
  mkdir -p "${RES_DIR}/local-llm/bin" "${RES_DIR}/local-llm/models"
  cp -R "${LOCAL_LLM_DIR}/bin/." "${RES_DIR}/local-llm/bin/"
  cp -R "${LOCAL_LLM_DIR}/models/." "${RES_DIR}/local-llm/models/"
  if [[ -d "${LOCAL_LLM_DIR}/licenses" ]]; then
    mkdir -p "${RES_DIR}/local-llm/licenses"
    cp -R "${LOCAL_LLM_DIR}/licenses/." "${RES_DIR}/local-llm/licenses/"
  fi
  chmod 0755 "${RES_DIR}/local-llm/bin/llama-server"
  printf '{"flavor":"bundled","version":"%s","os":"darwin","arch":"%s"}\n' "$VERSION" "$ARCH" > "${RES_DIR}/local-llm/local-llm-manifest.json"
fi

sed \
  -e "s|__VERSION__|${SHORT_VERSION}|g" \
  -e "s|__BUILD_NUMBER__|${BUILD_NUMBER}|g" \
  packaging/macos/Info.plist.tmpl > "${APP_DIR}/Contents/Info.plist"

LDFLAGS="-s -w -X github.com/web-casa/divemakeup/internal/launcher.Version=${VERSION} -X github.com/web-casa/divemakeup/internal/ui.AppVersion=${VERSION}"
ALL_CMDS=(
  dive
  dive-broker
  dive-approval
  dive-supervisor
  dive-runtime
  dive-mcp
  dive-launcher
  dive-claude-bridge
)

for bin in "${ALL_CMDS[@]}"; do
  echo "  -> building ./cmd/${bin} (darwin/${ARCH})"
  CGO_ENABLED=0 GOOS=darwin GOARCH="$ARCH" "$GO" build \
    -trimpath \
    -ldflags="$LDFLAGS" \
    -o "${MACOS_DIR}/${bin}" \
    "./cmd/${bin}"
  chmod 0755 "${MACOS_DIR}/${bin}"
done

NOTARIZED=0
# Strict bottom-up codesign on macOS (NEVER codesign --deep!) with per-binary least-privilege entitlements (Codex 7.2).
if [[ "$IS_DARWIN" -eq 1 ]]; then
  ENT_DIVE="${ROOT_DIR}/packaging/macos/entitlements.plist"
  ENT_BASE="${ROOT_DIR}/packaging/macos/entitlements-base.plist"
  # Every helper binary receives an explicit reverse-DNS --identifier so macOS Keychain ACLs
  # and TCC diagnostics never fall back to bare basenames like "dive".
  # The responsible main bundle executable (dive-launcher / DiveMakeup.app) MUST carry
  # com.apple.security.device.audio-input alongside dive so Hardened Runtime TCC checks on
  # the responsible process allow optional microphone capture.
  HELPER_TARGETS=(
    "dive-broker:com.webcasa.divemakeup.broker:${ENT_BASE}"
    "dive-approval:com.webcasa.divemakeup.approval:${ENT_BASE}"
    "dive-supervisor:com.webcasa.divemakeup.supervisor:${ENT_BASE}"
    "dive-runtime:com.webcasa.divemakeup.runtime:${ENT_BASE}"
    "dive-mcp:com.webcasa.divemakeup.mcp:${ENT_BASE}"
    "dive-claude-bridge:com.webcasa.divemakeup.claudebridge:${ENT_BASE}"
    "dive-launcher:com.webcasa.divemakeup:${ENT_DIVE}"
  )

  if [[ "$SIGNED_DEV_ID" -eq 1 ]]; then
    echo "  -> Developer ID bottom-up signing (Hardened Runtime + least-privilege entitlements)"
    if [[ "$BUNDLE_MODE" == "bundled" && -d "${RES_DIR}/local-llm/bin" ]]; then
      while IFS= read -r -d '' f; do
        run_codesign --force --options runtime --timestamp \
          --entitlements "$ENT_BASE" \
          --sign "$SIGNING_ID" \
          "$f"
      done < <(find "${RES_DIR}/local-llm/bin" -type f \( -perm -111 -o -name '*.dylib' -o -name '*.so' \) -print0)
    fi
    run_codesign --force --options runtime --timestamp \
      --identifier "com.webcasa.divemakeup.dive" \
      --entitlements "$ENT_DIVE" \
      --sign "$SIGNING_ID" \
      "${MACOS_DIR}/dive"
    for spec in "${HELPER_TARGETS[@]}"; do
      IFS=':' read -r bin ident ent <<<"$spec"
      run_codesign --force --options runtime --timestamp \
        --identifier "$ident" \
        --entitlements "$ent" \
        --sign "$SIGNING_ID" \
        "${MACOS_DIR}/${bin}"
    done
    run_codesign --force --options runtime --timestamp \
      --entitlements "$ENT_DIVE" \
      --sign "$SIGNING_ID" \
      "$APP_DIR"
  else
    echo "  -> Ad-hoc bottom-up signing (development build; set APPLE_SIGNING_IDENTITY for release)"
    if [[ "$BUNDLE_MODE" == "bundled" && -d "${RES_DIR}/local-llm/bin" ]]; then
      while IFS= read -r -d '' f; do
        codesign --force --entitlements "$ENT_BASE" --sign - "$f"
      done < <(find "${RES_DIR}/local-llm/bin" -type f \( -perm -111 -o -name '*.dylib' -o -name '*.so' \) -print0)
    fi
    codesign --force --identifier "com.webcasa.divemakeup.dive" --entitlements "$ENT_DIVE" --sign - "${MACOS_DIR}/dive"
    for spec in "${HELPER_TARGETS[@]}"; do
      IFS=':' read -r bin ident ent <<<"$spec"
      codesign --force --identifier "$ident" --entitlements "$ent" --sign - "${MACOS_DIR}/${bin}"
    done
    codesign --force --entitlements "$ENT_DIVE" --sign - "$APP_DIR"
  fi

  echo "  -> Verifying strict bottom-up code signatures"
  codesign --verify --strict --verbose=2 "${MACOS_DIR}/dive"
  for spec in "${HELPER_TARGETS[@]}"; do
    IFS=':' read -r bin _ _ <<<"$spec"
    codesign --verify --strict --verbose=2 "${MACOS_DIR}/${bin}"
  done
  codesign --verify --deep --strict --verbose=2 "$APP_DIR"

  # Notarize & staple DiveMakeup.app BEFORE creating .app.tar.gz so standalone tarballs carry stapled tickets (Codex 7.2 P1).
  if [[ "$SIGNED_DEV_ID" -eq 1 ]]; then
    HAS_NOTARY_KEY=0
    HAS_NOTARY_APPLE_ID=0
    HAS_NOTARY_PROFILE=0
    if [[ -n "${APPLE_NOTARY_KEY_PATH:-}" && -n "${APPLE_NOTARY_KEY_ID:-}" && -n "${APPLE_NOTARY_ISSUER_ID:-}" ]]; then
      HAS_NOTARY_KEY=1
    elif [[ -n "${APPLE_ID:-}" && -n "${APPLE_APP_SPECIFIC_PASSWORD:-}" && -n "${APPLE_TEAM_ID:-}" ]]; then
      HAS_NOTARY_APPLE_ID=1
    elif [[ -n "${APPLE_NOTARY_PROFILE:-}" ]]; then
      HAS_NOTARY_PROFILE=1
    fi

    if [[ "$HAS_NOTARY_KEY" -eq 1 || "$HAS_NOTARY_APPLE_ID" -eq 1 || "$HAS_NOTARY_PROFILE" -eq 1 ]]; then
      APP_ZIP="${WORK_DIR}/DiveMakeup-app-notary.zip"
      ditto -c -k --keepParent "$APP_DIR" "$APP_ZIP"
      submit_notary "$APP_ZIP" "app"
      xcrun stapler staple "$APP_DIR"
      xcrun stapler validate "$APP_DIR"
      echo "  -> Verifying Gatekeeper assessment for DiveMakeup.app (spctl)"
      spctl -a -vvv -t exec "$APP_DIR"
      NOTARIZED=1
    elif [[ "$REQUIRE_NOTARIZATION" == "1" ]]; then
      echo "FAIL: REQUIRE_NOTARIZATION=1 but Apple notarization credentials are missing" >&2
      exit 1
    fi
  fi
fi

if [[ "$REQUIRE_NOTARIZATION" == "1" && "$NOTARIZED" -ne 1 ]]; then
  echo "FAIL: REQUIRE_NOTARIZATION=1 not satisfied" >&2
  exit 1
fi

TAR_NAME="DiveMakeup-${VERSION}-darwin-${ARCH}${FLAVOR_SUFFIX}${SUFFIX}.app.tar.gz"
tar -C "$WORK_DIR" -czf "${OUT_ABS}/${TAR_NAME}" "DiveMakeup.app"
echo "  -> Wrote ${OUT_ABS}/${TAR_NAME}"

ARTIFACTS=("$TAR_NAME")

if [[ "$IS_DARWIN" -eq 1 ]] && command -v hdiutil >/dev/null 2>&1; then
  DMG_STAGE="${WORK_DIR}/dmg-stage"
  mkdir -p "$DMG_STAGE"
  ditto "$APP_DIR" "${DMG_STAGE}/DiveMakeup.app"
  ln -s /Applications "${DMG_STAGE}/Applications"

  DMG_NAME="DiveMakeup-${VERSION}-darwin-${ARCH}${FLAVOR_SUFFIX}${SUFFIX}.dmg"
  DMG_PATH="${OUT_ABS}/${DMG_NAME}"
  DMG_OK=0
  for attempt in 1 2 3 4 5; do
    rm -f "$DMG_PATH"
    if hdiutil create \
      -volname "Dive Makeup" \
      -srcfolder "$DMG_STAGE" \
      -ov \
      -format UDZO \
      "$DMG_PATH"; then
      DMG_OK=1
      break
    fi
    echo "  -> hdiutil create attempt ${attempt} failed (transient APFS/Spotlight busy?), retrying..." >&2
    sleep $((attempt * 3))
  done
  if [[ "$DMG_OK" -ne 1 ]]; then
    echo "FAIL: hdiutil create failed after 5 attempts" >&2
    exit 1
  fi

  if [[ "$SIGNED_DEV_ID" -eq 1 ]]; then
    run_codesign --force --timestamp --sign "$SIGNING_ID" "$DMG_PATH"
    codesign --verify --strict --verbose=2 "$DMG_PATH"
    if [[ "$NOTARIZED" -eq 1 ]]; then
      submit_notary "$DMG_PATH" "dmg"
      xcrun stapler staple "$DMG_PATH"
      xcrun stapler validate "$DMG_PATH"
      echo "  -> Verifying Gatekeeper assessment for DMG (spctl)"
      spctl -a -vvv -t open --context context:primary-signature "$DMG_PATH"
    fi
  fi
  echo "  -> Wrote ${DMG_PATH}"
  ARTIFACTS+=("$DMG_NAME")
fi

# Emit SHA256SUMS strictly AFTER signing, notarization, and stapling finish.
SUM_NAME="SHA256SUMS-darwin-${ARCH}${FLAVOR_SUFFIX}.txt"
SUM_FILE="${OUT_ABS}/${SUM_NAME}"
: > "$SUM_FILE"
(
  cd "$OUT_ABS"
  for art in "${ARTIFACTS[@]}"; do
    if command -v shasum >/dev/null 2>&1; then
      LC_ALL=C shasum -a 256 "$art" >> "$SUM_NAME"
    else
      sha256sum "$art" >> "$SUM_NAME"
    fi
  done
)
echo "  -> Wrote ${SUM_FILE}"
cat "$SUM_FILE"
