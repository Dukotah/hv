package usage

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

func line(id string, at time.Time, in, cw, cr, out int, content string) string {
	return fmt.Sprintf(`{"type":"assistant","timestamp":%q,"message":{"id":%q,"model":"claude-x","usage":{"input_tokens":%d,"cache_creation_input_tokens":%d,"cache_read_input_tokens":%d,"output_tokens":%d},"content":[%s]}}`+"\n",
		at.Format(time.RFC3339Nano), id, in, cw, cr, out, content)
}

func call(id, name, input string) string {
	return fmt.Sprintf(`{"type":"tool_use","id":%q,"name":%q,"input":%s}`, id, name, input)
}

func write(t *testing.T, path, s string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if _, err := f.WriteString(s); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, r *Reader, path string) Report {
	t.Helper()
	rep, err := r.Read(path, t0)
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

// A reply is written once per content block with the usage so far. Adding the
// lines up would count one reply several times over.
func TestAReplyWrittenInSeveralLinesIsCountedOnce(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a.jsonl")
	write(t, p, `{"type":"user","message":{"content":"the word \"assistant\" in a prompt"}}`+"\n"+
		line("m1", t0.Add(-time.Hour), 2, 100, 5000, 3, `{"type":"text","text":"x"}`)+
		line("m1", t0.Add(-time.Hour), 2, 100, 5000, 40, call("c1", "Bash", `{"command":"ls"}`))+
		"not json \"assistant\"\n"+
		line("m2", t0.Add(-time.Minute), 1, 10, 6000, 7, `{"type":"text","text":"y"}`))
	rep := read(t, &Reader{}, p)
	want := Tokens{Input: 3, CacheWrite: 110, CacheRead: 11000, Output: 47}
	if rep.Tokens != want || rep.Replies != 2 || rep.Tokens.New() != 160 {
		t.Fatalf("got %+v", rep)
	}
	if rep.Recent != 18 || !rep.LastAt.Equal(t0.Add(-time.Minute)) || rep.Model != "claude-x" {
		t.Fatalf("recent %d, last %v, model %q", rep.Recent, rep.LastAt, rep.Model)
	}
}

func TestReaderFollowsAGrowingFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a.jsonl")
	r := &Reader{}
	write(t, p, line("m1", t0, 0, 0, 0, 5, ""))
	if got := read(t, r, p).Tokens.Output; got != 5 {
		t.Fatalf("output = %d", got)
	}
	// A line caught half-written is not lost and not counted early.
	next := line("m2", t0, 0, 0, 0, 7, "")
	write(t, p, next[:40])
	if got := read(t, r, p).Tokens.Output; got != 5 {
		t.Fatalf("half a line: output = %d", got)
	}
	write(t, p, next[40:])
	if got := read(t, r, p).Tokens.Output; got != 12 {
		t.Fatalf("after the rest: output = %d", got)
	}
	// Rewritten shorter: start again rather than report what is gone.
	if err := os.Truncate(p, 0); err != nil {
		t.Fatal(err)
	}
	write(t, p, line("m9", t0, 0, 0, 0, 1, ""))
	if got := read(t, r, p).Tokens.Output; got != 1 {
		t.Fatalf("after a rewrite: output = %d", got)
	}
}

func TestSubagentsCountTowardsTheirChat(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "chat.jsonl")
	write(t, p, line("m1", t0, 0, 0, 0, 5, ""))
	write(t, filepath.Join(dir, "chat", "subagents", "agent-1.jsonl"), line("s1", t0, 0, 0, 0, 100, ""))
	write(t, filepath.Join(dir, "chat", "subagents", "agent-1.meta.json"), "{}")
	write(t, filepath.Join(dir, "other", "subagents", "agent-2.jsonl"), line("s2", t0, 0, 0, 0, 900, ""))
	rep := read(t, &Reader{}, p)
	if rep.Tokens.Output != 105 || rep.Subagents != 1 {
		t.Fatalf("got %+v", rep)
	}
}

func TestRepeatsAreTheRunTheChatIsInNow(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a.jsonl")
	r := &Reader{}
	same := func(from, n int) {
		for i := from; i < from+n; i++ {
			id := fmt.Sprintf("c%d", i)
			l := line("m"+id, t0, 0, 0, 0, 1, call(id, "Bash", `{"command":"go test"}`))
			write(t, p, l+l) // a repeated line is not a repeated call
		}
	}
	same(0, RepeatWarn-1)
	if rep := read(t, r, p); rep.Repeats != 0 {
		t.Fatalf("warned at %d: %+v", RepeatWarn-1, rep)
	}
	same(50, 1)
	if rep := read(t, r, p); rep.Repeats != RepeatWarn || rep.RepeatTool != "Bash" {
		t.Fatalf("got %+v", rep)
	}
	write(t, p, line("z", t0, 0, 0, 0, 1, call("z", "Bash", `{"command":"go vet"}`)))
	if rep := read(t, r, p); rep.Repeats != 0 {
		t.Fatalf("still warning after the agent moved on: %+v", rep)
	}
}

func TestNoTranscript(t *testing.T) {
	if _, err := (&Reader{}).Read(filepath.Join(t.TempDir(), "none.jsonl"), t0); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("err = %v", err)
	}
}
