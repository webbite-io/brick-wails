//go:build linux

package main

import (
	"slices"
	"testing"
)

func TestHostEnv(t *testing.T) {
	const app = "/tmp/.mount_brick-AbC123"
	env := []string{
		"HOME=/home/u",
		"APPDIR=" + app,
		"APPIMAGE=/home/u/.local/bin/brick-ui",
		"PATH=" + app + "/usr/bin/:" + app + "/usr/sbin/:/home/u/.local/bin:/usr/bin",
		"LD_LIBRARY_PATH=" + app + "/usr/lib/:" + app + "/lib64/:",
		"XDG_DATA_DIRS=" + app + "/usr/share/:/usr/local/share/:/usr/share/",
		"PYTHONHOME=" + app + "/usr/",
		"GSETTINGS_SCHEMA_DIR=" + app + "/usr/share/glib-2.0/schemas/:",
		// Only paths inside the image go, not ones that merely share a prefix.
		"OTHER=" + app + "-old/x:/opt/y",
		"DISPLAY=:0",
	}
	want := []string{
		"HOME=/home/u",
		"PATH=/home/u/.local/bin:/usr/bin",
		"XDG_DATA_DIRS=/usr/local/share/:/usr/share/",
		"OTHER=" + app + "-old/x:/opt/y",
		"DISPLAY=:0",
	}
	if got := hostEnv(env, app+"/"); !slices.Equal(got, want) {
		t.Errorf("hostEnv:\n got %q\nwant %q", got, want)
	}
}
