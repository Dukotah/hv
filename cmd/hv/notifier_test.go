package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Dukotah/hv/internal/agentapi"
	"github.com/Dukotah/hv/internal/config"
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
