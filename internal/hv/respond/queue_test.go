package respond

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func testQueue(t *testing.T) *Queue {
	t.Helper()
	// t.TempDir() only, always: the real queue dir sits beside live agent
	// state, and no test may write there.
	return &Queue{Dir: t.TempDir()}
}

const sessA = "cf334e8c-269a-49c6-ab81-34f7a7d5c80a"

func TestQueueAddSurvivesAFreshProcess(t *testing.T) {
	dir := t.TempDir()
	q := &Queue{Dir: dir}
	first, err := q.Add(sessA, "look at the failing test in pane 3", "from the console")
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	if _, err := q.Add(sessA, "then push", ""); err != nil {
		t.Fatalf("Add: %v", err)
	}

	// A different Queue value over the same directory is a different hv
	// process as far as the files are concerned.
	again := &Queue{Dir: dir}
	pending, err := again.Pending(sessA)
	if err != nil {
		t.Fatalf("Pending: %v", err)
	}
	if len(pending) != 2 {
		t.Fatalf("Pending = %+v, want two messages in order", pending)
	}
	if pending[0].ID != first.ID || pending[0].Text != first.Text {
		t.Errorf("Pending[0] = %+v, want the first message queued", pending[0])
	}
	if pending[0].Note != "from the console" {
		t.Errorf("Note = %q, want it kept for the UI", pending[0].Note)
	}
	if sessions, err := again.Sessions(); err != nil || len(sessions) != 1 || sessions[0] != sessA {
		t.Errorf("Sessions = %v, %v; want the one session", sessions, err)
	}
}

func TestQueueRefusesEmptyAndUnkeyedMessages(t *testing.T) {
	q := testQueue(t)
	if _, err := q.Add(sessA, "   \n", ""); !errors.Is(err, ErrEmpty) {
		t.Errorf("Add(empty) = %v, want ErrEmpty", err)
	}
	if _, err := q.Add("", "hello", ""); !errors.Is(err, ErrNoSessionID) {
		t.Errorf("Add(no session) = %v, want ErrNoSessionID", err)
	}
}

func TestQueueClaimThenSettleDeliversOnce(t *testing.T) {
	q := testQueue(t)
	item, _ := q.Add(sessA, "ship it", "")

	got, ok, err := q.Claim(sessA)
	if err != nil || !ok || got.ID != item.ID {
		t.Fatalf("Claim = %+v, %v, %v", got, ok, err)
	}
	// The claim is persisted BEFORE anything is sent: that is what makes a
	// crash here a lost message rather than a double-sent one.
	f, err := q.Read(sessA)
	if err != nil {
		t.Fatal(err)
	}
	if f.Claimed == nil || f.Claimed.Item.ID != item.ID {
		t.Fatalf("the claim is not on disk: %+v", f)
	}
	if len(f.Pending) != 0 {
		t.Errorf("Pending = %+v, want the claimed message out of the queue", f.Pending)
	}

	if err := q.Settle(sessA, item.ID, OutcomeDelivered, "typed"); err != nil {
		t.Fatalf("Settle: %v", err)
	}
	if _, ok, err := q.Claim(sessA); err != nil || ok {
		t.Fatalf("Claim after delivery = %v, %v; want nothing left", ok, err)
	}
	f, _ = q.Read(sessA)
	rec, found := f.Outcome(item.ID)
	if !found || rec.Outcome != OutcomeDelivered {
		t.Fatalf("Outcome = %+v, %v; want one delivered record", rec, found)
	}
	n := 0
	for _, r := range f.History {
		if r.Item.ID == item.ID {
			n++
		}
	}
	if n != 1 {
		t.Errorf("the message has %d history records, want exactly one", n)
	}
}

func TestQueueRefusesASecondClaimWhileOneIsInFlight(t *testing.T) {
	q := testQueue(t)
	q.Add(sessA, "one", "")
	q.Add(sessA, "two", "")
	if _, ok, err := q.Claim(sessA); err != nil || !ok {
		t.Fatalf("first Claim = %v, %v", ok, err)
	}
	_, ok, err := q.Claim(sessA)
	if !errors.Is(err, ErrClaimInFlight) || ok {
		t.Fatalf("second Claim = %v, %v; want ErrClaimInFlight", ok, err)
	}
}

func TestQueueCrashMidDeliveryIsAbandonedNotRedelivered(t *testing.T) {
	// The crash-in-the-middle case: hv claims a message, writes the claim, and
	// dies before it can say whether the agent got it. At-most-once means the
	// message is written off, visibly, rather than retried.
	dir := t.TempDir()
	now := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	dying := &Queue{Dir: dir, Now: func() time.Time { return now }}
	item, _ := dying.Add(sessA, "the one that gets lost", "")
	if _, ok, err := dying.Claim(sessA); err != nil || !ok {
		t.Fatalf("Claim = %v, %v", ok, err)
	}
	// ... hv dies here. The restart sees a claim its own run did not make; the
	// clock has moved past ClaimStale, so it cannot be in flight.
	restarted := &Queue{Dir: dir, Now: func() time.Time { return now.Add(5 * time.Minute) }}
	got, found, err := restarted.Recover(sessA)
	if err != nil || !found || got.ID != item.ID {
		t.Fatalf("Recover = %+v, %v, %v", got, found, err)
	}
	f, _ := restarted.Read(sessA)
	if len(f.Pending) != 0 {
		t.Fatalf("Pending = %+v after recovery; an abandoned message must NOT be requeued", f.Pending)
	}
	if f.Claimed != nil {
		t.Fatalf("Claimed = %+v after recovery", f.Claimed)
	}
	rec, _ := f.Outcome(item.ID)
	if rec.Outcome != OutcomeAbandoned {
		t.Fatalf("Outcome = %q, want %q", rec.Outcome, OutcomeAbandoned)
	}
	if !strings.Contains(rec.Detail, "twice") {
		t.Errorf("Detail = %q, want it to say why it was not retried", rec.Detail)
	}
	// And a second recovery finds nothing: recovery is idempotent.
	if _, found, err := restarted.Recover(sessA); err != nil || found {
		t.Fatalf("second Recover = %v, %v; want nothing", found, err)
	}
}

func TestQueueRecoverLeavesAFreshClaimAlone(t *testing.T) {
	// A claim this process made moments ago may be mid-paste in another
	// goroutine. Writing it off would make the message both sent and requeued.
	now := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	q := &Queue{Dir: t.TempDir(), Now: func() time.Time { return now }}
	q.Add(sessA, "in flight", "")
	if _, ok, err := q.Claim(sessA); err != nil || !ok {
		t.Fatalf("Claim = %v, %v", ok, err)
	}
	if _, found, err := q.Recover(sessA); err != nil || found {
		t.Fatalf("Recover = %v, %v; want it to leave a fresh in-flight claim", found, err)
	}
	f, _ := q.Read(sessA)
	if f.Claimed == nil {
		t.Error("Recover cleared a claim that may still be delivering")
	}
}

func TestQueueRecoverAllSweepsEverySession(t *testing.T) {
	now := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	old := &Queue{Dir: dir, Now: func() time.Time { return now }}
	for _, id := range []string{"sess-one", "sess-two"} {
		old.Add(id, "text", "")
		if _, ok, err := old.Claim(id); err != nil || !ok {
			t.Fatalf("Claim %s: %v, %v", id, ok, err)
		}
	}
	fresh := &Queue{Dir: dir, Now: func() time.Time { return now.Add(time.Hour) }}
	items, err := fresh.RecoverAll()
	if err != nil {
		t.Fatalf("RecoverAll: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("RecoverAll = %+v, want both sessions' claims", items)
	}
}

func TestQueueCancelRemovesAPendingMessage(t *testing.T) {
	q := testQueue(t)
	keep, _ := q.Add(sessA, "keep", "")
	drop, _ := q.Add(sessA, "drop", "")
	if err := q.Cancel(sessA, drop.ID); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	pending, _ := q.Pending(sessA)
	if len(pending) != 1 || pending[0].ID != keep.ID {
		t.Fatalf("Pending = %+v, want only the kept message", pending)
	}
	f, _ := q.Read(sessA)
	if rec, _ := f.Outcome(drop.ID); rec.Outcome != OutcomeCancelled {
		t.Errorf("Outcome = %q, want %q", rec.Outcome, OutcomeCancelled)
	}
	if err := q.Cancel(sessA, "nosuchid"); !errors.Is(err, ErrNotQueued) {
		t.Errorf("Cancel(unknown) = %v, want ErrNotQueued", err)
	}
	// A claimed message cannot be cancelled: by then the bytes may be gone.
	claimed, _, _ := q.Claim(sessA)
	if err := q.Cancel(sessA, claimed.ID); !errors.Is(err, ErrNotQueued) {
		t.Errorf("Cancel(claimed) = %v, want ErrNotQueued", err)
	}
}

func TestQueueConcurrentWritersLoseNothing(t *testing.T) {
	q := testQueue(t)
	const n = 24
	var wg sync.WaitGroup
	errs := make(chan error, n)
	ids := make(chan string, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			it, err := q.Add(sessA, "message "+string(rune('a'+i%26)), "")
			if err != nil {
				errs <- err
				return
			}
			ids <- it.ID
		}(i)
	}
	wg.Wait()
	close(errs)
	close(ids)
	for err := range errs {
		t.Fatalf("concurrent Add: %v", err)
	}
	seen := map[string]bool{}
	for id := range ids {
		if seen[id] {
			t.Fatalf("two messages share the id %s", id)
		}
		seen[id] = true
	}
	pending, err := q.Pending(sessA)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != n {
		t.Fatalf("Pending has %d messages, want all %d: a lost write is a lost message", len(pending), n)
	}
	for _, it := range pending {
		if !seen[it.ID] {
			t.Errorf("queue holds %s, which no writer reported", it.ID)
		}
	}
}

func TestQueueConcurrentClaimersGetTheMessageOnce(t *testing.T) {
	q := testQueue(t)
	q.Add(sessA, "only one of you", "")
	const n = 8
	var wg sync.WaitGroup
	var mu sync.Mutex
	claims, inflight := 0, 0
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, ok, err := q.Claim(sessA)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case errors.Is(err, ErrClaimInFlight):
				inflight++
			case err != nil:
				t.Errorf("Claim: %v", err)
			case ok:
				claims++
			}
		}()
	}
	wg.Wait()
	if claims != 1 {
		t.Fatalf("%d claimers got the message, want exactly 1 (%d were told it is in flight)", claims, inflight)
	}
}

func TestQueueRefusesAnUnreadableFileRatherThanOverwriteIt(t *testing.T) {
	dir := t.TempDir()
	q := &Queue{Dir: dir}
	path := filepath.Join(dir, sessA+".json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := q.Add(sessA, "hello", ""); err == nil {
		t.Fatal("Add overwrote a file it could not read")
	}
	b, _ := os.ReadFile(path)
	if string(b) != "{not json" {
		t.Fatalf("the unreadable file was rewritten: %q", b)
	}
}

func TestQueueRefusesAForeignSchema(t *testing.T) {
	dir := t.TempDir()
	q := &Queue{Dir: dir}
	if err := os.WriteFile(filepath.Join(dir, sessA+".json"), []byte(`{"schema":99,"session_id":"`+sessA+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := q.Pending(sessA)
	if err == nil || !strings.Contains(err.Error(), "schema") {
		t.Fatalf("err = %v, want a readable schema refusal", err)
	}
}

func TestQueueKeepsAHostileSessionIDInsideItsDirectory(t *testing.T) {
	dir := t.TempDir()
	q := &Queue{Dir: dir}
	if _, err := q.Add("../../.claude/settings.json", "hello", ""); err != nil {
		t.Fatalf("Add: %v", err)
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	files := 0
	for _, de := range ents {
		if de.IsDir() {
			t.Fatalf("the queue created a directory: %s", de.Name())
		}
		if strings.ContainsAny(de.Name(), "/\\") || strings.Contains(de.Name(), "..") {
			t.Fatalf("file name escapes the directory: %q", de.Name())
		}
		files++
	}
	if files != 1 {
		t.Fatalf("%d files in the queue dir, want one hashed name", files)
	}
	if _, err := os.Stat(filepath.Join(dir, "..", "..", ".claude")); err == nil {
		t.Fatal("the queue wrote outside its own directory")
	}
}

func TestQueueFilesAreNotWorldReadable(t *testing.T) {
	// Unix modes are emulated on Windows and say nothing true: NTFS carries an
	// ACL, and os.Stat reports a mode synthesised from the read-only attribute.
	// Asserting 0600 there would be asserting a fiction. What actually protects
	// the queue on Windows is where it lives — under the user's own
	// %LOCALAPPDATA%, which inherits a user-only ACL — and that is worth a real
	// test against the ACL rather than a mode check pretending to be one. It is
	// not written yet and is recorded in docs/ROADMAP.md.
	if runtime.GOOS == "windows" {
		t.Skip("file modes are emulated on Windows; the real guarantee there is the ACL on %LOCALAPPDATA% and needs its own test")
	}
	dir := t.TempDir()
	q := &Queue{Dir: dir}
	q.Add(sessA, "private note to an agent", "")
	info, err := os.Stat(filepath.Join(dir, sessA+".json"))
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		t.Errorf("queue file mode = %v, want owner-only", perm)
	}
}

func TestQueueHistoryIsBounded(t *testing.T) {
	q := testQueue(t)
	for i := 0; i < maxHistory+5; i++ {
		it, err := q.Add(sessA, "msg", "")
		if err != nil {
			t.Fatal(err)
		}
		if err := q.Cancel(sessA, it.ID); err != nil {
			t.Fatal(err)
		}
	}
	f, _ := q.Read(sessA)
	if len(f.History) != maxHistory {
		t.Fatalf("History has %d records, want the cap %d", len(f.History), maxHistory)
	}
}

func TestQueueRevAdvancesOnEveryChange(t *testing.T) {
	q := testQueue(t)
	q.Add(sessA, "one", "")
	first, _ := q.Read(sessA)
	q.Add(sessA, "two", "")
	second, _ := q.Read(sessA)
	if second.Rev <= first.Rev {
		t.Errorf("Rev went %d -> %d, want it to advance", first.Rev, second.Rev)
	}
	if second.UpdatedAt.Before(first.UpdatedAt) {
		t.Error("UpdatedAt went backwards")
	}
}
