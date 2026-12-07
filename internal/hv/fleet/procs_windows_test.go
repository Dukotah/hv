package fleet

import "testing"

func TestClaudeServicesAreNotAgents(t *testing.T) {
	cases := []struct {
		args []string
		want bool
	}{
		{[]string{"claude"}, false},
		{[]string{`C:/bin/claude.exe`, "--dangerously-skip-permissions"}, false},
		{[]string{"claude", "--continue"}, false},
		{[]string{"claude", "daemon", "run", "--origin", "transient"}, true},
		{[]string{"claude", "agents", "--json", "--all"}, true},
		{nil, false},
	}
	for _, c := range cases {
		if got := isClaudeService(c.args); got != c.want {
			t.Errorf("isClaudeService(%v) = %v, want %v", c.args, got, c.want)
		}
	}
}
