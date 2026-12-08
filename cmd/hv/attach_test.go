package main

import (
	"testing"

	"github.com/Dukotah/hv/internal/daemon"
)

// Symptom: `hv attach` with several agents running refused and printed the
// list, so the user had to retype a name hv had just shown them. At a
// terminal it opens the Console, which is the picker; a script still gets the
// error (and runAttach prints the list), because there is nobody to pick.
func TestAttachWithNoNameAndSeveralSessionsOpensTheConsoleAtATerminal(t *testing.T) {
	two := []daemon.SessionInfo{{ID: "s1", Name: "api"}, {ID: "s2", Name: "web"}}
	one := two[:1]

	for _, tc := range []struct {
		name    string
		list    []daemon.SessionInfo
		want    string
		tty     bool
		id      string
		wantErr bool
	}{
		{"several, terminal: the Console", two, "", true, "", false},
		{"several, script: refuse", two, "", false, "", true},
		{"one, terminal: that one", one, "", true, "s1", false},
		{"one, script: that one", one, "", false, "s1", false},
		{"named, terminal: that one", two, "web", true, "s2", false},
		{"named, script: that one", two, "web", false, "s2", false},
		{"none, terminal: refuse", nil, "", true, "", true},
		{"unknown name, terminal: refuse", two, "zzz", true, "", true},
	} {
		id, err := attachTarget(tc.list, tc.want, tc.tty)
		if (err != nil) != tc.wantErr || id != tc.id {
			t.Errorf("%s: got id %q err %v", tc.name, id, err)
		}
	}
}
