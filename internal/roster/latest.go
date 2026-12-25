package roster

import (
	"fmt"
	"path/filepath"
	"runtime"

	"github.com/Dukotah/hv/internal/agents"
)

// One folder, one "latest conversation" (#106).
//
// A pane whose conversation id the roster does not know is brought back with
// its agent's continue arguments (`claude --continue`), which reopen the
// folder's most recent conversation. Every pane of a split shares a folder, so
// two such panes would both reopen the same conversation: one of them someone
// else's, the other shown by Claude Code as a copy. hv never attributes one
// agent's conversation to another, so in one restore:
//
//   - the first pane in a folder with no known id continues the folder's
//     latest, as a lone agent always has;
//   - a later one in the same folder, with the same agent, starts fresh;
//   - so does a pane whose continue would reopen a conversation another pane
//     in this restore resumes by id.
//
// A fresh start is reported per pane with the reason, and counts as a pane
// that came back (Fresh), not as a failure.

// NewRestoreBatch is a batch for restoring the entries in lost: it knows
// which conversations they resume by id, so no pane continues one of those.
// The zero RestoreBatch works too, without that knowledge.
func NewRestoreBatch(lost []Entry) *RestoreBatch {
	b := &RestoreBatch{claimed: map[string]string{}}
	for _, e := range lost {
		panes := e.PaneList()
		for i, p := range panes {
			if p.SessionID != "" {
				b.claimed[p.SessionID] = paneLabel(e.Name, i, len(panes), p.Dir)
			}
		}
	}
	return b
}

// paneLabel names pane i of n in session name to a person.
func paneLabel(name string, i, n int, dir string) string {
	if n < 2 {
		return name
	}
	return fmt.Sprintf("%s pane %d (%s)", name, i+1, filepath.Base(dir))
}

// shareLatest decides for the pane called label, in dir, whose plan is
// command: "" to run it, or the reason it must start fresh instead.
func (b *RestoreBatch) shareLatest(label, dir string, command []string) string {
	if !agents.ContinuesLatest(command) {
		return ""
	}
	a, _ := agents.ForCommand(command)
	if target := agents.ClaudeResumeTarget(command, dir); target != "" {
		if other := b.claimed[target]; other != "" && other != label {
			return fmt.Sprintf("the folder's latest conversation is %s's, which it resumes", other)
		}
	}
	key := a.Name + "\x00" + filepath.Clean(dir)
	if b.continued == nil {
		b.continued = map[string]string{}
	}
	other, taken := b.continued[key]
	if !taken {
		b.continued[key] = label
		return ""
	}
	why := fmt.Sprintf("its conversation could not be told apart from %s's", other)
	if len(a.ResumeID) > 0 && runtime.GOOS != "darwin" {
		why += "; install hv's hooks (`hv hooks install`) so each pane resumes its own"
	}
	return why
}
