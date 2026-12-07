package fleet

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func TestParseClaudeAgents(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want []Session
		// wantErr says an error is expected alongside whatever parsed.
		wantErr bool
	}{{
		name: "background session is daemon hosted and attachable",
		in: `[{"id":"3a5c638e","cwd":"/w","kind":"background","startedAt":1794967317564,
		      "sessionId":"3a5c638e-4490-4cf1-b541-7d45e0a832fa","name":"nightly","state":"done"}]`,
		want: []Session{{
			ID:          "3a5c638e",
			SessionID:   "3a5c638e-4490-4cf1-b541-7d45e0a832fa",
			Name:        "nightly",
			CWD:         "/w",
			Kind:        KindBackground,
			State:       StateDone,
			StateReason: ClaudeReason,
			StartedAt:   time.UnixMilli(1794967317564),
			Attachable:  true,
		}},
	}, {
		name: "interactive session is pid keyed and not attachable",
		in:   `[{"pid":922,"cwd":"/w","kind":"interactive","startedAt":1796070528970,"sessionId":"u","name":"dev-9d","status":"busy"}]`,
		want: []Session{{
			ID:          "pid:922",
			SessionID:   "u",
			Name:        "dev-9d",
			CWD:         "/w",
			Kind:        KindInteractive,
			PID:         922,
			State:       StateWorking,
			StateReason: ClaudeReason,
			StartedAt:   time.UnixMilli(1796070528970),
		}},
	}, {
		name: "idle maps to idle and keeps the coarse-source warning",
		in:   `[{"pid":5,"kind":"interactive","status":"idle"}]`,
		want: []Session{{ID: "pid:5", Kind: KindInteractive, PID: 5, State: StateIdle, StateReason: ClaudeReason}},
	}, {
		name: "waiting maps to needs_input and carries waitingFor",
		in:   `[{"pid":7,"kind":"interactive","status":"waiting","waitingFor":"input needed"}]`,
		want: []Session{{
			ID: "pid:7", Kind: KindInteractive, PID: 7,
			State:       StateNeedsInput,
			StateReason: claudeWaitingReason + ": input needed",
		}},
	}, {
		name: "unknown status is unknown, not guessed",
		in:   `[{"pid":9,"kind":"interactive","status":"thinking-hard"}]`,
		want: []Session{{
			ID: "pid:9", Kind: KindInteractive, PID: 9,
			State:       StateUnknown,
			StateReason: `the Claude Code daemon listing reported status "thinking-hard", which hv does not recognise`,
		}},
	}, {
		name:    "a bad entry is skipped and the good ones survive",
		in:      `[{"kind":"interactive","status":"busy"},{"pid":3,"kind":"interactive","status":"busy"}]`,
		want:    []Session{{ID: "pid:3", Kind: KindInteractive, PID: 3, State: StateWorking, StateReason: ClaudeReason}},
		wantErr: true,
	}, {
		name:    "background without an id is skipped",
		in:      `[{"kind":"background","state":"done"}]`,
		want:    []Session{},
		wantErr: true,
	}, {
		name: "kind absent falls back to which key is present",
		in:   `[{"id":"ab12","state":"done"},{"pid":12,"status":"busy"}]`,
		want: []Session{
			{ID: "ab12", Kind: KindBackground, State: StateDone, StateReason: ClaudeReason, Attachable: true},
			{ID: "pid:12", Kind: KindInteractive, PID: 12, State: StateWorking, StateReason: ClaudeReason},
		},
	}, {
		name: "a stray warning line before the array does not cost the fleet",
		in:   "warning: update available\n[{\"pid\":4,\"kind\":\"interactive\",\"status\":\"busy\"}]\n",
		want: []Session{{ID: "pid:4", Kind: KindInteractive, PID: 4, State: StateWorking, StateReason: ClaudeReason}},
	}, {
		name:    "no array at all is an error",
		in:      "command not found\n",
		wantErr: true,
	}, {
		name:    "malformed array is an error",
		in:      `[{"pid":`,
		wantErr: true,
	}, {
		name: "empty array is an empty fleet, not an error",
		in:   `[]`,
		want: []Session{},
	}}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseClaudeAgents([]byte(tt.in))
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.want == nil {
				return
			}
			if len(got) != len(tt.want) {
				t.Fatalf("got %d sessions, want %d: %+v", len(got), len(tt.want), got)
			}
			for i := range tt.want {
				if got[i] != tt.want[i] {
					t.Errorf("session %d:\n got %+v\nwant %+v", i, got[i], tt.want[i])
				}
			}
		})
	}
}

// TestParseClaudeAgentsFixture runs the mapping over output captured from the
// real `claude agents --json --all` on this machine.
func TestParseClaudeAgentsFixture(t *testing.T) {
	raw, err := os.ReadFile("testdata/claude_agents.json")
	if err != nil {
		t.Fatal(err)
	}
	got, err := parseClaudeAgents(raw)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != 6 {
		t.Fatalf("got %d sessions, want 6", len(got))
	}

	bg := got[0]
	if bg.Kind != KindBackground || !bg.Attachable || bg.ID != "3a5c638e" || bg.State != StateDone {
		t.Errorf("background session mapped wrong: %+v", bg)
	}
	if bg.StartedAt.UnixMilli() != 1794967317564 {
		t.Errorf("startedAt should be epoch ms, got %v", bg.StartedAt)
	}

	waiting := got[1]
	if waiting.ID != "pid:834" || waiting.Kind != KindInteractive || waiting.Attachable {
		t.Errorf("interactive session mapped wrong: %+v", waiting)
	}
	if !waiting.InInbox() {
		t.Errorf("a waiting session belongs in the Inbox: %+v", waiting)
	}

	inbox := 0
	for _, s := range got {
		if s.InInbox() {
			inbox++
		}
		if s.StateReason == "" {
			t.Errorf("session %s has no StateReason", s.ID)
		}
	}
	if inbox != 1 {
		t.Errorf("got %d inbox sessions, want 1", inbox)
	}
}

func TestClaudeSourceScan(t *testing.T) {
	t.Run("happy path", func(t *testing.T) {
		src := &ClaudeSource{Run: func(context.Context) ([]byte, error) {
			return []byte(`[{"pid":11,"kind":"interactive","status":"busy"}]`), nil
		}}
		got, err := src.Scan(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || got[0].ID != "pid:11" {
			t.Fatalf("got %+v", got)
		}
		if src.Name() != "claude-agents" {
			t.Errorf("Name() = %q", src.Name())
		}
	})

	t.Run("partial output is returned with the error", func(t *testing.T) {
		boom := errors.New("exit status 1")
		src := &ClaudeSource{Run: func(context.Context) ([]byte, error) {
			return []byte(`[{"pid":11,"kind":"interactive","status":"busy"}]`), boom
		}}
		got, err := src.Scan(context.Background())
		if !errors.Is(err, boom) {
			t.Fatalf("err = %v, want it to wrap %v", err, boom)
		}
		if len(got) != 1 {
			t.Fatalf("a failing source must still hand back what it parsed, got %+v", got)
		}
	})

	t.Run("no output is an error and no sessions", func(t *testing.T) {
		src := &ClaudeSource{Run: func(context.Context) ([]byte, error) { return nil, nil }}
		got, err := src.Scan(context.Background())
		if err == nil || len(got) != 0 {
			t.Fatalf("got %+v, err %v", got, err)
		}
	})

	t.Run("context is honoured", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		src := &ClaudeSource{Run: func(ctx context.Context) ([]byte, error) { return nil, ctx.Err() }}
		_, err := src.Scan(ctx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	})
}

func TestClaudeReasonSaysItIsCoarse(t *testing.T) {
	// The product rests on a caller being able to tell a coarse state from a
	// precise one. If this wording loses the point, the Inbox cannot be trusted.
	for _, want := range []string{"needs_input", "busy/idle"} {
		if !strings.Contains(ClaudeReason, want) {
			t.Errorf("ClaudeReason should mention %q: %q", want, ClaudeReason)
		}
	}
}
