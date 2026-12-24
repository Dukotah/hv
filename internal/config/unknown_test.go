package config

import (
	"encoding/json"
	"slices"
	"testing"
)

func TestUnknownKeys(t *testing.T) {
	raw := []byte(`{
	  "project_roots": ["~/src"],
	  "Agent": "codex",
	  "notfiy": "off",
	  "agents": {
	    "opus": {"command": ["claude"], "comand": ["x"]},
	    "mine": {"skip_permissions_args": ["--auto"]}
	  }
	}`)
	got, err := UnknownKeys(raw)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"agents.opus.comand", "notfiy"}
	if !slices.Equal(got, want) {
		t.Fatalf("UnknownKeys = %v, want %v", got, want)
	}
}

func TestUnknownKeysOfAnEveryFieldConfigIsEmpty(t *testing.T) {
	// Every field the struct has must count as known, or doctor would warn
	// about a key hv just added. Marshalling a Config with every field set
	// produces every key.
	yes := true
	raw, err := json.Marshal(Config{
		ProjectRoots: []string{"a"}, Command: []string{"a"}, Agent: "a",
		Agents:          map[string]AgentConfig{"x": {Command: []string{"a"}, SkipPermissionsArgs: []string{"b"}}},
		SkipPermissions: true, NoMouse: true, NoBanner: true, Notify: "off",
		NotifyFinished: &yes, OverseerMode: "watch",
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := UnknownKeys(raw)
	if err != nil || len(got) != 0 {
		t.Fatalf("UnknownKeys = %v, %v; want none", got, err)
	}
}

func TestUnknownKeysBadJSON(t *testing.T) {
	if _, err := UnknownKeys([]byte("{")); err == nil {
		t.Fatal("broken JSON must be an error")
	}
}
