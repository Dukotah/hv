// Package aside keeps the Inbox's acknowledged and snoozed agents
// (rank.Aside) in a small file in the cache directory.
//
// Why a file, and why the cache directory. Three different processes need
// the same marks: the Console, which sets them from a key and draws them;
// `hv ack`/`hv snooze`/`hv unsnooze`, which set them from a shell; and the
// daemon's notifier, which must not notify for a snoozed agent while no
// Console is open. Memory in any one of them is invisible to the others. The
// roadmap's rule is that hv keeps no durable state of its own beyond the
// roster; like hook and queue state, this file lives in the cache directory
// and may be deleted at any time, which only brings every set-aside agent
// back into the Inbox. Every mark ends on its own: when its agent's state
// changes, when a snooze runs out, and after a week regardless
// (rank.Aside.Expired).
//
// Writers are rare (a key press, a command, a mark ending) and every write is
// a whole-file replace through atomicio, so a reader never sees half a file.
// Two writers in the same instant can lose one's change; the cost is one mark
// to set again, and no lock is worth that.
package aside

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Dukotah/hv/internal/atomicio"
	"github.com/Dukotah/hv/internal/rank"
)

// DirEnv overrides the directory the file lives in. Tests set it.
const DirEnv = "HV_ASIDE_DIR"

const instanceEnv = "HV_INSTANCE"

// Path is where the marks live: os.UserCacheDir()/hv/aside.json, with the
// instance's name in it under $HV_INSTANCE, so a test instance never touches
// the real one's marks.
func Path() string {
	dir := strings.TrimSpace(os.Getenv(DirEnv))
	if dir == "" {
		base, err := os.UserCacheDir()
		if err != nil || base == "" {
			base = os.TempDir()
		}
		dir = filepath.Join(base, "hv")
	}
	name := "aside.json"
	if inst := strings.TrimSpace(os.Getenv(instanceEnv)); inst != "" {
		name = "aside-" + filepath.Base(inst) + ".json"
	}
	return filepath.Join(dir, name)
}

// Marks is every mark, by session ID.
type Marks map[string]rank.Aside

type file struct {
	Marks []rank.Aside `json:"marks"`
}

// Load reads the marks at path. A missing file is no marks and no error. A
// file that cannot be parsed is reported, with no marks: the agents in it
// come back into the Inbox, which is the safe way to be wrong.
func Load(path string) (Marks, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Marks{}, nil
	}
	if err != nil {
		return Marks{}, err
	}
	var f file
	if err := json.Unmarshal(raw, &f); err != nil {
		return Marks{}, err
	}
	out := make(Marks, len(f.Marks))
	for _, a := range f.Marks {
		if a.ID != "" {
			out[a.ID] = a
		}
	}
	return out, nil
}

// Save writes marks to path, dropping any that have expired by now. With
// nothing left the file is removed rather than left empty.
func Save(path string, marks Marks, now time.Time) error {
	var f file
	for _, a := range marks {
		if !a.Expired(now) {
			f.Marks = append(f.Marks, a)
		}
	}
	if len(f.Marks) == 0 {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	sort.Slice(f.Marks, func(i, j int) bool { return f.Marks[i].ID < f.Marks[j].ID })
	raw, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return atomicio.WriteFile(path, append(raw, '\n'), 0o600)
}

// Update loads the marks at path, lets fn change them, and saves them when fn
// reports a change.
func Update(path string, now time.Time, fn func(Marks) bool) error {
	marks, err := Load(path)
	if err != nil {
		// An unreadable file is replaced: its marks are already not applied.
		marks = Marks{}
	}
	if !fn(marks) {
		return nil
	}
	return Save(path, marks, now)
}

// Forget removes the marks with the given IDs and reports whether any was
// there.
func (m Marks) Forget(ids ...string) bool {
	changed := false
	for _, id := range ids {
		if _, ok := m[id]; ok {
			delete(m, id)
			changed = true
		}
	}
	return changed
}

// DropExpired removes every mark that has expired by now and reports whether
// any was removed.
func (m Marks) DropExpired(now time.Time) bool {
	changed := false
	for id, a := range m {
		if a.Expired(now) {
			delete(m, id)
			changed = true
		}
	}
	return changed
}
