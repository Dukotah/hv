package fleet

import (
	"strconv"
	"strings"
)

// pidIDPrefix is the ID a source gives a session it only knows by process.
const pidIDPrefix = "pid:"

// PIDID is the unqualified ID a source names a process-only session by.
func PIDID(pid int) string { return pidIDPrefix + strconv.Itoa(pid) }

// QualifyPIDs makes every process-keyed ID safe against pid reuse.
//
// A bare "pid:<n>" is stable only for the life of one process: when it exits
// the OS may hand the same number to an unrelated one, which would then
// inherit everything keyed on the ID (the Console's selection today, ack and
// snooze tomorrow). So a session whose ID is exactly "pid:<PID>" and whose
// process start time is known becomes "pid:<n>@<start>", where <start> is the
// start time in Unix milliseconds, base 36. The same process gives the same ID
// on every scan, because a start time never changes; a reused pid gives a
// different one.
//
// It runs AFTER Merge, not inside a source, so every join in merge.go (by ID,
// SessionID, then PID) sees exactly the names the sources gave and keeps
// working unchanged. A session with no known start time (macOS, which has no
// process discovery, or a source that could not read it) keeps its bare ID:
// honest degradation, not a made-up qualifier. Every other ID is untouched.
//
// The slice is modified in place and returned.
func QualifyPIDs(sessions []Session) []Session {
	for i := range sessions {
		s := &sessions[i]
		if s.PID <= 0 || s.ProcStart.IsZero() || s.ID != PIDID(s.PID) {
			continue
		}
		s.ID = s.ID + "@" + strconv.FormatInt(s.ProcStart.UnixMilli(), 36)
	}
	return sessions
}

// ParsePIDID reads a process-keyed ID, qualified or not: "pid:1234" and
// "pid:1234@lq2x9k0" both give 1234. qualifier is the part after "@", "" for a
// bare ID. ok is false for anything that is not a process-keyed ID.
func ParsePIDID(id string) (pid int, qualifier string, ok bool) {
	rest, found := strings.CutPrefix(strings.TrimSpace(id), pidIDPrefix)
	if !found {
		return 0, "", false
	}
	num, qualifier, _ := strings.Cut(rest, "@")
	n, err := strconv.Atoi(num)
	if err != nil || n <= 0 {
		return 0, "", false
	}
	return n, qualifier, true
}
