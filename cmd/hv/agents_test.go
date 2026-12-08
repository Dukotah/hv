package main

import (
	"reflect"
	"testing"

	"github.com/Dukotah/hv/internal/hv/config"
)

func TestAgentFlagResolvesTheRightCommand(t *testing.T) {
	cfg := config.Config{SkipPermissions: true}
	for _, c := range []struct {
		agent string
		want  []string
		err   bool
	}{
		{"", []string{"claude", "--dangerously-skip-permissions"}, false},
		{"codex", []string{"codex", "--dangerously-bypass-approvals-and-sandbox"}, false},
		{"opencode", []string{"opencode"}, false},
		{"not-an-agent", nil, true},
	} {
		got, err := agentCommand(cfg, c.agent)
		if (err != nil) != c.err || !reflect.DeepEqual(got, c.want) {
			t.Errorf("agentCommand(%q) = %v, %v; want %v (err %v)", c.agent, got, err, c.want, c.err)
		}
	}
}
