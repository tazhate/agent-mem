// Package observer turns raw captured events into memories. It batches per turn instead of per
// tool call, filters noise before the LLM sees anything, asks for JSON by schema, and lets the
// model replace outdated memories instead of piling up new ones.
package observer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tazhate/agent-mem/internal/config"
	"github.com/tazhate/agent-mem/internal/event"
	"github.com/tazhate/agent-mem/internal/provider"
	"github.com/tazhate/agent-mem/internal/recall"
	"github.com/tazhate/agent-mem/internal/redact"
	"github.com/tazhate/agent-mem/internal/store"
)

type kick struct {
	session string
	kind    event.Kind
}

type Observer struct {
	st      *store.Store
	cfg     config.ObserverConfig
	dataDir string
	rec     *recall.Engine
	log     *slog.Logger
	kicks   chan kick
	prov    provider.Provider
	provMu  sync.Mutex
	provErr time.Time
	hp      *health

	// bmu guards backoff, fails and outages, which are read on every process and summarize.
	// Health has its own lock and never holds it while calling into the observer, so the two
	// are never taken together.
	bmu     sync.Mutex
	backoff map[string]time.Time
	fails   map[string]int
	// outages counts a key's retryable failures in a row, for the exponential wait: fails is
	// left to the batches the model keeps rejecting, which alone may be given up.
	outages map[string]int
	// now is the clock of the retry waits; tests move it, production uses time.Now.
	now func() time.Time
	// red masks secrets in what the model writes back; captured input is already clean, but
	// a model with tools (codex, gemini presets) can read files and quote them.
	red *redact.Redactor
}

func New(st *store.Store, cfg config.ObserverConfig, rec *recall.Engine, log *slog.Logger) *Observer {
	o := &Observer{st: st, cfg: cfg, dataDir: config.Home(), rec: rec, log: log, kicks: make(chan kick, 256),
		backoff: map[string]time.Time{}, fails: map[string]int{}, outages: map[string]int{}, now: time.Now}
	o.hp = newHealth(context.Background(), st, log, func(h store.ObserverHealth) {
		if err := st.SaveObserverHealth(context.Background(), h); err != nil {
			log.Warn("observer health store", "err", err)
		}
	})
	o.hp.now = func() time.Time { return o.now() }
	return o
}

// SetDataDir places provider runtime files under the configured data directory.
func (o *Observer) SetDataDir(dir string) {
	if dir != "" {
		o.dataDir = dir
	}
}

// SetRedactor masks secrets in model output before it is stored.
func (o *Observer) SetRedactor(r *redact.Redactor) { o.red = r }

// Health is the provider state for `amem doctor` and the session-start summary.
func (o *Observer) Health() store.ObserverHealth { return o.hp.snapshot() }

func (o *Observer) clean(v string) string {
	if o.red == nil {
		return v
	}
	return o.red.Clean(v)
}

// SetProvider overrides provider construction (tests, `amem observe --dry-run`).
func (o *Observer) SetProvider(p provider.Provider) { o.prov = p }

func (o *Observer) Kick(session string, kind event.Kind) {
	select {
	case o.kicks <- kick{session, kind}:
	default: // the periodic scan will pick it up
	}
}

func (o *Observer) Run(ctx context.Context) {
	t := time.NewTicker(15 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case k := <-o.kicks:
			switch k.kind {
			case event.TurnEnd, event.SubagentStop, event.Compact:
				o.process(ctx, k.session, false)
			case event.SessionEnd:
				o.process(ctx, k.session, true)
				o.summarize(ctx, k.session)
			}
		case <-t.C:
			o.scan(ctx)
		}
	}
}

func (o *Observer) provider(ctx context.Context) (provider.Provider, error) {
	o.provMu.Lock()
	defer o.provMu.Unlock()
	if o.prov != nil {
		return o.prov, nil
	}
	if time.Since(o.provErr) < 5*time.Minute {
		return nil, fmt.Errorf("observer provider unavailable")
	}
	ch, err := provider.NewChainWithDataDir(ctx, o.cfg.Providers, o.dataDir)
	if err == nil {
		ch.Timeout = o.cfg.Timeout.Duration
	}
	if err != nil {
		o.provErr = time.Now()
		o.log.Warn("observer has no provider; events stay queued", "err", err)
		return nil, err
	}
	o.prov = ch
	o.log.Info("observer provider ready", "chain", ch.Name())
	return ch, nil
}

// scan flushes sessions that went idle or grew large, and summarizes finished sessions.
func (o *Observer) scan(ctx context.Context) {
	ids, err := o.st.SessionsWithPending(ctx)
	if err != nil {
		o.log.Warn("observer scan", "err", err)
		return
	}
	for _, sid := range ids {
		if ctx.Err() != nil {
			return
		}
		o.process(ctx, sid, false)
	}
	idle := time.Now().Add(-15 * time.Minute).UnixMilli()
	done, err := o.st.UnsummarizedSessions(ctx, idle, 3)
	if err != nil {
		o.log.Warn("observer summary scan", "err", err)
		return
	}
	for _, sid := range done {
		o.summarize(ctx, sid)
	}
}

// process sends complete turns of a session to the LLM. force also takes an unfinished turn.
func (o *Observer) process(ctx context.Context, sid string, force bool) {
	if !o.cfg.Enabled || o.waiting(sid) {
		return
	}
	evs, err := o.st.PendingEvents(ctx, sid, 2000)
	if err != nil || len(evs) == 0 {
		return
	}
	idle := time.Since(time.UnixMilli(evs[len(evs)-1].TS)) > o.cfg.IdleFlush.Duration
	cut := lastTurnEnd(evs)
	switch {
	case force || idle:
		cut = len(evs)
	case cut == 0 && (len(evs) >= o.cfg.BatchEvents || size(evs) >= o.cfg.BatchChars):
		cut = len(evs) // a long turn: do not wait for its end
	}
	if cut == 0 {
		return
	}
	batch := evs[:cut]
	idsByTurn := map[int][]int64{}
	for _, e := range batch {
		idsByTurn[e.Turn] = append(idsByTurn[e.Turn], e.ID)
	}
	turns := buildTurns(batch)
	kept := map[int]bool{}
	for _, t := range turns {
		kept[t.n] = true
	}
	// Turns with nothing worth sending (noise, private) are done right away.
	var dropped []int64
	for n, ids := range idsByTurn {
		if !kept[n] {
			dropped = append(dropped, ids...)
		}
	}
	if err := o.st.MarkProcessed(ctx, dropped); err != nil {
		o.log.Warn("mark processed", "err", err)
		return
	}
	if len(turns) == 0 {
		return
	}
	sess, err := o.st.GetSession(ctx, sid)
	if err != nil {
		o.log.Warn("observer session", "session", sid, "err", err)
		return
	}
	prov, err := o.provider(ctx)
	if err != nil {
		return
	}
	for _, chunk := range chunks(turns, o.cfg.BatchChars) {
		if err := o.observe(ctx, prov, sess, sid, chunk); err != nil {
			if o.fail(sid, err) {
				// Give up on this chunk (e.g. a turn the model keeps rejecting) so the session's
				// later work is not blocked behind it forever.
				var skipped []int64
				for _, t := range chunk {
					skipped = append(skipped, idsByTurn[t.n]...)
				}
				_ = o.st.MarkProcessed(ctx, skipped)
				o.log.Error("observer gave up on a batch", "session", sid, "events", len(skipped), "err", err)
			}
			return
		}
		// Mark each chunk as soon as it is stored: a later failure must not resend it and
		// produce differently worded duplicates.
		var done []int64
		for _, t := range chunk {
			done = append(done, idsByTurn[t.n]...)
		}
		if err := o.st.MarkProcessed(ctx, done); err != nil {
			o.log.Warn("mark processed", "err", err)
			return
		}
	}
	o.forget(sid)
}

// errPaused is returned while the provider is paused: the batch stays queued untouched.
var errPaused = errors.New("observer provider paused")

// errCutOff marks a call that ended because the daemon's own context was cancelled, not because
// the provider answered. Such a call says nothing about the provider.
var errCutOff = errors.New("observer call cut off")

// call runs one provider request and records how the provider behaved.
func (o *Observer) call(ctx context.Context, prov provider.Provider, key string, req provider.Request) (json.RawMessage, error) {
	if o.hp.blocked() {
		return nil, errPaused
	}
	raw, err := prov.Complete(ctx, req)
	if err != nil {
		if ctx.Err() != nil {
			// Not a provider verdict: release the probe, change nothing else.
			o.hp.done()
			return nil, fmt.Errorf("%w: %w", errCutOff, err)
		}
		opened := o.hp.failed(key, err)
		if opened {
			// This call opened the pause, which now sets the pace. The retry waits it replaces
			// are dropped here, before fail could add one for this key on top of the pause.
			o.dropOutageWaits()
		}
		return nil, err
	}
	if o.hp.ok() {
		// A success ended the pause: the retry waits from before it must not keep their
		// sessions back now that the provider answers.
		o.dropOutageWaits()
	}
	return raw, nil
}

func (o *Observer) observe(ctx context.Context, prov provider.Provider, sess store.Session, sid string, turns []turn) error {
	proj, _ := o.st.ProjectByID(ctx, sess.ProjectID)
	existing := o.related(ctx, sess.ProjectID, turns)
	user := renderBatch(proj.Name, turns, existing)
	start := time.Now()
	raw, err := o.call(ctx, prov, sid, provider.Request{
		System: systemPrompt(o.cfg.Language), User: user, Schema: memorySchema, SchemaName: "memories", MaxTokens: 4096,
	})
	if err != nil {
		return err
	}
	var out struct {
		Memories *[]draft `json:"memories"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return fmt.Errorf("decode observer output: %w", err)
	}
	// {} or {"memories": null} is not an answer (fallback providers without schema
	// enforcement return those); only an explicit list, possibly empty, completes a batch.
	if out.Memories == nil {
		return fmt.Errorf("observer output has no memories list: %.200s", raw)
	}
	drafts := *out.Memories
	// The project may have been merged into another one while the model was answering.
	if cur, err := o.st.GetSession(ctx, sess.ID); err == nil {
		sess.ProjectID = cur.ProjectID
	}
	shown := map[int64]bool{}
	for _, m := range existing {
		shown[m.ID] = true
	}
	stored := 0
	lastTurn := turns[len(turns)-1]
	for _, d := range drafts {
		m := d.memory(sess, lastTurn, o.clean)
		if m == nil {
			continue
		}
		id, created, err := o.st.InsertMemory(ctx, m)
		if err != nil {
			return err
		}
		if !created {
			continue
		}
		stored++
		var old []int64
		for _, r := range d.Replaces {
			if shown[r] {
				old = append(old, r)
			}
		}
		if len(old) > 0 {
			if err := o.st.Supersede(ctx, id, old); err != nil {
				return err
			}
		}
	}
	o.log.Info("observed", "session", sess.ID, "turns", len(turns), "chars", len(user), "memories", stored,
		"took", time.Since(start).Round(time.Millisecond))
	return nil
}

// related finds existing memories the batch may update: same files, then text similarity.
func (o *Observer) related(ctx context.Context, projectID int64, turns []turn) []*store.Memory {
	var files []string
	var text strings.Builder
	for _, t := range turns {
		text.WriteString(t.prompt + " ")
		files = append(files, t.files...)
	}
	sc := store.Scope{ProjectID: projectID}
	out, _ := o.st.ByFiles(ctx, uniq(files), sc, 5)
	if hits, err := o.rec.Search(ctx, text.String(), sc, 5); err == nil {
		for _, h := range hits {
			if len(out) >= 8 {
				break
			}
			if !slices.ContainsFunc(out, func(m *store.Memory) bool { return m.ID == h.Mem.ID }) && h.Rel > 0.2 {
				out = append(out, h.Mem)
			}
		}
	}
	return out
}

// maxFailures is how many consecutive failures a session's batch or summary gets before it
// is skipped.
const maxFailures = 6

// fail records a failure and reports whether to give up. Only output the model keeps getting
// wrong is skipped, after its own exponential backoff. Outages (rate limits, network, provider
// down, timeouts) never give up, and back off per key too: until the provider pause opens, this
// key's next try is the only thing that holds its calls back. Once the pause is open it owns
// the timing, so no session carries a wait of its own into the recovery.
func (o *Observer) fail(key string, err error) bool {
	if errors.Is(err, errPaused) || errors.Is(err, errCutOff) {
		return false // nothing was attempted and nothing is logged: the pause has its own lines
	}
	outage := retryable(err)
	if outage && o.hp.paused() {
		o.log.Warn("observer call failed; the provider pause decides when to retry", "key", key, "err", err)
		return false
	}
	o.bmu.Lock()
	n := 1
	if outage {
		o.outages[key]++
		n = o.outages[key]
	} else {
		o.fails[key]++
		n = o.fails[key]
	}
	if !outage && n >= maxFailures {
		delete(o.fails, key)
		delete(o.backoff, key)
		o.bmu.Unlock()
		return true
	}
	wait := min(time.Duration(1<<min(n, 6))*30*time.Second, 30*time.Minute)
	o.backoff[key] = o.now().Add(wait)
	o.bmu.Unlock()
	o.log.Warn("observer call failed; will retry", "key", key, "retry_in", wait, "err", err)
	return false
}

// forget clears a key's failures once it has gone through.
func (o *Observer) forget(key string) {
	o.bmu.Lock()
	defer o.bmu.Unlock()
	delete(o.fails, key)
	delete(o.outages, key)
	delete(o.backoff, key)
}

// dropOutageWaits forgets the retry waits of retryable failures: the provider is back, or the
// pause has taken over the timing. Counts of batches the model keeps rejecting stay, or one bad
// batch would get six more tries after every pause.
func (o *Observer) dropOutageWaits() {
	o.bmu.Lock()
	defer o.bmu.Unlock()
	clear(o.outages)
	maps.DeleteFunc(o.backoff, func(key string, _ time.Time) bool { return o.fails[key] == 0 })
}

// waiting reports whether the key is still waiting out its last failure.
func (o *Observer) waiting(key string) bool {
	o.bmu.Lock()
	defer o.bmu.Unlock()
	return o.now().Before(o.backoff[key])
}

func (o *Observer) summarize(ctx context.Context, sid string) {
	if !o.cfg.Enabled {
		return
	}
	key := "summary:" + sid
	if o.waiting(key) {
		return
	}
	prompts, err := o.st.SessionPrompts(ctx, sid, 100)
	if err != nil || len(prompts) == 0 {
		_ = o.st.MarkSummarized(ctx, sid)
		return
	}
	sess, err := o.st.GetSession(ctx, sid)
	if err != nil {
		return
	}
	mems, _ := o.st.SessionMemories(ctx, sid, 40)
	last, _ := o.st.LastAssistant(ctx, sid)
	prov, err := o.provider(ctx)
	if err != nil {
		return
	}
	var b strings.Builder
	b.WriteString("USER REQUESTS IN THIS SESSION:\n")
	for _, p := range prompts {
		b.WriteString("- " + clip(oneLine(p), 400) + "\n")
	}
	if len(mems) > 0 {
		b.WriteString("\nMEMORIES RECORDED:\n")
		for _, m := range slices.Backward(mems) {
			b.WriteString("- " + m.Type + ": " + m.Title + "\n")
		}
	}
	if last != "" {
		b.WriteString("\nLAST ASSISTANT MESSAGE:\n" + clip(last, 3000) + "\n")
	}
	raw, err := o.call(ctx, prov, key, provider.Request{System: summaryPrompt(o.cfg.Language), User: b.String(), Schema: summarySchema, SchemaName: "summary", MaxTokens: 2048})
	var su store.Summary
	if err == nil {
		err = json.Unmarshal(raw, &su)
	}
	if err != nil {
		if o.fail(key, err) {
			// Stop retrying this session; without this a bad session costs one LLM call per scan.
			_ = o.st.MarkSummarized(ctx, sid)
		}
		return
	}
	o.forget(key)
	if cur, err := o.st.GetSession(ctx, sid); err == nil {
		sess.ProjectID = cur.ProjectID // may have been merged while the model was answering
	}
	su.SessionID, su.ProjectID, su.ID = sid, sess.ProjectID, 0
	su.CreatedAt = sess.LastEventAt
	for _, f := range []*string{&su.Request, &su.Investigated, &su.Learned, &su.Completed, &su.NextSteps, &su.Notes} {
		*f = o.clean(*f)
	}
	if err := o.st.InsertSummary(ctx, &su); err != nil {
		o.log.Warn("summary store", "err", err)
		return
	}
	o.log.Info("summarized", "session", sid)
}

type draft struct {
	Type     string   `json:"type"`
	Title    string   `json:"title"`
	Body     string   `json:"body"`
	Facts    []string `json:"facts"`
	Files    []string `json:"files"`
	Replaces []int64  `json:"replaces"`
}

func (d draft) memory(sess store.Session, t turn, clean func(string) string) *store.Memory {
	d.Title, d.Body = clean(d.Title), clean(d.Body)
	for _, l := range [][]string{d.Facts, d.Files} {
		for i := range l {
			l[i] = clean(l[i])
		}
	}
	title := clip(oneLine(d.Title), 120)
	if title == "" {
		return nil
	}
	typ := strings.ToLower(strings.TrimSpace(d.Type))
	if !store.ValidType(typ) {
		typ = "discovery"
	}
	m := &store.Memory{
		ProjectID: sess.ProjectID, SessionID: sess.ID, Turn: t.n, Type: typ, Title: title,
		Body: clip(strings.TrimSpace(d.Body), 1500), Facts: clipList(d.Facts, 10, 300), Files: clipList(d.Files, 20, 400),
		CreatedAt: t.endTS, Origin: "observer",
	}
	return m
}

var memorySchema = map[string]any{
	"type":                 "object",
	"additionalProperties": false,
	"required":             []string{"memories"},
	"properties": map[string]any{
		"memories": map[string]any{
			"type": "array",
			"items": map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"type", "title", "body", "facts", "files", "replaces"},
				"properties": map[string]any{
					"type":     map[string]any{"type": "string", "enum": store.Types},
					"title":    map[string]any{"type": "string"},
					"body":     map[string]any{"type": "string"},
					"facts":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"files":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"replaces": map[string]any{"type": "array", "items": map[string]any{"type": "integer"}},
				},
			},
		},
	},
}

var summarySchema = map[string]any{
	"type":                 "object",
	"additionalProperties": false,
	"required":             []string{"request", "investigated", "learned", "completed", "next_steps"},
	"properties": map[string]any{
		"request":      map[string]any{"type": "string"},
		"investigated": map[string]any{"type": "string"},
		"learned":      map[string]any{"type": "string"},
		"completed":    map[string]any{"type": "string"},
		"next_steps":   map[string]any{"type": "string"},
	},
}

func systemPrompt(lang string) string {
	return `You maintain long-term memory for an AI coding agent. You read what the agent and the user did in one or more turns of a work session and record what future sessions should know. You never talk to the agent; you only return JSON.

Memory types:
- decision: a choice and its reason ("use X because Y; rejected Z because W")
- bugfix: what broke, the root cause, the fix
- gotcha: a trap, surprising behavior, environment quirk or constraint that will bite again
- change: what was built, changed, deployed or configured, and where
- discovery: how something works (architecture, data flow, where things live) that took effort to learn
- preference: how the user wants things done in this project (style, tools, process). Rules already written in the user's instruction files (CLAUDE.md, AGENTS.md) are not news: skip them
- todo: work explicitly left for later

Rules:
- Record durable facts, not narration. Good: "SessionStart hook needs timeout >= 60s: npm install there takes ~40s". Bad: "The agent analyzed the hook configuration".
- Skip noise: routine reads and listings, status checks, attempts that taught nothing, anything already covered by EXISTING MEMORIES.
- One memory per distinct insight, 0-5 per batch. An empty list is a good answer for routine work.
- title: at most 80 characters, specific and searchable (names, error strings, file names, versions).
- body: 1-4 sentences that include the why.
- facts: short atomic statements with concrete values (paths, versions, numbers, commands, error text).
- files: the paths the memory is about.
- If an EXISTING MEMORY is now wrong or outdated, put its id into "replaces" of the memory that supersedes it.
- When an EXISTING todo was done, record what was done (as a change) and put that todo's id into its "replaces".
- Never copy secrets, tokens or passwords.
- Write titles, bodies and facts in ` + lang + `. Keep code, paths, commands and error messages verbatim.`
}

func summaryPrompt(lang string) string {
	return `You write a short handoff summary of one AI coding session for the next session. Fields:
request: what the user wanted (1 sentence); investigated: what was examined; learned: key findings;
completed: what was actually done; next_steps: what remains, or empty. Each field at most 3 sentences,
concrete (names, files, results). Write in ` + lang + `.`
}

func uniq(s []string) []string {
	slices.Sort(s)
	return slices.Compact(s)
}

func clipList(s []string, n, each int) []string {
	var out []string
	for _, v := range s {
		if v = strings.TrimSpace(v); v != "" && len(out) < n {
			out = append(out, clip(v, each))
		}
	}
	return out
}

func retryable(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	// A fallback chain joins its members' errors: one provider that is only down (the rest
	// misconfigured, say) is enough to keep the batch.
	if pe, ok := err.(*provider.Error); ok {
		return pe.Retryable || retryable(pe.Err)
	}
	switch u := err.(type) {
	case interface{ Unwrap() []error }:
		return slices.ContainsFunc(u.Unwrap(), retryable)
	case interface{ Unwrap() error }:
		return retryable(u.Unwrap())
	}
	return false
}
