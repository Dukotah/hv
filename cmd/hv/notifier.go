package main

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/Dukotah/hv/internal/agentapi"
	"github.com/Dukotah/hv/internal/aside"
	"github.com/Dukotah/hv/internal/config"
	"github.com/Dukotah/hv/internal/daemon"
	"github.com/Dukotah/hv/internal/fleet"
	"github.com/Dukotah/hv/internal/notify"
	"github.com/Dukotah/hv/internal/overseer"
	"github.com/Dukotah/hv/internal/rank"
	"github.com/Dukotah/hv/internal/respond"
)

// Who notifies.
//
// The point of a notification is to reach someone who is NOT looking at hv,
// and the one hv process that is always running is the daemon — so the daemon
// watches the agents it runs and live external hook reports, and sends the
// desktop notification. It reads
// them exactly as `hv status` does (a client of itself, through agentapi),
// which is the same reading the Console's rows get for those agents.
//
// While a Console is open it notifies instead, and the daemon stays quiet: the
// Console knows which agent is in front of the user (that one never notifies),
// can ring the terminal bell, and also sees agents without a hook report.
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
		queue     = &respond.Queue{}
		queueLog  queueLogger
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
		api := &agentapi.API{Conn: c, Registry: loadRegistry(), Hooks: hookReports, Queue: queue}
		lctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		started := time.Now()
		agents, readings, external, err := watchAgents(lctx, api)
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

		// Messages `hv send -queue` holds: one to each agent now at rest.
		qctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		for _, ev := range api.DeliverQueued(qctx, agents, started) {
			queueLog.record(log, ev)
		}
		cancel()

		obs := agentObservations(agents)
		holdAside(obs, agents, aside.Path(), time.Now(), log)
		obs = append(obs, externalObservations(external)...)
		var ns []notify.Notification
		mem, ns = notificationStep(mem, obs, time.Now(),
			notify.Policy{Finished: cfg.NotifiesFinished(), PollStartedAt: started}, mode, srv.NotifyingClient())
		if len(ns) == 0 {
			continue
		}
		go deliver(ctx, ns, notify.Send, health)
	}
}

// notificationStep consumes every transition even while notifications are off
// or a Console is doing the notifying, so closing the Console cannot replay it.
func notificationStep(mem notify.Memory, obs []notify.Observation, now time.Time, policy notify.Policy, mode string, console bool) (notify.Memory, []notify.Notification) {
	mem, ns := notify.Decide(mem, obs, now, policy)
	if !wantsDesktop(mode) || console {
		return mem, nil
	}
	return mem, ns
}

// externalObservations maps the hook-only fleet rows into notification input.
// They are not session-addressable agent API targets.
func externalObservations(sessions []fleet.Session) []notify.Observation {
	out := make([]notify.Observation, 0, len(sessions))
	for _, s := range sessions {
		status := notify.StatusUnknown
		switch rank.BucketFor(s.State) {
		case rank.BucketBlocked:
			status = notify.StatusWaiting
		case rank.BucketDone:
			status = notify.StatusFinished
		case rank.BucketWorking:
			status = notify.StatusOther
		}
		name := s.Name
		if name == "" {
			name = s.CWD
			if i := strings.LastIndexAny(name, `/\`); i >= 0 && i+1 < len(name) {
				name = name[i+1:]
			}
		}
		out = append(out, notify.Observation{ID: s.ID, Name: name, Why: s.StateReason, Status: status, CompletedPromptAt: s.CompletedPromptAt})
	}
	return out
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

// queueLogger logs what the watcher's queue pass did. A delivery error that
// repeats every pass (a message the paste gate refuses while it waits) is
// logged once until it changes, not every two seconds.
type queueLogger struct{ lastErr map[string]string }

func (q *queueLogger) record(log *slog.Logger, ev agentapi.QueueEvent) {
	if ev.Delivered != nil {
		log.Info("hv daemon: delivered a queued message", "agent", ev.Agent, "queue", ev.Key, "message", ev.Delivered.ID)
	}
	if ev.Abandoned != nil {
		log.Warn("hv daemon: wrote off a queued message a stopped hv was delivering; it is not resent", "agent", ev.Agent, "queue", ev.Key, "message", ev.Abandoned.ID)
	}
	for _, it := range ev.Dropped {
		log.Warn("hv daemon: a queued message can no longer be delivered", "agent", ev.Agent, "queue", ev.Key, "message", it.ID)
	}
	if q.lastErr == nil {
		q.lastErr = map[string]string{}
	}
	if ev.Err == nil {
		delete(q.lastErr, ev.Key)
		return
	}
	if msg := ev.Err.Error(); q.lastErr[ev.Key] != msg {
		q.lastErr[ev.Key] = msg
		log.Warn("hv daemon: queued message not delivered", "agent", ev.Agent, "queue", ev.Key, "err", msg)
	}
}

// holdAside keeps the daemon quiet about agents set aside (`m`/`z` in the
// Console, `hv ack`/`hv snooze`): their observations become StatusOther, so a
// snoozed agent does not notify, and one whose snooze runs out while it is
// still waiting does, as a transition into waiting. Marks that no longer hold
// for an agent the daemon reads are dropped from the file, so an agent that
// went from waiting to working and back while no Console was open is not
// still hidden by the old mark. Marks for agents hv does not run are left to
// the Console.
func holdAside(obs []notify.Observation, agents []agentapi.Agent, path string, now time.Time, log *slog.Logger) {
	marks, err := aside.Load(path)
	if err != nil || len(marks) == 0 {
		return
	}
	ended := asideObservations(obs, agents, marks, now)
	changed := marks.Forget(ended...)
	if marks.DropExpired(now) {
		changed = true
	}
	if changed {
		if err := aside.Save(path, marks, now); err != nil && log != nil {
			log.Warn("hv daemon: could not save the agents set aside", "err", err)
		}
	}
}

// asideObservations applies marks to obs, which is agentObservations(agents)
// index for index, and returns the ids of the marks that no longer hold. A
// mark applies to the agent in the hv session it names, and only while that
// session still runs the process the mark was set on: an agent restarted in
// the same session is a new agent.
func asideObservations(obs []notify.Observation, agents []agentapi.Agent, marks aside.Marks, now time.Time) []string {
	var ended []string
	for _, a := range marks {
		if a.Session == "" {
			continue
		}
		for i, ag := range agents {
			if ag.ID != a.Session {
				continue
			}
			if a.PID > 0 && ag.PID > 0 && ag.PID != a.PID {
				ended = append(ended, a.ID)
				break
			}
			if a.Holds(asideSession(a.ID, ag.State, ag.LastChange), now) {
				obs[i].Status = notify.StatusOther
			} else {
				ended = append(ended, a.ID)
			}
			break
		}
	}
	return ended
}
