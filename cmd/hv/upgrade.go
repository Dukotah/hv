package main

// upgrade.go is `hv upgrade`: restart the daemon's code without restarting the
// agents running in it.
//
// It is a separate command from `hv kill-daemon` and must stay one. Both end
// the daemon process's current code; only one of them ends the user's work. A
// single command with a flag would make that distinction a typo away, and the
// cost of the typo is every running agent.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/Dukotah/hv/internal/daemon"
)

// upgradeRedialTimeout bounds how long `hv upgrade` waits for the new image.
//
// The gap is normally a few milliseconds: the old image's listener closes at
// the instant of the exec and the new one rebinds as it starts. The budget is
// generous anyway because the exec'd binary may be cold on disk, and a false
// "the daemon did not come back" would send a user looking for lost agents that
// are in fact fine.
const upgradeRedialTimeout = 20 * time.Second

// runDaemonUpgrade implements `hv upgrade`.
//
// The success criterion is not "the daemon answered again". It is that the
// daemon answered again WITH THE SAME PID and a later start time: an in-place
// exec keeps the pid, so an unchanged pid is the proof that the panes were
// carried rather than restarted, and a changed pid means something restarted
// the daemon the ordinary way and the agents are gone. The command reports
// which of those happened rather than printing "done" either way.
//
// On Windows there is no exec: the daemon hands its panes to a NEW process and
// says so (DaemonUpgradeResponse.NewProcess). There the rule flips — a new pid
// with a later start time that serves every session handed to it is success —
// and the rest of this reasoning (wait for the old connection to end before
// asking) holds unchanged, because the old daemon exits only after handing over.
//
// Which leaves the question of WHEN to ask, and it is the whole difficulty. The
// daemon answers the request before it acts, so for a few milliseconds after
// "accepted" the process still answering on that socket is the one that has not
// exec'd yet — same pid, same start time, which is indistinguishable from a
// refused upgrade if sampled once and believed. The connection this command
// already holds is the signal that settles it: every socket is close-on-exec,
// so it ends AT the exec and not before. Waiting for it first turns the pid and
// start-time comparison from a race into an assertion.
func runDaemonUpgrade(args []string) int {
	fs := newFlagSet("upgrade")
	reason := fs.String("reason", "", "recorded in the daemon's log")
	timeout := fs.Duration("timeout", upgradeRedialTimeout, "how long to wait for the new image")
	if code, done := parseNoArgs(fs, args); done {
		return code
	}

	ctx, cancel := context.WithTimeout(context.Background(), *timeout+10*time.Second)
	defer cancel()

	c, err := dialDaemon(ctx)
	if err != nil {
		if errors.Is(err, daemon.ErrNotRunning) {
			// Starting one here would be actively unhelpful: there is nothing
			// to upgrade, and a fresh daemon owns no panes.
			fmt.Fprintln(os.Stderr, "hv: no daemon is running, so there is nothing to upgrade")
			return 1
		}
		fmt.Fprintf(os.Stderr, "hv: %v\n", err)
		return 1
	}
	before := c.Hello()

	resp, err := c.Upgrade(ctx, *reason)
	if err != nil {
		_ = c.Close()
		var pe *daemon.Error
		if errors.As(err, &pe) && pe.Code == daemon.CodeUnimplemented {
			// The platform cannot do it. The message IS the answer; printing a
			// generic failure over it would hide the only useful sentence.
			fmt.Fprintf(os.Stderr, "hv: %s\n", pe.Message)
			return 3
		}
		fmt.Fprintf(os.Stderr, "hv: %v\n", err)
		return 1
	}
	if !resp.Accepted {
		fmt.Fprintln(os.Stderr, "hv: the daemon did not accept the upgrade")
		return 1
	}
	// resp.PID is the pid of the daemon being upgraded, and an in-place exec is
	// the one kind of restart that keeps it. Saying so here is not decoration:
	// printed as a bare pid next to the words "a new image", the same number
	// reads as a NEW process and invites the reader to conclude the daemon was
	// replaced and their agents with it.
	if resp.NewProcess {
		// Windows: no exec, so the pid WILL change, and saying so up front is
		// what keeps a new pid from reading as a lost daemon.
		fmt.Printf("handing %d session(s) to a new hv daemon process; pid %d hands over its panes and exits\n",
			resp.Sessions, resp.PID)
	} else {
		fmt.Printf("handing %d session(s) to a new image of hv, in daemon pid %d (which the exec keeps)\n",
			resp.Sessions, resp.PID)
	}

	// Wait for the image that accepted the request to go before judging who is
	// on the socket. See this function's doc comment.
	if err := waitForOldImageToGo(c, *timeout); err != nil {
		_ = c.Close()
		what := "never re-exec'd"
		if resp.NewProcess {
			what = "never handed over"
		}
		fmt.Fprintf(os.Stderr, "hv: the daemon accepted the upgrade but %s: %v\n", what, err)
		fmt.Fprintf(os.Stderr, "hv: pid %d is still serving your panes; its log says why it refused\n", before.PID)
		return 1
	}
	_ = c.Close()

	after, err := waitForUpgradedDaemon(ctx, *timeout, before, &resp)
	var (
		replaced *daemonReplacedError
		lost     *sessionsLostError
	)
	switch {
	case err == nil && resp.NewProcess:
		fmt.Printf("upgraded: pid %d handed its panes to pid %d, now running %s\n",
			before.PID, after.PID, versionOrUnknown(after.ServerVersion))
		fmt.Println("attached consoles were dropped by the restart and can reattach; the agents were not restarted")
		return 0
	case err == nil:
		fmt.Printf("upgraded in place: pid %d unchanged, now running %s\n", after.PID, versionOrUnknown(after.ServerVersion))
		fmt.Println("attached consoles were dropped by the restart and can reattach; the panes were not touched")
		return 0
	case errors.As(err, &lost):
		fmt.Printf("a new daemon is running (pid %d) but it has %d of the %d session(s) that were handed to it:\n",
			lost.pid, lost.have, lost.want)
		fmt.Println("the missing ones did not survive; its log says why")
		return 1
	case errors.As(err, &replaced):
		// Honest, and the distinction the whole lane is about.
		fmt.Printf("a daemon is listening again (pid %d) but it is not the one that was upgraded (was %d):\n", replaced.now, replaced.was)
		fmt.Println("the panes that process owned did not survive")
		return 1
	default:
		fmt.Fprintf(os.Stderr, "hv: the daemon did not come back: %v\n", err)
		fmt.Fprintln(os.Stderr, "hv: your panes may still be running; `hv ls` once it answers")
		return 1
	}
}

// sessionsLostError means a Windows successor took over but serves fewer
// sessions than were handed to it.
type sessionsLostError struct{ pid, have, want int }

func (e *sessionsLostError) Error() string {
	return fmt.Sprintf("daemon pid %d serves %d of %d session(s)", e.pid, e.have, e.want)
}

// daemonReplacedError means a daemon is listening again but it is a different
// process, so the upgraded one died and took its panes with it. It is a type
// rather than a sentinel because the two pids ARE the report.
type daemonReplacedError struct{ was, now int }

func (e *daemonReplacedError) Error() string {
	return fmt.Sprintf("daemon pid %d was replaced by pid %d", e.was, e.now)
}

// waitForOldImageToGo waits for the connection that requested the upgrade to
// end, which happens at the instant of the exec and not before.
//
// A connection that stays up is the signal that the upgrade did NOT happen: the
// daemon's Upgrade is contracted to abort the handoff and keep serving when it
// fails, so the socket outliving the budget means the panes are still running in
// the old image. That is a different sentence from "your agents are gone" and
// the user is owed the difference.
func waitForOldImageToGo(c *daemon.Client, budget time.Duration) error {
	select {
	case <-c.Done():
		return nil
	case <-time.After(budget):
		return fmt.Errorf("its control connection was still up after %s", budget)
	}
}

func versionOrUnknown(v string) string {
	if v == "" {
		return "an unversioned build"
	}
	return v
}

// waitForUpgradedDaemon polls until the NEW image answers, and distinguishes it
// from the two other things that can be on that socket.
//
// Connection-refused is the EXPECTED answer for the first few attempts: the old
// image's listener closes with the exec and the new one has to rebind. Treating
// it as failure on the first try would make a working upgrade look broken.
//
// A daemon with a different pid is not a slow answer but a different answer, and
// it is reported as the loss it is rather than waited out. One with the same pid
// and the same start time can only be the pre-exec image still winding down, so
// it is waited past rather than believed — the caller has already waited for
// that image's socket to close, so this is belt and braces against a dial that
// raced a kernel still holding the old listener.
//
// It depends on the daemon reporting StartedAt, which every build that has this
// verb does. A build that stopped doing so would make a successful upgrade
// unprovable here, so this would report a timeout rather than a success.
//
// When resp.NewProcess is set (Windows) the rules for the pid flip: the panes
// were handed to a NEW process, so a different pid with a later start time is
// the expected answer, and what proves the panes came with it is that it serves
// at least the sessions that were handed over. A new daemon with fewer is
// reported as the loss it is.
func waitForUpgradedDaemon(ctx context.Context, budget time.Duration, before daemon.HelloResponse, resp *daemon.DaemonUpgradeResponse) (daemon.HelloResponse, error) {
	newProcess := resp != nil && resp.NewProcess
	deadline := time.Now().Add(budget)
	var last error
	for attempt := 0; time.Now().Before(deadline); attempt++ {
		wait := time.Duration(25+attempt*25) * time.Millisecond
		if wait > 500*time.Millisecond {
			wait = 500 * time.Millisecond
		}
		select {
		case <-ctx.Done():
			return daemon.HelloResponse{}, ctx.Err()
		case <-time.After(wait):
		}
		c, err := dialDaemon(ctx)
		if err != nil {
			last = err
			continue
		}
		hello := c.Hello()
		if newProcess && hello.PID != before.PID && hello.StartedAt.After(before.StartedAt) {
			list, lerr := c.ListSessions(ctx)
			_ = c.Close()
			if lerr != nil {
				last = lerr
				continue
			}
			if len(list) < resp.Sessions {
				return hello, &sessionsLostError{pid: hello.PID, have: len(list), want: resp.Sessions}
			}
			return hello, nil
		}
		_ = c.Close()
		switch {
		case newProcess && hello.PID != before.PID:
			// A new pid that started BEFORE the request is not the successor.
			return hello, &daemonReplacedError{was: before.PID, now: hello.PID}
		case hello.PID != before.PID:
			return hello, &daemonReplacedError{was: before.PID, now: hello.PID}
		case hello.StartedAt.After(before.StartedAt):
			return hello, nil
		default:
			last = fmt.Errorf("pid %d is still the image that was asked to upgrade (start time %s)",
				hello.PID, hello.StartedAt.Format(time.RFC3339Nano))
		}
	}
	if last == nil {
		last = errors.New("timed out")
	}
	return daemon.HelloResponse{}, last
}
