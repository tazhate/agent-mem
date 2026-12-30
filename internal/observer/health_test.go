package observer

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tazhate/agent-mem/internal/config"
	"github.com/tazhate/agent-mem/internal/provider"
	"github.com/tazhate/agent-mem/internal/recall"
	"github.com/tazhate/agent-mem/internal/store"
)

// outage is a provider that fails while its error function returns one.
type outage struct {
	got  int
	fail func() error
}

func (o *outage) Name() string { return "outage" }
func (o *outage) Complete(context.Context, provider.Request) (json.RawMessage, error) {
	o.got++
	if err := o.fail(); err != nil {
		return nil, err
	}
	return json.RawMessage(`{"memories":[]}`), nil
}

var down = &provider.Error{Provider: "claude-cli", Retryable: true, Err: context.DeadlineExceeded}

// recorder collects log lines so tests can count them.
type recorder struct {
	mu    sync.Mutex
	lines []string
}

func (r *recorder) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lines = append(r.lines, string(p))
	return len(p), nil
}

func (r *recorder) count(msg string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, l := range r.lines {
		if strings.Contains(l, msg) {
			n++
		}
	}
	return n
}

func newTestObserver(t *testing.T, p provider.Provider) (*Observer, *recorder) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	rec := &recorder{}
	o := New(st, config.Default().Observer, recall.New(st, config.Default().Recall, nil), slog.New(slog.NewTextHandler(rec, nil)))
	o.SetProvider(p)
	return o, rec
}

// advance moves the clock d further from where it is now. Health and retry waits share it.
func (o *Observer) advance(d time.Duration) {
	base := o.now()
	o.now = func() time.Time { return base.Add(d) }
}

// jumpAt sets the clock to a fixed moment.
func (o *Observer) jumpAt(t time.Time) {
	o.now = func() time.Time { return t }
}

// seedSession writes one finished turn for a session.
func seedSession(t *testing.T, st *store.Store, sid string) {
	t.Helper()
	ctx := t.Context()
	pid, _ := st.EnsureProject(ctx, "/r/.git", "r", "/r")
	now := time.Now().UnixMilli()
	if err := st.Write(ctx, func(tx *sql.Tx) error {
		st.TouchSession(ctx, tx, sid, "claude-code", sid, pid, "/r", "", true, now)
		st.InsertEvent(ctx, tx, store.EventRow{SessionID: sid, Turn: 1, Kind: "prompt", Input: "do the thing " + sid, TS: now + 1})
		st.InsertEvent(ctx, tx, store.EventRow{SessionID: sid, Turn: 1, Kind: "tool_post", Tool: "Bash", Input: `{"command":"make"}`, Output: "ok", TS: now + 2})
		_, err := st.InsertEvent(ctx, tx, store.EventRow{SessionID: sid, Turn: 1, Kind: "turn_end", Output: "done", TS: now + 3})
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func pending(t *testing.T, st *store.Store, sid string) int {
	t.Helper()
	evs, err := st.PendingEvents(t.Context(), sid, 100)
	if err != nil {
		t.Fatal(err)
	}
	return len(evs)
}

func TestProviderPauseOpensAcrossSessions(t *testing.T) {
	p := &outage{fail: func() error { return down }}
	o, rec := newTestObserver(t, p)
	ctx := t.Context()
	for _, sid := range []string{"s1", "s2", "s3"} {
		seedSession(t, o.st, sid)
	}
	// Two failures are not enough, wherever they come from.
	o.process(ctx, "s1", false)
	o.process(ctx, "s2", false)
	if o.hp.blocked() {
		t.Fatal("pause opened too early")
	}
	o.process(ctx, "s3", false)
	if !o.hp.blocked() {
		t.Fatal("pause did not open after failures in three sessions")
	}
	h := o.Health()
	if h.Failures != 3 || h.PausedSince == 0 || h.OutageFails != 3 {
		t.Fatalf("health: %+v", h)
	}
	// Everything waits; nothing is marked processed, given up on or logged again.
	o.process(ctx, "s1", true)
	o.process(ctx, "s2", true)
	o.process(ctx, "s3", true)
	if p.got != 3 {
		t.Fatalf("provider hit during the pause: %d calls", p.got)
	}
	for _, sid := range []string{"s1", "s2", "s3"} {
		if n := pending(t, o.st, sid); n != 3 {
			t.Fatalf("session %s: %d events pending, want 3", sid, n)
		}
	}
	for key, n := range o.fails {
		if n != 1 {
			t.Fatalf("key %s: %d failures, the pause must not count as one", key, n)
		}
	}
	if n := rec.count("all calls paused"); n != 1 {
		t.Fatalf("%d pause lines, want 1", n)
	}
	if n := rec.count("observer call failed"); n != 3 {
		t.Fatalf("%d failure lines, want 3 (one per real attempt)", n)
	}
}

func TestProviderPauseNeedsDifferentKeys(t *testing.T) {
	p := &outage{fail: func() error { return down }}
	o, _ := newTestObserver(t, p)
	ctx := t.Context()
	seedSession(t, o.st, "solo")
	// The same session failing again and again is a bad batch, not a dead provider.
	for range 5 {
		delete(o.backoff, "solo")
		o.process(ctx, "solo", false)
	}
	if o.hp.blocked() {
		t.Fatal("one key's failures opened the provider pause")
	}
	if p.got != 5 {
		t.Fatalf("calls = %d", p.got)
	}
}

func TestProviderPauseProbeSucceeds(t *testing.T) {
	p := &outage{fail: func() error { return down }}
	o, rec := newTestObserver(t, p)
	ctx := t.Context()
	for _, sid := range []string{"s1", "s2", "s3"} {
		seedSession(t, o.st, sid)
	}
	for _, sid := range []string{"s1", "s2", "s3"} {
		o.process(ctx, sid, false)
	}
	if p.got != 3 || !o.hp.blocked() {
		t.Fatalf("setup: calls %d, paused %v", p.got, o.hp.blocked())
	}
	// The pause runs out and the provider is back: one probe call, then everything resumes at
	// once, with no per-session wait left over from the outage.
	p.fail = func() error { return nil }
	o.advance(providerPauseMax)
	o.process(ctx, "s1", true) // takes the probe
	if p.got != 4 {
		t.Fatalf("calls = %d, want 4 (3 failures + 1 probe)", p.got)
	}
	o.process(ctx, "s2", true)
	if p.got != 5 || pending(t, o.st, "s2") != 0 || pending(t, o.st, "s1") != 0 {
		t.Fatalf("work did not resume after recovery: calls %d", p.got)
	}
	if o.hp.blocked() {
		t.Fatal("pause survived a successful probe")
	}
	if h := o.Health(); h.PausedSince != 0 || h.PausedUntil != 0 || h.Failures != 0 || h.LastSuccess == 0 {
		t.Fatalf("health after recovery: %+v", h)
	}
	// The last error stays as history ("last failure 2m ago"), but no longer counts.
	h := o.Health()
	if h.Failing(time.Now()) || h.Down(time.Now(), 1) || h.LastError != down.Error() || h.LastFailure == 0 {
		t.Fatalf("a recovered provider still counts as failing, or lost its history: %+v", h)
	}
	if n := rec.count("provider recovered"); n != 1 {
		t.Fatalf("%d recovery lines, want 1", n)
	}
}

func TestProviderPauseSingleProbeWhileOthersWait(t *testing.T) {
	// With the provider still down past the pause, one scan costs exactly one call.
	p := &outage{fail: func() error { return down }}
	o, rec := newTestObserver(t, p)
	ctx := t.Context()
	for _, sid := range []string{"s1", "s2", "s3"} {
		seedSession(t, o.st, sid)
	}
	for _, sid := range []string{"s1", "s2", "s3"} {
		o.process(ctx, sid, false)
	}
	o.advance(providerPauseMax)
	for _, sid := range []string{"s1", "s2", "s3"} {
		o.process(ctx, sid, true)
	}
	if p.got != 4 {
		t.Fatalf("calls = %d, want 4: the failed probe must re-pause before the next session", p.got)
	}
	// Nothing was lost while waiting, and no session carries a wait into the recovery.
	for _, sid := range []string{"s1", "s2", "s3"} {
		if n := pending(t, o.st, sid); n != 3 {
			t.Fatalf("session %s: %d events pending, want 3", sid, n)
		}
		if o.fails[sid] != 0 {
			t.Fatalf("session %s: outage counted as %d non-retryable failures", sid, o.fails[sid])
		}
	}
	// The failed probe sets no wait of its own: the pause already holds the key back until the
	// next probe, and a wait on top would make this session miss that probe.
	if _, ok := o.backoff["s1"]; ok {
		t.Fatalf("the failed probe backs its session off on top of the pause: %v", o.backoff)
	}
	// The next pause still costs exactly one probe, and any session may take it.
	o.advance(pauseFor(1))
	o.process(ctx, "s1", true)
	o.process(ctx, "s2", true)
	o.process(ctx, "s3", true)
	if p.got != 5 {
		t.Fatalf("calls = %d, want 5: the next pause must cost exactly one probe", p.got)
	}
	if n := rec.count("all calls paused"); n != 1 {
		t.Fatalf("%d pause lines, want 1 (a failed probe is not a new outage)", n)
	}
}

func TestProviderPauseProbeFailsBackoffGrows(t *testing.T) {
	o, rec := newTestObserver(t, &outage{})
	h := o.hp
	at := time.Now()
	o.jumpAt(at)
	for _, k := range []string{"a", "b", "c"} {
		h.failed(k, down)
	}
	if rec.count("all calls paused") != 1 {
		t.Fatal("pause not opened")
	}
	// The pause after each failed probe in a row: 4, 8, then 15 minutes.
	want := []time.Duration{4 * time.Minute, 8 * time.Minute, providerPauseMax, providerPauseMax}
	var gaps []time.Duration
	for range want {
		at = time.UnixMilli(h.snapshot().PausedUntil)
		o.jumpAt(at)
		if h.blocked() {
			t.Fatal("probe blocked after the pause ran out")
		}
		h.failed("probe", down)
		gaps = append(gaps, time.UnixMilli(h.snapshot().PausedUntil).Sub(at))
	}
	for i := range want {
		if gaps[i] != want[i] {
			t.Fatalf("pause %d = %s, want %s (all: %v)", i, gaps[i], want[i], gaps)
		}
	}
	if got := h.snapshot().OutageFails; got != 7 {
		t.Fatalf("outage failures = %d, want 7", got)
	}
	if n := rec.count("all calls paused"); n != 1 {
		t.Fatalf("%d pause lines over a long outage, want 1", n)
	}
}

func TestProviderPauseSurvivesReopen(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "t.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	o := New(st, config.Default().Observer, recall.New(st, config.Default().Recall, nil), slog.New(slog.NewTextHandler(&recorder{}, nil)))
	for _, k := range []string{"a", "b", "c"} {
		o.hp.failed(k, down)
	}
	before := o.Health()
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	st2, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	o2 := New(st2, config.Default().Observer, recall.New(st2, config.Default().Recall, nil), slog.New(slog.NewTextHandler(&recorder{}, nil)))
	if !o2.hp.blocked() {
		t.Fatal("pause did not survive the daemon restart")
	}
	if h := o2.Health(); h.PausedSince != before.PausedSince || h.Failures != 3 || h.LastError != before.LastError {
		t.Fatalf("health after restart:\n got %+v\nwant %+v", h, before)
	}
	// A failed probe after the restart still lengthens the pause.
	o2.jumpAt(time.UnixMilli(before.PausedUntil))
	if o2.hp.blocked() {
		t.Fatal("probe blocked")
	}
	o2.hp.failed("probe", down)
	if h := o2.Health(); h.PauseN != 2 || h.OutageFails != 4 {
		t.Fatalf("probe after restart lost the outage: %+v", h)
	}
}

func TestProviderPauseSummaryWaitsToo(t *testing.T) {
	p := &outage{fail: func() error { return down }}
	o, _ := newTestObserver(t, p)
	ctx := t.Context()
	for _, k := range []string{"a", "b", "c"} {
		o.hp.failed(k, down)
	}
	st := o.st
	pid, _ := st.EnsureProject(ctx, "/r/.git", "r", "/r")
	sid := "claude-code:z"
	now := time.Now().UnixMilli()
	if err := st.Write(ctx, func(tx *sql.Tx) error {
		st.TouchSession(ctx, tx, sid, "claude-code", "z", pid, "/r", "", true, now)
		st.InsertEvent(ctx, tx, store.EventRow{SessionID: sid, Turn: 1, Kind: "prompt", Input: "do it", TS: now})
		return st.EndSession(ctx, tx, sid, now+1)
	}); err != nil {
		t.Fatal(err)
	}
	o.summarize(ctx, sid)
	if p.got != 0 {
		t.Fatalf("summary hit the paused provider: %d calls", p.got)
	}
	if len(o.fails) != 0 {
		t.Fatalf("pause counted as a summary failure: %v", o.fails)
	}
	var summarized any
	if err := st.DB().QueryRow(`SELECT summarized_at FROM sessions WHERE id = ?`, sid).Scan(&summarized); err != nil || summarized != nil {
		t.Fatalf("session marked summarized while the provider is paused: %v %v", summarized, err)
	}
}

func TestBadBatchDoesNotCountAgainstTheProvider(t *testing.T) {
	o, _ := newTestObserver(t, &outage{})
	o.hp.ok()
	bad := &provider.Error{Provider: "p", Err: errors.New("no JSON object in model output")}
	o.hp.failed("x", bad)
	o.hp.failed("y", bad)
	o.hp.failed("z", bad)
	if h := o.Health(); h.Failures != 0 || h.LastFailure != 0 || h.LastError != "" {
		t.Fatalf("a rejected batch was recorded as a provider failure: %+v", h)
	}
}

func TestOutageNeverGivesUpWhilePaused(t *testing.T) {
	// The invariant from TestEmptyObjectIsNotAnAnswer, under the provider pause: however long
	// the outage, no event is dropped or marked, and the work drains once the provider is back.
	p := &outage{fail: func() error { return down }}
	o, _ := newTestObserver(t, p)
	ctx := t.Context()
	seedSession(t, o.st, "long")
	o.process(ctx, "long", false) // the first real failure
	for _, k := range []string{"a", "b"} {
		o.hp.failed(k, down)
	}
	if !o.hp.blocked() {
		t.Fatal("setup: pause did not open")
	}
	for range 12 { // a night like 26-27 December, scanned many times per pause
		o.advance(15 * time.Minute)
		for range 10 {
			o.process(ctx, "long", true)
			o.scan(ctx)
		}
	}
	if n := pending(t, o.st, "long"); n != 3 {
		t.Fatalf("events lost during the outage: %d pending, want 3", n)
	}
	// About one probe per pause (15 minutes at most), not one per scan.
	if probes := p.got - 3; probes > 12 {
		t.Fatalf("provider hit %d times in 12 hours, the pause is not backing off", probes)
	}
	p.fail = func() error { return nil }
	o.advance(providerPauseMax)
	o.process(ctx, "long", true)
	if n := pending(t, o.st, "long"); n != 0 {
		t.Fatalf("queue did not drain after recovery: %d pending", n)
	}
}

// cancelled fails the way a call does when the daemon stops: the provider never answered.
type cancelled struct{}

func (cancelled) Name() string { return "cancelled" }
func (cancelled) Complete(ctx context.Context, _ provider.Request) (json.RawMessage, error) {
	return nil, ctx.Err()
}

// badBatch is an answer that is the batch's fault: the provider replied.
var badBatch = &provider.Error{Provider: "claude-cli", Err: errors.New("no JSON object in model output")}

// pausedObserver opens the pause through real calls: s1 and s2 fail once each, the third
// failure comes from another key.
func pausedObserver(t *testing.T, p *outage) (*Observer, context.Context) {
	t.Helper()
	o, _ := newTestObserver(t, p)
	ctx := t.Context()
	for _, sid := range []string{"s1", "s2"} {
		seedSession(t, o.st, sid)
	}
	o.process(ctx, "s1", false)
	o.process(ctx, "s2", false)
	o.hp.failed("a", down)
	if p.got != 2 || !o.hp.blocked() {
		t.Fatalf("setup: calls %d, paused %v", p.got, o.hp.blocked())
	}
	return o, ctx
}

func TestProviderPauseProbeWithBadAnswerLiftsPause(t *testing.T) {
	p := &outage{fail: func() error { return down }}
	o, rec := newTestObserver(t, p)
	ctx := t.Context()
	seedSession(t, o.st, "s1")
	seedSession(t, o.st, "s2")
	o.process(ctx, "s1", false)
	o.process(ctx, "s2", false)
	o.hp.failed("a", down)
	o.advance(providerPauseMax)
	p.fail = func() error { return badBatch }
	o.process(ctx, "s1", true) // the probe: the provider answered, the batch is the problem
	if p.got != 3 {
		t.Fatalf("calls = %d, want 3", p.got)
	}
	if h := o.Health(); h.PausedSince != 0 || h.PausedUntil != 0 || h.OutageFails != 0 {
		t.Fatalf("a probe with a non-retryable answer left the pause on: %+v", h)
	}
	// The other session goes at once; the bad batch waits on its own.
	p.fail = func() error { return nil }
	o.process(ctx, "s2", true)
	if p.got != 4 || pending(t, o.st, "s2") != 0 {
		t.Fatalf("sessions still wait behind a provider that answers: calls %d", p.got)
	}
	if n := pending(t, o.st, "s1"); n != 3 {
		t.Fatalf("bad batch: %d events pending, want 3", n)
	}
	if _, waiting := o.backoff["s1"]; !waiting {
		t.Fatal("the bad batch is not backed off")
	}
	if n := rec.count("pause lifted"); n != 1 {
		t.Fatalf("%d \"pause lifted\" lines, want 1", n)
	}
}

func TestProviderPauseProbeCancelledFreesTheProbe(t *testing.T) {
	o, _ := newTestObserver(t, &outage{})
	for _, k := range []string{"a", "b", "c"} {
		o.hp.failed(k, down)
	}
	o.advance(providerPauseMax)
	cancelledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := o.call(cancelledCtx, cancelled{}, "probe", provider.Request{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("call: %v, want the cancellation kept as the cause", err)
	}
	// A cut-off call is no verdict: the batch keeps neither a failure nor a wait.
	if o.fail("probe", err) || o.fails["probe"] != 0 || len(o.backoff) != 0 {
		t.Fatalf("a cut-off call counted against its batch: fails %d, backoff %v", o.fails["probe"], o.backoff)
	}
	// A call cut by the daemon's shutdown says nothing about the provider: the pause stays as
	// it was, and the probe is free for the next caller.
	if h := o.Health(); h.PausedSince == 0 || h.OutageFails != 3 || h.PauseN != 1 {
		t.Fatalf("a cancelled probe changed the pause: %+v", h)
	}
	if o.hp.blocked() {
		t.Fatal("probe still taken: the observer would wait for a call that already ended")
	}
}

func TestRetryableFailuresBackOffPerKey(t *testing.T) {
	p := &outage{fail: func() error { return down }}
	o, rec := newTestObserver(t, p)
	ctx := t.Context()
	seedSession(t, o.st, "solo")
	o.process(ctx, "solo", false)
	if w := time.Until(o.backoff["solo"]); w <= 0 || w > time.Minute {
		t.Fatalf("first retry in %s, want 1 minute", w)
	}
	// 1, 2, 4, 8 and 16 minutes between tries: six calls in the first hour, scanned every
	// 10 seconds. One session alone never opens the provider pause.
	for range 360 {
		o.advance(10 * time.Second)
		o.process(ctx, "solo", false)
		o.scan(ctx)
	}
	if p.got != 6 {
		t.Fatalf("%d calls in an hour for one batch that keeps timing out, want 6", p.got)
	}
	if o.fails["solo"] != 0 || rec.count("all calls paused") != 0 {
		t.Fatalf("a timeout counted against the batch (fails %d) or opened the pause", o.fails["solo"])
	}
	// Another session's success does not cut the wait: this batch is what times out.
	seedSession(t, o.st, "other")
	p.fail = func() error { return nil }
	o.process(ctx, "other", false)
	o.process(ctx, "solo", false)
	if p.got != 7 || pending(t, o.st, "other") != 0 {
		t.Fatalf("calls = %d, want 7: the timing-out batch retried early", p.got)
	}
}

func TestRecoveryClearsRetryWaits(t *testing.T) {
	p := &outage{fail: func() error { return down }}
	o, _ := newTestObserver(t, p)
	ctx := t.Context()
	for _, sid := range []string{"s1", "s2"} {
		seedSession(t, o.st, sid)
	}
	// s1 fails twice before the pause opens: the last of its own retry waits is 2 minutes.
	o.process(ctx, "s1", false)
	o.advance(time.Minute)
	o.process(ctx, "s1", false)
	o.process(ctx, "s2", false)
	o.hp.failed("a", down)
	if p.got != 3 || !o.hp.blocked() {
		t.Fatalf("setup: calls %d, paused %v", p.got, o.hp.blocked())
	}
	// The provider comes back with 1:30 left on s1's wait. The pause has run out, so s1 may
	// take the probe now: a wait picked up before the pause must not outlive the pause.
	o.advance(providerPauseMax + 90*time.Second)
	p.fail = func() error { return nil }
	o.process(ctx, "s1", true)
	o.process(ctx, "s2", true)
	if p.got != 5 || pending(t, o.st, "s1") != 0 || pending(t, o.st, "s2") != 0 {
		t.Fatalf("calls = %d, want 5: a session sat out its own wait after the provider was back", p.got)
	}
}

func TestCallDoesNotHoldTheLockDuringProviderCall(t *testing.T) {
	o, _ := newTestObserver(t, &outage{})
	release := make(chan struct{})
	entered := make(chan struct{})
	slow := &outage{fail: func() error { close(entered); <-release; return nil }}
	done := make(chan time.Duration, 1)
	go func() {
		o.call(t.Context(), slow, "slow", provider.Request{})
	}()
	<-entered
	go func() {
		// A status read must answer while a provider call is in flight, or one slow batch
		// freezes the doctor and every other session behind it.
		start := time.Now()
		o.Health()
		o.hp.blocked()
		done <- time.Since(start)
	}()
	select {
	case d := <-done:
		if d > time.Second {
			t.Fatalf("health blocked behind a provider call for %s", d)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("health blocked behind the provider call")
	}
	close(release)
}
