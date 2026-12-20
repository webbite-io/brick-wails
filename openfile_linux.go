//go:build linux

package main

import (
	"errors"
	"os/exec"
)

// openURLExternal opens u in the default browser, without the app running.
func openURLExternal(u string) error {
	for _, cmd := range [][]string{{"xdg-open", u}, {"gio", "open", u}} {
		if _, err := exec.LookPath(cmd[0]); err != nil {
			continue
		}
		return exec.Command(cmd[0], cmd[1:]...).Run()
	}
	return errors.New("found neither xdg-open nor gio to open the browser with")
}

// showOpenError shows msg in a dialog, with whichever dialog tool the
// desktop has; the message also goes to stderr either way.
func showOpenError(msg string) {
	for _, cmd := range [][]string{
		{"zenity", "--error", "--title", appName, "--text", msg},
		{"kdialog", "--title", appName, "--error", msg},
		{"notify-send", appName, msg},
	} {
		if _, err := exec.LookPath(cmd[0]); err == nil {
			_ = exec.Command(cmd[0], cmd[1:]...).Run()
			return
		}
	}
}
