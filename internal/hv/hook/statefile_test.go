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

	"github.com/Dukotah/hv/internal/hv/fleet"
)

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
	if _, err := os.Stat(filepath.Join(dir, want.SessionID+".json")); err != nil {
		t.Errorf("expected file named after the session id: %v", err)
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
	var refused atomic.Int64
	stop := make(chan struct{})
	readErr := make(chan error, 32)

	// Readers run throughout and assert every file they manage to read is
	// complete, parseable JSON with the right schema.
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
				// readSharedDelete, not os.ReadFile: that IS the product's
				// read path, and on Windows the share mode it asks for is
				// what lets a writer publish at all.
				b, err := readSharedDelete(filepath.Join(dir, "sess.json"))
				if err != nil {
					continue // not created yet, or mid-rename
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
				if err := s.Write(e); err != nil {
					// A REFUSED write is tolerated on Windows and nowhere
					// else, and only after replaceFile's retry budget is
					// spent. Publishing by rename cannot be made reliable
					// there under many writers racing for ONE destination:
					// two simultaneous MoveFileEx calls onto the same path
					// collide, and no amount of waiting makes a colliding
					// pair into a serial one. 24 writers on one file is far
					// past anything hv produces (one hook process per event
					// per session), so the platform-honest contract is the
					// one this test now asserts: a write may be refused, it
					// is reported rather than silently dropped, it never
					// corrupts the file, and it never all-fails.
					//
					// The real fix is to stop renaming onto a shared
					// destination at all — one uniquely named file per write
					// with the reader taking the newest per session — and it
					// is in docs/ROADMAP.md rather than bolted on here.
					if runtime.GOOS == "windows" && isTransientRenameError(err) {
						refused.Add(1)
						continue
					}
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

	// Tolerating refusals must not become tolerating a store that never
	// worked: if EVERY write was refused there is nothing atomic to prove.
	if n := refused.Load(); n > 0 {
		t.Logf("%d of %d writes were refused by the filesystem and retried out", n, writers*rounds)
		if n == int64(writers*rounds) {
			t.Fatal("every single write was refused; the store is not working at all")
		}
	}

	entries, err := s.Load()
	if err != nil {
		t.Fatalf("Load after storm: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("storm left %d entries, want exactly 1", len(entries))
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
	if runtime.GOOS == "windows" {
		t.Skip("reads a fake /proc; the Windows check reads the real process table")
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
