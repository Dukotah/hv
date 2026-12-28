package hook

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/fleet"
)

func TestCompletedPromptRequiresMatchingStop(t *testing.T) {
	start := time.Unix(1000, 0)
	for _, tc := range []struct {
		name   string
		events []string
		want   time.Time
	}{
		{"short", []string{EventUserPromptSubmit, EventStop}, start},
		{"tool", []string{EventUserPromptSubmit, EventPreToolUse, EventStop}, start},
		{"continued turn", []string{EventUserPromptSubmit, EventStop, EventPreToolUse, EventStop}, start},
		{"second prompt", []string{EventUserPromptSubmit, EventStop, EventUserPromptSubmit, EventStop}, start.Add(2 * time.Millisecond)},
		{"ended", []string{EventUserPromptSubmit, EventStop, EventSessionEnd, EventStop}, time.Time{}},
		{"no prompt", []string{EventStop}, time.Time{}},
		{"still running", []string{EventUserPromptSubmit, EventPreToolUse}, time.Time{}},
		{"restored", []string{EventUserPromptSubmit, EventSessionStart, EventStop}, time.Time{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Store{Dir: t.TempDir()}
			for i, event := range tc.events {
				if err := s.Write(Entry{SessionID: "s", Event: event, State: classify(event, payload{}).state, At: start.Add(time.Duration(i) * time.Millisecond)}); err != nil {
					t.Fatal(err)
				}
			}
			entries, err := s.Load()
			if err != nil || len(entries) != 1 {
				t.Fatalf("load: %v, %v", entries, err)
			}
			if got := entries[0].Session().CompletedPromptAt; !got.Equal(tc.want) {
				t.Fatalf("completed prompt at %v, want %v", got, tc.want)
			}
		})
	}
}

func TestWriteLoadRoundTrip(t *testing.T) {
	dir := t.TempDir()
	s := &Store{Dir: dir}
	want := Entry{
		SessionID:  "11111111-2222-3333-4444-555555555555",
		Harness:    HarnessClaudeCode,
		CWD:        "/home/u/repo",
		State:      fleet.StateNeedsInput,
		Reason:     "hook Notification(permission_prompt): asking",
		Event:      EventNotification,
		PromptKind: "approval",
		At:         time.Unix(1700000000, 0).UTC(),
	}
	if err := s.Write(want); err != nil {
		t.Fatalf("Write: %v", err)
	}
	got, err := s.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("Load returned %d entries, want 1", len(got))
	}
	g := got[0]
	if g.Schema != SchemaVersion {
		t.Errorf("Schema = %d, want %d", g.Schema, SchemaVersion)
	}
	if g.SessionID != want.SessionID || g.State != want.State || g.Reason != want.Reason || g.Event != want.Event || g.PromptKind != want.PromptKind {
		t.Errorf("round trip lost fields: %+v", g)
	}
	if !g.At.Equal(want.At) {
		t.Errorf("At = %v, want %v", g.At, want.At)
	}
	if g.WriterPID != os.Getpid() {
		t.Errorf("WriterPID = %d, want %d", g.WriterPID, os.Getpid())
	}
	if m, _ := filepath.Glob(filepath.Join(dir, want.SessionID+".*"+stateExt)); len(m) != 1 {
		t.Errorf("expected one state file named after the session id, found %v", m)
	}
}

// TestWriteIsAtomicUnderConcurrency is the constraint the whole state store
// exists to satisfy: several hook processes fire at once, and no reader may
// ever see a half-written file.
func TestWriteIsAtomicUnderConcurrency(t *testing.T) {
	dir := t.TempDir()
	s := &Store{Dir: dir}
	const writers = 24
	const rounds = 20

	base := time.Unix(1700000000, 0).UTC()
	var writersWG, readersWG sync.WaitGroup
	var reads atomic.Int64
	stop := make(chan struct{})
	readErr := make(chan error, 32)

	// Readers run throughout and assert every file they manage to read is
	// complete, parseable JSON with the right schema, through BOTH the raw
	// file read and the product's Load.
	for r := 0; r < 4; r++ {
		readersWG.Add(1)
		go func() {
			defer readersWG.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				got, err := s.Load()
				if err != nil {
					readErr <- fmt.Errorf("Load mid-storm: %w", err)
					return
				}
				if len(got) > 1 {
					readErr <- fmt.Errorf("Load mid-storm returned %d entries for one session", len(got))
					return
				}
				reads.Add(1)
				// readSharedDelete, not os.ReadFile: that IS the product's
				// read path, and on Windows the share mode it asks for is
				// what lets a writer prune a file a reader holds.
				names, _ := filepath.Glob(filepath.Join(dir, "sess.*"+stateExt))
				for _, name := range names {
					b, err := readSharedDelete(name)
					if err != nil {
						continue // pruned between the glob and the read
					}
					var e Entry
					if err := json.Unmarshal(b, &e); err != nil {
						readErr <- fmt.Errorf("torn file: %w: %q", err, string(b))
						return
					}
					if e.Schema != SchemaVersion || e.SessionID != "sess" {
						readErr <- fmt.Errorf("bad entry read: %+v", e)
						return
					}
				}
			}
		}()
	}

	for w := 0; w < writers; w++ {
		writersWG.Add(1)
		go func(w int) {
			defer writersWG.Done()
			for i := 0; i < rounds; i++ {
				e := Entry{
					SessionID: "sess",
					State:     fleet.StateWorking,
					Reason:    strings.Repeat("x", 64+w), // vary the length so a torn write shows
					Event:     EventUserPromptSubmit,
					At:        base.Add(time.Duration(w*rounds+i) * time.Millisecond),
				}
				// Every write must succeed, on every platform. Each one
				// renames onto a name of its own, so there is no shared
				// destination for Windows to refuse (it used to be one
				// <id>.json, and this test carried a Windows exemption for
				// the refusals that caused).
				if err := s.Write(e); err != nil {
					readErr <- fmt.Errorf("writer %d: %w", w, err)
					return
				}
			}
		}(w)
	}
	writersWG.Wait()
	close(stop)
	readersWG.Wait()

	select {
	case err := <-readErr:
		t.Fatal(err)
	default:
	}
	if reads.Load() == 0 {
		t.Fatal("the readers never completed a Load; nothing was proved")
	}

	entries, err := s.Load()
	if err != nil {
		t.Fatalf("Load after storm: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("storm left %d entries, want exactly 1", len(entries))
	}
	// Newest wins: whatever order the writers finished in, the state is the
	// latest event any of them wrote.
	if want := base.Add(time.Duration(writers*rounds-1) * time.Millisecond); !entries[0].At.Equal(want) {
		t.Fatalf("after the storm the state is the event at %v, want the newest, %v", entries[0].At, want)
	}
	// No temp files survive a clean run.
	names, _ := os.ReadDir(dir)
	for _, n := range names {
		if strings.Contains(n.Name(), ".tmp-") {
			t.Errorf("temp file left behind: %s", n.Name())
		}
	}
}

func TestWriteDropsOlderEvent(t *testing.T) {
	dir := t.TempDir()
	s := &Store{Dir: dir}
	newer := Entry{SessionID: "s", State: fleet.StateNeedsInput, Reason: "newer", Event: EventNotification, At: time.Unix(2000, 0)}
	older := Entry{SessionID: "s", State: fleet.StateWorking, Reason: "older", Event: EventUserPromptSubmit, At: time.Unix(1000, 0)}
	if err := s.Write(newer); err != nil {
		t.Fatal(err)
	}
	if err := s.Write(older); err != nil {
		t.Fatal(err)
	}
	got, err := s.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Reason != "newer" {
		t.Fatalf("older event overwrote newer: %+v", got)
	}
}

// writeLegacy writes an entry the way hv did before one-file-per-write: one
// <id>.json per session, replaced on every event.
func writeLegacy(t *testing.T, dir string, e Entry) {
	t.Helper()
	e.Schema = SchemaVersion
	b, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	name, err := fileName(e.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestLegacyLayoutStillReads is the upgrade guarantee: state a previous hv
// wrote in the single-file layout is still the session's state after the
// upgrade, until a newer event supersedes it.
func TestLegacyLayoutStillReads(t *testing.T) {
	dir := t.TempDir()
	s := &Store{Dir: dir}
	writeLegacy(t, dir, Entry{SessionID: "old", State: fleet.StateNeedsInput, Reason: "legacy", Event: EventNotification, At: time.Unix(1000, 0)})

	got, err := s.Load()
	if err != nil || len(got) != 1 || got[0].Reason != "legacy" {
		t.Fatalf("Load of a legacy file = %+v, %v", got, err)
	}

	// A newer event in the new layout wins, and supersedes the legacy file.
	if err := s.Write(Entry{SessionID: "old", State: fleet.StateWorking, Reason: "new", Event: EventUserPromptSubmit, At: time.Unix(2000, 0)}); err != nil {
		t.Fatal(err)
	}
	got, err = s.Load()
	if err != nil || len(got) != 1 || got[0].Reason != "new" {
		t.Fatalf("Load after a newer write = %+v, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "old.json")); !os.IsNotExist(err) {
		t.Errorf("the superseded legacy file is still there (%v)", err)
	}
}

// TestLegacyFileNewerThanAWriteIsKept covers the race the other way round: an
// older hv's hook wrote the legacy file AFTER the event a new hook is now
// writing late. The legacy file is newer, so it stays the state and stays on
// disk.
func TestLegacyFileNewerThanAWriteIsKept(t *testing.T) {
	dir := t.TempDir()
	s := &Store{Dir: dir}
	writeLegacy(t, dir, Entry{SessionID: "s", State: fleet.StateNeedsInput, Reason: "legacy-newer", Event: EventNotification, At: time.Unix(3000, 0)})
	if err := s.Write(Entry{SessionID: "s", State: fleet.StateWorking, Reason: "late", Event: EventUserPromptSubmit, At: time.Unix(1000, 0)}); err != nil {
		t.Fatal(err)
	}
	got, err := s.Load()
	if err != nil || len(got) != 1 || got[0].Reason != "legacy-newer" {
		t.Fatalf("Load = %+v, %v; want the newer legacy entry", got, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "s.json")); err != nil {
		t.Errorf("a newer legacy file was pruned: %v", err)
	}
}

// TestWriteNeverPrunesANewerFile: a write prunes only what is older than
// itself, so a late, older write can never delete the newest state.
func TestWriteNeverPrunesANewerFile(t *testing.T) {
	dir := t.TempDir()
	s := &Store{Dir: dir}
	if err := s.Write(Entry{SessionID: "s", State: fleet.StateNeedsInput, Reason: "newest", Event: EventNotification, At: time.Unix(2000, 0)}); err != nil {
		t.Fatal(err)
	}
	if err := s.Write(Entry{SessionID: "s", State: fleet.StateWorking, Reason: "late", Event: EventUserPromptSubmit, At: time.Unix(1000, 0)}); err != nil {
		t.Fatal(err)
	}
	m, _ := filepath.Glob(filepath.Join(dir, "s.*"+stateExt))
	if len(m) != 2 {
		t.Fatalf("files = %v; the late write must not have pruned the newer one", m)
	}
	// A newer write then supersedes both.
	if err := s.Write(Entry{SessionID: "s", State: fleet.StateIdle, Reason: "latest", Event: EventStop, At: time.Unix(3000, 0)}); err != nil {
		t.Fatal(err)
	}
	m, _ = filepath.Glob(filepath.Join(dir, "s.*"+stateExt))
	if len(m) != 1 {
		t.Fatalf("files after a newer write = %v, want just it", m)
	}
	got, _ := s.Load()
	if len(got) != 1 || got[0].Reason != "latest" {
		t.Fatalf("Load = %+v", got)
	}
}

// TestWriteDoesNotTouchAnotherSessionsFiles: "<base>." selects one session,
// so a session whose id is a prefix of another's is never pruned by it.
func TestWriteDoesNotTouchAnotherSessionsFiles(t *testing.T) {
	dir := t.TempDir()
	s := &Store{Dir: dir}
	for _, id := range []string{"ab", "abc", "ab-c"} {
		if err := s.Write(Entry{SessionID: id, State: fleet.StateIdle, Reason: id, Event: EventStop, At: time.Unix(1000, 0)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Write(Entry{SessionID: "ab", State: fleet.StateWorking, Reason: "ab2", Event: EventUserPromptSubmit, At: time.Unix(5000, 0)}); err != nil {
		t.Fatal(err)
	}
	got, err := s.Load()
	if err != nil || len(got) != 3 {
		t.Fatalf("Load = %+v, %v; want three sessions", got, err)
	}
}

// TestPruneKeepsOnlyTheNewestOfALiveSession: leftovers from a write race are
// litter, the newest is the state.
func TestPruneKeepsOnlyTheNewestOfALiveSession(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	dir := t.TempDir()
	s := &Store{Dir: dir, Now: func() time.Time { return now }}
	// Two files of one session, as a race leaves them: written in the wrong
	// order, so the write-time prune could not remove the older one.
	if err := s.Write(Entry{SessionID: "s", State: fleet.StateNeedsInput, Reason: "newest", Event: EventNotification, At: now.Add(-time.Second)}); err != nil {
		t.Fatal(err)
	}
	if err := s.Write(Entry{SessionID: "s", State: fleet.StateWorking, Reason: "older", Event: EventUserPromptSubmit, At: now.Add(-time.Minute)}); err != nil {
		t.Fatal(err)
	}
	removed, err := s.Prune(time.Hour, func(Entry) bool { return true })
	if err != nil || removed != 1 {
		t.Fatalf("Prune = %d, %v; want 1 superseded file removed", removed, err)
	}
	got, _ := s.Load()
	if len(got) != 1 || got[0].Reason != "newest" {
		t.Fatalf("Prune kept %+v, want the newest", got)
	}
}

func TestFileName(t *testing.T) {
	tests := []struct {
		name    string
		id      string
		want    string
		wantErr bool
	}{
		{"uuid", "11111111-2222-3333-4444-555555555555", "11111111-2222-3333-4444-555555555555.json", false},
		{"short", "abc_DEF-123", "abc_DEF-123.json", false},
		{"empty", "   ", "", true},
		{"traversal", "../../.claude/settings.json", "", false},
		{"separator", "a/b", "", false},
		{"nul", "a\x00b", "", false},
		{"long", strings.Repeat("a", 200), "", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := fileName(tc.id)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("fileName(%q) = %q, want error", tc.id, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("fileName(%q): %v", tc.id, err)
			}
			if tc.want != "" && got != tc.want {
				t.Fatalf("fileName(%q) = %q, want %q", tc.id, got, tc.want)
			}
			// Whatever the id, the name must stay inside the directory and
			// end in .json.
			if !strings.HasSuffix(got, ".json") {
				t.Errorf("name %q does not end in .json", got)
			}
			if got != filepath.Base(got) || strings.ContainsAny(got, `/\`) || strings.Contains(got, "..") {
				t.Errorf("name %q escapes the state dir", got)
			}
		})
	}
	// Determinism: the same id always lands on the same file, or a second
	// event for one session would duplicate instead of updating it.
	a, _ := fileName("../evil")
	b, _ := fileName("../evil")
	if a != b {
		t.Errorf("fileName is not deterministic: %q vs %q", a, b)
	}
}

func TestWriteRejectsMissingSessionID(t *testing.T) {
	dir := t.TempDir()
	s := &Store{Dir: dir}
	if err := s.Write(Entry{Event: EventStop}); err == nil {
		t.Fatal("Write with no session id: want error")
	}
	names, _ := os.ReadDir(dir)
	if len(names) != 0 {
		t.Fatalf("wrote %d files for an unkeyed entry, want 0", len(names))
	}
}

func TestLoadSkipsUnusableFilesAndStillReturnsTheRest(t *testing.T) {
	dir := t.TempDir()
	s := &Store{Dir: dir}
	if err := s.Write(Entry{SessionID: "good", State: fleet.StateIdle, Reason: "r", Event: EventStop, At: time.Unix(10, 0)}); err != nil {
		t.Fatal(err)
	}
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("corrupt.json", "{not json")
	write("future.json", `{"schema":9999,"session_id":"x"}`)
	write("nokey.json", `{"schema":1,"session_id":""}`)
	write("notours.txt", "hello")

	got, err := s.Load()
	if err == nil {
		t.Error("Load: want an error naming the unusable files")
	}
	if len(got) != 1 || got[0].SessionID != "good" {
		t.Fatalf("Load = %+v, want just the good entry", got)
	}
}

func TestLoadNewestFirst(t *testing.T) {
	dir := t.TempDir()
	s := &Store{Dir: dir}
	for i, id := range []string{"a", "b", "c"} {
		e := Entry{SessionID: id, State: fleet.StateIdle, Reason: "r", Event: EventStop, At: time.Unix(int64(100*i), 0)}
		if err := s.Write(e); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].SessionID != "c" || got[2].SessionID != "a" {
		t.Fatalf("Load order = %v", []string{got[0].SessionID, got[1].SessionID, got[2].SessionID})
	}
}

func TestLoadMissingDirIsSilence(t *testing.T) {
	s := &Store{Dir: filepath.Join(t.TempDir(), "nope")}
	got, err := s.Load()
	if err != nil || got != nil {
		t.Fatalf("Load on a missing dir = %v, %v; want nil, nil", got, err)
	}
}

func TestPrune(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	dir := t.TempDir()
	s := &Store{Dir: dir, Now: func() time.Time { return now }}

	mk := func(e Entry) {
		if err := s.Write(e); err != nil {
			t.Fatal(err)
		}
	}
	mk(Entry{SessionID: "fresh", State: fleet.StateNeedsInput, Reason: "r", Event: EventNotification, At: now.Add(-time.Minute)})
	mk(Entry{SessionID: "stale", State: fleet.StateNeedsInput, Reason: "r", Event: EventNotification, At: now.Add(-48 * time.Hour)})
	mk(Entry{SessionID: "ended", State: fleet.StateDone, Reason: "r", Event: EventSessionEnd, Ended: true, At: now})
	mk(Entry{SessionID: "gone", State: fleet.StateWorking, Reason: "r", Event: EventUserPromptSubmit, At: now})

	// An abandoned temp file, old enough to be litter.
	tmp := filepath.Join(dir, "sess.json.tmp-123")
	if err := os.WriteFile(tmp, []byte("half"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := now.Add(-72 * time.Hour)
	if err := os.Chtimes(tmp, old, old); err != nil {
		t.Fatal(err)
	}
	// Something that is not hv's at all.
	foreign := filepath.Join(dir, "README")
	if err := os.WriteFile(foreign, []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}

	alive := func(e Entry) bool { return e.SessionID != "gone" }
	removed, err := s.Prune(time.Hour, alive)
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if removed != 4 {
		t.Errorf("Prune removed %d, want 4 (stale, ended, gone, temp)", removed)
	}
	left, err := s.Load()
	if err != nil {
		t.Fatalf("Load after prune: %v", err)
	}
	if len(left) != 1 || left[0].SessionID != "fresh" {
		t.Fatalf("Prune left %+v, want only fresh", left)
	}
	if _, err := os.Stat(foreign); err != nil {
		t.Errorf("Prune deleted a file hv did not write: %v", err)
	}
}

func TestPruneKeepsUnreadableFileUntilItAges(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	dir := t.TempDir()
	s := &Store{Dir: dir, Now: func() time.Time { return now }}
	path := filepath.Join(dir, "future.json")
	// A newer schema from a newer hv that may still be in use.
	if err := os.WriteFile(path, []byte(`{"schema":99}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, now, now); err != nil {
		t.Fatal(err)
	}
	if removed, err := s.Prune(time.Hour, nil); err != nil || removed != 0 {
		t.Fatalf("Prune removed %d (%v), want 0 for a fresh unreadable file", removed, err)
	}
	old := now.Add(-10 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	if removed, err := s.Prune(time.Hour, nil); err != nil || removed != 1 {
		t.Fatalf("Prune removed %d (%v), want 1 once it aged out", removed, err)
	}
}

func TestStale(t *testing.T) {
	now := time.Unix(1000, 0)
	tests := []struct {
		name   string
		at     time.Time
		maxAge time.Duration
		want   bool
	}{
		{"fresh", now.Add(-time.Second), time.Minute, false},
		{"old", now.Add(-time.Hour), time.Minute, true},
		{"zero time is stale", time.Time{}, time.Minute, true},
		{"no bound", now.Add(-10000 * time.Hour), 0, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := (Entry{At: tc.at}).Stale(now, tc.maxAge); got != tc.want {
				t.Fatalf("Stale = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestProcessLive(t *testing.T) {
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		t.Skip("reads a fake /proc; Windows and macOS read the real process table")
	}
	root := t.TempDir()
	old := procRoot
	procRoot = root
	t.Cleanup(func() { procRoot = old })

	// /proc/4242/stat with comm containing spaces and brackets, as a real one can.
	mkStat(t, root, 4242, "claude (bg) ", 1, 987654)

	tests := []struct {
		name string
		e    Entry
		want bool
	}{
		{"no pid recorded is unknown, so believed", Entry{}, true},
		{"live with matching start", Entry{PID: 4242, StartTicks: 987654}, true},
		{"live, no start recorded", Entry{PID: 4242}, true},
		{"recycled pid", Entry{PID: 4242, StartTicks: 1}, false},
		{"gone", Entry{PID: 999999, StartTicks: 1}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.e.ProcessLive(); got != tc.want {
				t.Fatalf("ProcessLive = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestDefaultDirHonoursEnv(t *testing.T) {
	t.Setenv(StateDirEnv, "/tmp/hv-test-dir")
	if got := DefaultDir(); got != "/tmp/hv-test-dir" {
		t.Fatalf("DefaultDir = %q", got)
	}
	t.Setenv(StateDirEnv, "")
	if got := DefaultDir(); got == "" || strings.Contains(got, "hv-test-dir") {
		t.Fatalf("DefaultDir with the env cleared = %q", got)
	}
}

func mkStat(t *testing.T, root string, pid int, comm string, ppid int, startTicks int64) {
	t.Helper()
	d := filepath.Join(root, fmt.Sprint(pid))
	if err := os.MkdirAll(d, 0o755); err != nil {
		t.Fatal(err)
	}
	fields := make([]string, 0, 52)
	fields = append(fields, fmt.Sprint(pid), "("+comm+")", "S", fmt.Sprint(ppid))
	for len(fields) < 22 {
		fields = append(fields, "0")
	}
	fields[21] = fmt.Sprint(startTicks)
	if err := os.WriteFile(filepath.Join(d, "stat"), []byte(strings.Join(fields, " ")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "comm"), []byte(strings.TrimSpace(comm)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}
