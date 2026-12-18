# ADR-0007: Hex + Claude Subscription Loopback Bridge (`cmd/dive-claude-bridge`)

- **Status**: Accepted (fork `hex-claude-bridge`)
- **Context**: Run Dive Makeup's voice tutor on nothing but a Claude Pro/Max subscription and
  local speech recognition, with no API keys:
  - speech → text through [Hex](https://hex.kitlangton.com)'s local model (`hex transcribe`),
  - screenshot + transcript → guidance through the official `claude` CLI (`claude -p`),
  - guidance → text bubble and `dive-annotations` overlays, exactly as with any Custom provider.
- **Constraint**: `./cmd/dive` must never import `os/exec` (ADR-0006, Gate2-NoExec), and pure-core
  packages must not either (Gate 2c). Both Hex and Claude are only reachable through their CLIs.

## Decision

1. **Separate loopback sidecar, zero changes to the UI binary.** `cmd/dive-claude-bridge` serves two
   small HTTP surfaces on `127.0.0.1` that Dive Makeup already speaks:
   - `POST /v1/messages`: the Anthropic Messages subset the Custom provider sends (`anthropic_compat`);
   - `POST /v1/audio/transcriptions`: the OpenAI transcription subset the standalone STT client sends.
   `./cmd/dive` keeps talking plain loopback HTTP (already allowed by `VerifyCustomHTTPEndpoint`), so
   every gate holds unchanged. A new **Gate2f** enforces that the bridge links no Dive Makeup
   `internal/` package and that `cmd/dive`, `cmd/dive-launcher` and `cmd/dive-runtime` never link it.

2. **Claude invocation keeps ADR-0006's lock, and the user's own defaults.**
   `claude -p --tools "" --permission-mode plan --strict-mcp-config --disable-slash-commands
   --no-session-persistence --input-format stream-json --output-format stream-json --verbose
   --system-prompt <Dive tutor prompt>`.
   - No `--model` unless one is named (the Custom model field, or `-model`). `default` or an empty value
     means the user's Claude Code default model, effort and settings apply.
   - `--help` is probed at startup for every lock flag; a missing flag fails closed.
   - The stream's `system/init` event must report **zero tools and zero MCP servers**, or the child is
     killed and the turn fails (closed): screen content is untrusted and may carry prompt injection.
   - The screenshot travels inline as a base64 image block on stdin; nothing is written to disk.
   - `claude -p` is stateless, so earlier turns (sent by the Custom provider, at most 6) are folded
     into a short text preamble of the single user message.
   - Child env passes through `MinimalChildEnv` (all `ANTHROPIC_*`, `*_API_KEY`, `*_TOKEN`, …
     removed), so the call always bills the signed-in subscription and never a stray API key. The
     working directory is an empty `0500` temp dir.

3. **Hex transcription.** The uploaded WAV is written to a private `0700` temp dir and handed to
   `hex transcribe --json [--language xx]`, which uses Hex's selected local model and neither pastes,
   saves to History nor runs Output processing. Exit code 4 / `no-speech` returns an empty
   transcript rather than an error.

4. **Access control.** Listen address must be loopback. Requests need the persistent bridge token
   (`x-api-key` or `Authorization: Bearer`, constant-time compare; stored `0600` under
   `<UserConfigDir>/DiveMakeup/state/claude-bridge/token`). Requests with a non-loopback `Host`
   (DNS rebinding) or with `Origin` / `Sec-Fetch-Site` (browsers) are rejected. The token goes into
   Dive Makeup's Custom API key slot; the STT client reuses it automatically because the STT host
   equals the Custom host (existing same-host key fallback).

## Consequences

- Fully subscription-backed, key-less voice tutoring; audio never leaves the machine.
- No spoken replies by default (a subscription has no TTS); replies render as text + overlays.
  Any OpenAI-compatible TTS can still be configured separately.
- Latency is one `claude -p` cold start per turn (~2–6 s with a screenshot, depending on the model).
- Cost display reads $0: the bridge is a loopback endpoint and usage counts against the subscription.
