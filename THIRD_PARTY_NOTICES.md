# Third-Party Open-Source Notices

Dive Makeup is licensed under the **Apache License, Version 2.0** (see `LICENSE`).
Binary distributions of Dive Makeup incorporate the following permissive open-source Go modules (declared in `go.mod`):

- **`github.com/egoist/mygo` (`v1.0.0-beta.13`)** — MIT License  
  Native cross-platform GPU UI framework (includes upstream Metal/D3D11/Vulkan rendering shaders and runtime bindings).
- **`github.com/ebitengine/purego` (`v0.11.1`)** — Apache License 2.0  
  Pure-Go dynamic library binding helper for zero-CGO platform APIs.
- **`github.com/coder/websocket` (`v1.8.16`)** — ISC License  
  Minimal WebSocket implementation for Go.
- **`github.com/modelcontextprotocol/go-sdk` (`v1.9.1`)** — MIT License  
  Official Model Context Protocol (MCP) Go SDK.
- **`modernc.org/sqlite` (`v1.64.0`)** — BSD-3-Clause License (and embedded SQLite Public Domain engine)  
  Pure-Go SQLite database driver (linked strictly inside `dive-broker`, never in read-only `dive`).
- **`github.com/godbus/dbus/v5` (`v5.2.2`)** — BSD-2-Clause License  
  Pure-Go D-Bus client, used only by the Linux xdg-desktop-portal screenshot fallback.
- **`golang.org/x/sys` (`v0.50.0`)** and **`golang.org/x/*`** — BSD-3-Clause License  
  Go supplementary operating-system and runtime libraries.

All module licenses and full copyright notices remain intact in the Go module sources at their pinned versions in `go.mod` / `go.sum`.
