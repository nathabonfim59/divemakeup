//go:build linux

package observe

import (
	"context"

	"github.com/web-casa/divemakeup/internal/platform/observe/wlwire"
)

// Read-only capture uses the shared wire client only to list outputs (wl_output + zxdg_output_v1)
// and copy their pixels with zwlr_screencopy_v1. It never creates surfaces, never takes input or
// focus, and never touches the clipboard.

var (
	errWaylandUnavailable = wlwire.ErrUnavailable
	errWaylandProtocol    = wlwire.ErrProtocol
)

const wlDisplayID = wlwire.DisplayID

type (
	wlConn    = wlwire.Conn
	wlArgs    = wlwire.Args
	wlMessage = wlwire.Message
)

func dialWayland(ctx context.Context) (*wlConn, error) { return wlwire.Dial(ctx) }
