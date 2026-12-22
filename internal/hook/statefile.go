// Package hook is hv's hook transport: the state a coding agent reports about
// ITSELF, carried by a Claude Code hook invocation into a small file per
// session, and read back as a fleet.Source.
//
// Why this exists. Every state hv knows in Phase 1 comes from
// `claude agents --json --all`, whose status field is coarse by construction
// (see fleet.ClaudeReason), or from harness screen rules, which need a pane hv
// does not own. A hook is neither: Claude Code runs it ON THE TRANSITION, in
// the agent's own process tree, and hands it the session id and the event name.
// That is ground truth, and it needs no pane and no polling.
//
// Three hard constraints shape everything here, and all three come from the
// fact that this code runs INSIDE the user's agent:
//
//  1. A hook that hangs hangs the agent. So: no locks, no network, no retries,
//     no fsync-the-directory ceremony. One read, one write, one rename.
//  2. A hook that exits non-zero can disrupt the agent (on some events a
//     non-zero exit is a *block*). So Handle parses defensively and returns
//     nil for anything it cannot make sense of, and the caller exits 0
//     regardless. See Handle.
//  3. Several hook processes can fire at once — a Stop and a Notification for
//     two different sessions, or two sessions stopping together. So every
//     write is a temp file renamed onto a name NO other write uses (one file
//     per write, see Store.Write), and the reader takes the newest valid file
//     per session. Nothing ever renames onto a path another writer or a reader
//     might hold, which is what Windows refuses under contention.
package hook

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/Dukotah/hv/internal/fleet"
)

// SchemaVersion is the Entry layout version. A reader that finds another
// version ignores the file rather than guessing at its fields: a hook binary
// and an hv binary can be different builds, because the hook entry in
// settings.json outlives the hv that wrote it.
const SchemaVersion = 1

// StateDirEnv overrides the default state directory, for tests and for users
// with an unusual cache dir. It is read at the time the directory is resolved,
// not at init, so a test can set it per-process without an init-order race.
const StateDirEnv = "HV_HOOK_STATE_DIR"

// Entry is one session's last hook report.
//
// It is deliberately flat and small: a hook writes it in one shot and a reader
// parses a few hundred of them on a UI refresh.
type Entry struct {
	Schema int `json:"schema"`

	// SessionID is Claude Code's conversation UUID, from the payload's
	// session_id. It is the file key AND the only strong join key this
	// transport has — the hook payload carries no daemon job id and no pid
	// (verified against the installed CLI: the base payload is session_id,
	// transcript_path, cwd, scratchpad_dir, prompt_id, permission_mode,
	// agent_id, agent_type). fleet.Merge joins on SessionID, so that is
	// enough; see Source.
	SessionID string `json:"session_id"`

	// AgentID is the payload's agent_id, which identifies a SUBAGENT (a Task
	// tool agent), not a daemon-hosted background job. It is recorded for
	// diagnostics and is never used as a join key, because joining a
	// subagent's state onto its parent session would be a confident lie about
	// who is waiting on the human.
	AgentID   string `json:"agent_id,omitempty"`
	AgentType string `json:"agent_type,omitempty"`

	// PID is the agent process the hook ran under, discovered by walking the
	// hook process's own ancestors (see agentProcess). 0 when it could not be
	// determined, which is the normal case off Linux. StartTicks is that
	// process's boot-relative start time, so a reader can tell a live process
	// from a recycled pid.
	PID        int   `json:"pid,omitempty"`
	StartTicks int64 `json:"start_ticks,omitempty"`

	Harness    string `json:"harness,omitempty"`
	CWD        string `json:"cwd,omitempty"`
	Transcript string `json:"transcript_path,omitempty"`

	// State is what this event means the agent is doing, and Reason names the
	// event that said so. Reason is mandatory by fleet's contract: an Inbox
	// that cannot explain itself gets ignored.
	State    fleet.State `json:"state"`
	Reason   string      `json:"reason"`
	Event    string      `json:"event"`
	PromptAt time.Time   `json:"prompt_at,omitzero"`

	// PromptKind is harness's vocabulary for a blocked prompt (approval /
	// question / auth), from harness.GuessPromptKind over the hook's own
	// message text. Carrying it here is what makes a hook-reported block and a
	// screen-scraped block say the same word.
	PromptKind string `json:"prompt_kind,omitempty"`

	// NotificationType is the payload's notification_type on a Notification
	// event. It tells a permission dialog, which the screen can show was
	// answered, from a report such as agent_needs_input, which it cannot.
	NotificationType string `json:"notification_type,omitempty"`

	// Ended records a terminal event (SessionEnd). An ended session is not a
	// fleet member and is never reported by Source, however fresh its file.
	Ended bool `json:"ended,omitempty"`

	// At is when the hook fired, and is the ONLY staleness signal that always
	// works: a reader with no way to check the process can still age a file
	// out. WriterPID is the hook process, for debugging a storm.
	At        time.Time `json:"at"`
	WriterPID int       `json:"writer_pid,omitempty"`
}

// Stale reports whether this entry is too old to be believed.
func (e Entry) Stale(now time.Time, maxAge time.Duration) bool {
	if maxAge <= 0 {
		return false
	}
	if e.At.IsZero() {
		return true
	}
	return now.Sub(e.At) > maxAge
}

// ProcessLive reports whether the agent process this entry names is still
// running as the same process. It answers "unknown" as true, because a reader
// that cannot check must not delete state it may still need — staleness by age
// is the fallback that always works.
func (e Entry) ProcessLive() bool {
	if e.PID <= 0 {
		return true
	}
	ticks, ok := procStartTicks(e.PID)
	if !ok {
		return false
	}
	if e.StartTicks > 0 && ticks != e.StartTicks {
		// Same number, different process: the pid was recycled.
		return false
	}
	return true
}

// Store is the on-disk state directory. The zero value uses DefaultDir.
type Store struct {
	// Dir is the state directory; "" means DefaultDir().
	Dir string
	// Now is the clock, for tests; nil means time.Now.
	Now func() time.Time
}

// DefaultDir is where hook state lives: os.UserCacheDir()/hv/agents, or the
// value of HV_HOOK_STATE_DIR when set. A cache dir is right on purpose — this
// is derived state that may be deleted at any moment, and hv keeps no durable
// state of its own (docs/ROADMAP.md, Phase 4).
func DefaultDir() string {
	if v := strings.TrimSpace(os.Getenv(StateDirEnv)); v != "" {
		return v
	}
	if cache, err := os.UserCacheDir(); err == nil && cache != "" {
		return filepath.Join(cache, "hv", "agents")
	}
	return filepath.Join(os.TempDir(), "hv-agents")
}

func (s *Store) dir() string {
	if s != nil && s.Dir != "" {
		return s.Dir
	}
	return DefaultDir()
}

func (s *Store) now() time.Time {
	if s != nil && s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// ErrNoSessionID is returned when an entry has no session id to key on. A
// hook invocation that hits this writes nothing: an unkeyed file could never
// be matched to a session, updated, or pruned.
var ErrNoSessionID = errors.New("hook: entry has no session id")

// The on-disk layout.
//
// Each write lands in its own file, named
//
//	<base>.<at>.<nonce>.state
//
// where <base> is fileName's safe form of the session id, <at> is the entry's
// At in Unix nanoseconds, zero-padded to stateAtDigits so that names sort in
// time order, and <nonce> is random. No two writes ever share a destination, so
// no rename can collide with another writer or with a reader holding the file
// open — which is what Windows refused when every write renamed onto one
// <base>.json (the old layout, still READ so an upgrade loses no state).
//
// The newest valid file of a session is its state. Older ones are pruned by the
// next write of the same session (pruneOlder) and by Prune.
const (
	stateExt      = ".state"
	legacyExt     = ".json"
	stateAtDigits = 20
)

// stateFileName is the unique name of one write of a session.
func stateFileName(base string, at time.Time) string {
	ns := at.UnixNano()
	if ns < 0 {
		ns = 0
	}
	var nonce [6]byte
	_, _ = rand.Read(nonce[:])
	return fmt.Sprintf("%s.%0*d.%s%s", base, stateAtDigits, ns, hex.EncodeToString(nonce[:]), stateExt)
}

// promptTime carries only the start time forward before pruneOlder removes
// the previous event. A missing or racing write is not evidence of a turn.
func promptTime(dir, base string, e Entry) time.Time {
	switch e.Event {
	case EventUserPromptSubmit:
		return e.At
	case EventSessionStart, EventSessionEnd:
		return time.Time{}
	}
	names, _ := os.ReadDir(dir)
	for i := len(names) - 1; i >= 0; i-- {
		name := names[i].Name()
		if !strings.HasPrefix(name, base+".") || !strings.HasSuffix(name, stateExt) {
			continue
		}
		prev, ok := readEntry(filepath.Join(dir, name))
		if !ok || prev.SessionID != e.SessionID || prev.Ended ||
			prev.At.After(e.At) || prev.PID != e.PID || prev.StartTicks != e.StartTicks {
			break
		}
		// A Stop hook can continue the same turn. Keep the original prompt
		// until the next prompt or session boundary, even across a Stop.
		return prev.PromptAt
	}
	return time.Time{}
}

// Write stores one entry atomically, in a file of its own.
//
// Newest wins, by the entry's own timestamp: a write that is older than what
// is already on disk (two hook processes racing on one session) is still
// written, but the reader takes the newest, so the older event can never be
// the state shown. There is still no lock, deliberately — see the package
// comment.
func (s *Store) Write(e Entry) error {
	e.Schema = SchemaVersion
	if e.At.IsZero() {
		e.At = s.now()
	}
	if e.WriterPID == 0 {
		e.WriterPID = os.Getpid()
	}
	if e.State == "" {
		e.State = fleet.StateUnknown
	}
	base, err := baseName(e.SessionID)
	if err != nil {
		return err
	}
	dir := s.dir()
	name := stateFileName(base, e.At)
	path := filepath.Join(dir, name)

	e.PromptAt = promptTime(dir, base, e)
	data, err := json.Marshal(e)
	if err != nil {
		return fmt.Errorf("hook: marshal entry: %w", err)
	}
	data = append(data, '\n')

	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("hook: state dir: %w", err)
	}
	// os.CreateTemp, not a pid-suffixed name: two goroutines in ONE process
	// writing the same session (which the tests do, and which a future
	// in-process hook server would do) must not collide on the temp path.
	tmp, err := os.CreateTemp(dir, base+".tmp-*")
	if err != nil {
		return fmt.Errorf("hook: temp file: %w", err)
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return fmt.Errorf("hook: write: %w", err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("hook: close: %w", err)
	}
	// No fsync: this is cache-dir state that a crash may lose, and an fsync in
	// the agent's critical path is exactly the stall constraint 1 forbids.
	if err := os.Chmod(tmpName, 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
		// Not fatal: the file is usable, only its mode is the umask's.
		_ = err
	}
	if err := replaceFile(tmpName, path); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("hook: rename: %w", err)
	}
	pruneOlder(dir, base, name, e.At)
	return nil
}

// pruneOlder removes this session's files that are older than the one just
// written, best effort.
//
// It can only ever delete files OLDER than mine, so it never deletes the
// newest: whatever is newer than mine was written by somebody else and is left
// alone, and two writers pruning at once each stop at their own file. A file
// another process removed first (ErrNotExist) or still holds (a sharing
// violation on Windows) is simply skipped; the next write or Prune gets it.
// The legacy single file is read before it is removed, because its timestamp
// is inside it rather than in its name.
func pruneOlder(dir, base, mine string, at time.Time) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	prefix := base + "."
	for _, de := range ents {
		name := de.Name()
		if de.IsDir() || name == mine || !strings.HasPrefix(name, prefix) {
			continue
		}
		path := filepath.Join(dir, name)
		switch {
		case strings.HasSuffix(name, stateExt):
			if name > mine {
				continue
			}
		case name == base+legacyExt:
			if old, ok := readEntry(path); !ok || old.At.After(at) {
				continue
			}
		default:
			continue
		}
		_ = os.Remove(path)
	}
}

// replaceWaitAttempts and replaceWaitStep bound the retry in replaceFile.
//
// 50 x 4ms is a ceiling of 200ms, weighed against constraint 1 at the top of
// this file: this code runs inside the user's agent, so the budget has to be
// small, but it is measured against a 5s hook timeout and against the cost of
// the alternative, which is LOSING the write and showing a stale agent state.
// The first figure here was 20ms and real contention on Windows blew through
// it — 24 concurrent writers onto one path is the test, and two sessions
// stopping together is the reality.
const (
	replaceWaitAttempts = 50
	replaceWaitStep     = 4 * time.Millisecond
)

// replaceFile renames tmp over path, retrying briefly when the filesystem says
// the destination is momentarily unavailable.
//
// On Unix this is one rename and the retry never fires. On WINDOWS it is the
// difference between hook state working and silently going missing: a rename
// onto a path another process has open fails with "Access is denied", and this
// package's whole design is that SEVERAL hook processes write at once (two
// sessions stopping together) while hv's reader has those same files open. The
// original one-rename version was correct for the platform it was written on
// and lost writes on the platform the owner actually uses — found by compiling
// this suite for Windows and running it there, which is the only way this class
// of bug surfaces.
//
// Since every write got a destination of its own (stateFileName) no rename
// here races another writer onto one path any more; the retry stays for the
// transient refusals Windows still hands out on a fresh name (an antivirus
// scanner opening the temp file is the usual one).
//
// Only permission/sharing failures are retried. Anything else (a missing temp
// file, a bad path) is returned at once, because retrying it would only be a
// slower way to fail.
// Windows error codes for "somebody else is holding this path right now".
// Matched numerically because the mapping to fs.ErrPermission is not reliable
// for every one of them, and a miss here is a silently lost write.
const (
	winErrAccessDenied     = 5
	winErrSharingViolation = 32
	winErrLockViolation    = 33
)

// isTransientRenameError reports whether a failed rename is worth retrying.
func isTransientRenameError(err error) bool {
	if errors.Is(err, fs.ErrPermission) {
		return true
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		switch uintptr(errno) {
		case winErrAccessDenied, winErrSharingViolation, winErrLockViolation:
			return true
		}
	}
	return false
}

func replaceFile(tmpName, path string) error {
	var err error
	for attempt := 0; attempt < replaceWaitAttempts; attempt++ {
		err = os.Rename(tmpName, path)
		if err == nil {
			return nil
		}
		if !isTransientRenameError(err) {
			return err
		}
		time.Sleep(replaceWaitStep)
	}
	return err
}

// Load reads every usable entry, newest first.
//
// It follows fleet.Source's standing invariant: a file it cannot parse is
// skipped and reported, and the entries that did parse are returned ALONGSIDE
// the error. One corrupt file may never blank the fleet.
//
// Every write is its own file (see stateFileName), so a session may have more
// than one on disk for a moment; the newest valid one is its state. A file that
// vanishes between the listing and the read was pruned by a concurrent writer
// that had just written a newer one, so it is not an error — and when it leaves
// a session with nothing readable, the listing is taken again, once.
func (s *Store) Load() ([]Entry, error) {
	groups, errs, err := s.scanGroups()
	if err != nil || groups == nil {
		return nil, err
	}
	out := make([]Entry, 0, len(groups))
	for _, g := range groups {
		out = append(out, g.newest)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].At.Equal(out[j].At) {
			return out[i].At.After(out[j].At)
		}
		return out[i].SessionID < out[j].SessionID
	})
	return out, errors.Join(errs...)
}

// Prune deletes state that can no longer describe a live session: entries past
// maxAge, entries whose session ended, entries whose agent process is gone,
// entries alive reports dead, unparseable files past maxAge, and abandoned
// temp files past maxAge. It returns how many files it removed.
//
// alive may be nil. When it is non-nil it is authoritative over the process
// check, because the caller usually knows better: cmd/hv can hand it the set
// of session ids the daemon listing just reported.
//
// Prune never touches a file it does not recognise as its own, and never
// touches anything outside Dir.
//
// Within a session that is still believed, every file but the newest is
// superseded and removed; the newest is never removed for being old news.
func (s *Store) Prune(maxAge time.Duration, alive func(Entry) bool) (int, error) {
	sc, err := s.scan()
	if err != nil || sc == nil {
		return 0, err
	}
	dir := s.dir()
	now := s.now()
	removed := 0
	var errs []error
	remove := func(name string) {
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("hook: remove %s: %w", name, err))
			return
		}
		removed++
	}
	for _, g := range sc.groups {
		drop := pruneEntry(g.newest, now, maxAge, alive)
		for _, name := range g.files {
			if drop || name != g.newestName {
				remove(name)
			}
		}
	}
	// A file we cannot read is only ours by name. Age it out rather than
	// delete it on sight: it may be a newer schema written by a newer hv that
	// is still in use. A temp file is one a killed hook process left behind.
	for _, de := range append(sc.unreadable, sc.temps...) {
		if olderThan(de, now, maxAge) {
			remove(de.Name())
		}
	}
	return removed, errors.Join(errs...)
}

// sessionFiles is every file one session has on disk, and which one wins.
type sessionFiles struct {
	newest     Entry
	newestName string
	files      []string
}

// dirScan is one read of the state directory.
type dirScan struct {
	groups     map[string]*sessionFiles
	unreadable []os.DirEntry // ours by name, but not a readable v1 entry
	temps      []os.DirEntry
	errs       []error
}

// scanAttempts bounds how often scan re-lists after a file vanished under it.
// A vanished file means a NEWER one exists, so a fresh listing finds it; only a
// storm of writes to one session can outrun more than one retry.
const scanAttempts = 3

// scan reads the state directory, re-listing if a file vanished from under it
// (see Load). A missing directory is (nil, nil): no hooks yet.
func (s *Store) scan() (*dirScan, error) {
	dir := s.dir()
	var sc *dirScan
	for attempt := 0; attempt < scanAttempts; attempt++ {
		ents, err := os.ReadDir(dir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, nil
			}
			return nil, fmt.Errorf("hook: read state dir %s: %w", dir, err)
		}
		var vanished bool
		sc, vanished = scanEntries(dir, ents)
		if !vanished {
			break
		}
	}
	return sc, nil
}

func scanEntries(dir string, ents []os.DirEntry) (*dirScan, bool) {
	sc := &dirScan{groups: map[string]*sessionFiles{}}
	vanished := false
	for _, de := range ents {
		if de.IsDir() {
			continue
		}
		name := de.Name()
		switch {
		case strings.Contains(name, ".tmp-"):
			sc.temps = append(sc.temps, de)
			continue
		case strings.HasSuffix(name, stateExt), strings.HasSuffix(name, legacyExt):
		default:
			continue
		}
		e, err := readEntryErr(filepath.Join(dir, name))
		if errors.Is(err, os.ErrNotExist) {
			// Pruned by a writer that has just written something newer.
			vanished = true
			continue
		}
		if err != nil {
			sc.unreadable = append(sc.unreadable, de)
			sc.errs = append(sc.errs, fmt.Errorf("hook: %s: unreadable or not a v%d entry", name, SchemaVersion))
			continue
		}
		if e.SessionID == "" {
			sc.unreadable = append(sc.unreadable, de)
			sc.errs = append(sc.errs, fmt.Errorf("hook: %s: entry has no session id", name))
			continue
		}
		g := sc.groups[e.SessionID]
		if g == nil {
			g = &sessionFiles{newest: e, newestName: name}
			sc.groups[e.SessionID] = g
		} else if newer(e, name, g.newest, g.newestName) {
			g.newest, g.newestName = e, name
		}
		g.files = append(g.files, name)
	}
	return sc, vanished
}

// newer orders two files of one session: by the entry's own time, then by
// name, which for the per-write layout is time order at nanosecond precision
// plus a random tiebreak — so every reader picks the same winner.
func newer(a Entry, aName string, b Entry, bName string) bool {
	if !a.At.Equal(b.At) {
		return a.At.After(b.At)
	}
	return aName > bName
}

// scanGroups is scan as Load wants it.
func (s *Store) scanGroups() (map[string]*sessionFiles, []error, error) {
	sc, err := s.scan()
	if err != nil || sc == nil {
		return nil, nil, err
	}
	return sc.groups, sc.errs, nil
}

func pruneEntry(e Entry, now time.Time, maxAge time.Duration, alive func(Entry) bool) bool {
	if e.Ended {
		return true
	}
	if e.Stale(now, maxAge) {
		return true
	}
	if alive != nil {
		return !alive(e)
	}
	return !e.ProcessLive()
}

func olderThan(de os.DirEntry, now time.Time, maxAge time.Duration) bool {
	if maxAge <= 0 {
		return false
	}
	info, err := de.Info()
	if err != nil {
		return false
	}
	return now.Sub(info.ModTime()) > maxAge
}

func readEntry(path string) (Entry, bool) {
	b, err := readSharedDelete(path)
	if err != nil {
		return Entry{}, false
	}
	var e Entry
	if err := json.Unmarshal(b, &e); err != nil {
		return Entry{}, false
	}
	if e.Schema != SchemaVersion {
		return Entry{}, false
	}
	return e, true
}

// errNotEntry is readEntryErr's "the file is there but is not a v1 entry".
var errNotEntry = errors.New("hook: not a usable entry")

// readEntryErr is readEntry that keeps "the file is gone" (os.ErrNotExist)
// apart from "the file is not an entry" (errNotEntry).
func readEntryErr(path string) (Entry, error) {
	b, err := readSharedDelete(path)
	if err != nil {
		// On Windows a file another process has just deleted lingers as
		// "delete pending" and refuses to open with access denied rather
		// than not-found; to a reader both mean the same: pruned under it.
		if errors.Is(err, os.ErrNotExist) || isTransientRenameError(err) {
			return Entry{}, fmt.Errorf("hook: %s: %w", filepath.Base(path), os.ErrNotExist)
		}
		return Entry{}, errNotEntry
	}
	var e Entry
	if json.Unmarshal(b, &e) != nil || e.Schema != SchemaVersion {
		return Entry{}, errNotEntry
	}
	return e, nil
}

// fileName maps a session id to its LEGACY file name inside the state dir: the
// single <base>.json every write used to replace. It is still read (and pruned
// once superseded) so state written by an older hv survives an upgrade.
func fileName(sessionID string) (string, error) {
	base, err := baseName(sessionID)
	if err != nil {
		return "", err
	}
	return base + legacyExt, nil
}

// baseName maps a session id to the stem every one of its files starts with.
//
// The session id comes from a JSON payload hv did not write, so it is untrusted
// input on a path: "../../.claude/settings.json" must not be able to name a
// file. Anything that is not an unreserved character makes the whole name a
// hash of the id instead, which is still deterministic (the same session always
// lands on the same stem, so a later event supersedes rather than duplicates)
// and cannot escape the directory. A stem never contains a dot, which is what
// lets "<base>." select one session's files and nobody else's.
func baseName(sessionID string) (string, error) {
	id := strings.TrimSpace(sessionID)
	if id == "" {
		return "", ErrNoSessionID
	}
	if safeID(id) && len(id) <= 96 {
		return id, nil
	}
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:16]), nil
}

func safeID(id string) bool {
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
