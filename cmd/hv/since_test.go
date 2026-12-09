package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// TestJSONItemSinceFields pins `hv -json`'s additive lastChange/sinceSeconds:
// present when a source dated the state, absent (not zero) when none did.
func TestJSONItemSinceFields(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	var it jsonItem
	it.LastChange, it.SinceSeconds = sinceFields(now.Add(-75*time.Second), now)
	b, _ := json.Marshal(it)
	if !strings.Contains(string(b), `"sinceSeconds":75`) || !strings.Contains(string(b), `"lastChange":"2023-11-14T22:12:05Z"`) {
		t.Fatalf("dated item: %s", b)
	}

	it = jsonItem{}
	it.LastChange, it.SinceSeconds = sinceFields(time.Time{}, now)
	b, _ = json.Marshal(it)
	if strings.Contains(string(b), "lastChange") || strings.Contains(string(b), "sinceSeconds") {
		t.Fatalf("undated item must omit both: %s", b)
	}

	// A clock ahead of ours never yields a negative age.
	_, secs := sinceFields(now.Add(time.Hour), now)
	if secs == nil || *secs != 0 {
		t.Fatalf("future start gave %v", secs)
	}
}
