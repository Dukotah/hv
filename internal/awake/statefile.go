package awake

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/Dukotah/hv/internal/atomicio"
	"github.com/Dukotah/hv/internal/platform"
)

// instanceEnv is daemon.InstanceEnv. It is repeated here so this package does
// not depend on the daemon's: a second instance under $HV_INSTANCE keeps its
// own keep-awake state file instead of colliding with the live instance.
const instanceEnv = "HV_INSTANCE"

// StateFile is the small cache file written by `hv keep-awake` so `hv status`
// can report the live owner's real status instead of guessing.
type StateFile struct {
	PID    int    `json:"pid"`
	Status Status `json:"status"`
}

// StatePath is where the keep-awake state file lives:
// os.UserCacheDir()/hv/keep-awake.json, with the instance's name in it under
// $HV_INSTANCE.
func StatePath() string {
	dir, err := os.UserCacheDir()
	if err != nil || dir == "" {
		dir = os.TempDir()
	}
	name := "keep-awake.json"
	if inst := strings.TrimSpace(os.Getenv(instanceEnv)); inst != "" {
		name = "keep-awake-" + filepath.Base(inst) + ".json"
	}
	return filepath.Join(dir, "hv", name)
}

// WithStateFile tells a Manager to publish its pid and Status to path on start
// and on every state change through atomicio, and to remove path on Close if
// this pid still owns it. An empty path disables publishing.
func WithStateFile(path string) Option {
	return func(m *Manager) { m.statePath = path }
}

// withStatePID overrides the owner pid recorded in the state file, for tests.
func withStatePID(pid int) Option {
	return func(m *Manager) {
		if pid > 0 {
			m.pid = pid
		}
	}
}

func marshalState(sf StateFile) ([]byte, error) {
	b, err := json.Marshal(sf)
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// WriteState atomically writes pid and status to path (0600).
func WriteState(path string, pid int, status Status) error {
	if path == "" {
		return nil
	}
	if pid <= 0 {
		return fmt.Errorf("awake: invalid owner pid %d", pid)
	}
	data, err := marshalState(StateFile{PID: pid, Status: status})
	if err != nil {
		return err
	}
	return atomicio.WriteFile(path, data, 0o600)
}

// RemoveState removes path only if it currently records pid as its owner, so an
// exiting process never deletes a newer owner's live state file.
func RemoveState(path string, pid int) error {
	if path == "" || pid <= 0 {
		return nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	var sf StateFile
	if json.Unmarshal(b, &sf) != nil || sf.PID != pid {
		return nil
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// ReadState reads the live keep-awake owner's Status from path. When the file
// is missing, malformed, or names a pid that is no longer running, ReadState
// returns Status{Mode: ModeOff} and ok=false without modifying the file.
func ReadState(path string) (Status, bool) {
	return readState(path, platform.ProcessAlive)
}

func readState(path string, alive func(int) bool) (Status, bool) {
	off := Status{Mode: ModeOff}
	if path == "" {
		return off, false
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return off, false
	}
	var sf StateFile
	if json.Unmarshal(b, &sf) != nil || sf.PID <= 0 {
		return off, false
	}
	if _, err := ParseMode(string(sf.Status.Mode)); err != nil {
		return off, false
	}
	if alive == nil || !alive(sf.PID) {
		return off, false
	}
	return sf.Status, true
}

func (m *Manager) publishStateLocked() {
	if m.statePath == "" || m.closed {
		return
	}
	data, err := marshalState(StateFile{PID: m.pid, Status: m.statusLocked()})
	if err != nil || bytes.Equal(data, m.lastState) {
		return
	}
	if atomicio.WriteFile(m.statePath, data, 0o600) == nil {
		m.lastState = data
	}
}
