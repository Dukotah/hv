package platform

import "testing"

func TestTranslatePathPassthrough(t *testing.T) {
	// Non-Windows-drive paths are returned unchanged regardless of OS.
	for _, p := range []string{"", "/home/user/repo", "relative/path"} {
		if got := TranslatePath(p); got != p {
			t.Errorf("TranslatePath(%q) = %q, want unchanged", p, got)
		}
	}
}

func TestTranslatePathWSL(t *testing.T) {
	if !IsWSL() {
		t.Skip("translation only applies under WSL")
	}
	cases := map[string]string{
		`C:\Users\me\overseer`: "/mnt/c/Users/me/overseer",
		"D:/data":                 "/mnt/d/data",
	}
	for in, want := range cases {
		if got := TranslatePath(in); got != want {
			t.Errorf("TranslatePath(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestKillProcessTreeNoopOnInvalidPID(t *testing.T) {
	if err := KillProcessTree(0); err != nil {
		t.Errorf("KillProcessTree(0) = %v, want nil", err)
	}
	if err := KillProcessTree(-5); err != nil {
		t.Errorf("KillProcessTree(-5) = %v, want nil", err)
	}
}
