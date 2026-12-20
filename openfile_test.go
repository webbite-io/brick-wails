package main

import "testing"

func TestFileArg(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
		ok   bool
	}{
		{nil, "", false},
		{[]string{`C:\Users\Ann Lee\Brick\Plan.wdoc`}, `C:\Users\Ann Lee\Brick\Plan.wdoc`, true},
		{[]string{"/home/u/Brick/Notes (2).webbite"}, "/home/u/Brick/Notes (2).webbite", true},
		// Flags start the app as usual.
		{[]string{"--dry-run"}, "", false},
		{[]string{"-psn_0_12345"}, "", false},
		{[]string{""}, "", false},
		// The desktop passes one file; anything else isn't an open.
		{[]string{"a.wdoc", "b.wdoc"}, "", false},
	} {
		got, ok := fileArg(tc.args)
		if got != tc.want || ok != tc.ok {
			t.Errorf("fileArg(%q) = %q, %v; want %q, %v", tc.args, got, ok, tc.want, tc.ok)
		}
	}
}
