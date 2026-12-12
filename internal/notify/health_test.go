package notify

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func testHealth(t *testing.T) (*Health, *bytes.Buffer) {
	t.Helper()
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return &Health{
		Path: filepath.Join(t.TempDir(), "hv", "notify-failed.json"),
		Log:  log,
		By:   "daemon",
		Now:  func() time.Time { return time.Unix(1_700_000_000, 0) },
	}, &buf
}

func warnings(buf *bytes.Buffer) int { return strings.Count(buf.String(), "level=WARN") }

// TestHealthLogsAFailureOnce: a notifier that keeps failing is logged at
// warning level once, not on every attempt; after a success, the next
// failure is logged again.
func TestHealthLogsAFailureOnce(t *testing.T) {
	h, buf := testHealth(t)
	boom := errors.New("notify: notify-send: exit status 1: no bus")

	if !h.Record(boom) {
		t.Fatal("the first failure was not reported as a change")
	}
	for range 5 {
		if h.Record(boom) {
			t.Fatal("a repeated failure was reported as a change")
		}
	}
	if n := warnings(buf); n != 1 {
		t.Fatalf("%d warnings after six failures, want 1:\n%s", n, buf)
	}
	if !h.Failing() {
		t.Fatal("Failing() = false after a failure")
	}

	if !h.Record(nil) {
		t.Fatal("recovering was not reported as a change")
	}
	if h.Record(nil) {
		t.Fatal("a second success was reported as a change")
	}
	if !h.Record(boom) {
		t.Fatal("a failure after a success was not reported as a change")
	}
	if n := warnings(buf); n != 2 {
		t.Fatalf("%d warnings, want 2 (one per bout of failures):\n%s", n, buf)
	}
}

// TestHealthStatusFile: the failure is left where other processes (`hv
// config`, the settings screen) can read it, and a success clears it.
func TestHealthStatusFile(t *testing.T) {
	h, _ := testHealth(t)
	if _, ok := ReadStatus(h.Path); ok {
		t.Fatal("a status before any send")
	}
	h.Record(fmt.Errorf("toast\nrefused"))
	st, ok := ReadStatus(h.Path)
	if !ok {
		t.Fatal("no status file after a failure")
	}
	if st.Error != "toast refused" || st.By != "daemon" || !st.At.Equal(time.Unix(1_700_000_000, 0)) {
		t.Fatalf("status = %+v", st)
	}
	h.Record(nil)
	if _, err := os.Stat(h.Path); !os.IsNotExist(err) {
		t.Fatalf("status file still there after a success: %v", err)
	}
}

// TestHealthClearsAnEarlierRunsFailure: a failure recorded by a process that
// has since exited is cleared by this one's first success.
func TestHealthClearsAnEarlierRunsFailure(t *testing.T) {
	old, _ := testHealth(t)
	old.Record(errors.New("old"))
	fresh := &Health{Path: old.Path, By: "console"}
	if fresh.Record(nil) {
		t.Fatal("a first success was reported as a change")
	}
	if _, ok := ReadStatus(old.Path); ok {
		t.Fatal("the earlier run's failure is still reported after a success")
	}
}

// TestHealthUnavailableSaysWhatToDo: no notifier at all is logged with the fix.
func TestHealthUnavailableSaysWhatToDo(t *testing.T) {
	h, buf := testHealth(t)
	h.Record(ErrUnavailable)
	if !strings.Contains(buf.String(), "set notify to bell") || warnings(buf) != 1 {
		t.Fatalf("log = %s", buf)
	}
}

// TestHealthInMemory: with no path nothing is written anywhere.
func TestHealthInMemory(t *testing.T) {
	h := &Health{}
	if !h.Record(errors.New("x")) || !h.Failing() {
		t.Fatal("in-memory health did not track the failure")
	}
}

func TestHealthConcurrent(t *testing.T) {
	h, buf := testHealth(t)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 20 {
				h.Record(errors.New("boom"))
			}
		}()
	}
	wg.Wait()
	if n := warnings(buf); n != 1 {
		t.Fatalf("%d warnings from concurrent failures, want 1", n)
	}
}
