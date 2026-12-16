package auth

import (
	"context"
	"errors"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// WeeklyFillFirstSelector shares one active Codex credential per priority across models.
// Credential IDs are distinct even when multiple users share a workspace account ID.
type WeeklyFillFirstSelector struct {
	mu      sync.Mutex
	probing bool
	current map[int]string
	quotas  map[string]codexWindows
}

type codexWindow struct {
	used            float64
	observed, reset time.Time
}

type codexWindows struct {
	week, short codexWindow
	lastProbe   time.Time
}

func (q *codexWindows) observe(minutes int, used float64, at, reset time.Time) {
	if at.IsZero() || !reset.After(at) || math.IsNaN(used) || used < 0 || used > 100 {
		return
	}
	var w *codexWindow
	switch minutes {
	case 300:
		w = &q.short
	case 10080:
		w = &q.week
	default:
		return
	}
	if at.After(w.observed) || (at.Equal(w.observed) && used > w.used) {
		*w = codexWindow{used, at, reset}
	}
}

func (q *codexWindows) observeHeaders(state QuotaState) {
	if len(state.Signals) == 0 {
		return
	}
	for _, prefix := range []string{"X-Codex-Primary-", "X-Codex-Secondary-"} {
		minutes, err := strconv.Atoi(state.Signals[prefix+"Window-Minutes"])
		if err != nil {
			continue
		}
		used, errUsed := strconv.ParseFloat(state.Signals[prefix+"Used-Percent"], 64)
		if errUsed != nil {
			continue
		}
		epoch, _ := strconv.ParseInt(state.Signals[prefix+"Reset-At"], 10, 64)
		reset := time.Unix(epoch, 0)
		if epoch <= 0 {
			seconds, _ := strconv.Atoi(state.Signals[prefix+"Reset-After-Seconds"])
			if seconds <= 0 || seconds > 604800 {
				continue
			}
			reset = state.ObservedAt.Add(time.Duration(seconds) * time.Second)
		}
		q.observe(minutes, used, state.ObservedAt, reset)
	}
}

func (w codexWindow) remaining(now time.Time) float64 {
	if !w.reset.After(now) {
		return -1
	}
	return 100 - w.used
}

// Filter before priority and transport selection so an exhausted tier cannot
// hide eligible credentials. The caller may already hold the manager read lock.
func (s *WeeklyFillFirstSelector) eligible(auths []*Auth, model, provider string, now time.Time) ([]*Auth, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.eligibleLocked(auths, model, provider, now)
}

func (s *WeeklyFillFirstSelector) eligibleLocked(auths []*Auth, model, provider string, now time.Time) ([]*Auth, error) {
	if s.quotas == nil {
		s.quotas = make(map[string]codexWindows)
	}
	var earliest time.Time
	ready := make([]*Auth, 0, len(auths))
	for _, a := range auths {
		if a == nil || !strings.EqualFold(a.Provider, "codex") {
			ready = append(ready, a)
			continue
		}
		q := s.quotas[a.ID]
		q.observeHeaders(a.Quota)
		s.quotas[a.ID] = q
		var until time.Time
		for _, w := range []codexWindow{q.week, q.short} {
			if w.remaining(now) == 0 && w.reset.After(until) {
				until = w.reset
			}
		}
		if until.IsZero() {
			ready = append(ready, a)
			continue
		}
		if s.current[authPriority(a)] == a.ID {
			delete(s.current, authPriority(a))
		}
		if earliest.IsZero() || until.Before(earliest) {
			earliest = until
		}
	}
	if len(ready) == 0 && !earliest.IsZero() {
		return nil, newModelCooldownError(model, provider, earliest.Sub(now))
	}
	return ready, nil
}

func (s *WeeklyFillFirstSelector) Pick(ctx context.Context, provider, model string, opts executor.Options, auths []*Auth) (*Auth, error) {
	if isAntigravityPromptCacheKeepalive(provider, auths, opts) {
		return nil, unboundKeepaliveError()
	}
	now := time.Now()
	candidates, err := getSelectorAvailableAuthsAcrossPriorities(ctx, auths, provider, model, now)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ready, errReady := s.eligibleLocked(candidates, model, provider, now)
	if errReady != nil {
		return nil, errReady
	}
	available := highestPriorityAuths(ready)
	for _, a := range available {
		if !strings.EqualFold(a.Provider, "codex") {
			return preferCodexWebsocketAuths(ctx, provider, available)[0], nil
		}
	}
	available = preferCodexWebsocketAuths(ctx, "codex", available)
	if pinnedAuthIDFromMetadata(opts.Metadata) != "" {
		return available[0], nil
	}
	if s.current == nil {
		s.current = make(map[int]string)
	}
	priority := authPriority(available[0])
	best := available[0]
	bestWeek, bestShort := -1.0, -1.0
	partial := false
	for _, a := range available {
		if a.ID == s.current[priority] {
			return a, nil
		}
		q := s.quotas[a.ID]
		week, short := q.week.remaining(now), q.short.remaining(now)
		if week < 0 && s.probing {
			partial = true
		}
		if week > bestWeek || (week == bestWeek && week >= 0 && short > bestShort) {
			best, bestWeek, bestShort = a, week, short
		}
	}
	// Do not bind to the first response from an incomplete startup sweep.
	if bestWeek >= 0 && !partial {
		s.current[priority] = best.ID
	} else {
		delete(s.current, priority)
	}
	return best, nil
}

func (s *WeeklyFillFirstSelector) ForgetAuth(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.quotas, id)
	for p, current := range s.current {
		if current == id {
			delete(s.current, p)
		}
	}
}

// IsPinnedWeeklyCooldown reports a pre-dispatch cooldown with an eligible replay target.
func IsPinnedWeeklyCooldown(err error) bool {
	var cooldown *modelCooldownError
	return errors.As(err, &cooldown) && cooldown != nil && cooldown.pinnedWeeklyCooldown
}
