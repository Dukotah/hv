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
//     two different sessions, or two sessions stopping together. So a write is
//     a temp file plus a rename in the same directory, which is atomic on
//     POSIX and replacing on Windows: a reader sees either the whole old file
//     or the whole new one, never a torn one.
package hook

import (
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

	"github.com/Dukotah/hv/internal/hv/fleet"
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
	State  fleet.State `json:"state"`
	Reason string      `json:"reason"`
	Event  string      `json:"event"`

	// PromptKind is harness's vocabulary for a blocked prompt (approval /
	// question / auth), from harness.GuessPromptKind over the hook's own
	// message text. Carrying it here is what makes a hook-reported block and a
	// screen-scraped block say the same word.
	PromptKind string `json:"prompt_kind,omitempty"`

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

// Write stores one entry atomically.
//
// Last writer wins, with one guard: a write whose timestamp is older than what
// is already on disk is dropped, so two hook processes racing on one session
// cannot leave the older event in place. The guard is best effort by
// construction (there is no lock, deliberately — see the package comment) and
// the cost of losing the race is one stale state for one scan interval.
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
	name, err := fileName(e.SessionID)
	if err != nil {
		return err
	}
	dir := s.dir()
	path := filepath.Join(dir, name)

	if prior, ok := readEntry(path); ok && prior.At.After(e.At) {
		return nil
	}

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
	tmp, err := os.CreateTemp(dir, name+".tmp-*")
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
	return nil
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
func (s *Store) Load() ([]Entry, error) {
	dir := s.dir()
	ents, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// No hooks installed yet is silence, not a fault.
			return nil, nil
		}
		return nil, fmt.Errorf("hook: read state dir %s: %w", dir, err)
	}
	out := make([]Entry, 0, len(ents))
	var errs []error
	for _, de := range ents {
		if de.IsDir() || !strings.HasSuffix(de.Name(), ".json") {
			continue
		}
		path := filepath.Join(dir, de.Name())
		e, ok := readEntry(path)
		if !ok {
			errs = append(errs, fmt.Errorf("hook: %s: unreadable or not a v%d entry", de.Name(), SchemaVersion))
			continue
		}
		if e.SessionID == "" {
			errs = append(errs, fmt.Errorf("hook: %s: entry has no session id", de.Name()))
			continue
		}
		out = append(out, e)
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
func (s *Store) Prune(maxAge time.Duration, alive func(Entry) bool) (int, error) {
	dir := s.dir()
	ents, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		return 0, fmt.Errorf("hook: read state dir %s: %w", dir, err)
	}
	now := s.now()
	removed := 0
	var errs []error
	for _, de := range ents {
		if de.IsDir() {
			continue
		}
		name := de.Name()
		path := filepath.Join(dir, name)
		switch {
		case strings.HasSuffix(name, ".json"):
			e, ok := readEntry(path)
			if !ok {
				// A file we cannot read is only ours by name. Age it out
				// rather than delete it on sight: it may be a newer schema
				// written by a newer hv that is still in use.
				if !olderThan(de, now, maxAge) {
					continue
				}
			} else if !pruneEntry(e, now, maxAge, alive) {
				continue
			}
		case strings.Contains(name, ".tmp-"):
			// A temp file left by a killed hook process.
			if !olderThan(de, now, maxAge) {
				continue
			}
		default:
			continue
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("hook: remove %s: %w", name, err))
			continue
		}
		removed++
	}
	return removed, errors.Join(errs...)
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

// fileName maps a session id to a file name inside the state dir.
//
// The session id comes from a JSON payload hv did not write, so it is untrusted
// input on a path: "../../.claude/settings.json" must not be able to name a
// file. Anything that is not an unreserved character makes the whole name a
// hash of the id instead, which is still deterministic (the same session always
// lands on the same file, so a later event updates rather than duplicates) and
// cannot escape the directory.
func fileName(sessionID string) (string, error) {
	id := strings.TrimSpace(sessionID)
	if id == "" {
		return "", ErrNoSessionID
	}
	if safeID(id) && len(id) <= 96 {
		return id + ".json", nil
	}
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:16]) + ".json", nil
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
