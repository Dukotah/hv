package respond

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// QueueSchemaVersion is the on-disk layout version of a queue file. A reader
// that finds another version refuses the file rather than guessing at its
// fields — the same rule as hook.SchemaVersion, and for the same reason: the
// file outlives the binary that wrote it.
const QueueSchemaVersion = 1

// QueueDirEnv overrides where queue files live, for tests and for an unusual
// cache dir. Read when the directory is resolved, not at init.
const QueueDirEnv = "HV_QUEUE_DIR"

// Outcomes a queued message can end with.
const (
	// OutcomeDelivered: the text was typed into the agent and the submit key
	// was sent.
	OutcomeDelivered = "delivered"
	// OutcomeCancelled: a human took it back before it was delivered.
	OutcomeCancelled = "cancelled"
	// OutcomeAbandoned: the message was claimed for delivery and hv then died
	// before it could record what happened. It is NEVER redelivered: see
	// [Queue] on at-most-once. A human can queue it again, deliberately.
	OutcomeAbandoned = "abandoned"
	// OutcomeFailed: delivery returned an error after the claim. Also never
	// retried, because an error from a half-written paste does not prove the
	// agent got nothing.
	OutcomeFailed = "failed"
	// OutcomeUndelivered: the agent exited, or its session closed, while the
	// message was still held. Nothing was typed; the message is reported here
	// rather than dropped silently.
	OutcomeUndelivered = "undelivered"
)

// Item is one queued message.
type Item struct {
	ID       string    `json:"id"`
	Text     string    `json:"text"`
	QueuedAt time.Time `json:"queued_at"`
	// Note is free text from whoever queued it, for the UI. It is never sent.
	Note string `json:"note,omitempty"`
}

// Claim is the one message taken off the queue for delivery and not yet
// accounted for. Its presence in a file hv did not write this run means a
// crash happened mid-delivery.
type Claim struct {
	Item Item      `json:"item"`
	At   time.Time `json:"at"`
	PID  int       `json:"pid,omitempty"`
}

// Record is a settled message, kept so a UI can say what became of it.
type Record struct {
	Item    Item      `json:"item"`
	At      time.Time `json:"at"`
	Outcome string    `json:"outcome"`
	Detail  string    `json:"detail,omitempty"`
}

// maxHistory bounds the per-session history. This is cache-dir state for a UI
// line, not an audit log.
const maxHistory = 20

// File is one session's queue, as it sits on disk.
type File struct {
	Schema    int       `json:"schema"`
	SessionID string    `json:"session_id"`
	Rev       uint64    `json:"rev"`
	Pending   []Item    `json:"pending,omitempty"`
	Claimed   *Claim    `json:"claimed,omitempty"`
	History   []Record  `json:"history,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Queue holds text for agents that are busy, one file per session, and hands it
// to [Deliverer] when the agent comes to rest.
//
// # At most once
//
// A queued message delivered twice is worse than one delivered late: the second
// copy lands in a turn nobody wrote it for, and if the agent was on an approval
// prompt the stray keystroke answers it. So delivery is a two-step claim:
// [Queue.Claim] moves the message out of Pending and persists that fact BEFORE
// a single byte reaches the agent, and [Queue.Settle] records the outcome
// afterwards. A crash in between leaves a claim in the file with no outcome,
// and [Queue.Recover] settles it as [OutcomeAbandoned] rather than retrying it.
// The message is then lost, visibly, which is the side of the trade this
// package chose.
//
// # Writes
//
// Every change is read-modify-write under a lock file, then a temp file and a
// rename in the same directory — atomic on POSIX, replacing on Windows — so a
// reader sees either the whole old file or the whole new one, and two writers
// (two hv processes, or two goroutines) cannot interleave into a lost message.
// That is a stronger discipline than internal/hook's last-writer-wins
// statefile, deliberately: a hook entry is a snapshot that the next event
// replaces, while a queue file is an accumulating list where a lost write is a
// lost message.
type Queue struct {
	// Dir is the queue directory; "" means DefaultQueueDir().
	Dir string
	// Now is the clock, for tests; nil means time.Now.
	Now func() time.Time
	// ClaimStale overrides ClaimStaleDefault.
	ClaimStale time.Duration

	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

// instanceEnv is daemon.InstanceEnv, repeated so this package does not depend
// on the daemon's (as internal/awake and internal/notify repeat it).
const instanceEnv = "HV_INSTANCE"

// DefaultQueueDir is where queue files live: os.UserCacheDir()/hv/queue, or
// $HV_QUEUE_DIR. A cache dir, as hook.DefaultDir is, because hv keeps no
// durable state of its own.
//
// A daemon run under $HV_INSTANCE keeps its own directory (queue-<name>): its
// sessions are numbered from s1 like the real daemon's, and a test daemon must
// never deliver a message queued for a real agent, nor write one off.
func DefaultQueueDir() string {
	if v := strings.TrimSpace(os.Getenv(QueueDirEnv)); v != "" {
		return v
	}
	name := "queue"
	if inst := strings.TrimSpace(os.Getenv(instanceEnv)); inst != "" {
		name += "-" + filepath.Base(inst)
	}
	if cache, err := os.UserCacheDir(); err == nil && cache != "" {
		return filepath.Join(cache, "hv", name)
	}
	return filepath.Join(os.TempDir(), "hv-"+name)
}

func (q *Queue) dir() string {
	if q != nil && q.Dir != "" {
		return q.Dir
	}
	return DefaultQueueDir()
}

func (q *Queue) claimStale() time.Duration {
	if q != nil && q.ClaimStale > 0 {
		return q.ClaimStale
	}
	return ClaimStaleDefault
}

func (q *Queue) now() time.Time {
	if q != nil && q.Now != nil {
		return q.Now()
	}
	return time.Now()
}

// ErrNoSessionID is returned for a queue operation with no session to key on.
var ErrNoSessionID = errors.New("respond: queue entry has no session id")

// ErrNotQueued is returned when the named message is not in the queue.
var ErrNotQueued = errors.New("respond: no such queued message")

// ErrClaimInFlight is returned when a message is already claimed for delivery
// by a live deliverer. It is not a fault: one claim at a time is what keeps two
// deliverers out of one agent's input box, and the caller should simply try
// again on its next pass.
var ErrClaimInFlight = errors.New("respond: another delivery for this session is in flight")

// ClaimStaleDefault is how long a claim by THIS process may sit unsettled
// before [Queue.Recover] writes it off. A delivery is a paste and a key press,
// so a claim this old is a crashed or wedged deliverer, not a slow one.
const ClaimStaleDefault = time.Minute

// queueFileName maps a session id to a file name.
//
// The session id comes from a payload hv did not write, so it is untrusted
// input on a path: "../../.claude/settings.json" must not be able to name a
// file. Anything that is not an unreserved character makes the whole name a
// hash of the id instead — still deterministic, so the same session always
// lands on the same file, and unable to escape the directory. This is
// hook.fileName's rule, which is unexported there; the duplication is
// deliberate rather than widening that package's API.
func queueFileName(sessionID string) (string, error) {
	id := strings.TrimSpace(sessionID)
	if id == "" {
		return "", ErrNoSessionID
	}
	if safeQueueID(id) && len(id) <= 96 {
		return id + ".json", nil
	}
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:16]) + ".json", nil
}

func safeQueueID(id string) bool {
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '-', r == '_':
		default:
			return false
		}
	}
	return true
}

// Add queues text for a session.
func (q *Queue) Add(sessionID, text, note string) (Item, error) {
	body := strings.TrimRight(text, " \t\n\r")
	if strings.TrimSpace(body) == "" {
		return Item{}, ErrEmpty
	}
	item := Item{ID: newItemID(), Text: body, QueuedAt: q.now(), Note: note}
	err := q.with(sessionID, func(f *File) (bool, error) {
		f.Pending = append(f.Pending, item)
		return true, nil
	})
	if err != nil {
		return Item{}, err
	}
	return item, nil
}

// Read returns a session's queue file. A session with nothing queued reads as
// an empty file rather than an error.
func (q *Queue) Read(sessionID string) (File, error) {
	name, err := queueFileName(sessionID)
	if err != nil {
		return File{}, err
	}
	f, err := readQueueFile(filepath.Join(q.dir(), name))
	if err != nil {
		return File{}, err
	}
	if f.SessionID == "" {
		f.SessionID = sessionID
	}
	return f, nil
}

// Pending is a session's undelivered messages, oldest first.
func (q *Queue) Pending(sessionID string) ([]Item, error) {
	f, err := q.Read(sessionID)
	if err != nil {
		return nil, err
	}
	return f.Pending, nil
}

// Sessions lists every session with a queue file.
func (q *Queue) Sessions() ([]string, error) {
	ents, err := os.ReadDir(q.dir())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("respond: read queue dir %s: %w", q.dir(), err)
	}
	var out []string
	var errs []error
	for _, de := range ents {
		if de.IsDir() || !strings.HasSuffix(de.Name(), ".json") {
			continue
		}
		f, err := readQueueFile(filepath.Join(q.dir(), de.Name()))
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if f.SessionID != "" {
			out = append(out, f.SessionID)
		}
	}
	sort.Strings(out)
	return out, errors.Join(errs...)
}

// Cancel removes a pending message. It cannot cancel a claimed one: by then the
// bytes may already be in the agent.
func (q *Queue) Cancel(sessionID, itemID string) error {
	found := false
	err := q.with(sessionID, func(f *File) (bool, error) {
		for i, it := range f.Pending {
			if it.ID != itemID {
				continue
			}
			f.Pending = append(f.Pending[:i:i], f.Pending[i+1:]...)
			f.settle(it, OutcomeCancelled, "cancelled before delivery", q.now())
			found = true
			return true, nil
		}
		return false, nil
	})
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("%w: %s", ErrNotQueued, itemID)
	}
	return nil
}

// Drop settles every pending message queued before cutoff as
// [OutcomeUndelivered], with detail as the reason, and returns them. It is for
// a session that can never be delivered to again (its agent exited, its
// session closed). A message queued at or after cutoff is left alone: it was
// queued after whoever decided the session was gone last looked.
func (q *Queue) Drop(sessionID string, cutoff time.Time, detail string) ([]Item, error) {
	var out []Item
	err := q.with(sessionID, func(f *File) (bool, error) {
		keep := f.Pending[:0:0]
		for _, it := range f.Pending {
			if it.QueuedAt.Before(cutoff) {
				f.settle(it, OutcomeUndelivered, detail, q.now())
				out = append(out, it)
				continue
			}
			keep = append(keep, it)
		}
		if len(out) == 0 {
			return false, nil
		}
		f.Pending = keep
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Claim takes the oldest pending message for delivery and persists that it was
// taken BEFORE the caller sends anything. ok is false when there is nothing
// pending, or when a previous claim has not been settled — one claim at a time,
// so two deliverers cannot both be mid-paste into one agent.
func (q *Queue) Claim(sessionID string) (Item, bool, error) {
	var out Item
	ok := false
	err := q.with(sessionID, func(f *File) (bool, error) {
		if f.Claimed != nil {
			return false, fmt.Errorf("%w: session %s, claimed at %s by pid %d", ErrClaimInFlight, sessionID, f.Claimed.At.Format(time.RFC3339), f.Claimed.PID)
		}
		if len(f.Pending) == 0 {
			return false, nil
		}
		out = f.Pending[0]
		f.Pending = append([]Item(nil), f.Pending[1:]...)
		f.Claimed = &Claim{Item: out, At: q.now(), PID: os.Getpid()}
		ok = true
		return true, nil
	})
	if err != nil {
		return Item{}, false, err
	}
	return out, ok, nil
}

// Settle records what became of a claimed message.
func (q *Queue) Settle(sessionID, itemID, outcome, detail string) error {
	return q.with(sessionID, func(f *File) (bool, error) {
		if f.Claimed == nil || f.Claimed.Item.ID != itemID {
			return false, fmt.Errorf("%w: %s is not claimed", ErrNotQueued, itemID)
		}
		it := f.Claimed.Item
		f.Claimed = nil
		f.settle(it, outcome, detail, q.now())
		return true, nil
	})
}

// Recover settles a claim left behind by a crash as [OutcomeAbandoned] and
// reports whether it found one.
//
// This is the at-most-once guarantee's other half, and it must run before any
// delivery for the session: a claim with no outcome is a message that may
// already have reached the agent, so it is written off, never retried.
func (q *Queue) Recover(sessionID string) (Item, bool, error) {
	var out Item
	found := false
	err := q.with(sessionID, func(f *File) (bool, error) {
		if f.Claimed == nil || !q.abandoned(*f.Claimed) {
			return false, nil
		}
		out = f.Claimed.Item
		f.Claimed = nil
		f.settle(out, OutcomeAbandoned, "claimed for delivery and never settled: hv stopped mid-delivery, so this message is written off rather than risk sending it twice", q.now())
		found = true
		return true, nil
	})
	if err != nil {
		return Item{}, false, err
	}
	return out, found, nil
}

// abandoned reports whether a claim can no longer be in flight: it belongs to
// another process (so this hv will never settle it), or it is this process's own
// and older than ClaimStale (so the goroutine that took it is gone).
//
// The distinction matters because Recover runs before every delivery, and
// writing off a claim another goroutine is mid-paste on would turn the
// at-most-once guarantee into a lie in the other direction: the message would
// be sent, then re-queued as if it had not been.
func (q *Queue) abandoned(c Claim) bool {
	if c.PID != os.Getpid() {
		return true
	}
	return q.now().Sub(c.At) > q.claimStale()
}

// RecoverAll recovers every session's abandoned claim, for hv's startup.
func (q *Queue) RecoverAll() ([]Item, error) {
	ids, listErr := q.Sessions()
	var out []Item
	var errs []error
	if listErr != nil {
		errs = append(errs, listErr)
	}
	for _, id := range ids {
		it, ok, err := q.Recover(id)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if ok {
			out = append(out, it)
		}
	}
	return out, errors.Join(errs...)
}

func (f *File) settle(it Item, outcome, detail string, at time.Time) {
	f.History = append(f.History, Record{Item: it, At: at, Outcome: outcome, Detail: detail})
	if len(f.History) > maxHistory {
		f.History = append([]Record(nil), f.History[len(f.History)-maxHistory:]...)
	}
}

// Outcome reports what became of a message, for a caller that wants to prove a
// message was delivered exactly once.
func (f File) Outcome(itemID string) (Record, bool) {
	for i := len(f.History) - 1; i >= 0; i-- {
		if f.History[i].Item.ID == itemID {
			return f.History[i], true
		}
	}
	return Record{}, false
}

// with runs fn against a session's file under both an in-process mutex and an
// on-disk lock, and writes the result atomically when fn says it changed
// something.
func (q *Queue) with(sessionID string, fn func(*File) (bool, error)) error {
	name, err := queueFileName(sessionID)
	if err != nil {
		return err
	}
	dir := q.dir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("respond: queue dir: %w", err)
	}
	// The mode above means nothing on Windows; see queuedir_windows.go.
	if err := secureQueueDir(dir); err != nil {
		return err
	}
	path := filepath.Join(dir, name)

	mu := q.pathMutex(path)
	mu.Lock()
	defer mu.Unlock()

	unlock, err := lockFile(path + ".lock")
	if err != nil {
		return err
	}
	defer unlock()

	f, err := readQueueFile(path)
	if err != nil {
		return err
	}
	f.Schema = QueueSchemaVersion
	if f.SessionID == "" {
		f.SessionID = sessionID
	}
	changed, err := fn(&f)
	if err != nil {
		return err
	}
	if !changed {
		return nil
	}
	f.Rev++
	f.UpdatedAt = q.now()
	return writeQueueFile(path, f)
}

func (q *Queue) pathMutex(path string) *sync.Mutex {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.locks == nil {
		q.locks = map[string]*sync.Mutex{}
	}
	mu, ok := q.locks[path]
	if !ok {
		mu = &sync.Mutex{}
		q.locks[path] = mu
	}
	return mu
}

func readQueueFile(path string) (File, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return File{Schema: QueueSchemaVersion}, nil
		}
		return File{}, fmt.Errorf("respond: read queue %s: %w", filepath.Base(path), err)
	}
	var f File
	if err := json.Unmarshal(b, &f); err != nil {
		return File{}, fmt.Errorf("respond: queue %s is unreadable: %w (hv refuses to overwrite it; move it aside to start a fresh queue)", filepath.Base(path), err)
	}
	if f.Schema != QueueSchemaVersion {
		return File{}, fmt.Errorf("respond: queue %s is schema v%d, this hv reads v%d", filepath.Base(path), f.Schema, QueueSchemaVersion)
	}
	return f, nil
}

func writeQueueFile(path string, f File) error {
	data, err := json.Marshal(f)
	if err != nil {
		return fmt.Errorf("respond: marshal queue: %w", err)
	}
	data = append(data, '\n')
	dir := filepath.Dir(path)
	// os.CreateTemp, not a pid-suffixed name: two goroutines in one process
	// writing one session must not collide on the temp path.
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("respond: temp queue file: %w", err)
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return fmt.Errorf("respond: write queue: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return fmt.Errorf("respond: sync queue: %w", err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("respond: close queue: %w", err)
	}
	if err := os.Chmod(tmpName, 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
		_ = err // usable, only its mode is the umask's
	}
	if err := os.Rename(tmpName, path); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("respond: rename queue: %w", err)
	}
	return nil
}

// lockStale is when a lock file is assumed to belong to a dead process. A
// queue operation is a few milliseconds of file I/O, so anything near this is a
// crash, not contention.
const lockStale = 30 * time.Second

// lockWait is how long a writer waits for another writer.
const lockWait = 5 * time.Second

// lockFile takes an exclusive on-disk lock: O_CREATE|O_EXCL, which is atomic on
// every platform hv targets, including over the Windows file API. A lock older
// than lockStale is broken, because the alternative is one crashed hv wedging a
// session's queue for ever.
//
// It is not fsync'd and not a kernel lock: it is the coordination a cache-dir
// file needs, no more. The in-process mutex above it is what makes the common
// case (one hv, several goroutines) free of filesystem races at all.
// The clock here is always the wall clock, never Queue.Now: a timeout and a
// staleness check are about real elapsed time, and a test with a frozen clock
// would otherwise spin here for ever.
func lockFile(path string) (func(), error) {
	deadline := time.Now().Add(lockWait)
	for {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			fmt.Fprintf(f, "%d\n", os.Getpid())
			f.Close()
			return func() { os.Remove(path) }, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("respond: queue lock %s: %w", filepath.Base(path), err)
		}
		if info, serr := os.Stat(path); serr == nil && time.Since(info.ModTime()) > lockStale {
			os.Remove(path)
			continue
		}
		if !time.Now().Before(deadline) {
			return nil, fmt.Errorf("respond: queue lock %s is held by another writer", filepath.Base(path))
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func newItemID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		// rand.Read does not fail on any supported platform; a timestamp is a
		// correct-enough fallback because the id only has to be unique within
		// one session's file.
		return fmt.Sprintf("t%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}
