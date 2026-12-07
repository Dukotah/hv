package respond

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Dukotah/hv/internal/hv/fleet"
	"github.com/Dukotah/hv/internal/hv/pane"
	"tuios.dev/harness"
)

// SAFETY: nothing in this package's tests touches a real agent. Every screen is
// a file under testdata, every input path is a pane.Fake, and every queue lives
// in t.TempDir(). There are live Claude Code sessions on the machine this was
// written on; not one byte may reach them.

var (
	regOnce sync.Once
	regOne  *harness.Registry
)

// registry loads the bundled manifests once. No user directory is passed: the
// tests must read the manifests hv ships with, not whatever is in the home
// directory of whoever runs them.
func registry(t *testing.T) *harness.Registry {
	t.Helper()
	regOnce.Do(func() {
		reg, errs := harness.Load()
		if len(errs) > 0 {
			for _, e := range errs {
				t.Logf("manifest load: %v", e)
			}
		}
		regOne = reg
	})
	if regOne == nil {
		t.Fatal("no harness registry")
	}
	return regOne
}

// screen loads a fixture, dropping the "#" header and the --- separator so what
// is left is the screen exactly as a pane would render it. The fixture format
// is harness's own, because five of these files are its corpus verbatim.
func screen(t *testing.T, name string) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "screens", name+".txt"))
	if err != nil {
		t.Fatalf("fixture %s: %v", name, err)
	}
	_, body, ok := strings.Cut(string(data), "\n---\n")
	if !ok {
		t.Fatalf("fixture %s: no --- line between header and screen", name)
	}
	return strings.Split(strings.TrimRight(body, "\n"), "\n")
}

// screenFunc serves one fixture as a session's screen.
func screenFunc(lines []string) fleet.ScreenFunc {
	return func(context.Context, fleet.Session) ([]string, bool) { return lines, true }
}

// shiftingScreen serves a different fixture after the first read, which is how
// the stale-prompt tests make the screen move between a peek and an answer.
func shiftingScreen(first, then []string) fleet.ScreenFunc {
	var mu sync.Mutex
	n := 0
	return func(context.Context, fleet.Session) ([]string, bool) {
		mu.Lock()
		defer mu.Unlock()
		n++
		if n == 1 {
			return first, true
		}
		return then, true
	}
}

func claudeSession() fleet.Session {
	return fleet.Session{
		ID:        "pid:4242",
		SessionID: "cf334e8c-269a-49c6-ab81-34f7a7d5c80a",
		Harness:   "claude-code",
		Kind:      fleet.KindInteractive,
		State:     fleet.StateNeedsInput,
		PID:       4242,
	}
}

func peekerOn(t *testing.T, lines []string) *Peeker {
	t.Helper()
	return &Peeker{Registry: registry(t), Screen: screenFunc(lines)}
}

// fakePane is a pane.Fake plus a PaneFunc over it.
func fakePane() (*pane.Fake, PaneFunc) {
	f := pane.NewFake(100, 30)
	return f, func(fleet.Session) (Typist, bool) { return f, true }
}

// failingTypist fails on Paste, for the "delivery failed after the claim" path.
type failingTypist struct {
	*pane.Fake
	err error
}

func (f failingTypist) Paste([]byte) error { return f.err }

// textAgentManifest writes a user manifest for an agent whose prompt takes an
// answer in words, because no bundled manifest offers answers.text and the
// text path has to be tested against a real manifest rather than a stub.
func textAgentManifest(t *testing.T) *harness.Registry {
	t.Helper()
	dir := t.TempDir()
	toml := `schema_version = 1
id             = "wordy"
display_name   = "Wordy"
priority       = 10

[detect]
comm = ["wordyagent"]

[screen]
enabled   = true
fold_case = true
lines     = 10

[[screen.rule]]
state    = "needs_input"
priority = 30
kind     = "question"
message  = "Asks a question in words."
all      = ["what should i do instead?"]

[screen.rule.answers]
text = true
deny = { keys = ["esc"] }

[[screen.rule]]
state    = "idle"
priority = 5
message  = "Waits at its prompt."
region   = "prompt_box"
regex    = ['^\s*>']

[prompt_box]
region = "prompt_box"
empty  = ['\A[\s]*(?:>[\s]*)?\z']
source = "hv test manifest"

[input]
submit          = "cr"
bracketed_paste = true
source          = "hv test manifest"
`
	if err := os.WriteFile(filepath.Join(dir, "wordy.toml"), []byte(toml), 0o600); err != nil {
		t.Fatal(err)
	}
	reg, errs := harness.Load(dir)
	for _, e := range errs {
		t.Fatalf("test manifest did not load: %v", e)
	}
	if reg.Lookup("wordy") == nil {
		t.Fatal("test manifest loaded but id wordy is not in the registry")
	}
	return reg
}

func wordySession() fleet.Session {
	s := claudeSession()
	s.Harness = "wordy"
	return s
}

const wordyPromptScreen = "I cannot run that.\n\nWhat should I do instead?\n"

func wordyPrompt() []string { return strings.Split(wordyPromptScreen, "\n") }

func wordyIdle() []string {
	return []string{"⏺ done", "", "──────────", ">", "──────────"}
}
