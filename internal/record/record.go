// Package record records a pane to an asciicast v2 file and plays one back
// (issue #75).
//
// Recording happens in the daemon, which sees every byte a pane prints
// whether or not a Console is open, so a recording covers the hours nobody
// was watching. It is opt-in, per pane (`hv record start`) or for every pane
// the daemon starts (config.json "record_all"); nothing is recorded unless
// asked.
//
// # The pane never waits for the disk
//
// A recorder is a subscriber like any other ([session.Manager.Subscribe]),
// and the fan-out never blocks on a subscriber. On top of that the recorder
// splits reading from writing: one goroutine drains the subscription,
// timestamps each chunk and hands it to a bounded queue without blocking; a
// second goroutine encodes and writes. When the disk is slower than the agent
// the queue fills, chunks are dropped, and the file gets a marker event at
// the gap instead of a stall. A gap the fan-out itself reports
// ([session.EventResync]) is marked the same way. Output is never lost
// silently.
//
// # The file
//
// asciicast v2 (https://docs.asciinema.org/manual/asciicast/v2/): a JSON
// header line, then one JSON array per event. hv writes "o" (output), "r"
// (resize, "COLSxROWS") and "m" (marker) events, so the file plays unchanged
// in asciinema, agg and `hv replay`. Events are flushed to the file whenever
// the recorder has nothing queued, so a crash loses at most what was in
// flight. A file stops growing at its size limit ([DefaultMaxBytes] unless
// configured), with a marker saying so.
//
// # Privacy
//
// A recording holds everything the agent printed, secrets included. Files go
// to the cache directory ([DefaultDir]) unless a path is given, are created
// readable by the user alone (0600; on Windows a protected DACL for the user
// and SYSTEM, as the daemon's control pipe has), and are never overwritten.
package record

import (
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Defaults.
const (
	// DefaultMaxBytes is the size at which a recording stops: 256 MiB.
	DefaultMaxBytes = 256 << 20
	// DefaultQueue is how many chunks may wait for the disk.
	DefaultQueue = 1024
	// DefaultQueueBytes is how many bytes may wait for the disk.
	DefaultQueueBytes = 8 << 20
)

// DirEnv overrides where recordings go when no path is given.
const DirEnv = "HV_RECORD_DIR"

// instanceEnv is daemon.InstanceEnv, repeated so this package does not depend
// on the daemon's.
const instanceEnv = "HV_INSTANCE"

// DefaultDir is where recordings go when no path is given:
// $HV_RECORD_DIR, else os.UserCacheDir()/hv/recordings. A daemon run under
// $HV_INSTANCE uses recordings-<name>, so a test daemon's files never mix
// with the real one's.
func DefaultDir() string {
	if v := strings.TrimSpace(os.Getenv(DirEnv)); v != "" {
		return v
	}
	name := "recordings"
	if inst := strings.TrimSpace(os.Getenv(instanceEnv)); inst != "" {
		name += "-" + filepath.Base(inst)
	}
	if cache, err := os.UserCacheDir(); err == nil && cache != "" {
		return filepath.Join(cache, "hv", name)
	}
	return filepath.Join(os.TempDir(), "hv-"+name)
}

// FileName is the name a recording gets in a directory: the session's name
// and id, the pane, and when it started, e.g.
// "api-s3-p1-20261224T150405.cast" for pane s3.p1. Anything but letters,
// digits, '-' and '_' in the name becomes '_'.
func FileName(name, sessionID, paneID string, at time.Time) string {
	// A daemon pane id already carries its session's ("s3.p1").
	paneID = strings.TrimPrefix(paneID, sessionID+".")
	parts := []string{}
	for _, p := range []string{name, sessionID, paneID} {
		if p = safeName(p); p != "" {
			parts = append(parts, p)
		}
	}
	parts = append(parts, at.Format("20060102T150405"))
	return strings.Join(parts, "-") + ".cast"
}

func safeName(s string) string {
	var b strings.Builder
	for _, r := range s {
		if b.Len() >= 40 {
			break
		}
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return strings.Trim(b.String(), "_")
}
