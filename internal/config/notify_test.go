package config

import "testing"

func TestNotifyMode(t *testing.T) {
	for _, tc := range []struct {
		env, file, want string
		ok              bool
	}{
		{"", "", DefaultNotify, true},
		{"", "bell", NotifyBell, true},
		{"", " Both ", NotifyBoth, true},
		{"off", "both", NotifyOff, true}, // the shell wins
		{"", "loud", DefaultNotify, false},
		{"nope", "bell", DefaultNotify, false},
	} {
		t.Setenv(NotifyEnv, tc.env)
		got, ok := Config{Notify: tc.file}.NotifyMode()
		if got != tc.want || ok != tc.ok {
			t.Errorf("env %q file %q: got %q, %v; want %q, %v", tc.env, tc.file, got, ok, tc.want, tc.ok)
		}
	}
}

func TestNotifiesFinishedDefaultsOn(t *testing.T) {
	if !(Config{}).NotifiesFinished() {
		t.Fatal("absent must mean on")
	}
	off := false
	if (Config{NotifyFinished: &off}).NotifiesFinished() {
		t.Fatal("false must mean off")
	}
}
