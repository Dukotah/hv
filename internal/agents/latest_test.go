package agents

import (
	"reflect"
	"testing"
)

func TestContinuesLatest(t *testing.T) {
	for _, c := range []struct {
		cmd  []string
		want bool
	}{
		{[]string{"claude", "--continue"}, true},
		{[]string{"claude", "--dangerously-skip-permissions", "-c"}, true},
		{[]string{"claude", "--resume", "0f8e2c1a-1b4d-43be-a22a-8fbdfed119ec"}, false},
		{[]string{"claude"}, false},
		{[]string{"claude", "--", "--continue"}, false},
		{[]string{"codex", "resume", "--last"}, true},
		{[]string{"codex", "resume", "abc"}, false},
		{[]string{"gemini", "--resume", "latest"}, true},
		{[]string{"vim", "--continue"}, false},
	} {
		if got := ContinuesLatest(c.cmd); got != c.want {
			t.Errorf("ContinuesLatest(%q) = %v, want %v", c.cmd, got, c.want)
		}
	}
}

func TestFreshCommand(t *testing.T) {
	for _, c := range []struct {
		cmd, want []string
		ok        bool
	}{
		{[]string{"claude", "--dangerously-skip-permissions", "--continue"}, []string{"claude", "--dangerously-skip-permissions"}, true},
		{[]string{"claude", "-r", "abc", "--verbose"}, []string{"claude", "--verbose"}, true},
		{[]string{"claude"}, []string{"claude"}, true},
		{[]string{"codex", "resume", "--last", "--yolo"}, []string{"codex", "--yolo"}, true},
		{[]string{"codex", "resume", "abc"}, nil, false},
		{[]string{"sleep", "1"}, []string{"sleep", "1"}, true},
	} {
		got, ok := FreshCommand(c.cmd)
		if ok != c.ok || !reflect.DeepEqual(got, c.want) {
			t.Errorf("FreshCommand(%q) = %q, %v; want %q, %v", c.cmd, got, ok, c.want, c.ok)
		}
	}
}
