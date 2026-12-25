package overseer

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestDecide(t *testing.T) {
	type row struct {
		tool, args string
		want       [4]Decision // watch, cautious, semi, auto
	}
	looks := [4]Decision{Allow, Allow, Allow, Allow}
	work := [4]Decision{Deny, Ask, Allow, Allow}
	serious := [4]Decision{Deny, Ask, Ask, Allow}
	for _, r := range []row{
		{"list_agents", `{}`, looks},
		{"list_chats", `{}`, looks},
		{"agent_status", `{"agent":"a"}`, looks},
		{"peek_agent", `{"agent":"a"}`, looks},
		{"wait_for_agent", `{}`, looks},
		{"list_worktrees", `{"dir":"/r"}`, looks},
		{"list_queued", `{}`, looks},
		{"cancel_queued", `{"agent":"a","id":"all"}`, work},
		{"send_to_agent", `{"agent":"a","text":"go","queue":true}`, work},
		{"start_agent", `{"dir":"/w"}`, work},
		{"send_to_agent", `{"agent":"a","text":"go"}`, work},
		{"send_to_agent", `{"agent":"a","text":"go","force":false}`, work},
		{"send_to_agent", `{"agent":"a","text":"1","force":true}`, serious},
		{"send_to_agent", `{"agent":"a","text":"1","force":"yes"}`, serious},
		{"send_to_agent", `not json`, serious},
		{"send_to_agent", `{"agent":"a","option":"Yes, I trust this folder"}`, serious},
		{"stop_agent", `{"agent":"a"}`, serious},
		{"remove_worktree", `{"dir":"/r","name":"a"}`, serious},
		{"start_recording", `{"agent":"a"}`, serious},
		{"stop_recording", `{"agent":"a"}`, work},
		{"a_tool_added_later", `{}`, [4]Decision{Deny, Ask, Ask, Ask}},
		{"", ``, [4]Decision{Deny, Ask, Ask, Ask}},
	} {
		for i, m := range Modes {
			if got, why := Decide(m, r.tool, json.RawMessage(r.args)); got != r.want[i] || why == "" {
				t.Errorf("%s: %s %s = %s (%s), want %s", m, r.tool, r.args, got, why, r.want[i])
			}
		}
		if got, _ := Decide("nonsense", r.tool, json.RawMessage(r.args)); got == Allow && r.want != looks {
			t.Errorf("an unknown mode allowed %s", r.tool)
		}
	}
}

func TestParse(t *testing.T) {
	if m, err := Parse(""); m != Semi || err != nil {
		t.Errorf("default = %s, %v", m, err)
	}
	if m, err := Parse(" Auto "); m != Auto || err != nil {
		t.Errorf("Auto = %s, %v", m, err)
	}
	// A typo must not become a freer mode than was meant.
	if m, err := Parse("cautios"); m != Watch || err == nil {
		t.Errorf("typo = %s, %v", m, err)
	}
	m := Watch
	for range Modes {
		m = m.Next()
	}
	if m != Watch {
		t.Errorf("cycling did not come back round: %s", m)
	}
}

func TestCommandGivesOnlyHVsTools(t *testing.T) {
	dir := t.TempDir()
	cmd, err := Command(dir, `C:\Program Files\hv\hv.exe`, "opus", map[string]string{"HV_INSTANCE": "x"})
	if err != nil {
		t.Fatal(err)
	}
	line := strings.Join(cmd, " ")
	for _, want := range []string{"--tools= ", "--setting-sources= ", "--strict-mcp-config", "--permission-mode manual", "--model opus"} {
		if !strings.Contains(line, want) {
			t.Errorf("missing %q in %s", want, line)
		}
	}
	if !Is(cmd) || Is([]string{"claude", "--continue"}) || Is(nil) {
		t.Error("an overseer is not told apart from other agents")
	}
	b, err := os.ReadFile(cmd[4])
	if err != nil || !json.Valid(b) || !strings.Contains(string(b), `"overseer-gate"`) {
		t.Errorf("settings: %s, %v", b, err)
	}
}
