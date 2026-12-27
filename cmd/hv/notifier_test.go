package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/agentapi"
	"github.com/Dukotah/hv/internal/config"
	"github.com/Dukotah/hv/internal/fleet"
	"github.com/Dukotah/hv/internal/hook"
	"github.com/Dukotah/hv/internal/notify"
)

func TestAgentStatusForNotifications(t *testing.T) {
	for b, want := range map[string]notify.Status{
		agentapi.BucketWaiting:  notify.StatusWaiting,
		agentapi.BucketFinished: notify.StatusFinished,
		agentapi.BucketExited:   notify.StatusFinished,
		agentapi.BucketWorking:  notify.StatusOther,
		agentapi.BucketUnknown:  notify.StatusUnknown,
	} {
		if got := agentStatus(agentapi.Agent{Bucket: b}); got != want {
			t.Errorf("%s -> %v, want %v", b, got, want)
		}
	}
	if !wantsDesktop(config.NotifyBoth) || !wantsDesktop(config.NotifyDesktop) || wantsDesktop(config.NotifyBell) || wantsDesktop(config.NotifyOff) {
		t.Fatal("wantsDesktop")
	}
}

// failingSender is a desktop notifier that always fails: no test ever puts a
// toast on the desktop of whoever runs it.
func failingSender(calls *int) func(context.Context, notify.Notification) error {
	return func(context.Context, notify.Notification) error {
		*calls++
		return errors.New("notify: powershell.exe: exit status 1: toast refused")
	}
}

// TestDaemonDeliveryLogsAFailureOnce: the daemon's sends, every two seconds,
// log a broken notifier at warning level once, and `hv config` then says so.
func TestDaemonDeliveryLogsAFailureOnce(t *testing.T) {
	var buf bytes.Buffer
	path := filepath.Join(t.TempDir(), "notify-failed.json")
	h := &notify.Health{Path: path, By: "daemon",
		Log: slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))}
	ns := []notify.Notification{{ID: "a", Status: notify.StatusWaiting}, {ID: "b", Status: notify.StatusFinished}}

	calls := 0
	for range 3 {
		deliver(context.Background(), ns, failingSender(&calls), h)
	}
	if calls != 6 {
		t.Fatalf("sender called %d times, want 6", calls)
	}
	if n := strings.Count(buf.String(), "level=WARN"); n != 1 {
		t.Fatalf("%d warnings for six failed sends, want 1:\n%s", n, buf.String())
	}

	cfg := config.Config{Notify: config.NotifyDesktop}
	got := notifySummary(cfg, path)
	if !strings.HasPrefix(got, "desktop — last send failed: notify: powershell.exe: exit status 1: toast refused (") ||
		!strings.HasSuffix(got, ", sent by the daemon)") {
		t.Fatalf("hv config line = %q", got)
	}
	if got := notifySummary(config.Config{Notify: config.NotifyBell}, path); got != "bell" {
		t.Fatalf("with desktop notifications off, hv config line = %q", got)
	}

	deliver(context.Background(), ns, func(context.Context, notify.Notification) error { return nil }, h)
	if got := notifySummary(cfg, path); got != "desktop" {
		t.Fatalf("after a success, hv config line = %q", got)
	}
}

// TestDaemonDeliveryStopsWithNoNotifier: with no notifier at all, the rest of
// a batch is not tried.
func TestDaemonDeliveryStopsWithNoNotifier(t *testing.T) {
	calls := 0
	deliver(context.Background(), []notify.Notification{{ID: "a"}, {ID: "b"}},
		func(context.Context, notify.Notification) error { calls++; return notify.ErrUnavailable }, &notify.Health{})
	if calls != 1 {
		t.Fatalf("sender called %d times, want 1", calls)
	}
}

func TestNotifyStatusPathPerInstance(t *testing.T) {
	t.Setenv("HV_INSTANCE", "fix34")
	if p := notify.StatusPath(); filepath.Base(p) != "notify-failed-fix34.json" {
		t.Fatalf("StatusPath() = %s", p)
	}
}

// TestDaemonNotifiesExternalHook is the daemon's poll path with a fake
// connection and hook state directory. No real process, daemon or notifier
// is needed; the returned notifications are what the real loop delivers.
func TestDaemonNotifiesExternalHook(t *testing.T) {
	now := time.Now()
	store := &hook.Store{Dir: t.TempDir()}
	source := &hook.Source{Dir: store.Dir, Now: func() time.Time { return now }, Alive: func(hook.Entry) bool { return true }}
	api := &agentapi.API{Conn: splitConn{}, Hooks: func(ctx context.Context) []fleet.Session {
		sessions, err := source.Scan(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return sessions
	}}
	write := func(id string, pid int, state fleet.State) {
		t.Helper()
		if err := store.Write(hook.Entry{SessionID: id, PID: pid, CWD: "/tmp/example", Harness: hook.HarnessClaudeCode,
			State: state, Reason: "fake hook event", At: now}); err != nil {
			t.Fatal(err)
		}
	}
	var mem notify.Memory
	poll := func(console bool) []notify.Notification {
		t.Helper()
		agents, readings, external, err := watchAgents(context.Background(), api)
		if err != nil {
			t.Fatal(err)
		}
		if len(agents) != 1 || len(readings) != 2 {
			t.Fatalf("external sessions must not become API or pane targets: %v, %v", agents, readings)
		}
		obs := append(agentObservations(agents), externalObservations(external)...)
		var ns []notify.Notification
		mem, ns = notificationStep(mem, obs, now, notify.Policy{}, config.NotifyDesktop, console)
		return ns
	}
	write("external", 4444, fleet.StateWorking)
	write("owned", 11, fleet.StateWorking)
	write("split", 22, fleet.StateWorking)
	if ns := poll(false); len(ns) != 0 {
		t.Fatalf("first poll = %v", ns)
	}
	now = now.Add(time.Second)
	write("external", 4444, fleet.StateNeedsInput)
	write("split", 22, fleet.StateNeedsInput)
	ns := poll(false)
	if len(ns) != 1 || ns[0].ID != "hook:external" || ns[0].Status != notify.StatusWaiting || ns[0].Name != "example" {
		t.Fatalf("external transition: got %+v, want one external waiting notification (not a split)", ns)
	}
	now = now.Add(time.Second)
	if ns := poll(false); len(ns) != 0 {
		t.Fatalf("duplicate unchanged wait: %v", ns)
	}
	now = now.Add(time.Minute * 3)
	write("external", 4444, fleet.StateWorking)
	write("owned", 11, fleet.StateNeedsInput)
	ns = poll(false)
	if len(ns) != 1 || ns[0].ID != "s" {
		t.Fatalf("owned hook should only notify via daemon session: %v", ns)
	}
	now = now.Add(time.Second)
	write("external", 4444, fleet.StateNeedsInput)
	if ns := poll(true); len(ns) != 0 {
		t.Fatalf("Console already notifies: %v", ns)
	}
	now = now.Add(time.Second)
	if ns := poll(false); len(ns) != 0 {
		t.Fatalf("closing Console replayed its wait: %v", ns)
	}
}
