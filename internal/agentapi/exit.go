package agentapi

import (
	"fmt"
	"strings"
)

// Exit outcomes: how an exited agent's process ended, as one word.
const (
	// ExitFinished: the process exited with status 0 — it finished.
	ExitFinished = "finished"
	// ExitFailed: a non-zero status, or ended by a signal.
	ExitFailed = "failed"
	// ExitUnknown: it ended, and nothing could observe how (-1, no reason).
	ExitUnknown = "unknown"
)

// ExitOutcome judges a dead pane's status: the outcome word, and a short
// summary for a status line ("finished: exit 0", "failed: exit 3",
// "failed: signal: killed").
//
// The order of the checks matters and matches the Console's (ui.exitReason):
// a positive code wins, because a real non-zero exit arrives with BOTH a code
// and an error string ("exit status 3") that says the same thing less clearly;
// an error string comes next, because for a signal it is the only place the
// reason exists (the code is -1); 0 with no error is the one observed success;
// anything else is unknown, never guessed as success.
func ExitOutcome(code int, exitErr string) (outcome, summary string) {
	exitErr = strings.TrimSpace(exitErr)
	switch {
	case code > 0:
		if exitErr != "" && exitErr != fmt.Sprintf("exit status %d", code) {
			// A reason that says more than the number (a Windows crash
			// status decoded by internal/pane, for one).
			return ExitFailed, "failed: " + exitErr
		}
		return ExitFailed, fmt.Sprintf("failed: exit %d", code)
	case exitErr != "":
		return ExitFailed, "failed: " + exitErr
	case code == 0:
		return ExitFinished, "finished: exit 0"
	default:
		return ExitUnknown, "exited: status unknown"
	}
}
