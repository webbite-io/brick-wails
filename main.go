package main

import (
	"embed"
	"fmt"
	"image/color"
	"io"
	"log"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"

	"github.com/webbite-io/brick-wails/internal/auth"
	"github.com/webbite-io/brick-wails/internal/brickcfg"
	"github.com/webbite-io/brick-wails/internal/logfile"
	"github.com/webbite-io/brick-wails/internal/onboarding"
	"github.com/webbite-io/brick-wails/internal/runner"
	"github.com/webbite-io/brick-wails/internal/syncengine"
	"github.com/webbite-io/brick-wails/internal/trayicon"
	"github.com/webbite-io/brick-wails/internal/webapp"
)

//go:embed all:frontend/dist
var assets embed.FS

//go:embed build/tray/logo-wails-light.png
var trayIconLight []byte

//go:embed build/tray/logo-wails-dark.png
var trayIconDark []byte

// trayIconSet is one theme's tray icon in each of its three faces: plain, a
// blue dot for a waiting update, a yellow one for paused sync.
type trayIconSet struct{ plain, update, paused []byte }

// The app's name and one-line description, as the About window shows them.
const (
	appName        = "Brick Sync"
	appDescription = "Brick Sync — storage for all your devices"
)

// Build metadata and compile-time defaults, set via ldflags in production
// builds (see the Taskfiles / Makefile). Empty in dev builds, which instead
// load .env.local / .env.dev — the same rule brick-cli follows.
var (
	Version                 = "dev"
	BuildTime               = "unknown"
	GitCommit               = "unknown"
	DefaultAPIURL           = ""
	DefaultStorageAPIURL    = ""
	DefaultOAuthClientID    = ""
	DefaultOAuthScopes      = ""
	DefaultOAuthCallbackURL = ""
	DefaultWebOAuthClientID = ""
	DefaultWebURL           = ""
	DefaultHelpURL          = ""
)

func defaults() brickcfg.Defaults {
	return brickcfg.Defaults{
		APIURL: DefaultAPIURL, StorageAPIURL: DefaultStorageAPIURL, OAuthClientID: DefaultOAuthClientID,
		OAuthScopes: DefaultOAuthScopes, OAuthCallbackURL: DefaultOAuthCallbackURL,
		WebOAuthClientID: DefaultWebOAuthClientID, WebURL: DefaultWebURL, HelpURL: DefaultHelpURL,
	}
}

// openLog writes to <configDir>/brick.log — brick-cli's log file, kept to the
// same 10,000-line cap (see internal/logfile) — plus stderr when DEBUG=true.
// Lines are tagged "UI: " after the timestamp, so a shared log says which app
// wrote what; brick-cli tags its own "CLI: ".
//
// Timestamps come from logfile.NewTimestampWriter rather than the log
// package's own Ldate|Ltime, whose "2026/09/30 17:37:08" format can't be
// customized — the flags are 0 here precisely so that writer supplies
// "2026-09-30 17:37:08" instead, matching what brick-cli writes to the same
// file.
//
// Logging is best-effort: a log file that can't be opened (a read-only home,
// say) leaves the app running with stderr-only output.
func openLog(dir string, debug bool) *log.Logger {
	var out io.Writer = io.Discard
	if w, err := logfile.Open(dir); err == nil {
		out = w
	} else if debug {
		fmt.Fprintf(os.Stderr, "could not open %s: %v\n", logfile.Name, err)
	}
	if debug {
		out = io.MultiWriter(out, os.Stderr)
	}
	return log.New(logfile.NewTimestampWriter(out), "UI: ", 0)
}

// appEvents forwards runner output to the frontend and the log.
type appEvents struct {
	app      *application.App
	logger   *log.Logger
	onStatus func(runner.Status)
}

func (e *appEvents) Status(s runner.Status) {
	e.app.Event.Emit("brick:status", s)
	if e.onStatus != nil {
		e.onStatus(s)
	}
}
func (e *appEvents) Activity(ev syncengine.ActivityEvent) { e.app.Event.Emit("brick:activity", ev) }
func (e *appEvents) Logf(format string, args ...any)      { e.logger.Printf(format, args...) }

func main() {
	// A double-clicked Brick document on Windows and Linux: open it in the
	// browser and exit, before anything else starts (see openfile.go).
	maybeOpenFileArg()

	if brickcfg.ShouldLoadDevEnv(defaults()) {
		// Dev checkouts only (gitignored, absent from installs). Loaded in
		// order; a value from an earlier file wins.
		brickcfg.LoadDevEnv(brickcfg.DevEnvFiles...)
	}
	env := brickcfg.ResolveEnv(defaults())

	store, err := brickcfg.NewStore()
	if err != nil {
		log.Fatalf("config: %v", err)
	}

	// `brick-wails --dry-run` reports what a sync pass would do and exits,
	// without a window, a tray icon or the instance lock — the headless way
	// to exercise the reconcile logic. Handled before anything starts up so
	// it leaves no trace in the log either.
	maybeRunDryRun(env, store)

	logger := openLog(store.Dir(), env.Debug)
	logger.Printf("Brick Sync %s starting (api=%s storage=%s config=%s)", Version, env.APIURL, env.StorageAPIURL, store.Path())
	if env.OAuthClientID == "" {
		logger.Printf("warning: OAUTH_CLIENT_ID is not set; login will fail (see .env.example)")
	}
	// Before any window exists, so the desktop has the entry to match the
	// first one against.
	// Switched from the tray menu and the setup wizard alike.
	loginStart := newStartAtLogin(ensureDesktopEntry(logger), logger)

	tokens, err := auth.NewTokenSource(store, env.APIURL, env.OAuthClientID)
	if err != nil {
		log.Fatalf("config: %v", err)
	}

	evs := &appEvents{logger: logger}
	run := runner.New(runner.Config{Env: env, Store: store, Tokens: tokens, Version: Version, BuildTime: BuildTime, GitCommit: GitCommit, Events: evs})
	flow := onboarding.New(env, store, tokens)

	var setupWindow *application.WebviewWindow
	identity := &identityWatcher{store: store, client: auth.NewClient(tokens), logger: logger}
	syncSvc := &SyncService{runner: run, identity: identity.current}
	onbSvc := &OnboardingService{flow: flow, runner: run, loginStart: loginStart, window: func() *application.WebviewWindow { return setupWindow }}
	// Bound on every platform, including macOS (where Sparkle takes its place)
	// and the Windows MSIX package (where the Microsoft Store does), so the
	// generated frontend bindings don't depend on the OS that generates them.
	updSvc := &UpdateService{logger: logger, version: Version}
	var removeWindow, addWindow *application.WebviewWindow
	rcSvc := &RemoteControlService{
		removeWindow: func() *application.WebviewWindow { return removeWindow },
		addWindow:    func() *application.WebviewWindow { return addWindow },
	}
	var selectiveWindow *application.WebviewWindow
	selSvc := &SelectiveSyncService{runner: run, window: func() *application.WebviewWindow { return selectiveWindow }}
	updater := newAppUpdater(logger, updSvc)

	app := application.New(application.Options{
		Name:        appName,
		Description: appDescription,
		Services: []application.Service{
			application.NewService(syncSvc),
			application.NewService(onbSvc),
			application.NewService(updSvc),
			application.NewService(rcSvc),
			application.NewService(selSvc),
		},
		Assets: application.AssetOptions{Handler: application.AssetFileServerFS(assets)},
		Mac: application.MacOptions{
			// Tray-only app: no Dock icon, no menu bar.
			ActivationPolicy: application.ActivationPolicyAccessory,
		},
		Windows: application.WindowsOptions{DisableQuitOnLastWindowClosed: true},
		OnShutdown: func() {
			logger.Printf("shutting down")
			flow.CancelLogin()
			run.Stop()
		},
	})
	evs.app, syncSvc.app, onbSvc.app, updSvc.app, rcSvc.app, selSvc.app = app, app, app, app, app, app
	// The Windows installer asks a running Brick to quit before replacing it.
	listenForQuitRequest(app, logger)

	// The popover is attached to the tray icon (Dropbox-style): hidden until
	// the icon is clicked; closing it just hides it. On Windows it shows on the
	// taskbar while open, like the other windows: Wails keeps a window off the
	// taskbar by making it a tool window, whose thin title bar has no icon and
	// looks out of place next to every other app's.
	// It is an ordinary window otherwise, not kept above others: that never
	// took effect on Linux (Wayland has no protocol for it), and on macOS it
	// covered whatever window had focus.
	popover := app.Window.NewWithOptions(application.WebviewWindowOptions{
		Name: "Brick",
		// Linux falls back to Name for an empty title; macOS leaves it blank.
		Title:  "Brick",
		Width:  420,
		Height: 650,
		// Same sizing as the setup window: resizable upwards only, with the
		// default size as the floor.
		MinWidth:         420,
		MinHeight:        650,
		Hidden:           true,
		BackgroundColour: application.NewRGB(24, 24, 27),
		URL:              "/",
	})
	popover.RegisterHook(events.Common.WindowClosing, func(e *application.WindowEvent) {
		popover.Hide()
		e.Cancel()
	})

	// The setup window hosts startup routing and the onboarding wizard (see
	// frontend/src/startup.ts). It starts hidden: on launch the frontend
	// routes, and only shows the window when the user has something to do —
	// a configured machine goes straight to syncing. Closing it hides it; the
	// tray's "Set Up Brick" item brings it back.
	setupWindow = app.Window.NewWithOptions(application.WebviewWindowOptions{
		Name:   "Setup",
		Title:  "Brick Sync",
		Width:  420,
		Height: 680,
		// Resizable upwards only: the default size is also the floor, so a step
		// with a long list can be given more room but the layout never gets
		// squeezed below what it was designed for.
		MinWidth:         420,
		MinHeight:        680,
		Hidden:           true,
		BackgroundColour: application.NewRGB(24, 24, 27),
		URL:              "/startup.html",
	})
	setupWindow.RegisterHook(events.Common.WindowClosing, func(e *application.WindowEvent) {
		flow.CancelLogin()
		setupWindow.Hide()
		e.Cancel()
	})

	// Asks before a remote control root's tray item "Remove…" takes it out
	// (see frontend/src/remove.ts). Styled after the setup window, but sized
	// to its one question and not resizable. Closing it is the same as Cancel.
	removeWindow = app.Window.NewWithOptions(application.WebviewWindowOptions{
		Name:             "RemoveRoot",
		Title:            "Brick Sync",
		Width:            420,
		Height:           340,
		DisableResize:    true,
		Hidden:           true,
		BackgroundColour: application.NewRGB(24, 24, 27),
		URL:              "/remove.html",
	})
	removeWindow.RegisterHook(events.Common.WindowClosing, func(e *application.WindowEvent) {
		rcSvc.Cancel()
		e.Cancel()
	})
	// Shares a new folder over remote control, from the tray's "New Shared
	// Folder…" (see frontend/src/add.ts). The remove window's look, with a
	// folder to pick and the setup wizard's access-level choice below.
	addWindow = app.Window.NewWithOptions(application.WebviewWindowOptions{
		Name:             "AddRoot",
		Title:            "Brick Sync",
		Width:            420,
		Height:           480,
		DisableResize:    true,
		Hidden:           true,
		BackgroundColour: application.NewRGB(24, 24, 27),
		URL:              "/add.html",
	})
	addWindow.RegisterHook(events.Common.WindowClosing, func(e *application.WindowEvent) {
		rcSvc.CloseAdd()
		e.Cancel()
	})

	// Updates which top-level folders are synced, from the tray's "Selective
	// Sync…" (see frontend/src/selective.ts): the add window's look, at the
	// setup window's size since the folder list can be long, and resizable
	// upwards like it. Closing it is the same as Cancel.
	selectiveWindow = app.Window.NewWithOptions(application.WebviewWindowOptions{
		Name:             "SelectiveSync",
		Title:            "Brick Sync",
		Width:            420,
		Height:           680,
		MinWidth:         420,
		MinHeight:        680,
		Hidden:           true,
		BackgroundColour: application.NewRGB(24, 24, 27),
		URL:              "/selective.html",
	})
	selectiveWindow.RegisterHook(events.Common.WindowClosing, func(e *application.WindowEvent) {
		selSvc.Close()
		e.Cancel()
	})

	// On macOS, be in the Dock and Cmd-Tab while any window is open and
	// tray-only otherwise. Sparkle's windows count too (setUpdaterUIOpen);
	// the update window of the other platforms doesn't exist there.
	trackAppSwitcher(app, popover, setupWindow, removeWindow, addWindow, selectiveWindow)
	// On macOS, the app menu's About item opens Brick's own About window,
	// which links to the website.
	setupAboutWindow(app)
	// The frontend shows the window itself once it has routed and laid out the
	// screen (OnboardingService.ShowWindow). Showing it here instead would
	// present the previous screen's frame for an instant before the new one
	// renders.
	openSetup := func() {
		flow.Reset()
		app.Event.Emit("setup:open")
	}
	syncSvc.openSetup = openSetup

	// A Brick document opened from Finder (see openfile.go). Registered
	// before Run, so the file that launched the app isn't missed.
	app.Event.OnApplicationEvent(events.Common.ApplicationOpenedWithFile, func(e *application.ApplicationEvent) {
		handleOpenedFile(app, logger, e.Context().Filename())
	})

	tray := app.SystemTray.New()
	tray.SetTooltip("Brick Sync")
	// Both themes' badged faces are composited once here, at startup. A failed
	// composite costs the dot, not the tray icon.
	badge := func(icon []byte, c color.NRGBA) []byte {
		badged, err := trayicon.Badge(icon, c)
		if err != nil {
			logger.Printf("tray badge: %v", err)
			return icon
		}
		return badged
	}
	// Padded after badging, so the dot shrinks along with the glyph.
	pad := func(icon []byte) []byte {
		if trayIconScale == 1 {
			return icon
		}
		padded, err := trayicon.Pad(icon, trayIconScale)
		if err != nil {
			logger.Printf("tray icon: %v", err)
			return icon
		}
		return padded
	}
	faces := func(icon []byte) trayIconSet {
		return trayIconSet{
			plain:  pad(icon),
			update: pad(badge(icon, trayicon.UpdateBlue)),
			paused: pad(badge(icon, trayicon.PausedYellow)),
		}
	}
	lightIcons, darkIcons := faces(trayIconLight), faces(trayIconDark)

	// SetDarkModeIcon only auto-switches on Windows, so react to theme
	// changes explicitly on every platform. IsDarkMode() is only reliable
	// once the app has started.
	//
	// iconMu makes reading the two states and setting the icon one step: the
	// update check and the status feed both land here from their own
	// goroutines, and without it the loser of a race could leave the icon
	// showing what the winner had already moved on from.
	var iconMu sync.Mutex
	var updatePending, syncPaused atomic.Bool
	applyTrayIcon := func() {
		iconMu.Lock()
		defer iconMu.Unlock()
		icons := lightIcons
		if app.Env.IsDarkMode() {
			icons = darkIcons
		}
		switch {
		// A waiting update outranks paused sync: it's the one the user has
		// something to do about.
		case updatePending.Load():
			tray.SetIcon(icons.update)
		case syncPaused.Load():
			tray.SetIcon(icons.paused)
		default:
			tray.SetIcon(icons.plain)
		}
	}
	// Seeded before the app runs, so the tray registers with the Brick icon:
	// an unset icon registers Wails' own logo, which would show until the
	// ApplicationStarted call below replaced it. IsDarkMode() is false this
	// early, so this lands on the light face and that call corrects it.
	applyTrayIcon()
	// The title bars follow the desktop's light or dark mode too (see
	// applyWindowTheme), on the same two events.
	onTheme := func(*application.ApplicationEvent) {
		applyTrayIcon()
		applyWindowTheme(app.Env.IsDarkMode())
	}
	app.Event.OnApplicationEvent(events.Common.ApplicationStarted, onTheme)
	app.Event.OnApplicationEvent(events.Common.ThemeChanged, onTheme)

	menu := app.NewMenu()
	menu.Add("Open Brick Status").OnClick(func(*application.Context) {
		tray.ShowWindow()
		// Placing the window under the icon also lifts it to pop-up menu
		// level on macOS, above every other window and never lowered again;
		// put it back among ordinary windows. A no-op on Linux.
		popover.SetAlwaysOnTop(false)
	})
	openFolderItem := menu.Add("Open Brick Folder")
	openFolderItem.OnClick(func(*application.Context) { _ = syncSvc.OpenFolder() })
	// Off the UI thread: handing the session to the browser takes a round
	// trip to the auth server first (see webAppOpener), and the menu must not
	// sit open while that happens.
	webApp := &webapp.Opener{Env: env, Store: store, Tokens: tokens, Logger: logger, OpenURL: app.Browser.OpenURL}
	menu.Add("Open Brick App").OnClick(func(*application.Context) { go webApp.Open(auth.WebTargetFiles) })
	menu.AddSeparator()
	// Hidden until the startup routing has concluded what the machine needs
	// (see updateTray): the runner starts out not-configured, so an item shown
	// from the start would offer setup on every launch, including the ones
	// that are a second away from syncing.
	setupItem := menu.Add("Set Up Brick")
	setupItem.SetHidden(true)
	setupItem.OnClick(func(*application.Context) { openSetup() })
	pauseItem := menu.Add("Pause Sync")
	pauseItem.OnClick(func(*application.Context) {
		if run.Status().State == "paused" {
			syncSvc.Resume()
		} else {
			syncSvc.Pause()
		}
	})
	loginStart.addMenuItem(menu)
	// The remote control section comes between menu and tail. Its items
	// change with agentRoots, and Wails menus can't insert items in the
	// middle, so the tray's menu is put together from the three parts again
	// whenever they do.
	remote := newRemoteControlMenu(store, logger, run.ReloadAgent)
	remote.confirmRemove, remote.pickNewRoot = rcSvc.confirmRemove, rcSvc.pickNewRoot
	rcSvc.remove, rcSvc.add, rcSvc.status = remote.removeRoot, remote.newRoot, remote.status
	remote.onChange = func(s RemoteControlStatus) { app.Event.Emit("brick:remote-control", s) }
	identity.onChange = func(id Identity) { app.Event.Emit("brick:identity", id) }
	identity.refresh()
	tail := app.NewMenu()
	// Its own section, above the update item. Enabled once a sync folder is
	// configured, as "Open Brick Folder" is (see updateTray).
	selectiveItem := tail.Add("Selective Sync…")
	selectiveItem.OnClick(func(*application.Context) { selSvc.open() })
	tail.AddSeparator()
	// Wired by updater.start below: Sparkle on macOS, the app's own check on
	// Linux and in the Windows installer build, and none in the Windows MSIX
	// package, where the Microsoft Store updates the app.
	updateItem := updater.addMenuItem(tail)
	tail.Add("Quit Brick").OnClick(func(*application.Context) { app.Quit() })
	var layoutMu sync.Mutex
	layoutMenu := func() {
		layoutMu.Lock()
		defer layoutMu.Unlock()
		m := app.NewMenu()
		m.Append(menu)
		m.AddSeparator()
		m.Append(remote.menu())
		m.AddSeparator()
		m.Append(tail)
		tray.SetMenu(m)
	}
	remote.relayout = layoutMenu
	layoutMenu()
	tray.AttachWindow(popover).WindowOffset(4)
	// Route the click to the menu on every desktop, so left and right click
	// both open it (right click already does: Wails' default). Wails' default
	// for a left click toggles the attached window instead: on Linux, GNOME's
	// AppIndicator support always reveals the menu on click and that toggle
	// races it (under X11 both open); on macOS a menu bar item should drop its
	// menu on a plain click; and on Windows the status window popping up on a
	// left click hides the menu that a right click shows. The popover stays
	// one item away ("Open Brick Status").
	tray.OnClick(tray.OpenMenu)

	updater.start(app, updateItem, func(pending bool) {
		if updatePending.Swap(pending) != pending {
			applyTrayIcon()
		}
	})

	// Keep the tray in step with status. Also opens the setup window when a
	// running sync loses its session, so the user is asked to log in again.
	var trayMu sync.Mutex
	lastState := ""
	// Set once the frontend's startup routing has reached a verdict — see
	// onbSvc.onSettled below.
	var startupSettled atomic.Bool
	updateTray := func(s runner.Status) {
		trayMu.Lock()
		defer trayMu.Unlock()
		prev := lastState
		lastState = s.State
		openFolderItem.SetEnabled(s.Folder != "")
		selectiveItem.SetEnabled(s.Folder != "")
		needsSetup := true
		switch s.State {
		case runner.StateNotConfigured:
			tray.SetTooltip("Brick — not set up")
			setupItem.SetLabel("Set Up Brick")
		case runner.StateAuthRequired:
			tray.SetTooltip("Brick — login required")
			setupItem.SetLabel("Log In Again…")
		case runner.StateLocked:
			// Something else (the CLI, or on Windows another Brick) holds
			// the sync lock, so setup couldn't start a sync here anyway;
			// nothing to offer until it lets go.
			tray.SetTooltip(runner.LockedTooltip)
			needsSetup = false
		case runner.StateStopped:
			tray.SetTooltip("Brick — not syncing")
			setupItem.SetLabel("Start Syncing")
		case runner.StateOffline:
			// Retrying by itself; nothing to offer.
			tray.SetTooltip("Brick — waiting for the network")
			needsSetup = false
		case "error":
			tray.SetTooltip("Brick — error: " + s.LastError)
			needsSetup = false
		default:
			tray.SetTooltip("Brick — " + s.State)
			needsSetup = false
		}
		// The item stays away until startup routing has settled: until then
		// the state is only the runner's starting point, not a conclusion
		// about the machine.
		setupItem.SetHidden(!needsSetup || !startupSettled.Load())
		pauseItem.SetEnabled(s.Running)
		if s.State == "paused" {
			pauseItem.SetLabel("Resume Sync")
		} else {
			pauseItem.SetLabel("Pause Sync")
		}
		// The icon carries the paused state too. Only on a change: status
		// lands here every couple of seconds, and each SetIcon costs a tray
		// refresh.
		if paused := s.State == "paused"; syncPaused.Swap(paused) != paused {
			applyTrayIcon()
		}
		if s.State == runner.StateAuthRequired && prev != "" && prev != runner.StateAuthRequired {
			logger.Printf("session expired; asking the user to log in again")
			openSetup()
		}
	}
	evs.onStatus = updateTray
	// The startup routing in frontend/src/startup.ts decides what this machine
	// needs — and only then is the runner's state a verdict the tray can offer
	// the user something about.
	onbSvc.onSettled = func() {
		if !startupSettled.Swap(true) {
			updateTray(run.Status())
		}
	}

	// Periodic status push too, so relative times in the popover stay fresh
	// even when nothing changes.
	go func() {
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				evs.Status(run.Status())
				// Picks up agentRoots and remoteControl changed by the setup
				// wizard or brick-cli.
				remote.refresh(false)
				// Fetches the account name and user email after a new login.
				identity.refresh()
			case <-app.Context().Done():
				return
			}
		}
	}()

	// Wails only handles SIGINT/SIGTERM in server mode. A session logout or
	// shutdown sends SIGTERM, so route it through app.Quit → OnShutdown, which
	// stops sync cleanly (state saved, device deregistered, lock released).
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sigCh
		logger.Printf("received termination signal")
		app.Quit()
	}()

	if err := app.Run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
