//go:build darwin

package main

import "os/exec"

// openURLExternal opens u in the default browser, without the app running.
// Only reached from a terminal: Finder hands files to the running app
// instead (see handleOpenedFile).
func openURLExternal(u string) error {
	return exec.Command("open", u).Run()
}

// showOpenError has nothing to add on macOS: a terminal launch already
// printed msg to stderr.
func showOpenError(string) {}
