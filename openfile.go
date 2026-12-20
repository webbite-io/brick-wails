package main

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/wailsapp/wails/v3/pkg/application"

	"github.com/webbite-io/brick-wails/internal/syncengine"
)

// Opening a Brick document — a package's pointer file, such as a Webbite
// Write .wdoc — from the desktop's file manager opens it in the browser, the
// way Google Drive's .gdoc files do. The installers register the pointer
// extensions with Brick (see build/filetypes).
//
// Windows and Linux start a new brick-ui with the file as its one argument:
// maybeOpenFileArg handles that before anything else starts, so a
// double-click doesn't bring up a second tray icon and sync. macOS instead
// hands the file to the running app (starting it if need be), which
// handleOpenedFile takes care of.

// maybeOpenFileArg opens the pointer file Brick was started with, if any,
// and exits; otherwise it returns and the app starts normally.
func maybeOpenFileArg() {
	path, ok := fileArg(os.Args[1:])
	if !ok {
		return
	}
	u, err := syncengine.PointerURL(path)
	if err == nil {
		err = openURLExternal(u)
	}
	if err != nil {
		msg := openErrorMessage(path, err)
		fmt.Fprintln(os.Stderr, msg)
		showOpenError(msg)
		os.Exit(1)
	}
	os.Exit(0)
}

// fileArg returns the file to open when args is a single path, as the
// desktop passes it. Flags (--dry-run, macOS's old -psn_…) aren't files.
func fileArg(args []string) (string, bool) {
	if len(args) != 1 || args[0] == "" || strings.HasPrefix(args[0], "-") {
		return "", false
	}
	return args[0], true
}

// handleOpenedFile opens a file the OS handed the running app.
func handleOpenedFile(app *application.App, logger *log.Logger, path string) {
	if path == "" {
		return
	}
	u, err := syncengine.PointerURL(path)
	if err == nil {
		err = app.Browser.OpenURL(u)
	}
	if err != nil {
		msg := openErrorMessage(path, err)
		logger.Print(msg)
		application.InvokeAsync(func() {
			app.Dialog.Error().SetTitle(appName).SetMessage(msg).Show()
		})
		return
	}
	logger.Printf("opened %s", path)
}

func openErrorMessage(path string, err error) string {
	return fmt.Sprintf("Couldn't open %q: %v.", filepath.Base(path), err)
}
