package main

// attachTo is the whole product in one function: it opens hv's Console on a
// session the DAEMON owns, so the panes on screen are not this process's
// children and do not die with it.
//
// The Console is given a remote.Manager, which satisfies the same
// session.Manager interface the in-process Mux does. That is the design choice
// that matters here — the renderer in internal/hv/ui does not know or care
// whether the grid it is painting lives in this process or behind a socket, so
// there is one renderer with one set of bugs rather than a local one and a
// remote one that drift.

import (
	"fmt"
	"log/slog"
	"os"

	"github.com/Dukotah/hv/internal/hv/actions"
	"github.com/Dukotah/hv/internal/hv/daemon"
	"github.com/Dukotah/hv/internal/hv/remote"
	"github.com/Dukotah/hv/internal/hv/session"
	"github.com/Dukotah/hv/internal/hv/ui"
)

func attachTo(c *daemon.Client, id string) int {
	// The daemon's own log file, not stderr: stderr is the alt screen the
	// Console is drawing on, and a stray log line there corrupts the frame.
	logPath, logFile, err := daemonLog()
	if err != nil {
		logFile = nil
	}
	logger := slog.New(slog.DiscardHandler)
	if logFile != nil {
		defer logFile.Close()
		logger = slog.New(slog.NewTextHandler(logFile, &slog.HandlerOptions{Level: slog.LevelInfo})).
			With("client", clientName())
	}

	mgr := remote.New(c, remote.Options{Name: clientName(), Logger: logger})
	// Close detaches and gives this client's viewport back. It kills NOTHING:
	// quitting the console must leave the agents working, which is the entire
	// reason the daemon exists. Note the contrast with shutdownManager, which
	// does kill — because there the panes are this process's children.
	defer mgr.Close()

	srcs, _ := sources(mgr)
	cfg := loadConfig()
	runErr := ui.Run(ui.Options{
		ProjectRoots: cfg.Roots(),
		PaneCommand:  cfg.PaneCommand(),
		Sources:      srcs,
		Runner:       actions.NewCLIRunner(),
		Manager:      mgr,
		Client:       clientName(),
		Session:      session.ID(id),
		Notice:       staleDaemonNotice,
	})
	// The client is closed after the Console, not before: a Manager still
	// draining its event pump needs the connection.
	closeErr := c.Close()

	if runErr != nil {
		fmt.Fprintf(os.Stderr, "hv: %v\n", runErr)
		if logFile != nil {
			fmt.Fprintf(os.Stderr, "hv: daemon-side detail may be in %s\n", logPath)
		}
		return 1
	}
	if closeErr != nil {
		// The session is fine; this process just failed to hang up politely.
		fmt.Fprintf(os.Stderr, "hv: disconnect: %v\n", closeErr)
	}
	// Detaching is not stopping. Say so, or a user who just left the Console
	// will assume they killed their agents and go looking for them.
	fmt.Fprintf(os.Stderr, "hv: detached from %s; it keeps running (`hv ls`)\n", id)
	return 0
}
