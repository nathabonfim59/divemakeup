//go:build linux

package observe

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/web-casa/divemakeup/internal/domain"
)

// niri's IPC socket (NIRI_SOCKET) answers one JSON request per line. Only read-only queries are used.

var errNiriUnavailable = errors.New("observe: niri IPC unavailable")

type niriWindow struct {
	ID          uint64            `json:"id"`
	Title       string            `json:"title"`
	AppID       string            `json:"app_id"`
	PID         int               `json:"pid"`
	Focused     bool              `json:"is_focused"`
	Floating    bool              `json:"is_floating"`
	WorkspaceID *uint64           `json:"workspace_id"`
	Layout      *niriWindowLayout `json:"layout"`
}

type niriWindowLayout struct {
	TileSize [2]float64 `json:"tile_size"`
	// TilePosInWorkspaceView is the tile's position relative to its output, in logical pixels.
	// niri only reports it for floating windows; tiled ones are null.
	TilePosInWorkspaceView *[2]float64 `json:"tile_pos_in_workspace_view"`
}

type niriWorkspace struct {
	ID       uint64  `json:"id"`
	Output   *string `json:"output"`
	IsActive bool    `json:"is_active"`
}

func niriWindows(ctx context.Context) ([]niriWindow, error) {
	var ws []niriWindow
	err := niriRequest(ctx, "Windows", &ws)
	return ws, err
}

func niriWorkspaces(ctx context.Context) ([]niriWorkspace, error) {
	var ws []niriWorkspace
	err := niriRequest(ctx, "Workspaces", &ws)
	return ws, err
}

// niriOwnWindowPlacement is where one of the app's own toplevel windows is shown.
type niriOwnWindowPlacement struct {
	Output   string
	Rect     domain.Rect // output-relative logical rect; valid only when Located
	Located  bool
	WindowID uint64
}

// visibleOwnWindows lists the windows of the given PIDs that sit on an active (shown) workspace.
// Windows on hidden workspaces cannot appear in a capture and are skipped.
func visibleOwnWindows(windows []niriWindow, workspaces []niriWorkspace, pids []int) []niriOwnWindowPlacement {
	active := map[uint64]string{}
	for _, w := range workspaces {
		if w.IsActive && w.Output != nil {
			active[w.ID] = *w.Output
		}
	}
	var out []niriOwnWindowPlacement
	for _, w := range windows {
		if w.PID <= 0 || !slices.Contains(pids, w.PID) || w.WorkspaceID == nil {
			continue
		}
		output, ok := active[*w.WorkspaceID]
		if !ok {
			continue
		}
		p := niriOwnWindowPlacement{Output: output, WindowID: w.ID}
		if l := w.Layout; l != nil && l.TilePosInWorkspaceView != nil && l.TileSize[0] > 0 && l.TileSize[1] > 0 {
			p.Rect = domain.Rect{X: l.TilePosInWorkspaceView[0], Y: l.TilePosInWorkspaceView[1], Width: l.TileSize[0], Height: l.TileSize[1]}
			p.Located = true
		}
		out = append(out, p)
	}
	return out
}

type niriOutput struct {
	Name string `json:"name"`
}

func niriRequest(ctx context.Context, request string, out any) error {
	path := strings.TrimSpace(os.Getenv("NIRI_SOCKET"))
	if path == "" {
		return errNiriUnavailable
	}
	var d net.Dialer
	c, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		return fmt.Errorf("%w: %v", errNiriUnavailable, err)
	}
	defer c.Close()
	deadline := time.Now().Add(time.Second)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	_ = c.SetDeadline(deadline)
	reqJSON, _ := json.Marshal(request)
	if _, err := c.Write(append(reqJSON, '\n')); err != nil {
		return err
	}
	line, err := bufio.NewReaderSize(c, 64<<10).ReadBytes('\n')
	if err != nil && len(line) == 0 {
		return err
	}
	return decodeNiriReply(line, request, out)
}

// decodeNiriReply unwraps {"Ok":{"<Request>":<value>}} / {"Err":"..."}.
func decodeNiriReply(line []byte, request string, out any) error {
	var reply struct {
		Ok  map[string]json.RawMessage `json:"Ok"`
		Err *string                    `json:"Err"`
	}
	if err := json.Unmarshal(line, &reply); err != nil {
		return fmt.Errorf("observe: niri IPC reply: %w", err)
	}
	if reply.Err != nil {
		return fmt.Errorf("observe: niri IPC error: %s", *reply.Err)
	}
	raw, ok := reply.Ok[request]
	if !ok {
		return fmt.Errorf("observe: niri IPC reply lacks %s", request)
	}
	return json.Unmarshal(raw, out)
}

// niriFocusedWindow returns the focused window, or nil when nothing is focused.
func niriFocusedWindow(ctx context.Context) (*niriWindow, error) {
	var w *niriWindow
	if err := niriRequest(ctx, "FocusedWindow", &w); err != nil {
		return nil, err
	}
	return w, nil
}

func niriFocusedOutputName(ctx context.Context) (string, error) {
	var o *niriOutput
	if err := niriRequest(ctx, "FocusedOutput", &o); err != nil {
		return "", err
	}
	if o == nil {
		return "", nil
	}
	return o.Name, nil
}

func (w niriWindow) identity() domain.WindowIdentity {
	return domain.WindowIdentity{
		WindowID:             "niri:" + strconv.FormatUint(w.ID, 10),
		PID:                  w.PID,
		ProcessStartUnixNano: processStartUnixNano(w.PID),
		AppID:                w.AppID,
		Title:                w.Title,
	}
}

// processStartUnixNano derives a process start time from /proc (field 22 of /proc/<pid>/stat, in
// clock ticks since boot, plus btime from /proc/stat). USER_HZ is 100 on every mainstream Linux build.
func processStartUnixNano(pid int) int64 {
	if pid <= 0 {
		return 0
	}
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0
	}
	ticks, ok := parseProcStartTicks(string(stat))
	if !ok {
		return 0
	}
	sys, err := os.ReadFile("/proc/stat")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(sys), "\n") {
		if v, found := strings.CutPrefix(line, "btime "); found {
			btime, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			if err != nil {
				return 0
			}
			const userHZ = 100
			return btime*int64(time.Second) + ticks*int64(time.Second)/userHZ
		}
	}
	return 0
}

// parseProcStartTicks extracts starttime (field 22). The comm field may contain spaces and
// parentheses, so fields are counted after the last ')'.
func parseProcStartTicks(stat string) (int64, bool) {
	i := strings.LastIndexByte(stat, ')')
	if i < 0 {
		return 0, false
	}
	fields := strings.Fields(stat[i+1:])
	// fields[0] is field 3 (state); starttime is field 22 -> index 19.
	if len(fields) < 20 {
		return 0, false
	}
	v, err := strconv.ParseInt(fields[19], 10, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}
