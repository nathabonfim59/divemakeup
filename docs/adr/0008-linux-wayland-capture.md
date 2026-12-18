# ADR-0008: Linux Wayland Screen Capture (screencopy first, xdg-desktop-portal fallback)

- **Status**: Accepted (fork)
- **Context**: Upstream's Linux observer was a stub (`ErrUnsupportedPlatform`), so Linux sessions could
  never send a screenshot to the tutor. The backend must stay read-only (Gate 2b), work unattended
  after setup, and match the display IDs the UI gets from MyGo (`Screen.Displays()` index order).

## Decision

1. **Displays from Wayland, like GDK.** A minimal pure-Go Wayland client (`linux_wayland.go`) binds
   every `wl_output` in registry order plus `zxdg_output_v1` for logical position/size. Display IDs
   are that index (`"0"`, `"1"`, …), the same order and logical geometry GDK, and therefore MyGo, use,
   so a display pinned in Settings is the display captured. Frames are delivered already rotated, so
   `PhysicalBounds` use the displayed orientation and `RotationDegrees` is 0.

2. **Pixels from `zwlr_screencopy_v1`** (niri, sway, Hyprland, river, …). One anonymous `wl_shm`
   buffer per output (a deleted temp file in `$XDG_RUNTIME_DIR`, its fd passed over the socket),
   cursor never drawn, y-invert and `wl_output.transform` applied. This needs no permission dialog
   and writes no files, and it does not touch the clipboard. It takes about 20–70 ms per capture.

3. **Fallback: `org.freedesktop.portal.Screenshot`** (GNOME, KDE). Non-interactive request; the
   whole-desktop image is cropped onto outputs from the logical layout (uniform scale = image width ÷
   layout width), or matched to a single output by size. The portal's file is deleted after decoding.
   The session bus is reached only through `DBUS_SESSION_BUS_ADDRESS` / `$XDG_RUNTIME_DIR/bus`, never
   dbus-launch autolaunch. On timeout the request is closed and the error names the exact
   `PermissionStore.SetPermission` command for the app ID derived from the caller's systemd scope,
   which is how headless machines grant access without clicking the dialog. The observer's capture
   budget is 6 s on Linux (backend hint) so the portal round trip fits; other OSes keep 1.5 s.

4. **Focus on niri.** `NIRI_SOCKET` IPC (`FocusedWindow`, `FocusedOutput`) supplies the active window
   (app ID, title, PID, `/proc` start time) for the privacy pipeline's sensitive-app blocking and
   follow-active display selection. Other compositors expose no focus information to clients, so
   the active window is empty there.

5. **No own-window exclusion.** Wayland offers clients no capture exclusion, so frames report
   `ExclusionUnknown`; the existing own-window masking and marker scan remain responsible.

## Why not the portal first on niri
niri implements the GNOME Screenshot API behind the portal, but if one D-Bus screenshot cannot finish
(session locked, or `screenshot-path` directory missing) niri never answers it, and because answers go
to callers in order, every later caller is then served one frame late until niri restarts. Screencopy
avoids that path entirely. niri's `screenshot-screen` IPC action was also rejected because it
overwrites the clipboard.

## Verification
- Unit tests: wire encoding, pixel formats and y-invert, all rotations, portal cropping, app-ID parsing,
  `/proc` parsing, niri replies, display geometry.
- Live (opt-in `DIVE_LIVE_WAYLAND=1` / `DIVE_LIVE_PORTAL=1`): niri 26.04 on hardware (full Observer to
  JPEG in ~65 ms), and headless sway in a container with two outputs at scales 1 and 2. Both screencopy
  and the portal path (xdg-desktop-portal 1.22 + wlr) put each output's distinct color in the right crop.
