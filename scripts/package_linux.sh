#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT_DIR"

VERSION="${VERSION:-0.2.0}"
if [[ ! "$VERSION" =~ ^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?$ ]]; then
  echo "FAIL: VERSION '$VERSION' must match semver X.Y.Z[-prerelease]" >&2
  exit 1
fi

ARCH="${ARCH:-${1:-$(uname -m)}}"
case "$ARCH" in
  amd64|x86_64)  ARCH="amd64"; DEB_ARCH="amd64"; RPM_ARCH="x86_64" ;;
  arm64|aarch64) ARCH="arm64"; DEB_ARCH="arm64"; RPM_ARCH="aarch64" ;;
  *)
    echo "FAIL: unsupported Linux ARCH '$ARCH' (expected amd64 or arm64)" >&2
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

REQUIRE_DEB="${REQUIRE_DEB:-0}"
REQUIRE_RPM="${REQUIRE_RPM:-0}"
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

# Convert semver to Debian & RPM compliant version/release fields:
# e.g., 0.2.0       -> DEB=0.2.0,       RPM_VER=0.2.0, RPM_REL=1
# e.g., 0.2.0-rc.1  -> DEB=0.2.0~rc.1,  RPM_VER=0.2.0, RPM_REL=0.1.rc.1
BASE_VER="${VERSION%%-*}"
if [[ "$VERSION" == *-* ]]; then
  PRE_VER="${VERSION#*-}"
  DEB_VER="${BASE_VER}~${PRE_VER}"
  RPM_VER="${BASE_VER}"
  RPM_REL="0.1.${PRE_VER//-/.}"
else
  DEB_VER="${BASE_VER}"
  RPM_VER="${BASE_VER}"
  RPM_REL="1"
fi

WORK_DIR="$(mktemp -d)"
trap 'rm -rf -- "$WORK_DIR"' EXIT

STAGE_NAME="DiveMakeup-${VERSION}-linux-${ARCH}${FLAVOR_SUFFIX}-preview"
STAGE_DIR="${WORK_DIR}/${STAGE_NAME}"
mkdir -p "$STAGE_DIR"

echo "=== Packaging Dive Makeup ${VERSION} (${BUNDLE_MODE}, Linux Preview) for linux/${ARCH} (CGO_ENABLED=0) ==="

if [[ ! -f packaging/assets/icon-1024.png ]]; then
  "$GO" run ./scripts/gen_icons.go
fi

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
  echo "  -> building ./cmd/${bin} (linux/${ARCH})"
  CGO_ENABLED=0 GOOS=linux GOARCH="$ARCH" "$GO" build \
    -trimpath \
    -ldflags="$LDFLAGS" \
    -o "${STAGE_DIR}/${bin}" \
    "./cmd/${bin}"
  chmod 0755 "${STAGE_DIR}/${bin}"
done

cp packaging/assets/icon-1024.png "${STAGE_DIR}/divemakeup.png"
cp packaging/linux/divemakeup.desktop.tmpl "${STAGE_DIR}/divemakeup.desktop"
sed "s|%h/.local/bin/dive-claude-bridge|/opt/divemakeup/dive-claude-bridge|" packaging/linux/dive-claude-bridge.service > "${STAGE_DIR}/dive-claude-bridge.service"
if [[ -f LICENSE ]]; then cp LICENSE "${STAGE_DIR}/LICENSE"; fi
if [[ -f THIRD_PARTY_NOTICES.md ]]; then cp THIRD_PARTY_NOTICES.md "${STAGE_DIR}/THIRD_PARTY_NOTICES.md"; fi
if [[ -f README.md ]]; then cp README.md "${STAGE_DIR}/README.md"; fi

if [[ "$BUNDLE_MODE" == "bundled" ]]; then
  if [[ -z "$LOCAL_LLM_DIR" || ! -d "$LOCAL_LLM_DIR" ]]; then
    echo "FAIL: BUNDLE_MODE=bundled requires LOCAL_LLM_DIR containing bin/llama-server and models/*.gguf" >&2
    exit 1
  fi
  if [[ ! -f "${LOCAL_LLM_DIR}/bin/llama-server" ]] || ! compgen -G "${LOCAL_LLM_DIR}/models/*.gguf" >/dev/null; then
    echo "FAIL: LOCAL_LLM_DIR (${LOCAL_LLM_DIR}) must contain bin/llama-server and models/*.gguf" >&2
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
  chmod 0755 "${STAGE_DIR}/local-llm/bin/llama-server"
  printf '{"flavor":"bundled","version":"%s","os":"linux","arch":"%s"}\n' "$VERSION" "$ARCH" > "${STAGE_DIR}/local-llm/local-llm-manifest.json"
fi

cat > "${STAGE_DIR}/LINUX-PREVIEW.txt" <<EOF
Dive Makeup ${VERSION} — Linux Preview (${ARCH})
================================================

Included & Verified on Linux:
- Native GPU UI (MyGo GTK4 + Vulkan runtime via purego; CGO_ENABLED=0)
- Unified multi-process launcher (dive-launcher --doctor / --eval / --mcp-stdio / --print-mcp-config)
- All 3 built-in offline sandboxes (FlyerAnnotate, GuideFinder, MockForm)
- Single-writer SQLite WAL store, Markdown VFS, Native Replay, Classic & Decision engines
- Linux SO_PEERCRED + HMAC-SHA256 AF_UNIX IPC authentication

Linux Preview Limitations (Fail-Closed):
- Native Linux screen capture (PipeWire / X11) is not yet implemented and fails closed.
- Native Linux physical input takeover monitoring and mouse/keyboard injection (XTest / Wayland Portal) are not yet implemented and fail closed.
- Full native desktop observation & controlled execution are currently supported on macOS 14+ and Windows 10/11.

Optional GUI Runtime Libraries:
- GTK 4 (libgtk-4-1 / gtk4) and Vulkan loader (libvulkan1 / vulkan-loader) are required when launching the graphical UI.
- Headless CLI modes (--doctor, --eval, --print-mcp-config, --mcp-stdio) run without GUI libraries.
EOF

cat > "${STAGE_DIR}/install-user.sh" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
SRC_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
APP_DIR="${HOME}/.local/share/divemakeup"
BIN_DIR="${HOME}/.local/bin"
DESKTOP_DIR="${HOME}/.local/share/applications"
ICON_DIR="${HOME}/.local/share/icons/hicolor/1024x1024/apps"

mkdir -p "$APP_DIR" "$BIN_DIR" "$DESKTOP_DIR" "$ICON_DIR"
for bin in dive dive-broker dive-approval dive-supervisor dive-runtime dive-mcp dive-launcher dive-claude-bridge; do
  install -m 0755 "${SRC_DIR}/${bin}" "${APP_DIR}/${bin}"
done
if [[ -d "${SRC_DIR}/local-llm" ]]; then
  rm -rf "${APP_DIR}/local-llm"
  cp -R "${SRC_DIR}/local-llm" "${APP_DIR}/local-llm"
fi
install -m 0644 "${SRC_DIR}/divemakeup.png" "${ICON_DIR}/divemakeup.png"
sed "s|/opt/divemakeup/dive-launcher|${APP_DIR}/dive-launcher|g" "${SRC_DIR}/divemakeup.desktop" > "${DESKTOP_DIR}/divemakeup.desktop"
ln -sf "${APP_DIR}/dive-launcher" "${BIN_DIR}/divemakeup"
ln -sf "${APP_DIR}/dive-claude-bridge" "${BIN_DIR}/dive-claude-bridge"
mkdir -p "${HOME}/.config/systemd/user"
sed "s|/opt/divemakeup/dive-claude-bridge|${APP_DIR}/dive-claude-bridge|" "${SRC_DIR}/dive-claude-bridge.service" > "${HOME}/.config/systemd/user/dive-claude-bridge.service"
echo "Hex + Claude bridge unit: systemctl --user enable --now dive-claude-bridge"
echo "Installed Dive Makeup to ${APP_DIR}"
echo "Launcher symlink: ${BIN_DIR}/divemakeup"
EOF
chmod 0755 "${STAGE_DIR}/install-user.sh"

ARTIFACTS=()

# 1. Portable tar.gz
TAR_NAME="${STAGE_NAME}.tar.gz"
TAR_PATH="${OUT_ABS}/${TAR_NAME}"
rm -f "$TAR_PATH"
tar -C "$WORK_DIR" -czf "$TAR_PATH" "$STAGE_NAME"
echo "  -> Wrote ${TAR_PATH}"
ARTIFACTS+=("$TAR_NAME")

# 2. Debian / Ubuntu .deb
if command -v dpkg-deb >/dev/null 2>&1; then
  DEB_ROOT="${WORK_DIR}/deb-root"
  mkdir -p \
    "${DEB_ROOT}/DEBIAN" \
    "${DEB_ROOT}/opt/divemakeup" \
    "${DEB_ROOT}/usr/bin" \
    "${DEB_ROOT}/usr/share/applications" \
    "${DEB_ROOT}/usr/share/pixmaps" \
    "${DEB_ROOT}/usr/share/icons/hicolor/1024x1024/apps" \
    "${DEB_ROOT}/usr/share/doc/divemakeup" \
    "${DEB_ROOT}/usr/lib/systemd/user"

  for bin in "${ALL_CMDS[@]}"; do
    install -m 0755 "${STAGE_DIR}/${bin}" "${DEB_ROOT}/opt/divemakeup/${bin}"
  done
  if [[ -d "${STAGE_DIR}/local-llm" ]]; then
    cp -R "${STAGE_DIR}/local-llm" "${DEB_ROOT}/opt/divemakeup/local-llm"
  fi
  ln -s /opt/divemakeup/dive-launcher "${DEB_ROOT}/usr/bin/divemakeup"
  ln -s /opt/divemakeup/dive-claude-bridge "${DEB_ROOT}/usr/bin/dive-claude-bridge"
  install -m 0644 "${STAGE_DIR}/dive-claude-bridge.service" "${DEB_ROOT}/usr/lib/systemd/user/dive-claude-bridge.service"
  install -m 0644 "${STAGE_DIR}/divemakeup.desktop" "${DEB_ROOT}/usr/share/applications/divemakeup.desktop"
  install -m 0644 "${STAGE_DIR}/divemakeup.png" "${DEB_ROOT}/usr/share/pixmaps/divemakeup.png"
  install -m 0644 "${STAGE_DIR}/divemakeup.png" "${DEB_ROOT}/usr/share/icons/hicolor/1024x1024/apps/divemakeup.png"
  install -m 0644 "${STAGE_DIR}/LINUX-PREVIEW.txt" "${DEB_ROOT}/usr/share/doc/divemakeup/LINUX-PREVIEW.txt"
  if [[ -f "${STAGE_DIR}/LICENSE" ]]; then
    install -m 0644 "${STAGE_DIR}/LICENSE" "${DEB_ROOT}/usr/share/doc/divemakeup/LICENSE"
  fi
  if [[ -f "${STAGE_DIR}/THIRD_PARTY_NOTICES.md" ]]; then
    install -m 0644 "${STAGE_DIR}/THIRD_PARTY_NOTICES.md" "${DEB_ROOT}/usr/share/doc/divemakeup/THIRD_PARTY_NOTICES.md"
  fi

  INSTALLED_KB="$(du -sk "${DEB_ROOT}/opt" "${DEB_ROOT}/usr" | awk '{sum+=$1} END {print sum}')"
  cat > "${DEB_ROOT}/DEBIAN/control" <<EOF
Package: divemakeup
Version: ${DEB_VER}
Section: utils
Priority: optional
Architecture: ${DEB_ARCH}
Installed-Size: ${INSTALLED_KB}
Maintainer: WebCasa <opensource@webcasa.dev>
Homepage: https://github.com/web-casa/divemakeup
Recommends: libgtk-4-1, libvulkan1
Description: Dive Makeup AI Computer Use Companion (Linux Preview)
 Open-source, clean-room, 100% Go + MyGo Native GPU AI Computer Use Companion
 and Agent Harness.
 .
 Linux Preview includes the native GTK4/Vulkan UI, unified launcher, offline
 sandboxes, SQLite WAL + VFS store, Native Replay, SO_PEERCRED IPC, and MCP
 stdio server. Native Linux PipeWire/X11 screen capture and input execution are
 fail-closed stubs planned for a future milestone.
EOF
  chmod 0644 "${DEB_ROOT}/DEBIAN/control"

  DEB_NAME="${STAGE_NAME}.deb"
  DEB_PATH="${OUT_ABS}/${DEB_NAME}"
  rm -f "$DEB_PATH"
  dpkg-deb --root-owner-group --build "$DEB_ROOT" "$DEB_PATH" >/dev/null
  echo "  -> Wrote ${DEB_PATH}"
  ARTIFACTS+=("$DEB_NAME")
elif [[ "$REQUIRE_DEB" == "1" ]]; then
  echo "FAIL: REQUIRE_DEB=1 but dpkg-deb is not installed" >&2
  exit 1
else
  echo "  -> Skipping .deb (dpkg-deb not found)"
fi

# 3. Fedora / RHEL / openSUSE .rpm
if command -v rpmbuild >/dev/null 2>&1; then
  RPM_TOP="${WORK_DIR}/rpmbuild"
  mkdir -p "${RPM_TOP}"/{BUILD,RPMS,SOURCES,SPECS,SRPMS}
  RPM_SRC="${RPM_TOP}/SOURCES/${STAGE_NAME}"
  cp -a "$STAGE_DIR" "$RPM_SRC"

  RPM_LOCAL_LLM_INSTALL=""
  RPM_LOCAL_LLM_FILES=""
  if [[ -d "${STAGE_DIR}/local-llm" ]]; then
    RPM_LOCAL_LLM_INSTALL="cp -R \"${RPM_SRC}/local-llm\" \"%{buildroot}/opt/divemakeup/local-llm\""
    RPM_LOCAL_LLM_FILES="/opt/divemakeup/local-llm"
  fi

  SPEC_FILE="${RPM_TOP}/SPECS/divemakeup.spec"
  cat > "$SPEC_FILE" <<EOF
%global debug_package %{nil}
%global __os_install_post %{nil}
%define _binary_payload w2.xzdio

Name:           divemakeup
Version:        ${RPM_VER}
Release:        ${RPM_REL}
Summary:        Dive Makeup AI Computer Use Companion (Linux Preview)
License:        Apache-2.0
URL:            https://github.com/web-casa/divemakeup
AutoReqProv:    no

%description
Open-source, clean-room, 100% Go + MyGo Native GPU AI Computer Use Companion
and Agent Harness (Linux Preview). Includes the native GTK4/Vulkan UI, unified
launcher, offline sandboxes, SQLite WAL + VFS store, Native Replay, SO_PEERCRED
IPC, and MCP stdio server. Native Linux PipeWire/X11 screen capture and input
execution are fail-closed stubs planned for a future milestone.

%install
rm -rf %{buildroot}
mkdir -p %{buildroot}/opt/divemakeup
mkdir -p %{buildroot}/usr/bin
mkdir -p %{buildroot}/usr/share/applications
mkdir -p %{buildroot}/usr/share/pixmaps
mkdir -p %{buildroot}/usr/share/icons/hicolor/1024x1024/apps
mkdir -p %{buildroot}/usr/share/doc/divemakeup
mkdir -p %{buildroot}/usr/lib/systemd/user
for bin in dive dive-broker dive-approval dive-supervisor dive-runtime dive-mcp dive-launcher dive-claude-bridge; do
  install -m 0755 "${RPM_SRC}/\${bin}" "%{buildroot}/opt/divemakeup/\${bin}"
done
${RPM_LOCAL_LLM_INSTALL}
ln -s /opt/divemakeup/dive-launcher %{buildroot}/usr/bin/divemakeup
ln -s /opt/divemakeup/dive-claude-bridge %{buildroot}/usr/bin/dive-claude-bridge
install -m 0644 "${RPM_SRC}/dive-claude-bridge.service" %{buildroot}/usr/lib/systemd/user/dive-claude-bridge.service
install -m 0644 "${RPM_SRC}/divemakeup.desktop" %{buildroot}/usr/share/applications/divemakeup.desktop
install -m 0644 "${RPM_SRC}/divemakeup.png" %{buildroot}/usr/share/pixmaps/divemakeup.png
install -m 0644 "${RPM_SRC}/divemakeup.png" %{buildroot}/usr/share/icons/hicolor/1024x1024/apps/divemakeup.png
install -m 0644 "${RPM_SRC}/LINUX-PREVIEW.txt" %{buildroot}/usr/share/doc/divemakeup/LINUX-PREVIEW.txt
if [ -f "${RPM_SRC}/LICENSE" ]; then
  install -m 0644 "${RPM_SRC}/LICENSE" %{buildroot}/usr/share/doc/divemakeup/LICENSE
fi
if [ -f "${RPM_SRC}/THIRD_PARTY_NOTICES.md" ]; then
  install -m 0644 "${RPM_SRC}/THIRD_PARTY_NOTICES.md" %{buildroot}/usr/share/doc/divemakeup/THIRD_PARTY_NOTICES.md
fi

%files
%defattr(-,root,root,-)
/opt/divemakeup/dive
/opt/divemakeup/dive-broker
/opt/divemakeup/dive-approval
/opt/divemakeup/dive-supervisor
/opt/divemakeup/dive-runtime
/opt/divemakeup/dive-mcp
/opt/divemakeup/dive-launcher
/opt/divemakeup/dive-claude-bridge
${RPM_LOCAL_LLM_FILES}
/usr/bin/divemakeup
/usr/bin/dive-claude-bridge
/usr/lib/systemd/user/dive-claude-bridge.service
/usr/share/applications/divemakeup.desktop
/usr/share/pixmaps/divemakeup.png
/usr/share/icons/hicolor/1024x1024/apps/divemakeup.png
/usr/share/doc/divemakeup/LINUX-PREVIEW.txt
/usr/share/doc/divemakeup/LICENSE
/usr/share/doc/divemakeup/THIRD_PARTY_NOTICES.md
EOF

  rpmbuild \
    --define "_topdir ${RPM_TOP}" \
    --target "${RPM_ARCH}-linux" \
    -bb "$SPEC_FILE" >/dev/null

  BUILT_RPM="$(find "${RPM_TOP}/RPMS" -name '*.rpm' -type f | head -n 1)"
  if [[ -z "$BUILT_RPM" ]]; then
    echo "FAIL: rpmbuild succeeded but produced no .rpm file" >&2
    exit 1
  fi
  RPM_NAME="${STAGE_NAME}.rpm"
  RPM_PATH="${OUT_ABS}/${RPM_NAME}"
  cp "$BUILT_RPM" "$RPM_PATH"
  echo "  -> Wrote ${RPM_PATH}"
  ARTIFACTS+=("$RPM_NAME")
elif [[ "$REQUIRE_RPM" == "1" ]]; then
  echo "FAIL: REQUIRE_RPM=1 but rpmbuild is not installed" >&2
  exit 1
else
  echo "  -> Skipping .rpm (rpmbuild not found)"
fi

SUM_NAME="SHA256SUMS-linux-${ARCH}${FLAVOR_SUFFIX}.txt"
SUM_FILE="${OUT_ABS}/${SUM_NAME}"
: > "$SUM_FILE"
(
  cd "$OUT_ABS"
  for art in "${ARTIFACTS[@]}"; do
    if command -v sha256sum >/dev/null 2>&1; then
      sha256sum "$art" >> "$SUM_NAME"
    else
      LC_ALL=C shasum -a 256 "$art" >> "$SUM_NAME"
    fi
  done
)
echo "  -> Wrote ${SUM_FILE}"
cat "$SUM_FILE"
