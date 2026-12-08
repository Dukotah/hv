//go:build !windows

package session

// The environment guard, which needs a real inherited descriptor and so needs
// a platform with dup(2).

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// TestAHandoffPreparedInAnotherProcessIsRefused.
//
// A handoff names its descriptors by NUMBER, and a number only means anything
// inside the image that cleared its close-on-exec flag. If the variable leaked
// — into an agent's environment, and from there into a `hv daemon` started
// inside a pane — adopting it would attach "panes" to whatever fds 7 and 8
// happen to be in that process. The pid guard is what makes that impossible,
// and it is the reason the handoff carries a pid at all: execve keeps the pid,
// so an honest handoff always matches.
func TestAHandoffPreparedInAnotherProcessIsRefused(t *testing.T) {
	foreign := os.Getpid() + 100000
	blob, err := EncodeHandoff(&Handoff{PID: foreign})
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.CreateTemp(t.TempDir(), "handoff")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if _, err := f.Write(blob); err != nil {
		t.Fatal(err)
	}
	fd, err := syscall.Dup(int(f.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(HandoffFDEnv, strconv.Itoa(fd))
	t.Setenv(HandoffPIDEnv, strconv.Itoa(foreign))

	_, err = handoffFromEnv()
	if !errors.Is(err, ErrHandoffForeign) {
		t.Fatalf("handoffFromEnv = %v, want ErrHandoffForeign", err)
	}
	// And the variables are gone, whatever happened: an agent must never
	// inherit them.
	if _, ok := os.LookupEnv(HandoffFDEnv); ok {
		t.Error("the handoff descriptor variable survived; every pane would inherit it")
	}
	if _, ok := os.LookupEnv(HandoffPIDEnv); ok {
		t.Error("the handoff pid variable survived")
	}
}

// TestNoHandoffIsNotAnError: the ordinary start of `hv daemon` passes no
// handoff, and that must be silent rather than a failure the caller logs.
func TestNoHandoffIsNotAnError(t *testing.T) {
	t.Setenv(HandoffFDEnv, "")
	if _, err := handoffFromEnv(); !errors.Is(err, ErrNoHandoff) {
		t.Fatalf("handoffFromEnv with no handoff = %v, want ErrNoHandoff", err)
	}
}

// An agent must never inherit the handoff descriptor.
//
// The handoff travels in an environment variable naming an fd whose
// close-on-exec was cleared for the instant of the daemon's own exec. If that
// variable survived into a pane, every agent in the daemon would carry it, pass
// it to everything it spawned, and a `hv daemon` started from inside one would
// try to adopt descriptors it does not have — claiming panes whose fd numbers
// name whatever that process happens to have open. The pid guard turns that
// into a refusal rather than a disaster, but a guard is the second line: the
// variable has no business being there in the first place.
func TestAPanesChildDoesNotInheritTheHandoffDescriptor(t *testing.T) {
	t.Setenv(HandoffFDEnv, "9")
	t.Setenv(HandoffPIDEnv, strconv.Itoa(os.Getpid()))

	m := newPTYMux(t)
	info, err := m.Create(context.Background(), CreateSpec{
		Name: "work", Cols: 80, Rows: 24,
		// Printed with brackets so an empty value is visible as an empty value
		// rather than as a line that failed to appear.
		First: &PaneSpec{Command: []string{"/bin/sh", "-c",
			`printf 'FD=[%s] PID=[%s]\n' "$HV_HANDOFF_FD" "$HV_HANDOFF_PID"; sleep 60`}},
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	p := info.Panes[0].ID
	waitFor(t, "the pane to report its environment", func() bool {
		return strings.Contains(paneGrid(t, m, info.ID, p), "FD=[")
	})
	if got := paneGrid(t, m, info.ID, p); !strings.Contains(got, "FD=[] PID=[]") {
		t.Fatalf("a pane inherited the handoff environment:\n%s", got)
	}
}

// A refused handoff still leaves a daemon that works.
//
// cmd/hv logs the error and carries on serving, which is only the right answer
// if this layer agrees: a Manager returned alongside an error must be a usable
// one. The alternative is a daemon that exits because it could not adopt, which
// strands the panes with no owner at all — strictly worse than starting clean.
func TestARefusedHandoffStillReturnsAWorkingManager(t *testing.T) {
	// A handoff from a newer build: refused outright by design.
	blob, err := json.Marshal(map[string]any{"v": HandoffVersion + 1, "pid": os.Getpid()})
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.CreateTemp(t.TempDir(), "handoff")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if _, err := f.Write(blob); err != nil {
		t.Fatal(err)
	}
	fd, err := syscall.Dup(int(f.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(HandoffFDEnv, strconv.Itoa(fd))
	t.Setenv(HandoffPIDEnv, strconv.Itoa(os.Getpid()))

	m, rep, err := NewDaemonManager()
	if err == nil {
		t.Fatal("a handoff from a newer build was accepted")
	}
	if rep.Adopted {
		t.Fatalf("report claims an adoption that was refused: %+v", rep)
	}
	if m == nil {
		t.Fatal("no Manager was returned, so the daemon has nothing to serve with")
	}
	t.Cleanup(func() { _ = m.Close() })

	ctx := context.Background()
	if _, err := m.List(ctx); err != nil {
		t.Fatalf("the returned Manager cannot even list: %v", err)
	}
	if _, err := m.Create(ctx, CreateSpec{
		Name: "fresh", Cols: 80, Rows: 24,
		First: &PaneSpec{Command: []string{"/bin/sh", "-c", "sleep 60"}},
	}); err != nil {
		t.Fatalf("the returned Manager cannot start a session, so the daemon came back useless: %v", err)
	}
	infos, err := m.List(ctx)
	if err != nil || len(infos) != 1 {
		t.Fatalf("List = %v, %v; want the one fresh session", infos, err)
	}
	for _, in := range infos {
		_ = m.Kill(ctx, in.ID)
	}
}
