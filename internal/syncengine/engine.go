// Package syncengine is brick's two-way folder sync: a full reconcile of the
// remote tree against the local folder (driven by a filesystem watcher, an
// incremental check-updates poll and a periodic full backstop), plus live
// status for the UI.
//
// Ported from brick-cli cmd/brick/sync.go @ f3ef7bd — the syncEngine,
// reconcileAll and runSyncLoop. Reconcile semantics are kept identical; see
// internal/PARITY.md. Differences are limited to plumbing: logging and
// activity go through a Sink instead of log.Printf, timings are Options, the
// state path is injected, and there is no TUI/signal handling.
package syncengine

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/webbite-io/brick-wails/internal/storage"
)

// Sink receives the engine's log lines, activity and status-change pings.
// Implementations must be safe for concurrent use and must not block.
type Sink interface {
	Logf(format string, args ...any)
	Activity(ev ActivityEvent)
	StatusChanged()
}

// NopSink discards everything.
type NopSink struct{}

func (NopSink) Logf(string, ...any)    {}
func (NopSink) Activity(ActivityEvent) {}
func (NopSink) StatusChanged()         {}

// Options are the loop timings. Zero values take brick-cli's defaults.
type Options struct {
	PollInterval       time.Duration // remote check-updates poll (20s)
	Debounce           time.Duration // coalesce watcher events (750ms)
	FullReconcileEvery int           // polls between forced full reconciles (90 ≈ 30 min)
	RecentWindow       time.Duration // ignore watcher echoes of our own writes (3s)
}

func (o Options) withDefaults() Options {
	if o.PollInterval <= 0 {
		o.PollInterval = 20 * time.Second
	}
	if o.Debounce <= 0 {
		o.Debounce = 750 * time.Millisecond
	}
	if o.FullReconcileEvery <= 0 {
		o.FullReconcileEvery = 90
	}
	if o.RecentWindow <= 0 {
		o.RecentWindow = 3 * time.Second
	}
	return o
}

// Config builds an Engine.
type Config struct {
	Storage   *storage.Client
	Folder    string // absolute sync folder
	AccountID string
	RootID    string
	// ExcludeDirs are slash-separated folder paths relative to Folder.
	ExcludeDirs []string
	// FirstSync/ConflictMode: see Engine.firstSync.
	FirstSync    bool
	ConflictMode string
	StatePath    string
	Sink         Sink
	Options      Options
	// Kinds is the account's package-kind registry (which extension a
	// package's pointer file gets, and what one is called), shared with the
	// agent. nil makes the engine keep its own, with no disk cache.
	Kinds *storage.PackageKinds
}

// ErrPausedMidPass signals that a pass unwound early because the engine was
// paused. It is not a failure.
var ErrPausedMidPass = errors.New("sync paused mid-pass")

// ActivityEvent is one recent-activity entry. Kinds: upload, update,
// download, trash, trash-folder, remove, remove-folder, move, move-folder,
// keep-both; and for packages (see packages.go): add-package, move-package,
// copy-package, copy-package-failed, trash-package, remove-package,
// reject-pointer.
type ActivityEvent struct {
	Kind    string    `json:"kind"`
	RelPath string    `json:"relPath"`
	At      time.Time `json:"at"`
	// Noun is what the package an event is about is called ("document",
	// "item"), from the package-kind registry; empty for a file or folder.
	Noun string `json:"noun,omitempty"`
}

// InFlight is the single transfer in progress.
type InFlight struct {
	RelPath   string `json:"relPath"`
	Direction string `json:"direction"` // upload | download
}

// Counters are cumulative since the engine was created.
type Counters struct {
	Uploaded   int64 `json:"uploaded"`
	Downloaded int64 `json:"downloaded"`
	Deleted    int64 `json:"deleted"`
	Moved      int64 `json:"moved"`
}

// Status is the live status (same JSON shape as brick-cli's /v1/status).
type Status struct {
	State               string    `json:"state"` // starting | syncing | idle | error | paused
	Folder              string    `json:"folder"`
	LastError           string    `json:"lastError,omitempty"`
	LastSyncCompletedAt time.Time `json:"lastSyncCompletedAt,omitempty"`
	Counters            Counters  `json:"counters"`
	InFlight            *InFlight `json:"inFlight"`
}

const activityCap = 200

// Engine is one account's sync engine.
type Engine struct {
	sc        *storage.Client
	folder    string
	accountID string
	rootID    string
	statePath string
	sink      Sink
	opts      Options

	// excludeDirs is guarded by e.mu; changed mid-session only via
	// pendingExcludeDirs or ExcludeAndRemove.
	excludeDirs []string
	// pendingExcludeDirs holds an excludeDirs change made while the engine
	// runs (remote control's PATCH /settings), for the next reconcile pass to
	// adopt under e.mu. See QueueExcludeDirs.
	pendingExcludeDirs atomic.Pointer[[]string]

	// firstSync is true until the first reconcileAll pass *completes*.
	// conflictMode ("device", "brick" or "copy") says how to resolve a file
	// that exists on both sides with no sync history — only possible during
	// that first pass, when the folder was pre-populated.
	firstSync    bool
	conflictMode string

	mu    sync.Mutex // serializes reconcile + state access
	state *SyncState

	// remoteTree* mirror the remote tree as this engine last knew it
	// (buildRemoteTree's three maps), tagged with the server clock they are
	// accurate as of in remoteTreeAsOf (0 = no cache yet). Kept fresh on a
	// later pass by a cheap CheckUpdates probe against remoteTreeAsOf: either
	// nothing changed and the cache stands as-is, or the changed nodes the
	// probe names are patched straight in (applyRemoteDelta). Either way a
	// full recursive ListChildren walk of every folder is avoided, which
	// would otherwise happen on every single reconcile — including ones
	// triggered purely by a local filesystem change (the debounce worker in
	// Run), where the remote side is usually untouched.
	//
	// Safe to carry across passes despite ReconcileAll mutating these same
	// maps in place while it runs (ensureRemoteFolder adds folders it just
	// created; pruneRemoteSubtree removes a trashed folder's descendants):
	// Go maps are reference types, so the cache picks up those in-pass
	// changes too. Any OTHER change — including ones this same pass made
	// itself, like an upload, which reconcileFile never reflects back into
	// these maps — is still caught: it necessarily post-dates
	// remoteTreeAsOf, so the next pass's probe reports it as a change like
	// any other and it is patched in then.
	//
	// Guarded by e.mu like everything else ReconcileAll touches: only ever
	// read or written from inside a locked reconcileAll call.
	remoteTreeFiles    map[string]storage.Node
	remoteTreeFolders  map[string]storage.Node
	remoteTreeFolderID map[string]string
	remoteTreeAsOf     int64

	// remoteTreeIDToRel maps a remote node's ID to the rel path it is
	// currently cached under, across both remoteTreeFiles and
	// remoteTreeFolders. It exists so applyRemoteDelta can tell "this changed
	// node moved" apart from "this is the first time we have seen it" without
	// a linear scan of the tree: a changed node's row says where it lives
	// now, and only this index says where it used to. Rebuilt from scratch
	// alongside every full walk (buildRemoteIDIndex) and maintained
	// incrementally by everything that moves a cached node —
	// applyRemoteDelta, rewriteRemotePrefix, ensureRemoteFolder,
	// pruneRemoteSubtree. Never nil: New seeds it, so the writers above need
	// no nil check.
	remoteTreeIDToRel map[string]string

	// localTree* mirror the local sync folder the way remoteTree* mirror the
	// remote one: a snapshot carried across passes, kept fresh either by a full
	// buildLocalTree walk or by patching just the paths the filesystem watcher
	// named (applyLocalChanges), so a single edit doesn't cost a stat of every
	// file in the folder. localTreeValid is false until the first walk fills
	// them.
	//
	// Patched directly by anything that changes the folder from inside a pass
	// (downloadFile, the folder create/remove passes, a local removal in
	// reconcileFile), because our own writes are deliberately hidden from the
	// watcher — see markRecentlyWritten — and so would otherwise never reach
	// the cache. Guarded by e.mu, like remoteTree*.
	localTreeFiles map[string]int64
	localTreeDirs  map[string]bool
	localTreeValid bool

	// filesConverged is true once a pass has run the file pass over every
	// known file without being interrupted and without any of them failing.
	// Only then may the next pass trust a scoped set of affected rels; see the
	// file pass in reconcileAll for why.
	filesConverged bool

	// watching reports whether a filesystem watcher is actually feeding
	// notifyPath. Until Run says so — and never, if no watcher could be
	// created and the engine is polling only — no pass may trust the local
	// cache, since nothing would be reporting the changes it is meant to be
	// patched with.
	watching atomic.Bool

	// pendingMu guards the local-change set the watcher fills and the debounce
	// worker drains. Deliberately separate from e.mu: watcher events arrive on
	// their own goroutine at any time, including while a pass already holds
	// e.mu, and recording where a change happened must never wait on one.
	pendingMu    sync.Mutex
	pendingLocal map[string]bool
	pendingAll   bool

	// kinds is the account's package-kind registry (see
	// storage.PackageKinds): which extension a package's pointer file gets,
	// and what one is called. Never nil once New has run.
	kinds *storage.PackageKinds
	// rejectedPointers maps the rel path of a local pointer file this client
	// won't act on (another account's package, or one that is gone) to its
	// node id, so the refusal is reported once rather than on every pass.
	// Guarded by e.mu.
	rejectedPointers map[string]string
	// dryRunPointerLabels is set only by DryRun: what each new local pointer
	// would do (see planDryRunPointers).
	dryRunPointerLabels map[string]string

	downloaded atomic.Int64
	uploaded   atomic.Int64
	deleted    atomic.Int64
	moved      atomic.Int64

	recentMu        sync.Mutex
	recentlyWritten map[string]time.Time

	paused atomic.Bool
	// interrupts counts callers waiting to take e.mu between passes (see
	// ExcludeAndRemove): while non-zero, a pass in flight unwinds between
	// files as it does for a pause, without the user-visible pause.
	interrupts atomic.Int32
	trigger    chan struct{}

	ctrlMu        sync.RWMutex
	ctrlState     string
	ctrlLastError string
	ctrlLastSync  time.Time
	ctrlInFlight  *InFlight
	ctrlActivity  []ActivityEvent
	ctrlQuota     *storage.Quota
	ctrlQuotaAt   time.Time

	quotaErrOnce sync.Once
}

// New builds an engine, loading the persisted state from cfg.StatePath.
func New(cfg Config) *Engine {
	sink := cfg.Sink
	if sink == nil {
		sink = NopSink{}
	}
	var st *SyncState
	if cfg.StatePath != "" {
		st = LoadState(cfg.StatePath, cfg.Folder)
	} else {
		st = NewState(cfg.Folder)
	}
	e := &Engine{
		sc:                cfg.Storage,
		folder:            cfg.Folder,
		accountID:         cfg.AccountID,
		rootID:            cfg.RootID,
		statePath:         cfg.StatePath,
		sink:              sink,
		opts:              cfg.Options.withDefaults(),
		excludeDirs:       cfg.ExcludeDirs,
		firstSync:         cfg.FirstSync,
		conflictMode:      cfg.ConflictMode,
		state:             st,
		recentlyWritten:   map[string]time.Time{},
		remoteTreeIDToRel: map[string]string{},
		trigger:           make(chan struct{}, 1),
		kinds:             cfg.Kinds,
	}
	if e.kinds == nil {
		e.kinds = storage.NewPackageKinds(cfg.Storage, "")
	}
	e.ctrlState = "starting"
	return e
}

// syncLogPrefix starts every log line about something the sync engine did,
// the way "Remote Control: " starts every remote control one — the form
// brick-cli writes the same lines to brick.log in ("Sync: Uploaded a.txt").
// Its TUI shows them with an icon after the prefix, which brick.log leaves out.
const syncLogPrefix = "Sync: "

func (e *Engine) logf(format string, args ...any) { e.sink.Logf(format, args...) }

// Notify wakes the debounced reconcile worker for a local change whose location
// the caller cannot name — an out-of-band touch of the sync folder (see
// PauseAndWait), or a resume. The pass it triggers re-walks the sync folder
// rather than trusting the cached local tree, since there is nothing to say
// which part of the cache is now wrong. Callers that do know use notifyPath.
func (e *Engine) Notify() {
	e.pendingMu.Lock()
	e.pendingAll = true
	e.pendingMu.Unlock()
	e.wake()
}

// notifyPath is Notify for a change the filesystem watcher located: rel (slash
// separated, relative to the sync folder) is recorded so the pass it triggers
// can patch the cached local tree for just that path instead of walking the
// whole folder. Safe to call while a pass holds e.mu.
func (e *Engine) notifyPath(rel string) {
	if rel == "" || rel == "." {
		// No usable path — fall back to "something changed, somewhere" rather
		// than silently recording nothing.
		e.Notify()
		return
	}
	e.pendingMu.Lock()
	if e.pendingLocal == nil {
		e.pendingLocal = map[string]bool{}
	}
	e.pendingLocal[rel] = true
	e.pendingMu.Unlock()
	e.wake()
}

// drainLocalChanges takes the local changes recorded since the last drain:
// changed are the located ones, and unknown is set if anything arrived through
// Notify without a path, in which case changed cannot be assumed complete.
func (e *Engine) drainLocalChanges() (changed []string, unknown bool) {
	e.pendingMu.Lock()
	defer e.pendingMu.Unlock()
	if len(e.pendingLocal) > 0 {
		changed = make([]string, 0, len(e.pendingLocal))
		for rel := range e.pendingLocal {
			changed = append(changed, rel)
		}
		e.pendingLocal = nil
	}
	unknown, e.pendingAll = e.pendingAll, false
	return changed, unknown
}

// hasPendingLocal reports whether the watcher has reported anything the
// debounce worker hasn't acted on yet — i.e. whether the cached local tree is
// known to be out of date. Deliberately a peek and not a drain: the reports
// belong to the debounce worker, whose quiet period is what keeps a burst of
// writes from being uploaded half-written.
func (e *Engine) hasPendingLocal() bool {
	e.pendingMu.Lock()
	defer e.pendingMu.Unlock()
	return e.pendingAll || len(e.pendingLocal) > 0
}

func (e *Engine) wake() {
	select {
	case e.trigger <- struct{}{}:
	default:
	}
}

func (e *Engine) setState(s string) {
	e.ctrlMu.Lock()
	e.ctrlState = s
	e.ctrlMu.Unlock()
	e.sink.StatusChanged()
}

func (e *Engine) setSynced() {
	e.ctrlMu.Lock()
	e.ctrlState = "idle"
	e.ctrlLastError = ""
	e.ctrlLastSync = time.Now()
	e.ctrlMu.Unlock()
	e.sink.StatusChanged()
}

func (e *Engine) setSyncError(err error) {
	e.ctrlMu.Lock()
	e.ctrlState = "error"
	e.ctrlLastError = err.Error()
	e.ctrlMu.Unlock()
	e.sink.StatusChanged()
}

func (e *Engine) setInFlight(relPath, direction string) {
	e.ctrlMu.Lock()
	e.ctrlInFlight = &InFlight{RelPath: relPath, Direction: direction}
	e.ctrlMu.Unlock()
	e.sink.StatusChanged()
}

func (e *Engine) clearInFlight() {
	e.ctrlMu.Lock()
	e.ctrlInFlight = nil
	e.ctrlMu.Unlock()
	e.sink.StatusChanged()
}

func (e *Engine) publishActivity(kind, relPath string) {
	e.publishActivityEvent(ActivityEvent{Kind: kind, RelPath: relPath, At: time.Now()})
}

// publishPackageActivity is publishActivity for an event about a package of
// kind, named with the kind's noun.
func (e *Engine) publishPackageActivity(kind, relPath, packageKind string) {
	e.publishActivityEvent(ActivityEvent{Kind: kind, RelPath: relPath, At: time.Now(), Noun: e.kinds.Noun(packageKind)})
}

func (e *Engine) publishActivityEvent(ev ActivityEvent) {
	e.ctrlMu.Lock()
	e.ctrlActivity = append(e.ctrlActivity, ev)
	if len(e.ctrlActivity) > activityCap {
		e.ctrlActivity = e.ctrlActivity[len(e.ctrlActivity)-activityCap:]
	}
	e.ctrlMu.Unlock()
	e.sink.Activity(ev)
	e.sink.StatusChanged()
}

// RecentActivity returns up to limit events, newest first.
func (e *Engine) RecentActivity(limit int) []ActivityEvent {
	e.ctrlMu.RLock()
	defer e.ctrlMu.RUnlock()
	n := len(e.ctrlActivity)
	if limit > n || limit < 0 {
		limit = n
	}
	out := make([]ActivityEvent, limit)
	for i := 0; i < limit; i++ {
		out[i] = e.ctrlActivity[n-1-i]
	}
	return out
}

// SetPaused pauses or resumes. Resuming wakes the reconcile worker at once.
// A pass already in flight stops between files (see checkInterrupted).
func (e *Engine) SetPaused(p bool) {
	if !e.paused.CompareAndSwap(!p, p) {
		return
	}
	if p {
		e.logf(syncLogPrefix + "Paused")
	} else {
		e.logf(syncLogPrefix + "Resumed")
		e.Notify()
	}
	e.sink.StatusChanged()
}

// PauseAndWait pauses and blocks until any in-flight reconcile pass has
// finished, so the caller may touch the sync folder out-of-band.
func (e *Engine) PauseAndWait() {
	e.SetPaused(true)
	e.mu.Lock()   //nolint:staticcheck // barrier
	e.mu.Unlock() //nolint:staticcheck
}

func (e *Engine) checkInterrupted(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if e.paused.Load() || e.interrupts.Load() > 0 {
		return ErrPausedMidPass
	}
	return nil
}

// Status returns the live status; "paused" overlays the reconcile state.
func (e *Engine) Status() Status {
	e.ctrlMu.RLock()
	defer e.ctrlMu.RUnlock()
	state := e.ctrlState
	if e.paused.Load() {
		state = "paused"
	}
	var inflight *InFlight
	if e.ctrlInFlight != nil {
		c := *e.ctrlInFlight
		inflight = &c
	}
	return Status{
		State:               state,
		Folder:              e.folder,
		LastError:           e.ctrlLastError,
		LastSyncCompletedAt: e.ctrlLastSync,
		Counters: Counters{
			Uploaded:   e.uploaded.Load(),
			Downloaded: e.downloaded.Load(),
			Deleted:    e.deleted.Load(),
			Moved:      e.moved.Load(),
		},
		InFlight: inflight,
	}
}

// RefreshQuota fetches and caches the account's storage quota.
func (e *Engine) RefreshQuota(ctx context.Context) (*storage.Quota, error) {
	if e.sc == nil {
		return nil, errors.New("no storage client")
	}
	q, err := e.sc.Quota(ctx)
	if err != nil {
		return nil, err
	}
	e.ctrlMu.Lock()
	e.ctrlQuota, e.ctrlQuotaAt = q, time.Now()
	e.ctrlMu.Unlock()
	e.sink.StatusChanged()
	return q, nil
}

func (e *Engine) refreshQuotaAsync(ctx context.Context) {
	go func() {
		if _, err := e.RefreshQuota(ctx); err != nil && ctx.Err() == nil {
			e.quotaErrOnce.Do(func() { e.logf("could not read storage quota: %v", err) })
		}
	}()
}

// Quota returns the cached quota (nil until fetched) and its fetch time.
func (e *Engine) Quota() (*storage.Quota, time.Time) {
	e.ctrlMu.RLock()
	defer e.ctrlMu.RUnlock()
	return e.ctrlQuota, e.ctrlQuotaAt
}

func (e *Engine) markRecentlyWritten(abs string) {
	e.recentMu.Lock()
	e.recentlyWritten[abs] = time.Now()
	e.recentMu.Unlock()
}

func (e *Engine) isRecentlyWritten(abs string) bool {
	e.recentMu.Lock()
	defer e.recentMu.Unlock()
	t, ok := e.recentlyWritten[abs]
	if !ok {
		return false
	}
	if time.Since(t) > e.opts.RecentWindow {
		delete(e.recentlyWritten, abs)
		return false
	}
	return true
}

// isOwnEcho reports whether a watcher event is most likely the echo of a
// file the engine itself just wrote (downloadFile, writePointer), which must
// not be read back as a local edit. The engine's writes only ever create or
// replace a file, so a remove or rename of a path that is now gone is the
// user's, even within RecentWindow: dropping it would hide the old name in a
// rename, and the new name alone would read as a copy (for a package
// pointer, a second package, with the original trashed by the next full
// pass). Costs one Lstat, and only for such events on a recently written
// path; a replace-in-place echo (kqueue and Windows report the replaced
// target as removed) still finds the file and stays suppressed.
func (e *Engine) isOwnEcho(ev fsnotify.Event) bool {
	if !e.isRecentlyWritten(ev.Name) {
		return false
	}
	if ev.Has(fsnotify.Remove) || ev.Has(fsnotify.Rename) {
		if _, err := os.Lstat(ev.Name); errors.Is(err, fs.ErrNotExist) {
			return false
		}
	}
	return true
}

func (e *Engine) saveStateLocked() {
	if e.statePath == "" {
		return
	}
	if err := e.state.Save(e.statePath); err != nil {
		e.logf("could not save sync state: %v", err)
	}
}

func (e *Engine) saveState() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.saveStateLocked()
}

// Summary is a one-line counter summary for the log.
func (e *Engine) Summary() string {
	return fmt.Sprintf("downloaded %d, uploaded %d, removed %d, moved %d",
		e.downloaded.Load(), e.uploaded.Load(), e.deleted.Load(), e.moved.Load())
}
