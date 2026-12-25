package hook

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/Dukotah/hv/internal/fleet"
)

// Fuzz targets for the hook transport (issue #73). A hook payload is JSON the
// agent wrote to hv's stdin, a session id from it names a file on disk, and
// settings.json is a file the user (and other tools) edit by hand: all three
// are untrusted.
//
// Run one locally with, for example:
//
//	go test -run='^$' -fuzz='^FuzzClassify$' -fuzztime=60s ./internal/hook

var livePayloads = []string{liveSessionStart, liveUserPromptSubmit, liveStop, liveSessionEnd}

func addHookSeeds(f *testing.F) {
	for _, p := range livePayloads {
		f.Add("", []byte(p))
	}
	f.Add("Notification", []byte(`{"session_id":"s","notification_type":"permission_prompt","message":"Claude needs your permission to use Bash"}`))
	f.Add("Notification", []byte(`{"session_id":"s","notification_type":" idle_prompt ","message":"waiting\u001b[31m"}`))
	f.Add("Notification", []byte(`{"session_id":"s","notification_type":"brand_new_type","title":"x"}`))
	f.Add("PermissionRequest", []byte(`{"session_id":"../../.claude/settings","tool_name":"Bash\n\u0007"}`))
	f.Add("SubagentStop", []byte(`{"session_id":"s","last_assistant_message":"done"}`))
	f.Add("SomeFutureEvent", []byte(`{"session_id":"s"}`))
	f.Add("", []byte(`{"hook_event_name":"Elicitation","session_id":"s","message":"Pick one\u2028"}`))
	f.Add("Stop", []byte(`not json`))
}

// needsInputAllowed is the whole list of ways a hook event may become
// needs_input: an explicit permission request, an MCP elicitation, or a
// notification whose type is one hv documents as a question.
func needsInputAllowed(ev string, p payload) bool {
	switch ev {
	case EventPermissionRequest, EventElicitation:
		return true
	case EventNotification:
		_, ok := needsInputNotifications[strings.TrimSpace(p.NotificationType)]
		return ok
	}
	return false
}

func validState(s fleet.State) bool {
	switch s {
	case fleet.StateWorking, fleet.StateIdle, fleet.StateNeedsInput, fleet.StateDone, fleet.StateUnknown:
		return true
	}
	return false
}

// cleanText reports whether s is safe for a one-line TUI cell: no C0 or C1
// control, no DEL, no line or paragraph separator, valid UTF-8.
func cleanText(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) || r == 0x7f || r == 0x2028 || r == 0x2029 {
			return false
		}
	}
	return true
}

// FuzzClassify runs the event-to-state mapping on arbitrary event names and
// payloads, exactly as Handle prepares them. Properties:
//   - the state is one hv knows;
//   - an event never becomes needs_input unless it is one of the documented
//     asking events (the conservative rule in docs/ROADMAP.md: a wrong
//     needs_input trains the owner to ignore the Inbox);
//   - the reason names the event first and is clean, bounded one-line text,
//     however hostile the payload's message;
//   - only SessionEnd ends a session.
func FuzzClassify(f *testing.F) {
	addHookSeeds(f)
	f.Fuzz(func(t *testing.T, event string, data []byte) {
		var p payload
		_ = json.Unmarshal(data, &p)
		ev := strings.TrimSpace(event)
		if ev == "" {
			ev = strings.TrimSpace(p.HookEventName)
		}
		if ev == "" || !plausibleEvent(ev) {
			return
		}
		cls := classify(ev, p)
		if !validState(cls.state) {
			t.Fatalf("event %q gave state %q", ev, cls.state)
		}
		if cls.state == fleet.StateNeedsInput && !needsInputAllowed(ev, p) {
			t.Fatalf("event %q (notification_type %q) became needs_input", ev, p.NotificationType)
		}
		if !strings.HasPrefix(cls.reason, "hook "+ev) {
			t.Fatalf("reason %q does not name event %q first", cls.reason, ev)
		}
		if !cleanText(cls.reason) {
			t.Fatalf("reason is not clean one-line text: %q", cls.reason)
		}
		if n := utf8.RuneCountInString(cls.reason); n > 512 {
			t.Fatalf("reason is %d runes", n)
		}
		if cls.ended != (ev == EventSessionEnd) {
			t.Fatalf("event %q ended = %v", ev, cls.ended)
		}
	})
}

// FuzzHandle runs a whole hook invocation into a private state directory and
// reads it back. Properties:
//   - nothing is ever written outside the state directory, whatever the
//     session id says (a "../" id must not name a file);
//   - at most one entry results, and it is exactly what classify said;
//   - a payload with no usable event or session id writes nothing at all.
func FuzzHandle(f *testing.F) {
	addHookSeeds(f)
	f.Fuzz(func(t *testing.T, event string, data []byte) {
		parent := t.TempDir()
		dir := filepath.Join(parent, "state")
		if err := Handle("", event, data, dir); err != nil {
			t.Fatalf("Handle: %v", err)
		}
		ents, err := os.ReadDir(parent)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range ents {
			if e.Name() != "state" {
				t.Fatalf("Handle wrote %q outside its state directory", e.Name())
			}
		}

		var p payload
		_ = json.Unmarshal(data, &p)
		ev := strings.TrimSpace(event)
		if ev == "" {
			ev = strings.TrimSpace(p.HookEventName)
		}
		writes := ev != "" && plausibleEvent(ev) && strings.TrimSpace(p.SessionID) != ""

		got, err := (&Store{Dir: dir}).Load()
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if !writes {
			if len(got) != 0 {
				t.Fatalf("an unusable invocation wrote %+v", got)
			}
			return
		}
		if len(got) != 1 {
			t.Fatalf("one invocation left %d entries", len(got))
		}
		want := classify(ev, p)
		e := got[0]
		if e.State != want.state || e.Reason != want.reason || e.Event != ev || e.Ended != want.ended {
			t.Fatalf("stored %+v, classify said %+v", e, want)
		}
		if e.SessionID != strings.TrimSpace(p.SessionID) {
			t.Fatalf("stored session %q, payload said %q", e.SessionID, p.SessionID)
		}
	})
}

// FuzzBaseName checks the session-id-to-file-name mapping: the result never
// escapes the state directory, never contains the "." that separates a
// session's files, and is deterministic.
func FuzzBaseName(f *testing.F) {
	for _, s := range []string{liveSession, "../../.claude/settings.json", "a/b", `a\b`, "..", "con", "x.y", strings.Repeat("a", 97), "  padded  ", "\x00"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, id string) {
		base, err := baseName(id)
		if err != nil {
			if strings.TrimSpace(id) != "" {
				t.Fatalf("baseName(%q): %v", id, err)
			}
			return
		}
		if base == "" || len(base) > 96 || !safeID(base) {
			t.Fatalf("baseName(%q) = %q", id, base)
		}
		if filepath.Base(base) != base || strings.ContainsAny(base, `./\`) {
			t.Fatalf("baseName(%q) = %q is not a plain file stem", id, base)
		}
		again, _ := baseName(id)
		if again != base {
			t.Fatalf("baseName(%q) is not deterministic: %q then %q", id, base, again)
		}
	})
}

// FuzzInstallUninstall runs `hv hooks install` then `hv hooks uninstall` on an
// arbitrary settings.json in a temp dir. Properties (invariant 8 in
// AGENTS.md):
//   - a file hv refuses to rewrite is left byte-identical;
//   - after an install, Status says installed and current, and a second
//     install changes nothing;
//   - for a file that had none of hv's entries, install then uninstall gives
//     back the original bytes exactly.
func FuzzInstallUninstall(f *testing.F) {
	f.Add([]byte("{}\n"))
	f.Add([]byte(`{"model":"opus","hooks":{"Stop":[{"matcher":"","hooks":[{"type":"command","command":"say done"}]}]}}`))
	f.Add([]byte("{\n    \"permissions\": {\"allow\": [\"Bash(go test:*)\"]},\n    \"hooks\": {}\n}\n"))
	f.Add([]byte(`{"hooks":{"Stop":"not an array"}}`))
	f.Add([]byte(`{"hooks":{"PreToolUse":[{"hooks":[{"type":"command","command":"hv","args":["agent-hook","--marker=hv-agent-hook/v0"]}]}]}}`))
	f.Add([]byte(`{"a":1,"a":2}`))
	f.Add([]byte(`[]`))
	f.Add([]byte("  \n"))
	// A UTF-8 byte-order mark, as Windows PowerShell 5 writes it (#108).
	f.Add([]byte("\xef\xbb\xbf{\r\n  \"model\": \"sonnet\"\r\n}\r\n"))
	f.Add([]byte("\xef\xbb\xbf{}"))
	in := Installer{Binary: "/opt/hv/bin/hv", Dir: "/tmp/hv-fuzz-state"}
	f.Fuzz(func(t *testing.T, orig []byte) {
		path := filepath.Join(t.TempDir(), "settings.json")
		if err := os.WriteFile(path, orig, 0o600); err != nil {
			t.Fatal(err)
		}
		read := func() []byte {
			b, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			return b
		}
		if err := in.Install(path); err != nil {
			if !bytes.Equal(read(), orig) {
				t.Fatalf("a refused install changed the file: %v", err)
			}
			return
		}
		installed := read()
		ok, current, err := in.Status(path)
		if err != nil || !ok || !current {
			t.Fatalf("after install, Status = installed %v current %v err %v\n%s", ok, current, err, installed)
		}
		if err := in.Install(path); err != nil {
			t.Fatalf("second install: %v", err)
		}
		if !bytes.Equal(read(), installed) {
			t.Fatal("a second install changed the file")
		}
		if err := in.Uninstall(path); err != nil {
			t.Fatalf("uninstall: %v", err)
		}
		if bytes.Contains(orig, []byte(MarkerPrefix)) {
			return // hv's own old entries are meant to go
		}
		if got := read(); !bytes.Equal(got, orig) {
			t.Fatalf("install then uninstall is not byte-identical:\n orig %q\n  got %q", orig, got)
		}
	})
}
