package daemon

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/tazhate/agent-mem/internal/adapter"
	"github.com/tazhate/agent-mem/internal/config"
	"github.com/tazhate/agent-mem/internal/event"
	"github.com/tazhate/agent-mem/internal/project"
	"github.com/tazhate/agent-mem/internal/recall"
	"github.com/tazhate/agent-mem/internal/redact"
	"github.com/tazhate/agent-mem/internal/store"
)

var ErrRunning = errors.New("daemon already running")

// Worker is background work driven by the daemon (observer, embedder). Kick signals new input.
type Worker interface {
	Run(ctx context.Context)
	Kick(sessionID string, kind event.Kind)
}

type Server struct {
	cfg     *config.Config
	st      *store.Store
	rec     *recall.Engine
	proj    *project.Resolver
	red     *redact.Redactor
	log     *slog.Logger
	workers []Worker
	// HTTP serves extra endpoints (streamable-HTTP MCP) on cfg.Daemon.HTTPAddr when set.
	HTTP http.Handler

	lastActivity atomic.Int64
	restart      atomic.Bool
	cancel       context.CancelFunc

	mu       sync.Mutex
	projects map[string]int64 // project key -> id
	adopted  map[int64]bool
	adopting map[int64]bool // single-flight: an adoption for this project is already running

	// drainMu serializes spool drains (startup, ticker, before live events).
	drainMu    sync.Mutex
	drainFails map[string]time.Time // event id -> first failed drain
}

// New prepares a server; callers attach workers before Run.
func New(cfg *config.Config, st *store.Store, log *slog.Logger) *Server {
	return &Server{
		cfg:      cfg,
		st:       st,
		rec:      recall.New(st, cfg.Recall, nil),
		proj:     project.NewResolver(),
		red:      redact.New(cfg.Capture.RedactGeneric),
		log:      log,
		projects: map[string]int64{},
		adopted:  map[int64]bool{},
		adopting: map[int64]bool{},
	}
}

func (s *Server) Recall() *recall.Engine  { return s.rec }
func (s *Server) Store() *store.Store     { return s.st }
func (s *Server) AddWorker(w Worker)      { s.workers = append(s.workers, w) }
func (s *Server) LastActivity() time.Time { return time.UnixMilli(s.lastActivity.Load()) }

// Lock takes the single-instance lock; the returned file must stay open while the daemon runs.
func Lock(cfg *config.Config) (*os.File, error) {
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(cfg.LockPath(), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, ErrRunning
	}
	_ = f.Truncate(0)
	fmt.Fprintf(f, "%d\n", os.Getpid())
	return f, nil
}

// WaitStopped waits until no daemon holds the lock of cfg's data directory.
func WaitStopped(cfg *config.Config, timeout time.Duration) bool {
	end := time.Now().Add(timeout)
	for time.Now().Before(end) {
		f, err := os.OpenFile(cfg.LockPath(), os.O_RDWR, 0)
		if err != nil {
			return true // no lock file: nothing running
		}
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		f.Close()
		if err == nil {
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	return false
}

// Run serves until ctx ends, the idle timeout fires, or a newer binary asks for a restart.
func (s *Server) Run(ctx context.Context, foreground bool) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	s.cancel = cancel
	s.touch()

	sock := s.cfg.SocketPath()
	_ = os.Remove(sock)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		return err
	}
	_ = os.Chmod(sock, 0o600)
	defer os.Remove(sock)
	context.AfterFunc(ctx, func() { ln.Close() })

	var wg sync.WaitGroup
	wg.Go(func() { s.janitor(ctx) })
	wg.Go(func() {
		// A long spool must not hold up pings and searches. Live events still wait for it: handle
		// drains first. Workers start after it, so the observer does not see half-replayed turns.
		s.drainSpool(ctx)
		for _, w := range s.workers {
			wg.Go(func() { w.Run(ctx) })
		}
		// Hooks spool when they cannot reach us (startup races, restarts); pick that up quickly.
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			if SpoolPending(s.cfg.SpoolPath()) {
				s.drainSpool(ctx)
			}
		}
	})
	if !foreground && s.cfg.Daemon.IdleExit.Duration > 0 {
		wg.Go(func() { s.idleExit(ctx) })
	}
	if s.HTTP != nil && s.cfg.Daemon.HTTPAddr != "" {
		hs := &http.Server{Addr: s.cfg.Daemon.HTTPAddr, Handler: s.HTTP, ReadHeaderTimeout: 10 * time.Second}
		context.AfterFunc(ctx, func() { hs.Close() })
		wg.Go(func() {
			if err := hs.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				s.log.Error("http", "err", err)
			}
		})
	}
	s.log.Info("amemd listening", "socket", sock, "http", s.cfg.Daemon.HTTPAddr, "version", Version, "pid", os.Getpid())

	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			s.log.Error("accept", "err", err)
			time.Sleep(50 * time.Millisecond)
			continue
		}
		go s.serve(ctx, conn)
	}
	cancel()
	wg.Wait()
	return nil
}

// drainGiveUp is how long a spooled event may keep failing before it is dropped, so one event
// that can never be stored does not hold up the spool behind it forever. It is a duration, not
// a pass count: drains run on every live event, and most failures (disk full, a held write
// lock) are about the database, not the event.
const drainGiveUp = 15 * time.Minute

func (s *Server) drainSpool(ctx context.Context) {
	s.drainMu.Lock()
	defer s.drainMu.Unlock()
	n, err := SpoolDrain(s.cfg.SpoolPath(), func(ev *event.Event) error {
		_, _, _, err := s.ingest(ctx, ev, false)
		if err == nil || ctx.Err() != nil {
			delete(s.drainFails, ev.ID)
			return err
		}
		if s.drainFails == nil {
			s.drainFails = map[string]time.Time{}
		}
		first, ok := s.drainFails[ev.ID]
		if !ok {
			s.drainFails[ev.ID] = time.Now()
			return err
		}
		// A private prompt is never dropped: without it the rest of its turn would be stored
		// as public.
		if time.Since(first) < drainGiveUp || (ev.Kind == event.Prompt && ev.Prompt == PrivateMarker) {
			return err
		}
		delete(s.drainFails, ev.ID)
		s.log.Error("spooled event dropped", "id", ev.ID, "kind", ev.Kind, "err", err)
		return nil
	})
	if err != nil {
		s.log.Error("spool drain", "err", err)
	} else if n > 0 {
		s.log.Info("spool drained", "events", n)
	}
}

func (s *Server) touch() { s.lastActivity.Store(time.Now().UnixMilli()) }

func (s *Server) idleExit(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if time.Since(s.LastActivity()) > s.cfg.Daemon.IdleExit.Duration {
			s.log.Info("idle exit")
			s.cancel()
			return
		}
	}
}

func (s *Server) janitor(ctx context.Context) {
	if need, err := s.st.NeedsReindex(ctx); err == nil && need {
		start := time.Now()
		if n, err := s.st.Reindex(ctx); err != nil {
			s.log.Error("fts reindex", "err", err)
		} else {
			s.log.Info("fts reindexed for new tokenizer rules", "memories", n, "took", time.Since(start).Round(time.Millisecond))
		}
	}
	t := time.NewTicker(6 * time.Hour)
	defer t.Stop()
	for {
		if err := s.st.MergeFTS(ctx); err != nil {
			s.log.Warn("fts merge", "err", err)
		}
		if ret := s.cfg.Capture.RawRetention.Duration; ret > 0 {
			if n, err := s.st.PruneEvents(ctx, time.Now().Add(-ret).UnixMilli()); err == nil && n > 0 {
				s.log.Info("pruned raw events", "rows", n)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (s *Server) serve(ctx context.Context, conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	r := bufio.NewReaderSize(conn, 64<<10)
	line, err := r.ReadBytes('\n')
	if err != nil && len(line) == 0 {
		return
	}
	var req Request
	resp := Response{V: ProtocolVersion}
	var after func()
	if err := json.Unmarshal(line, &req); err != nil {
		resp.Error = "bad request: " + err.Error()
	} else {
		s.touch()
		resp, after = s.handle(ctx, &req)
	}
	b, _ := json.Marshal(resp)
	if _, err := conn.Write(append(b, '\n')); err == nil && after != nil {
		// Only count memories as shown once the hook actually received them.
		after()
	}
	if s.shouldRestart(&req) && s.restart.CompareAndSwap(false, true) {
		if req.Op == OpRestart {
			s.log.Info("stopping on request; the next hook starts a fresh daemon")
		} else {
			s.log.Info("exiting so the rebuilt binary takes over", "client", req.Version, "daemon", Version)
		}
		go func() { time.Sleep(200 * time.Millisecond); s.cancel() }()
	}
}

// shouldRestart: an explicit restart request, or a newer build of this same binary file (it was
// replaced on disk). Other installed copies and older builds still running in long-lived
// processes never restart the daemon, so it cannot flap.
func (s *Server) shouldRestart(req *Request) bool {
	if req.Op == OpRestart {
		return true
	}
	return req.Version != "" && req.Version != Version && req.Exe != "" && req.Exe == selfExe() && newer(req.Built, BuildTime)
}

// newer reports whether build time a is later than b (RFC 3339; unknown never wins).
func newer(a, b string) bool {
	ta, errA := time.Parse(time.RFC3339, a)
	tb, errB := time.Parse(time.RFC3339, b)
	if errA != nil {
		return false
	}
	return errB != nil || ta.After(tb)
}

func (s *Server) handle(ctx context.Context, req *Request) (Response, func()) {
	resp := Response{V: ProtocolVersion, OK: true}
	var data any
	var err error
	var after func()
	if req.V != 0 && req.V != ProtocolVersion {
		return Response{V: ProtocolVersion, Error: fmt.Sprintf("protocol %d not supported (daemon speaks %d)", req.V, ProtocolVersion)}, nil
	}
	switch req.Op {
	case OpPing:
		data = map[string]any{"version": Version, "pid": os.Getpid(), "exe": selfExe(), "warnings": s.cfg.Warnings}
	case OpRestart:
		data = map[string]any{"restarting": true}
	case OpEvent:
		if req.Event == nil {
			err = errors.New("missing event")
			break
		}
		// Events a hook spooled earlier (say, a private prompt whose hook timed out) go first,
		// so this event is judged with its turn's state already known.
		if SpoolPending(s.cfg.SpoolPath()) {
			s.drainSpool(ctx)
		}
		resp.Context, resp.Display, after, err = s.ingest(ctx, req.Event, !req.NoContext)
	default:
		data, err = s.api(ctx, req.Op, req.Params)
	}
	if err != nil {
		level := slog.LevelWarn // mostly bad input from a tool call
		if req.Op == OpEvent {
			level = slog.LevelError
		}
		s.log.Log(ctx, level, "request failed", "op", req.Op, "err", err)
		return Response{V: ProtocolVersion, Error: err.Error()}, nil
	}
	if data != nil {
		resp.Data, _ = json.Marshal(data)
	}
	return resp, after
}

// projectFor resolves and caches the project id of a cwd.
func (s *Server) projectFor(ctx context.Context, cwd string) (int64, project.Info, error) {
	info := s.proj.Resolve(cwd)
	s.mu.Lock()
	id, ok := s.projects[info.Key]
	s.mu.Unlock()
	if !ok {
		var err error
		if id, err = s.st.EnsureProject(ctx, info.Key, info.Name, info.Root); err != nil {
			return 0, info, err
		}
		s.mu.Lock()
		s.projects[info.Key] = id
		s.mu.Unlock()
	}
	// An adoption that failed earlier (rival project, store error) is retried on the next
	// event; concurrent events of one project must not stampede AdoptLegacy.
	s.mu.Lock()
	run := !s.adopted[id]
	if run && s.adopting[id] {
		s.mu.Unlock()
		return id, info, nil // another goroutine is adopting this project right now
	}
	if run {
		s.adopting[id] = true
	}
	s.mu.Unlock()
	if !run {
		return id, info, nil
	}
	defer func() {
		s.mu.Lock()
		delete(s.adopting, id)
		s.mu.Unlock()
	}()
	// Before AdoptLegacy: the plain twin has the same name and would count as its rival.
	var plain bool
	var plainErr error
	if plainKey := filepath.Dir(info.Key); info.Git && filepath.Base(info.Key) == ".git" {
		if plain, plainErr = s.st.AdoptPlain(ctx, id, plainKey); plainErr != nil {
			s.log.Warn("adopt pre-git project", "key", plainKey, "err", plainErr)
		}
		if plain {
			s.mu.Lock()
			s.projects[plainKey] = id // cwds resolved before `git init` are still cached
			s.mu.Unlock()
			s.log.Info("adopted pre-git project", "name", info.Name, "key", plainKey)
		}
	}
	merged, err := s.st.AdoptLegacy(ctx, id, info.Name)
	if err == nil && merged && plainErr == nil {
		s.mu.Lock()
		s.adopted[id] = true // only a real merge counts; a declined one (rival project) is retried
		s.mu.Unlock()
	}
	if merged {
		s.log.Info("adopted imported project", "name", info.Name, "key", info.Key)
	}
	if merged || plain {
		for _, w := range s.workers {
			w.Kick("", event.Reindex) // vector index caches project ids
		}
	}
	return id, info, nil
}

// projectForSession keeps a session on its original project when later events report another cwd.
// A session still pinned to an imported "legacy:<name>" project is the exception: resolving the
// reported cwd runs adoption, which merges the legacy project - session included - into the live
// one when the names match. Without it a resumed imported session could never leave its legacy
// project, because the early return below never resolves the live cwd.
func (s *Server) projectForSession(ctx context.Context, sid, cwd string) (int64, project.Info, error) {
	sess, err := s.st.GetSession(ctx, sid)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, project.Info{}, err
	}
	if err == nil && sess.ProjectID != 0 {
		p, err := s.st.ProjectByID(ctx, sess.ProjectID)
		if errors.Is(err, sql.ErrNoRows) {
			// A concurrent event of the same session adopted the legacy project away under
			// us: the session row already points at the live project, so reread it once.
			sess, err = s.st.GetSession(ctx, sid)
			if err == nil {
				p, err = s.st.ProjectByID(ctx, sess.ProjectID)
			}
			if errors.Is(err, sql.ErrNoRows) {
				// The pinned project is gone for good (an import over a running daemon raced
				// its own adoption): fall back to the live cwd instead of failing every
				// future event of this session.
				return s.projectFor(ctx, cwd)
			}
		}
		if err != nil {
			return 0, project.Info{}, err
		}
		if strings.HasPrefix(p.Key, "legacy:") {
			pid, info, err := s.projectFor(ctx, cwd)
			if err != nil {
				return 0, project.Info{}, err
			}
			if pid != p.ID {
				// Adoption deleted the legacy project and moved the session along with
				// its memories. When it did not (name mismatch or rival projects), the
				// session keeps the legacy project so it stays with its memories.
				if _, err := s.st.ProjectByID(ctx, p.ID); errors.Is(err, sql.ErrNoRows) {
					return pid, info, nil
				} else if err != nil {
					return 0, project.Info{}, err
				}
			}
			return p.ID, project.Info{Key: p.Key, Name: p.Name, Root: p.Root}, nil
		}
		return p.ID, project.Info{Key: p.Key, Name: p.Name, Root: p.Root}, nil
	}
	return s.projectFor(ctx, cwd)
}

// ownTool matches amem's MCP tools under any runtime's naming: memory_get, mcp__amem__memory_get
// (Claude Code, Codex), mcp_amem_memory_get (Gemini CLI), amem_memory_get (OpenCode).
var ownTool = regexp.MustCompile(`(^|_)(memory_search|memory_get|memory_timeline|memory_save|work_state)$`)

// ingest stores an event and, when the runtime can take it, returns context to inject plus a
// commit func that records the injection once the answer reached the hook.
func (s *Server) ingest(ctx context.Context, ev *event.Event, live bool) (string, string, func(), error) {
	if ev.TS == 0 {
		ev.TS = event.NowMS()
	}
	sid := ev.SessionID()
	// Cheap duplicate check before project resolution and expensive cleaning (redelivery after a hook timeout).
	if seen, err := s.st.SeenEvent(ctx, ev.ID); err == nil && seen {
		return "", "", nil, nil
	}
	pid, info, err := s.projectForSession(ctx, sid, ev.Cwd)
	if err != nil {
		return "", "", nil, err
	}
	privatePrompt := s.clean(ev)

	isOwn := ev.Tool != nil && ownTool.MatchString(ev.Tool.Name)
	skip := ev.Tool != nil && (isOwn || slices.Contains(s.cfg.Capture.SkipTools, ev.Tool.Name))
	store := !skip && ev.Kind != event.ToolPre

	dup, inPrivate := false, false
	if err := s.st.Write(ctx, func(tx *sql.Tx) error {
		if seen, err := s.st.HasEvent(ctx, tx, ev.ID); err != nil || seen {
			dup = seen
			return err
		}
		turn, privTurn, stale, err := s.st.TouchSession(ctx, tx, sid, ev.Runtime, ev.NativeSession, pid, ev.Cwd, ev.Model, ev.Kind == event.Prompt, ev.TS)
		if err != nil {
			return err
		}
		if ev.Kind == event.Prompt && (privatePrompt || !stale) {
			// The whole turn of a fully private prompt stays out of storage, however the
			// observer later slices batches. A late public prompt from the spool must not end
			// a private turn that started after it.
			privTurn = -1
			if privatePrompt {
				privTurn = turn
			}
			if err := s.st.SetPrivateTurn(ctx, tx, sid, privTurn); err != nil {
				return err
			}
		}
		inPrivate = ev.Kind != event.Prompt && privTurn >= 0 && turn == privTurn
		if ev.Kind == event.SessionEnd {
			if err := s.st.EndSession(ctx, tx, sid, ev.TS); err != nil {
				return err
			}
		}
		if inPrivate {
			switch ev.Kind {
			case event.TurnEnd, event.SubagentStop:
				ev.LastAssistant = "" // keep the turn boundary, drop the private answer
			default:
				store = false
			}
		}
		if !store {
			return nil
		}
		_, err = s.st.InsertEvent(ctx, tx, toRow(ev, sid, turn))
		return err
	}); err != nil {
		return "", "", nil, err
	}
	if dup {
		return "", "", nil, nil
	}

	if !inPrivate {
		s.feedback(ctx, ev, sid, isOwn)
	}

	if store {
		for _, w := range s.workers {
			w.Kick(sid, ev.Kind)
		}
	}

	if !live || !ev.Kind.WantsContext() || s.cfg.Recall.Mode == "off" || isOwn {
		return "", "", nil, nil
	}
	res, err := s.rec.Recall(ctx, recall.Request{Event: ev, SessionID: sid, ProjectID: pid, ProjectName: info.Name})
	if err != nil {
		s.log.Warn("recall", "err", err)
		return "", "", nil, nil
	}
	if len(res.Items) == 0 && res.Text == "" {
		return "", res.Display, nil, nil
	}
	shadow := s.cfg.Recall.Mode == "shadow"
	commit := func() {
		if err := s.st.RecordInjections(context.WithoutCancel(ctx), sid, res.Trigger, res.Items, shadow); err != nil {
			s.log.Warn("record injections", "err", err)
		}
	}
	if shadow {
		commit()
		return "", res.Display, nil, nil
	}
	return res.Text, res.Display, commit, nil
}

func toRow(ev *event.Event, sid string, turn int) store.EventRow {
	row := store.EventRow{SessionID: sid, Turn: turn, Kind: string(ev.Kind), TS: ev.TS}
	if ev.ID != "" {
		row.Origin, row.OriginID = "hook", ev.ID
	}
	switch ev.Kind {
	case event.Prompt:
		row.Input = ev.Prompt
		if ev.Prompt == "" {
			row.Error = "private"
		}
	case event.TurnEnd, event.SubagentStop:
		row.Output = ev.LastAssistant
		row.Input = ev.TranscriptPath
	case event.SessionStart, event.Compact:
		row.Input = ev.Source
	}
	if t := ev.Tool; t != nil {
		row.Tool = t.Name
		row.Input = string(t.Input)
		row.Output = t.Output
		row.Error = t.Error
		row.ExitCode = t.ExitCode
	}
	if ev.AgentType != "" && row.Tool == "" {
		row.Tool = "agent:" + ev.AgentType
	}
	return row
}

// transcriptFreshMS is how old a turn end may be for the daemon to still read its answer
// from the transcript.
const transcriptFreshMS = 30_000

// clean trims oversized fields, then strips private blocks and masks secrets. It reports
// whether the prompt was entirely private. Trimming first keeps redaction cost bounded on
// multi-megabyte tool outputs.
func (s *Server) clean(ev *event.Event) (privatePrompt bool) {
	fix := func(v string) string { return CleanText(s.red, s.cfg.Capture.Redact, v, s.cfg.Capture.MaxFieldChars) }
	if ev.Prompt != "" {
		if redact.IsFullyPrivate(ev.Prompt) {
			ev.Prompt, privatePrompt = "", true
		} else {
			ev.Prompt = fix(ev.Prompt)
		}
	}
	// Only for fresh events: a turn end replayed from the spool would read the transcript as it
	// is now, i.e. a later (possibly private) turn's answer. Hooks fill it before spooling.
	if ev.Kind == event.TurnEnd && ev.LastAssistant == "" && ev.TranscriptPath != "" && event.NowMS()-ev.TS < transcriptFreshMS {
		ev.LastAssistant = adapter.LastAssistantFromTranscript(ev.TranscriptPath)
	}
	ev.LastAssistant = fix(ev.LastAssistant)
	if t := ev.Tool; t != nil {
		t.Output = fix(t.Output)
		t.Error = fix(t.Error)
		t.Input = CleanJSON(t.Input, fix)
	}
	return privatePrompt
}

// CleanText is the capture cleaning used by the daemon and by hooks before spooling.
func CleanText(r *redact.Redactor, doRedact bool, v string, limit int) string {
	// Private blocks first: elision could cut a block's opening tag and leave its content.
	v = redact.StripTags(v)
	if !doRedact {
		return Elide(v, limit)
	}
	// Redact before the final cut, or a cut through a private key's BEGIN line leaves the rest
	// of the key unmatched. The wide pre-cut only bounds redaction cost: its cut points fall
	// in the part the final elision drops anyway.
	if limit > 0 {
		v = Elide(v, 4*limit)
	}
	return Elide(r.Clean(v), limit)
}

// CleanJSON applies fix to every string inside a JSON value (see redact.CleanJSON).
func CleanJSON(raw json.RawMessage, fix func(string) string) json.RawMessage {
	return redact.CleanJSON(raw, fix)
}

var citeRe = regexp.MustCompile(`#(\d{1,9})\b`)

// feedback marks injected memories as used: fetched via memory_get, cited as #id, or whose
// files the agent edits afterwards.
func (s *Server) feedback(ctx context.Context, ev *event.Event, sid string, own bool) {
	var ids []int64
	switch {
	case own && ev.Tool != nil && strings.HasSuffix(ev.Tool.Name, "memory_get") && (ev.Kind == event.ToolPost || ev.Kind == event.ToolPre):
		var in struct {
			IDs []int64 `json:"ids"`
		}
		_ = json.Unmarshal(ev.Tool.Input, &in)
		ids = in.IDs
	case ev.Kind == event.TurnEnd && ev.LastAssistant != "":
		seen, _, _ := s.st.Injected(ctx, sid)
		for _, m := range citeRe.FindAllStringSubmatch(ev.LastAssistant, -1) {
			if id, err := strconv.ParseInt(m[1], 10, 64); err == nil && seen[id] {
				ids = append(ids, id)
			}
		}
	case ev.Kind == event.ToolPost && ev.Tool != nil && isEdit(ev.Tool.Name):
		ids, _ = s.st.InjectedWithFiles(ctx, sid, recall.FilePaths(ev.Tool))
	}
	if len(ids) > 0 {
		if _, err := s.st.MarkUsed(ctx, sid, ids); err != nil {
			s.log.Warn("mark used", "err", err)
		}
	}
}

func isEdit(tool string) bool {
	switch tool {
	case "Edit", "Write", "MultiEdit", "NotebookEdit", "apply_patch", "write_file", "replace", "edit", "WriteFile", "StrReplaceFile":
		return true
	}
	return false
}

// Elide keeps the head (60%) and tail (30%) of oversized text.
func Elide(s string, limit int) string {
	if limit <= 0 || len(s) <= limit {
		return s
	}
	head, tail := limit*6/10, limit*3/10
	for head > 0 && !utf8.RuneStart(s[head]) {
		head--
	}
	start := len(s) - tail
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[:head] + fmt.Sprintf("\n…[%d bytes elided]…\n", start-head) + s[start:]
}
