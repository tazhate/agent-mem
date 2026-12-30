package recall

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tazhate/agent-mem/internal/config"
	"github.com/tazhate/agent-mem/internal/event"
	"github.com/tazhate/agent-mem/internal/store"
)

// newHealthEngine is a project with one memory, so the session-start summary is shown.
func newHealthEngine(t *testing.T, color bool) *Engine {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "r.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	pid, _ := st.EnsureProject(t.Context(), "k", "p", "")
	if _, _, err := st.InsertMemory(t.Context(), &store.Memory{ProjectID: pid, Type: "gotcha", Title: "vault sealed scripts read stale keys"}); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default().Recall
	cfg.StartSummaryColor = color
	return New(st, cfg, nil)
}

func (e *Engine) startDisplay(t *testing.T) string {
	t.Helper()
	pid, _ := e.st.EnsureProject(t.Context(), "k", "p", "")
	res, err := e.Recall(t.Context(), Request{
		Event: &event.Event{Kind: event.SessionStart}, SessionID: "s", ProjectID: pid, ProjectName: "p"})
	if err != nil {
		t.Fatal(err)
	}
	return res.Display
}

func TestStartSummaryWarnsWhenObserverIsDown(t *testing.T) {
	ctx := t.Context()
	e := newHealthEngine(t, true)
	now := time.Now()
	// An hour of failures across sessions, as the observer records them.
	h := store.ObserverHealth{LastSuccess: now.Add(-time.Hour).UnixMilli(), LastFailure: now.UnixMilli(),
		Failures: 7, LastError: "claude-cli: exit status 1: api error 529", PausedSince: now.Add(-50 * time.Minute).UnixMilli(),
		PausedUntil: now.Add(10 * time.Minute).UnixMilli()}
	if err := e.st.SaveObserverHealth(ctx, h); err != nil {
		t.Fatal(err)
	}
	e.st.Write(ctx, func(tx *sql.Tx) error {
		_, err := e.st.InsertEvent(ctx, tx, store.EventRow{SessionID: "old", Kind: "prompt", Input: "q", TS: now.Add(-40 * time.Minute).UnixMilli()})
		return err
	})
	got := e.startDisplay(t)
	if !strings.Contains(got, "warning: new memories are not being saved since") || !strings.Contains(got, "amem doctor") {
		t.Fatalf("summary hides the outage:\n%s", got)
	}
	if !strings.Contains(got, "\x1b[31mwarning: new memories") {
		t.Fatalf("the warning is not red:\n%q", got)
	}
	// The usual summary is still there.
	if !strings.Contains(got, "1 memories") {
		t.Fatalf("summary lost its regular content:\n%s", got)
	}
}

func TestStartSummaryWarnsWithoutColor(t *testing.T) {
	ctx := t.Context()
	e := newHealthEngine(t, false)
	now := time.Now()
	h := store.ObserverHealth{LastFailure: now.UnixMilli(), Failures: 1, LastError: "down"}
	e.st.SaveObserverHealth(ctx, h)
	e.st.Write(ctx, func(tx *sql.Tx) error {
		_, err := e.st.InsertEvent(ctx, tx, store.EventRow{SessionID: "old", Kind: "prompt", Input: "q", TS: now.Add(-time.Hour).UnixMilli()})
		return err
	})
	got := e.startDisplay(t)
	if !strings.Contains(got, "warning: new memories are not being saved") || strings.Contains(got, "\x1b") {
		t.Fatalf("plain display: %q", got)
	}
}

func TestStartSummarySilentWhenObserverIsFine(t *testing.T) {
	ctx := t.Context()
	e := newHealthEngine(t, true)
	now := time.Now()
	e.st.Write(ctx, func(tx *sql.Tx) error {
		_, err := e.st.InsertEvent(ctx, tx, store.EventRow{SessionID: "old", Kind: "prompt", Input: "q", TS: now.Add(-time.Hour).UnixMilli()})
		return err
	})

	// No observer state at all (fresh install, or a daemon that predates it).
	if got := e.startDisplay(t); strings.Contains(got, "warning") {
		t.Fatalf("warning without any failure:\n%s", got)
	}

	// Quiet hours: the provider failed overnight, but nothing is waiting behind it.
	h := store.ObserverHealth{LastSuccess: now.Add(-9 * time.Hour).UnixMilli(), LastFailure: now.Add(-8 * time.Hour).UnixMilli(),
		Failures: 4, LastError: "down", PausedUntil: now.Add(time.Minute).UnixMilli()}
	e.st.SaveObserverHealth(ctx, h)
	if _, err := e.st.DB().Exec(`DELETE FROM events`); err != nil {
		t.Fatal(err)
	}
	if got := e.startDisplay(t); strings.Contains(got, "warning") {
		t.Fatalf("an idle night is reported as an outage:\n%s", got)
	}

	// Events are waiting, but only just: within the normal flush window.
	e.st.Write(ctx, func(tx *sql.Tx) error {
		_, err := e.st.InsertEvent(ctx, tx, store.EventRow{SessionID: "fresh", Kind: "prompt", Input: "q", TS: now.Add(-2 * time.Minute).UnixMilli()})
		return err
	})
	if got := e.startDisplay(t); strings.Contains(got, "warning") {
		t.Fatalf("a two-minute wait is reported as an outage:\n%s", got)
	}

	// Waiting too long, but the provider recovered since.
	h = store.ObserverHealth{LastSuccess: now.UnixMilli(), Failures: 0}
	e.st.SaveObserverHealth(ctx, h)
	if got := e.startDisplay(t); strings.Contains(got, "warning") {
		t.Fatalf("a recovered provider is reported as down:\n%s", got)
	}
}
