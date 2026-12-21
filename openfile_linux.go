//go:build linux

package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// openURLExternal opens u in the default browser, without the app running.
func openURLExternal(u string) error {
	for _, cmd := range [][]string{{"xdg-open", u}, {"gio", "open", u}} {
		if _, err := exec.LookPath(cmd[0]); err != nil {
			continue
		}
		c := exec.Command(cmd[0], cmd[1:]...)
		if appDir := os.Getenv("APPDIR"); appDir != "" {
			c.Env = hostEnv(os.Environ(), appDir)
			c.Dir, _ = os.UserHomeDir()
		}
		return c.Run()
	}
	return errors.New("found neither xdg-open nor gio to open the browser with")
}

// hostEnv returns env without what the AppImage's AppRun added for the
// app itself: variables pointing into the mounted image (LD_LIBRARY_PATH,
// PYTHONHOME, …) and the image's entries in path lists such as PATH and
// XDG_DATA_DIRS. The browser launcher xdg-open starts outlives brick-ui,
// and once brick-ui exits the image is unmounted, so a launcher still
// loading the image's libraries dies before the browser opens.
func hostEnv(env []string, appDir string) []string {
	appDir = filepath.Clean(appDir)
	inImage := func(p string) bool {
		p = filepath.Clean(p)
		return p == appDir || strings.HasPrefix(p, appDir+"/")
	}
	out := make([]string, 0, len(env))
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		switch k {
		case "APPDIR", "APPIMAGE", "ARGV0", "OWD":
			continue
		}
		if !strings.Contains(v, appDir) {
			out = append(out, kv)
			continue
		}
		var kept []string
		for _, p := range strings.Split(v, ":") {
			if p != "" && !inImage(p) {
				kept = append(kept, p)
			}
		}
		if len(kept) > 0 {
			out = append(out, k+"="+strings.Join(kept, ":"))
		}
	}
	return out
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
