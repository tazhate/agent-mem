package observer

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/tazhate/agent-mem/internal/store"
)

// The observer pauses all calls to its provider when the provider, not the batch, looks
// broken: several retryable failures in a row across different sessions. Without this every
// session backs off on its own, and a dead provider is hit once per session per retry.
const (
	// providerFailures is how many consecutive retryable failures open the pause.
	providerFailures = 3
	// providerKeys is how many different sessions (or summaries) the streak must span, so one
	// batch the model keeps rejecting does not stop the others.
	providerKeys = 2
	// providerPauseMax caps the pause between probes: a night-long outage then costs dozens of
	// calls, not hundreds.
	providerPauseMax = 15 * time.Minute
	// errorLen bounds the stored last error.
	errorLen = 300
)

// pauseFor is the pause after n failed probes in a row: 2, 4, 8, then 15 minutes.
func pauseFor(n int) time.Duration {
	return min(time.Duration(1<<min(n+1, 4))*time.Minute, providerPauseMax)
}

// health tracks the provider across sessions. What matters survives daemon restarts through
// the meta table, so a pause outlives the daemon that opened it.
type health struct {
	mu   sync.Mutex
	log  *slog.Logger
	save func(store.ObserverHealth)
	h    store.ObserverHealth
	now  func() time.Time // tests move the clock

	streak int             // consecutive retryable failures, in this daemon
	keys   map[string]bool // keys seen in the current streak
	// probing is set while a probe call runs after a pause: other callers wait for its result
	// instead of joining in. The lock is never held during a provider call.
	probing bool
}

func newHealth(ctx context.Context, st *store.Store, log *slog.Logger, save func(store.ObserverHealth)) *health {
	return &health{log: log, save: save, h: st.ObserverHealth(ctx), keys: map[string]bool{}, now: time.Now}
}

// blocked reports whether a call must wait: the provider is paused or a probe is running.
// When the pause has run out it lets exactly one caller through as the next probe.
func (h *health) blocked() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.probing {
		return true
	}
	if h.h.PausedUntil == 0 {
		return false
	}
	if h.now().Before(time.UnixMilli(h.h.PausedUntil)) {
		return true
	}
	h.probing = true
	return false
}

// done releases the probe a caller took in blocked. It is for a call that ended without a
// verdict from the provider (the daemon stopping): the pause is left exactly as it was, and the
// next caller is free to probe again.
func (h *health) done() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.probing = false
}

// ok records a success and ends the outage, if there was one. It reports whether a pause ended.
func (h *health) ok() (ended bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.h.PausedSince != 0 {
		h.log.Info("observer provider recovered", "down", h.now().Sub(time.UnixMilli(h.h.PausedSince)).Round(time.Second),
			"failures", h.h.OutageFails)
		ended = true
	}
	h.probing, h.streak = false, 0
	clear(h.keys)
	// The last error is kept as history; only the counters say whether it is still going on.
	h.h = store.ObserverHealth{LastSuccess: h.now().UnixMilli(), LastFailure: h.h.LastFailure, LastError: h.h.LastError}
	h.save(h.h)
	return ended
}

// failed records a failure. It reports whether this call opened or lifted the pause, so the
// caller can drop the retry waits the pause replaces.
func (h *health) failed(key string, err error) (changed bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.probing = false
	if !retryable(err) {
		if h.h.PausedSince != 0 {
			// The probe got an answer that is the batch's fault: the provider is up, so the
			// other sessions must not wait out another pause because of one bad batch.
			h.lift()
			return true
		}
		return false // the batch is the problem, not the provider: it counts for neither
	}
	now := h.now()
	h.h.LastFailure, h.h.LastError = now.UnixMilli(), clip(oneLine(err.Error()), errorLen)
	h.h.Failures++
	if h.h.PausedSince != 0 {
		// A probe failed: wait longer before the next one.
		h.h.OutageFails++
		h.h.PausedUntil = now.Add(pauseFor(h.h.PauseN)).UnixMilli()
		h.h.PauseN++
		h.save(h.h)
		return false
	}
	h.streak++
	h.keys[key] = true
	if h.streak < providerFailures || len(h.keys) < providerKeys {
		h.save(h.h)
		return false
	}
	h.h.PausedSince, h.h.PausedUntil = now.UnixMilli(), now.Add(pauseFor(0)).UnixMilli()
	h.h.PauseN, h.h.OutageFails = 1, h.streak
	h.save(h.h)
	h.log.Warn("observer provider is down; all calls paused", "failures", h.streak, "sessions", len(h.keys),
		"retry_in", pauseFor(0), "err", h.h.LastError)
	return true
}

// lift ends the pause without a success. The last error stays as history, and neither counter
// says whether the provider is healthy: the next real call does.
func (h *health) lift() {
	h.h.PausedSince, h.h.PausedUntil, h.h.OutageFails, h.h.PauseN = 0, 0, 0, 0
	h.streak, h.keys = 0, map[string]bool{}
	h.save(h.h)
	h.log.Info("observer pause lifted: the provider answered a probe", "failures", h.h.Failures, "err", h.h.LastError)
}

// paused reports whether the provider pause is open, running or waiting for its next probe.
func (h *health) paused() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.h.PausedSince != 0
}

// snapshot is the state for `amem doctor` and the session-start summary.
func (h *health) snapshot() store.ObserverHealth {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.h
}
