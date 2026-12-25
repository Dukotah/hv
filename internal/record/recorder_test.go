package record

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/session"
)

// fakeMgr is the slice of session.Manager a recorder uses: Get and Subscribe.
type fakeMgr struct {
	session.Manager

	mu     sync.Mutex
	info   session.Info
	ch     chan session.Event
	closed bool
}

func newFakeMgr(cols, rows int) *fakeMgr {
	return &fakeMgr{
		info: session.Info{ID: "s1", Name: "api", Panes: []session.PaneInfo{
			{ID: "p1", Cols: cols, Rows: rows, Command: []string{"claude"}},
			{ID: "p2", Cols: cols, Rows: rows},
		}},
		ch: make(chan session.Event, 64),
	}
}

func (f *fakeMgr) Get(context.Context, session.ID) (session.Info, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	in := f.info
	in.Panes = append([]session.PaneInfo(nil), f.info.Panes...)
	return in, nil
}

func (f *fakeMgr) Subscribe(context.Context, session.ID) (<-chan session.Event, func(), error) {
	return f.ch, func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		if !f.closed {
			f.closed = true
			close(f.ch)
		}
	}, nil
}

// send publishes as the fan-out does: never blocking, never after close.
func (f *fakeMgr) send(t *testing.T, ev session.Event) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return
	}
	select {
	case f.ch <- ev:
	default:
		t.Fatal("fake subscription full")
	}
}

func (f *fakeMgr) resize(cols, rows int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.info.Panes[0].Cols, f.info.Panes[0].Rows = cols, rows
}

// tick is a clock that moves 100ms each time it is read.
func tick() func() time.Time {
	var n atomic.Int64
	base := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	return func() time.Time { return base.Add(time.Duration(n.Add(1)) * 100 * time.Millisecond) }
}

func waitDone(t *testing.T, r *Recorder) {
	t.Helper()
	select {
	case <-r.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("recording did not finish")
	}
}

func readCast(t *testing.T, path string) (map[string]any, []castLine) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return checkCast(t, b)
}

func TestRecordOutputResizeExit(t *testing.T) {
	m := newFakeMgr(80, 24)
	path := filepath.Join(t.TempDir(), "a.cast")
	r, err := Start(context.Background(), m, "s1", "", Options{Path: path, Term: "xterm-256color", Title: "api", Now: tick()})
	if err != nil {
		t.Fatal(err)
	}
	m.send(t, session.Event{Kind: session.EventPaneOutput, Session: "s1", Pane: "p1", Data: []byte("hello")})
	m.send(t, session.Event{Kind: session.EventPaneOutput, Session: "s1", Pane: "p2", Data: []byte("not this pane")})
	m.resize(100, 30)
	m.send(t, session.Event{Kind: session.EventLayout, Session: "s1"})
	m.send(t, session.Event{Kind: session.EventLayout, Session: "s1"}) // no change: no event
	m.send(t, session.Event{Kind: session.EventPaneOutput, Session: "s1", Pane: "p1", Data: []byte("x")})
	m.send(t, session.Event{Kind: session.EventPaneExit, Session: "s1", Pane: "p1", ExitCode: 3})
	waitDone(t, r)

	h, evs := readCast(t, path)
	if h["width"].(interface{ String() string }).String() != "80" || h["title"] != "api" {
		t.Fatalf("header = %v", h)
	}
	if env, _ := h["env"].(map[string]any); env["TERM"] != "xterm-256color" {
		t.Fatalf("header env = %v", h["env"])
	}
	var got []string
	for _, e := range evs {
		got = append(got, e.Code+":"+e.Data)
	}
	want := []string{"o:hello", "r:100x30", "o:x", "m:hv: the pane exited (code 3)"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("events = %q, want %q", got, want)
	}
	st := r.Status()
	if !st.Done || st.Reason != ReasonExited || st.Gaps != 0 || st.PaneID != "p1" || st.Path != path {
		t.Fatalf("status = %+v", st)
	}
	if fi, _ := os.Stat(path); fi.Size() != st.Bytes {
		t.Fatalf("status says %d bytes, file has %d", st.Bytes, fi.Size())
	}
}

func TestRecordStopAndFanoutGap(t *testing.T) {
	m := newFakeMgr(80, 24)
	path := filepath.Join(t.TempDir(), "a.cast")
	r, err := Start(context.Background(), m, "s1", "p1", Options{Path: path, Now: tick()})
	if err != nil {
		t.Fatal(err)
	}
	m.send(t, session.Event{Kind: session.EventPaneOutput, Session: "s1", Pane: "p1", Data: []byte("a")})
	// The fan-out dropped output before the recorder saw it.
	m.send(t, session.Event{Kind: session.EventResync, Session: "s1", Pane: "p1"})
	m.send(t, session.Event{Kind: session.EventPaneOutput, Session: "s1", Pane: "p1", Data: []byte("b")})
	st := r.Stop("")
	if !st.Done || st.Reason != ReasonStopped || st.Gaps != 1 {
		t.Fatalf("status = %+v", st)
	}
	_, evs := readCast(t, path)
	if len(evs) != 4 || evs[0].Data != "a" || evs[1].Code != CodeMarker || !strings.Contains(evs[1].Data, "gap") ||
		evs[2].Data != "b" || evs[3].Code != CodeMarker || !strings.Contains(evs[3].Data, "stopped") {
		t.Fatalf("events = %+v", evs)
	}
	if again := r.Stop("other"); again.Reason != ReasonStopped {
		t.Fatalf("a second Stop changed the reason to %q", again.Reason)
	}
}

func TestRecordRefusesExistingFileAndDeadPane(t *testing.T) {
	m := newFakeMgr(80, 24)
	path := filepath.Join(t.TempDir(), "a.cast")
	if err := os.WriteFile(path, []byte("keep me"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Start(context.Background(), m, "s1", "", Options{Path: path}); err == nil {
		t.Fatal("recording over an existing file was allowed")
	}
	if b, _ := os.ReadFile(path); string(b) != "keep me" {
		t.Fatalf("existing file was changed to %q", b)
	}
	m.info.Panes[0].Exited = true
	if _, err := Start(context.Background(), newFakeMgr(80, 24), "s1", "p9", Options{Path: path + "2"}); err == nil {
		t.Fatal("recording a pane that does not exist was allowed")
	}
	if _, err := Start(context.Background(), m, "s1", "p1", Options{Path: path + "3"}); err == nil {
		t.Fatal("recording an exited pane was allowed")
	}
}

func TestRecordSizeLimitEnds(t *testing.T) {
	m := newFakeMgr(80, 24)
	path := filepath.Join(t.TempDir(), "a.cast")
	r, err := Start(context.Background(), m, "s1", "", Options{Path: path, MaxBytes: 1024, Now: tick()})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 40; i++ {
		m.send(t, session.Event{Kind: session.EventPaneOutput, Session: "s1", Pane: "p1", Data: bytes.Repeat([]byte("y"), 64)})
	}
	waitDone(t, r)
	if st := r.Status(); st.Reason != ReasonLimit || st.Bytes > 1024 {
		t.Fatalf("status = %+v, want ended at the 1024-byte limit", st)
	}
	_, evs := readCast(t, path)
	if l := evs[len(evs)-1]; l.Code != CodeMarker || !strings.Contains(l.Data, "size limit") {
		t.Fatalf("last event = %+v", l)
	}
}

// gate is a writer that blocks every Write until it is opened: a disk that
// has stopped answering.
type gate struct {
	open    chan struct{}
	entered chan struct{}
	once    sync.Once
	mu      sync.Mutex
	buf     bytes.Buffer
}

func (g *gate) Write(p []byte) (int, error) {
	g.once.Do(func() { close(g.entered) })
	<-g.open
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.buf.Write(p)
}

type nopCloser struct{}

func (nopCloser) Close() error { return nil }

// TestRecordOverflowMarksGapWithoutBlocking is the hot-path rule: with the
// disk wedged, the recorder keeps draining its subscription (so the fan-out,
// and the pane behind it, never wait), drops what does not fit in its queue,
// and marks the gap in the file once the disk answers again.
func TestRecordOverflowMarksGapWithoutBlocking(t *testing.T) {
	g := &gate{open: make(chan struct{}), entered: make(chan struct{})}
	cw, err := NewWriter(g, Header{Width: 80, Height: 24}, 0)
	if err != nil {
		t.Fatal(err)
	}
	now := tick()
	r := newRecorder("s1", "p1", cw, nopCloser{}, now(), now, func() (int, int, bool) { return 80, 24, true }, 80, 24,
		Options{Queue: 4})
	ch := make(chan session.Event, 256)
	go r.read(ch)
	go r.write()

	ch <- session.Event{Kind: session.EventPaneOutput, Pane: "p1", Data: []byte("first")}
	<-g.entered // the writer is now stuck in the disk
	const flood = 200
	for i := 0; i < flood; i++ {
		ch <- session.Event{Kind: session.EventPaneOutput, Pane: "p1", Data: []byte("z")}
	}
	deadline := time.Now().Add(10 * time.Second)
	for len(ch) > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("the recorder stopped draining its subscription with the disk stuck (%d left)", len(ch))
		}
		time.Sleep(time.Millisecond)
	}
	if r.dropped.Load() == 0 {
		t.Fatal("a stuck disk dropped nothing: the queue is not bounded")
	}
	close(g.open)
	for len(r.q) > 0 {
		if time.Now().After(deadline) {
			t.Fatal("the writer did not catch up once the disk answered")
		}
		time.Sleep(time.Millisecond)
	}
	ch <- session.Event{Kind: session.EventPaneOutput, Pane: "p1", Data: []byte("after")}
	close(ch)
	waitDone(t, r)

	g.mu.Lock()
	out := append([]byte(nil), g.buf.Bytes()...)
	g.mu.Unlock()
	_, evs := checkCast(t, out)
	var zs, gaps int
	sawGap := false
	for _, e := range evs {
		switch {
		case e.Code == CodeMarker && strings.Contains(e.Data, "gap"):
			gaps++
			sawGap = true
		case e.Data == "z":
			zs++
		case e.Data == "after" && !sawGap:
			t.Fatal("output after the gap was written before the gap marker")
		}
	}
	if gaps != 1 || zs+int(r.dropped.Load()) != flood {
		t.Fatalf("gaps = %d, written = %d, dropped = %d; want one gap and every chunk either written or counted",
			gaps, zs, r.dropped.Load())
	}
	if st := r.Status(); st.Gaps != 1 || st.Dropped == 0 {
		t.Fatalf("status = %+v", st)
	}
}
