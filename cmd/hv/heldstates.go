package main

import (
	"context"

	"github.com/Dukotah/hv/internal/agentapi"
	"github.com/Dukotah/hv/internal/daemon"
	"github.com/Dukotah/hv/internal/fleet"
)

// watchAgents keeps the session targets for notifications and the overseer
// separate from the per-pane clocks.
func watchAgents(ctx context.Context, api *agentapi.API) ([]agentapi.Agent, []daemon.PaneStateReading, []fleet.Session, error) {
	// Capture the same hook snapshot the API uses for owned panes. A second
	// scan here could disagree with the first if a hook fires between them.
	var hooks []fleet.Session
	copyAPI := *api
	if api.Hooks != nil {
		copyAPI.Hooks = func(ctx context.Context) []fleet.Session {
			hooks = api.Hooks(ctx)
			return hooks
		}
	}
	agents, splits, err := copyAPI.ListWithSplits(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	all := append(agents, splits...)
	// Do not turn an owned pane into a second agent just because its hook
	// can name it differently. Match on PID, the same join the API uses.
	// Include splits here even though they are not notification targets.
	owned := make(map[int]bool, len(all))
	for _, a := range all {
		if a.PID > 0 && !a.Exited {
			owned[a.PID] = true
		}
	}
	var external []fleet.Session
	for _, h := range hooks {
		if !owned[h.PID] {
			external = append(external, h)
		}
	}
	return agents, paneReadings(all), external, nil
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
