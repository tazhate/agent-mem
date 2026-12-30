package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestRecallQualityDefaults(t *testing.T) {
	r := Default().Recall
	if r.FatigueAfter != 10 || r.ShowsPerUse != 12 || r.ErrorMinScore != 0.55 || r.TodoTTLDays != 21 {
		t.Fatalf("defaults: fatigue_after=%d shows_per_use=%d error_min_score=%v todo_ttl_days=%d",
			r.FatigueAfter, r.ShowsPerUse, r.ErrorMinScore, r.TodoTTLDays)
	}
	if r.ErrorMinScore <= r.MinScore+0.2 {
		t.Fatalf("default error_min_score %v must be stricter than the old bar %v", r.ErrorMinScore, r.MinScore+0.2)
	}
}

func TestRecallQualityValidate(t *testing.T) {
	def := Default().Recall
	for _, tc := range []struct {
		name string
		toml string
		want RecallConfig
		// warns names the setting an invalid value must be reported for.
		warns string
	}{
		{"zero keeps the old behavior", "[recall]\nshows_per_use = 0\nerror_min_score = 0\ntodo_ttl_days = 0\n",
			RecallConfig{ShowsPerUse: 0, ErrorMinScore: 0, TodoTTLDays: 0}, ""},
		{"negative shows_per_use is off", "[recall]\nshows_per_use = -3\n",
			RecallConfig{ShowsPerUse: 0, ErrorMinScore: def.ErrorMinScore, TodoTTLDays: def.TodoTTLDays}, ""},
		{"negative todo_ttl_days is off", "[recall]\ntodo_ttl_days = -1\n",
			RecallConfig{ShowsPerUse: def.ShowsPerUse, ErrorMinScore: def.ErrorMinScore, TodoTTLDays: 0}, ""},
		{"negative error_min_score falls back", "[recall]\nerror_min_score = -0.5\n",
			RecallConfig{ShowsPerUse: def.ShowsPerUse, ErrorMinScore: def.ErrorMinScore, TodoTTLDays: def.TodoTTLDays}, "error_min_score"},
		{"nan error_min_score falls back", "[recall]\nerror_min_score = nan\n",
			RecallConfig{ShowsPerUse: def.ShowsPerUse, ErrorMinScore: def.ErrorMinScore, TodoTTLDays: def.TodoTTLDays}, "error_min_score"},
		{"explicit values are kept", "[recall]\nshows_per_use = 30\nerror_min_score = 1.2\ntodo_ttl_days = 7\n",
			RecallConfig{ShowsPerUse: 30, ErrorMinScore: 1.2, TodoTTLDays: 7}, ""},
	} {
		path := filepath.Join(t.TempDir(), "config.toml")
		if err := os.WriteFile(path, []byte(tc.toml), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("AMEM_CONFIG", path)
		c, err := Load()
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		r := c.Recall
		if r.ShowsPerUse != tc.want.ShowsPerUse || r.ErrorMinScore != tc.want.ErrorMinScore || r.TodoTTLDays != tc.want.TodoTTLDays {
			t.Errorf("%s: shows_per_use=%d error_min_score=%v todo_ttl_days=%d, want %d %v %d", tc.name,
				r.ShowsPerUse, r.ErrorMinScore, r.TodoTTLDays, tc.want.ShowsPerUse, tc.want.ErrorMinScore, tc.want.TodoTTLDays)
		}
		for _, setting := range []string{"shows_per_use", "error_min_score", "todo_ttl_days"} {
			reported := slices.ContainsFunc(c.Warnings, func(w string) bool { return strings.Contains(w, "recall."+setting) })
			if reported != (tc.warns == setting) {
				t.Errorf("%s: warning about %s reported=%v, warnings %v", tc.name, setting, reported, c.Warnings)
			}
		}
	}
}
