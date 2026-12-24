package main

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/Dukotah/hv/internal/agentapi"
	"github.com/Dukotah/hv/internal/config"
	"github.com/Dukotah/hv/internal/daemon"
	"github.com/Dukotah/hv/internal/notify"
	"github.com/Dukotah/hv/internal/overseer"
)

// Who notifies.
//
// The point of a notification is to reach someone who is NOT looking at hv,
// and the one hv process that is always running is the daemon — so the daemon
// watches the agents it runs and sends the desktop notification. It reads
// them exactly as `hv status` does (a client of itself, through agentapi),
// which is the same reading the Console's rows get for those agents.
//
// While a Console is open it notifies instead, and the daemon stays quiet: the
// Console knows which agent is in front of the user (that one never notifies),
// can ring the terminal bell, and also sees agents the daemon does not run.
// The Console says so in its handshake (HelloRequest.Notifies). Against an
// older daemon the field is ignored and the Console alone notifies, as an
// older hv did not at all; an older Console never says it, so a new daemon
// notifies for it, without knowing the foreground agent.
//
// What this costs: the daemon reads every agent's screen once per
// notifyEvery, and a closed Console's foreground agent is unknown (none
// is, which is true: nobody is looking).

const notifyEvery = 2 * time.Second

// runDaemonNotifier is the daemon's watcher, until ctx ends.
func runDaemonNotifier(ctx context.Context, srv *daemon.Server, ep daemon.Endpoint, log *slog.Logger) {
	var (
		c         *daemon.Client
		mem       notify.Memory
		warnedCfg bool
		cfg       config.Config
		nudge     nudger
		health    = &notify.Health{Path: notify.StatusPath(), Log: log, By: "daemon"}
	)
	defer func() {
		if c != nil {
			_ = c.Close()
		}
	}()
	tick := time.NewTicker(notifyEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		// Re-read each time: the `,` settings screen changes the file while
		// the daemon runs, and a daemon outlives every Console.
		if fresh, err := config.LoadFile(); err == nil {
			cfg = fresh
		}
		mode, ok := cfg.NotifyMode()
		if !ok && !warnedCfg {
			warnedCfg = true
			log.Warn("hv daemon: notify is not one of off, bell, desktop, both; using the default", "default", config.DefaultNotify)
		}

		if c == nil {
			dctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			var err error
			c, err = daemon.Dial(dctx, daemon.ClientOptions{Endpoint: ep, Name: "hv-daemon/notifier"})
			cancel()
			if err != nil {
				c = nil
				continue
			}
		}
		api := &agentapi.API{Conn: c, Registry: loadRegistry(), Hooks: hookReports}
		lctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		started := time.Now()
		agents, readings, err := watchAgents(lctx, api)
		cancel()
		if err != nil {
			_ = c.Close()
			c = nil
			continue
		}
		srv.RecordPaneStates(readings, time.Now()) // heldstates.go

		nctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		nudge.step(nctx, agents, started, time.Now(), overseerMode(), func(ctx context.Context, ref, text string) error {
			_, err := api.Send(ctx, ref, text, agentapi.SendOptions{})
			return err
		})
		cancel()

		var ns []notify.Notification
		mem, ns = notify.Decide(mem, agentObservations(agents), time.Now(),
			notify.Policy{Finished: cfg.NotifiesFinished(), PollStartedAt: started})
		// Decide runs whatever the mode, so turning notifications on later
		// does not announce everything that was already waiting.
		if len(ns) == 0 || !wantsDesktop(mode) || srv.NotifyingClient() {
			continue
		}
		go deliver(ctx, ns, notify.Send, health)
	}
}

// deliver sends ns in order and records each result in h, which logs the
// first failure at warning level and leaves it where `hv config` reads it.
// With no notifier on the machine at all, the rest are not tried.
func deliver(ctx context.Context, ns []notify.Notification, send func(context.Context, notify.Notification) error, h *notify.Health) {
	for _, n := range ns {
		err := send(ctx, n)
		h.Record(err)
		if errors.Is(err, notify.ErrUnavailable) {
			return
		}
	}
}

func wantsDesktop(mode string) bool { return mode == config.NotifyDesktop || mode == config.NotifyBoth }

// agentObservations maps the agent API's reading onto notify's.
func agentObservations(agents []agentapi.Agent) []notify.Observation {
	out := make([]notify.Observation, 0, len(agents))
	for _, a := range agents {
		out = append(out, notify.Observation{ID: a.ID, Name: a.Name, Why: a.Why, Status: agentStatus(a), CompletedPromptAt: a.CompletedPromptAt})
	}
	return out
}

func agentStatus(a agentapi.Agent) notify.Status {
	if overseer.Is(a.Command) && a.Bucket == agentapi.BucketFinished {
		return notify.StatusOther // it ends a turn each time it is told something
	}
	switch a.Bucket {
	case agentapi.BucketWaiting:
		return notify.StatusWaiting
	case agentapi.BucketFinished, agentapi.BucketExited:
		return notify.StatusFinished
	case agentapi.BucketWorking:
		return notify.StatusOther
	}
	return notify.StatusUnknown
}
