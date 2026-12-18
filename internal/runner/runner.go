// Package runner owns the lifecycle of syncing inside the app: the instance
// lock (shared with brick-cli), the sync engine and the remote-file agent —
// and the app-level state shown in the UI when no engine is running
// (not-configured, auth-required, locked, stopped, offline).
package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/webbite-io/brick-wails/internal/agent"
	"github.com/webbite-io/brick-wails/internal/auth"
	"github.com/webbite-io/brick-wails/internal/brickcfg"
	"github.com/webbite-io/brick-wails/internal/lock"
	"github.com/webbite-io/brick-wails/internal/storage"
	"github.com/webbite-io/brick-wails/internal/syncengine"
)

// App-level states (in addition to the engine's starting/syncing/idle/
// error/paused).
const (
	StateNotConfigured = "not-configured"
	StateAuthRequired  = "auth-required"
	StateLocked        = "locked"
	StateStopped       = "stopped"
	// StateOffline: Brick could not be reached at start; a retry is pending.
	StateOffline = "offline"
)

// Errors returned by Start.
var (
	ErrNotConfigured = errors.New("brick is not set up yet")
	// lockedBy differs per OS: only Linux and macOS share the lock with
	// brick-cli (see locked_unix.go / locked_windows.go).
	ErrLocked = errors.New(lockedBy)
	// ErrUnreachable wraps a failure to reach the auth or Storage API. Start
	// retries by itself after one, with backoff.
	ErrUnreachable = errors.New("could not reach Brick")
)

// Default retry backoff after ErrUnreachable: 5s, doubling up to 5 minutes.
const (
	defaultRetryMin = 5 * time.Second
	defaultRetryMax = 5 * time.Minute
)

// Status is what the UI renders (engine status plus app-level state). JSON
// shape is a superset of brick-cli's /v1/status.
type Status struct {
	syncengine.Status
	Running bool `json:"running"`
}

// Events receives status/activity/log output. Must not block.
type Events interface {
	Status(Status)
	Activity(syncengine.ActivityEvent)
	Logf(format string, args ...any)
}

// Config wires a Runner.
type Config struct {
	Env     brickcfg.Env
	Store   *brickcfg.Store
	Tokens  *auth.TokenSource
	Version string
	// BuildTime and GitCommit identify the build to remote control's
	// GET /version.
	BuildTime, GitCommit string
	Events               Events
	// EngineOptions override loop timings (tests).
	EngineOptions syncengine.Options
	// DisableAgent turns the remote-file agent off (tests).
	DisableAgent bool
	// RetryMin and RetryMax bound the backoff between start retries after
	// ErrUnreachable (zero means the defaults; overridden in tests).
	RetryMin, RetryMax time.Duration
}

// StartParams carry the onboarding decisions into the first run.
type StartParams struct {
	FirstSync    bool
	ConflictMode string
}

// Runner manages at most one running engine.
type Runner struct {
	cfg Config

	// startMu serializes starting an engine with SetSyncedFolders' changes
	// to the sync folder while no engine runs, so neither sees the other's
	// hold on the sync lock as brick-cli syncing.
	startMu sync.Mutex

	mu        sync.Mutex
	eng       *syncengine.Engine
	cancel    context.CancelFunc
	done      chan struct{}
	state     string
	lastError string
	accountID string
	clientID  string

	// A pending start retry. retryGen bumps whenever it is cancelled, so a
	// timer that already fired can tell it is stale.
	retryTimer   *time.Timer
	retryGen     int
	retryAttempt int

	statusMu      sync.Mutex
	lastEmit      time.Time
	pendingStatus bool

	// agentMu guards the running remote-file agent, which ReloadAgent
	// replaces without stopping the engine.
	agentMu sync.Mutex
	agent   *agentRun
}

// agentRun is one run of the remote-file agent within a sync session: what
// it was started with, so ReloadAgent can start the next one the same way.
type agentRun struct {
	ctx       context.Context // the session's
	cancel    context.CancelFunc
	done      chan struct{}
	sc        *storage.Client
	kinds     *storage.PackageKinds
	eng       *syncengine.Engine
	accountID string
}

// New returns a Runner in the not-configured state.
func New(cfg Config) *Runner {
	return &Runner{cfg: cfg, state: StateNotConfigured}
}

func (r *Runner) logf(format string, args ...any) {
	if r.cfg.Events != nil {
		r.cfg.Events.Logf(format, args...)
	}
}

// Running reports whether an engine is running.
func (r *Runner) Running() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.eng != nil
}

// setState records an app-level state while no engine runs.
func (r *Runner) setState(state, lastError string) {
	r.mu.Lock()
	r.state, r.lastError = state, lastError
	r.mu.Unlock()
	r.emitStatus()
}

// Status returns the current status.
func (r *Runner) Status() Status {
	r.mu.Lock()
	eng, state, lastErr := r.eng, r.state, r.lastError
	r.mu.Unlock()
	if eng != nil {
		return Status{Status: eng.Status(), Running: true}
	}
	folder := ""
	if cfg, err := r.cfg.Store.Load(); err == nil {
		if ac := cfg.ActiveAccount(); ac != nil {
			folder = ac.StorageSyncFolder
		}
	}
	return Status{Status: syncengine.Status{State: state, Folder: folder, LastError: lastErr}}
}

// Activity returns recent activity (empty when not running).
func (r *Runner) Activity(limit int) []syncengine.ActivityEvent {
	r.mu.Lock()
	eng := r.eng
	r.mu.Unlock()
	if eng == nil {
		return []syncengine.ActivityEvent{}
	}
	return eng.RecentActivity(limit)
}

// Account returns (accountId, clientId) of the running engine.
func (r *Runner) Account() (string, string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.accountID, r.clientID
}

// SetPaused pauses/resumes the running engine (no-op when stopped).
func (r *Runner) SetPaused(p bool) {
	r.mu.Lock()
	eng := r.eng
	r.mu.Unlock()
	if eng != nil {
		eng.SetPaused(p)
	}
}

// Start acquires the instance lock and starts syncing the configured account.
// Returns ErrLocked, ErrNotConfigured, an error wrapping
// auth.ErrSessionExpired or ErrUnreachable, or another error; the app-level
// state is set accordingly. After ErrUnreachable (no network yet after a wake,
// say) the state is offline and Start tries again by itself, with backoff,
// until it gets through or Stop or another Start takes over.
func (r *Runner) Start(p StartParams) error {
	r.mu.Lock()
	r.cancelRetryLocked()
	r.mu.Unlock()
	return r.start(p)
}

func (r *Runner) start(p StartParams) error {
	r.startMu.Lock()
	defer r.startMu.Unlock()
	r.mu.Lock()
	if r.eng != nil {
		r.mu.Unlock()
		return nil
	}
	r.mu.Unlock()

	fail := func(state string, err error) error {
		r.setState(state, err.Error())
		return err
	}
	unreachable := func(err error) error {
		err = fmt.Errorf("%w: %w", ErrUnreachable, err)
		r.mu.Lock()
		d := r.scheduleRetryLocked(p)
		r.mu.Unlock()
		r.logf("%v; retrying in %s", err, d)
		return fail(StateOffline, err)
	}

	lockPath, err := lock.PathIn(r.cfg.Store.Dir())
	if err != nil {
		return fail(StateStopped, err)
	}
	lk, err := lock.Acquire(lockPath)
	if err != nil {
		if errors.Is(err, lock.ErrLocked) {
			return fail(StateLocked, ErrLocked)
		}
		return fail(StateStopped, err)
	}
	ok := false
	defer func() {
		if !ok {
			lk.Release()
		}
	}()

	cfg, _, err := r.cfg.Store.LoadOrCreate()
	if err != nil {
		return fail(StateStopped, err)
	}
	ac := cfg.ActiveAccount()
	if cfg.ActiveAccountID == "" || ac == nil || strings.TrimSpace(ac.StorageSyncFolder) == "" {
		return fail(StateNotConfigured, ErrNotConfigured)
	}
	folder := ac.StorageSyncFolder
	if err := os.MkdirAll(folder, 0o755); err != nil {
		return fail(StateStopped, fmt.Errorf("could not create sync folder: %w", err))
	}

	if err := r.cfg.Tokens.Reload(); err != nil {
		return fail(StateStopped, err)
	}
	ctx0, cancel0 := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel0()
	if err := r.cfg.Tokens.EnsureAccess(ctx0); err != nil {
		if errors.Is(err, auth.ErrSessionExpired) {
			return fail(StateAuthRequired, err)
		}
		return unreachable(fmt.Errorf("the Brick API at %s: %w", r.cfg.Env.APIURL, err))
	}
	sc := &storage.Client{BaseURL: r.cfg.Env.StorageAPIURL, AccountID: cfg.ActiveAccountID, Auth: auth.NewClient(r.cfg.Tokens)}
	root, err := sc.ResolveRoot(ctx0)
	if err != nil {
		if errors.Is(err, auth.ErrSessionExpired) {
			return fail(StateAuthRequired, err)
		}
		return unreachable(fmt.Errorf("the Brick storage API at %s: %w", r.cfg.Env.StorageAPIURL, err))
	}

	// One package-kind registry for the session, cached next to the sync
	// state (the same file brick-cli uses), shared by the engine and agent.
	kinds := storage.NewPackageKinds(sc, storage.PackageKindsCachePath(r.cfg.Store.Dir(), cfg.ActiveAccountID))
	eng := syncengine.New(syncengine.Config{
		Storage:      sc,
		Folder:       folder,
		AccountID:    cfg.ActiveAccountID,
		RootID:       root.ID,
		ExcludeDirs:  ac.ExcludeDirs,
		FirstSync:    p.FirstSync,
		ConflictMode: p.ConflictMode,
		StatePath:    syncengine.StatePath(r.cfg.Store.Dir(), cfg.ActiveAccountID),
		Sink:         &sink{r: r},
		Options:      r.cfg.EngineOptions,
		Kinds:        kinds,
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	r.mu.Lock()
	r.eng, r.cancel, r.done = eng, cancel, done
	r.state, r.lastError = "", ""
	r.accountID, r.clientID = cfg.ActiveAccountID, cfg.ClientID
	r.retryAttempt = 0
	r.mu.Unlock()
	ok = true

	if !r.cfg.DisableAgent {
		r.agentMu.Lock()
		r.agent = r.startAgent(ctx, sc, kinds, eng, cfg)
		r.agentMu.Unlock()
	}

	r.logf("syncing %s (account %s)", folder, cfg.ActiveAccountID)
	go func() {
		runErr := eng.Run(ctx)
		cancel()
		r.agentMu.Lock()
		if r.agent != nil {
			<-r.agent.done
			r.agent = nil
		}
		r.agentMu.Unlock()
		lk.Release()

		r.mu.Lock()
		r.eng, r.cancel = nil, nil
		switch {
		case errors.Is(runErr, auth.ErrSessionExpired):
			r.state, r.lastError = StateAuthRequired, "Your session has expired. Log in again to resume syncing."
		case r.state == "":
			r.state = StateStopped
		}
		r.mu.Unlock()
		close(done)
		r.emitStatus()
	}()
	r.emitStatus()
	return nil
}

// startAgent starts the remote-file agent for the session ctx with cfg's
// roots and remote control setting.
func (r *Runner) startAgent(ctx context.Context, sc *storage.Client, kinds *storage.PackageKinds, eng *syncengine.Engine, cfg *brickcfg.Config) *agentRun {
	actx, cancel := context.WithCancel(ctx)
	a := &agentRun{ctx: ctx, cancel: cancel, done: make(chan struct{}), sc: sc, kinds: kinds, eng: eng, accountID: cfg.ActiveAccountID}
	go func() {
		defer close(a.done)
		if err := agent.Run(actx, agent.Options{
			Storage: sc, Kinds: kinds, Tokens: r.cfg.Tokens, ClientID: cfg.ClientID,
			Roots: agent.ResolveRoots(cfg.AgentRoots), RemoteControl: cfg.RemoteControl,
			HistoryLimit: cfg.TransferHistoryLimit,
			Settings:     &excludeDirsSettings{store: r.cfg.Store, accountID: a.accountID, eng: eng, logf: r.logf},
			Version:      agent.VersionInfo{Version: r.cfg.Version, BuildTime: r.cfg.BuildTime, GitCommit: r.cfg.GitCommit},
			Logf:         r.logf,
		}); err != nil {
			r.logf("%v", err)
		}
	}()
	return a
}

// ReloadAgent restarts the remote-file agent with config.yaml's current
// remoteControl and agentRoots, which it otherwise only reads when syncing
// starts. Sync carries on meanwhile. A no-op while not syncing: the next
// start reads the config anyway.
func (r *Runner) ReloadAgent() error {
	r.agentMu.Lock()
	defer r.agentMu.Unlock()
	old := r.agent
	if old == nil || old.ctx.Err() != nil {
		return nil
	}
	cfg, err := r.cfg.Store.Load()
	if err != nil {
		return err
	}
	old.cancel()
	<-old.done
	if old.ctx.Err() != nil {
		// The session ended while the old agent was shutting down.
		r.agent = nil
		return nil
	}
	// The session's account, even if another one has been made active since.
	cfg.ActiveAccountID = old.accountID
	r.agent = r.startAgent(old.ctx, old.sc, old.kinds, old.eng, cfg)
	return nil
}

// Stop stops syncing and waits (up to 15s) for a clean shutdown.
func (r *Runner) Stop() { r.stop(StateStopped, "") }

func (r *Runner) stop(state, msg string) {
	r.mu.Lock()
	retrying := r.cancelRetryLocked()
	cancel, done := r.cancel, r.done
	if cancel != nil || retrying {
		r.state, r.lastError = state, msg
	}
	r.mu.Unlock()
	if cancel == nil {
		if retrying {
			r.emitStatus()
		}
		return
	}
	cancel()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		r.logf("timed out waiting for sync to stop")
	}
}

// scheduleRetryLocked arms a start retry with p and returns its delay: RetryMin
// doubling per consecutive failure, capped at RetryMax.
func (r *Runner) scheduleRetryLocked(p StartParams) time.Duration {
	lo, hi := r.cfg.RetryMin, r.cfg.RetryMax
	if lo <= 0 {
		lo = defaultRetryMin
	}
	if hi <= 0 {
		hi = defaultRetryMax
	}
	d := lo
	for i := 0; i < r.retryAttempt && d < hi; i++ {
		d *= 2
	}
	d = min(d, hi)
	r.retryAttempt++

	r.cancelRetryLocked()
	gen := r.retryGen
	r.retryTimer = time.AfterFunc(d, func() {
		r.mu.Lock()
		stale := r.retryGen != gen
		if !stale {
			r.retryTimer = nil
		}
		r.mu.Unlock()
		if !stale {
			_ = r.start(p)
		}
	})
	return d
}

// cancelRetryLocked drops a pending start retry and reports whether there was
// one.
func (r *Runner) cancelRetryLocked() bool {
	r.retryGen++
	if r.retryTimer == nil {
		return false
	}
	r.retryTimer.Stop()
	r.retryTimer = nil
	return true
}

// emitStatus pushes status, throttled to ~10/s with a trailing emit.
func (r *Runner) emitStatus() {
	if r.cfg.Events == nil {
		return
	}
	r.statusMu.Lock()
	since := time.Since(r.lastEmit)
	if since < 100*time.Millisecond {
		if !r.pendingStatus {
			r.pendingStatus = true
			time.AfterFunc(100*time.Millisecond-since, func() {
				r.statusMu.Lock()
				r.pendingStatus = false
				r.lastEmit = time.Now()
				r.statusMu.Unlock()
				r.cfg.Events.Status(r.Status())
			})
		}
		r.statusMu.Unlock()
		return
	}
	r.lastEmit = time.Now()
	r.statusMu.Unlock()
	r.cfg.Events.Status(r.Status())
}

type sink struct{ r *Runner }

func (s *sink) Logf(format string, args ...any) { s.r.logf(format, args...) }
func (s *sink) Activity(ev syncengine.ActivityEvent) {
	if s.r.cfg.Events != nil {
		s.r.cfg.Events.Activity(ev)
	}
}
func (s *sink) StatusChanged() { s.r.emitStatus() }
