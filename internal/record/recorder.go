package record

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Dukotah/hv/internal/session"
)

// Options configure one recording.
type Options struct {
	// Path is the file to write. It must not exist: a recording never
	// overwrites a file. Its directory must.
	Path string
	// MaxBytes bounds the file; 0 means [DefaultMaxBytes].
	MaxBytes int64
	// Queue and QueueBytes bound what may wait for the disk; 0 means
	// [DefaultQueue] and [DefaultQueueBytes].
	Queue      int
	QueueBytes int64
	// Term is the header's env.TERM: what the pane's program was told it
	// runs in.
	Term string
	// Title is the header's title, usually the session's name.
	Title string
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// Status is where a recording stands.
type Status struct {
	SessionID string
	PaneID    string
	Path      string
	Started   time.Time
	// Bytes is the file's size so far.
	Bytes int64
	// Gaps is how many gap markers the file has: places where output was
	// dropped because the recorder (or the fan-out before it) fell behind.
	Gaps uint64
	// Dropped is how many chunks of output the recorder's own queue dropped.
	Dropped uint64
	// Done is set once the file is closed, and Reason says why it ended.
	Done   bool
	Reason string
}

// Reasons a recording ends.
const (
	ReasonStopped  = "stopped"
	ReasonExited   = "the pane exited"
	ReasonClosed   = "the session ended"
	ReasonLimit    = "size limit reached"
	reasonWriteErr = "write error: "
)

// Recorder records one pane. Every method is safe for concurrent use.
type Recorder struct {
	sid session.ID
	pid session.PaneID

	q          chan item
	queueBytes int64
	queued     atomic.Int64
	dropping   bool // reader goroutine only
	dropped    atomic.Uint64
	gaps       atomic.Uint64
	bytes      atomic.Int64

	cw    *Writer
	out   io.Closer
	start time.Time
	now   func() time.Time
	// size reads the pane's current size, for resize events.
	size       func() (cols, rows int, ok bool)
	cols, rows int

	unsubscribe func()
	done        chan struct{}

	mu     sync.Mutex
	status Status
	reason string // set by Stop before it unsubscribes
}

type itemKind uint8

const (
	itemOutput itemKind = iota
	itemLayout
	itemGap
	itemExit
	itemClosed
)

type item struct {
	kind itemKind
	at   time.Time
	data []byte
	code int
}

// Start begins recording pane pid of session sid (the session's first pane
// when pid is empty) to o.Path. ctx bounds only the setup; the recording runs
// until [Recorder.Stop], the pane's exit, the session's end, the size limit,
// or a write error.
func Start(ctx context.Context, mgr session.Manager, sid session.ID, pid session.PaneID, o Options) (*Recorder, error) {
	if o.Path == "" {
		return nil, errors.New("record: no path")
	}
	// Subscribe before reading the size, so a resize between the two is seen.
	ch, unsubscribe, err := mgr.Subscribe(context.Background(), sid)
	if err != nil {
		return nil, err
	}
	info, err := mgr.Get(ctx, sid)
	if err != nil {
		unsubscribe()
		return nil, err
	}
	p, ok := findPane(info, pid)
	if !ok {
		unsubscribe()
		if pid == "" {
			return nil, fmt.Errorf("record: session %s has no pane", sid)
		}
		return nil, fmt.Errorf("record: session %s has no pane %s", sid, pid)
	}
	if p.Exited {
		unsubscribe()
		return nil, fmt.Errorf("record: pane %s of session %s has exited; there is nothing left to record", p.ID, sid)
	}
	f, err := CreatePrivate(o.Path)
	if err != nil {
		unsubscribe()
		return nil, err
	}
	now := o.Now
	if now == nil {
		now = time.Now
	}
	start := now()
	if p.Cols <= 0 || p.Rows <= 0 {
		// Not sized yet: the size a pane starts at.
		p.Cols, p.Rows = 80, 24
	}
	h := Header{
		Width: p.Cols, Height: p.Rows,
		Timestamp: start.Unix(),
		Command:   strings.Join(p.Command, " "),
		Title:     o.Title,
	}
	if o.Term != "" {
		h.Env = map[string]string{"TERM": o.Term}
	}
	max := o.MaxBytes
	if max <= 0 {
		max = DefaultMaxBytes
	}
	cw, err := NewWriter(f, h, max)
	if err == nil {
		err = cw.Flush()
	}
	if err != nil {
		_ = f.Close()
		unsubscribe()
		return nil, err
	}
	sizeOf := func() (int, int, bool) {
		c, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		in, err := mgr.Get(c, sid)
		if err != nil {
			return 0, 0, false
		}
		q, ok := findPane(in, p.ID)
		return q.Cols, q.Rows, ok
	}
	r := newRecorder(sid, p.ID, cw, f, start, now, sizeOf, p.Cols, p.Rows, o)
	r.status.Path = o.Path
	r.unsubscribe = unsubscribe
	go r.read(ch)
	go r.write()
	return r, nil
}

func findPane(in session.Info, pid session.PaneID) (session.PaneInfo, bool) {
	for _, p := range in.Panes {
		if pid == "" || p.ID == pid {
			return p, true
		}
	}
	return session.PaneInfo{}, false
}

func newRecorder(sid session.ID, pid session.PaneID, cw *Writer, out io.Closer, start time.Time, now func() time.Time,
	size func() (int, int, bool), cols, rows int, o Options) *Recorder {
	qn := o.Queue
	if qn <= 0 {
		qn = DefaultQueue
	}
	qb := o.QueueBytes
	if qb <= 0 {
		qb = DefaultQueueBytes
	}
	r := &Recorder{
		sid: sid, pid: pid,
		q: make(chan item, qn), queueBytes: qb,
		cw: cw, out: out, start: start, now: now, size: size, cols: cols, rows: rows,
		unsubscribe: func() {},
		done:        make(chan struct{}),
	}
	r.status = Status{SessionID: string(sid), PaneID: string(pid), Started: start}
	r.bytes.Store(cw.Size())
	return r
}

// read drains the subscription. It never waits on the writer: an item that
// does not fit in the queue is dropped, and the next one that fits is
// preceded by a gap marker. It closes the queue when the subscription ends.
func (r *Recorder) read(ch <-chan session.Event) {
	defer close(r.q)
	for ev := range ch {
		switch ev.Kind {
		case session.EventPaneOutput:
			if ev.Pane != r.pid {
				continue
			}
			// Data is only valid until this handler returns.
			r.offer(item{kind: itemOutput, at: r.now(), data: append([]byte(nil), ev.Data...)})
		case session.EventLayout:
			// Any layout change may have resized this pane (a split
			// elsewhere shrinks it); the writer checks.
			r.offer(item{kind: itemLayout, at: r.now()})
		case session.EventResync:
			if ev.Pane == "" || ev.Pane == r.pid {
				r.offer(item{kind: itemGap, at: r.now()})
			}
		case session.EventPaneExit:
			if ev.Pane == r.pid {
				// The last item: worth waiting for, since nothing follows it
				// and the pane is gone, so nothing is held up.
				r.q <- item{kind: itemExit, at: r.now(), code: ev.ExitCode}
				r.unsubscribe()
				for range ch {
				}
				return
			}
		case session.EventSessionClosed:
			r.q <- item{kind: itemClosed, at: r.now()}
		}
	}
}

// offer queues it without blocking. See [Recorder.read].
func (r *Recorder) offer(it item) {
	if r.dropping {
		if !r.tryQueue(item{kind: itemGap, at: it.at}) {
			r.dropped.Add(1)
			return
		}
		r.dropping = false
	}
	if !r.tryQueue(it) {
		r.dropping = true
		r.dropped.Add(1)
	}
}

func (r *Recorder) tryQueue(it item) bool {
	n := int64(len(it.data))
	if n > 0 && r.queued.Load()+n > r.queueBytes {
		return false
	}
	select {
	case r.q <- it:
		r.queued.Add(n)
		return true
	default:
		return false
	}
}

// write encodes and writes queued items, flushing whenever the queue is
// empty. After an error or the size limit it stops writing and only drains,
// so the reader is never left blocked.
func (r *Recorder) write() {
	defer close(r.done)
	var (
		last   time.Duration
		reason string
		failed bool
	)
	for it := range r.q {
		r.queued.Add(-int64(len(it.data)))
		if failed {
			continue
		}
		t := it.at.Sub(r.start)
		if t > last {
			last = t
		}
		var err error
		switch it.kind {
		case itemOutput:
			err = r.cw.Output(t, it.data)
		case itemLayout:
			if c, rows, ok := r.size(); ok && c > 0 && rows > 0 && (c != r.cols || rows != r.rows) {
				r.cols, r.rows = c, rows
				err = r.cw.Resize(t, c, rows)
			}
		case itemGap:
			r.gaps.Add(1)
			err = r.cw.Marker(t, "hv: output was dropped here (the recorder fell behind); the recording has a gap")
		case itemExit:
			reason = ReasonExited
			err = r.cw.Marker(t, fmt.Sprintf("hv: the pane exited (code %d)", it.code))
		case itemClosed:
			reason = ReasonClosed
		}
		if err == nil && len(r.q) == 0 {
			err = r.cw.Flush()
		}
		r.bytes.Store(r.cw.Size())
		if err != nil {
			failed = true
			if errors.Is(err, ErrLimit) {
				reason = ReasonLimit
			} else {
				reason = reasonWriteErr + err.Error()
			}
			r.unsubscribe()
		}
	}
	r.mu.Lock()
	if reason == "" {
		reason = r.reason
	}
	if reason == "" {
		reason = ReasonClosed
	}
	r.mu.Unlock()
	if !failed && reason != ReasonExited {
		_ = r.cw.Marker(last, "hv: recording ended: "+reason)
	}
	err := r.cw.Close(last)
	if cerr := r.out.Close(); err == nil {
		err = cerr
	}
	if err != nil && !failed {
		reason = reasonWriteErr + err.Error()
	}
	r.bytes.Store(r.cw.Size())
	r.mu.Lock()
	r.status.Done = true
	r.status.Reason = reason
	r.mu.Unlock()
}

// stopWait bounds how long Stop waits for the file to be closed. A disk that
// does not answer must not hang the daemon's request.
const stopWait = 5 * time.Second

// Stop ends the recording and returns its final status. reason is recorded in
// a closing marker; empty means [ReasonStopped]. Safe to call more than once.
func (r *Recorder) Stop(reason string) Status {
	if reason == "" {
		reason = ReasonStopped
	}
	r.mu.Lock()
	if r.reason == "" {
		r.reason = reason
	}
	r.mu.Unlock()
	r.unsubscribe()
	select {
	case <-r.done:
	case <-time.After(stopWait):
	}
	return r.Status()
}

// Done is closed when the file has been closed.
func (r *Recorder) Done() <-chan struct{} { return r.done }

// Status reports where the recording stands.
func (r *Recorder) Status() Status {
	r.mu.Lock()
	s := r.status
	r.mu.Unlock()
	s.Bytes = r.bytes.Load()
	s.Gaps = r.gaps.Load()
	s.Dropped = r.dropped.Load()
	return s
}
