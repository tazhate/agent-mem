package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/tazhate/agent-mem/internal/store"
)

func TestObserverStatus(t *testing.T) {
	now := time.Date(2026, 12, 27, 5, 0, 0, 0, time.UTC)
	ms := func(d time.Duration) int64 { return now.Add(-d).UnixMilli() }
	hour := time.Hour

	for _, c := range []struct {
		name         string
		h            store.ObserverHealth
		pendingSince int64
		wantFail     bool
		wantText     string // must appear in the output
	}{
		{
			name:     "fresh install, nothing happened yet",
			h:        store.ObserverHealth{},
			wantText: "last success never, last failure never",
		},
		{
			name:         "healthy",
			h:            store.ObserverHealth{LastSuccess: ms(2 * time.Minute), LastFailure: ms(hour), Failures: 0},
			pendingSince: ms(5 * time.Minute),
			wantText:     "last failure 1h0m0s ago",
		},
		{
			// The night of 26-27 December: paused, events queued for 12 hours.
			name:         "paused with events waiting",
			h:            store.ObserverHealth{LastSuccess: ms(12 * hour), LastFailure: ms(5 * time.Minute), Failures: 9, LastError: "claude-cli: exit status 1: api error 529 overloaded_error: Overloaded", PausedSince: ms(11 * hour), PausedUntil: now.Add(8 * time.Minute).UnixMilli()},
			pendingSince: ms(12 * hour),
			wantFail:     true,
			wantText:     "observer is down: events waiting since",
		},
		{
			// November 24-27: failing, before a pause opened or just after one ran out.
			name:         "failing with events waiting",
			h:            store.ObserverHealth{LastSuccess: ms(3 * 24 * hour), LastFailure: ms(20 * time.Minute), Failures: 2, LastError: "exit status 1: Invalid API key"},
			pendingSince: ms(3 * 24 * hour),
			wantFail:     true,
			wantText:     "failing (2 in a row): exit status 1: Invalid API key",
		},
		{
			// An idle night without events is not an outage.
			name:     "failing but nothing to do",
			h:        store.ObserverHealth{LastSuccess: ms(9 * hour), LastFailure: ms(8 * hour), Failures: 4, LastError: "api error 529"},
			wantText: "failing (4 in a row)",
		},
		{
			name:         "paused but the queue is fresh",
			h:            store.ObserverHealth{LastSuccess: ms(10 * time.Minute), LastFailure: ms(time.Minute), Failures: 5, PausedUntil: now.Add(10 * time.Minute).UnixMilli()},
			pendingSince: ms(29 * time.Minute),
			wantText:     "observer provider paused",
		},
		{
			// Errors, then a success: the provider came back on its own.
			name:         "recovered",
			h:            store.ObserverHealth{LastSuccess: ms(time.Minute), LastFailure: ms(3 * time.Minute), Failures: 0},
			pendingSince: ms(2 * hour),
			wantText:     "last success 1m0s ago",
		},
		{
			// A single bad batch is the model's fault and is not a provider failure.
			name:         "one rejected batch",
			h:            store.ObserverHealth{LastSuccess: ms(30 * time.Minute), LastFailure: ms(40 * time.Minute)},
			pendingSince: ms(45 * time.Minute),
		},
		{
			// Never worked since install, and work is piling up.
			name:         "no success ever",
			h:            store.ObserverHealth{LastFailure: ms(time.Minute), Failures: 1, LastError: "cli reported error"},
			pendingSince: ms(31 * time.Minute),
			wantFail:     true,
		},
		{
			// The pause ran out and the probe has not run yet: still down.
			name:         "pause just ended",
			h:            store.ObserverHealth{LastSuccess: ms(2 * hour), LastFailure: ms(14 * time.Minute), Failures: 6, PausedSince: ms(hour), PausedUntil: ms(time.Minute)},
			pendingSince: ms(2 * hour),
			wantFail:     true,
			wantText:     "failing (6 in a row)",
		},
	} {
		info, verdict := observerStatus(c.h, c.pendingSince, now)
		all := strings.Join(append(info, verdict), "\n")
		if (verdict != "") != c.wantFail {
			t.Errorf("%s: fail = %v, want %v\n%s", c.name, verdict != "", c.wantFail, all)
		}
		if c.wantText != "" && !strings.Contains(all, c.wantText) {
			t.Errorf("%s: output lacks %q:\n%s", c.name, c.wantText, all)
		}
		if !strings.HasPrefix(all, "observer last success") {
			t.Errorf("%s: no success line:\n%s", c.name, all)
		}
	}
}

// A daemon built before the health field answers stats without it: doctor must stay green
// instead of reading a zero value as "never succeeded, failing".
func TestStatsWithoutObserverHealthIsNotAFailure(t *testing.T) {
	for _, body := range []string{
		`{"version":"x","stats":{"memories":12},"recall_mode":"on","embed":"none","observer":true}`,
		`{"version":"x","stats":{"memories":12},"observer_health":null}`,
	} {
		var stats struct {
			Health       *store.ObserverHealth `json:"observer_health"`
			PendingSince int64                 `json:"pending_since_ms"`
		}
		if err := json.Unmarshal([]byte(body), &stats); err != nil {
			t.Fatal(err)
		}
		if stats.Health != nil {
			t.Fatalf("%s: health decoded as %+v from a daemon that sent none", body, *stats.Health)
		}
	}
}
