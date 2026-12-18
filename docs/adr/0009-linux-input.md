# ADR-0009: Linux Wayland Input Executor and evdev Takeover Watcher

- **Status**: Accepted (fork)
- **Context**: Upstream's Linux executor was a stub that rejected every action, and the takeover
  watcher (the fail-closed precondition for any real write, ADR-0003) only existed for macOS and
  Windows. So on Linux the broker never left fail-closed mode and the agent could only explain.
  The Linux backend must keep the same guarantees: writes only from `dive-broker` after approval,
  every physical keystroke or click by the user revokes automation, and the read-only planes
  (`observe`, `privacy`, `cmd/dive`) gain no injection code.

## Decision

1. **Input through Wayland virtual devices, from the broker only** (`internal/executor/linux_executor.go`).
   The executor reuses the pure-Go Wayland wire client from ADR-0008 (now `observe/wlwire`, which
   only frames messages) and binds `zwlr_virtual_pointer_manager_v1` and
   `zwp_virtual_keyboard_manager_v1` (niri, sway, Hyprland, river, other wlroots compositors).
   No uinput, no root, no daemon, no X11.
   - *Pointer*: with manager v2, one virtual pointer per output (`create_virtual_pointer_with_output`)
     and `motion_absolute` in that output's logical pixels, so targets use the same desktop
     logical coordinates the observer reports. With v1, one pointer mapped over the layout bounding
     box. Points outside every output are rejected, never clamped. Moves glide along
     `InterpolatePath` from the last point Dive set.
   - *Keyboard*: Dive uploads its own XKB keymap (memfd, sealed). Its first 72 keycodes are a fixed
     layout (modifiers, editing keys, arrows, F1–F12, a–z, 0–9) that never changes, so
     `dive-supervisor` can release a stuck key from another process with no shared state. Text is
     typed by giving each other character its own keycode with a Unicode keysym, splitting into more
     keymaps if a text needs more than ~180 distinct characters, always typed in order. This does
     not depend on the user's layout and needs no input method. Control characters are rejected.
   - *Scroll*: `axis_discrete` wheel steps; positive `DeltaY` scrolls up and positive `DeltaX`
     right, as on Windows.
   - *focus_window*: niri IPC `FocusWindow` by id, after checking the window's PID against the
     approved target, then confirmed through `FocusedWindow`. Other compositors return
     unsupported for this one action.
   - Each action runs under a deadline (≤2 min) and ends with a compositor roundtrip, so a protocol
     error is reported as failed instead of submitted.

2. **Takeover from the kernel's evdev devices** (`internal/platform/takeover/linux_watcher.go`).
   Synthetic input from step 1 lives inside the compositor and never reaches `/dev/input`, so every
   evdev event is the user's own hand. The watcher opens every keyboard and pointing device
   read-only (never `EVIOCGRAB`; the user's input is untouched), reduces events to Escape / key /
   click / motion / wheel without keeping key codes, rescans for hotplug every 2 s and sends a
   heartbeat every 200 ms. Devices are classified from udev's `ID_INPUT_*` properties, falling back
   to sysfs capability bitmaps; switches, accelerometers and power buttons are ignored. uinput
   devices (ydotool, snippet expanders) still trigger takeover but do not count toward health:
   the monitor is healthy only with at least one physical keyboard **and** one physical pointing
   device readable. Reading `/dev/input/event*` requires the `input` group; without it the watcher
   reports a fault naming the fix and the broker stays fail-closed.

3. **Clicks with no position during approval.** evdev cannot tell where a click lands on Wayland,
   so the "click inside the approval window is not a takeover" rule cannot be checked. Linux clicks
   are marked position-unknown and are let through only while an approval is pending. Nothing runs
   until the approval completes, Escape, keys and the wheel stay armed throughout, and every click
   outside an approval still revokes immediately.

4. **Read-only planes stay clean.** Gate 2b now also forbids `zwlr_virtual_pointer_manager_v1`,
   `zwlr_virtual_pointer_v1`, `zwp_virtual_keyboard_manager_v1`, `zwp_virtual_keyboard_v1`,
   `FocusWindow` and `EVIOCGRAB` in `observe` and `privacy`, with self-tests. The observer gains a
   read-only `LookupWindow` (niri `Windows`) so the broker can verify `focus_window` targets.

## Consequences

- Action mode works on wlroots-family compositors and niri. GNOME and KDE do not expose the
  virtual input protocols; there the broker reports `ErrWaylandInputUnavailable` and stays
  read-only (a RemoteDesktop-portal backend would be a separate decision).
- Joining the `input` group lets the user's processes read all keyboards. Dive only reads while
  the broker runs, and only to detect takeover. This is the same trust Wayland compositors and
  tools like ydotool or keyd already need, and it is opt-in for controlled execution only.
- Tested with a fake compositor in unit tests, in a headless sway with `wev` (pointer position,
  buttons, Unicode text, Ctrl modifier, wheel), against live niri (virtual devices accepted
  without injecting), and on live evdev devices (read-only).
