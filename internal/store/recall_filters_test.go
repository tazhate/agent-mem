package store

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"
)

// visible runs every scoped query with sc and reports whether the memory is returned by any of them.
func visible(ctx context.Context, s *Store, m *Memory, sc Scope) (bool, error) {
	var got []int64
	hits, err := s.SearchFTS(ctx, []string{"zqz"}, sc, 50)
	if err != nil {
		return false, err
	}
	for _, h := range hits {
		got = append(got, h.ID)
	}
	byFile, err := s.ByFiles(ctx, []string{m.Files[0]}, sc, 50)
	if err != nil {
		return false, err
	}
	for _, x := range byFile {
		got = append(got, x.ID)
	}
	// Durable returns decision, gotcha and preference memories; Recent returns every type.
	for _, q := range []func() ([]*Memory, error){
		func() ([]*Memory, error) { return s.Recent(ctx, sc, 50) },
		func() ([]*Memory, error) { return s.Durable(ctx, sc, 50) },
	} {
		mems, err := q()
		if err != nil {
			return false, err
		}
		for _, x := range mems {
			got = append(got, x.ID)
		}
	}
	return slices.Contains(got, m.ID), nil
}

func TestScopeFiltersShowsPerUse(t *testing.T) {
	s := open(t)
	ctx := t.Context()
	pid, _ := s.EnsureProject(ctx, "k", "p", "")
	type row struct {
		inject, use int
		hidden      bool // at fatigue 10, 12 shows per use
	}
	for _, r := range []row{
		{9, 0, false},  // below fatigue: not tired yet
		{10, 0, true},  // fatigue_after boundary: never used
		{12, 0, true},  // never used
		{12, 1, false}, // 1*12 >= 12: one use lifts a memory shown up to 12 times
		{13, 1, true},  // 1*12 < 13
		{24, 2, false}, // exactly 12 shows per use
		{25, 2, true},  // one show too many
		{217, 3, true}, // the record from the live database: 217 shows, 3 uses
		{120, 10, false},
		{121, 10, true},
	} {
		// Distinct titles: identical memories are deduplicated into one row.
		m := &Memory{ProjectID: pid, Type: "gotcha", Title: fmt.Sprintf("zqz %d %d", r.inject, r.use), Files: []string{"/repo/zqz.go"}}
		if _, _, err := s.InsertMemory(ctx, m); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB().Exec(`UPDATE memories SET inject_count = ?, use_count = ? WHERE id = ?`, r.inject, r.use, m.ID); err != nil {
			t.Fatal(err)
		}
		got, err := visible(ctx, s, m, Scope{ProjectID: pid, Fatigue: 10, ShowsPerUse: 12})
		if err != nil {
			t.Fatal(err)
		}
		if got == r.hidden {
			t.Errorf("shows=%d uses=%d: hidden=%v, want %v", r.inject, r.use, !got, r.hidden)
		}
	}
}

func TestScopeFiltersShowsPerUseSwitches(t *testing.T) {
	s := open(t)
	ctx := t.Context()
	pid, _ := s.EnsureProject(ctx, "k", "p", "")
	id, _, _ := s.InsertMemory(ctx, &Memory{ProjectID: pid, Type: "gotcha", Title: "zqz", Files: []string{"/repo/zqz.go"}})
	s.DB().Exec(`UPDATE memories SET inject_count = 217, use_count = 3 WHERE id = ?`, id)
	m, _ := s.GetMemories(ctx, []int64{id})
	for _, tc := range []struct {
		name string
		sc   Scope
		want bool
	}{
		{"explicit search sees everything", Scope{ProjectID: pid}, true},
		{"fatigue off", Scope{ProjectID: pid, ShowsPerUse: 12}, true},
		{"shows_per_use off: a single use is enough forever", Scope{ProjectID: pid, Fatigue: 10}, true},
		{"both on", Scope{ProjectID: pid, Fatigue: 10, ShowsPerUse: 12}, false},
	} {
		got, err := visible(ctx, s, m[0], tc.sc)
		if err != nil {
			t.Fatal(err)
		}
		if got != tc.want {
			t.Errorf("%s: visible=%v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestScopeFiltersSparesRules(t *testing.T) {
	s := open(t)
	ctx := t.Context()
	pid, _ := s.EnsureProject(ctx, "k", "p", "")
	for _, typ := range []string{"decision", "preference", "gotcha", "bugfix", "change", "discovery", "todo"} {
		m := &Memory{ProjectID: pid, Type: typ, Title: "zqz", Files: []string{"/repo/" + typ + ".go"}}
		if _, _, err := s.InsertMemory(ctx, m); err != nil {
			t.Fatal(err)
		}
		s.DB().Exec(`UPDATE memories SET inject_count = 217, use_count = 3 WHERE id = ?`, m.ID)
		got, err := visible(ctx, s, m, Scope{ProjectID: pid, Fatigue: 10, ShowsPerUse: 12})
		if err != nil {
			t.Fatal(err)
		}
		// A fresh todo is not stale, so here only the fatigue exemption decides.
		if want := typ == "decision" || typ == "preference"; got != want {
			t.Errorf("%s with 217 shows and 3 uses: visible=%v, want %v", typ, got, want)
		}
	}
}

func TestScopeFiltersTodoBefore(t *testing.T) {
	s := open(t)
	ctx := t.Context()
	pid, _ := s.EnsureProject(ctx, "k", "p", "")
	now := time.Now().UnixMilli()
	day := int64(24 * time.Hour / time.Millisecond)
	old, cutoff := now-30*day, now-21*day
	for _, r := range []struct {
		name     string
		typ      string
		created  int64
		lastUsed int64 // 0 = never
		hidden   bool
	}{
		{"fresh todo", "todo", now - 5*day, 0, false},
		{"old todo, never used", "todo", old, 0, true},
		{"old todo, used long ago", "todo", old, now - 40*day, true},
		{"old todo, used recently", "todo", old, now - 3*day, false},
		{"old todo, used exactly at the cutoff", "todo", old, cutoff, false},
		{"old todo, used just before the cutoff", "todo", old, cutoff - 1, true},
		{"todo created exactly at the cutoff", "todo", cutoff, 0, false},
		{"todo created just before the cutoff", "todo", cutoff - 1, 0, true},
		{"old gotcha", "gotcha", old, 0, false},
		{"old decision", "decision", old, 0, false},
	} {
		m := &Memory{ProjectID: pid, Type: r.typ, Title: "zqz " + r.name,
			Files: []string{"/repo/" + r.name + ".go"}, CreatedAt: r.created}
		if _, _, err := s.InsertMemory(ctx, m); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB().Exec(`UPDATE memories SET last_used_at = nullif(?, 0) WHERE id = ?`, r.lastUsed, m.ID); err != nil {
			t.Fatal(err)
		}
		got, err := visible(ctx, s, m, Scope{ProjectID: pid, TodoBefore: cutoff})
		if err != nil {
			t.Fatal(err)
		}
		if got == r.hidden {
			t.Errorf("%s: hidden=%v, want %v", r.name, !got, r.hidden)
		}
		if !r.hidden {
			continue
		}
		// The todo stays in the database and in explicit search; only automatic recall skips it.
		all, _ := s.GetMemories(ctx, []int64{m.ID})
		if len(all) != 1 || all[0].SupersededBy != 0 {
			t.Errorf("%s: record deleted or superseded", r.name)
		}
		if got, _ := visible(ctx, s, m, Scope{ProjectID: pid}); !got {
			t.Errorf("%s: explicit search lost the stale todo", r.name)
		}
	}
}
