package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/agents"
	"github.com/Dukotah/hv/internal/fleet"
	"github.com/Dukotah/hv/internal/rank"
)

func TestUsageCoversChatsHVDidNotStart(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	const id = "11111111-2222-3333-4444-555555555555"
	dir := filepath.Join(cfg, "projects", agents.ClaudeProjectKey("/w/api"))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	reply := `{"type":"assistant","timestamp":"2026-12-22T12:00:00Z","message":{"id":"m","usage":{"input_tokens":1000,"cache_read_input_tokens":2500000,"output_tokens":500},"content":[]}}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, id+".jsonl"), []byte(reply), 0o600); err != nil {
		t.Fatal(err)
	}
	items := []rank.Item{
		{Session: fleet.Session{ID: "pid:1", PID: 1, Name: "fresh", CWD: "/w/web", State: fleet.StateIdle, SessionID: "99999999-2222-3333-4444-555555555555"}},
		{Session: fleet.Session{ID: "pid:2", PID: 2, Name: "outside", CWD: "/w/api", State: fleet.StateWorking, SessionID: id}},
		// The chat was started in /w/api and has since changed folder.
		{Session: fleet.Session{ID: "pid:3", PID: 3, Name: "moved", CWD: "/elsewhere", State: fleet.StateWorking, SessionID: id}},
	}
	chats := chatsFrom(items, map[int]bool{1: true}, time.Date(2026, 12, 22, 12, 1, 0, 0, time.UTC))
	if chats[0].Name != "outside" || chats[0].InHV || chats[0].Usage == nil || chats[0].Usage.Recent != 1500 {
		t.Fatalf("first = %+v", chats[0])
	}
	if chats[1].Name != "moved" || chats[1].Usage == nil {
		t.Fatalf("a chat that changed folder lost its transcript: %+v", chats[1])
	}
	if chats[2].Name != "fresh" || !chats[2].InHV || chats[2].Usage != nil {
		t.Fatalf("last = %+v", chats[2])
	}
	var b bytes.Buffer
	printUsage(&b, chats)
	for _, want := range []string{"1.5k", "2.5M", "no transcript"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("missing %q in:\n%s", want, b.String())
		}
	}
}
