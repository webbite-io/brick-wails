//go:build windows

package main

import (
	"errors"
	"log"

	"github.com/wailsapp/wails/v3/pkg/application"
	"golang.org/x/sys/windows"
)

// quitEventName is the event the installer and uninstaller set to ask a
// running Brick to quit before they replace or remove it (brick.closeRunningApp
// in build/windows/nsis/project.nsi); keep the two in step. It's in the
// session's Local namespace, so it only reaches the copy the user installing
// is running.
const quitEventName = `Local\WebbiteBrickQuit`

// listenForQuitRequest quits the app, the same way the tray's "Quit Brick"
// does, once the installer sets quitEventName. The event's handle is never
// closed: Windows closes it as the process exits, which is how the installer
// tells Brick has gone.
func listenForQuitRequest(app *application.App, logger *log.Logger) {
	name, err := windows.UTF16PtrFromString(quitEventName)
	if err != nil {
		return
	}
	// Manual-reset, so every running copy sees it. A second copy finds the
	// event already there (ERROR_ALREADY_EXISTS) and waits on the same one.
	h, err := windows.CreateEvent(nil, 1, 0, name)
	if h == 0 || (err != nil && !errors.Is(err, windows.ERROR_ALREADY_EXISTS)) {
		logger.Printf("installer quit request: %v", err)
		return
	}
	go func() {
		if ev, err := windows.WaitForSingleObject(h, windows.INFINITE); err != nil || ev != windows.WAIT_OBJECT_0 {
			logger.Printf("installer quit request: %v", err)
			return
		}
		logger.Printf("quitting at the installer's request")
		app.Quit()
	}()
}
