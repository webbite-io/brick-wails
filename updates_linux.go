//go:build linux

package main

import "github.com/webbite-io/brick-wails/internal/update"

// updateMenuLabel is the tray update item's resting label.
const updateMenuLabel = "Check for Updates"

// pendingMenuLabel is the update item's label once a check has found a newer
// release.
const pendingMenuLabel = "Install Update"

// updateIsDownload is false on Linux: the update window's button runs the
// install script itself (see install).
const updateIsDownload = false

// selfUpdating is always true on Linux, where the app's own check
// (updates_github.go) is the only way an update arrives.
func selfUpdating() bool { return true }

// install launches the installer in the user's default terminal and quits the
// app, which closes every window. The terminal survives the quit since it's a
// separate process.
func (s *UpdateService) install() error {
	if err := update.OpenInTerminal(); err != nil {
		return err
	}
	s.app.Quit()
	return nil
}
