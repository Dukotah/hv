package main

import (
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
