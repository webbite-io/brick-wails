package main

import "testing"

func TestRunCommandIs(t *testing.T) {
	const exe = `C:\Users\Ann Lee\AppData\Local\Programs\Webbite Brick\brick-ui.exe`
	for _, tc := range []struct {
		cmd  string
		want bool
	}{
		{runCommand(exe), true},
		{exe, true},
		{`"c:\users\ann lee\appdata\local\programs\webbite brick\BRICK-UI.EXE"`, true},
		{`"` + exe + `" --hidden`, true},
		{`"C:\Program Files\Webbite Brick\brick-ui.exe"`, false},
		{`"` + exe, false},
		{"", false},
	} {
		if got := runCommandIs(tc.cmd, exe); got != tc.want {
			t.Errorf("runCommandIs(%q) = %v, want %v", tc.cmd, got, tc.want)
		}
	}
}

func TestApprovedDisabled(t *testing.T) {
	for _, tc := range []struct {
		b    []byte
		want bool
	}{
		{nil, false},
		{[]byte{0x02, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}, false},
		{[]byte{0x06, 0, 0, 0}, false},
		{[]byte{0x03, 0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0, 0, 0, 0}, true},
		{[]byte{0x07}, true},
	} {
		if got := approvedDisabled(tc.b); got != tc.want {
			t.Errorf("approvedDisabled(% x) = %v, want %v", tc.b, got, tc.want)
		}
	}
}
