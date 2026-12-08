package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/Dukotah/hv/internal/hv/agentapi"
	"github.com/Dukotah/hv/internal/hv/daemon"
	"github.com/Dukotah/hv/internal/hv/mcp"
)

// runMCP implements `hv mcp`: an MCP server on stdin/stdout, for an AI agent to
// drive hv's agents. Register it with:
//
//	claude mcp add hv -- hv mcp
//
// stdout carries protocol messages only; every diagnostic goes to stderr.
func runMCP(args []string) int {
	fs := newFlagSet("mcp")
	if code, done := parseFlags(fs, args); done {
		return code
	}
	srv := &mcp.Server{
		Open:    mcpOpener,
		Version: daemonClientVersion(),
		Log:     os.Stderr,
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

// daemonClientVersion is what serverInfo.version reports. hv has no version
// string of its own yet, so it reports the wire protocol it speaks.
func daemonClientVersion() string { return fmt.Sprintf("proto%d", daemon.ProtoVersion) }
