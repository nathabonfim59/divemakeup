<div align="center">

<p>
  <strong>English</strong> · <a href="./README.zh-CN.md">简体中文</a> · <a href="./README.zh-TW.md">繁體中文</a> · <a href="./README.ja.md">日本語</a> · <a href="./README.ko.md">한국어</a> · <a href="./README.de.md">Deutsch</a> · <a href="./README.es.md">Español</a> · <a href="./README.fr.md">Français</a>
</p>

<p>
  <img src="./docs/assets/readme/en/hero.svg" width="100%" alt="Dive Makeup — Open-source cross-platform Skydive alternative, real-time visual desktop tutor and controllable AI Computer Use companion in 100% Go and MyGo Native GPU" />
</p>

<p>
  <strong>Open-source, cross-platform Skydive alternative</strong> — a 100% Go + MyGo Native GPU real-time visual desktop tutor &amp; controllable AI Computer Use companion for macOS 14+, Windows 10/11, and Linux (Wayland &amp; X11).
</p>

<p>
  <a href="https://dive.makeup"><img src="https://img.shields.io/badge/Website-dive.makeup-2563EB?style=flat&labelColor=E8F3FF" alt="Website dive.makeup" /></a>
  <a href="https://github.com/web-casa/divemakeup/releases"><img src="https://img.shields.io/github/v/release/web-casa/divemakeup?style=flat&label=Release&labelColor=E8F3FF&color=2563EB" alt="Latest Release" /></a>
  <a href="https://github.com/web-casa/divemakeup/actions/workflows/ci.yml"><img src="https://img.shields.io/github/actions/workflow/status/web-casa/divemakeup/ci.yml?branch=main&style=flat&label=CI&labelColor=E8F3FF&color=059669" alt="CI Status" /></a>
  <a href="./go.mod"><img src="https://img.shields.io/badge/Go-1.27.5%20%C2%B7%20CGO%3D0-0284C7?style=flat&labelColor=E8F3FF" alt="Go 1.27.5 CGO=0" /></a>
  <a href="./docs/adr/0002-m1-readonly-boundaries.md"><img src="https://img.shields.io/badge/Default%20Mode-M1%20Read--Only-059669?style=flat&labelColor=ECFDF5" alt="M1 Read-Only Default" /></a>
  <a href="./LICENSE"><img src="https://img.shields.io/badge/License-Apache--2.0-4F46E5?style=flat&labelColor=EEF2FF" alt="Apache-2.0 License" /></a>
</p>

<p>
  <a href="#looking-for-an-open-source-skydive-alternative">Skydive Alternative</a> ·
  <a href="#product-screenshots">Screenshots</a> ·
  <a href="#whats-new-in-v051">What's New in v0.5.1</a> ·
  <a href="#downloads--platform-support">Downloads</a> ·
  <a href="#quick-start">Quick Start</a> ·
  <a href="#architecture--isolation">Architecture</a> ·
  <a href="#qa-fuzzing--real-os-e2e">QA &amp; Verification</a> ·
  <a href="#design-records--compliance">Compliance</a>
</p>

</div>

---

## Looking for an Open-Source Skydive Alternative?

If you like the live screen-annotation and voice-guided desktop workflow pioneered by **OpenAI Skydive**, but need **Windows 10/11 &amp; Linux support**, **macOS 14+ compatibility**, **open-source auditability**, or **bring-your-own models (BYOK) &amp; local `$0` tutoring**, **Dive Makeup** is built cleanly from scratch for that exact role:

| Dimension | OpenAI Skydive (Proprietary) | Dive Makeup v0.5.1 (Open-Source Alternative) |
| :--- | :--- | :--- |
| **OS Support** | macOS 26+ only at launch | **macOS 14+ (`arm64`/`amd64`)**, **Windows 10/11 (`amd64`/`arm64`)**, **Linux Wayland &amp; X11 (`amd64`/`arm64`)** |
| **License &amp; Runtime** | Closed-source companion inside ChatGPT | **100% Clean-Room Apache-2.0** pure Go + MyGo `v1.0.0-beta.14` Native GPU (~30 MB RSS, zero Electron / WebView) |
| **Models &amp; Pricing** | Locked to ChatGPT Pro / Business Premium | **4-Tier BYOK Model Studio + Capability Catalog** — Realtime (Qwen Omni, Gemini Live, OpenAI `gpt-realtime-2.1`, Custom), L1 Decision (L0 Local / Gemini Decision 2 / Cloudflare Clef / OpenAI Decisions `gpt-6-luna` / TypeSafe Jev / Flash), L2 Grounding (`ParentTitle > Name` AX/UIA + SoM + VLM), L3 Planner + Independent STT/TTS &amp; CLI Bridges |
| **Default Permissions** | High-privilege desktop automation | **M1 Read-Only by Default** (zero OS write packages linked; explicit opt-in for M1.5 writes; **S01–S32** security matrix incl. `window_close` hard floor) |
| **Agent Interop** | Closed runtime | **MCP 2.0 (`stdio` + loopback HTTP/SSE)** with Observe-First guard, `<15ms` preemptive stop, LIFO `ActionJournal` undo &amp; SQLite WAL VFS |

---

## Product Screenshots

Every screenshot below is captured directly from Dive Makeup `v0.5.1` running natively on macOS 14 Sonoma (2× Retina CoreText SF Pro) and Windows 11 24H2 (Direct3D 11).

<table>
  <tr>
    <td width="50%" align="center">
      <img src="./docs/screenshots/en/macos-real-desktop.png" width="100%" alt="Dive Makeup floating LiveBar on real macOS 14 Sonoma desktop" />
      <br /><sub><strong>Real macOS 14 Sonoma (2× Retina)</strong> — Native menu bar + floating click-safe LiveBar</sub>
    </td>
    <td width="50%" align="center">
      <img src="./docs/screenshots/en/windows-real-desktop.png" width="100%" alt="Dive Makeup LiveBar and Onboarding on real Windows 11 24H2 desktop" />
      <br /><sub><strong>Real Windows 11 24H2 (D3D11)</strong> — Floating LiveBar + minimal-permission Onboarding</sub>
    </td>
  </tr>
  <tr>
    <td width="50%" align="center">
      <img src="./docs/screenshots/en/control-center-models.png" width="100%" alt="Dive Makeup Control Center Primary Model and Scene Profiles" />
      <br /><sub><strong>Master-Detail Model Studio (Required Primary)</strong> — Qwen3.8 Omni, Gemini 4 Live, OpenAI Realtime, Doubao-Seed-Realtime-1.0 &amp; Custom / Responses API</sub>
    </td>
    <td width="50%" align="center">
      <img src="./docs/screenshots/en/control-center-decision.png" width="100%" alt="Dive Makeup Control Center Role Routing for L1 Decision, L2 Grounding, and L3 Planner" />
      <br /><sub><strong>Role Routing (L1 / L2 / L3)</strong> — Independent routing for Decision, Visual Grounding, Deep Planner &amp; Voice</sub>
    </td>
  </tr>
  <tr>
    <td width="50%" align="center">
      <img src="./docs/screenshots/en/control-center-local-engine.png" width="100%" alt="Dive Makeup Built-in Local LLM Engine (llama-server + Qwen3-VL / Ollama)" />
      <br /><sub><strong>Built-in Local LLM Engine</strong> — Managed <code>llama-server</code> (Thin &amp; Bundled) + auto-detected Ollama / LM Studio</sub>
    </td>
    <td width="50%" align="center">
      <img src="./docs/screenshots/en/onboarding-practice.png" width="100%" alt="Dive Makeup Offline Sandbox Practice" />
      <br /><sub><strong>3 Built-in Offline Sandboxes</strong> — Try live circling &amp; verification immediately with zero API key</sub>
    </td>
  </tr>
  <tr>
    <td width="50%" align="center">
      <img src="./docs/screenshots/en/control-center-grounding.png" width="100%" alt="Dive Makeup API Keys Vault stored securely in OS Keychain" />
      <br /><sub><strong>API Keys Vault</strong> — Unified OS Keychain credential storage with per-provider connection probes</sub>
    </td>
    <td width="50%" align="center">
      <img src="./docs/screenshots/en/control-center-permissions.png" width="100%" alt="Dive Makeup Control Center Screen and Permissions with multi-display cards" />
      <br /><sub><strong>Screen &amp; Permissions</strong> — Explicit per-display authorization with visual display cards</sub>
    </td>
  </tr>
  <tr>
    <td width="50%" align="center">
      <img src="./docs/screenshots/en/isolated-approval.png" width="100%" alt="Dive Makeup M1.5 Isolated Approval Window with armed fresh pointer gesture" />
      <br /><sub><strong>M1.5 Isolated Approval Window</strong> — Separate OS process requiring read-to-bottom + 350ms armed click</sub>
    </td>
    <td width="50%" align="center">
      <img src="./docs/screenshots/en/replay-timeline.png" width="100%" alt="Dive Makeup Native GPU Replay Timeline" />
      <br /><sub><strong>Native GPU Replay Timeline</strong> — Sanitized step-by-step audit playback with overlay projection</sub>
    </td>
  </tr>
</table>

<details>
<summary><strong>More 2× Retina Screens (Onboarding Welcome &amp; Privacy Guardrails)</strong></summary>

<table>
  <tr>
    <td width="50%" align="center">
      <img src="./docs/screenshots/en/onboarding-welcome.png" width="100%" alt="Dive Makeup Onboarding Welcome Wizard" />
      <br /><sub><strong>Zero-Friction Onboarding</strong> — Read-only M1 tutor intro &amp; instant offline sandbox entry</sub>
    </td>
    <td width="50%" align="center">
      <img src="./docs/screenshots/en/control-center-privacy.png" width="100%" alt="Dive Makeup Privacy and Budget Guardrails" />
      <br /><sub><strong>Privacy &amp; Budget Guardrails</strong> — Password-manager auto-pause, Private Mode &amp; spend caps</sub>
    </td>
  </tr>
</table>

</details>

---

## What's New in v0.5.1

`v0.5.1` builds on the `v0.5.0` **Master-Detail Model Studio & Embedded Local LLM Engine** (Thin & Bundled distributions) with native **Doubao-Seed-Realtime-1.0**, full-chain **OpenAI `/v1/responses` (`store: false`)**, hardened macOS/Windows focus & audio reliability, and a 5-pillar pure-Go **Voice UX & Full-Duplex Engine**:

| Pillar | Capabilities Delivered in v0.5.0 – v0.5.1 |
| :--- | :--- |
| **Native Doubao Realtime & OpenAI Responses** | Added native **`Doubao-Seed-Realtime-1.0`** JSON V3 WebSocket primary provider with strict dual-key isolation (`openspeech.bytedance.com` vs Volcengine Ark), response-ID fencing & idle mute hints; added full-chain **OpenAI `/v1/responses`** (`"store": false` mandatory) across Custom Primary, L3 Planner, and `dive-runtime`. |
| **Pure-Go Voice UX & Full-Duplex Engine** | Unified `MicArbiter` / `MicLease` + production Hands-Free streaming, two-tier idle token protection (**60s soft sleep + 400ms Pre-roll ring** with monotonic `FrameSeq` & zero-duplicate wake, **10m hard idle disconnect**), decoder-read-driven `PlaybackReference` + opt-in experimental `CorrelatedEchoFilter`, capability-tiered 4-state `TurnJudge`, zero-free-text `SessionLedger` + `PoliteScheduler`, and offline zero-network `dive-launcher --replay-turns`. |
| **Master-Detail Studio & Built-in Local LLM** | Two-column Master-Detail Model Studio with required/optional role badges, cancellable per-role draft probes, collapsed 920×640-safe preset chips, embedded `llama-server` GGUF engine (Thin + Bundled packages), and 8-language UI + READMEs (`en`, `zh-CN`, `zh-TW`, `ja`, `ko`, `de`, `es`, `fr`). |
| **OS Focus, Audio & Diagnostic Hardening** | Broker post-approval bounded focus recovery wait (`<=400ms`), broker-authoritative `TargetPID` + fail-closed macOS/Windows `ActionFocusWindow` verification, WASAPI Bluetooth mic transient auto-recovery, LiveBar `WorkArea` dock persistence, Qwen `response.done` tool buffering, Gemini `inputTranscription`, whole-page vs cursor deictic resolution, and Gate-2d-compliant `SanitizedSupportReport` atomic `0600` export. |

<details>
<summary><strong>v0.4.1 – v0.4.2 Highlights (Glacier Silk UI, Safety S01–S32 &amp; Code Signing)</strong></summary>

`v0.5.1` refined the desktop experience on **MyGo `v1.0.0-beta.14`** with a redesigned **Primary / Role Routing / API Keys Vault** configuration workflow, Glacier Silk 2× Retina UI polish, and hardened safety &amp; signing guarantees (adversarial matrix **S01–S32**):

| Pillar | Capabilities Delivered in v0.4.1 – v0.4.2 |
| :--- | :--- |
| **Glacier Silk UI &amp; Simplified Model Studio** | Rebuilt **Models &amp; Keys** into three focused views (**Primary** with 4 one-click profiles, **Role Routing** for L1/L2/L3 &amp; Voice, and **API Keys Vault** backed by OS Keychain), paired with Fluent-inspired Glacier Silk surfaces and native CoreText/DirectWrite 2× typography. |
| **MyGo `beta.14` &amp; Interactive Controls** | Native `ui.ShortcutRecorder` in **Control Center → General** with atomic register-new-then-unregister-old rebinding, OS-reserved conflict blocking &amp; rollback, plus strictly opt-in **Check for Updates** in **About** (zero background network, SSRF-hardened official release API). |
| **Realtime Capability Catalog &amp; Harness** | Explicit modality/function-calling capability matrix (flagging GLM video-FC limitations &amp; verifying OpenAI `gpt-realtime-2.1` wire contracts), typed `RunPausedClarification` pauses, 3-turn unsubmitted planner refusal circuit breaker, interior-masked unchanged-screen advisory, and fail-closed `CheckpointState` resume. |
| **Defense-in-Depth Safety (S01–S32)** | Non-bypassable **`window_close` hard floor** (`Cmd+Q` / `Ctrl+Q` / `Alt+F4` / `Cmd+W` / `Ctrl+W` / `AXCloseButton` / 8-language close phrases), single trusted-boundary hotkey canonicalization (`primary+x`, `shift+enter`), pre-dispatch bounded `<=150ms` settle `VerifyTargetPatchStable` (never revives a drift mismatch), and bounded opt-in `<=24px` gentle mouse jitter dead-zone. |
| **Whiteboard Pointer &amp; AX Disambiguation** | New read-only **`AnnotPointer`** cursor-dart whiteboard primitive (with password-box exclusion &amp; epoch clearing) and privacy-redacted **`ParentTitle > Name`** AX/UIA disambiguation across macOS &amp; Windows. |
| **Open-Source Signing Transparency** | Published formal **[Code Signing Policy](docs/CODE_SIGNING_POLICY.md)** prepared for SignPath Foundation free OSS Windows signing (with macOS Developer ID signing &amp; Apple notarization live on every release). |

</details>

<details>
<summary><strong>v0.4.0 Foundation (5-Phase Architecture Highlights)</strong></summary>

- **4-Tier Model Studio &amp; Profiles**: 4 one-click profiles (`Offline Practice`, `Local Private`, `Balanced Hybrid`, `Flagship Cloud`), L0/L1/L2/L3 + independent STT/TTS routing, opt-in CLI Subscription Bridges ([ADR-0006](docs/adr/0006-cli-subscription-bridge-trust-boundary.md)), auto key-clear on `BaseURL` change.
- **Precision Perception &amp; Grounding**: Hybrid **AX/UIA → SoM → Numbered Nav → VLM** ([ADR-0005](docs/adr/0005-m15-optional-accessibility-boundaries.md)), 36-slot anti-overlap Set-of-Mark overlays, **Windows HDR SDR-White-Level LUT** calibration, and 6-clock latency telemetry.
- **Whiteboard DSL v2 &amp; `$0` GuideMode**: 60fps progressive vector ink strokes, `bbox` feedback + incremental `erase(ids)`, `$0` local GuideMode &amp; LocalWatcher, live barge-in steering, safe workflow templates, and LiveBar geometry dodge.
- **MCP 2.0 &amp; Formal Linux M4**: Observe-First Guard, `<15ms` preemptive stop, loopback HTTP/SSE MCP bridge, formal Linux Wayland/wlroots (8 transforms) + X11 support, `--doctor --json`, `--bench --json`, and 6-target `CGO_ENABLED=0` CI gates.

</details>

---

## How It Works

<p align="center">
  <img src="./docs/assets/readme/en/workflow.svg" width="100%" alt="Four-step safe visual tutoring and takeover workflow: Observe Privately, Guide Visually, Approve Writes, Takeover Anytime" />
</p>

- **Zero Self-Pollution**: Excludes its own floating LiveBar and annotation windows via native OS capture filters (`SCContentFilter` on macOS, `WDA_EXCLUDEFROMCAPTURE` on Windows, Portal/X11 exclusion on Linux) with region-mask fallback and automated self-pollution detection.
- **Privacy Hard Floors**: Automatically pauses or masks capture when password managers, OS authentication prompts, SecureInput fields, lock screens, or protected terminals take focus—plus explicit **Private Mode** locking capture to a single authorized app PID.
- **Built-In Offline Sandboxes &amp; Replay**: Practice visual annotations with zero API key or network access across 3 built-in mock workspaces, and inspect steps on a 100% native GPU Replay timeline.

---

## Downloads &amp; Platform Support

Download prebuilt installers from **[GitHub Releases](https://github.com/web-casa/divemakeup/releases)**.

| Platform | Architectures | Release Packages | Status |
| :--- | :--- | :--- | :--- |
| **macOS 14+** | `arm64`, `amd64` | `.dmg`, `.app.tar.gz` | **Full Native** — ScreenCaptureKit, CoreGraphics, AudioCapture, CGEventTap, optional AX grounding; Developer ID signing &amp; Apple notarization enabled on releases |
| **Windows 10/11** | `amd64`, `arm64` | `.msix`, `-portable.zip` | **Full Native** — DXGI Desktop Duplication, HDR LUT tone-mapping, `WDA` exclusion, `SendInput`, Win32 UIA grounding &amp; low-level input hooks (unsigned until [SignPath Foundation](docs/CODE_SIGNING_POLICY.md) approval) |
| **Linux (Wayland &amp; X11)** | `amd64`, `arm64` | `.deb`, `.rpm`, `.tar.gz` | **Formal M4 Support** — MyGo GTK4/Vulkan UI, XDG Desktop Portal / PipeWire + X11 capture, 8-transform wlroots geometry, `SO_PEERCRED` IPC, and MCP 2.0 |

---

## Fork: Hex voice input + Claude subscription (no API keys)

This fork adds **`dive-claude-bridge`**, a loopback-only sidecar that runs the whole tutor loop on a
Claude Pro/Max subscription with local speech recognition:

```
push-to-talk ─► Dive Makeup mic ─► bridge ─► hex transcribe      (local model, audio never leaves the machine)
transcript + screenshot ─────────► bridge ─► claude -p           (your subscription, your default model)
reply + dive-annotations ◄─────────────────┘  → text bubble + on-screen overlays
```

`./cmd/dive` is unchanged (still zero `os/exec`). It reaches the bridge through the existing Custom
provider and STT settings. Claude runs with **no tools, no MCP servers, plan mode, a scrubbed
environment and an empty read-only working directory**, so a malicious screen cannot make it act on
your machine. See [ADR-0007](docs/adr/0007-hex-claude-bridge.md).

**Linux screen capture (Wayland):** displays come from `wl_output`/`xdg-output`, numbered the same way as Settings. Pixels come from `wlr-screencopy` on niri, sway, Hyprland and river (no dialog, no files, about 20–70 ms), or from the xdg-desktop-portal Screenshot API on GNOME/KDE, which may ask once to allow screenshots. On a headless machine, grant it without the dialog: `gdbus call --session -d org.freedesktop.impl.portal.PermissionStore -o /org/freedesktop/impl/portal/PermissionStore -m org.freedesktop.impl.portal.PermissionStore.SetPermission screenshot true screenshot divemakeup "['yes']"`. Wayland can't hide Dive's own windows from a capture, so Dive blacks them out before upload (Degraded mode). The tutor runs on niri with Dive's windows floating or on another workspace; a tiled Dive window on the shared screen pauses uploads, and other compositors are not supported for the tutor yet. X11 sessions are not supported yet. See [ADR-0008](docs/adr/0008-linux-wayland-capture.md).

**Arch Linux:** `sudo pacman -U divemakeup-*.pkg.tar.zst` from the release (or build it with `VERSION=x.y.z ARCH=amd64 ./scripts/package_arch.sh`), then `systemctl --user enable --now dive-claude-bridge`.

**Requirements:** [Hex](https://hex.kitlangton.com) 3.5+ running with a model installed, and the
`claude` CLI signed in (`claude` → `/login` with your subscription).

```bash
go build -o ~/.local/bin/dive-claude-bridge ./cmd/dive-claude-bridge
cp packaging/linux/dive-claude-bridge.service ~/.config/systemd/user/
systemctl --user enable --now dive-claude-bridge     # or run: dive-claude-bridge
dive-claude-bridge -print-token                      # the token to paste below
```

In Dive Makeup → Settings:

| Setting | Value |
| --- | --- |
| Provider | **Custom** |
| Protocol | **Anthropic-compatible** |
| Base URL | `http://127.0.0.1:8765/v1` |
| Model | `claude-vision-default` (your Claude Code default; `default` also works), or `claude-sonnet` / `claude-opus` / `claude-haiku-vision` / any full model id |
| API key | output of `dive-claude-bridge -print-token` |
| Speech → STT | **Enabled**, OpenAI-compatible, base URL `http://127.0.0.1:8765/v1`, model `hex` |
| Speech → TTS | off (replies are text + overlays) |

The STT client reuses the Custom API key automatically, because both settings point at the same host.
Bridge flags: `-addr`, `-model` (force a model for every turn), `-claude` / `-hex` (binary paths),
`-timeout`, `-token-file`.

## Quick Start

### 1. Build &amp; Launch Locally

Requires **Go 1.27.5** (`GOTOOLCHAIN=local`). Always launch through `dive-launcher`, which orchestrates sibling binaries and defaults to read-only Tutor mode:

```bash
# Build all 7 sibling binaries
go build -o bin/ ./cmd/...

# Launch Dive Makeup (defaults to read-only M1 Tutor UI; follows OS language across 8 locales)
./bin/dive-launcher --lang en
```

#### Linux action mode (fork)

On Wayland compositors with the wlroots virtual input protocols (niri, sway, Hyprland, river), an
MCP client such as Claude Code can move the mouse, click and type after you approve each step
([ADR-0009](docs/adr/0009-linux-input.md)). The broker refuses to act until it can watch your own
keyboard and mouse, so you can take over at any time, and that needs read access to `/dev/input`:

```bash
sudo usermod -aG input "$USER"   # then log out and back in
./bin/dive-launcher --print-mcp-config   # add "--accept-execution-consent" to args once you have read ADR-0003
```

Pressing **Esc**, typing or clicking anywhere stops the agent immediately. GNOME and KDE do not
offer these protocols, so action mode stays off there.

### 2. Diagnostics, Benchmarks, Zero-Network Eval &amp; MCP Setup

```bash
# Strictly read-only health check (zero network, zero secrets printed; supports --json)
./bin/dive-launcher --doctor --json

# Run built-in local micro-benchmarks (DSL parse p95, canvas error, stall rate)
./bin/dive-launcher --bench --json

# Run deterministic offline evaluation suite (3 sandboxes + DSL parser + L0 Decision rules)
./bin/dive-launcher --eval

# Print ready-to-paste Claude Desktop / Cursor / Codex MCP stdio config JSON
./bin/dive-launcher --print-mcp-config
```

<details>
<summary><strong>Developer Gates, License Audit &amp; Reproducible Local Packaging Commands</strong></summary>

```bash
# Full CI verification suite (Zero-MyGo gate, ADR-0002/0004/0005/0006 allowlists, AST Gates 2b–2e,
# 7 binaries x 6 targets CGO_ENABLED=0 cross-compile, unit tests, CGO_ENABLED=1 -race, go vet)
./scripts/check_gates.sh

# Audit all third-party Go module licenses (enforces permissive MIT/BSD/ISC/Apache-2.0 only)
./scripts/check_third_party_licenses.sh

# Build reproducible installers locally
VERSION=0.5.1 ARCH=arm64 ./scripts/package_macos.sh
VERSION=0.5.1 ARCH=amd64 ./scripts/package_windows.sh
VERSION=0.5.1 ARCH=amd64 ./scripts/package_linux.sh
```

</details>

---

## Architecture &amp; Isolation

Dive Makeup strictly separates its MyGo GPU interface from a **Zero-MyGo pure-Go core** (`CGO_ENABLED=0` across all 6 targets: `darwin/arm64`, `darwin/amd64`, `windows/amd64`, `windows/arm64`, `linux/amd64`, `linux/arm64`). Even if the UI were ever swapped or compromised, write privileges remain fenced behind OS-verified, HMAC-authenticated IPC and an isolated approval process.

<p align="center">
  <img src="./docs/assets/readme/en/architecture.svg" width="100%" alt="Dive Makeup multi-process defense-in-depth isolation architecture across dive-launcher, read-only dive UI, M1.5 SafetyBroker plane, and M2/M3 harness" />
</p>

| Binary | Responsibility | Hard Isolation Gate |
| :--- | :--- | :--- |
| `cmd/dive-launcher` | Unified `.app` / MSIX / Linux entry point, mode orchestrator, `--mcp-stdio`, `--print-mcp-config`, `--doctor`, `--bench`, `--eval` | Zero-MyGo (Gate 1), zero Broker/Executor/Store/SQLite (Gate 2e) |
| `cmd/dive` | Native GPU Read-Only Tutor UI, Onboarding, 4-Tier Control Center, LiveBar Mode Switch, Whiteboard Overlay, Native Replay | ADR-0002/0004 allowlist, AST Gates 2b–2d + `uiclient-readonly`, zero write/store/direct-IPC |
| `cmd/dive-broker` | Sole login-session `SafetyBroker`, OS-peer + HMAC-SHA256 AF_UNIX IPC server, OS executor, `ActionJournal` undo, single-writer SQLite WAL | Zero-MyGo (Gate 1), fail-closed takeover monitor &amp; target verification, inherited stdin pipe bootstrap |
| `cmd/dive-approval` | Minimal persistent isolated interactive approval window (read-to-bottom + 350ms armed fresh pointer gesture only; keyboard activation blocked) | Zero DSL/UI/`uiclient`/launcher/Broker/Executor/Store (Gate 3) |
| `cmd/dive-supervisor` | Broker watchdog &amp; crash-recovery `InputLedger` key/button releaser (outside Windows Job Object) | Zero-MyGo (Gate 1) |
| `cmd/dive-runtime` | Dual-engine proposer (Realtime Tutor + Classic OpenAI/Anthropic-compat planner with L0–L3 Decision, AX/SoM grounding &amp; verifier) | Zero-MyGo (Gate 1), zero Broker/Executor/Store (Gate 2e) |
| `cmd/dive-mcp` | Official Go MCP SDK (`stdio` + loopback HTTP/SSE) server with Observe-First guard and `<15ms` preemptive stop | Zero-MyGo (Gate 1), zero Broker/Executor/Store (Gate 2e), stdout JSON-RPC only |

---

## QA, Fuzzing &amp; Real-OS E2E

Dive Makeup combines Go native fuzzing, golden protocol contract fixtures (`tests/fixtures/protocol_fixtures.jsonl`), **S01–S32** adversarial security tests, deterministic visual regression manifests, and real-OS desktop verification:

```bash
# Run Go native fuzzing across 6 core packages (dsl, ipc, domain, privacy, realtime/{qwen,gemini}, store)
make fuzz FUZZ_TIME=10s

# Run micro-benchmarks (DSL parser, HMAC IPC framing, coordinate transforms, 1080p self-pollution scans)
make bench

# Run offline visual test suite with fail-closed anti-omission manifest check (78/78 expected cases)
make visual-offline
```

For real-OS desktop verification (`pywinauto` UIA + click-through + broker force-kill recovery on Windows 11, `CGWindow`/`AXUIElement` + privacy adversarial checks on macOS, Ubuntu X11/Wayland tests, and independent `@midscene/computer` black-box AI UX exploration), see **[`qa/README.md`](qa/README.md)**.

---

## Design Records &amp; Compliance

Dive Makeup is a **100% Clean-Room** Apache-2.0 implementation with zero AGPL, GPL, unlicensed, or proprietary code or assets.

- [Glacier Ceramic &amp; Liquid Glass Design Specification](docs/DESIGN.md)
- [Product Roadmap (`v0.2.5` – `v0.4.0`)](docs/ROADMAP.md)
- [ADR-0001: Architecture Baseline](docs/adr/0001-architecture-baseline.md)
- [ADR-0002: M1 Read-Only Boundaries](docs/adr/0002-m1-readonly-boundaries.md)
- [ADR-0003: M1.5 Controlled Execution &amp; SafetyBroker](docs/adr/0003-m15-controlled-execution.md)
- [ADR-0004: Unified Multi-Process Launcher &amp; Read-Only RoleUI IPC](docs/adr/0004-unified-launcher-roleui-ipc.md)
- [ADR-0005: M1.5 Optional Accessibility Grounding Boundaries](docs/adr/0005-m15-optional-accessibility-boundaries.md)
- [ADR-0006: Opt-In CLI Subscription Bridge Trust Boundary](docs/adr/0006-cli-subscription-bridge-trust-boundary.md)
- [ADR-0007: Hex + Claude CLI Bridge](docs/adr/0007-hex-claude-bridge.md)
- [ADR-0008: Linux Wayland Screen Capture](docs/adr/0008-linux-wayland-capture.md)
- [ADR-0009: Linux Wayland Input Executor &amp; evdev Takeover Watcher](docs/adr/0009-linux-input.md)
- [Clean-Room Provenance &amp; Compliance](docs/CLEANROOM.md)
- [Code Signing Policy (Apple Notary &amp; SignPath Foundation)](docs/CODE_SIGNING_POLICY.md)
- [Microsoft Store 7.20 Disclosure Draft](docs/compliance/ms-store-7.20-draft.md)
- [Apache-2.0 License](LICENSE)

> **Trademark &amp; Independence Notice**: *Skydive* and *ChatGPT* are products/trademarks of OpenAI. **Dive Makeup** is an independent, clean-room Apache-2.0 open-source Skydive alternative and is not affiliated with, sponsored by, or endorsed by OpenAI.
