package main

import (
	"path/filepath"
	"strings"
)

// The pieces of Windows' Run-key start at login (startatlogin_windows.go) that
// don't need Windows, kept here so they're tested on every platform.

// runCommand is the Run key's value for starting exe at login: the path
// quoted, as Windows wants for a path that may hold spaces.
func runCommand(exe string) string {
	return `"` + exe + `"`
}

// runCommandIs reports whether the Run key's value cmd starts exe, quoted or
// not. Windows paths are case-insensitive, so the comparison is too.
func runCommandIs(cmd, exe string) bool {
	cmd = strings.TrimSpace(cmd)
	if strings.HasPrefix(cmd, `"`) {
		end := strings.Index(cmd[1:], `"`)
		if end < 0 {
			return false
		}
		cmd = cmd[1 : end+1]
	}
	return strings.EqualFold(filepath.Clean(cmd), filepath.Clean(exe))
}

// approvedDisabled reads a value of Explorer's StartupApproved\Run key, where
// Windows records the switch Task Manager and Settings → Apps → Startup show
// for each Run entry. Its first byte is even while the entry is enabled (02,
// or 06 on some versions) and odd once the user has turned it off (03, 07);
// the rest is when they did. An empty value says nothing either way.
func approvedDisabled(b []byte) bool {
	return len(b) > 0 && b[0]&1 == 1
}
