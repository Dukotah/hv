package ui

import (
	"testing"

	"github.com/Dukotah/hv/internal/worktree"
)

func TestWithBranch(t *testing.T) {
	w := &worktree.Worktree{Name: "api", Branch: "hv/api"}
	if got := withBranch("api", w, 40); got != "api (hv/api)" {
		t.Errorf("roomy = %q", got)
	}
	// The name is the row's identity: the branch goes first when room is short.
	if got := withBranch("api", w, 10); got != "api" {
		t.Errorf("narrow = %q", got)
	}
	if got := withBranch("api", nil, 40); got != "api" {
		t.Errorf("no worktree = %q", got)
	}
}
