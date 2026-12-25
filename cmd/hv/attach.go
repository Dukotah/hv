package main

// attachTo is the whole product in one function: it opens hv's Console on a
// session the DAEMON owns, so the panes on screen are not this process's
// children and do not die with it.
//
// The Console is given a remote.Manager, which satisfies the same
// session.Manager interface the in-process Mux does. That is the design choice
// that matters here — the renderer in internal/ui does not know or care
// whether the grid it is painting lives in this process or behind a socket, so
// there is one renderer with one set of bugs rather than a local one and a
// remote one that drift.

import (
	"fmt"
	"log/slog"
	"os"

	"github.com/charmbracelet/x/term"

	"github.com/Dukotah/hv/internal/actions"
	"github.com/Dukotah/hv/internal/daemon"
	"github.com/Dukotah/hv/internal/remote"
	"github.com/Dukotah/hv/internal/session"
	"github.com/Dukotah/hv/internal/ui"
)

// consoleLogger is where a Console's remote manager logs: the daemon's log file,
// never stderr. Stderr is the alt screen the Console is drawing on, and a stray
// log line there corrupts the frame. logPath is "" when there is no file and
// the log is discarded; done closes the file.
func consoleLogger() (logger *slog.Logger, logPath string, done func()) {
	logPath, logFile, err := daemonLog()
	if err != nil {
		return slog.New(slog.DiscardHandler), "", func() {}
	}
	logger = slog.New(slog.NewTextHandler(logFile, &slog.HandlerOptions{Level: slog.LevelInfo})).
		With("client", clientName())
	return logger, logPath, func() { _ = logFile.Close() }
}

func attachTo(c *daemon.Client, id string) int {
	logger, logPath, closeLog := consoleLogger()
	defer closeLog()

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
		Usage:        readUsage,
		Runner:       actions.NewCLIRunner(),
		Manager:      mgr,
		Client:       clientName(),
		Session:      session.ID(id),
		Notice:       staleDaemonNotice,
		Logger:       logger,

		StartOverseer: consoleOverseer(c),
	})
	// The client is closed after the Console, not before: a Manager still
	// draining its event pump needs the connection.
	closeErr := c.Close()

	if runErr != nil {
		fmt.Fprintf(os.Stderr, "hv: %v\n", runErr)
		if logPath != "" {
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
	if id == "" {
		fmt.Fprintln(os.Stderr, "hv: left the Console; every agent keeps running (`hv ls`)")
		return 0
	}
	fmt.Fprintf(os.Stderr, "hv: detached from %s; it keeps running (`hv ls`)\n", id)
	return 0
}

// attachTarget is what `hv attach [want]` opens: a session id, or "" for the
// Console's agent list. With no name and several sessions, a person at a
// terminal gets the list to pick from — refusing and printing it made them
// retype a name hv had just shown them. Without a terminal (a script, a pipe)
// there is nobody to pick, so it stays an error and runAttach prints the list.
func attachTarget(list []daemon.SessionInfo, want string, tty bool) (string, error) {
	if want == "" && len(list) > 1 && tty {
		return "", nil
	}
	return pickSession(list, want)
}

// interactive reports whether stdin and stdout are both a terminal, which is
// what the Console needs to run.
func interactive() bool {
	return term.IsTerminal(os.Stdin.Fd()) && term.IsTerminal(os.Stdout.Fd())
}
