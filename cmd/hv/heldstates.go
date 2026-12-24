package main

import (
	"context"

	"github.com/Dukotah/hv/internal/agentapi"
	"github.com/Dukotah/hv/internal/daemon"
	"github.com/Dukotah/hv/internal/fleet"
)

// watchAgents keeps the session targets for notifications and the overseer
// separate from the per-pane clocks.
func watchAgents(ctx context.Context, api *agentapi.API) ([]agentapi.Agent, []daemon.PaneStateReading, error) {
	agents, splits, err := api.ListWithSplits(ctx)
	if err != nil {
		return nil, nil, err
	}
	return agents, paneReadings(append(agents, splits...)), nil
}

// paneReadings turns the notifier's reading of the daemon's agents into what
// the daemon remembers between Consoles: when each pane entered its state
// (daemon.Server.RecordPaneStates). The notifier reads every agent every
// notifyEvery whether or not a Console is open, so the daemon sees every
// transition a Console would have, and a Console opened later is told how
// long each agent has really been waiting.
//
// This includes splits in daemon-owned sessions. An exited pane is left out:
// its time is ExitedAt, which the daemon already sends.
func paneReadings(agents []agentapi.Agent) []daemon.PaneStateReading {
	out := make([]daemon.PaneStateReading, 0, len(agents))
	for _, a := range agents {
		if a.Exited || a.PaneID == "" {
			continue
		}
		out = append(out, daemon.PaneStateReading{
			SessionID: a.ID,
			PaneID:    a.PaneID,
			State:     fleet.State(a.State),
			At:        a.LastChange, // a hook's event time; zero for a screen reading
		})
	}
	return out
}
