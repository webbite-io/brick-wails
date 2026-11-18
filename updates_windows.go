//go:build windows

package main

import "errors"

// updateMenuLabel is the tray update item's resting label.
const updateMenuLabel = "Check for Updates…"

// pendingMenuLabel is the update item's label once a check has found a newer
// release.
const pendingMenuLabel = "Download Update…"

// updateIsDownload is true on Windows: the update window's button downloads
// the installer (see install), which the user then runs themselves.
const updateIsDownload = true

// selfUpdating reports whether the app checks for its own updates, which it
// does when installed from the installer (`make package-windows-installer`).
// An MSIX package doesn't: the Microsoft Store installs its updates, and a
// packaged app can't replace its own install directory anyway. The
// UpdateService is bound either way (see main.go), so the generated frontend
// bindings stay the same whichever OS generates them.
func selfUpdating() bool { return !runningPackaged() }

// install opens the newer release's installer in the browser, which downloads
// it, and puts the update window away. The app keeps running until the user
// runs the installer, which asks it to quit before replacing it (see
// brick.closeRunningApp in build/windows/nsis/project.nsi).
func (s *UpdateService) install() error {
	info := s.pending.Load()
	if info == nil || info.DownloadURL == "" {
		return errors.New("no update to download")
	}
	if err := s.app.Browser.OpenURL(info.DownloadURL); err != nil {
		return err
	}
	s.Continue()
	return nil
}
