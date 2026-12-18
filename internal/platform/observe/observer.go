package observe

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image/jpeg"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/web-casa/divemakeup/internal/domain"
	"github.com/web-casa/divemakeup/internal/ports"
	"github.com/web-casa/divemakeup/internal/privacy"
)

var (
	// ErrUnsupportedPlatform indicates native capture is not implemented on the host OS (e.g. Linux in M0).
	ErrUnsupportedPlatform = errors.New("observe: native desktop capture not implemented on this OS in M0")

	// ErrCaptureTimeout indicates the OS screen capture backend failed to produce a frame before deadline.
	ErrCaptureTimeout = errors.New("observe: screen capture timed out")

	// ErrObservationChanged indicates foreground target, modal state, or display topology changed mid-capture.
	ErrObservationChanged = errors.New("observe: target or display topology changed during capture (retry required)")
)

// Options configures the platform read-only observer.
type Options struct {
	ExcludePIDs      []int
	ExcludeWindowIDs []uint64
	Privacy          privacy.Policy
	CaptureTimeout   time.Duration
	// OwnSurfaces reports where the app's own visible surfaces are, for backends that cannot
	// exclude them at the OS level (Linux Wayland). Optional; see OwnSurfacesFunc.
	OwnSurfaces OwnSurfacesFunc
}

// OwnSurfacesFunc returns the desktop-global logical rectangles of the app's own visible surfaces
// (overlay drawings, floating bars) that the UI can locate. ok=false means they could not be
// determined in time, which keeps captures from being reported as masked.
type OwnSurfacesFunc func(ctx context.Context) (rects []domain.Rect, ok bool)

// ownSurfaceMasker is implemented by backends without OS-level own-window exclusion. After a
// capture it adds own-surface masks (the UI-reported rects plus whatever the backend can locate
// itself) to each frame and sets the frame's Exclusion: ExclusionFallbackMasked only when every
// own surface is accounted for, ExclusionUnknown otherwise.
type ownSurfaceMasker interface {
	maskOwnSurfaces(ctx context.Context, frames []privacy.RawDisplayFrame, excludePIDs []int, uiRects []domain.Rect, uiOK bool)
}

// RedactedWindowSummary strips raw window titles so diagnostic probe reports NEVER leak
// sensitive tab names, document names, or password vault item titles into logs.
type RedactedWindowSummary struct {
	WindowID      string                `json:"window_id"`
	PID           int                   `json:"pid"`
	HasStartTime  bool                  `json:"has_start_time"`
	AppID         string                `json:"app_id"`
	HasTitle      bool                  `json:"has_title"`
	TitleLen      int                   `json:"title_len"`
	Integrity     domain.IntegrityLevel `json:"integrity"`
	IsModal       bool                  `json:"is_modal"`
	IsSecureInput bool                  `json:"is_secure_input"`
	SensitiveApp  bool                  `json:"sensitive_app"`
}

// ProbeReport captures redacted M0/M1 platform diagnostics for hardware & VM verification.
type ProbeReport struct {
	OS                 string                      `json:"os"`
	Arch               string                      `json:"arch"`
	Backend            string                      `json:"backend"`
	Displays           []domain.DisplayInfo        `json:"displays"`
	ActiveWindow       RedactedWindowSummary       `json:"active_window"`
	ExcludedPIDs       []int                       `json:"excluded_pids"`
	ExclusionState     string                      `json:"exclusion_state"`
	ExclusionVerified  bool                        `json:"exclusion_verified"`
	CaptureDuration    time.Duration               `json:"capture_duration"`
	BackendCaptureMS   float64                     `json:"backend_capture_ms"`
	PrivacyComposeMS   float64                     `json:"privacy_compose_ms"`
	EncodedBytes       int                         `json:"encoded_bytes"`
	NonBlackPixelRatio float64                     `json:"non_black_pixel_ratio"`
	SelfPollution      privacy.SelfPollutionResult `json:"self_pollution"`
	Err                string                      `json:"err,omitempty"`
}

// SensitiveClassifier allows OS backends to mask visible background sensitive windows per display
// before pixels leave the capture layer.
type SensitiveClassifier func(domain.WindowIdentity) bool

// platformBackend is the OS-specific read-only observation implementation.
// It intentionally exposes ZERO write, focus, or input-injection capability.
type platformBackend interface {
	Name() string
	Displays(ctx context.Context) ([]domain.DisplayInfo, error)
	ActiveWindow(ctx context.Context, excludePIDs []int) (domain.WindowIdentity, *domain.WindowIdentity, error)
	// ActiveDisplayID resolves which display owns win using the OS-native coordinate space
	// (logical points on macOS; MonitorFromWindow / physical pixels on Windows) without mixing spaces.
	ActiveDisplayID(ctx context.Context, displays []domain.DisplayInfo, win domain.WindowIdentity) string
	CaptureDisplays(
		ctx context.Context,
		displays []domain.DisplayInfo,
		excludePIDs []int,
		excludeWindowIDs []uint64,
		isSensitive SensitiveClassifier,
	) ([]privacy.RawDisplayFrame, error)
	Close() error
}

type windowLookupBackend interface {
	LookupWindow(ctx context.Context, windowID string, excludePIDs []int) (domain.WindowIdentity, error)
}

// Observer implements ports.Observer by combining OS-native read-only capture with
// transactional consistency checks, monotonic topology/target revisions, and the privacy pipeline.
type Observer struct {
	backend          platformBackend
	privacy          privacy.Policy
	captureTimeout   time.Duration
	baseExcludePIDs  []int
	extraExcludePIDs []int
	excludeWindowIDs []uint64
	ownSurfaces      OwnSurfacesFunc

	// Serializes consistency-checked captures so Revision snapshots and pixel buffers match atomically.
	capMu sync.Mutex

	mu             sync.Mutex
	lastTopoHash   string
	displayRev     atomic.Uint64
	lastTargetHash string
	targetRev      atomic.Uint64
	excludeRev     atomic.Uint64
}

var _ ports.Observer = (*Observer)(nil)

// New creates the host-platform read-only Observer with conservative privacy defaults.
func New(opts Options) *Observer {
	return newWithBackend(newPlatformBackend(), opts)
}

func newWithBackend(backend platformBackend, opts Options) *Observer {
	pol := privacy.MergeWithDefaults(opts.Privacy)
	timeout := opts.CaptureTimeout
	if timeout <= 0 {
		timeout = 1500 * time.Millisecond
		// Backends with slower capture paths (e.g. the Linux xdg-desktop-portal fallback) may ask for more.
		if h, ok := backend.(interface{ captureTimeoutHint() time.Duration }); ok && h.captureTimeoutHint() > timeout {
			timeout = h.captureTimeoutHint()
		}
	}
	pids := slices.Clone(opts.ExcludePIDs)
	selfPID := os.Getpid()
	if !slices.Contains(pids, selfPID) {
		pids = append(pids, selfPID)
	}
	o := &Observer{
		backend:          backend,
		privacy:          pol,
		captureTimeout:   timeout,
		baseExcludePIDs:  pids,
		excludeWindowIDs: slices.Clone(opts.ExcludeWindowIDs),
		ownSurfaces:      opts.OwnSurfaces,
	}
	o.displayRev.Store(1)
	o.targetRev.Store(1)
	return o
}

// SetOwnSurfacesProvider installs (or clears, with nil) the provider of the app's own visible
// surfaces, used where the platform cannot exclude them from capture (see Options.OwnSurfaces).
func (o *Observer) SetOwnSurfacesProvider(fn OwnSurfacesFunc) {
	o.mu.Lock()
	o.ownSurfaces = fn
	o.mu.Unlock()
}

// SetExtraExcludePIDs dynamically updates auxiliary Dive Makeup helper PIDs (e.g. isolated
// cmd/dive-approval when controlled execution is active) to exclude from capture-side windows
// so approval dialogs never cause self-pollution (ADR-0004).
func (o *Observer) SetExtraExcludePIDs(pids []int) {
	cleaned := make([]int, 0, len(pids))
	for _, pid := range pids {
		if pid > 0 && !slices.Contains(cleaned, pid) {
			cleaned = append(cleaned, pid)
		}
	}
	o.mu.Lock()
	o.extraExcludePIDs = cleaned
	o.excludeRev.Add(1)
	o.mu.Unlock()
}

// SetPrivacyPreferences dynamically updates user-adjustable privacy preferences
// (terminal protection & extra blocked keywords) while preserving hard floors
// (password managers, OS auth/lock, SecureInput, and self-pollution scan mode) (Audit P1-3).
func (o *Observer) SetPrivacyPreferences(protectTerminals bool, extraKeywords []string) {
	o.mu.Lock()
	pol := o.privacy
	pol.AllowTerminals = !protectTerminals
	pol.SensitiveKeywords = slices.Clone(extraKeywords)
	o.privacy = privacy.MergeWithDefaults(pol)
	o.mu.Unlock()
}

func (o *Observer) privacySnapshot() privacy.Policy {
	o.mu.Lock()
	pol := o.privacy
	o.mu.Unlock()
	return pol
}

func (o *Observer) currentExcludePIDs() []int {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make([]int, 0, len(o.baseExcludePIDs)+len(o.extraExcludePIDs))
	out = append(out, o.baseExcludePIDs...)
	for _, pid := range o.extraExcludePIDs {
		if !slices.Contains(out, pid) {
			out = append(out, pid)
		}
	}
	return out
}

// LookupWindow resolves a specific OS window by its platform WindowID (e.g. macOS CGWindowID or
// Windows HWND) using strictly read-only OS metadata APIs (AST Gate 2b compliant) and applies
// Dive Makeup's privacy sensitive-app classification (v0.5.1 Codex P1 — ActionFocusWindow verifier).
func (o *Observer) LookupWindow(ctx context.Context, windowID string) (domain.WindowIdentity, error) {
	if o == nil || o.backend == nil {
		return domain.WindowIdentity{}, ErrUnsupportedPlatform
	}
	id := strings.TrimSpace(windowID)
	if id == "" {
		return domain.WindowIdentity{}, errors.New("observe: empty target window id")
	}
	lb, ok := o.backend.(windowLookupBackend)
	if !ok {
		return domain.WindowIdentity{}, ErrUnsupportedPlatform
	}
	excludePIDs := o.currentExcludePIDs()
	win, err := lb.LookupWindow(ctx, id, excludePIDs)
	if err != nil {
		return domain.WindowIdentity{}, err
	}
	if o.privacySnapshot().IsSensitiveWindow(win) {
		win.SensitiveApp = true
	}
	return win, nil
}

// Close releases OS capture resources (such as DXGI Desktop Duplication sessions) idempotently.
func (o *Observer) Close() error {
	o.capMu.Lock()
	defer o.capMu.Unlock()
	if o.backend == nil {
		return nil
	}
	return o.backend.Close()
}

// BackendName identifies the active OS capture backend (e.g. darwin-screencapturekit, windows-dxgi-duplication).
func (o *Observer) BackendName() string {
	return o.backend.Name()
}

// DisplayRevision returns the monotonic display topology revision counter.
func (o *Observer) DisplayRevision() uint64 {
	return o.displayRev.Load()
}

// TargetRevision returns the monotonic foreground window target revision counter.
func (o *Observer) TargetRevision() uint64 {
	return o.targetRev.Load()
}

// Displays enumerates connected physical displays and advances DisplayRevision whenever
// display count, bounds, scale factor, or rotation changes (order-independent).
func (o *Observer) Displays(ctx context.Context) ([]domain.DisplayInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	displays, err := o.backend.Displays(ctx)
	if err != nil {
		return nil, err
	}
	o.updateTopologyRevision(displays)
	return displays, nil
}

// ActiveWindow queries the active target window while skipping excluded Dive Makeup PIDs,
// and advances TargetRevision whenever window identity, bounds, or modal state changes.
func (o *Observer) ActiveWindow(ctx context.Context, excludePID int) (domain.WindowIdentity, error) {
	if err := ctx.Err(); err != nil {
		return domain.WindowIdentity{}, err
	}
	pids := o.mergedExcludePIDs(excludePID)
	win, modal, err := o.backend.ActiveWindow(ctx, pids)
	if err != nil {
		return domain.WindowIdentity{}, err
	}
	pol := o.privacySnapshot()
	win.SensitiveApp = win.SensitiveApp || pol.IsSensitiveWindow(win)
	o.updateTargetRevision(win, modal)
	return win, nil
}

// CaptureOutcome carries both the privacy-filtered ObservationSnapshot and OS exclusion /
// self-pollution diagnostics so callers can drive privacy.ExclusionHealthMachine accurately
// across both production (MarkerScanOSExclusionOnly) and marker-probe modes (Pi P0-1).
type CaptureOutcome struct {
	Snapshot        domain.ObservationSnapshot
	Exclusion       privacy.ExclusionState
	SelfPollution   privacy.SelfPollutionResult
	DisplayRevision uint64
	BackendCapture  time.Duration
	PrivacyCompose  time.Duration
}

// Capture performs one consistency-checked, privacy-filtered, self-pollution-scanned observation snapshot.
func (o *Observer) Capture(ctx context.Context, req ports.CaptureRequest) (domain.ObservationSnapshot, error) {
	snap, _, _, _, err := o.captureInternal(ctx, req)
	return snap, err
}

// CaptureDetailed performs one consistency-checked observation and returns the OS exclusion state,
// self-pollution scan outcome, and stage timings alongside the snapshot.
func (o *Observer) CaptureDetailed(ctx context.Context, req ports.CaptureRequest) (CaptureOutcome, error) {
	snap, scan, excl, timings, err := o.captureInternal(ctx, req)
	dispRev := snap.DisplayRevision
	if dispRev == 0 {
		dispRev = o.DisplayRevision()
	}
	return CaptureOutcome{
		Snapshot:        snap,
		Exclusion:       excl,
		SelfPollution:   scan,
		DisplayRevision: dispRev,
		BackendCapture:  timings.backendCapture,
		PrivacyCompose:  timings.privacyCompose,
	}, err
}

type captureStageTimings struct {
	backendCapture time.Duration
	privacyCompose time.Duration
}

// Probe executes a full M0/M1 diagnostic cycle (displays + active window + capture + self-pollution scan)
// and returns a redacted report safe for CI logs.
func (o *Observer) Probe(ctx context.Context, sessionID string, epoch uint64) ProbeReport {
	rep := ProbeReport{
		OS:             hostOS(),
		Arch:           hostArch(),
		Backend:        o.backend.Name(),
		ExcludedPIDs:   o.currentExcludePIDs(),
		ExclusionState: privacy.ExclusionUnknown.String(),
	}

	displays, err := o.Displays(ctx)
	if err != nil {
		rep.Err = err.Error()
		return rep
	}
	rep.Displays = displays

	start := time.Now()
	snap, scan, exclState, timings, err := o.captureInternal(ctx, ports.CaptureRequest{
		SessionID: sessionID,
		Epoch:     epoch,
		ShareMode: domain.ShareFollowActive,
	})
	rep.CaptureDuration = time.Since(start)
	rep.BackendCaptureMS = float64(timings.backendCapture.Microseconds()) / 1000.0
	rep.PrivacyComposeMS = float64(timings.privacyCompose.Microseconds()) / 1000.0
	rep.ActiveWindow = redactWindowSummary(snap.ActiveWindow)
	rep.SelfPollution = scan
	rep.EncodedBytes = len(snap.EncodedJPEG)
	if len(snap.EncodedJPEG) > 0 {
		rep.NonBlackPixelRatio = computeJPEGNonBlackRatio(snap.EncodedJPEG)
	}
	rep.ExclusionState = exclState.String()
	// ExclusionVerified is ONLY true when backend explicitly proved exclusion AND no pollution occurred.
	rep.ExclusionVerified = err == nil && !snap.SelfPolluted && exclState == privacy.ExclusionVerified
	if err != nil {
		rep.Err = err.Error()
	}
	return rep
}

func computeJPEGNonBlackRatio(encoded []byte) float64 {
	img, err := jpeg.Decode(bytes.NewReader(encoded))
	if err != nil || img == nil {
		return 0
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return 0
	}
	// Strided sample (every 4px) keeps probe diagnostic cost < 1ms while accurately detecting blackouts.
	var total, nonBlack int
	for y := b.Min.Y; y < b.Max.Y; y += 4 {
		for x := b.Min.X; x < b.Max.X; x += 4 {
			r, g, bl, _ := img.At(x, y).RGBA()
			total++
			if (r>>8) > 12 || (g>>8) > 12 || (bl>>8) > 12 {
				nonBlack++
			}
		}
	}
	if total == 0 {
		return 0
	}
	return float64(nonBlack) / float64(total)
}

func (o *Observer) captureInternal(ctx context.Context, req ports.CaptureRequest) (domain.ObservationSnapshot, privacy.SelfPollutionResult, privacy.ExclusionState, captureStageTimings, error) {
	var timings captureStageTimings
	if err := ctx.Err(); err != nil {
		return domain.ObservationSnapshot{}, privacy.SelfPollutionResult{}, privacy.ExclusionUnknown, timings, err
	}
	if strings.TrimSpace(req.SingleWindowID) != "" || req.ShareMode == domain.ShareSingleWindow {
		return domain.ObservationSnapshot{}, privacy.SelfPollutionResult{}, privacy.ExclusionUnknown, timings, privacy.ErrSingleWindowUnsupported
	}
	if req.ShareMode == domain.ShareDisabled {
		return domain.ObservationSnapshot{}, privacy.SelfPollutionResult{}, privacy.ExclusionUnknown, timings, privacy.ErrShareDisabled
	}

	o.capMu.Lock()
	defer o.capMu.Unlock()

	capCtx, cancel := context.WithTimeout(ctx, o.captureTimeout)
	defer cancel()

	// Record capture timestamp at the START of observation so freshness is never overestimated.
	captureStartedAt := time.Now()

	displaysBefore, err := o.backend.Displays(capCtx)
	if err != nil {
		return domain.ObservationSnapshot{}, privacy.SelfPollutionResult{}, privacy.ExclusionUnknown, timings, err
	}
	if len(displaysBefore) == 0 {
		return domain.ObservationSnapshot{}, privacy.SelfPollutionResult{}, privacy.ExclusionUnknown, timings, privacy.ErrNoAuthorizedDisplay
	}
	dispRevBefore := o.updateTopologyRevision(displaysBefore)

	exclRevBefore := o.excludeRev.Load()
	excludePIDs := o.currentExcludePIDs()
	winBefore, modalBefore, err := o.backend.ActiveWindow(capCtx, excludePIDs)
	if err != nil {
		return domain.ObservationSnapshot{}, privacy.SelfPollutionResult{}, privacy.ExclusionUnknown, timings, err
	}
	pol := o.privacySnapshot()
	winBefore.SensitiveApp = winBefore.SensitiveApp || pol.IsSensitiveWindow(winBefore)
	if modalBefore != nil {
		mc := *modalBefore
		mc.SensitiveApp = mc.SensitiveApp || pol.IsSensitiveWindow(mc)
		modalBefore = &mc
	}
	targetRevBefore := o.updateTargetRevision(winBefore, modalBefore)

	// Short-circuit BEFORE touching raw screen pixels if foreground or modal target is sensitive.
	if winBefore.IsSecureInput || winBefore.SensitiveApp ||
		(modalBefore != nil && (modalBefore.IsSecureInput || modalBefore.SensitiveApp)) {
		return domain.ObservationSnapshot{
			SessionID:       req.SessionID,
			Epoch:           req.Epoch,
			DisplayRevision: dispRevBefore,
			TargetRevision:  targetRevBefore,
			CapturedAt:      captureStartedAt,
			ActiveWindow:    winBefore,
			TopModalWindow:  modalBefore,
		}, privacy.SelfPollutionResult{}, privacy.ExclusionUnknown, timings, privacy.ErrCaptureBlockedSensitive
	}

	activeDispID := o.backend.ActiveDisplayID(capCtx, displaysBefore, winBefore)
	targetDisplays, err := privacy.SelectAuthorizedDisplays(req, displaysBefore, activeDispID)
	if err != nil {
		return domain.ObservationSnapshot{}, privacy.SelfPollutionResult{}, privacy.ExclusionUnknown, timings, err
	}

	masker, needsOwnMasks := o.backend.(ownSurfaceMasker)
	var ownBefore []domain.Rect
	ownBeforeOK := false
	if needsOwnMasks {
		ownBefore, ownBeforeOK = o.queryOwnSurfaces(capCtx)
	}

	tCap := time.Now()
	rawFrames, err := o.backend.CaptureDisplays(capCtx, targetDisplays, excludePIDs, o.excludeWindowIDs, pol.IsSensitiveWindow)
	timings.backendCapture = time.Since(tCap)
	if err != nil {
		return domain.ObservationSnapshot{}, privacy.SelfPollutionResult{}, privacy.ExclusionFailed, timings, err
	}
	if needsOwnMasks {
		// Mask the union of where own surfaces were before and after the pixels were taken, so a
		// surface that moved or appeared mid-capture is still covered.
		ownAfter, ownAfterOK := o.queryOwnSurfaces(capCtx)
		masker.maskOwnSurfaces(capCtx, rawFrames, excludePIDs, append(ownBefore, ownAfter...), ownBeforeOK && ownAfterOK)
	}

	// Post-capture consistency re-verification (eliminates TOCTOU if foreground switched to a
	// sensitive window or display topology changed while pixels were being captured).
	displaysAfter, err := o.backend.Displays(capCtx)
	if err != nil {
		return domain.ObservationSnapshot{}, privacy.SelfPollutionResult{}, privacy.ExclusionUnknown, timings, err
	}
	if o.updateTopologyRevision(displaysAfter) != dispRevBefore {
		return domain.ObservationSnapshot{}, privacy.SelfPollutionResult{}, privacy.ExclusionUnknown, timings, ErrObservationChanged
	}
	winAfter, modalAfter, err := o.backend.ActiveWindow(capCtx, excludePIDs)
	if err != nil {
		return domain.ObservationSnapshot{}, privacy.SelfPollutionResult{}, privacy.ExclusionUnknown, timings, err
	}
	winAfter.SensitiveApp = winAfter.SensitiveApp || pol.IsSensitiveWindow(winAfter)
	if modalAfter != nil {
		mc := *modalAfter
		mc.SensitiveApp = mc.SensitiveApp || pol.IsSensitiveWindow(mc)
		modalAfter = &mc
	}
	if winAfter.IsSecureInput || winAfter.SensitiveApp ||
		(modalAfter != nil && (modalAfter.IsSecureInput || modalAfter.SensitiveApp)) {
		o.updateTargetRevision(winAfter, modalAfter)
		return domain.ObservationSnapshot{
			SessionID:       req.SessionID,
			Epoch:           req.Epoch,
			DisplayRevision: dispRevBefore,
			TargetRevision:  o.targetRev.Load(),
			CapturedAt:      captureStartedAt,
			ActiveWindow:    winAfter,
			TopModalWindow:  modalAfter,
		}, privacy.SelfPollutionResult{}, privacy.ExclusionUnknown, timings, privacy.ErrCaptureBlockedSensitive
	}
	if o.excludeRev.Load() != exclRevBefore {
		return domain.ObservationSnapshot{}, privacy.SelfPollutionResult{}, privacy.ExclusionUnknown, timings, ErrObservationChanged
	}
	if o.updateTargetRevision(winAfter, modalAfter) != targetRevBefore {
		return domain.ObservationSnapshot{}, privacy.SelfPollutionResult{}, privacy.ExclusionUnknown, timings, ErrObservationChanged
	}

	// Verify backend returned ONLY requested displays (prevent unauthorized extra frames) and track worst exclusion state.
	reqIDs := make(map[string]struct{}, len(targetDisplays))
	for _, td := range targetDisplays {
		reqIDs[td.ID] = struct{}{}
	}
	aggExclusion := privacy.ExclusionUnknown
	for i := range rawFrames {
		if _, allowed := reqIDs[rawFrames[i].Display.ID]; !allowed {
			return domain.ObservationSnapshot{}, privacy.SelfPollutionResult{}, privacy.ExclusionFailed, timings, privacy.ErrNoAuthorizedDisplay
		}
		if rawFrames[i].Display.ID == activeDispID {
			rawFrames[i].IsActiveDisplay = true
		}
		aggExclusion = combineExclusionState(aggExclusion, rawFrames[i].Exclusion)
	}

	tPriv := time.Now()
	snap, scan, err := pol.FilterAndCompose(
		req,
		dispRevBefore,
		targetRevBefore,
		winBefore,
		modalBefore,
		rawFrames,
		captureStartedAt,
	)
	timings.privacyCompose = time.Since(tPriv)
	if err != nil {
		return snap, scan, aggExclusion, timings, err
	}
	return snap, scan, aggExclusion, timings, nil
}

func combineExclusionState(cur, next privacy.ExclusionState) privacy.ExclusionState {
	if cur == privacy.ExclusionFailed || next == privacy.ExclusionFailed {
		return privacy.ExclusionFailed
	}
	if cur == privacy.ExclusionUnknown {
		return next
	}
	if next == privacy.ExclusionFallbackMasked || cur == privacy.ExclusionFallbackMasked {
		return privacy.ExclusionFallbackMasked
	}
	if next == privacy.ExclusionConfigured || cur == privacy.ExclusionConfigured {
		return privacy.ExclusionConfigured
	}
	if next == privacy.ExclusionVerified && cur == privacy.ExclusionVerified {
		return privacy.ExclusionVerified
	}
	return privacy.ExclusionUnknown
}

func redactWindowSummary(w domain.WindowIdentity) RedactedWindowSummary {
	return RedactedWindowSummary{
		WindowID:      w.WindowID,
		PID:           w.PID,
		HasStartTime:  w.ProcessStartUnixNano > 0,
		AppID:         w.AppID,
		HasTitle:      w.Title != "",
		TitleLen:      len(w.Title),
		Integrity:     w.Integrity,
		IsModal:       w.IsModal,
		IsSecureInput: w.IsSecureInput,
		SensitiveApp:  w.SensitiveApp,
	}
}

func (o *Observer) mergedExcludePIDs(extra int) []int {
	cur := o.currentExcludePIDs()
	if extra <= 0 || slices.Contains(cur, extra) {
		return cur
	}
	return append(cur, extra)
}

func (o *Observer) updateTopologyRevision(displays []domain.DisplayInfo) uint64 {
	// Sort a copy by DisplayID so OS enumeration order changes do not spuriously bump DisplayRevision.
	sorted := slices.Clone(displays)
	slices.SortFunc(sorted, func(a, b domain.DisplayInfo) int {
		return strings.Compare(a.ID, b.ID)
	})

	h := sha256.New()
	for _, d := range sorted {
		fmt.Fprintf(h, "%s|%t|%.2f,%.2f,%.2f,%.2f|%.2f,%.2f,%.2f,%.2f|%.4f|%d;",
			d.ID, d.IsPrimary,
			d.PhysicalBounds.X, d.PhysicalBounds.Y, d.PhysicalBounds.Width, d.PhysicalBounds.Height,
			d.LogicalBounds.X, d.LogicalBounds.Y, d.LogicalBounds.Width, d.LogicalBounds.Height,
			d.ScaleFactor, d.RotationDegrees)
	}
	sum := hex.EncodeToString(h.Sum(nil))
	o.mu.Lock()
	if o.lastTopoHash != "" && o.lastTopoHash != sum {
		o.displayRev.Add(1)
	}
	o.lastTopoHash = sum
	rev := o.displayRev.Load()
	o.mu.Unlock()
	return rev
}

func (o *Observer) updateTargetRevision(win domain.WindowIdentity, modal *domain.WindowIdentity) uint64 {
	modalKey := "none"
	if modal != nil {
		modalKey = fmt.Sprintf("%s|%d|%d|%t|%t",
			modal.WindowID, modal.PID, modal.ProcessStartUnixNano, modal.IsModal, modal.SensitiveApp)
	}
	sum := fmt.Sprintf("%s|%d|%d|%s|%.1f,%.1f,%.1f,%.1f|%t|%t|%d|%s",
		win.WindowID, win.PID, win.ProcessStartUnixNano, win.AppID,
		win.Bounds.X, win.Bounds.Y, win.Bounds.Width, win.Bounds.Height,
		win.IsSecureInput, win.SensitiveApp, win.Integrity, modalKey)
	o.mu.Lock()
	if o.lastTargetHash != "" && o.lastTargetHash != sum {
		o.targetRev.Add(1)
	}
	o.lastTargetHash = sum
	rev := o.targetRev.Load()
	o.mu.Unlock()
	return rev
}

// matchDisplayByLogicalBounds resolves display ownership strictly in logical coordinate space
// without mixing logical and physical rectangles (preventing Retina + external display overlap bugs).
func matchDisplayByLogicalBounds(displays []domain.DisplayInfo, win domain.WindowIdentity) string {
	if !win.Bounds.Valid() {
		return ""
	}
	center := domain.Point{
		X: win.Bounds.X + win.Bounds.Width/2.0,
		Y: win.Bounds.Y + win.Bounds.Height/2.0,
	}
	for _, d := range displays {
		if d.LogicalBounds.Valid() && d.LogicalBounds.Contains(center) {
			return d.ID
		}
	}
	// If window center falls in a layout dead-zone between displays, choose display with largest intersection area.
	return largestIntersectionDisplay(displays, win.Bounds, true)
}

func matchDisplayByPhysicalBounds(displays []domain.DisplayInfo, win domain.WindowIdentity) string {
	if !win.Bounds.Valid() {
		return ""
	}
	center := domain.Point{
		X: win.Bounds.X + win.Bounds.Width/2.0,
		Y: win.Bounds.Y + win.Bounds.Height/2.0,
	}
	for _, d := range displays {
		if d.PhysicalBounds.Valid() && d.PhysicalBounds.Contains(center) {
			return d.ID
		}
	}
	return largestIntersectionDisplay(displays, win.Bounds, false)
}

func largestIntersectionDisplay(displays []domain.DisplayInfo, winBounds domain.Rect, useLogical bool) string {
	bestID := ""
	bestArea := 0.0
	for _, d := range displays {
		r := d.PhysicalBounds
		if useLogical {
			r = d.LogicalBounds
		}
		if !r.Valid() {
			continue
		}
		x0 := max(winBounds.X, r.X)
		y0 := max(winBounds.Y, r.Y)
		x1 := min(winBounds.X+winBounds.Width, r.X+r.Width)
		y1 := min(winBounds.Y+winBounds.Height, r.Y+r.Height)
		if x1 > x0 && y1 > y0 {
			area := (x1 - x0) * (y1 - y0)
			if area > bestArea {
				bestArea = area
				bestID = d.ID
			}
		}
	}
	return bestID
}

func (o *Observer) queryOwnSurfaces(ctx context.Context) ([]domain.Rect, bool) {
	o.mu.Lock()
	fn := o.ownSurfaces
	o.mu.Unlock()
	if fn == nil {
		return nil, false
	}
	return fn(ctx)
}
