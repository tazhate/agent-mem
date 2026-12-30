// Package recall decides what memory to inject at each hook: it searches locally (no LLM, no
// network), scores by relevance, type, age and proven usefulness, and respects per-session
// dedupe and token budgets.
package recall

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/tazhate/agent-mem/internal/config"
	"github.com/tazhate/agent-mem/internal/event"
	"github.com/tazhate/agent-mem/internal/stem"
	"github.com/tazhate/agent-mem/internal/store"
)

// VectorSearcher is implemented by the embedding index when one is configured.
type VectorSearcher interface {
	Search(ctx context.Context, text string, scope store.Scope, k int) ([]VecHit, error)
}

type VecHit struct {
	ID  int64
	Sim float32
}

type Engine struct {
	st  *store.Store
	cfg config.RecallConfig
	vec VectorSearcher
}

func New(st *store.Store, cfg config.RecallConfig, vec VectorSearcher) *Engine {
	return &Engine{st: st, cfg: cfg, vec: vec}
}

func (e *Engine) SetVectors(v VectorSearcher) { e.vec = v }

type Request struct {
	Event       *event.Event
	SessionID   string
	ProjectID   int64
	ProjectName string
}

type Result struct {
	Trigger string
	Text    string
	Items   []store.Injection
	// Display is a short summary for the user, shown by runtimes that support it.
	Display string
}

// Scored is a ranked candidate.
type Scored struct {
	Mem   *store.Memory
	Rel   float64
	Score float64
}

// Recall returns what to inject for the event, or an empty result.
func (e *Engine) Recall(ctx context.Context, req Request) (Result, error) {
	ev := req.Event
	seen, spent, err := e.st.Injected(ctx, req.SessionID)
	if err != nil {
		return Result{}, err
	}
	// Past the session budget only clearly relevant memories get through.
	strict := 1.0
	if spent >= e.cfg.SessionBudgetTokens {
		strict = 1.5
	}
	// Automatic injection skips memories that were shown again and again without being used.
	scope := e.autoScope(req.ProjectID)
	scope.Auto = true
	switch ev.Kind {
	case event.SessionStart:
		if ev.Source == "compact" {
			return compacted(e.sessionState(ctx, req))
		}
		if ev.Source == "resume" {
			return e.sessionState(ctx, req)
		}
		res, err := e.sessionStart(ctx, req, seen)
		if err == nil && e.cfg.StartSummary {
			res.Display = e.startSummary(ctx, req)
		}
		return res, err
	case event.Compact:
		return compacted(e.sessionState(ctx, req))
	case event.Prompt:
		if len([]rune(ev.Prompt)) < e.cfg.MinPromptChars {
			return Result{}, nil
		}
		hits, err := e.Search(ctx, ev.Prompt, scope, e.cfg.PromptLimit*4)
		if err != nil {
			return Result{}, err
		}
		picked := pick(hits, seen, e.cfg.MinScore*strict, e.cfg.PromptLimit)
		return render("prompt", "Relevant memory for this request", picked), nil
	case event.ToolPre:
		paths := FilePaths(ev.Tool)
		if len(paths) == 0 {
			return Result{}, nil
		}
		mems, err := e.st.ByFiles(ctx, paths, scope, 20)
		if err != nil {
			return Result{}, err
		}
		var picked []Scored
		for _, m := range mems {
			if seen[m.ID] {
				continue
			}
			sc := Scored{Mem: m, Rel: 1, Score: typeWeight(m.Type) * recency(m) * usage(m) * e.originWeight(m, scope)}
			// Past the session budget only strong file matches get through.
			if sc.Score == 0 || (strict > 1 && sc.Score < e.cfg.MinScore*strict) {
				continue
			}
			picked = append(picked, sc)
		}
		slices.SortFunc(picked, func(a, b Scored) int { return cmp.Compare(b.Score, a.Score) })
		picked = picked[:min(len(picked), e.cfg.FileLimit)]
		return render("file", "Memory about "+shortPath(paths[0]), picked), nil
	case event.ToolPost, event.ToolFail:
		if !ev.Tool.Failed() && ev.Kind != event.ToolFail {
			return Result{}, nil
		}
		q := errorQuery(ev.Tool)
		if q == "" {
			return Result{}, nil
		}
		sc := scope
		sc.Types = []string{"bugfix", "gotcha", "decision"}
		hits, err := e.Search(ctx, q, sc, 20)
		if err != nil {
			return Result{}, err
		}
		// Error text is noisy (paths, generic words like "failed"): demand a clearly better match.
		picked := pick(hits, seen, e.errorMinScore()*strict, e.cfg.ErrorLimit)
		return render("error", "This failure looks like something seen before", picked), nil
	case event.SubagentStart:
		if ev.Prompt == "" {
			return Result{}, nil
		}
		hits, err := e.Search(ctx, ev.Prompt, scope, 12)
		if err != nil {
			return Result{}, err
		}
		return render("subagent", "Relevant memory for this task", pick(hits, seen, e.cfg.MinScore*strict, 3)), nil
	}
	return Result{}, nil
}

// Search ranks memories for free text: FTS5 candidates (plus vector hits when configured),
// relevance as IDF-weighted coverage of query stems, then type, recency and usage modifiers.
func (e *Engine) Search(ctx context.Context, text string, scope store.Scope, limit int) ([]Scored, error) {
	qstems := stem.Query(text)
	if len(qstems) == 0 {
		return nil, nil
	}
	df, total, err := e.st.DocFreq(ctx, qstems)
	if err != nil {
		return nil, err
	}
	idf := func(s string) float64 {
		return math.Log(1 + float64(total+1)/float64(df[s]+1))
	}
	// Long prompts: keep the most specific stems only.
	slices.SortFunc(qstems, func(a, b string) int { return cmp.Compare(idf(b), idf(a)) })
	if len(qstems) > 24 {
		qstems = qstems[:24]
	}
	var idfSum float64
	for _, s := range qstems {
		idfSum += idf(s)
	}
	// The FTS candidate query only uses rare stems: the FTS stage walks every posting of every
	// stem it is given, across all projects, so one stem found in half the memories costs more
	// than the rest of the search together and adds almost nothing to ranking.
	ftsStems := make([]string, 0, 8)
	for _, s := range qstems {
		if len(ftsStems) == 8 {
			break
		}
		if df[s] == 0 || (float64(df[s]) > 0.05*float64(total) && len(ftsStems) >= 2) {
			continue
		}
		ftsStems = append(ftsStems, s)
	}
	candLimit := max(limit*3, 30)
	hits, err := e.st.SearchFTS(ctx, ftsStems, scope, candLimit)
	if err != nil {
		return nil, err
	}
	ids := make([]int64, 0, len(hits))
	for _, h := range hits {
		ids = append(ids, h.ID)
	}
	vecSim := map[int64]float32{}
	if e.vec != nil {
		if vh, err := e.vec.Search(ctx, text, scope, candLimit); err == nil {
			for _, h := range vh {
				vecSim[h.ID] = h.Sim
				if !slices.Contains(ids, h.ID) {
					ids = append(ids, h.ID)
				}
			}
		}
	}
	mems, err := e.st.GetMemories(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make([]Scored, 0, len(mems))
	for _, m := range mems {
		// Vector hits come from an index that may lag behind supersede/private changes.
		if m.SupersededBy != 0 || m.Private || (!scope.All && m.ProjectID != scope.ProjectID && m.ProjectID != 0) ||
			(len(scope.Types) > 0 && !slices.Contains(scope.Types, m.Type)) || tired(m, scope) || stale(m, scope.TodoBefore) {
			continue
		}
		have := map[string]bool{}
		// Same text the FTS index sees (title, body, facts, file names, concepts, type), so a
		// match the index found also counts toward relevance. The fields are walked one by one:
		// joining them into one string first copies the whole memory on every search, and the
		// spaces between the fields split tokens the same way the field bounds do.
		add := func(s string) {
			stem.Words(s, func(t string) { have[stem.Word(t)] = true })
		}
		add(m.Title)
		add(m.Body)
		for _, f := range m.Facts {
			add(f)
		}
		for _, f := range m.Files {
			add(f)
			add(filepath.Base(f))
		}
		for _, c := range m.Concepts {
			add(c)
		}
		add(m.Type)
		var got float64
		matched := 0
		for _, s := range qstems {
			if have[s] {
				got += idf(s)
				matched++
			}
		}
		rel := got / idfSum
		// A single shared word in a multi-word query is a coincidence, not relevance.
		if len(qstems) >= 3 && matched < 2 {
			rel *= 0.4
		}
		if sim, ok := vecSim[m.ID]; ok {
			floor := e.cfg.VectorFloor // validated to [0, 0.95)
			rel = max(rel, clamp01((float64(sim)-floor)/(1-floor)*1.5))
		}
		out = append(out, Scored{Mem: m, Rel: rel, Score: rel * typeWeight(m.Type) * recency(m) * usage(m) * e.originWeight(m, scope)})
	}
	slices.SortFunc(out, func(a, b Scored) int { return cmp.Compare(b.Score, a.Score) })
	return out[:min(len(out), limit)], nil
}

// errorMinScore is the bar for recall on a tool failure; unset, it stays the old min_score + 0.2.
func (e *Engine) errorMinScore() float64 {
	if e.cfg.ErrorMinScore > 0 {
		return e.cfg.ErrorMinScore
	}
	return e.cfg.MinScore + 0.2
}

// autoScope is the scope of automatic injection: memories tired by use and stale todos stay out.
func (e *Engine) autoScope(projectID int64) store.Scope {
	return store.Scope{ProjectID: projectID, Fatigue: e.cfg.FatigueAfter, ShowsPerUse: e.cfg.ShowsPerUse,
		TodoBefore: todoBefore(e.cfg.TodoTTLDays)}
}

func todoBefore(days int) int64 {
	if days <= 0 {
		return 0
	}
	return time.Now().Add(-time.Duration(days) * 24 * time.Hour).UnixMilli()
}

// stale reports whether a todo is too old to inject automatically: created before the cutoff and
// not used since. Same rule as Scope.filters.
func stale(m *store.Memory, before int64) bool {
	return before > 0 && m.Type == "todo" && m.CreatedAt < before && m.LastUsedAt < before
}

// tired reports whether automatic recall skips a memory shown Fatigue times without proving
// useful: never used, or with more than ShowsPerUse shows per use. Same rule as Scope.filters;
// decisions and preferences are exempt.
func tired(m *store.Memory, scope store.Scope) bool {
	if scope.Fatigue <= 0 || m.InjectCount < scope.Fatigue || m.Type == "decision" || m.Type == "preference" {
		return false
	}
	if m.UseCount == 0 {
		return true
	}
	return scope.ShowsPerUse > 0 && m.UseCount*scope.ShowsPerUse < m.InjectCount
}

func pick(hits []Scored, seen map[int64]bool, minScore float64, limit int) []Scored {
	var out []Scored
	for _, h := range hits {
		if len(out) >= limit {
			break
		}
		// A zero score means the memory was scaled out entirely (recall.imported_weight = 0);
		// min_score may legitimately be 0 too, so filter it explicitly.
		if seen[h.Mem.ID] || h.Score <= 0 || h.Score < minScore {
			continue
		}
		out = append(out, h)
	}
	return out
}

func (e *Engine) sessionStart(ctx context.Context, req Request, seen map[int64]bool) (Result, error) {
	var b strings.Builder
	var items []store.Injection
	budget := e.cfg.StartTokens * 4 // chars
	fmt.Fprintf(&b, "# amem memory: %s\n", req.ProjectName)

	if lists, err := e.st.WorkLists(ctx, req.ProjectID, "", false); err == nil && len(lists) > 0 {
		b.WriteString("Open work:\n")
		for _, l := range lists {
			line := "- " + l.List
			if st := compactFields(l.State); st != "" {
				line += ": " + st
			}
			b.WriteString(clip(line, 200) + "\n")
			for _, it := range l.Items {
				if b.Len() > budget/2 {
					break
				}
				b.WriteString(clip("  - "+it.Task+" "+compactFields(it.Fields), 160) + "\n")
			}
			if b.Len() > budget/2 {
				break
			}
		}
	}
	if su, err := e.st.LatestSummary(ctx, req.ProjectID, req.SessionID); err == nil && su != nil {
		fmt.Fprintf(&b, "Last session (%s): %s", time.UnixMilli(su.CreatedAt).Format("2006-01-02"), clip(oneLine(su.Request), 160))
		if su.Completed != "" {
			b.WriteString(" | done: " + clip(oneLine(su.Completed), 200))
		}
		if su.NextSteps != "" {
			b.WriteString(" | next: " + clip(oneLine(su.NextSteps), 200))
		}
		b.WriteString("\n")
	}
	durable, err := e.st.Durable(ctx, e.autoScope(req.ProjectID), 30)
	if err != nil {
		return Result{}, err
	}
	// Below weight 1 imported memories may be demoted away entirely, so overfetch recent
	// candidates: the native tail beyond the regular limit has to be able to fill the slots.
	recentLimit := 10
	if e.cfg.ImportedWeight < 1 {
		recentLimit *= 3
	}
	recent, err := e.st.Recent(ctx, e.autoScope(req.ProjectID), recentLimit)
	if err != nil {
		return Result{}, err
	}
	header := false
	// Demote after the merge: demoting each list separately would keep imported durable
	// memories ahead of native recent ones.
	for _, m := range e.demoteImported(append(durable, recent...)) {
		if seen[m.ID] || slices.ContainsFunc(items, func(i store.Injection) bool { return i.MemoryID == m.ID }) {
			continue
		}
		line := Line(m)
		if b.Len()+len(line) > budget {
			break
		}
		if !header {
			b.WriteString("Key memories:\n")
			header = true
		}
		b.WriteString(line + "\n")
		items = append(items, store.Injection{MemoryID: m.ID, Tokens: len(line) / 4})
	}
	if b.Len() < 40 {
		return Result{}, nil
	}
	b.WriteString("Search: memory_search(query) · Full records: memory_get(ids)\n")
	return Result{Trigger: "session_start", Text: wrap(b.String()), Items: items}, nil
}

// compacted puts a compaction marker before the result's injections: what was injected
// earlier left the model's context with the compaction, so recall may show it again.
func compacted(res Result, err error) (Result, error) {
	if err != nil {
		return res, err
	}
	res.Items = append([]store.Injection{{MemoryID: store.CompactMarker}}, res.Items...)
	res.Trigger = cmp.Or(res.Trigger, "compact")
	return res, nil
}

// sessionState re-injects what the current session already learned (after compaction or resume).
func (e *Engine) sessionState(ctx context.Context, req Request) (Result, error) {
	mems, err := e.st.SessionMemories(ctx, req.SessionID, 20)
	if err != nil {
		return Result{}, err
	}
	prompts, _ := e.st.SessionPrompts(ctx, req.SessionID, 50)
	var b strings.Builder
	budget := e.cfg.CompactTokens * 4
	b.WriteString("# amem: state of this session before compaction\n")
	if n := len(prompts); n > 0 {
		b.WriteString("Requests so far:\n")
		for _, p := range prompts[max(0, n-4):] {
			b.WriteString("- " + clip(oneLine(p), 200) + "\n")
		}
	}
	var items []store.Injection
	if len(mems) > 0 {
		b.WriteString("Recorded in this session:\n")
	}
	for _, m := range mems {
		if stale(m, todoBefore(e.cfg.TodoTTLDays)) {
			continue
		}
		line := Line(m)
		if b.Len()+len(line) > budget {
			break
		}
		b.WriteString(line + "\n")
		items = append(items, store.Injection{MemoryID: m.ID, Tokens: len(line) / 4})
	}
	if lists, err := e.st.WorkLists(ctx, req.ProjectID, "", false); err == nil {
		for _, l := range lists {
			for _, it := range l.Items {
				line := clip("- todo "+l.List+": "+it.Task+" "+compactFields(it.Fields), 160)
				if b.Len()+len(line) > budget {
					break
				}
				b.WriteString(line + "\n")
			}
		}
	}
	if len(prompts) == 0 && len(mems) == 0 {
		return Result{}, nil
	}
	return Result{Trigger: "compact", Text: wrap(b.String()), Items: items}, nil
}

func render(trigger, title string, picked []Scored) Result {
	if len(picked) == 0 {
		return Result{}
	}
	var b strings.Builder
	b.WriteString("[amem] " + title + " (full record: memory_get ids):\n")
	items := make([]store.Injection, 0, len(picked))
	for _, p := range picked {
		line := Line(p.Mem)
		b.WriteString(line + "\n")
		items = append(items, store.Injection{MemoryID: p.Mem.ID, Tokens: len(line) / 4})
	}
	return Result{Trigger: trigger, Text: wrap(b.String()), Items: items}
}

// Line is the index format: id, type, title, and what the full record costs.
func Line(m *store.Memory) string {
	scope := ""
	if m.ProjectID == 0 {
		scope = " (global)"
	}
	return fmt.Sprintf("#%d %s%s: %s (~%dt)", m.ID, m.Type, scope, clip(oneLine(m.Title), 140), m.Tokens())
}

func wrap(s string) string {
	return "<amem-context>\n" + strings.TrimRight(s, "\n") + "\n</amem-context>"
}

func typeWeight(t string) float64 {
	switch t {
	case "gotcha":
		return 1.25
	case "decision", "preference":
		return 1.2
	case "bugfix":
		return 1.1
	case "change":
		return 0.9
	case "discovery":
		return 0.85
	}
	return 1
}

// recency decays situational memories (half-life 30 days, floor 0.5); durable ones never decay.
func recency(m *store.Memory) float64 {
	switch m.Type {
	case "decision", "gotcha", "preference":
		return 1
	}
	days := float64(time.Now().UnixMilli()-m.CreatedAt) / 86_400_000
	return 0.5 + 0.5*math.Exp(-days*math.Ln2/30)
}

// originWeight scales down imported memories during automatic recall (recall.imported_weight);
// explicit search ranks them like any other memory.
func (e *Engine) originWeight(m *store.Memory, scope store.Scope) float64 {
	if scope.Auto && m.Imported() {
		return e.cfg.ImportedWeight
	}
	return 1
}

// demoteImported applies recall.imported_weight to a list that has no score: below 1 imported
// memories move behind the others, at 0 they are left out.
func (e *Engine) demoteImported(mems []*store.Memory) []*store.Memory {
	if e.cfg.ImportedWeight >= 1 {
		return mems
	}
	out := make([]*store.Memory, 0, len(mems))
	var imported []*store.Memory
	for _, m := range mems {
		if m.Imported() {
			imported = append(imported, m)
		} else {
			out = append(out, m)
		}
	}
	if e.cfg.ImportedWeight > 0 {
		out = append(out, imported...)
	}
	return out
}

// usage rewards memories that proved useful and penalizes ones shown often but never used.
func usage(m *store.Memory) float64 {
	bonus := 1 + 0.15*math.Log1p(float64(m.UseCount))
	waste := max(0, m.InjectCount-3*m.UseCount)
	return max(0.5, bonus/(1+0.08*float64(waste)))
}

// FilePaths extracts file paths from a tool call input (Read/Edit/Write and friends).
func FilePaths(t *event.Tool) []string {
	if t == nil || len(t.Input) == 0 {
		return nil
	}
	var in map[string]json.RawMessage
	if json.Unmarshal(t.Input, &in) != nil {
		return nil
	}
	var out []string
	for _, k := range []string{"file_path", "path", "notebook_path", "filePath", "absolute_path"} {
		var s string
		if v, ok := in[k]; ok && json.Unmarshal(v, &s) == nil && s != "" && strings.ContainsAny(s, "/.") {
			out = append(out, s)
		}
	}
	var list []string
	if v, ok := in["filePaths"]; ok && json.Unmarshal(v, &list) == nil {
		out = append(out, list...)
	}
	return out
}

func errorQuery(t *event.Tool) string {
	if t == nil {
		return ""
	}
	var cmd struct {
		Command string `json:"command"`
	}
	_ = json.Unmarshal(t.Input, &cmd)
	out := t.Output
	if len(out) > 600 {
		out = out[len(out)-600:]
	}
	return strings.TrimSpace(t.Error + " " + out + " " + clip(cmd.Command, 200))
}

func compactFields(m map[string]any) string {
	var parts []string
	for _, k := range slices.Sorted(func(yield func(string) bool) {
		for k := range m {
			if k != "task" && !yield(k) {
				return
			}
		}
	}) {
		parts = append(parts, fmt.Sprintf("%s=%v", k, m[k]))
	}
	return strings.Join(parts, " ")
}

// oneLine collapses whitespace and drops control characters, so stored text (terminal
// output with escapes, say) cannot break the formatting it is printed into.
func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if !strings.ContainsFunc(s, unicode.IsControl) {
		return s
	}
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
}

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

func shortPath(p string) string {
	parts := strings.Split(p, "/")
	if len(parts) > 2 {
		return strings.Join(parts[len(parts)-2:], "/")
	}
	return p
}

func clamp01(v float64) float64 { return max(0, min(1, v)) }

// ANSI styles for the session-start summary. Claude Code renders them in a hook's
// systemMessage; adapters for runtimes that print escapes literally strip them.
const (
	ansiReset   = "\x1b[0m"
	ansiBold    = "\x1b[1m"
	ansiDim     = "\x1b[2m"
	ansiRed     = "\x1b[31m"
	ansiGreen   = "\x1b[32m"
	ansiYellow  = "\x1b[33m"
	ansiBlue    = "\x1b[34m"
	ansiMagenta = "\x1b[35m"
	ansiCyan    = "\x1b[36m"
)

var typeColor = map[string]string{
	"decision":   ansiBlue,
	"bugfix":     ansiRed,
	"gotcha":     ansiYellow,
	"change":     ansiGreen,
	"discovery":  ansiCyan,
	"preference": ansiMagenta,
	"todo":       ansiMagenta,
}

// painter wraps text in an ANSI style, or returns it as is when color is off.
type painter bool

func (p painter) paint(style, s string) string {
	if !p || style == "" || s == "" {
		return s
	}
	return style + s + ansiReset
}

// startSummary is what the user sees when a session starts: what amem knows about this
// project, in a few lines.
func (e *Engine) startSummary(ctx context.Context, req Request) string {
	nMem, nSess, err := e.st.ProjectCounts(ctx, req.ProjectID)
	if err != nil || nMem == 0 {
		return ""
	}
	p := painter(e.cfg.StartSummaryColor)
	dot := p.paint(ansiDim, "·")
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s %s %s %s", p.paint(ansiBold+ansiCyan, "amem"), dot, p.paint(ansiBold, oneLine(req.ProjectName)), dot,
		p.paint(ansiDim, fmt.Sprintf("%d memories from %d sessions", nMem, nSess)))
	if su, err := e.st.LatestSummary(ctx, req.ProjectID, req.SessionID); err == nil && su != nil {
		fmt.Fprintf(&b, "\n%s %s: %s", p.paint(ansiYellow, "last session"),
			p.paint(ansiDim, time.UnixMilli(su.CreatedAt).Format("02.01 15:04")), clip(oneLine(su.Request), 110))
		if su.Completed != "" {
			b.WriteString("\n  " + p.paint(ansiGreen, "done:") + " " + clip(oneLine(su.Completed), 120))
		}
		if su.NextSteps != "" {
			b.WriteString("\n  " + p.paint(ansiMagenta, "next:") + " " + clip(oneLine(su.NextSteps), 120))
		}
	}
	if lists, err := e.st.WorkLists(ctx, req.ProjectID, "", false); err == nil && len(lists) > 0 {
		var parts []string
		for _, l := range lists {
			open := 0
			for _, it := range l.Items {
				if st, _ := it.Fields["status"].(string); st != "done" && st != "dropped" {
					open++
				}
			}
			if open > 0 {
				parts = append(parts, fmt.Sprintf("%s (%d)", oneLine(l.List), open))
			}
		}
		if len(parts) > 0 {
			b.WriteString("\n" + p.paint(ansiYellow, "open work:") + " " + clip(strings.Join(parts, ", "), 120))
		}
	}
	// The summary lists what is new, so stale todos stay out; fatigue does not apply to it.
	recent, err := e.st.Recent(ctx, store.Scope{ProjectID: req.ProjectID, TodoBefore: todoBefore(e.cfg.TodoTTLDays)}, max(e.cfg.StartSummaryItems, 1))
	if err == nil && len(recent) > 0 {
		b.WriteString("\n" + p.paint(ansiDim, "recent:"))
		for _, m := range recent {
			fmt.Fprintf(&b, "\n  %s %s %s %s %s", p.paint(ansiDim, fmt.Sprintf("#%d", m.ID)),
				p.paint(ansiDim, time.UnixMilli(m.CreatedAt).Format("02.01")), p.paint(typeColor[m.Type], m.Type), dot,
				clip(oneLine(m.Title), 90))
		}
	}
	// New memories are not being written: say so where the user will see it.
	if since, _ := e.st.PendingSince(ctx); e.st.ObserverHealth(ctx).Down(time.Now(), since) {
		fmt.Fprintf(&b, "\n%s", p.paint(ansiRed, "warning: new memories are not being saved since "+
			time.UnixMilli(since).Format("15:04")+" - run `amem doctor`"))
	}
	return b.String()
}
