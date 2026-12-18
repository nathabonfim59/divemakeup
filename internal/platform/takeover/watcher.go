package takeover

import (
	"context"
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/web-casa/divemakeup/internal/domain"
	"github.com/web-casa/divemakeup/internal/ports"
)

const (
	defaultHeartbeatInterval = 250 * time.Millisecond
	defaultHeartbeatTimeout  = 1500 * time.Millisecond
	defaultDoubleEscWindow   = 800 * time.Millisecond
	maxApprovalPauseTTL      = 60 * time.Second
	// MaxGentleMouseDeadZonePx and MaxGentleMouseDeadZoneDur strictly bound the opt-in
	// gentle pointer-jitter dead-zone so pointer takeover can NEVER be silently disabled (Codex P0-1).
	MaxGentleMouseDeadZonePx  = 24.0
	MaxGentleMouseDeadZoneDur = 250 * time.Millisecond
	rawEventQueueSize         = 256
	escUrgentQueueSize        = 16
)

var (
	// ErrTakeoverUnsupported indicates native low-level input monitoring is unavailable on this OS.
	ErrTakeoverUnsupported = errors.New("takeover: native physical input watcher not implemented on this OS in M0")

	// ErrTapPermissionDenied indicates OS denied EventTap / low-level hook installation (fail-closed).
	ErrTapPermissionDenied = errors.New("takeover: OS denied global input watcher permission (fail-closed)")

	// ErrNilSignalHandler indicates Start was called without an active takeover signal consumer.
	ErrNilSignalHandler = errors.New("takeover: non-nil signal handler is required")
)

// Options configures the Fail-Closed takeover watcher.
type Options struct {
	HeartbeatInterval time.Duration
	HeartbeatTimeout  time.Duration
	DoubleEscWindow   time.Duration
	// ExpectedSourceTag is an auxiliary correlation tag ONLY used while SetAutomationActive(true)
	// is active (never trusted as sole proof of identity). Escape keys ALWAYS trigger takeover.
	ExpectedSourceTag uint64
	OnHealthChange    func(healthy bool)
	NowFn             func() time.Time
}

// monitorStatus captures granular OS listener liveness reported by the native runner.
// A live message loop timer alone is NEVER sufficient: keyboard and pointer hooks must both be valid
// and no fault may be latched.
type monitorStatus struct {
	LoopAlive            bool
	KeyboardMonitorValid bool
	PointerMonitorValid  bool
	FaultReason          string
}

type nativeRunner interface {
	Run(ctx context.Context, emit func(rawInputEvent), report func(monitorStatus)) error
}

type rawInputKind uint8

const (
	rawKeyDown rawInputKind = iota + 1
	rawEscapeDown
	rawEscapeUp
	rawPointerMove
	rawMouseDrag
	rawMouseClick
	rawMouseWheel
)

type rawInputEvent struct {
	kind      rawInputKind
	sourceTag uint64
	isRepeat  bool
	hasPoint  bool
	point     domain.Point
	// pointUnknown marks a click whose screen position the platform cannot know (Linux evdev on
	// Wayland). See approvalExcludesPointer.
	pointUnknown bool
	detail       string
}

type watcherLifecycle uint8

const (
	stateStopped watcherLifecycle = iota
	stateStarting
	stateRunning
	stateStopping
)

// Watcher implements ports.TakeoverWatcher with granular native hook liveness tracking,
// serialized monotonic health notifications, non-blocking native hook ingestion, strict Esc
// edge detection, and clean restartable lifecycle management.
type Watcher struct {
	opts     Options
	runner   nativeRunner
	nowFn    func() time.Time
	baseTime time.Time

	// Atomic read-only snapshot fields consulted by side-effect-free Healthy().
	running            atomic.Bool
	loopAlive          atomic.Bool
	keyboardValid      atomic.Bool
	pointerValid       atomic.Bool
	faultLatched       atomic.Bool
	lastBeatOffsetNano atomic.Int64
	beatCount          atomic.Uint64

	automationActive atomic.Bool

	approvalMu         sync.RWMutex
	approvalUntil      time.Time
	approvalWindowRect domain.Rect

	// Bounded, opt-in gentle mouse micro-jitter dead-zone (default 0 = disabled, Codex P0-1).
	deadZoneMu        sync.Mutex
	deadZoneMaxPx     float64
	deadZoneMaxDur    time.Duration
	hasPointerBase    bool
	pointerBase       domain.Point
	dzWindowActive    bool
	dzAnchorPoint     domain.Point
	dzWindowStartedAt time.Time
	dzLastMoveAt      time.Time
	dzAccumulatedDist float64

	escMu     sync.Mutex
	escDown   bool
	lastEscAt time.Time

	// Lifecycle state protected by stateMu.
	stateMu    sync.Mutex
	lifecycle  watcherLifecycle
	generation uint64
	runDone    chan struct{}
	runCancel  context.CancelFunc

	// Serialized health publisher prevents out-of-order OnHealthChange(true/false) delivery.
	healthMu         sync.Mutex
	lastHealthSent   bool
	hasPublishedOnce bool
}

var _ ports.TakeoverWatcher = (*Watcher)(nil)

// New creates the host-platform takeover watcher (unhealthy until Start succeeds and all
// native keyboard + pointer monitors verify healthy).
func New(opts Options) *Watcher {
	return newWithRunner(newNativeRunner(), opts)
}

func newWithRunner(runner nativeRunner, opts Options) *Watcher {
	if opts.HeartbeatInterval <= 0 {
		opts.HeartbeatInterval = defaultHeartbeatInterval
	}
	if opts.HeartbeatTimeout <= 0 {
		opts.HeartbeatTimeout = defaultHeartbeatTimeout
	}
	if opts.DoubleEscWindow <= 0 {
		opts.DoubleEscWindow = defaultDoubleEscWindow
	}
	nowFn := opts.NowFn
	if nowFn == nil {
		nowFn = time.Now
	}
	w := &Watcher{
		opts:     opts,
		runner:   runner,
		nowFn:    nowFn,
		baseTime: nowFn(),
	}
	w.lastBeatOffsetNano.Store(-1)
	return w
}

// SetAutomationActive indicates whether the broker is actively injecting synthetic OS input.
// ExpectedSourceTag correlation is ONLY honored while this flag is true; Escape is NEVER filtered.
func (w *Watcher) SetAutomationActive(active bool) {
	w.automationActive.Store(active)
}

// SetApprovalInProgress pauses pointer-move takeover for at most ttl (clamped to 60s)
// while the isolated approval window awaits a deliberate user click.
// Escape, keyboard input, clicks, and wheel events remain armed at all times.
func (w *Watcher) SetApprovalInProgress(ttl time.Duration) {
	w.approvalMu.Lock()
	if ttl <= 0 {
		w.approvalUntil = time.Time{}
	} else {
		if ttl > maxApprovalPauseTTL {
			ttl = maxApprovalPauseTTL
		}
		w.approvalUntil = w.nowFn().Add(ttl)
	}
	w.approvalMu.Unlock()
}

// SetApprovalWindowRect registers the screen bounds of the isolated cmd/dive-approval window
// so deliberate pointer moves & primary clicks STRICTLY inside the approval dialog do not
// self-destruct the pending challenge while clicks outside or any keyboard/Esc input remain armed (ZCode H).
func (w *Watcher) SetApprovalWindowRect(rect domain.Rect) {
	w.approvalMu.Lock()
	w.approvalWindowRect = rect
	w.approvalMu.Unlock()
}

// ClearApprovalInProgress immediately resumes pointer-move takeover monitoring and clears approval bounds.
func (w *Watcher) ClearApprovalInProgress() {
	w.approvalMu.Lock()
	w.approvalUntil = time.Time{}
	w.approvalWindowRect = domain.Rect{}
	w.approvalMu.Unlock()
}

// SetGentleMouseDeadZone configures an optional, strictly bounded micro-jitter dead-zone for
// passive pointer-move events ONLY (default 0 = disabled).
// Passing maxPx <= 0 OR maxDur <= 0 disables the dead-zone fail-closed (Pi Shard 1 P2-5).
// Clamps maxPx <= MaxGentleMouseDeadZonePx (24px) and maxDur <= MaxGentleMouseDeadZoneDur (250ms).
// Drags, clicks, wheels, keys, Escape, missing coordinates, unknown baselines, and sustained or
// stepped slow drift ALWAYS fail closed and trigger immediate takeover (Codex P0-1, Pi Shard 1 P1-4).
func (w *Watcher) SetGentleMouseDeadZone(maxPx float64, maxDur time.Duration) {
	w.deadZoneMu.Lock()
	defer w.deadZoneMu.Unlock()
	if math.IsNaN(maxPx) || math.IsInf(maxPx, 0) || maxPx <= 0 || maxDur <= 0 {
		w.deadZoneMaxPx = 0
		w.deadZoneMaxDur = 0
		w.resetDeadZoneWindowLocked()
		return
	}
	if maxPx > MaxGentleMouseDeadZonePx {
		maxPx = MaxGentleMouseDeadZonePx
	}
	if maxDur > MaxGentleMouseDeadZoneDur {
		maxDur = MaxGentleMouseDeadZoneDur
	}
	w.deadZoneMaxPx = maxPx
	w.deadZoneMaxDur = maxDur
	w.resetDeadZoneWindowLocked()
}

// RecordPointerBaseline records a trusted pointer position (e.g. after synthetic automation move)
// so bounded dead-zone displacement can be measured accurately without guessing.
func (w *Watcher) RecordPointerBaseline(pt domain.Point) {
	if !pt.Valid() {
		return
	}
	w.deadZoneMu.Lock()
	w.hasPointerBase = true
	w.pointerBase = pt
	w.resetDeadZoneWindowLocked()
	w.deadZoneMu.Unlock()
}

// ResetDeadZoneOnEpochChange clears any active micro-jitter window on epoch revocation.
func (w *Watcher) ResetDeadZoneOnEpochChange() {
	w.deadZoneMu.Lock()
	w.hasPointerBase = false
	w.resetDeadZoneWindowLocked()
	w.deadZoneMu.Unlock()
}

func (w *Watcher) resetDeadZoneWindowLocked() {
	w.dzWindowActive = false
	w.dzAnchorPoint = domain.Point{}
	w.dzWindowStartedAt = time.Time{}
	w.dzLastMoveAt = time.Time{}
	w.dzAccumulatedDist = 0
}

func (w *Watcher) absorbWithinGentleDeadZone(now time.Time, ev rawInputEvent) bool {
	if ev.kind != rawPointerMove {
		return false
	}
	w.deadZoneMu.Lock()
	defer w.deadZoneMu.Unlock()
	if w.deadZoneMaxPx <= 0 {
		if ev.hasPoint && ev.point.Valid() {
			w.hasPointerBase = true
			w.pointerBase = ev.point
		}
		return false
	}
	// Fail closed on missing/invalid coordinates or unknown baseline.
	if !ev.hasPoint || !ev.point.Valid() || !w.hasPointerBase {
		if ev.hasPoint && ev.point.Valid() {
			w.hasPointerBase = true
			w.pointerBase = ev.point
		}
		w.resetDeadZoneWindowLocked()
		return false
	}

	step := math.Hypot(ev.point.X-w.pointerBase.X, ev.point.Y-w.pointerBase.Y)
	w.pointerBase = ev.point

	// Never silently reset the dead-zone window after quiet gaps (Pi Shard 1 P1-4): once an
	// epoch/automation baseline is recorded, cumulative physical displacement and total elapsed
	// time since the first physical pointer move are strictly bounded until explicit epoch reset
	// or new trusted automation baseline. Slow stepped drift (e.g. 20px every 600ms) MUST trigger!
	if !w.dzWindowActive {
		if step > w.deadZoneMaxPx {
			w.resetDeadZoneWindowLocked()
			return false
		}
		w.dzWindowActive = true
		w.dzAnchorPoint = ev.point
		w.dzWindowStartedAt = now
		w.dzLastMoveAt = now
		w.dzAccumulatedDist = step
		return true
	}

	elapsed := now.Sub(w.dzWindowStartedAt)
	if elapsed < 0 || elapsed > w.deadZoneMaxDur {
		w.resetDeadZoneWindowLocked()
		return false
	}
	w.dzAccumulatedDist += step
	anchorDisp := math.Hypot(ev.point.X-w.dzAnchorPoint.X, ev.point.Y-w.dzAnchorPoint.Y)
	w.dzLastMoveAt = now

	if w.dzAccumulatedDist > w.deadZoneMaxPx || anchorDisp > w.deadZoneMaxPx {
		w.resetDeadZoneWindowLocked()
		return false
	}
	return true
}

func (w *Watcher) approvalExcludesPointer(now time.Time, ev rawInputEvent) bool {
	w.approvalMu.RLock()
	until := w.approvalUntil
	rect := w.approvalWindowRect
	w.approvalMu.RUnlock()
	if until.IsZero() || !now.Before(until) {
		return false
	}
	if ev.kind == rawPointerMove {
		return true
	}
	if ev.kind == rawMouseClick && ev.hasPoint && rect.Valid() && rect.Contains(ev.point) {
		return true
	}
	// Where click positions cannot be known (Linux evdev on Wayland), a click while an approval is
	// pending cannot be told apart from the deliberate Approve/Reject click, so it is let through.
	// Nothing executes until the approval completes, and keyboard, Escape and wheel stay armed.
	if ev.kind == rawMouseClick && ev.pointUnknown && !ev.hasPoint {
		return true
	}
	return false
}

// BeatCount returns the number of validated healthy heartbeats observed in the current run.
func (w *Watcher) BeatCount() uint64 {
	return w.beatCount.Load()
}

// Healthy is a strictly side-effect-free query returning true ONLY when the watcher is running,
// the native loop, keyboard monitor, and pointer monitor are all valid, no fault is latched,
// and the latest heartbeat is within HeartbeatTimeout.
func (w *Watcher) Healthy() bool {
	if !w.running.Load() ||
		!w.loopAlive.Load() ||
		!w.keyboardValid.Load() ||
		!w.pointerValid.Load() ||
		w.faultLatched.Load() {
		return false
	}
	last := w.lastBeatOffsetNano.Load()
	if last < 0 {
		return false
	}
	elapsed := w.nowFn().Sub(w.baseTime) - time.Duration(last)
	return elapsed >= 0 && elapsed <= w.opts.HeartbeatTimeout
}

// Done returns a channel closed when the current (or most recent) run has fully cleaned up.
func (w *Watcher) Done() <-chan struct{} {
	w.stateMu.Lock()
	ch := w.runDone
	w.stateMu.Unlock()
	if ch == nil {
		closed := make(chan struct{})
		close(closed)
		return closed
	}
	return ch
}

// Wait blocks until all goroutines and native hooks from the active run have cleanly exited.
func (w *Watcher) Wait() {
	<-w.Done()
}

// Start launches the native watcher, decoupled event dispatcher, and liveness watchdog until ctx cancels.
// After full exit and cleanup (Wait), Start may be called again cleanly with a new generation.
func (w *Watcher) Start(ctx context.Context, onSignal func(ports.TakeoverSignal)) error {
	if onSignal == nil {
		return ErrNilSignalHandler
	}
	if ctx == nil {
		return errors.New("takeover: nil context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	w.stateMu.Lock()
	if w.lifecycle != stateStopped {
		w.stateMu.Unlock()
		return errors.New("takeover: watcher already running or stopping")
	}
	w.lifecycle = stateStarting
	w.generation++
	gen := w.generation
	runDone := make(chan struct{})
	runCtx, cancel := context.WithCancel(ctx)
	w.runDone = runDone
	w.runCancel = cancel
	w.stateMu.Unlock()

	// Reset per-run atomic flags cleanly before launching runner.
	w.running.Store(false)
	w.loopAlive.Store(false)
	w.keyboardValid.Store(false)
	w.pointerValid.Store(false)
	w.faultLatched.Store(false)
	w.lastBeatOffsetNano.Store(-1)
	w.beatCount.Store(0)
	w.escMu.Lock()
	w.escDown = false
	w.lastEscAt = time.Time{}
	w.escMu.Unlock()
	w.ResetDeadZoneOnEpochChange()

	rawCh := make(chan rawInputEvent, rawEventQueueSize)
	escCh := make(chan rawInputEvent, escUrgentQueueSize)
	healthCh := make(chan bool, 16)
	ready := make(chan struct{})
	var readyOnce sync.Once

	publishHealth := func(next bool) {
		w.healthMu.Lock()
		if w.hasPublishedOnce && w.lastHealthSent == next {
			w.healthMu.Unlock()
			return
		}
		w.hasPublishedOnce = true
		w.lastHealthSent = next
		// Non-blocking keep-latest push into ordered health channel.
		select {
		case healthCh <- next:
		default:
			select {
			case <-healthCh:
			default:
			}
			healthCh <- next
		}
		w.healthMu.Unlock()
	}

	latchFault := func(_ string) {
		if !w.isCurrentGen(gen) {
			return
		}
		w.faultLatched.Store(true)
		w.loopAlive.Store(false)
		publishHealth(false)
	}

	// Non-blocking native hook emitter: NEVER invokes user callbacks inline inside OS hooks!
	emitRaw := func(ev rawInputEvent) {
		if !w.isCurrentGen(gen) || runCtx.Err() != nil {
			return
		}
		if ev.kind == rawEscapeDown || ev.kind == rawEscapeUp {
			select {
			case escCh <- ev:
			default:
				// Even if Esc channel were saturated, latch fault immediately so broker stops fail-closed.
				latchFault("escape queue overflow")
			}
			return
		}
		select {
		case rawCh <- ev:
		default:
			// Never silently drop human input events; latch fault immediately (fail-closed).
			latchFault("raw input queue overflow")
		}
	}

	reportStatus := func(st monitorStatus) {
		if !w.isCurrentGen(gen) || runCtx.Err() != nil {
			return
		}
		if st.FaultReason != "" {
			w.loopAlive.Store(st.LoopAlive)
			w.keyboardValid.Store(st.KeyboardMonitorValid)
			w.pointerValid.Store(st.PointerMonitorValid)
			latchFault(st.FaultReason)
			return
		}
		if !st.LoopAlive || !st.KeyboardMonitorValid || !st.PointerMonitorValid {
			w.loopAlive.Store(st.LoopAlive)
			w.keyboardValid.Store(st.KeyboardMonitorValid)
			w.pointerValid.Store(st.PointerMonitorValid)
			latchFault("native monitor component invalid")
			return
		}
		// Faults are LATCHED: ordinary heartbeats CANNOT clear faultLatched automatically!
		if w.faultLatched.Load() {
			return
		}

		off := w.nowFn().Sub(w.baseTime)
		if off < 0 {
			off = 0
		}
		w.lastBeatOffsetNano.Store(int64(off))
		w.loopAlive.Store(true)
		w.keyboardValid.Store(true)
		w.pointerValid.Store(true)
		w.beatCount.Add(1)

		readyOnce.Do(func() {
			w.stateMu.Lock()
			if w.generation == gen && w.lifecycle == stateStarting && runCtx.Err() == nil {
				w.lifecycle = stateRunning
				w.running.Store(true)
				close(ready)
			}
			w.stateMu.Unlock()
		})
		if w.running.Load() && !w.faultLatched.Load() && runCtx.Err() == nil {
			publishHealth(true)
		}
	}

	var workers sync.WaitGroup

	// 1. Ordered health callback dispatcher (guarantees strictly monotonic delivery without reentrancy deadlocks).
	healthDone := make(chan struct{})
	go func() {
		defer close(healthDone)
		for h := range healthCh {
			if w.opts.OnHealthChange != nil {
				func() {
					defer func() {
						if recover() != nil {
							w.faultLatched.Store(true)
						}
					}()
					w.opts.OnHealthChange(h)
				}()
			}
		}
	}()

	// 2. Decoupled event dispatcher: prioritizes Escape channel and guards user callbacks with panic recovery.
	workers.Add(1)
	go func() {
		defer workers.Done()
		invokeSignal := func(sig ports.TakeoverSignal) {
			defer func() {
				if recover() != nil {
					latchFault("panic inside takeover signal handler")
				}
			}()
			onSignal(sig)
		}
		for {
			// Always drain high-priority Escape events first.
			select {
			case ev := <-escCh:
				if sig, ok := w.processRawEvent(ev); ok {
					invokeSignal(sig)
				}
				continue
			default:
			}
			select {
			case <-runCtx.Done():
				return
			case ev := <-escCh:
				if sig, ok := w.processRawEvent(ev); ok {
					invokeSignal(sig)
				}
			case ev := <-rawCh:
				if sig, ok := w.processRawEvent(ev); ok {
					invokeSignal(sig)
				}
			}
		}
	}()

	// 3. Watchdog goroutine: detects stale heartbeats and latches fault fail-closed.
	workers.Add(1)
	go func() {
		defer workers.Done()
		ticker := time.NewTicker(w.opts.HeartbeatInterval)
		defer ticker.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-ticker.C:
				if w.running.Load() && !w.Healthy() {
					latchFault("heartbeat timeout")
				}
			}
		}
	}()

	// 4. Native runner goroutine + unified cleanup coordinator.
	errCh := make(chan error, 1)
	go func() {
		err := w.runner.Run(runCtx, emitRaw, reportStatus)

		// Cancel runCtx on EVERY runner exit path so watchdog & dispatcher exit immediately with zero leaks.
		cancel()
		w.running.Store(false)
		w.loopAlive.Store(false)
		w.keyboardValid.Store(false)
		w.pointerValid.Store(false)
		publishHealth(false)

		workers.Wait()
		w.healthMu.Lock()
		close(healthCh)
		w.healthMu.Unlock()
		<-healthDone

		w.stateMu.Lock()
		if w.generation == gen {
			w.lifecycle = stateStopped
		}
		w.stateMu.Unlock()
		close(runDone)

		errCh <- err
	}()

	select {
	case <-ready:
		return nil
	case err := <-errCh:
		if err == nil {
			err = errors.New("takeover: native watcher exited before becoming ready")
		}
		return err
	case <-time.After(w.opts.HeartbeatTimeout):
		cancel()
		latchFault("startup heartbeat timeout")
		<-runDone
		return errors.New("takeover: timed out waiting for native watcher heartbeat")
	case <-ctx.Done():
		cancel()
		<-runDone
		return ctx.Err()
	}
}

func (w *Watcher) isCurrentGen(gen uint64) bool {
	w.stateMu.Lock()
	cur := w.generation == gen && (w.lifecycle == stateStarting || w.lifecycle == stateRunning)
	w.stateMu.Unlock()
	return cur
}

func (w *Watcher) processRawEvent(ev rawInputEvent) (ports.TakeoverSignal, bool) {
	now := w.nowFn()
	switch ev.kind {
	case rawEscapeUp:
		w.escMu.Lock()
		w.escDown = false
		w.escMu.Unlock()
		return ports.TakeoverSignal{}, false

	case rawEscapeDown:
		w.escMu.Lock()
		if ev.isRepeat || w.escDown {
			// Ignore key auto-repeat while Escape is held down; require distinct press edges.
			w.escMu.Unlock()
			return ports.TakeoverSignal{}, false
		}
		w.escDown = true
		delta := now.Sub(w.lastEscAt)
		isDouble := !w.lastEscAt.IsZero() && delta >= 0 && delta <= w.opts.DoubleEscWindow
		if isDouble {
			w.lastEscAt = time.Time{}
		} else {
			w.lastEscAt = now
		}
		w.escMu.Unlock()

		reason := domain.RevokeEscPause
		detail := "first Escape pause interrupt"
		if isDouble {
			reason = domain.RevokeEscTerminate
			detail = "double Escape terminate interrupt"
		}
		return ports.TakeoverSignal{
			Reason:     reason,
			Detail:     detail,
			ObservedAt: now.UTC(),
		}, true
	}

	// Only correlate ExpectedSourceTag while automation injection is actively running.
	if w.automationActive.Load() && w.opts.ExpectedSourceTag != 0 && ev.sourceTag == w.opts.ExpectedSourceTag {
		if ev.hasPoint && ev.point.Valid() {
			w.RecordPointerBaseline(ev.point)
		}
		return ports.TakeoverSignal{}, false
	}
	if w.approvalExcludesPointer(now, ev) {
		return ports.TakeoverSignal{}, false
	}
	if ev.kind == rawPointerMove && w.absorbWithinGentleDeadZone(now, ev) {
		return ports.TakeoverSignal{}, false
	}
	// Any non-absorbed event resets the dead-zone window immediately (fail-closed).
	w.deadZoneMu.Lock()
	w.resetDeadZoneWindowLocked()
	if ev.hasPoint && ev.point.Valid() {
		w.hasPointerBase = true
		w.pointerBase = ev.point
	}
	w.deadZoneMu.Unlock()

	detail := ev.detail
	if detail == "" {
		detail = "physical human input observed"
	}
	return ports.TakeoverSignal{
		Reason:     domain.RevokeHumanTakeover,
		Detail:     detail,
		ObservedAt: now.UTC(),
	}, true
}
