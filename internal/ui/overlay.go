package ui

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"

	"github.com/web-casa/divemakeup/internal/dsl"
)

const (
	maxAnnotations   = 256
	maxPointsPerItem = 256
	maxLabelBytes    = 2048
)

var (
	ErrStaleOverlayEpoch       = errors.New("overlay: stale annotation epoch")
	ErrOverlayCapacityExceeded = errors.New("overlay: maximum annotation capacity reached")
	ErrInvalidAnnotation       = errors.New("overlay: annotation exceeds point or label budget")
)

// OverlayStore is a pure, lock-protected, goroutine-safe data store for epoch-bound read-only
// visual annotations on one display. It intentionally holds NO MyGo ui.Signal so background
// goroutines NEVER mutate UI Signals off the UI main thread.
type OverlayStore struct {
	mu                  sync.RWMutex
	epoch               uint64
	items               map[string]dsl.AnnotationCommand // internal keys: "u:<id>" or "__auto:<n>"
	order               []string
	nextAutoID          int
	selfPollutionMarker bool
	sharingActive       bool
	reduceMotion        bool

	paintMu sync.Mutex
	painted []paintedMaskRecord // own-surface masks of recent paints (overlay_mask.go)

	subMu  sync.Mutex
	nextID uint64
	subs   map[uint64]func()
}

// NewOverlayStore creates an OverlayStore bound to initialEpoch.
func NewOverlayStore(initialEpoch uint64, enableMarker bool) *OverlayStore {
	return &OverlayStore{
		epoch:               initialEpoch,
		items:               make(map[string]dsl.AnnotationCommand),
		selfPollutionMarker: enableMarker,
		subs:                make(map[uint64]func()),
	}
}

// Subscribe registers a coalescing notification callback invoked whenever store state changes.
// Callers MUST return quickly and MUST marshal any UI Signal writes onto the UI main thread via ctx.Post.
func (o *OverlayStore) Subscribe(fn func()) func() {
	if fn == nil {
		return func() {}
	}
	o.subMu.Lock()
	o.nextID++
	id := o.nextID
	o.subs[id] = fn
	o.subMu.Unlock()

	return func() {
		o.subMu.Lock()
		delete(o.subs, id)
		o.subMu.Unlock()
	}
}

func (o *OverlayStore) notifySubscribers() {
	o.subMu.Lock()
	fns := make([]func(), 0, len(o.subs))
	for _, fn := range o.subs {
		fns = append(fns, fn)
	}
	o.subMu.Unlock()

	for _, fn := range fns {
		fn()
	}
}

func validateOverlayCommand(cmd dsl.AnnotationCommand) (dsl.AnnotationCommand, error) {
	if len(cmd.Points) > maxPointsPerItem || len(cmd.Text) > maxLabelBytes {
		return dsl.AnnotationCommand{}, ErrInvalidAnnotation
	}
	sanitized, err := dsl.ValidateAnnotation(cmd)
	if err != nil {
		return dsl.AnnotationCommand{}, fmt.Errorf("%w: %w", ErrInvalidAnnotation, err)
	}
	return sanitized, nil
}

// Apply validates cmd through the authoritative dsl.ValidateAnnotation boundary, deep-copies it,
// and updates or inserts a read-only annotation if cmdEpoch matches the active epoch (Codex P2-03).
func (o *OverlayStore) Apply(cmdEpoch uint64, cmd dsl.AnnotationCommand) error {
	return o.ApplyBatch(cmdEpoch, []dsl.AnnotationCommand{cmd})
}

// ApplyBatch atomically validates, simulates, and commits an entire sequence of annotations on
// this display under one lock with a single subscriber notification (Codex P1-10).
// If ANY command fails validation, epoch check, or capacity bounds, ZERO mutations are applied.
func (o *OverlayStore) ApplyBatch(cmdEpoch uint64, cmds []dsl.AnnotationCommand) error {
	if len(cmds) == 0 {
		return fmt.Errorf("%w: empty batch", ErrInvalidAnnotation)
	}
	sanitized := make([]dsl.AnnotationCommand, len(cmds))
	for i, cmd := range cmds {
		v, err := validateOverlayCommand(cmd)
		if err != nil {
			return err
		}
		sanitized[i] = v
	}

	o.mu.Lock()
	staged, err := o.stageBatchLocked(cmdEpoch, sanitized)
	if err != nil {
		o.mu.Unlock()
		return err
	}
	o.commitStagedLocked(staged)
	o.mu.Unlock()

	o.notifySubscribers()
	return nil
}

type stagedStoreState struct {
	items      map[string]dsl.AnnotationCommand
	order      []string
	nextAutoID int
}

// stageBatchLocked simulates applying pre-validated commands onto a cloned store state without
// mutating live store state until commitStagedLocked is invoked. Caller MUST hold o.mu.Lock().
func (o *OverlayStore) stageBatchLocked(cmdEpoch uint64, sanitized []dsl.AnnotationCommand) (stagedStoreState, error) {
	if cmdEpoch != o.epoch {
		return stagedStoreState{}, ErrStaleOverlayEpoch
	}
	items := make(map[string]dsl.AnnotationCommand, len(o.items)+len(sanitized))
	maps.Copy(items, o.items)
	order := slices.Clone(o.order)
	nextAuto := o.nextAutoID

	for _, cmd := range sanitized {
		cloned := cloneAnnotation(cmd)
		if cloned.Op == dsl.AnnotClear {
			items = make(map[string]dsl.AnnotationCommand)
			order = nil
			continue
		}
		var internalKey string
		if cloned.ID == "" {
			nextAuto++
			cloned.ID = fmt.Sprintf("auto-%d", nextAuto)
			internalKey = fmt.Sprintf("__auto:%d", nextAuto)
		} else {
			internalKey = "u:" + cloned.ID
		}
		if _, exists := items[internalKey]; !exists {
			if len(items) >= maxAnnotations {
				return stagedStoreState{}, ErrOverlayCapacityExceeded
			}
			order = append(order, internalKey)
		}
		items[internalKey] = cloned
	}

	return stagedStoreState{
		items:      items,
		order:      order,
		nextAutoID: nextAuto,
	}, nil
}

func (o *OverlayStore) commitStagedLocked(st stagedStoreState) {
	o.items = st.items
	o.order = st.order
	o.nextAutoID = st.nextAutoID
}

// clearForEpochQuiet advances epoch (if targetEpoch > o.epoch) and clears items cleanly.
// Strictly a NO-OP if targetEpoch < o.epoch so stale cleanup can NEVER wipe newer-epoch items (Codex P1-12).
// Caller MUST call o.notifySubscribers() outside any manager locks when changed == true.
func (o *OverlayStore) clearForEpochQuiet(targetEpoch uint64) (changed bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if targetEpoch < o.epoch {
		return false
	}
	if targetEpoch > o.epoch {
		o.epoch = targetEpoch
		o.items = make(map[string]dsl.AnnotationCommand)
		o.order = nil
		return true
	}
	if len(o.items) == 0 && len(o.order) == 0 {
		return false
	}
	o.items = make(map[string]dsl.AnnotationCommand)
	o.order = nil
	return true
}

// OnEpochRevoked clears all prior annotations immediately upon monotonic epoch increment.
func (o *OverlayStore) OnEpochRevoked(newEpoch uint64) {
	changed := false
	o.mu.Lock()
	if newEpoch > o.epoch {
		o.epoch = newEpoch
		o.items = make(map[string]dsl.AnnotationCommand)
		o.order = nil
		changed = true
	}
	o.mu.Unlock()
	if changed {
		o.notifySubscribers()
	}
}

// SetSelfPollutionMarker toggles the M0 high-contrast verification marker used to
// programmatically detect whether own Overlay pixels leaked into raw screen capture.
func (o *OverlayStore) SetSelfPollutionMarker(enabled bool) {
	o.mu.Lock()
	changed := o.selfPollutionMarker != enabled
	o.selfPollutionMarker = enabled
	o.mu.Unlock()
	if changed {
		o.notifySubscribers()
	}
}

// SetSharingActive marks whether active live desktop screen sharing is running on this display.
// When false and no annotations or self-pollution marker exist, the full-screen overlay stays hidden.
func (o *OverlayStore) SetSharingActive(active bool) {
	o.mu.Lock()
	changed := o.sharingActive != active
	o.sharingActive = active
	o.mu.Unlock()
	if changed {
		o.notifySubscribers()
	}
}

// SharingActive reports whether live desktop sharing is active for this overlay surface.
func (o *OverlayStore) SharingActive() bool {
	o.mu.RLock()
	active := o.sharingActive
	o.mu.RUnlock()
	return active
}

// SetReduceMotion updates the app-level ReduceMotion preference honored alongside OS ReduceMotion (Audit P1-3).
func (o *OverlayStore) SetReduceMotion(reduce bool) {
	o.mu.Lock()
	changed := o.reduceMotion != reduce
	o.reduceMotion = reduce
	o.mu.Unlock()
	if changed {
		o.notifySubscribers()
	}
}

// ReduceMotion reports whether app-level ReduceMotion is enabled on this overlay surface.
func (o *OverlayStore) ReduceMotion() bool {
	o.mu.RLock()
	v := o.reduceMotion
	o.mu.RUnlock()
	return v
}

// ShouldShow reports whether this overlay currently has anything visible to render
// (active screen sharing border, one or more vector annotations, or self-pollution marker).
func (o *OverlayStore) ShouldShow() bool {
	if o == nil {
		return false
	}
	o.mu.RLock()
	show := o.sharingActive || o.selfPollutionMarker || len(o.items) > 0
	o.mu.RUnlock()
	return show
}

// Snapshot returns a deep-copied, deterministic list of active annotations.
func (o *OverlayStore) Snapshot() (uint64, []dsl.AnnotationCommand, bool) {
	o.mu.RLock()
	defer o.mu.RUnlock()
	out := make([]dsl.AnnotationCommand, 0, len(o.items))
	if len(o.order) == len(o.items) {
		for _, k := range o.order {
			if cmd, ok := o.items[k]; ok {
				out = append(out, cloneAnnotation(cmd))
			}
		}
	} else {
		keys := make([]string, 0, len(o.items))
		for k := range o.items {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			out = append(out, cloneAnnotation(o.items[k]))
		}
	}
	return o.epoch, out, o.selfPollutionMarker
}

func cloneAnnotation(a dsl.AnnotationCommand) dsl.AnnotationCommand {
	a.Points = slices.Clone(a.Points)
	return a
}

// OverlayWindowOptions configures a permanently click-through, non-focusing transparent
// per-display overlay window sized and positioned to match the target display bounds.
func OverlayWindowOptions(displayID string, bounds mygo.Rectangle, store *OverlayStore) mygo.WindowOptions {
	w := bounds.Width
	h := bounds.Height
	if w <= 0 {
		w = 1280
	}
	if h <= 0 {
		h = 720
	}
	pos := &mygo.Point{X: bounds.X, Y: bounds.Y}
	return mygo.WindowOptions{
		Title:             "Dive Makeup Overlay " + displayID,
		Width:             w,
		Height:            h,
		Position:          pos,
		Hidden:            store == nil || !store.ShouldShow(),
		Frameless:         true,
		Transparent:       true,
		DisableShadow:     true,
		AlwaysOnTop:       true,
		SkipTaskbar:       true,
		DisableResize:     true,
		DisableFocus:      true,
		IgnoreMouseEvents: true,
		Panel:             true,
		Content:           ui.View(func() { RenderOverlay(store) }),
	}
}

// applyTransparentRoot clears MyGo's default opaque theme background on both light/dark
// themes and the implicit root element so Transparent windows emit true Alpha==0 pixels
// everywhere nothing is drawn (preventing an opaque white surface covering the desktop).
func applyTransparentRoot(ctx *ui.Context, darkControls bool) {
	if ctx == nil {
		return
	}
	if darkControls {
		dark := *ui.DarkTheme()
		dark.Background = s.Transparent
		ctx.SetThemes(&dark, &dark)
	} else {
		light := *ui.LightTheme()
		dark := *ui.DarkTheme()
		light.Background = s.Transparent
		dark.Background = s.Transparent
		ctx.SetThemes(&light, &dark)
	}
	ctx.Root().Style(s.Background(s.Transparent))
}

var (
	overlayRoot = s.Of(
		s.Width(s.Fill),
		s.Height(s.Fill),
		s.Padding(0),
		s.Background(s.Transparent),
	)
	markerBadge = s.Of(
		s.Position(s.Absolute),
		s.Top(12),
		s.Left(12),
		s.Padding(s.Pad(4, 10)),
		s.Radius(6),
		s.Background(s.Hex("#FF00FF")),
		s.TextColor(s.Hex("#000000")),
		s.FontSize(11),
	)
)

// RenderOverlay renders the active sharing border, optional M0 self-pollution marker,
// and GPU vector read-only annotations directly in exact OverlayLocal DIP coordinates.
// Store mutations from any goroutine are coalesced and marshaled strictly onto the UI thread
// via ui.Current().Post(...), repainting the GPU canvas and refreshing assistive-tech nodes.
func RenderOverlay(store *OverlayStore) {
	ctx := ui.Current()
	applyTransparentRoot(ctx, false)
	version := ui.NewSignal(0)
	var pending atomic.Bool
	var closed atomic.Bool

	canvas := ui.Box().Style(overlayRoot).Draw(func(p *ui.Painter, r ui.Rect) {
		_, items, marker := store.Snapshot()
		border := store.SharingActive() || marker || len(items) > 0
		if border {
			PaintOverlayBorder(p, r)
		}
		PaintAnnotations(p, r, items, p.ReduceMotion() || store.ReduceMotion())
		store.recordPaintedMasks(overlayMaskRects(r, border, items, func(text string, platter bool, maxW float32) (float32, float32) {
			attr := overlayLabelTextAttr
			if platter {
				attr = overlayPlatterAttr
			}
			if l := p.ShapeText(text, attr, maxW); l != nil {
				return l.Width, l.Height
			}
			return 0, 0
		}), time.Now())
	})

	unsub := store.Subscribe(func() {
		if closed.Load() {
			return
		}
		if pending.CompareAndSwap(false, true) {
			ctx.Post(func() {
				pending.Store(false)
				if closed.Load() {
					return
				}
				version.Update(func(v int) int { return v + 1 })
				canvas.Repaint()
			})
		}
	})
	ui.OnCleanup(func() {
		closed.Store(true)
		unsub()
	})

	canvas.Children(func() {
		ui.Dynamic(func() {
			_ = version.Get()
			sz := ctx.Size().Get()
			winBounds := ui.Rect{X: 0, Y: 0, W: sz.Width, H: sz.Height}
			_, items, marker := store.Snapshot()
			if marker {
				ui.Text("M0-SELF-POLLUTION-MARKER").Style(markerBadge)
			}
			for _, item := range items {
				desc := formatAnnotation(item)
				x, y, w, h := AnnotationAccessibleBoundsIn(winBounds, item, ctx)
				ui.Box().Style(s.Of(
					s.Position(s.Absolute),
					s.Left(x),
					s.Top(y),
					s.Width(w),
					s.Height(h),
					s.Background(s.Transparent),
				)).Label(desc)
			}
		})
	})
}

func formatAnnotation(a dsl.AnnotationCommand) string {
	switch a.Op {
	case dsl.AnnotLabel, dsl.AnnotPlatter:
		return fmt.Sprintf("[%s] %s", a.ID, a.Text)
	case dsl.AnnotPointer:
		if len(a.Points) > 0 {
			return fmt.Sprintf("[%s] pointer(%.0f,%.0f)", a.ID, a.Points[0].X, a.Points[0].Y)
		}
	case dsl.AnnotCircle:
		if len(a.Points) > 0 {
			return fmt.Sprintf("[%s] circle(%.0f,%.0f r=%.0f)", a.ID, a.Points[0].X, a.Points[0].Y, a.Radius)
		}
	case dsl.AnnotRect:
		if len(a.Points) >= 2 {
			return fmt.Sprintf("[%s] rect(%.0f,%.0f-%.0f,%.0f)", a.ID, a.Points[0].X, a.Points[0].Y, a.Points[1].X, a.Points[1].Y)
		}
	case dsl.AnnotArc:
		if len(a.Points) > 0 {
			return fmt.Sprintf("[%s] arc(%.0f,%.0f r=%.0f %.0f..%.0f)", a.ID, a.Points[0].X, a.Points[0].Y, a.Radius, a.StartAngle, a.EndAngle)
		}
	}
	return fmt.Sprintf("[%s] %s", a.ID, a.Op)
}
