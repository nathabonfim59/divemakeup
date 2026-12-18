//go:build linux

package observe

import (
	"context"
	"errors"
	"fmt"
	"image"
	"image/draw"
	_ "image/jpeg" // portal backends may return JPEG
	_ "image/png"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"

	"github.com/godbus/dbus/v5"
)

// Fallback capture through org.freedesktop.portal.Screenshot (GNOME, KDE and other compositors
// without zwlr_screencopy). The portal may show a one-time "Allow screenshots?" dialog; the grant is
// stored per app ID in the portal permission store.

var (
	errPortalDenied      = errors.New("observe: screenshot portal request was denied or cancelled")
	errPortalUnavailable = errors.New("observe: xdg-desktop-portal Screenshot is unavailable")
	portalTokenSeq       atomic.Uint64
)

const (
	portalBusName   = "org.freedesktop.portal.Desktop"
	portalObject    = "/org/freedesktop/portal/desktop"
	portalShotIface = "org.freedesktop.portal.Screenshot"
	portalReqIface  = "org.freedesktop.portal.Request"
)

// sessionBusAddress never triggers godbus's dbus-launch autolaunch: it only uses an existing bus.
func sessionBusAddress() (string, error) {
	if a := strings.TrimSpace(os.Getenv("DBUS_SESSION_BUS_ADDRESS")); a != "" {
		return a, nil
	}
	if rt := strings.TrimSpace(os.Getenv("XDG_RUNTIME_DIR")); rt != "" {
		p := filepath.Join(rt, "bus")
		if fi, err := os.Stat(p); err == nil && fi.Mode()&os.ModeSocket != 0 {
			return "unix:path=" + p, nil
		}
	}
	return "", fmt.Errorf("%w: no session bus", errPortalUnavailable)
}

// portalRequestPath predicts the Request object path so the Response match is armed before the call.
func portalRequestPath(uniqueName, token string) dbus.ObjectPath {
	sender := strings.ReplaceAll(strings.TrimPrefix(uniqueName, ":"), ".", "_")
	return dbus.ObjectPath("/org/freedesktop/portal/desktop/request/" + sender + "/" + token)
}

// portalScreenshot asks the portal for a non-interactive screenshot of the whole desktop.
func portalScreenshot(ctx context.Context) (image.Image, error) {
	addr, err := sessionBusAddress()
	if err != nil {
		return nil, err
	}
	conn, err := dbus.Connect(addr, dbus.WithContext(ctx))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errPortalUnavailable, err)
	}
	defer conn.Close()

	token := fmt.Sprintf("dive_%d_%d", os.Getpid(), portalTokenSeq.Add(1))
	reqPath := portalRequestPath(conn.Names()[0], token)
	if err := conn.AddMatchSignalContext(ctx,
		dbus.WithMatchObjectPath(reqPath),
		dbus.WithMatchInterface(portalReqIface),
		dbus.WithMatchMember("Response"),
	); err != nil {
		return nil, fmt.Errorf("%w: %v", errPortalUnavailable, err)
	}
	signals := make(chan *dbus.Signal, 4)
	conn.Signal(signals)

	var handle dbus.ObjectPath
	call := conn.Object(portalBusName, portalObject).CallWithContext(ctx, portalShotIface+".Screenshot", 0, "",
		map[string]dbus.Variant{
			"handle_token": dbus.MakeVariant(token),
			"interactive":  dbus.MakeVariant(false),
		})
	if call.Err != nil {
		if ctx.Err() != nil {
			return nil, portalTimeoutError(ctx)
		}
		return nil, fmt.Errorf("%w: %v", errPortalUnavailable, call.Err)
	}
	if err := call.Store(&handle); err != nil {
		return nil, fmt.Errorf("%w: %v", errPortalUnavailable, err)
	}
	if handle != reqPath { // pre-0.9 portals: re-arm on the returned path
		if err := conn.AddMatchSignalContext(ctx, dbus.WithMatchObjectPath(handle), dbus.WithMatchInterface(portalReqIface), dbus.WithMatchMember("Response")); err != nil {
			return nil, err
		}
	}

	for {
		select {
		case <-ctx.Done():
			// Close the request so the portal dismisses any pending dialog for it.
			_ = conn.Object(portalBusName, handle).Call(portalReqIface+".Close", dbus.FlagNoReplyExpected).Err
			return nil, portalTimeoutError(ctx)
		case sig, ok := <-signals:
			if !ok {
				return nil, fmt.Errorf("%w: session bus closed", errPortalUnavailable)
			}
			if sig == nil || sig.Path != handle || sig.Name != portalReqIface+".Response" || len(sig.Body) < 2 {
				continue
			}
			code, _ := sig.Body[0].(uint32)
			results, _ := sig.Body[1].(map[string]dbus.Variant)
			if code != 0 {
				return nil, errPortalDenied
			}
			uriV, ok := results["uri"]
			if !ok {
				return nil, fmt.Errorf("%w: response without uri", errPortalUnavailable)
			}
			uri, _ := uriV.Value().(string)
			return readAndRemovePortalFile(uri)
		}
	}
}

func portalTimeoutError(ctx context.Context) error {
	return fmt.Errorf("%w: xdg-desktop-portal did not answer (a permission dialog may be waiting; approve it once, "+
		"or grant it headlessly with: gdbus call --session -d org.freedesktop.impl.portal.PermissionStore "+
		"-o /org/freedesktop/impl/portal/PermissionStore -m org.freedesktop.impl.portal.PermissionStore.SetPermission "+
		"screenshot true screenshot %s \"['yes']\"): %v", ErrCaptureTimeout, quoteAppID(currentPortalAppID()), ctx.Err())
}

func quoteAppID(id string) string {
	if id == "" {
		return "''"
	}
	return id
}

// readAndRemovePortalFile decodes the screenshot the portal wrote for this request and deletes it, so
// captures never accumulate in the user's Pictures folder.
func readAndRemovePortalFile(uri string) (image.Image, error) {
	u, err := url.Parse(uri)
	if err != nil || u.Scheme != "file" || u.Path == "" {
		return nil, fmt.Errorf("%w: unexpected uri %q", errPortalUnavailable, uri)
	}
	f, err := os.Open(u.Path)
	if err != nil {
		return nil, err
	}
	img, _, decErr := image.Decode(f)
	_ = f.Close()
	if fi, err := os.Lstat(u.Path); err == nil && fi.Mode().IsRegular() {
		_ = os.Remove(u.Path)
	}
	if decErr != nil {
		return nil, fmt.Errorf("observe: decode portal screenshot: %w", decErr)
	}
	return img, nil
}

// currentPortalAppID mirrors how xdg-desktop-portal names host apps: the application ID in the
// systemd scope ("app-<launcher>-<appid>-<pid>.scope" / "app-<appid>@<rand>.service"), else "".
func currentPortalAppID() string {
	raw, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return ""
	}
	return appIDFromCgroup(string(raw))
}

func appIDFromCgroup(cgroup string) string {
	for _, line := range strings.Split(cgroup, "\n") {
		_, path, ok := strings.Cut(line, "::")
		if !ok {
			continue
		}
		unit := path[strings.LastIndexByte(path, '/')+1:]
		var stem string
		switch {
		case strings.HasSuffix(unit, ".scope"):
			stem = strings.TrimSuffix(unit, ".scope")
			// Drop the trailing "-<pid>" or "@<random>".
			if i := strings.LastIndexAny(stem, "-@"); i > 0 {
				stem = stem[:i]
			}
		case strings.HasSuffix(unit, ".service"):
			stem = strings.TrimSuffix(unit, ".service")
			if i := strings.LastIndexByte(stem, '@'); i > 0 {
				stem = stem[:i]
			}
		default:
			continue
		}
		rest, ok := strings.CutPrefix(stem, "app-")
		if !ok || rest == "" {
			continue
		}
		// app-<launcher>-<appid>: the launcher prefix ("niri", "gnome", "flatpak", ...) has no dots
		// or dashes; an application ID is everything after it.
		if i := strings.IndexByte(rest, '-'); i > 0 {
			return unescapeSystemdUnit(rest[i+1:])
		}
		return unescapeSystemdUnit(rest)
	}
	return ""
}

// unescapeSystemdUnit reverses systemd's \xNN escaping (e.g. "\x2d" for '-').
func unescapeSystemdUnit(s string) string {
	if !strings.Contains(s, `\x`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) && s[i+1] == 'x' {
			var v byte
			if _, err := fmt.Sscanf(s[i+2:i+4], "%02x", &v); err == nil {
				b.WriteByte(v)
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// cropPortalScreenshot splits a whole-desktop portal screenshot into per-output images using the
// logical layout. niri and GNOME render the union of all outputs at one uniform scale; when the
// image instead matches a single output's size, only that output is returned.
func cropPortalScreenshot(img image.Image, outputs []*waylandOutput) (map[int]*image.RGBA, error) {
	if len(outputs) == 0 {
		return nil, errors.New("observe: no outputs to map the portal screenshot onto")
	}
	b := img.Bounds()
	iw, ih := float64(b.Dx()), float64(b.Dy())
	if iw <= 0 || ih <= 0 {
		return nil, errors.New("observe: empty portal screenshot")
	}
	minX, minY := math.Inf(1), math.Inf(1)
	maxX, maxY := math.Inf(-1), math.Inf(-1)
	for _, o := range outputs {
		r := o.logicalRect()
		minX, minY = math.Min(minX, r.X), math.Min(minY, r.Y)
		maxX, maxY = math.Max(maxX, r.X+r.Width), math.Max(maxY, r.Y+r.Height)
	}
	bw, bh := maxX-minX, maxY-minY
	out := map[int]*image.RGBA{}
	if bw > 0 && bh > 0 {
		s := iw / bw
		if math.Abs(ih-bh*s) <= math.Max(2, ih*0.01) {
			for _, o := range outputs {
				r := o.logicalRect()
				rect := image.Rect(
					b.Min.X+int(math.Round((r.X-minX)*s)), b.Min.Y+int(math.Round((r.Y-minY)*s)),
					b.Min.X+int(math.Round((r.X-minX+r.Width)*s)), b.Min.Y+int(math.Round((r.Y-minY+r.Height)*s)),
				).Intersect(b)
				if rect.Empty() {
					continue
				}
				dst := image.NewRGBA(image.Rect(0, 0, rect.Dx(), rect.Dy()))
				draw.Draw(dst, dst.Bounds(), img, rect.Min, draw.Src)
				out[o.Index] = dst
			}
			if len(out) > 0 {
				return out, nil
			}
		}
	}
	// Single-output screenshot: match by physical or logical size.
	var match *waylandOutput
	for _, o := range outputs {
		w, h := o.orientedMode()
		r := o.logicalRect()
		if (int(w) == b.Dx() && int(h) == b.Dy()) || (int(r.Width) == b.Dx() && int(r.Height) == b.Dy()) {
			if match != nil {
				return nil, errors.New("observe: portal screenshot matches several outputs; cannot tell which one it shows")
			}
			match = o
		}
	}
	if match == nil && len(outputs) == 1 {
		match = outputs[0]
	}
	if match == nil {
		return nil, fmt.Errorf("observe: portal screenshot %dx%d does not match the output layout", b.Dx(), b.Dy())
	}
	dst := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(dst, dst.Bounds(), img, b.Min, draw.Src)
	out[match.Index] = dst
	return out, nil
}
