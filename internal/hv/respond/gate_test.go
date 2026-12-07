package respond

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/hv/fleet"
	"github.com/Dukotah/hv/internal/hv/pane"
	"tuios.dev/harness"
)

// THE PERMANENT GATE (docs/ROADMAP.md).
//
// Zellij's native Windows port ships with multi-line paste broken: each pasted
// line submits separately (zellij#3865), which makes a multiplexer useless for
// agent work. hv's Phase 0 spike proved charmbracelet/x/vt does not have that
// bug, and the roadmap makes keeping it a permanent gate for every lane that
// touches paste, key encoding or the pane write path.
//
// This lane touches it twice: a queued message is pasted into an agent's input
// box, and a text answer to a prompt is too. So both go through the gate here —
// once against a recording typist, which pins hv's own behaviour (ONE paste,
// newlines intact, ONE submit, in that order), and once against the real x/vt
// backend, which pins the bytes that reach the PTY (bracketed, with no carriage
// return inside the brackets).

// recordingTypist logs every call in order, which is what lets the gate assert
// "one paste then one submit" rather than "a paste happened and a key happened".
type recordingTypist struct{ ops []string }

func (r *recordingTypist) Paste(text []byte) error {
	r.ops = append(r.ops, "paste:"+string(text))
	return nil
}

func (r *recordingTypist) SendKey(k pane.KeyEvent) error {
	name := k.Code
	if name == "" {
		name = k.Text
	}
	r.ops = append(r.ops, "key:"+name)
	return nil
}

const threeLines = "look at internal/hv/respond\nthen run the tests\nthen push"

func TestPasteGateQueuedMultiLineMessageIsOnePasteThenOneSubmit(t *testing.T) {
	rec := &recordingTypist{}
	q := testQueue(t)
	key := QueueKey(claudeSession())
	if _, err := q.Add(key, threeLines, ""); err != nil {
		t.Fatal(err)
	}
	d := &Deliverer{
		Queue:  q,
		Peeker: peekerOn(t, screen(t, "idle")),
		Pane:   func(fleet.Session) (Typist, bool) { return rec, true },
	}
	got, err := d.Deliver(context.Background(), claudeSession())
	if err != nil || !got.Delivered {
		t.Fatalf("Deliver = %+v, %v", got, err)
	}

	want := []string{"paste:" + threeLines, "key:enter"}
	if strings.Join(rec.ops, "|") != strings.Join(want, "|") {
		t.Fatalf("ops = %q, want %q: a three-line message must be ONE paste, unsubmitted, then one submit", rec.ops, want)
	}
	if n := strings.Count(rec.ops[0], "\n"); n != 2 {
		t.Fatalf("the pasted text has %d newlines, want 2: the lines were not kept together", n)
	}
	keys := 0
	for _, op := range rec.ops {
		if strings.HasPrefix(op, "key:") {
			keys++
		}
	}
	if keys != 1 {
		t.Fatalf("%d keys were sent, want 1: a submit per line is exactly the zellij#3865 bug", keys)
	}
}

func TestPasteGateTextAnswerIsOnePasteThenOneSubmit(t *testing.T) {
	rec := &recordingTypist{}
	p := &Peeker{Registry: textAgentManifest(t), Screen: screenFunc(wordyPrompt())}
	r := &Responder{Peeker: p, Pane: func(fleet.Session) (Typist, bool) { return rec, true }}
	peek := mustPeek(t, p, wordySession())

	if _, err := r.Respond(context.Background(), wordySession(), Choice{Action: harness.ActionText, Text: "use the staging bucket", Token: peek.Token}); err != nil {
		t.Fatalf("Respond: %v", err)
	}
	want := []string{"paste:use the staging bucket", "key:enter"}
	if strings.Join(rec.ops, "|") != strings.Join(want, "|") {
		t.Fatalf("ops = %q, want %q", rec.ops, want)
	}
}

// TestPasteGateThroughTheRealEmulator drives the x/vt backend hv actually
// ships, with bracketed paste enabled the way Claude Code enables it (DECSET
// 2004, measured — see claude-code.toml's [input] block), and asserts the bytes
// that reach the PTY.
func TestPasteGateThroughTheRealEmulator(t *testing.T) {
	v := pane.NewVT(100, 30, 100)
	defer v.Close()

	// Input must be drained for the pane's whole life: SendKey/Paste write into
	// an unbuffered pipe (see PaneBackend.Input).
	var mu struct {
		buf bytes.Buffer
		ch  chan struct{}
	}
	mu.ch = make(chan struct{})
	go func() {
		defer close(mu.ch)
		io.Copy(&mu.buf, v.Input())
	}()

	// The program turns bracketed paste on, as Claude Code does at startup.
	if _, err := v.Write([]byte("\x1b[?2004h")); err != nil {
		t.Fatal(err)
	}
	if err := planFor(registry(t), "claude-code").typeInto(v, threeLines); err != nil {
		t.Fatalf("typeInto: %v", err)
	}
	v.Close()
	select {
	case <-mu.ch:
	case <-time.After(5 * time.Second):
		t.Fatal("the input drain did not finish")
	}

	out := mu.buf.String()
	const start, end = "\x1b[200~", "\x1b[201~"
	if !strings.HasPrefix(out, start) {
		t.Fatalf("input = %q, want it to open with a bracketed-paste start", out)
	}
	i := strings.Index(out, end)
	if i < 0 {
		t.Fatalf("input = %q, want a bracketed-paste end", out)
	}
	body := out[len(start):i]
	if body != threeLines {
		t.Fatalf("pasted body = %q, want the text unchanged", body)
	}
	if strings.ContainsAny(body, "\r") {
		t.Fatalf("pasted body = %q: a carriage return inside the paste is a submit per line", body)
	}
	// Exactly one submit, after the paste closes.
	after := out[i+len(end):]
	if strings.Count(after, "\r") != 1 {
		t.Fatalf("after the paste = %q, want exactly one carriage return", after)
	}
	if strings.Count(out, start) != 1 || strings.Count(out, end) != 1 {
		t.Fatalf("input = %q, want exactly one paste", out)
	}
}
