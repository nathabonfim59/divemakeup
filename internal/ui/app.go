package ui

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo"
	mygoui "github.com/egoist/mygo/ui"

	mygoadapter "github.com/web-casa/divemakeup/internal/adapters/mygo"
	"github.com/web-casa/divemakeup/internal/config"
	"github.com/web-casa/divemakeup/internal/control"
	"github.com/web-casa/divemakeup/internal/domain"
	"github.com/web-casa/divemakeup/internal/dsl"
	"github.com/web-casa/divemakeup/internal/engine/tutor"
	"github.com/web-casa/divemakeup/internal/media"
	"github.com/web-casa/divemakeup/internal/platform/observe"
	"github.com/web-casa/divemakeup/internal/privacy"
	"github.com/web-casa/divemakeup/internal/uiclient"
)

const (
	// DefaultTogglePTTHotkey registers via Carbon RegisterEventHotKey (macOS) / Win32 RegisterHotKey
	// (Windows) with zero Input Monitoring or Accessibility TCC prompts.
	DefaultTogglePTTHotkey = "CmdOrCtrl+Shift+Space"
	// DefaultEmergencyStopHotkey immediately ends the active session and clears overlays/audio.
	// Uses CmdOrCtrl+Alt+Shift+E so Windows never collides with Task Manager (Ctrl+Shift+Esc) (Audit P1-7).
	DefaultEmergencyStopHotkey = "CmdOrCtrl+Alt+Shift+E"
	maxMicBufferedFrames       = 6000 // ~120s @ 20ms safety ceiling
)

// DesktopAppOptions configures the M1 read-only Tutor desktop application.
type DesktopAppOptions struct {
	Lang                      Language
	LangExplicit              bool // True when -lang was explicitly passed on CLI; otherwise config.json UI.Language wins (Audit P1-10).
	ConfigPath                string
	AfterTCCRestart           bool
	ProviderOverride          string // Ephemeral CLI override (mock/qwen/gemini); NEVER written to config.json.
	SandboxID                 string // Optional startup offline sandbox (flyer_annotate/guide_finder/mock_form).
	EnableSelfPollutionMarker bool
	SmokeExit                 bool   // Strictly offline ProviderMock smoke check (zero disk/network touch) -> clean App.Quit.
	LauncherTicketPath        string // Optional one-shot RoleUI launcher control ticket (ADR-0004).
	LauncherTicketPointer     string // Optional non-secret pointer file to RoleUI launcher control ticket (zero-race).
	Logger                    *slog.Logger
}

// mygoPermissionAdapter narrows mygoadapter M1-only permission queries to SessionCore's interface.
type mygoPermissionAdapter struct{}

func (mygoPermissionAdapter) CheckAll() (control.PermissionSnapshot, error) {
	rep, err := mygoadapter.CheckAllM1Permissions()
	if err != nil {
		return control.PermissionSnapshot{
			ScreenRecording: string(mygoadapter.PermissionUnknown),
			Microphone:      string(mygoadapter.PermissionUnknown),
		}, err
	}
	return control.PermissionSnapshot{
		ScreenRecording: string(rep.ScreenRecording),
		Microphone:      string(rep.Microphone),
	}, nil
}

// mygoMicAdapter lazily opens mygoadapter.MicCapturer on first Start(sessionID, epoch) (never touching
// audio hardware prior to App.Run or user interaction; Pi P2-4), binds SessionID + Epoch provenance
// onto every tutor.AudioFrame (Pi P1-1), and aborts fail-closed if maxMicBufferedFrames is exceeded (Pi P2-9).
type mygoMicAdapter struct {
	mu           sync.Mutex
	capturer     *mygoadapter.MicCapturer
	onError      func(error)
	curSessionID string
	buf          []tutor.AudioFrame
	streamSink   chan tutor.AudioFrame
	capExceeded  bool
	closed       bool
	stopCh       chan struct{}
	flushCh      chan chan struct{}
	drainWg      sync.WaitGroup
}

func newMyGoMicAdapter(onError func(error)) *mygoMicAdapter {
	return &mygoMicAdapter{
		onError: onError,
		stopCh:  make(chan struct{}),
		flushCh: make(chan chan struct{}),
	}
}

func (a *mygoMicAdapter) appendFrameLocked(capHandle *mygoadapter.MicCapturer, fr mygoadapter.MicFrame) {
	if a.curSessionID == "" || a.capExceeded {
		return
	}
	af := tutor.AudioFrame{
		SessionID: a.curSessionID,
		Epoch:     fr.Epoch,
		PCM16:     fr.PCM16,
	}
	if a.streamSink != nil {
		// Production continuous Hands-Free streaming path: non-blocking forward to SessionCore consumer.
		select {
		case a.streamSink <- af:
		default:
		}
		return
	}
	if len(a.buf) >= maxMicBufferedFrames {
		// Fail closed on buffer cap: abort capture and drop buffered audio (never silently truncate; Pi P2-9).
		a.capExceeded = true
		a.buf = nil
		capHandle.Abort()
		return
	}
	a.buf = append(a.buf, af)
}

func (a *mygoMicAdapter) ensureOpenedLocked() error {
	if a.closed {
		return mygoadapter.ErrMicClosed
	}
	if a.capturer != nil {
		return nil
	}
	capHandle, err := mygoadapter.NewMicCapturer(mygoadapter.MicOptions{
		SampleRate: mygoadapter.DefaultMicSampleRate,
		HighPass:   true,
		OnError:    a.onError,
	})
	if err != nil {
		return err
	}
	a.capturer = capHandle
	a.drainWg.Add(1)
	go func() {
		defer a.drainWg.Done()
		// Codex P2-6: Single exclusive consumer for capHandle.Frames() preserving strict FIFO order
		// and synchronized flush barriers on StopAndCommit.
		for {
			select {
			case <-a.stopCh:
				return
			case ack := <-a.flushCh:
			drainAll:
				for {
					select {
					case fr, ok := <-capHandle.Frames():
						if !ok {
							close(ack)
							return
						}
						a.mu.Lock()
						a.appendFrameLocked(capHandle, fr)
						a.mu.Unlock()
					default:
						break drainAll
					}
				}
				close(ack)
			case fr, ok := <-capHandle.Frames():
				if !ok {
					return
				}
				a.mu.Lock()
				a.appendFrameLocked(capHandle, fr)
				a.mu.Unlock()
			}
		}
	}()
	return nil
}

func (a *mygoMicAdapter) Start(sessionID string, epoch uint64) error {
	if strings.TrimSpace(sessionID) == "" {
		return errors.New("mic: sessionID is required")
	}
	a.mu.Lock()
	if err := a.ensureOpenedLocked(); err != nil {
		a.mu.Unlock()
		return err
	}
	a.curSessionID = sessionID
	a.buf = nil
	if a.streamSink != nil {
		close(a.streamSink)
		a.streamSink = nil
	}
	a.capExceeded = false
	capHandle := a.capturer
	a.mu.Unlock()
	return capHandle.Start(epoch)
}

// StartHandsFreeStream implements HandsFreeStreamHandle for production continuous capture (v0.5.1 Codex P1).
func (a *mygoMicAdapter) StartHandsFreeStream(sessionID string, epoch uint64) (<-chan tutor.AudioFrame, error) {
	if strings.TrimSpace(sessionID) == "" {
		return nil, errors.New("mic: sessionID is required")
	}
	a.mu.Lock()
	if err := a.ensureOpenedLocked(); err != nil {
		a.mu.Unlock()
		return nil, err
	}
	if a.streamSink != nil {
		close(a.streamSink)
	}
	ch := make(chan tutor.AudioFrame, 64)
	a.curSessionID = sessionID
	a.buf = nil
	a.streamSink = ch
	a.capExceeded = false
	capHandle := a.capturer
	a.mu.Unlock()
	if err := capHandle.Start(epoch); err != nil {
		a.mu.Lock()
		if a.streamSink == ch {
			close(a.streamSink)
			a.streamSink = nil
			a.curSessionID = ""
		}
		a.mu.Unlock()
		return nil, err
	}
	return ch, nil
}

func (a *mygoMicAdapter) StopAndCommit() ([]tutor.AudioFrame, error) {
	a.mu.Lock()
	capHandle := a.capturer
	sid := a.curSessionID
	a.mu.Unlock()
	if capHandle == nil {
		return nil, nil
	}

	tail, err := capHandle.StopAndCommit()

	// Synchronize with the single Frames() consumer so every already-emitted 20ms frame is
	// appended in exact FIFO capture order BEFORE reading a.buf (Codex P2-6).
	ack := make(chan struct{})
	select {
	case a.flushCh <- ack:
		select {
		case <-ack:
		case <-a.stopCh:
		}
	case <-a.stopCh:
	}

	a.mu.Lock()
	capHit := a.capExceeded
	out := slices.Clone(a.buf)
	a.buf = nil
	a.curSessionID = ""
	a.capExceeded = false
	a.mu.Unlock()

	if capHit {
		return nil, ErrPTTBlockedSafety
	}
	if err != nil {
		return nil, err
	}
	if tail != nil && len(tail.PCM16) > 0 && sid != "" {
		out = append(out, tutor.AudioFrame{
			SessionID: sid,
			Epoch:     tail.Epoch,
			PCM16:     tail.PCM16,
		})
	}
	return out, nil
}

func (a *mygoMicAdapter) Abort() {
	a.mu.Lock()
	capHandle := a.capturer
	a.curSessionID = ""
	a.buf = nil
	if a.streamSink != nil {
		close(a.streamSink)
		a.streamSink = nil
	}
	a.capExceeded = false
	a.mu.Unlock()
	if capHandle != nil {
		capHandle.Abort()
	}
}

func (a *mygoMicAdapter) Close() error {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return nil
	}
	a.closed = true
	capHandle := a.capturer
	a.curSessionID = ""
	a.buf = nil
	if a.streamSink != nil {
		close(a.streamSink)
		a.streamSink = nil
	}
	close(a.stopCh)
	a.mu.Unlock()

	var err error
	if capHandle != nil {
		err = capHandle.Close()
		a.drainWg.Wait()
	}
	return err
}

// DesktopApp wires the M1 read-only Tutor desktop surfaces (LiveBar + per-display GPU ScreenOverlay +
// QuickInput + Settings + Onboarding + Tray + Carbon/Win32 GlobalShortcut) together with SessionCore.
// By design, this package NEVER imports internal/broker or any OS write-execution handle.
type DesktopApp struct {
	Epochs         *domain.EpochController
	State          *control.StateMachine
	LiveBar        *LiveBarState
	Overlay        *OverlayStore
	OverlayManager *OverlayManager
	QuickInput     *QuickInputState
	Settings       *SettingsState
	Onboarding     *OnboardingUIState
	Replay         *ReplayUIState
	SandboxPreview *SandboxPreviewState
	Dispatcher     *UIDispatcher
	Core           *SessionCore
	Parser         *dsl.StreamingCommandParser
	Tutor          *tutor.TutorEngine // Retained for offline FlyerAnnotate direct callers & backward compat.
	Logger         *slog.Logger

	opts             DesktopAppOptions
	primaryDisplayID string
	sandboxDisplayID string
	sandboxMu        sync.RWMutex
	sandboxInset     domain.Point

	ipcMu             sync.Mutex
	launcherClient    *uiclient.LauncherClient
	brokerClient      *uiclient.BrokerReadClient
	replayLoadGen     atomic.Uint64
	onboardingVisible atomic.Bool
	settingsVisible   atomic.Bool
	replayVisible     atomic.Bool
	sandboxVisible    atomic.Bool

	transcriptMu     sync.Mutex
	transcriptTurnID string
	transcriptBuf    strings.Builder

	// Codex P1-2 & P1-3: Single mutex serializing async mic open/release/abort/global-toggle transitions.
	pttStateMu     sync.Mutex
	liveBarPTTSeq  uint64
	liveBarOpening bool
	liveBarToken   uint64
	togglePTTSeq   uint64
	toggleOpening  bool
	toggleToken    uint64

	guidedToScreen atomic.Bool
	smokeErr       atomic.Value

	// Ordered latest-wins persistence for rapid UI preference switches (Codex P2-2).
	prefSaveMu              sync.Mutex
	langSeq                 atomic.Uint64
	themeSeq                atomic.Uint64
	onProtectionChangeFunc  atomic.Value // func(bool) invoked on main thread when HideWindowsFromScreenShare changes
	onLiveBarDockChangeFunc atomic.Value // func(config.LiveBarDock) invoked on main thread when UI.LiveBarDock changes

	stopOnce  sync.Once
	unsub     func()
	done      chan struct{}
	closeDone chan struct{}
}

// detectEnvLocales reads standard POSIX/Windows locale env vars without touching MyGo's main thread.
func detectEnvLocales() []string {
	var out []string
	for _, key := range []string{"LC_ALL", "LC_MESSAGES", "LANG", "LANGUAGE"} {
		if v := strings.TrimSpace(os.Getenv(key)); v != "" {
			for _, part := range strings.Split(v, ":") {
				if p := strings.TrimSpace(part); p != "" {
					out = append(out, p)
				}
			}
		}
	}
	return out
}

// NewDesktopApp creates the M0/M1 read-only desktop assembly with default options.
func NewDesktopApp(lang Language, enableSelfPollutionMarker bool, logger *slog.Logger) *DesktopApp {
	return NewDesktopAppWithOptions(DesktopAppOptions{
		Lang:                      lang,
		LangExplicit:              lang != "" && lang != LangSystem,
		EnableSelfPollutionMarker: enableSelfPollutionMarker,
		Logger:                    logger,
	})
}

// NewDesktopAppWithOptions constructs the full M1 Step 6A desktop application shell.
func NewDesktopAppWithOptions(opts DesktopAppOptions) *DesktopApp {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	initLang := ResolveEffectiveLanguage(opts.Lang, detectEnvLocales()...)
	if opts.LangExplicit {
		initLang = ResolveEffectiveLanguage(opts.Lang, detectEnvLocales()...)
	}

	epochs := domain.NewEpochController()
	initialEpoch := epochs.Current()
	sm := control.NewStateMachine(initialEpoch)
	disp := NewUIDispatcher()

	// --smoke-exit MUST NEVER read or overwrite user config.json / onboarding.json (Pi P1-4).
	var cfgStore *config.Store
	var onbStore *config.OnboardingStore
	if !opts.SmokeExit {
		if st, err := config.NewStore(opts.ConfigPath); err == nil {
			cfgStore = st
		}
		if p, err := config.OnboardingPathForConfig(opts.ConfigPath); err == nil {
			if st, err := config.NewOnboardingStore(p); err == nil {
				onbStore = st
			}
		}
	}

	// --smoke-exit MUST NEVER read or write the real OS Keychain (Codex P1-8).
	var secrets config.SecretStore
	if opts.SmokeExit {
		secrets = config.NewMemorySecretStore()
	} else {
		secrets = mygoadapter.NewSecretStore(config.DefaultServiceID)
	}

	// Production self-pollution scan mode (Pi P0-1):
	// When --self-pollution-marker=false, use MarkerScanOSExclusionOnly so normal desktop magenta
	// content never causes false SafetyStop while keeping OS exact-WindowID exclusion + OwnWindowRegions
	// masking + ExclusionFailed fail-closed intact.
	markerMode := privacy.MarkerScanOSExclusionOnly
	if opts.EnableSelfPollutionMarker {
		markerMode = privacy.MarkerScanDefault
	}
	obs := observe.New(observe.Options{
		Privacy: privacy.Policy{
			MarkerScanMode: markerMode,
		},
	})

	var audioSink tutor.AudioSink
	var playbackClock *media.PlaybackClock
	var playbackRef *media.PlaybackReference
	if sp, err := mygoadapter.NewStreamingPlayer(24000, 1, 60*time.Second, initialEpoch); err == nil {
		audioSink = sp
		playbackClock = sp.Clock()
		playbackRef = sp.PlaybackReference()
	}
	// Lazy mic adapter: does NOT open audio hardware until first BeginPTT (Pi P2-4).
	var appRef atomic.Pointer[DesktopApp]
	var micHandle MicCaptureHandle
	if !opts.SmokeExit {
		micHandle = newMyGoMicAdapter(func(err error) {
			if a := appRef.Load(); a != nil && a.Core != nil {
				a.Core.HandleMicHardwareError(err)
			}
		})
	}

	ovMgr := NewOverlayManager(initialEpoch, opts.EnableSelfPollutionMarker)
	// Codex P2-8: Pre-bind ALL 3 canonical sandboxes at startup so SandboxPreview subscribes cleanly on mount.
	var ov *OverlayStore
	for _, sb := range tutor.AllSandboxes() {
		st, _ := ovMgr.BindDisplay(sb.DisplayID, sb.LogicalSize, domain.Point{}, 0)
		if sb.DisplayID == tutor.SandboxFlyerDisplayID {
			ov = st
		}
	}

	sharedLang := mygoui.NewSignal(initLang)
	lb := NewLiveBarStateWithLang(sharedLang, initialEpoch)
	qi := NewQuickInputStateWithLang(sharedLang)

	app := &DesktopApp{
		Epochs:           epochs,
		State:            sm,
		LiveBar:          lb,
		Overlay:          ov,
		OverlayManager:   ovMgr,
		QuickInput:       qi,
		Dispatcher:       disp,
		Parser:           dsl.NewStreamingCommandParser(dsl.ModeTutorOnly),
		Logger:           opts.Logger,
		opts:             opts,
		sandboxDisplayID: tutor.SandboxFlyerDisplayID,
		done:             make(chan struct{}),
		closeDone:        make(chan struct{}),
	}
	appRef.Store(app)

	core := NewSessionCore(SessionCoreOptions{
		ConfigStore:     cfgStore,
		OnboardingStore: onbStore,
		Secrets:         secrets,
		Observer:        obs,
		Mic:             micHandle,
		Audio:           audioSink,
		PlaybackClock:   playbackClock,
		PlaybackRef:     playbackRef,
		Permissions:     mygoPermissionAdapter{},
		OverlayManager:  ovMgr,
		Epochs:          epochs,
		State:           sm,
		Logger:          opts.Logger,
		HostOS:          runtime.GOOS,
		MarkerEnabled:   opts.EnableSelfPollutionMarker,
		Callbacks: SessionCoreCallbacks{
			OnIssue: func(iss control.Issue) {
				// Avoid popping a redundant floating LiveBar permission card directly over the
				// Onboarding wizard when Onboarding already renders the exact advisory inline.
				if app.onboardingVisible.Load() && (iss.Code == control.IssueScreenPermissionRequired ||
					iss.Code == control.IssueScreenPermissionRestartNeeded ||
					iss.Code == control.IssueMicPermissionDenied) {
					return
				}
				cp := iss
				app.Dispatcher.Post(WindowRoleLiveBar, func() {
					app.LiveBar.SetIssue(&cp)
				})
			},
			OnIssueCleared: func() {
				app.Dispatcher.Post(WindowRoleLiveBar, func() {
					app.LiveBar.SetIssue(nil)
				})
			},
			OnPhaseChanged: func(phase control.SessionPhase, ep uint64) {
				if phase == control.SessionPhaseStopped || phase == control.SessionPhaseStoppedForSafety {
					app.transcriptMu.Lock()
					app.transcriptTurnID = ""
					app.transcriptBuf.Reset()
					app.transcriptMu.Unlock()
				}
				if app.Core != nil {
					if fn, ok := app.onProtectionChangeFunc.Load().(func(bool)); ok && fn != nil {
						fn(app.Core.Config().Privacy.HideWindowsFromScreenShare)
					}
				}
				app.Dispatcher.Post(WindowRoleLiveBar, func() {
					if ep > app.LiveBar.Epoch.Get() {
						app.LiveBar.Epoch.Set(ep)
					}
					if phase == control.SessionPhaseStopped || phase == control.SessionPhaseStoppedForSafety {
						app.LiveBar.SetTranscript("")
					}
					app.LiveBar.SetPhase(phase)
				})
			},
			OnPTTChanged: func(active bool, src PTTSource) {
				if !active {
					app.pttStateMu.Lock()
					switch src {
					case PTTSourceLiveBar:
						app.liveBarToken = 0
					case PTTSourceGlobalToggle:
						app.toggleToken = 0
					default:
						app.liveBarToken = 0
						app.toggleToken = 0
					}
					app.pttStateMu.Unlock()
				}
				app.Dispatcher.Post(WindowRoleLiveBar, func() {
					if app.LiveBar.Listening.Get() != active {
						app.LiveBar.Listening.Set(active)
					}
				})
			},
			OnTranscriptDelta: func(_ uint64, turnID, delta string) {
				if delta == "" {
					return
				}
				app.transcriptMu.Lock()
				if app.transcriptTurnID != turnID {
					app.transcriptTurnID = turnID
					app.transcriptBuf.Reset()
				}
				app.transcriptBuf.WriteString(delta)
				cur := app.transcriptBuf.String()
				app.transcriptMu.Unlock()
				app.Dispatcher.Post(WindowRoleLiveBar, func() {
					app.LiveBar.SetTranscript(cur)
				})
			},
			OnTranscriptDone: func(ep uint64, turnID, full string) {
				app.Logger.Info("tutor turn transcript done", "epoch", ep, "turn", turnID)
				if strings.TrimSpace(full) != "" {
					app.transcriptMu.Lock()
					app.transcriptTurnID = turnID
					app.transcriptBuf.Reset()
					app.transcriptBuf.WriteString(full)
					app.transcriptMu.Unlock()
					app.Dispatcher.Post(WindowRoleLiveBar, func() {
						app.LiveBar.SetTranscript(full)
					})
				}
			},
			OnSandboxVerified: func(res tutor.SandboxResult) {
				st := app.Core.OnboardingState()
				app.Dispatcher.Post(WindowRoleOnboarding, func() {
					if app.Onboarding != nil {
						app.Onboarding.SetCompletedSandboxes(st.CompletedSandboxes)
					}
				})
				app.Dispatcher.Post(WindowRoleSettings, func() {
					if app.Settings != nil {
						app.Settings.SetCompletedSandboxes(st.CompletedSandboxes)
					}
				})
				app.Dispatcher.Post(WindowRoleSandbox, func() {
					if app.SandboxPreview != nil && app.SandboxPreview.SandboxID.Get() == res.SandboxID && res.Passed {
						app.SandboxPreview.PassedText.Set("✓ " + copyFor(app.SandboxPreview.Lang.Get()).OnbSandboxPassed)
					}
				})
			},
		},
	})
	app.Core = core

	// Apply ephemeral CLI overrides in memory ONLY (never overwriting user's config.json; Pi P1-4).
	initCfg := core.Config()
	// Honor persisted UI.Language from config.json unless CLI explicitly passed -lang (Audit P1-10).
	if !opts.LangExplicit && !opts.SmokeExit {
		savedPref := NormalizeLanguagePref(initCfg.UI.Language)
		resolvedLang := ResolveEffectiveLanguage(savedPref, detectEnvLocales()...)
		sharedLang.Set(resolvedLang)
		lb.StatusText.Set(lb.effectiveStatusText(resolvedLang, lb.Phase.Get()))
	}
	if opts.SmokeExit {
		initCfg.Provider.Active = config.ProviderMock
		initCfg.Share.DefaultShareMode = domain.ShareDisabled
		initCfg.Share.AuthorizedDisplayIDs = []string{}
		_ = core.ApplyEphemeralConfig(initCfg)
	} else if opts.ProviderOverride != "" {
		cand := initCfg.Clone()
		cand.Provider.Active = config.ProviderID(strings.ToLower(strings.TrimSpace(opts.ProviderOverride)))
		if cand.Validate() == nil {
			initCfg = cand
			_ = core.ApplyEphemeralConfig(initCfg)
		}
	}

	// Always run ApplyStartupResume on non-smoke startup so stale PendingTCCRestart markers are consumed/expired (Pi P2-6).
	if !opts.SmokeExit {
		_, _ = core.ApplyStartupResume(opts.AfterTCCRestart)
	}

	keyConfigured := false
	if sk := initCfg.Provider.ActiveSecretKey(); sk != "" {
		if has, err := core.HasAPIKey(sk); err == nil {
			keyConfigured = has
		}
	}
	perms := control.PermissionSnapshot{
		ScreenRecording: string(mygoadapter.PermissionUnknown),
		Microphone:      string(mygoadapter.PermissionUnknown),
	}
	if !opts.SmokeExit {
		perms, _ = mygoPermissionAdapter{}.CheckAll()
	}
	app.Settings = NewSettingsState(sharedLang, initCfg, keyConfigured, nil)
	if opts.LangExplicit {
		app.Settings.LangPref.Set(NormalizeLanguagePref(string(opts.Lang)))
	}
	app.Onboarding = NewOnboardingUIState(sharedLang, core.OnboardingState(), perms)
	providerReadyInit := initCfg.Provider.Active != config.ProviderMock &&
		(keyConfigured || (initCfg.Provider.Active == config.ProviderCustom && config.IsLoopbackEndpoint(initCfg.Provider.CustomBaseURL)))
	app.Onboarding.ProviderReady.Set(providerReadyInit)
	app.SandboxPreview = NewSandboxPreviewState(sharedLang, ovMgr)
	app.Replay = NewReplayUIState(sharedLang, NewReplayStore())

	// Initialize per-window Glacier ThemeMode & ReduceMotion signals independently (never share
	// mutable Signal pointers across window owners; broadcast updates via UIDispatcher; Codex P1-1).
	initTheme := NormalizeThemeMode(initCfg.UI.Theme)
	app.LiveBar.Theme.Set(initTheme)
	app.LiveBar.ReduceMotion.Set(initCfg.UI.ReduceMotion)
	app.QuickInput.Theme.Set(initTheme)
	app.Onboarding.Theme.Set(initTheme)
	app.Onboarding.ReduceMotion.Set(initCfg.UI.ReduceMotion)
	app.SandboxPreview.Theme.Set(initTheme)
	app.Replay.Theme.Set(initTheme)
	app.Replay.ReduceMotion.Set(initCfg.UI.ReduceMotion)
	app.SandboxPreview.ReduceMotion.Set(initCfg.UI.ReduceMotion)
	app.Settings.ScreenPermStatus.Set(perms.ScreenRecording)
	app.Settings.MicPermStatus.Set(perms.Microphone)
	app.Settings.ShowRestartButton.Set(runtime.GOOS == "darwin" && !perms.ScreenGranted())
	app.Settings.SetCompletedSandboxes(core.OnboardingState().CompletedSandboxes)
	app.Replay.IsSharingActive = core.IsLiveSharingActive
	app.Replay.ExclusionVerifier = core.IsExclusionVerified
	app.Replay.OnSuspendSharing = core.SuspendSharingForReplay
	app.Replay.OnClearOverlay = func() {
		app.OverlayManager.ClearAll(app.Epochs.Current())
	}
	app.Replay.OnProjectAnnotations = func(cmds []dsl.AnnotationCommand) {
		ep := app.Epochs.Current()
		app.OverlayManager.ClearAll(ep)
		if len(cmds) == 0 {
			return
		}
		targetDisplay := app.primaryOverlayDisplayID()
		for _, cmd := range cmds {
			_ = app.OverlayManager.Apply(targetDisplay, ep, cmd)
		}
	}

	// Wire per-window UI context registration into UIDispatcher.
	lb.OnContext = func(ctx *mygoui.Context) { app.Dispatcher.RegisterContext(WindowRoleLiveBar, ctx) }
	qi.OnContext = func(ctx *mygoui.Context) { app.Dispatcher.RegisterContext(WindowRoleQuickInput, ctx) }
	app.Settings.OnContext = func(ctx *mygoui.Context) { app.Dispatcher.RegisterContext(WindowRoleSettings, ctx) }
	app.Onboarding.OnContext = func(ctx *mygoui.Context) { app.Dispatcher.RegisterContext(WindowRoleOnboarding, ctx) }
	app.Replay.OnContext = func(ctx *mygoui.Context) { app.Dispatcher.RegisterContext(WindowRoleReplay, ctx) }
	app.SandboxPreview.OnContext = func(ctx *mygoui.Context) { app.Dispatcher.RegisterContext(WindowRoleSandbox, ctx) }

	// Pre-start offline sandbox when requested, in SmokeExit, or when user config is still default ProviderMock.
	if opts.SmokeExit || opts.SandboxID != "" || initCfg.Provider.Active == config.ProviderMock {
		startSandbox := opts.SandboxID
		if startSandbox == "" {
			startSandbox = tutor.SandboxFlyerAnnotateID
		}
		if _, ok := tutor.SandboxByID(startSandbox); !ok {
			startSandbox = tutor.SandboxFlyerAnnotateID
		}
		if err := core.StartSandboxSession(context.Background(), startSandbox); err == nil {
			core.opMu.Lock()
			app.Tutor = core.activeEngine
			core.opMu.Unlock()
		}
	}

	// Non-blocking coalesced epoch revocation consumer.
	evCh, unsub := epochs.Subscribe()
	app.unsub = unsub
	go func() {
		defer close(app.closeDone)
		for {
			select {
			case <-app.done:
				return
			case ev, ok := <-evCh:
				if !ok {
					return
				}
				sm.OnEpochRevoked(ev.NewEpoch)
				ovMgr.ClearAll(ev.NewEpoch)
				app.Dispatcher.Post(WindowRoleLiveBar, func() {
					if ev.NewEpoch <= lb.Epoch.Get() {
						return
					}
					lb.Epoch.Set(ev.NewEpoch)
					lb.AbortListening()
				})
			}
		}
	}()

	lb.OnStartLive = func() {
		go func() {
			if err := app.Core.StartLiveSession(context.Background()); err != nil {
				app.Logger.Warn("start live session failed", "err", err)
			}
		}()
	}
	lb.OnInterrupt = func() {
		rep := app.Core.InterruptReply(control.StopSourceLiveBarButton, "user clicked Interrupt in LiveBar")
		app.Logger.Info("tutor reply interrupted", "epoch", rep.NewEpoch, "phase", rep.ResultPhase)
	}
	lb.OnStop = func() {
		rep := app.Core.StopSession(control.StopSourceLiveBarButton, "user clicked Stop in LiveBar")
		app.Logger.Info("tutor session stopped", "epoch", rep.NewEpoch, "phase", rep.ResultPhase)
		app.propagateEmergencyStop("LiveBar Stop button")
	}
	lb.OnTogglePTT = func(listening bool) {
		if listening {
			// Audit P1-4 & Codex P1-2: Open microphone hardware off the UI main thread with atomic
			// pttStateMu ownership so fast release/abort while opening NEVER leaks an open recording.
			app.pttStateMu.Lock()
			app.liveBarPTTSeq++
			mySeq := app.liveBarPTTSeq
			app.liveBarOpening = true
			app.pttStateMu.Unlock()

			go func(seq uint64) {
				tok, err := app.Core.BeginPTT(PTTSourceLiveBar)
				app.pttStateMu.Lock()
				if err != nil {
					if app.liveBarPTTSeq == seq {
						app.liveBarOpening = false
					}
					app.pttStateMu.Unlock()
					app.Dispatcher.Post(WindowRoleLiveBar, func() { lb.Listening.Set(false) })
					return
				}
				if app.liveBarPTTSeq != seq || !app.liveBarOpening {
					// User released or aborted before hardware finished opening: abort cleanly!
					app.pttStateMu.Unlock()
					app.Core.AbortPTT(PTTSourceLiveBar, tok, false)
					return
				}
				app.liveBarOpening = false
				app.liveBarToken = tok
				app.pttStateMu.Unlock()
			}(mySeq)
			return
		}

		app.pttStateMu.Lock()
		app.liveBarPTTSeq++
		app.liveBarOpening = false
		lbTok := app.liveBarToken
		app.liveBarToken = 0
		var gTok uint64
		if lbTok == 0 {
			// Audit P1-3: If Global Toggle is opening or active, clicking LiveBar PTT stops it cleanly.
			if app.toggleOpening {
				app.togglePTTSeq++
				app.toggleOpening = false
			}
			gTok = app.toggleToken
			app.toggleToken = 0
		}
		app.pttStateMu.Unlock()

		if lbTok != 0 {
			go func(t uint64) {
				_, _, _ = app.Core.CommitPTT(context.Background(), PTTSourceLiveBar, t)
			}(lbTok)
			return
		}
		if gTok != 0 {
			go func(t uint64) {
				_, _, _ = app.Core.CommitPTT(context.Background(), PTTSourceGlobalToggle, t)
			}(gTok)
		}
	}
	lb.OnAbortPTT = func() {
		app.pttStateMu.Lock()
		app.liveBarPTTSeq++
		app.liveBarOpening = false
		lbTok := app.liveBarToken
		app.liveBarToken = 0
		app.togglePTTSeq++
		app.toggleOpening = false
		gTok := app.toggleToken
		app.toggleToken = 0
		app.pttStateMu.Unlock()

		if lbTok != 0 {
			app.Core.AbortPTT(PTTSourceLiveBar, lbTok, false)
		}
		if gTok != 0 {
			app.Core.AbortPTT(PTTSourceGlobalToggle, gTok, false)
		}
	}

	refreshOnboardingProviderReady := func() {
		cfg := app.Core.Config()
		ready := false
		if cfg.Provider.Active != config.ProviderMock {
			if cfg.Provider.Active == config.ProviderCustom && config.IsLoopbackEndpoint(cfg.Provider.CustomBaseURL) {
				ready = true
			} else if sk := cfg.Provider.ActiveSecretKey(); sk != "" {
				if has, err := app.Core.HasAPIKey(sk); err == nil && has {
					ready = true
				}
			}
		}
		app.Dispatcher.Post(WindowRoleOnboarding, func() {
			if app.Onboarding != nil {
				app.Onboarding.ProviderReady.Set(ready)
			}
		})
	}

	// Wire Settings callbacks to SessionCore ReauthGate, Connectivity Probes & write-only SecretStore.
	app.Settings.OnTestConnection = func(cfg config.Config, draftKey []byte) (time.Duration, error) {
		return app.Core.TestProviderConnection(context.Background(), cfg, draftKey)
	}
	app.Settings.OnTestConnectionWithDraft = func(cfg config.Config, slot config.SecretKey, draftKey []byte, excludeDedicated bool) (time.Duration, error) {
		return app.Core.testProviderConnection(context.Background(), cfg, slot, draftKey, excludeDedicated)
	}
	app.Settings.OnTestConnectionCtx = func(ctx context.Context, cfg config.Config, slot config.SecretKey, draftKey []byte, excludeDedicated bool) (time.Duration, error) {
		return app.Core.testProviderConnection(ctx, cfg, slot, draftKey, excludeDedicated)
	}
	app.Settings.OnTestDecisionConnection = func(cfg config.Config, draftKey []byte) (time.Duration, error) {
		return app.Core.TestDecisionConnection(context.Background(), cfg, draftKey)
	}
	app.Settings.OnTestDecisionConnectionWithDraft = func(cfg config.Config, slot config.SecretKey, draftKey []byte, excludeDedicated bool) (time.Duration, error) {
		return app.Core.testDecisionConnection(context.Background(), cfg, slot, draftKey, excludeDedicated)
	}
	app.Settings.OnTestDecisionConnectionCtx = func(ctx context.Context, cfg config.Config, slot config.SecretKey, draftKey []byte, excludeDedicated bool) (time.Duration, error) {
		return app.Core.testDecisionConnection(ctx, cfg, slot, draftKey, excludeDedicated)
	}
	app.Settings.OnTestPlannerConnectionCtx = func(ctx context.Context, cfg config.Config, slot config.SecretKey, draftKey []byte, excludeDedicated bool) (time.Duration, error) {
		return app.Core.testPlannerConnection(ctx, cfg, slot, draftKey, excludeDedicated)
	}
	app.Settings.OnTestRoleEndpointCtx = func(ctx context.Context, slot config.SecretKey, protocol config.CustomProtocol, baseURL string, draftSlot config.SecretKey, draftKey []byte, excludeDedicated bool) (time.Duration, error) {
		return app.Core.TestRoleEndpointConnection(ctx, slot, protocol, baseURL, draftSlot, draftKey, excludeDedicated)
	}
	app.Settings.OnTestPlannerConnection = func(cfg config.Config, draftKey []byte) (time.Duration, error) {
		return app.Core.TestPlannerConnection(context.Background(), cfg, draftKey)
	}
	app.Settings.OnTestPlannerConnectionWithDraft = func(cfg config.Config, slot config.SecretKey, draftKey []byte, excludeDedicated bool) (time.Duration, error) {
		return app.Core.testPlannerConnection(context.Background(), cfg, slot, draftKey, excludeDedicated)
	}
	app.Settings.OnSaveKey = func(key config.SecretKey, rawBytes []byte) error {
		err := app.Core.SaveAPIKey(key, rawBytes)
		if err == nil {
			go refreshOnboardingProviderReady()
		}
		return err
	}
	app.Settings.OnClearKey = func(key config.SecretKey) error {
		err := app.Core.SaveAPIKey(key, nil)
		if err == nil {
			go refreshOnboardingProviderReady()
		}
		return err
	}
	app.Settings.OnCheckKey = func(key config.SecretKey) (bool, error) {
		if key == "" {
			return false, nil
		}
		return app.Core.HasAPIKey(key)
	}
	app.Settings.OnRefreshKeychain = func() {
		app.Core.InvalidateSecretCache()
	}
	app.Settings.OnProviderChanged = func(key config.SecretKey) bool {
		if key == "" {
			return false
		}
		has, err := app.Core.HasAPIKey(key)
		return err == nil && has
	}
	if !opts.SmokeExit {
		app.Settings.refreshAllKeyStatuses()
	}
	app.Settings.OnSaveConfig = func(cfg config.Config) error {
		_, _, err := app.Core.SaveConfig(cfg)
		if err == nil {
			app.broadcastTheme(NormalizeThemeMode(cfg.UI.Theme))
			app.broadcastReduceMotion(cfg.UI.ReduceMotion)
			if fn, ok := app.onProtectionChangeFunc.Load().(func(bool)); ok && fn != nil {
				fn(cfg.Privacy.HideWindowsFromScreenShare)
			}
			if fn, ok := app.onLiveBarDockChangeFunc.Load().(func(config.LiveBarDock)); ok && fn != nil {
				fn(cfg.UI.EffectiveLiveBarDock())
			}
			go refreshOnboardingProviderReady()
		}
		return err
	}
	if app.Settings.LocalLLM != nil {
		toSnap := func(st uiclient.LocalLLMStatus) LocalLLMSnapshot {
			return LocalLLMSnapshot{
				PackageFlavor:     st.PackageFlavor,
				RuntimeInstalled:  st.RuntimeInstalled,
				Running:           st.Running,
				LoopbackBaseURL:   st.LoopbackBaseURL,
				LoadedModelID:     st.LoadedModelID,
				ServedAlias:       st.ServedAlias,
				AcceleratorLabel:  st.AcceleratorLabel,
				DownloadedModels:  st.DownloadedModels,
				DownloadingID:     st.DownloadingID,
				DownloadPercent:   st.DownloadPercent,
				DownloadStatus:    st.DownloadStatus,
				ErrorText:         st.ErrorText,
				LauncherConnected: true,
			}
		}
		app.Settings.LocalLLM.OnRefreshStatus = func(ctx context.Context) (LocalLLMSnapshot, error) {
			app.ipcMu.Lock()
			lc := app.launcherClient
			app.ipcMu.Unlock()
			if lc == nil {
				return LocalLLMSnapshot{PackageFlavor: "thin", LauncherConnected: false}, nil
			}
			st, err := lc.LocalLLMStatus(ctx)
			if err != nil {
				return LocalLLMSnapshot{PackageFlavor: "thin", LauncherConnected: true}, err
			}
			return toSnap(st), nil
		}
		app.Settings.LocalLLM.OnDownloadModel = func(ctx context.Context, modelID string, useMirror bool) (LocalLLMSnapshot, error) {
			app.ipcMu.Lock()
			lc := app.launcherClient
			app.ipcMu.Unlock()
			if lc == nil {
				return LocalLLMSnapshot{PackageFlavor: "thin"}, errors.New("dive-launcher is required to download managed local models")
			}
			st, err := lc.LocalLLMDownload(ctx, modelID, useMirror)
			if err != nil {
				return LocalLLMSnapshot{PackageFlavor: "thin", LauncherConnected: true}, err
			}
			return toSnap(st), nil
		}
		app.Settings.LocalLLM.OnCancelDownload = func(ctx context.Context) (LocalLLMSnapshot, error) {
			app.ipcMu.Lock()
			lc := app.launcherClient
			app.ipcMu.Unlock()
			if lc == nil {
				return LocalLLMSnapshot{PackageFlavor: "thin"}, nil
			}
			st, err := lc.LocalLLMCancelDownload(ctx)
			if err != nil {
				return LocalLLMSnapshot{PackageFlavor: "thin", LauncherConnected: true}, err
			}
			return toSnap(st), nil
		}
		app.Settings.LocalLLM.OnStartEngine = func(ctx context.Context, modelID, customGGUF, customMMProj string, accel config.LocalAccelerator, port, contextSize int) (LocalLLMSnapshot, error) {
			app.ipcMu.Lock()
			lc := app.launcherClient
			app.ipcMu.Unlock()
			if lc == nil {
				return LocalLLMSnapshot{PackageFlavor: "thin"}, errors.New("dive-launcher is required to launch managed local llama-server")
			}
			st, err := lc.LocalLLMStart(ctx, modelID, customGGUF, customMMProj, string(accel), port, contextSize)
			if err != nil {
				return LocalLLMSnapshot{PackageFlavor: "thin", LauncherConnected: true}, err
			}
			return toSnap(st), nil
		}
		app.Settings.LocalLLM.OnStopEngine = func(ctx context.Context) (LocalLLMSnapshot, error) {
			app.ipcMu.Lock()
			lc := app.launcherClient
			app.ipcMu.Unlock()
			if lc == nil {
				return LocalLLMSnapshot{PackageFlavor: "thin"}, nil
			}
			st, err := lc.LocalLLMStop(ctx)
			if err != nil {
				return LocalLLMSnapshot{PackageFlavor: "thin", LauncherConnected: true}, err
			}
			return toSnap(st), nil
		}
	}

	return app
}

// StartOfflineSandbox starts the wired offline FlyerAnnotate TutorEngine session (idempotent).
func (a *DesktopApp) StartOfflineSandbox(ctx context.Context) error {
	return a.StartSandbox(ctx, tutor.SandboxFlyerAnnotateID)
}

// StartSandbox activates any of the 3 canonical offline sandboxes (flyer_annotate, guide_finder, mock_form).
func (a *DesktopApp) StartSandbox(ctx context.Context, sandboxID string) error {
	if a.Core.ActiveSandboxID() == sandboxID {
		a.Core.opMu.Lock()
		eng := a.Core.activeEngine
		a.Core.opMu.Unlock()
		if eng != nil && eng.Phase() != control.SessionPhaseStopped {
			return nil
		}
	}
	if err := a.Core.StartSandboxSession(ctx, sandboxID); err != nil {
		return err
	}
	a.Core.opMu.Lock()
	a.Tutor = a.Core.activeEngine
	a.Core.opMu.Unlock()
	if spec, ok := tutor.SandboxByID(sandboxID); ok {
		a.sandboxMu.Lock()
		a.sandboxDisplayID = spec.DisplayID
		a.sandboxMu.Unlock()
		if st, ok := a.OverlayManager.StoreFor(spec.DisplayID); ok {
			a.Overlay = st
		}
	}
	return nil
}

// SubmitSandboxPrompt submits a text prompt paired with a fresh synthetic sandbox observation.
func (a *DesktopApp) SubmitSandboxPrompt(ctx context.Context, text string) (string, error) {
	sandboxID := a.Core.ActiveSandboxID()
	if sandboxID == "" {
		sandboxID = tutor.SandboxFlyerAnnotateID
	}
	if err := a.StartSandbox(ctx, sandboxID); err != nil {
		return "", err
	}
	a.sandboxMu.RLock()
	inset := a.sandboxInset
	a.sandboxMu.RUnlock()
	return a.Core.SubmitTextTurn(ctx, text, inset)
}

// SubmitActivePrompt routes QuickInput prompts cleanly to whichever session is active:
//   - Active live desktop session -> Core.SubmitTextTurn (physical capture + cloud/mock provider);
//   - Active offline sandbox -> Core.SubmitTextTurn (synthetic sandbox observation);
//   - Stopped session -> starts configured live session if BYOK provider is active, else offline sandbox (Pi P1-3).
func (a *DesktopApp) SubmitActivePrompt(ctx context.Context, text string) (string, error) {
	a.sandboxMu.RLock()
	inset := a.sandboxInset
	a.sandboxMu.RUnlock()

	if _, active := a.Core.ActivePolicy(); active {
		return a.Core.SubmitTextTurn(ctx, text, inset)
	}
	cfg := a.Core.Config()
	if cfg.Provider.Active != config.ProviderMock {
		if err := a.Core.StartLiveSession(ctx); err != nil {
			return "", err
		}
		return a.Core.SubmitTextTurn(ctx, text, inset)
	}
	return a.SubmitSandboxPrompt(ctx, text)
}

// Close shuts down SessionCore, Dispatcher, read-only IPC clients, and epoch listeners cleanly.
func (a *DesktopApp) Close() {
	a.stopOnce.Do(func() {
		a.ipcMu.Lock()
		bc := a.brokerClient
		lc := a.launcherClient
		a.brokerClient = nil
		a.launcherClient = nil
		a.ipcMu.Unlock()
		if bc != nil {
			_ = bc.Close()
		}
		if lc != nil {
			_ = lc.Close()
		}
		if a.Core != nil {
			a.Core.SetExtraExcludePIDs(nil)
		}
		a.Dispatcher.Close()
		if a.Core != nil {
			a.Core.Close()
		}
		if a.unsub != nil {
			a.unsub()
		}
		close(a.done)
		<-a.closeDone
	})
}

func (a *DesktopApp) broadcastTheme(mode ThemeMode) {
	if a.Dispatcher == nil {
		return
	}
	a.Dispatcher.Post(WindowRoleLiveBar, func() {
		if a.LiveBar != nil && a.LiveBar.Theme != nil {
			a.LiveBar.Theme.Set(mode)
		}
	})
	a.Dispatcher.Post(WindowRoleQuickInput, func() {
		if a.QuickInput != nil && a.QuickInput.Theme != nil {
			a.QuickInput.Theme.Set(mode)
		}
	})
	a.Dispatcher.Post(WindowRoleOnboarding, func() {
		if a.Onboarding != nil && a.Onboarding.Theme != nil {
			a.Onboarding.Theme.Set(mode)
		}
	})
	a.Dispatcher.Post(WindowRoleSandbox, func() {
		if a.SandboxPreview != nil && a.SandboxPreview.Theme != nil {
			a.SandboxPreview.Theme.Set(mode)
		}
	})
	a.Dispatcher.Post(WindowRoleReplay, func() {
		if a.Replay != nil && a.Replay.Theme != nil {
			a.Replay.Theme.Set(mode)
		}
	})
}

func (a *DesktopApp) broadcastReduceMotion(on bool) {
	if a.Dispatcher == nil {
		return
	}
	a.Dispatcher.Post(WindowRoleLiveBar, func() {
		if a.LiveBar != nil && a.LiveBar.ReduceMotion != nil {
			a.LiveBar.ReduceMotion.Set(on)
		}
	})
	a.Dispatcher.Post(WindowRoleOnboarding, func() {
		if a.Onboarding != nil && a.Onboarding.ReduceMotion != nil {
			a.Onboarding.ReduceMotion.Set(on)
		}
	})
	a.Dispatcher.Post(WindowRoleReplay, func() {
		if a.Replay != nil && a.Replay.ReduceMotion != nil {
			a.Replay.ReduceMotion.Set(on)
		}
	})
	a.Dispatcher.Post(WindowRoleSandbox, func() {
		if a.SandboxPreview != nil && a.SandboxPreview.ReduceMotion != nil {
			a.SandboxPreview.ReduceMotion.Set(on)
		}
	})
}

func (a *DesktopApp) primaryOverlayDisplayID() string {
	a.sandboxMu.RLock()
	physID := a.primaryDisplayID
	sbID := a.sandboxDisplayID
	a.sandboxMu.RUnlock()
	if physID != "" {
		return physID
	}
	if sbID != "" {
		return sbID
	}
	return tutor.SandboxFlyerDisplayID
}

func (a *DesktopApp) propagateEmergencyStop(detail string) {
	a.ipcMu.Lock()
	bc := a.brokerClient
	lc := a.launcherClient
	a.ipcMu.Unlock()
	if bc == nil && lc == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		confirmed := false
		if bc != nil {
			res, err := bc.EmergencyStop(ctx, domain.RevokeEscTerminate, detail)
			if err == nil && res.CleanupErr == "" {
				confirmed = true
			} else {
				a.Logger.Warn("broker direct emergency stop failed; falling back to launcher", "err", err, "cleanup_err", res.CleanupErr)
			}
		}
		// Codex P2-01: Fall back to launcher emergency stop channel whenever direct broker call fails!
		if !confirmed && lc != nil {
			if _, err := lc.EmergencyStop(ctx); err == nil {
				confirmed = true
			} else {
				a.Logger.Warn("launcher fallback emergency stop failed", "err", err)
			}
		}
		if !confirmed {
			a.Dispatcher.Post(WindowRoleLiveBar, func() {
				a.LiveBar.ExecStatusHint.Set(copyFor(a.LiveBar.Lang.Get()).ExecErrEmergencyStop)
			})
		}
	}()
}

// formatExecEnableError translates secret-free structured broker/launcher exit tokens into
// actionable bilingual instructions for the user (Audit P0-9).
func formatExecEnableError(lang Language, err error) string {
	c := copyFor(lang)
	if err == nil {
		return c.ExecErrGeneric
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "macos_input_monitoring_required"):
		return c.ExecErrInputMonitoring
	case strings.Contains(msg, "macos_accessibility_required"):
		return c.ExecErrAccessibility
	case strings.Contains(msg, "os_execution_permission_required"):
		return c.ExecErrOSPermissions
	case strings.Contains(msg, "store_locked"):
		return c.ExecErrStoreLocked
	case strings.Contains(msg, "unsafe_db_path"):
		return c.ExecErrUnsafeDBPath
	default:
		return c.ExecErrGeneric
	}
}

// relaunchArgs preserves user flags compatible with BOTH dive-launcher and dive across macOS TCC relaunches,
// intentionally omitting stale single-use launcher IPC tickets and dive-only debug flags (Audit P1-2).
func (a *DesktopApp) relaunchArgs() []string {
	args := []string{"-after-tcc-restart"}
	if a.opts.LangExplicit && a.opts.Lang != "" {
		args = append(args, "-lang", string(a.opts.Lang))
	}
	if strings.TrimSpace(a.opts.ConfigPath) != "" {
		args = append(args, "-config", a.opts.ConfigPath)
	}
	if strings.TrimSpace(a.opts.ProviderOverride) != "" {
		args = append(args, "-provider", a.opts.ProviderOverride)
	}
	if strings.TrimSpace(a.opts.SandboxID) != "" {
		args = append(args, "-sandbox", a.opts.SandboxID)
	}
	return args
}

func buildOfflineSandboxReplaySteps(lang Language) (string, string, []ReplayStep) {
	sandboxes := tutor.AllSandboxes()
	steps := make([]ReplayStep, 0, len(sandboxes)*2)
	seq := 1
	for _, sb := range sandboxes {
		var cmds []dsl.AnnotationCommand
		for i, tgt := range sb.Targets {
			cx := tgt.LogicalRect.X + tgt.LogicalRect.Width/2
			cy := tgt.LogicalRect.Y + tgt.LogicalRect.Height/2
			cmds = append(cmds, dsl.AnnotationCommand{
				Op:     dsl.AnnotCircle,
				Points: []domain.Point{{X: cx, Y: cy}},
				Radius: 24,
				Color:  "blue",
				ID:     fmt.Sprintf("replay_%s_%d", sb.ID, i),
			})
		}
		sbTitle := sb.TitleEN
		if lang == LangZH || lang == LangZHTW {
			sbTitle = sb.TitleZH
		}
		steps = append(steps, ReplayStep{
			Seq:         seq,
			ActionID:    "sandbox-" + sb.ID,
			ActionKind:  "annotate",
			Summary:     fmt.Sprintf("%s (%d)", sbTitle, len(sb.Targets)),
			Outcome:     "verified",
			Verified:    true,
			LatencyMS:   1.2,
			Annotations: cmds,
		})
		seq++
	}
	return "offline-sandboxes", copyFor(lang).ReplayOfflineTitle, steps
}

func selectOverlayBounds(d mygo.Display) mygo.Rectangle {
	if d.WorkArea.Width > 0 && d.WorkArea.Height > 0 {
		return d.WorkArea
	}
	if d.Bounds.Width > 0 && d.Bounds.Height > 0 {
		return d.Bounds
	}
	return mygo.Rectangle{X: 0, Y: 0, Width: 1280, Height: 720}
}

// canonicalDisplayID aligns MyGo's Screen.Displays() identifier with internal/platform/observe's
// native capture display IDs on every OS:
//   - Windows: Win32 MONITORINFOEX.szDevice (`\\.\DISPLAY1` exposed as d.Label) (Audit P0-3)
//   - macOS/Linux: numeric CGDirectDisplayID / X11/Wayland ID
func canonicalDisplayID(goos string, id int64, label string) string {
	if strings.EqualFold(strings.TrimSpace(goos), "windows") {
		if clean := strings.TrimSpace(label); clean != "" {
			return clean
		}
	}
	return strconv.FormatInt(id, 10)
}

func displayIDString(d mygo.Display) string {
	return canonicalDisplayID(runtime.GOOS, d.ID, d.Label)
}

// Run launches the MyGo native GPU desktop event loop wired to all protected windows,
// dynamic multi-display Overlay rebuild, System Tray, and Carbon/Win32 GlobalShortcut.
func (a *DesktopApp) Run() error {
	defer a.Close()

	if !a.opts.SmokeExit {
		// Audit P1-1: Give Dive Makeup a single clean macOS Dock icon while dive-launcher stays LSUIElement
		// and dive-approval runs as ActivationPolicyAccessory.
		mygo.App.SetActivationPolicy(mygo.ActivationPolicyRegular)
		// Audit P1-2: Enforce single desktop instance; secondary launches forward focus to the existing window.
		if !mygo.App.RequestSingleInstanceLock() {
			a.Logger.Info("another Dive Makeup desktop instance is already running; handing off focus")
			return nil
		}
	}

	var quitting atomic.Bool
	offBeforeQuit := mygo.App.OnBeforeQuit(func(_ *mygo.QuitEvent) {
		quitting.Store(true)
		a.Settings.ClearDraft()
		mygo.GlobalShortcut.UnregisterAll()
	})
	defer offBeforeQuit()
	offQuitCanceled := mygo.App.OnQuitCanceled(func() {
		quitting.Store(false)
	})
	defer offQuitCanceled()

	mygo.App.WhenReady(func() {
		// Declare all 8 supported languages to MyGo so native OS locale matching works cross-platform.
		mygo.App.SetLanguages("en", "zh-Hans", "zh-Hant", "ja", "de", "ko", "es", "fr")
		queryOSLocales := func() []string {
			locs := mygo.App.PreferredLanguages()
			if cur := strings.TrimSpace(mygo.App.Locale()); cur != "" {
				locs = append(locs, cur)
			}
			locs = append(locs, detectEnvLocales()...)
			return locs
		}
		// Immediately sync UI language to OS preferred language whenever effective preference is "system"
		// (either persisted "system" when no -lang override, OR explicit "-lang system"; Astra R11/P3-1).
		if !a.opts.SmokeExit {
			followSystem := (!a.opts.LangExplicit && NormalizeLanguagePref(a.Core.Config().UI.Language) == LangSystem) ||
				(a.opts.LangExplicit && a.opts.Lang == LangSystem)
			if followSystem {
				osLang := ResolveSystemLanguage(queryOSLocales()...)
				a.LiveBar.Lang.Set(osLang)
				a.LiveBar.StatusText.Set(a.LiveBar.effectiveStatusText(osLang, a.LiveBar.Phase.Get()))
			}
		}

		// Set native Dock icon (macOS dev/bundled runs) and initialize window protection mode.
		if rawIcon := appIconPNGBytes(); len(rawIcon) > 0 {
			_ = mygo.App.Dock.SetIcon(rawIcon)
		}
		hideFromShare := a.Core.Config().Privacy.HideWindowsFromScreenShare

		// 1. LiveBar (non-focusing floating panel) anchored cleanly via ComputeLiveBarAnchor
		// respecting WorkArea-first semantics and macOS notch fallback inset (v0.5.1 Batch 1.4).
		liveOpts := LiveBarWindowOptions(a.LiveBar)
		computePrimaryLiveBarPos := func(dock config.LiveBarDock, w, h int) *mygo.Point {
			initDisplays := mygo.Screen.Displays()
			if len(initDisplays) == 0 {
				return nil
			}
			prim := initDisplays[0]
			for _, d := range initDisplays {
				if d.Primary {
					prim = d
					break
				}
			}
			waRect := domain.Rect{
				X: float64(prim.WorkArea.X), Y: float64(prim.WorkArea.Y),
				Width: float64(prim.WorkArea.Width), Height: float64(prim.WorkArea.Height),
			}
			boundsRect := domain.Rect{
				X: float64(prim.Bounds.X), Y: float64(prim.Bounds.Y),
				Width: float64(prim.Bounds.Width), Height: float64(prim.Bounds.Height),
			}
			pt := ComputeLiveBarAnchor(dock, float64(w), float64(h), waRect, boundsRect, runtime.GOOS)
			return &mygo.Point{X: int(pt.X), Y: int(pt.Y)}
		}
		if pos := computePrimaryLiveBarPos(a.Core.Config().UI.EffectiveLiveBarDock(), liveOpts.Width, liveOpts.Height); pos != nil {
			liveOpts.Position = pos
		}
		liveWin := mygo.NewWindow(liveOpts)
		applyWindowAppIcon(liveWin)
		applyNormalWindowProtection(liveWin, hideFromShare, false)
		liveWin.SetVisibleOnAllWorkspaces(true)
		a.onLiveBarDockChangeFunc.Store(func(dock config.LiveBarDock) {
			mygo.RunOnMain(func() {
				w, h := liveWin.Size()
				if w <= 0 {
					w = liveBarWindowWidth
				}
				if h <= 0 {
					h = liveBarCompactH
				}
				if pos := computePrimaryLiveBarPos(dock, w, h); pos != nil {
					liveWin.SetPosition(pos.X, pos.Y)
				}
			})
		})
		a.LiveBar.OnDesiredHeight = func(h int) {
			if h < liveBarCompactH {
				h = liveBarCompactH
			}
			liveWin.SetSize(liveBarWindowWidth, h)
		}
		a.LiveBar.OnHide = func() {
			liveWin.Hide()
		}
		a.LiveBar.OnQuit = func() {
			mygo.App.Quit()
		}
		liveWin.OnBlur(func() {
			a.Dispatcher.Post(WindowRoleLiveBar, func() {
				a.LiveBar.AbortListening()
				if a.LiveBar.MenuOpen != nil {
					a.LiveBar.MenuOpen.Set(false)
				}
			})
		})
		liveWin.OnHide(func() {
			a.Dispatcher.Post(WindowRoleLiveBar, func() {
				a.LiveBar.AbortListening()
				if a.LiveBar.MenuOpen != nil {
					a.LiveBar.MenuOpen.Set(false)
				}
			})
		})

		// 2. QuickInput window.
		inputWin := mygo.NewWindow(QuickInputWindowOptions(a.QuickInput))
		applyWindowAppIcon(inputWin)
		applyNormalWindowProtection(inputWin, hideFromShare, false)
		inputWin.OnBlur(func() {
			if quitting.Load() {
				return
			}
			inputWin.Hide()
		})
		inputWin.OnHide(func() {
			if a.Core != nil {
				a.Core.AbortMicIfOwnedBy(PTTSourceQuickInput)
			}
		})
		inputWin.OnClose(func(e *mygo.CloseEvent) {
			if a.Core != nil {
				a.Core.AbortMicIfOwnedBy(PTTSourceQuickInput)
			}
			if quitting.Load() {
				return
			}
			e.PreventDefault()
			inputWin.Hide()
		})

		// 3. Settings window (Password(true) key inputs + explicit SetContentProtection(true) + draft clear on close; Pi P1-5, P2-5).
		// Anchor cleanly below the always-on-top LiveBar on compact laptop displays (e.g. 1280x800) so LiveBar never overlaps Settings.
		settingsOpts := SettingsWindowOptions(a.Settings)
		if initDisplays := mygo.Screen.Displays(); len(initDisplays) > 0 {
			prim := initDisplays[0]
			for _, d := range initDisplays {
				if d.Primary {
					prim = d
					break
				}
			}
			wa := selectOverlayBounds(prim)
			topClearance := wa.Y + 96
			availH := (wa.Y + wa.Height) - topClearance - 16
			if availH >= 420 && settingsOpts.Height > availH {
				settingsOpts.Height = availH
			}
			sx := wa.X + (wa.Width-settingsOpts.Width)/2
			if sx < wa.X+12 {
				sx = wa.X + 12
			}
			sy := wa.Y + (wa.Height-settingsOpts.Height)/2
			if sy < topClearance {
				sy = topClearance
			}
			settingsOpts.Position = &mygo.Point{X: sx, Y: sy}
		}
		settingsWin := mygo.NewWindow(settingsOpts)
		applyWindowAppIcon(settingsWin)
		applyNormalWindowProtection(settingsWin, hideFromShare, false)
		settingsWin.OnHide(func() {
			a.settingsVisible.Store(false)
			if a.Core != nil {
				a.Core.AbortMicIfOwnedBy(PTTSourceSettings)
			}
			if a.Settings != nil {
				if a.Settings.V041 != nil {
					a.Settings.V041.CancelPendingUpdateCheck()
				}
				if a.Settings.LocalLLM != nil {
					a.Settings.LocalLLM.StopPolling()
				}
				a.Settings.ClearDraft()
			}
		})
		settingsWin.OnClose(func(e *mygo.CloseEvent) {
			a.settingsVisible.Store(false)
			if a.Core != nil {
				a.Core.AbortMicIfOwnedBy(PTTSourceSettings)
			}
			if a.Settings != nil {
				if a.Settings.V041 != nil {
					a.Settings.V041.CancelPendingUpdateCheck()
				}
				if a.Settings.LocalLLM != nil {
					a.Settings.LocalLLM.StopPolling()
				}
				a.Settings.ClearDraft()
			}
			if quitting.Load() {
				return
			}
			e.PreventDefault()
			settingsWin.Hide()
		})

		// 4. Onboarding wizard window with explicit SetContentProtection(true) (Pi P1-5).
		// Anchor cleanly below LiveBar on compact displays (1280x800) so LiveBar never covers the title bar.
		onbOpts := OnboardingWindowOptions(a.Onboarding)
		if initDisplays := mygo.Screen.Displays(); len(initDisplays) > 0 {
			prim := initDisplays[0]
			for _, d := range initDisplays {
				if d.Primary {
					prim = d
					break
				}
			}
			wa := selectOverlayBounds(prim)
			topClearance := wa.Y + 96
			ox := wa.X + (wa.Width-onbOpts.Width)/2
			if ox < wa.X+12 {
				ox = wa.X + 12
			}
			oy := wa.Y + (wa.Height-onbOpts.Height)/2
			if oy < topClearance {
				oy = topClearance
			}
			onbOpts.Position = &mygo.Point{X: ox, Y: oy}
		}
		onbWin := mygo.NewWindow(onbOpts)
		applyWindowAppIcon(onbWin)
		applyNormalWindowProtection(onbWin, hideFromShare, false)
		onbWin.OnHide(func() {
			a.onboardingVisible.Store(false)
		})
		onbWin.OnClose(func(e *mygo.CloseEvent) {
			a.onboardingVisible.Store(false)
			if quitting.Load() {
				return
			}
			e.PreventDefault()
			onbWin.Hide()
		})

		// 4b. Built-in 100% Native GPU Replay timeline window (capture-side exclusion + optional stealth).
		replayWin := NewReplayWindow(a.Replay)
		applyNormalWindowProtection(replayWin, hideFromShare, false)
		closeReplay := func() {
			a.replayVisible.Store(false)
			a.replayLoadGen.Add(1) // Invalidate any in-flight async Replay load (Codex P2-07).
			a.Core.SetReplayVisible(false)
			a.OverlayManager.ClearAll(a.Epochs.Current())
			replayWin.Hide()
		}
		replayWin.OnHide(func() {
			a.replayVisible.Store(false)
		})
		replayWin.OnClose(func(e *mygo.CloseEvent) {
			if quitting.Load() {
				return
			}
			e.PreventDefault()
			closeReplay()
		})
		a.Replay.OnClose = closeReplay

		// 4c. Interactive offline visual Sandbox Preview window (Audit P0-6).
		sandboxWin := mygo.NewWindow(SandboxWindowOptions(a.SandboxPreview))
		applyWindowAppIcon(sandboxWin)
		applyNormalWindowProtection(sandboxWin, hideFromShare, false)
		sandboxWin.OnHide(func() {
			a.sandboxVisible.Store(false)
		})
		sandboxWin.OnClose(func(e *mygo.CloseEvent) {
			a.sandboxVisible.Store(false)
			if quitting.Load() {
				return
			}
			e.PreventDefault()
			sandboxWin.Hide()
		})
		a.SandboxPreview.OnClose = func() {
			a.sandboxVisible.Store(false)
			sandboxWin.Hide()
		}

		// 5. Dynamic per-display Overlay windows with complete destroy + security-flag rebuild (Pi P1-7)
		// and on-demand Show/Hide so idle startup NEVER places a full-screen window over user apps.
		overlayWins := make(map[string]*mygo.Window)
		overlayStores := make(map[string]*OverlayStore)
		var overlayUnsubs []func()
		clearOverlaySubscriptions := func() {
			for _, unsub := range overlayUnsubs {
				if unsub != nil {
					unsub()
				}
			}
			overlayUnsubs = nil
		}
		bindOverlayWindow := func(did string, bounds mygo.Rectangle, st *OverlayStore) *mygo.Window {
			w := mygo.NewWindow(OverlayWindowOptions(did, bounds, st))
			applyOverlayWindowProtection(w, a.Core.Config().Privacy.HideWindowsFromScreenShare)
			w.SetVisibleOnAllWorkspaces(true)
			w.SetIgnoreMouseEvents(true)
			overlayWins[did] = w
			overlayStores[did] = st

			var shown atomic.Bool
			shown.Store(st.ShouldShow())
			var syncQueued atomic.Bool
			unsub := st.Subscribe(func() {
				if quitting.Load() {
					return
				}
				want := st.ShouldShow()
				if want == shown.Load() {
					return
				}
				if !syncQueued.CompareAndSwap(false, true) {
					return
				}
				mygo.RunOnMain(func() {
					syncQueued.Store(false)
					if quitting.Load() || overlayWins[did] != w {
						return
					}
					curWant := st.ShouldShow()
					if curWant == shown.Load() {
						return
					}
					if curWant {
						applyOverlayWindowProtection(w, a.Core.Config().Privacy.HideWindowsFromScreenShare)
						w.SetVisibleOnAllWorkspaces(true)
						w.SetIgnoreMouseEvents(true)
						w.Show()
						shown.Store(true)
					} else {
						w.Hide()
						shown.Store(false)
					}
				})
			})
			overlayUnsubs = append(overlayUnsubs, unsub)
			return w
		}

		// Broadcast Privacy.HideWindowsFromScreenShare / live-sharing protection changes live,
		// deduplicated on (hide, liveAct) and skipped once quitting starts (ZCode P2-1 / Pi S2 P2-9).
		var protMu sync.Mutex
		lastProtInit := false
		lastProtHide := hideFromShare
		lastProtLive := false
		a.onProtectionChangeFunc.Store(func(hide bool) {
			if quitting.Load() {
				return
			}
			liveAct := a.Core.IsLiveSharingActive()
			protMu.Lock()
			if lastProtInit && lastProtHide == hide && lastProtLive == liveAct {
				protMu.Unlock()
				return
			}
			lastProtInit = true
			lastProtHide = hide
			lastProtLive = liveAct
			protMu.Unlock()
			done := make(chan struct{})
			go func() {
				mygo.RunOnMain(func() {
					defer close(done)
					if quitting.Load() {
						return
					}
					for _, nw := range []*mygo.Window{liveWin, inputWin, settingsWin, onbWin, replayWin, sandboxWin} {
						applyNormalWindowProtection(nw, hide, liveAct)
					}
					for _, ow := range overlayWins {
						applyOverlayWindowProtection(ow, hide)
					}
				})
			}()
			select {
			case <-done:
			case <-time.After(1 * time.Second):
			}
		})

		// Where Dive's own surfaces are on screen, for capture backends that cannot exclude them
		// (Linux Wayland): the LiveBar and QuickInput layer surfaces and what each overlay drew.
		// Read on the main thread; a slow main thread yields ok=false, which keeps the capture
		// from being treated as masked rather than blocking it.
		a.Core.SetOwnSurfacesProvider(func(ctx context.Context) ([]domain.Rect, bool) {
			ch := make(chan []domain.Rect, 1)
			go mygo.RunOnMain(func() {
				if quitting.Load() {
					return
				}
				var rects []domain.Rect
				for _, w := range []*mygo.Window{liveWin, inputWin} {
					if w != nil && w.IsVisible() {
						b := w.Bounds()
						rects = append(rects, domain.Rect{X: float64(b.X), Y: float64(b.Y), Width: float64(b.Width), Height: float64(b.Height)})
					}
				}
				now := time.Now()
				for did, w := range overlayWins {
					st := overlayStores[did]
					if w == nil || st == nil {
						continue
					}
					b := w.Bounds()
					for _, r := range st.PaintedMasks(now, w.IsVisible()) {
						r.X += float64(b.X)
						r.Y += float64(b.Y)
						rects = append(rects, r)
					}
				}
				ch <- rects
			})
			select {
			case r := <-ch:
				return r, true
			case <-ctx.Done():
				return nil, false
			case <-time.After(400 * time.Millisecond):
				return nil, false
			}
		})

		// Post-runloop Keychain refresh: ensures macOS Keychain is queried AFTER Cocoa NSApplication
		// has finished launching so saved API keys never falsely report "Not Set" on reopen.
		if !a.opts.SmokeExit {
			go func() {
				a.Core.InvalidateSecretCache()
				a.Dispatcher.Post(WindowRoleSettings, func() {
					if a.Settings != nil {
						a.Settings.refreshAllKeyStatuses()
					}
				})
			}()
		}

		rebuildOverlaysOnMain := func() {
			clearOverlaySubscriptions()
			for id, w := range overlayWins {
				if w != nil {
					w.Destroy()
				}
				delete(overlayWins, id)
				delete(overlayStores, id)
			}

			displays := mygo.Screen.Displays()
			geoms := make([]tutor.OverlayGeometry, 0, len(displays)+3)
			choices := make([]DisplayChoice, 0, len(displays))

			var primaryBounds mygo.Rectangle
			var primaryInset domain.Point
			if len(displays) > 0 {
				prim := displays[0]
				for _, d := range displays {
					if d.Primary {
						prim = d
						break
					}
				}
				primaryBounds = selectOverlayBounds(prim)
				primaryInset = domain.Point{
					X: float64(primaryBounds.X - prim.Bounds.X),
					Y: float64(primaryBounds.Y - prim.Bounds.Y),
				}
				a.sandboxMu.Lock()
				a.sandboxInset = primaryInset
				a.primaryDisplayID = displayIDString(prim)
				a.sandboxMu.Unlock()
			} else {
				primaryBounds = mygo.Rectangle{X: 0, Y: 0, Width: tutor.SandboxFlyerWidth, Height: tutor.SandboxFlyerHeight}
				a.sandboxMu.Lock()
				a.primaryDisplayID = ""
				a.sandboxMu.Unlock()
			}

			for _, sb := range tutor.AllSandboxes() {
				geoms = append(geoms, tutor.OverlayGeometry{
					DisplayID:    sb.DisplayID,
					LogicalSize:  sb.LogicalSize,
					OverlayInset: primaryInset,
				})
			}

			for _, d := range displays {
				did := displayIDString(d)
				ovBounds := selectOverlayBounds(d)
				inset := domain.Point{
					X: float64(ovBounds.X - d.Bounds.X),
					Y: float64(ovBounds.Y - d.Bounds.Y),
				}
				geoms = append(geoms, tutor.OverlayGeometry{
					DisplayID:    did,
					LogicalSize:  domain.Size{Width: float64(d.Bounds.Width), Height: float64(d.Bounds.Height)},
					OverlayInset: inset,
				})
				lbl := strings.TrimSpace(d.Label)
				if lbl == "" {
					lbl = fmt.Sprintf("Display %s (%dx%d)", did, d.Bounds.Width, d.Bounds.Height)
				}
				choices = append(choices, DisplayChoice{ID: did, Label: lbl, Primary: d.Primary})
			}

			a.Core.HandleDisplaysChanged(geoms)
			a.Settings.SetDisplays(choices)

			if len(displays) == 0 {
				if st, ok := a.OverlayManager.StoreFor(tutor.SandboxFlyerDisplayID); ok {
					a.Overlay = st
					bindOverlayWindow(tutor.SandboxFlyerDisplayID, primaryBounds, st)
				}
				return
			}
			for _, d := range displays {
				did := displayIDString(d)
				st, ok := a.OverlayManager.StoreFor(did)
				if !ok {
					continue
				}
				ovBounds := selectOverlayBounds(d)
				bindOverlayWindow(did, ovBounds, st)
				if d.Primary {
					a.Overlay = st
					a.sandboxMu.Lock()
					a.primaryDisplayID = did
					a.sandboxMu.Unlock()
				}
			}
		}

		rebuildOverlaysOnMain()
		_ = mygo.Screen.OnDisplaysChanged(func() {
			rebuildOverlaysOnMain()
		})

		var refreshPermissionsUI func(explicitRecheck bool)
		openControlCenter := func(tab SettingsTab) {
			cfg := a.Core.Config()
			keySet := a.Settings.KeyConfigured != nil && a.Settings.KeyConfigured.Get()
			a.Settings.SyncFromConfig(cfg, keySet)
			if a.Settings.ActiveTab != nil {
				a.Settings.ActiveTab.Set(tab)
			}
			a.Settings.SetCompletedSandboxes(a.Core.OnboardingState().CompletedSandboxes)
			if tab == TabScreenPerms && refreshPermissionsUI != nil {
				refreshPermissionsUI(false)
			}
			// Async Keychain cache invalidation & refresh so opening Settings never blocks UI thread (Pi S2 P2-8).
			if !a.opts.SmokeExit {
				go func() {
					a.Core.InvalidateSecretCache()
					a.Dispatcher.Post(WindowRoleSettings, func() {
						if a.Settings != nil {
							a.Settings.refreshAllKeyStatuses()
						}
					})
				}()
			}
			if tab == TabModels && a.Settings != nil && a.Settings.LocalLLM != nil && !a.opts.SmokeExit {
				sec := a.Settings.LocalLLM
				prevSnap := sec.Snapshot()
				gen := sec.NextSnapshotGen()
				go func() {
					pCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
					defer cancel()
					snap := prevSnap
					if sec.OnRefreshStatus != nil {
						if s, err := sec.OnRefreshStatus(pCtx); err == nil {
							snap = s
						}
					}
					olOK, olModels, lmOK, lmModels := ProbeExternalLocalServers(pCtx)
					snap.OllamaReachable = olOK
					snap.OllamaModels = olModels
					snap.LMStudioReachable = lmOK
					snap.LMStudioModels = lmModels
					a.Dispatcher.Post(WindowRoleSettings, func() {
						if a.Settings != nil && a.Settings.LocalLLM != nil {
							a.Settings.LocalLLM.SetSnapshotIfLatest(gen, snap)
							if snap.DownloadingID != "" {
								a.Settings.LocalLLM.StartDownloadPolling(func(fn func()) {
									a.Dispatcher.Post(WindowRoleSettings, fn)
								})
							}
						}
					})
				}()
			}
			settingsWin.SetTitle(copyFor(a.Settings.Lang.Get()).SettingsTitle)
			a.settingsVisible.Store(true)
			settingsWin.Show()
			settingsWin.Focus()
		}
		openSettings := func() {
			openControlCenter(TabModels)
		}
		openAbout := func() {
			openControlCenter(TabAbout)
		}
		openOnboarding := func() {
			a.onboardingVisible.Store(true)
			onbWin.SetTitle(copyFor(a.Onboarding.Lang.Get()).OnbTitle)
			onbWin.Show()
			onbWin.Focus()
		}
		openReplay := func() {
			gen := a.replayLoadGen.Add(1)
			a.ipcMu.Lock()
			bc := a.brokerClient
			a.ipcMu.Unlock()
			showReplayOnUI := func(taskID, title string, steps []ReplayStep) {
				if a.replayLoadGen.Load() != gen {
					return
				}
				// Codex P1-1 / P1-25 / P2-07: Mark Replay visible under opMu FIRST so no concurrent
				// StartLiveSession can begin while RefreshFromStore validates capture exclusion.
				// If RefreshFromStore fails closed, roll back replayVisible to false and keep hidden!
				a.Core.SetReplayVisible(true)
				a.Replay.Store.Load(taskID, title, steps)
				if !a.Replay.RefreshFromStore() {
					a.Core.SetReplayVisible(false)
					replayWin.Hide()
					return
				}
				a.Replay.TaskHeader.Set(title)
				a.replayVisible.Store(true)
				replayWin.Show()
				replayWin.Focus()
			}
			if bc == nil {
				tid, title, steps := buildOfflineSandboxReplaySteps(a.Replay.Lang.Get())
				a.Dispatcher.Post(WindowRoleReplay, func() { showReplayOnUI(tid, title, steps) })
				return
			}
			go func(client *uiclient.BrokerReadClient) {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				tasks, err := client.ListTasks(ctx, 20)
				if err != nil {
					a.Logger.Warn("load broker tasks for replay failed", "err", err)
					a.Dispatcher.Post(WindowRoleReplay, func() {
						showReplayOnUI("error", copyFor(a.Replay.Lang.Get()).ReplayBrokerUnavail, nil)
					})
					return
				}
				if len(tasks) == 0 {
					tid, title, steps := buildOfflineSandboxReplaySteps(a.Replay.Lang.Get())
					a.Dispatcher.Post(WindowRoleReplay, func() { showReplayOnUI(tid, title, steps) })
					return
				}
				latest := tasks[0]
				page, err := client.ListTaskSteps(ctx, latest.ID, 0, 50)
				if err != nil {
					a.Logger.Warn("load broker task steps for replay failed", "err", err)
					a.Dispatcher.Post(WindowRoleReplay, func() {
						showReplayOnUI("error", copyFor(a.Replay.Lang.Get()).ReplayLoadFailed, nil)
					})
					return
				}
				steps := make([]ReplayStep, 0, len(page.Steps))
				for _, st := range page.Steps {
					steps = append(steps, ReplayStep{
						Seq:         st.Seq,
						ActionID:    st.ActionID,
						ActionKind:  st.ActionKind,
						Summary:     st.Summary,
						Outcome:     st.Outcome,
						Verified:    st.Verified,
						LatencyMS:   st.LatencyMS,
						Annotations: st.Annotations,
					})
				}
				header := fmt.Sprintf("%s [%s]", latest.Title, latest.Status)
				if page.HasMore {
					header += " (+more)"
				}
				a.Dispatcher.Post(WindowRoleReplay, func() { showReplayOnUI(latest.ID, header, steps) })
			}(bc)
		}
		refreshPermissionsUI = func(explicitRecheck bool) {
			go func() {
				perms, _ := mygoPermissionAdapter{}.CheckAll()
				ts := time.Now().Format("15:04:05")
				needsRestart := runtime.GOOS == "darwin" && !perms.ScreenGranted()
				a.Dispatcher.Post(WindowRoleOnboarding, func() {
					a.Onboarding.ScreenPermStatus.Set(perms.ScreenRecording)
					a.Onboarding.MicPermStatus.Set(perms.Microphone)
					// Always show macOS "Restart to Apply" when Screen Recording is ungranted
					// so users who already toggled the switch in System Settings are NEVER stuck.
					a.Onboarding.ShowRestartButton.Set(needsRestart)
					c := copyFor(a.Onboarding.Lang.Get())
					if perms.ScreenGranted() {
						if explicitRecheck || strings.TrimSpace(a.Onboarding.StatusMessage.Get()) != "" {
							a.Onboarding.StatusMessage.Set(fmt.Sprintf("[%s] %s", ts, c.OnbRecheckGranted))
						}
					} else if explicitRecheck {
						if runtime.GOOS == "darwin" {
							a.Onboarding.StatusMessage.Set(fmt.Sprintf("[%s] %s", ts, c.OnbRecheckNeedsRestart))
						} else {
							a.Onboarding.StatusMessage.Set(fmt.Sprintf("[%s] %s", ts, c.OnbRecheckStillDenied))
						}
					}
				})
				a.Dispatcher.Post(WindowRoleSettings, func() {
					if a.Settings == nil {
						return
					}
					a.Settings.ScreenPermStatus.Set(perms.ScreenRecording)
					a.Settings.MicPermStatus.Set(perms.Microphone)
					a.Settings.ShowRestartButton.Set(needsRestart)
					c := copyFor(a.Settings.Lang.Get())
					if perms.ScreenGranted() {
						if explicitRecheck || strings.TrimSpace(a.Settings.PermStatusMsg.Get()) != "" {
							a.Settings.PermStatusMsg.Set(fmt.Sprintf("[%s] %s", ts, c.OnbRecheckGranted))
						}
					} else if explicitRecheck {
						if runtime.GOOS == "darwin" {
							a.Settings.PermStatusMsg.Set(fmt.Sprintf("[%s] %s", ts, c.OnbRecheckNeedsRestart))
						} else {
							a.Settings.PermStatusMsg.Set(fmt.Sprintf("[%s] %s", ts, c.OnbRecheckStillDenied))
						}
					}
				})
				// Auto-clear stale Screen Recording issue banners once permission is granted.
				if perms.ScreenGranted() {
					a.Dispatcher.Post(WindowRoleLiveBar, func() {
						if cur := a.LiveBar.ActiveIssue.Get(); cur != nil &&
							(cur.Code == control.IssueScreenPermissionRequired || cur.Code == control.IssueScreenPermissionRestartNeeded) {
							a.LiveBar.SetIssue(nil)
						}
					})
				}
			}()
		}
		// Auto-refresh permission statuses whenever Onboarding or Control Center regains focus.
		onbWin.OnFocus(func() {
			refreshPermissionsUI(false)
		})
		settingsWin.OnFocus(func() {
			if a.Settings.ActiveTab != nil && a.Settings.ActiveTab.Get() == TabScreenPerms {
				refreshPermissionsUI(false)
			}
		})
		runTogglePTT := func() {
			// Guaranteed LiveBar restore on global hotkey (Way 3 of 4-way recovery).
			mygo.RunOnMain(func() { liveWin.Show() })
			// Codex P1-3: Track pending async mic open under pttStateMu so a second hotkey press
			// while opening cleanly cancels the open instead of spawning a duplicate BeginPTT.
			a.pttStateMu.Lock()
			if a.toggleOpening {
				a.togglePTTSeq++
				a.toggleOpening = false
				a.pttStateMu.Unlock()
				return
			}
			if tok := a.toggleToken; tok != 0 {
				a.toggleToken = 0
				a.pttStateMu.Unlock()
				go func(t uint64) {
					_, _, _ = a.Core.CommitPTT(context.Background(), PTTSourceGlobalToggle, t)
				}(tok)
				return
			}
			a.togglePTTSeq++
			mySeq := a.togglePTTSeq
			a.toggleOpening = true
			a.pttStateMu.Unlock()

			go func(seq uint64) {
				tok, err := a.Core.BeginPTT(PTTSourceGlobalToggle)
				a.pttStateMu.Lock()
				if err != nil {
					if a.togglePTTSeq == seq {
						a.toggleOpening = false
					}
					a.pttStateMu.Unlock()
					return
				}
				if a.togglePTTSeq != seq || !a.toggleOpening {
					a.pttStateMu.Unlock()
					a.Core.AbortPTT(PTTSourceGlobalToggle, tok, false)
					return
				}
				a.toggleOpening = false
				a.toggleToken = tok
				a.pttStateMu.Unlock()
			}(mySeq)
		}

		executeIssueAction := func(action control.IssueActionKind) {
			switch action {
			case control.ActionOpenScreenSettings:
				a.guidedToScreen.Store(true)
				a.Core.RecordScreenPermissionPrompt()
				go func() {
					// Audit P0-1 & P0-3: On macOS, invoke CGRequestScreenCaptureAccess first so Dive Makeup
					// registers in System Settings -> Screen Recording before deep-linking to the pane.
					if runtime.GOOS == "darwin" {
						ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
						_, _ = mygoadapter.RequestM1Permission(ctx, mygoadapter.PermissionScreenRecording)
						cancel()
					}
					_ = mygoadapter.OpenM1PermissionSettings(mygoadapter.PermissionScreenRecording)
					a.Dispatcher.Post(WindowRoleOnboarding, func() {
						a.Onboarding.StatusMessage.Set(copyFor(a.Onboarding.Lang.Get()).OnbScreenRequestedHint)
					})
					a.Dispatcher.Post(WindowRoleSettings, func() {
						if a.Settings != nil {
							a.Settings.PermStatusMsg.Set(copyFor(a.Settings.Lang.Get()).OnbScreenRequestedHint)
						}
					})
					refreshPermissionsUI(false)
				}()
			case control.ActionOpenMicSettings:
				a.Core.RecordMicPermissionPrompt()
				go func() {
					// Audit P0-3: Request native OS mic prompt first when NotDetermined; open Settings when Denied.
					cur, _ := mygoadapter.CheckM1Permission(mygoadapter.PermissionMicrophone)
					if cur == mygoadapter.PermissionNotDetermined {
						ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
						_, _ = mygoadapter.RequestM1Permission(ctx, mygoadapter.PermissionMicrophone)
						cancel()
						a.Dispatcher.Post(WindowRoleOnboarding, func() {
							a.Onboarding.StatusMessage.Set(copyFor(a.Onboarding.Lang.Get()).OnbMicRequestedHint)
						})
						a.Dispatcher.Post(WindowRoleSettings, func() {
							if a.Settings != nil {
								a.Settings.PermStatusMsg.Set(copyFor(a.Settings.Lang.Get()).OnbMicRequestedHint)
							}
						})
					} else {
						_ = mygoadapter.OpenM1PermissionSettings(mygoadapter.PermissionMicrophone)
					}
					refreshPermissionsUI(false)
				}()
			case control.ActionRecheckPermissions:
				refreshPermissionsUI(true)
			case control.ActionRestartAfterTCC:
				// Audit P0-1 & P1-2: Explicit user clicks on "Restart to Apply" persist pending_tcc_restart
				// without permanent single-use lockout, and preserve user flags cleanly on Relaunch.
				if a.Core.PrepareManualTCCRestart() {
					mygo.App.Relaunch(a.relaunchArgs()...)
				}
			case control.ActionOpenSettings, control.ActionSwitchProvider:
				openSettings()
			case control.ActionTryOfflineSandbox:
				go func() { _ = a.StartSandbox(context.Background(), tutor.SandboxFlyerAnnotateID) }()
			case control.ActionRetrySession, control.ActionResumeWhenSafe:
				go func() { _ = a.Core.StartLiveSession(context.Background()) }()
			case control.ActionEndSession:
				a.Core.StopSession(control.StopSourceLiveBarButton, "user clicked issue End Session")
				a.propagateEmergencyStop("Issue Banner End Session")
			case control.ActionContinueTextOnly, control.ActionDismiss:
				a.LiveBar.SetIssue(nil)
			}
		}

		var tray *mygo.Tray
		trayCB := TrayCallbacks{
			OnShowLiveBar: func() { liveWin.Show() },
			OnHideLiveBar: func() { liveWin.Hide() },
			OnStartLive:   func() { go func() { _ = a.Core.StartLiveSession(context.Background()) }() },
			OnTogglePTT:   runTogglePTT,
			OnInterrupt:   func() { a.Core.InterruptReply(control.StopSourceTrayInterrupt, "tray interrupt") },
			OnStopSession: func() {
				a.Core.StopSession(control.StopSourceTrayQuit, "tray end session")
				a.propagateEmergencyStop("Tray Stop Session")
			},
			OnOpenSettings:   openSettings,
			OnOpenOnboarding: openOnboarding,
			OnOpenReplay:     openReplay,
			OnOpenAbout:      openAbout,
			OnQuit:           func() { mygo.App.Quit() },
		}
		if t, err := SetupTray(a.LiveBar.Lang.Get(), trayCB); err == nil {
			tray = t
		} else {
			a.Logger.Warn("system tray unavailable on host", "err", err)
		}

		applyNativeMenus := func(lang Language) {
			if a.opts.SmokeExit {
				return
			}
			mygo.App.SetMenu(BuildAppMenu(lang, trayCB))
			mygo.App.Dock.SetMenu(BuildDockMenu(lang, trayCB))
		}
		applyNativeMenus(a.LiveBar.Lang.Get())

		if !a.opts.SmokeExit {
			// 4-way LiveBar recovery: Dock click, App activation with no secondary window open,
			// Dock right-click menu, Native App Menu Bar, Global Hotkey, Control Center General tab, and System Tray.
			mygo.App.OnActivate(func(_ bool) {
				liveWin.Show()
			})
			mygo.App.OnDidBecomeActive(func() {
				if !a.settingsVisible.Load() && !a.onboardingVisible.Load() && !a.replayVisible.Load() && !a.sandboxVisible.Load() {
					liveWin.Show()
				}
			})
			mygo.App.OnSecondInstance(func(args []string, _ string) {
				liveWin.Show()
				for _, arg := range args {
					if arg == "-after-tcc-restart" || arg == "--after-tcc-restart" {
						refreshPermissionsUI(true)
						openOnboarding()
						break
					}
				}
			})
		}

		applyResolvedLanguage := func(lang Language, persistPref Language, shouldPersist bool) {
			c := copyFor(lang)
			a.LiveBar.Lang.Set(lang)
			a.LiveBar.StatusText.Set(a.LiveBar.effectiveStatusText(lang, a.LiveBar.Phase.Get()))
			// Clear stale localized transient feedback banners so switching language never leaves old-locale text behind.
			if a.Settings != nil {
				a.Settings.setFeedback("", false)
				a.Settings.setConnResult("", false)
				a.Settings.setDecisionConnResult("", false)
				a.Settings.setPlannerConnResult("", false)
				if a.Settings.PermStatusMsg != nil {
					a.Settings.PermStatusMsg.Set("")
				}
				if a.Settings.V041 != nil {
					if a.Settings.V041.ShortcutStatusText != nil {
						a.Settings.V041.ShortcutStatusText.Set("")
					}
					if a.Settings.V041.UpdateStatusText != nil {
						a.Settings.V041.UpdateStatusText.Set("")
					}
				}
				if a.Settings.LocalLLM != nil && a.Settings.LocalLLM.StatusMessage != nil {
					a.Settings.LocalLLM.StatusMessage.Set("")
				}
			}
			if a.Onboarding != nil && a.Onboarding.StatusMessage != nil {
				a.Onboarding.StatusMessage.Set("")
			}
			inputWin.SetTitle(c.InputTitle)
			settingsWin.SetTitle(c.SettingsTitle)
			onbWin.SetTitle(c.OnbTitle)
			replayWin.SetTitle(c.ReplayTitle)
			sandboxWin.SetTitle(c.OnbSandboxWindowTitle)
			if tray != nil {
				tray.SetToolTip(c.TrayTooltip)
				tray.SetMenu(BuildTrayMenu(lang, trayCB))
			}
			applyNativeMenus(lang)
			if !shouldPersist {
				return
			}
			// Persist language choice in strict latest-wins order so rapid toggles never invert on disk (Codex P2-2).
			seq := a.langSeq.Add(1)
			go func(mySeq uint64, l string) {
				a.prefSaveMu.Lock()
				defer a.prefSaveMu.Unlock()
				if a.langSeq.Load() != mySeq {
					return
				}
				if err := a.Core.SaveLanguage(l); err != nil {
					a.Logger.Warn("persist language preference failed", "err", err)
				}
			}(seq, string(persistPref))
		}

		if !a.opts.SmokeExit {
			mygo.App.OnLocaleChanged(func(_ string) {
				if a.Settings != nil && a.Settings.LangPref != nil && a.Settings.LangPref.Get() == LangSystem {
					next := ResolveSystemLanguage(queryOSLocales()...)
					mygo.RunOnMain(func() {
						applyResolvedLanguage(next, LangSystem, false)
					})
				}
			})
		}

		a.LiveBar.OnLangChange = func(lang Language) {
			if a.Settings != nil && a.Settings.LangPref != nil {
				a.Settings.LangPref.Set(lang)
			}
			applyResolvedLanguage(lang, lang, true)
		}
		a.LiveBar.OnOpenInput = func() {
			a.QuickInput.ErrorText.Set("")
			inputWin.SetTitle(copyFor(a.QuickInput.Lang.Get()).InputTitle)
			inputWin.Show()
			inputWin.Focus()
		}
		a.LiveBar.OnOpenSetting = openSettings
		a.LiveBar.OnOpenPermissions = func() {
			openControlCenter(TabScreenPerms)
		}
		a.LiveBar.OnOpenGuide = func() {
			refreshPermissionsUI(false)
			openOnboarding()
		}
		a.LiveBar.OnOpenReplay = openReplay
		a.LiveBar.OnIssueAction = executeIssueAction

		// Wire Control Center tabs & instant preferences cleanly onto authoritative handlers.
		a.Settings.OnLangPrefChange = func(pref Language) {
			resolved := ResolveEffectiveLanguage(pref, queryOSLocales()...)
			applyResolvedLanguage(resolved, pref, true)
		}
		a.Settings.OnLangChange = func(lang Language) {
			applyResolvedLanguage(lang, lang, true)
		}
		a.Settings.OnShowLiveBar = func() {
			liveWin.Show()
		}
		a.Settings.OnThemeChange = func(mode ThemeMode) {
			a.broadcastTheme(mode)
			seq := a.themeSeq.Add(1)
			go func(mySeq uint64, t string) {
				a.prefSaveMu.Lock()
				defer a.prefSaveMu.Unlock()
				if a.themeSeq.Load() != mySeq {
					return
				}
				if err := a.Core.SaveTheme(t); err != nil {
					a.Logger.Warn("persist theme preference failed", "err", err)
				}
			}(seq, string(mode))
		}
		a.Settings.OnOpenScreenSetting = func() { executeIssueAction(control.ActionOpenScreenSettings) }
		a.Settings.OnOpenMicSetting = func() { executeIssueAction(control.ActionOpenMicSettings) }
		a.Settings.OnRecheckPerms = func() { refreshPermissionsUI(true) }
		a.Settings.OnRestartAfterTCC = func() { executeIssueAction(control.ActionRestartAfterTCC) }
		a.Settings.OnOpenReplay = openReplay
		buildSupportReport := func() SanitizedSupportReport {
			cfg := a.Core.Config()
			perms := control.PermissionSnapshot{
				ScreenRecording: "unknown",
				Microphone:      "unknown",
			}
			if a.Settings.ScreenPermStatus != nil {
				perms.ScreenRecording = a.Settings.ScreenPermStatus.Get()
			}
			if a.Settings.MicPermStatus != nil {
				perms.Microphone = a.Settings.MicPermStatus.Get()
			}
			displayCount := 0
			if a.Settings.Displays != nil && a.Settings.Displays.Get() != nil {
				displayCount = len(*a.Settings.Displays.Get())
			}
			return BuildSanitizedSupportReport(cfg, perms, displayCount, func(sk config.SecretKey) bool {
				ok, _ := a.Core.HasAPIKey(sk)
				return ok
			}, nil)
		}
		a.Settings.OnBuildSupportReport = func() (string, error) {
			raw, err := FormatSupportReportJSON(buildSupportReport())
			if err != nil {
				return "", err
			}
			return string(raw), nil
		}
		a.Settings.OnExportSupportReport = func() (string, string, error) {
			rep := buildSupportReport()
			raw, err := FormatSupportReportJSON(rep)
			if err != nil {
				return "", "", err
			}
			dir := ""
			if cfgPath, pErr := config.DefaultConfigPath(); pErr == nil && strings.TrimSpace(cfgPath) != "" {
				dir = filepath.Dir(cfgPath)
			}
			if strings.TrimSpace(dir) == "" {
				dir = os.TempDir()
			}
			name := fmt.Sprintf("dive-support-%s.json", time.Now().UTC().Format("20060102T150405Z"))
			outPath := filepath.Join(dir, "diagnostics", name)
			if err := ExportSanitizedSupportReport(outPath, rep); err != nil {
				return "", "", err
			}
			return string(raw), outPath, nil
		}

		// Wire two-step user consent mode switching strictly through dive-launcher's local control socket (ADR-0004).
		a.LiveBar.OnConfirmEnableExec = func() {
			a.ipcMu.Lock()
			lc := a.launcherClient
			a.ipcMu.Unlock()
			if lc == nil {
				a.LiveBar.SetExecMode(false, copyFor(a.LiveBar.Lang.Get()).ExecErrGeneric)
				return
			}
			go func(client *uiclient.LauncherClient) {
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				st, err := client.EnableExecution(ctx, true)
				if err != nil {
					a.Logger.Warn("enable controlled execution failed", "err", err)
					a.Dispatcher.Post(WindowRoleLiveBar, func() {
						a.LiveBar.SetExecMode(false, formatExecEnableError(a.LiveBar.Lang.Get(), err))
					})
					return
				}
				if st.ApprovalPID > 0 {
					a.Core.SetExtraExcludePIDs([]int{st.ApprovalPID})
				}
				if st.BrokerTicketPath == "" {
					// Codex P1-24 / P1-11: Roll back execution plane if RoleUI read ticket is missing;
					// only clear ApprovalPID capture exclusion when DisableExecution succeeds.
					if _, dErr := client.DisableExecution(context.Background()); dErr == nil {
						a.Core.SetExtraExcludePIDs(nil)
					}
					a.Dispatcher.Post(WindowRoleLiveBar, func() {
						a.LiveBar.SetExecMode(false, copyFor(a.LiveBar.Lang.Get()).ExecErrTicketMissing)
					})
					return
				}
				bc, bErr := uiclient.DialBrokerTicket(ctx, st.BrokerTicketPath)
				if bErr != nil {
					a.Logger.Warn("connect RoleUI broker read client failed; rolling back execution", "err", bErr)
					if _, dErr := client.DisableExecution(context.Background()); dErr == nil {
						a.Core.SetExtraExcludePIDs(nil)
					}
					a.Dispatcher.Post(WindowRoleLiveBar, func() {
						a.LiveBar.SetExecMode(false, copyFor(a.LiveBar.Lang.Get()).ExecErrAuth)
					})
					return
				}
				a.ipcMu.Lock()
				oldBC := a.brokerClient
				a.brokerClient = bc
				a.ipcMu.Unlock()
				if oldBC != nil {
					_ = oldBC.Close()
				}
				go func(readClient *uiclient.BrokerReadClient) {
					<-readClient.Done()
					a.ipcMu.Lock()
					stillMine := a.brokerClient == readClient
					if stillMine {
						a.brokerClient = nil
					}
					a.ipcMu.Unlock()
					if stillMine {
						a.Dispatcher.Post(WindowRoleLiveBar, func() {
							a.LiveBar.SetExecMode(false, copyFor(a.LiveBar.Lang.Get()).ExecErrClosed)
						})
					}
				}(bc)
				a.Dispatcher.Post(WindowRoleLiveBar, func() {
					a.LiveBar.SetExecMode(true, "")
				})
			}(lc)
		}
		a.LiveBar.OnDisableExec = func() {
			a.ipcMu.Lock()
			lc := a.launcherClient
			bc := a.brokerClient
			a.brokerClient = nil
			a.ipcMu.Unlock()
			go func() {
				if bc != nil {
					_ = bc.Close()
				}
				var disableErr error
				if lc != nil {
					ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
					defer cancel()
					if _, err := lc.DisableExecution(ctx); err != nil {
						disableErr = err
						a.Logger.Warn("disable controlled execution reported error", "err", err)
					}
				}
				// Codex P1-25: Clear ApprovalPID exclusion ONLY AFTER DisableExecution has confirmed exit!
				if disableErr == nil {
					a.Core.SetExtraExcludePIDs(nil)
					a.Dispatcher.Post(WindowRoleLiveBar, func() {
						a.LiveBar.SetExecMode(false, "")
					})
					return
				}
				a.Dispatcher.Post(WindowRoleLiveBar, func() {
					a.LiveBar.ExecStatusHint.Set(copyFor(a.LiveBar.Lang.Get()).ExecErrCleanup)
				})
			}()
		}

		// Connect to dive-launcher control socket when spawned under dive-launcher (optional; standalone cmd/dive stays pure M1).
		if a.opts.LauncherTicketPointer != "" || a.opts.LauncherTicketPath != "" {
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				var lc *uiclient.LauncherClient
				var err error
				if a.opts.LauncherTicketPointer != "" {
					lc, err = uiclient.DialLauncherTicketPointer(ctx, a.opts.LauncherTicketPointer, 8*time.Second)
				} else {
					lc, err = uiclient.DialLauncherTicket(ctx, a.opts.LauncherTicketPath)
				}
				if err != nil {
					a.Logger.Warn("connect to dive-launcher control IPC failed; staying in pure read-only tutor mode", "err", err)
					return
				}
				// Codex P1-24: Verify first authenticated Status response BEFORE publishing LauncherConnected=true!
				st, sErr := lc.Status(ctx)
				if sErr != nil {
					_ = lc.Close()
					a.Logger.Warn("launcher mutual auth status check failed; staying in pure read-only tutor mode", "err", sErr)
					return
				}
				a.ipcMu.Lock()
				a.launcherClient = lc
				a.ipcMu.Unlock()
				a.Dispatcher.Post(WindowRoleLiveBar, func() {
					a.LiveBar.LauncherConnected.Set(true)
				})
				if st.Mode == "controlled_exec" {
					if st.ApprovalPID > 0 {
						a.Core.SetExtraExcludePIDs([]int{st.ApprovalPID})
					}
					a.Dispatcher.Post(WindowRoleLiveBar, func() {
						a.LiveBar.SetExecMode(true, "")
					})
				}
				<-lc.Done()
				a.ipcMu.Lock()
				if a.launcherClient == lc {
					a.launcherClient = nil
				}
				bc := a.brokerClient
				a.brokerClient = nil
				a.ipcMu.Unlock()
				if bc != nil {
					_ = bc.Close()
				}
				// Codex P1-16 & Audit P1-1: Stop active screen sharing AND exit cleanly if parent dive-launcher dies unexpectedly
				// so `dive` never stays behind as a macOS orphan process.
				a.Core.StopSession(control.StopSourceDisconnect, "dive-launcher control connection closed")
				a.Dispatcher.Post(WindowRoleLiveBar, func() {
					a.LiveBar.LauncherConnected.Set(false)
					a.LiveBar.SetExecMode(false, "")
				})
				if !quitting.Load() {
					a.Logger.Info("dive-launcher exited; terminating companion UI process cleanly")
					mygo.App.Quit()
				}
			}()
		}

		a.QuickInput.OnClose = func() {
			if a.Core != nil {
				a.Core.AbortMicIfOwnedBy(PTTSourceQuickInput)
			}
			a.QuickInput.ErrorText.Set("")
			inputWin.Hide()
		}
		a.QuickInput.OnSubmit = func(text string) {
			a.QuickInput.ErrorText.Set("")
			inputWin.Hide()
			go func(prompt string) {
				turnID, err := a.SubmitActivePrompt(context.Background(), prompt)
				if err != nil {
					a.Logger.Warn("prompt submission rejected", "epoch", a.Epochs.Current(), "err", err)
					iss := control.ClassifyError(err)
					// Audit P0-7: Never silently drop a failed prompt — restore Draft, show localized error, and re-open QuickInput.
					a.Dispatcher.Post(WindowRoleQuickInput, func() {
						a.QuickInput.Draft.Set(prompt)
						a.QuickInput.ErrorText.Set(iss.Title(string(a.QuickInput.Lang.Get())))
						inputWin.Show()
						inputWin.Focus()
					})
					return
				}
				a.Logger.Info("turn submitted", "epoch", a.Epochs.Current(), "turn", turnID, "len", len(prompt))
			}(text)
		}
		a.Settings.OnClose = func() {
			a.settingsVisible.Store(false)
			if a.Core != nil {
				a.Core.AbortMicIfOwnedBy(PTTSourceSettings)
			}
			a.Settings.ClearDraft()
			if a.Settings.V041 != nil {
				a.Settings.V041.CancelPendingUpdateCheck()
			}
			settingsWin.Hide()
		}

		runVisualSandbox := func(sandboxID string) {
			a.Dispatcher.Post(WindowRoleSandbox, func() {
				a.SandboxPreview.SandboxID.Set(sandboxID)
				a.SandboxPreview.PassedText.Set("")
				sandboxWin.SetTitle(copyFor(a.SandboxPreview.Lang.Get()).OnbSandboxWindowTitle)
				a.sandboxVisible.Store(true)
				sandboxWin.Show()
				sandboxWin.Focus()
			})
			go func(id string) {
				if err := a.StartSandbox(context.Background(), id); err != nil {
					a.Logger.Warn("start visual sandbox failed", "sandbox", id, "err", err)
					return
				}
				if spec, ok := tutor.SandboxByID(id); ok {
					_, _ = a.SubmitSandboxPrompt(context.Background(), spec.PromptEN)
				}
			}(sandboxID)
		}
		a.SandboxPreview.OnRerun = runVisualSandbox
		a.Settings.OnRunSandbox = runVisualSandbox

		a.Onboarding.OnStart = func() {
			step := a.Core.AdvanceOnboardingFromWelcome()
			a.Onboarding.StatusMessage.Set("")
			a.Onboarding.Step.Set(step)
			refreshPermissionsUI(false)
		}
		a.Onboarding.OnBack = func() {
			step := a.Core.GoBackOnboarding()
			a.Onboarding.StatusMessage.Set("")
			a.Onboarding.Step.Set(step)
			if step == control.OnboardingStepPermissions {
				refreshPermissionsUI(false)
			}
		}
		a.Onboarding.OnOpenScreenSetting = func() { executeIssueAction(control.ActionOpenScreenSettings) }
		a.Onboarding.OnOpenMicSetting = func() { executeIssueAction(control.ActionOpenMicSettings) }
		a.Onboarding.OnRecheckPerms = func() { refreshPermissionsUI(true) }
		a.Onboarding.OnRestartAfterTCC = func() { executeIssueAction(control.ActionRestartAfterTCC) }
		a.Onboarding.OnSkipOffline = func() {
			_, _ = a.Core.CheckAndAdvanceOnboardingPermissions(false, true)
			step := a.Core.AdvanceOnboardingFromProvider(true)
			a.Onboarding.StatusMessage.Set("")
			a.Onboarding.Step.Set(step)
		}
		a.Onboarding.OnContinuePerms = func() {
			ok, advisory := a.Core.CheckAndAdvanceOnboardingPermissions(a.guidedToScreen.Load(), false)
			if ok {
				a.Onboarding.StatusMessage.Set("")
				a.Onboarding.Step.Set(a.Core.OnboardingState().Step)
			} else if advisory != nil {
				a.Onboarding.StatusMessage.Set(advisory.Summary(string(a.Onboarding.Lang.Get())))
			}
			refreshPermissionsUI(false)
		}
		a.Onboarding.OnOpenSettings = openSettings
		a.Onboarding.OnContinueProvider = func() {
			a.Onboarding.StatusMessage.Set("")
			a.Onboarding.Step.Set(a.Core.AdvanceOnboardingFromProvider(false))
		}
		a.Onboarding.OnSkipProvider = func() {
			a.Onboarding.StatusMessage.Set("")
			a.Onboarding.Step.Set(a.Core.AdvanceOnboardingFromProvider(true))
		}
		a.Onboarding.OnRunSandbox = runVisualSandbox
		a.Onboarding.OnResetGuide = func() {
			st := a.Core.ResetOnboarding()
			a.Onboarding.StatusMessage.Set("")
			a.Onboarding.SetCompletedSandboxes(st.CompletedSandboxes)
			a.Onboarding.Step.Set(st.Step)
			refreshPermissionsUI(false)
		}
		a.Onboarding.OnFinish = func() {
			a.onboardingVisible.Store(false)
			a.Core.CompleteOnboarding()
			a.Onboarding.Step.Set(control.OnboardingStepComplete)
			onbWin.Hide()
			sandboxWin.Hide()
			liveWin.Show()
		}

		var (
			shortcutMu      sync.Mutex
			activePTTAcc    string
			activeStopAcc   string
			recordingDepth  int
			pausedForRecord bool
		)
		runEmergencyStop := func() {
			a.Core.StopSession(control.StopSourceGlobalHotkey, "global emergency stop shortcut")
			a.propagateEmergencyStop("Global Emergency Stop Shortcut")
		}
		// Pause OS global shortcuts while ui.ShortcutRecorder is actively capturing keys (Pi Shard 3 P1-2).
		if a.Settings != nil && a.Settings.V041 != nil {
			a.Settings.V041.OnShortcutRecording = func(recording bool) {
				if a.opts.SmokeExit {
					return
				}
				shortcutMu.Lock()
				defer shortcutMu.Unlock()
				reg := mygoShortcutRegistrar{}
				if recording {
					recordingDepth++
					if !pausedForRecord {
						if activePTTAcc != "" {
							reg.Unregister(activePTTAcc)
						}
						if activeStopAcc != "" {
							reg.Unregister(activeStopAcc)
						}
						pausedForRecord = true
					}
					return
				}
				if recordingDepth > 0 {
					recordingDepth--
				}
				if recordingDepth == 0 && pausedForRecord {
					if activePTTAcc != "" {
						_ = reg.Register(activePTTAcc, runTogglePTT)
					}
					if activeStopAcc != "" {
						_ = reg.Register(activeStopAcc, runEmergencyStop)
					}
					pausedForRecord = false
				}
			}
		}

		applyGlobalShortcutsOnMain := func(wantPTT, wantStop string) error {
			if a.opts.SmokeExit {
				return nil
			}
			shortcutMu.Lock()
			defer shortcutMu.Unlock()
			reg := mygoShortcutRegistrar{}
			nextPTT, nextStop, err := RebindGlobalShortcutPairAtomically(
				reg, activePTTAcc, activeStopAcc, wantPTT, wantStop, runTogglePTT, runEmergencyStop,
			)
			if err != nil {
				a.Logger.Warn("failed to atomically rebind global shortcuts", "ptt", wantPTT, "stop", wantStop, "err", err)
				iss := control.NewIssue(control.IssueHotkeyUnavailable)
				a.LiveBar.SetIssue(&iss)
				return err
			}
			activePTTAcc = nextPTT
			activeStopAcc = nextStop
			return nil
		}

		rollbackGlobalShortcutsOnMain := func(prevPTT, prevStop string) {
			if a.opts.SmokeExit {
				return
			}
			shortcutMu.Lock()
			defer shortcutMu.Unlock()
			reg := mygoShortcutRegistrar{}
			if prevPTT == "" && activePTTAcc != "" {
				reg.Unregister(activePTTAcc)
				activePTTAcc = ""
			}
			if prevStop == "" && activeStopAcc != "" {
				reg.Unregister(activeStopAcc)
				activeStopAcc = ""
			}
			if prevPTT != "" && prevStop != "" {
				if p, s, err := RebindGlobalShortcutPairAtomically(reg, activePTTAcc, activeStopAcc, prevPTT, prevStop, runTogglePTT, runEmergencyStop); err == nil {
					activePTTAcc, activeStopAcc = p, s
				}
			} else {
				if prevPTT != "" {
					if p, err := RebindGlobalShortcutAtomically(reg, activePTTAcc, prevPTT, runTogglePTT); err == nil {
						activePTTAcc = p
					}
				}
				if prevStop != "" {
					if s, err := RebindGlobalShortcutAtomically(reg, activeStopAcc, prevStop, runEmergencyStop); err == nil {
						activeStopAcc = s
					}
				}
			}
		}

		// Override OnSaveConfig cleanly so configured global shortcuts rebind transactionally BEFORE persisting,
		// use a bounded RunOnMain wait (never deadlocking on shutdown — Pi Shard 3 P2-4), and roll back cleanly
		// on config persistence failure even if one prior binding was empty (Codex P1-5, Pi Shard 3 P1-1).
		baseOnSaveConfig := a.Settings.OnSaveConfig
		a.Settings.OnSaveConfig = func(cfg config.Config) error {
			var prevPTT, prevStop string
			if !a.opts.SmokeExit {
				shortcutMu.Lock()
				prevPTT, prevStop = activePTTAcc, activeStopAcc
				shortcutMu.Unlock()
				errCh := make(chan error, 1)
				mygo.RunOnMain(func() {
					errCh <- applyGlobalShortcutsOnMain(cfg.UI.EffectiveTogglePTTHotkey(), cfg.UI.EffectiveEmergencyStopHotkey())
				})
				select {
				case err := <-errCh:
					if err != nil {
						return err
					}
				case <-time.After(3 * time.Second):
					return errors.New("timed out waiting for UI thread to rebind global shortcuts")
				}
			}
			if baseOnSaveConfig != nil {
				if err := baseOnSaveConfig(cfg); err != nil {
					if !a.opts.SmokeExit {
						doneCh := make(chan struct{}, 1)
						mygo.RunOnMain(func() {
							rollbackGlobalShortcutsOnMain(prevPTT, prevStop)
							doneCh <- struct{}{}
						})
						select {
						case <-doneCh:
						case <-time.After(2 * time.Second):
						}
					}
					return err
				}
			}
			return nil
		}

		if !a.opts.SmokeExit {
			initCfg := a.Core.Config()
			_ = applyGlobalShortcutsOnMain(initCfg.UI.EffectiveTogglePTTHotkey(), initCfg.UI.EffectiveEmergencyStopHotkey())
		}

		if !a.opts.SmokeExit && (!a.Core.OnboardingState().Completed || a.opts.AfterTCCRestart) {
			a.Core.RecordOnboardingShown()
			refreshPermissionsUI(a.opts.AfterTCCRestart)
			openOnboarding()
		}

		// Offline-only --smoke-exit: zero disk/network touch, polls pure read-only GradeSandbox (Pi P1-4, P2-9).
		if a.opts.SmokeExit {
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				targetSandbox := a.Core.ActiveSandboxID()
				if targetSandbox == "" {
					targetSandbox = tutor.SandboxFlyerAnnotateID
				}
				if _, err := a.SubmitSandboxPrompt(ctx, "smoke verify "+targetSandbox); err != nil {
					a.smokeErr.Store(err)
					mygo.App.Quit()
					return
				}
				deadline := time.Now().Add(4 * time.Second)
				for time.Now().Before(deadline) {
					a.sandboxMu.RLock()
					inset := a.sandboxInset
					a.sandboxMu.RUnlock()
					res := a.Core.GradeSandbox(targetSandbox, inset)
					if res.Passed {
						mygo.App.Quit()
						return
					}
					time.Sleep(25 * time.Millisecond)
				}
				a.smokeErr.Store(fmt.Errorf("smoke-exit: %s deterministic verification did not pass in time", targetSandbox))
				mygo.App.Quit()
			}()
		}
	})

	if err := mygo.App.Run(); err != nil {
		return err
	}
	if v := a.smokeErr.Load(); v != nil {
		if err, ok := v.(error); ok && err != nil {
			return err
		}
	}
	return nil
}
