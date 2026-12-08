package main

import (
	"testing"

	"github.com/Dukotah/hv/internal/daemon"
)

func TestSessionStatusColumn(t *testing.T) {
	pane := func(exited bool, code int, err string) daemon.SessionInfo {
		return daemon.SessionInfo{Panes: []daemon.PaneInfo{{ID: "p", Exited: exited, ExitCode: code, ExitErr: err}}}
	}
	for _, tc := range []struct {
		in   daemon.SessionInfo
		want string
	}{
		{daemon.SessionInfo{}, "no pane"},
		{pane(false, -1, ""), "running"},
		{pane(true, 0, ""), "finished: exit 0"},
		{pane(true, 1, "exit status 1"), "failed: exit 1"},
		{pane(true, -1, "signal: killed"), "failed: signal: killed"},
		{pane(true, -1, ""), "exited: status unknown"},
	} {
		if got := sessionStatus(tc.in); got != tc.want {
			t.Errorf("sessionStatus(%+v) = %q, want %q", tc.in.Panes, got, tc.want)
		}
	}
}
