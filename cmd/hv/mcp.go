package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/Dukotah/hv/internal/agentapi"
	"github.com/Dukotah/hv/internal/buildinfo"
	"github.com/Dukotah/hv/internal/daemon"
	"github.com/Dukotah/hv/internal/mcp"
	"github.com/Dukotah/hv/internal/worktree"
)

// runMCP implements `hv mcp`: an MCP server on stdin/stdout, for an AI agent to
// drive hv's agents. Register it with:
//
//	claude mcp add hv -- hv mcp
//
// stdout carries protocol messages only; every diagnostic goes to stderr.
func runMCP(args []string) int {
	fs := newFlagSet("mcp")
	asOverseer := fs.Bool("overseer", false, "keep to the overseer's mode (`hv overseer` sets this)")
	if code, done := parseFlags(fs, args); done {
		return code
	}
	srv := &mcp.Server{
		Open:    mcpOpener,
		Chats:   mcpChats,
		Version: daemonClientVersion(),
		Log:     os.Stderr,
	}
	if *asOverseer {
		srv.Guard = overseerGuard
		srv.Started = recordStarted
		srv.WorktreeBy = worktree.ByOverseer
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := srv.Serve(ctx, os.Stdin, os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "hv mcp: %v\n", err)
		return exitError
	}
	return exitOK
}

// mcpOpener dials the daemon for one tool call. Only start_agent may start a
// daemon; every other tool answers "not running" instead, the rule `hv ls`
// keeps.
func mcpOpener(ctx context.Context, start bool) (*agentapi.API, func(), error) {
	var (
		c   *daemon.Client
		err error
	)
	if start {
		c, err = ensureDaemon(ctx)
	} else {
		c, err = dialDaemon(ctx)
	}
	if err != nil {
		return nil, func() {}, err
	}
	return newAPI(c), func() { _ = c.Close() }, nil
}

// daemonClientVersion is what serverInfo.version reports: the same build
// identity `hv version` prints.
func daemonClientVersion() string { return buildinfo.String() }
