package recall

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tazhate/agent-mem/internal/config"
	"github.com/tazhate/agent-mem/internal/event"
	"github.com/tazhate/agent-mem/internal/store"
)

// stubVectors returns the same hits for any query: a way to deliver a memory past the SQL scope.
type stubVectors map[int64]float32

func (s stubVectors) Search(context.Context, string, store.Scope, int) ([]VecHit, error) {
	out := make([]VecHit, 0, len(s))
	for id, sim := range s {
		out = append(out, VecHit{ID: id, Sim: sim})
	}
	return out, nil
}

func injected(res Result) []int64 {
	ids := make([]int64, 0, len(res.Items))
	for _, it := range res.Items {
		ids = append(ids, it.MemoryID)
	}
	return ids
}

// seed stores a memory with the given counters; a used memory was last used just after creation.
func seed(t *testing.T, st *store.Store, pid int64, typ, title string, shows, uses int, created int64) *store.Memory {
	t.Helper()
	m := &store.Memory{ProjectID: pid, Type: typ, Title: title, CreatedAt: created}
	if _, _, err := st.InsertMemory(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	var last any
	if uses > 0 {
		last = created + 1
	}
	if _, err := st.DB().Exec(`UPDATE memories SET inject_count = ?, use_count = ?, last_used_at = ? WHERE id = ?`, shows, uses, last, m.ID); err != nil {
		t.Fatal(err)
	}
	// The row is what recall reads; return it the same way.
	row, err := st.GetMemories(t.Context(), []int64{m.ID})
	if err != nil || len(row) != 1 {
		t.Fatalf("reload memory %d: %v", m.ID, err)
	}
	return row[0]
}

func linkFile(t *testing.T, st *store.Store, m *store.Memory, path string) {
	t.Helper()
	if _, err := st.DB().Exec(`UPDATE memories SET files = ? WHERE id = ?`, `["`+path+`"]`, m.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB().Exec(`INSERT OR IGNORE INTO memory_files(memory_id, path, base) VALUES (?, ?, ?)`, m.ID, path, filepath.Base(path)); err != nil {
		t.Fatal(err)
	}
}

func TestShowsPerUseAcrossTriggers(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "r.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	pid, _ := st.EnsureProject(t.Context(), "k", "p", "")
	now := time.Now().UnixMilli()
	kept := seed(t, st, pid, "gotcha", "quux wobble: shown 12 times used once", 12, 1, now)
	oneTooMany := seed(t, st, pid, "gotcha", "quux wobble: shown 13 times used once", 13, 1, now)
	live := seed(t, st, pid, "gotcha", "quux wobble: shown 217 times used 3 times", 217, 3, now)
	neverUsed := seed(t, st, pid, "gotcha", "quux wobble: shown 12 times never used", 12, 0, now)
	for _, m := range []*store.Memory{kept, oneTooMany, live, neverUsed} {
		linkFile(t, st, m, "/repo/quux.go")
	}
	e := New(st, config.Default().Recall, nil)
	prompt := "why does quux wobble in the repo"
	for _, c := range []struct {
		name string
		ev   *event.Event
	}{
		{"prompt", &event.Event{Kind: event.Prompt, Prompt: prompt}},
		{"file", &event.Event{Kind: event.ToolPre, Tool: &event.Tool{Name: "Read", Input: []byte(`{"file_path":"/repo/quux.go"}`)}}},
		{"subagent", &event.Event{Kind: event.SubagentStart, Prompt: prompt}},
		{"session_start", &event.Event{Kind: event.SessionStart}},
	} {
		res, err := e.Recall(t.Context(), Request{Event: c.ev, SessionID: c.name, ProjectID: pid, ProjectName: "p"})
		if err != nil {
			t.Fatal(err)
		}
		got := injected(res)
		if slices.Contains(got, oneTooMany.ID) || slices.Contains(got, live.ID) || slices.Contains(got, neverUsed.ID) {
			t.Errorf("%s: tired memories injected: %v", c.name, got)
		}
		if !slices.Contains(got, kept.ID) {
			t.Errorf("%s: 12 shows and 1 use must still be injected, got %v", c.name, got)
		}
	}
	// Vector ids arrive regardless of what the SQL scope returned for the text: the Go filter is
	// their only barrier. The query shares no stem with the memories, so FTS finds none of them.
	vecScope := store.Scope{ProjectID: pid, Fatigue: 10, ShowsPerUse: 12, Types: []string{"gotcha"}}
	eng := New(st, config.Default().Recall, stubVectors{kept.ID: 0.6, oneTooMany.ID: 0.99, live.ID: 0.95, neverUsed.ID: 0.9})
	hits, err := eng.Search(t.Context(), "xyzzz unmatched query", vecScope, 20)
	if err != nil {
		t.Fatal(err)
	}
	var got []int64
	for _, h := range hits {
		got = append(got, h.Mem.ID)
	}
	if !slices.Equal(got, []int64{kept.ID}) {
		t.Errorf("vector hits must pass the same shows-per-use rule, got %v", got)
	}
}

func TestShowsPerUseGoFilterMatchesSQL(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "r.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	pid, _ := st.EnsureProject(t.Context(), "k", "p", "")
	now := time.Now().UnixMilli()
	eng := New(st, config.Default().Recall, nil)
	scope := store.Scope{ProjectID: pid, Fatigue: 10, ShowsPerUse: 12, Types: []string{"gotcha"}}
	for shows := 0; shows <= 26; shows++ {
		for uses := 0; uses <= 3; uses++ {
			// One memory per pair, so a pair's SQL verdict is read from a search that sees it alone.
			st.DB().Exec(`DELETE FROM memories`)
			m := seed(t, st, pid, "gotcha", "quux wobble matrix", shows, uses, now)
			hits, err := eng.Search(t.Context(), "quux wobble matrix", scope, 5)
			if err != nil {
				t.Fatal(err)
			}
			sqlTired := len(hits) == 0
			if sqlTired != tired(m, scope) {
				t.Errorf("shows=%d uses=%d: SQL tired=%v, Go tired=%v", shows, uses, sqlTired, tired(m, scope))
			}
		}
	}
}

func TestErrorMinScore(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "r.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	pid, _ := st.EnsureProject(t.Context(), "k", "p", "")
	now := time.Now().UnixMilli()
	strong := seed(t, st, pid, "bugfix", "npm install fails with EEXIST in the hooks setup", 0, 0, now)
	// Covers half of the error text: a partial match, well above the default bar.
	partial := seed(t, st, pid, "bugfix", "npm install", 0, 0, now)
	// Shares one word with the error: search itself scores it near zero, whatever the bar.
	glancing := seed(t, st, pid, "bugfix", "EEXIST after a partial upgrade", 0, 0, now)
	fail := &event.Event{Kind: event.ToolFail, Tool: &event.Tool{Name: "Bash", Error: "EEXIST",
		Input: []byte(`{"command":"npm install"}`)}}
	plain := config.Default().Recall
	legacy := plain
	legacy.ErrorMinScore = 0 // unset: min_score + 0.2
	loose := plain
	loose.ErrorMinScore = plain.MinScore // the prompt bar
	strict := plain
	// Between the two scores, read from this database: relevance depends on what else is in it.
	bar := func(m *store.Memory) float64 {
		hits, err := New(st, plain, nil).Search(t.Context(), errorQuery(fail.Tool), store.Scope{ProjectID: pid, Types: []string{"bugfix"}}, 5)
		if err != nil {
			t.Fatal(err)
		}
		for _, h := range hits {
			if h.Mem.ID == m.ID {
				return h.Score
			}
		}
		t.Fatalf("memory %d is not a candidate", m.ID)
		return 0
	}
	strict.ErrorMinScore = (bar(strong) + bar(partial)) / 2
	run := func(cfg config.RecallConfig, ev *event.Event, session string) []int64 {
		res, err := New(st, cfg, nil).Recall(t.Context(), Request{Event: ev, SessionID: session, ProjectID: pid, ProjectName: "p"})
		if err != nil {
			t.Fatal(err)
		}
		if res.Trigger != "error" && ev == fail {
			t.Fatalf("trigger %q, want error", res.Trigger)
		}
		return injected(res)
	}
	both := []int64{strong.ID, partial.ID}
	// An error quoting a memory's title must recall it: long error texts dilute the score, and a
	// higher default (0.85 was tried) silently dropped these exact matches.
	for _, c := range []struct {
		name string
		cfg  config.RecallConfig
	}{{"default", plain}, {"unset", legacy}, {"min_score", loose}} {
		if got := run(c.cfg, fail, c.name); !slices.Equal(got, both) {
			t.Errorf("%s: got %v, want %v", c.name, got, both)
		}
	}
	// The bar is a setting: raised, it keeps the exact match and drops the partial one.
	if got := run(strict, fail, "strict"); !slices.Equal(got, []int64{strong.ID}) {
		t.Errorf("error_min_score %.2f: got %v, want only the exact match [%d]", strict.ErrorMinScore, got, strong.ID)
	}
	// The same query as a prompt recall keeps the usual bar.
	prompt := &event.Event{Kind: event.Prompt, Prompt: errorQuery(fail.Tool)}
	if got := run(plain, prompt, "prompt"); !slices.Equal(got, both) {
		t.Errorf("prompt recall must not use error_min_score, got %v", got)
	}
	if slices.Contains(run(loose, fail, "glancing"), glancing.ID) {
		t.Error("a memory sharing one word with the error was injected")
	}
}

func TestTodoTTLEverywhere(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "r.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := t.Context()
	pid, _ := st.EnsureProject(ctx, "k", "p", "")
	now := time.Now().UnixMilli()
	day := int64(24 * time.Hour / time.Millisecond)
	fresh := seed(t, st, pid, "todo", "plugh: fresh todo about the grault", 0, 0, now-5*day)
	stale := seed(t, st, pid, "todo", "plugh: old todo about the grault", 0, 0, now-40*day)
	oldGotcha := seed(t, st, pid, "gotcha", "plugh: old gotcha about the grault", 0, 0, now-40*day)
	for _, m := range []*store.Memory{fresh, stale, oldGotcha} {
		linkFile(t, st, m, "/repo/plugh.go")
	}
	on, off := config.Default().Recall, config.Default().Recall
	off.TodoTTLDays = 0
	prompt := "what about the plugh grault work"
	for _, c := range []struct {
		name string
		ev   *event.Event
	}{
		{"prompt", &event.Event{Kind: event.Prompt, Prompt: prompt}},
		{"file", &event.Event{Kind: event.ToolPre, Tool: &event.Tool{Name: "Read", Input: []byte(`{"file_path":"/repo/plugh.go"}`)}}},
		{"subagent", &event.Event{Kind: event.SubagentStart, Prompt: prompt}},
		{"session_start", &event.Event{Kind: event.SessionStart}},
	} {
		for _, cfg := range []config.RecallConfig{on, off} {
			res, err := New(st, cfg, nil).Recall(ctx, Request{Event: c.ev, SessionID: c.name, ProjectID: pid, ProjectName: "p"})
			if err != nil {
				t.Fatal(err)
			}
			got := injected(res)
			if slices.Contains(got, stale.ID) != (cfg.TodoTTLDays == 0) {
				t.Errorf("%s, todo_ttl_days=%d: stale todo injected=%v", c.name, cfg.TodoTTLDays, slices.Contains(got, stale.ID))
			}
			if !slices.Contains(got, oldGotcha.ID) {
				t.Errorf("%s: the cutoff is for todos only, the old gotcha is gone: %v", c.name, got)
			}
		}
	}
	// The session-start summary lists what is new.
	for i, cfg := range []config.RecallConfig{on, off} {
		res, err := New(st, cfg, nil).Recall(ctx, Request{Event: &event.Event{Kind: event.SessionStart}, SessionID: []string{"summary-on", "summary-off"}[i], ProjectID: pid, ProjectName: "p"})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(res.Display, stale.Title) != (cfg.TodoTTLDays == 0) {
			t.Errorf("start summary, todo_ttl_days=%d: stale todo listed=%v", cfg.TodoTTLDays, strings.Contains(res.Display, stale.Title))
		}
	}
	// A compaction re-injects what the session recorded; a stale todo recorded there stays out.
	for _, m := range []*store.Memory{fresh, stale} {
		if _, err := st.DB().Exec(`UPDATE memories SET session_id = 'long-session' WHERE id = ?`, m.ID); err != nil {
			t.Fatal(err)
		}
	}
	compact := &event.Event{Kind: event.SessionStart, Source: "compact"}
	if got := injected(mustRecall(t, st, on, compact, "long-session", pid)); slices.Contains(got, stale.ID) || !slices.Contains(got, fresh.ID) {
		t.Errorf("compact: stale todo re-injected or fresh one lost: %v", got)
	}
	if got := injected(mustRecall(t, st, off, compact, "long-session", pid)); !slices.Contains(got, stale.ID) {
		t.Errorf("compact with todo_ttl_days = 0: old todo must stay, got %v", got)
	}
	// Recovery: a use moves the cutoff, the todo comes back.
	st.DB().Exec(`UPDATE memories SET last_used_at = ? WHERE id = ?`, now-3*day, stale.ID)
	ev := &event.Event{Kind: event.Prompt, Prompt: prompt}
	if got := injected(mustRecall(t, st, on, ev, "after-use", pid)); !slices.Contains(got, stale.ID) {
		t.Errorf("an old todo used three days ago must come back: %v", got)
	}
	// Explicit search and the record itself are not affected.
	st.DB().Exec(`UPDATE memories SET last_used_at = NULL WHERE id = ?`, stale.ID)
	hits, err := New(st, on, nil).Search(ctx, "plugh old todo grault", store.Scope{ProjectID: pid}, 5)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(hits, func(s Scored) bool { return s.Mem.ID == stale.ID }) {
		t.Error("explicit search must still find the stale todo")
	}
	if got, _ := st.GetMemories(ctx, []int64{stale.ID}); len(got) != 1 || got[0].SupersededBy != 0 {
		t.Error("stale todo was deleted or superseded")
	}
}

func mustRecall(t *testing.T, st *store.Store, cfg config.RecallConfig, ev *event.Event, session string, pid int64) Result {
	t.Helper()
	res, err := New(st, cfg, nil).Recall(t.Context(), Request{Event: ev, SessionID: session, ProjectID: pid, ProjectName: "p"})
	if err != nil {
		t.Fatal(err)
	}
	return res
}
