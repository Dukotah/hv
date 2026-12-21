package ui

// restore.go — bringing back the agents hv lost.
//
// internal/roster explains why there is a list. This is the Console's half:
// say that agents were lost, name them, and put them back on one key.

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/Dukotah/hv/internal/roster"
)

// lostShown is the lost agents that are not running now. One the user already
// reopened by hand is not offered again.
func (m *model) lostShown() []roster.Entry {
	if len(m.lost) == 0 || !m.ownsPanes() {
		return nil
	}
	out := make([]roster.Entry, 0, len(m.lost))
	for _, e := range m.lost {
		if _, running := m.owned[e.Name]; !running {
			out = append(out, e)
		}
	}
	return out
}

// renderLost is the one-line offer under the header, or "".
func (m *model) renderLost(width int) string {
	lost := m.lostShown()
	if len(lost) == 0 {
		return ""
	}
	if m.restoring {
		return styBand.Render(padRight(truncate(fmt.Sprintf("▌ bringing back %d agent(s)...", len(lost)), width), width))
	}
	names := make([]string, 0, len(lost))
	for _, e := range lost {
		names = append(names, e.Name)
	}
	what := fmt.Sprintf("%d agents were", len(lost))
	if len(lost) == 1 {
		what = "1 agent was"
	}
	keys := " · R bring back · X forget "
	head := fmt.Sprintf("▌ %s running when hv last stopped: ", what)
	room := width - displayWidth(head) - displayWidth(keys)
	if room < 8 {
		return styBand.Render(padRight(truncate(fmt.Sprintf("▌ %s lost"+keys, what), width), width))
	}
	return styBand.Render(padRight(head+truncate(strings.Join(names, ", "), room)+keys, width))
}

// restoredMsg reports a finished restore.
type restoredMsg struct {
	back, failed int
	skipped      []string
	background   []string
	firstErr     error
}

func (r restoredMsg) summary() string {
	parts := append([]string(nil), r.background...)
	if r.back > 0 || len(parts) == 0 {
		parts = append(parts, fmt.Sprintf("brought back %d agent(s)", r.back))
	}
	if len(r.skipped) > 0 {
		parts = append(parts, "skipped "+strings.Join(r.skipped, ", ")+" (folder is gone)")
	}
	if r.failed > 0 {
		parts = append(parts, fmt.Sprintf("%d failed: %v", r.failed, r.firstErr))
	}
	return strings.Join(parts, " · ")
}

// restoreCmd starts every lost agent again, each in its own directory.
func (m *model) restoreCmd() tea.Cmd {
	lost := m.lostShown()
	if len(lost) == 0 || m.restoring || !m.ownsPanes() {
		return nil
	}
	m.restoring = true
	mgr := m.panes.mgr
	cols, rows := m.panes.drawSize(m.width, m.height)
	return func() (msg tea.Msg) {
		defer func() {
			if r := recover(); r != nil {
				msg = restoredMsg{failed: len(lost), firstErr: fmt.Errorf("restore unavailable: %v", r)}
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), time.Duration(len(lost)+1)*newSessionTimeout)
		defer cancel()
		var out restoredMsg
		var batch roster.RestoreBatch
		for _, e := range lost {
			if st, err := os.Stat(e.Dir); err != nil || !st.IsDir() {
				out.skipped = append(out.skipped, e.Name)
				continue
			}
			_, notice, err := batch.Bring(ctx, e, &mgrStarter{mgr: mgr, e: e, cols: cols, rows: rows})
			if notice != "" {
				out.background = append(out.background, notice)
				continue
			}
			if err != nil {
				out.failed++
				if out.firstErr == nil {
					out.firstErr = err
				}
				continue
			}
			out.back++
		}
		return out
	}
}
