package notify

import (
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Dukotah/hv/internal/atomicio"
)

// A desktop notifier that stops working must not look like a quiet day.
//
// Health remembers whether the last desktop notification this process sent
// failed. The first failure after a success (or after the start) is logged at
// warning level, once — a notifier that fails every two seconds would
// otherwise fill the log — and is written to a small status file in the cache
// directory, so `hv config` and the Console's settings screen, which are other
// processes, can say so. A success removes the file. The file is derived state
// that may be deleted at any moment, like the hook and queue state: hv keeps
// no durable state of its own (docs/ROADMAP.md).

// StatusFile is what the status file holds: the last failed send.
type StatusFile struct {
	At    time.Time `json:"at"`
	By    string    `json:"by"` // "daemon" or "console"
	Error string    `json:"error"`
}

// instanceEnv is daemon.InstanceEnv. It is repeated here so this package does
// not depend on the daemon's: a second instance keeps its own status file,
// as it keeps its own log.
const instanceEnv = "HV_INSTANCE"

// StatusPath is where the status file lives: os.UserCacheDir()/hv/notify-failed.json,
// with the instance's name in it under $HV_INSTANCE.
func StatusPath() string {
	dir, err := os.UserCacheDir()
	if err != nil || dir == "" {
		dir = os.TempDir()
	}
	name := "notify-failed.json"
	if inst := strings.TrimSpace(os.Getenv(instanceEnv)); inst != "" {
		name = "notify-failed-" + filepath.Base(inst) + ".json"
	}
	return filepath.Join(dir, "hv", name)
}

// ReadStatus returns the last failed send recorded at path. ok is false when
// there is none (no file: the last send worked, or nothing has been sent) or
// the file cannot be read.
func ReadStatus(path string) (StatusFile, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return StatusFile{}, false
	}
	var s StatusFile
	if json.Unmarshal(b, &s) != nil || s.Error == "" {
		return StatusFile{}, false
	}
	return s, true
}

// Health tracks one process's desktop notification results. It is safe for
// concurrent use: the daemon sends from goroutines.
type Health struct {
	// Path is the status file; "" keeps the state in memory only.
	Path string
	// Log receives the warning; nil discards it.
	Log *slog.Logger
	// By names the sender in the log and the file: "daemon" or "console".
	By string
	// Now is the clock, for tests; nil means time.Now.
	Now func() time.Time

	mu      sync.Mutex
	failing bool
	synced  bool // the file has been made to match at least once
}

// Record notes the result of one [Send]. It reports whether the state
// changed: true on the first failure after a success (or the start), and on
// the first success after a failure.
func (h *Health) Record(err error) (changed bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if err == nil {
		was := h.failing
		if was || !h.synced {
			// The first success also clears a failure an earlier run left.
			h.remove()
		}
		h.failing, h.synced = false, true
		return was
	}
	if h.failing {
		return false
	}
	h.failing, h.synced = true, true
	if h.Log != nil {
		msg := "hv: desktop notification failed; further failures are not logged until one succeeds"
		if errors.Is(err, ErrUnavailable) {
			msg = "hv: no desktop notifier on this machine; set notify to bell, or install notify-send"
		}
		h.Log.Warn(msg, "by", h.By, "err", err)
	}
	h.write(StatusFile{At: h.now(), By: h.By, Error: clean(err.Error())})
	return true
}

// Failing reports whether the last recorded send failed.
func (h *Health) Failing() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.failing
}

func (h *Health) now() time.Time {
	if h.Now != nil {
		return h.Now()
	}
	return time.Now()
}

func (h *Health) write(s StatusFile) {
	if h.Path == "" {
		return
	}
	b, err := json.Marshal(s)
	if err == nil {
		err = atomicio.WriteFile(h.Path, append(b, '\n'), 0o600)
	}
	if err != nil && h.Log != nil {
		h.Log.Debug("hv: could not record the notification failure", "path", h.Path, "err", err)
	}
}

func (h *Health) remove() {
	if h.Path == "" {
		return
	}
	if err := os.Remove(h.Path); err != nil && !errors.Is(err, fs.ErrNotExist) && h.Log != nil {
		h.Log.Debug("hv: could not clear the notification failure", "path", h.Path, "err", err)
	}
}
