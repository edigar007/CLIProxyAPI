package auth

import (
	"context"
	"net/http"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
)

func weeklySelector(sel Selector) *WeeklyFillFirstSelector {
	if affinity, ok := sel.(*SessionAffinitySelector); ok {
		sel = affinity.fallback
	}
	weekly, _ := sel.(*WeeklyFillFirstSelector)
	return weekly
}

const weeklyRefreshTick = 30 * time.Second

func (m *Manager) runWeeklyQuotaRefresh(ctx context.Context) {
	ticker := time.NewTicker(weeklyRefreshTick)
	defer ticker.Stop()
	for {
		m.RefreshWeeklyQuotas(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// RefreshWeeklyQuotas probes due Codex credentials without refreshing tokens or
// modifying the manager's cooldown state. A failed read leaves valid windows intact.
func (m *Manager) RefreshWeeklyQuotas(ctx context.Context) {
	s := weeklySelector(m.Selector())
	if s == nil {
		return
	}
	cfg := m.runtimeConfigSnapshot()
	if cfg == nil || cfg.Home.Enabled {
		return
	}
	s.mu.Lock()
	if s.probing {
		s.mu.Unlock()
		return
	}
	s.probing = true
	s.mu.Unlock()
	defer func() { s.mu.Lock(); s.probing = false; s.mu.Unlock() }()

	interval, err := time.ParseDuration(cfg.Routing.QuotaRefreshInterval)
	if err != nil || interval <= 0 {
		interval = 15 * time.Minute
	}
	interval = max(interval, weeklyRefreshTick)
	for _, id := range m.IDsByProvider("codex") {
		if ctx.Err() != nil || weeklySelector(m.Selector()) != s {
			return
		}
		a, ok := m.GetByID(id)
		if !ok || a.Disabled || a.Status == StatusDisabled {
			continue
		}
		token := authMetadataString(a, "access_token")
		if token == "" {
			continue
		}
		account := authMetadataString(a, "account_id")
		if account == "" {
			account = authMetadataString(a, "chatgpt_account_id")
		}
		fedramp, _ := a.Metadata["chatgpt_account_is_fedramp"].(bool)
		at := time.Now()
		if !s.beginProbe(id, at, interval) {
			continue
		}
		status, body, errFetch := codex.FetchCodexUsage(ctx, cfg, a.ProxyURL, token, account, fedramp)
		if errFetch != nil || status != http.StatusOK {
			continue
		}
		s.finishProbe(id, at, body)
	}
}

func (s *WeeklyFillFirstSelector) beginProbe(id string, now time.Time, interval time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.quotas == nil {
		s.quotas = make(map[string]codexWindows)
	}
	q := s.quotas[id]
	due := q.lastProbe.Add(interval)
	for _, w := range []codexWindow{q.week, q.short} {
		if w.reset.After(q.lastProbe) && w.reset.Before(due) {
			due = w.reset
		}
	}
	if now.Before(due) {
		return false
	}
	q.lastProbe = now
	s.quotas[id] = q
	return true
}

func (s *WeeklyFillFirstSelector) finishProbe(id string, at time.Time, body []byte) {
	limits := ojson.ParseBytes(body).Get("rate_limit")
	s.mu.Lock()
	defer s.mu.Unlock()
	q := s.quotas[id]
	if !q.lastProbe.Equal(at) {
		return
	}
	for _, name := range []string{"primary_window", "secondary_window"} {
		window := limits.Get(name)
		duration, used, reset := window.Get("limit_window_seconds"), window.Get("used_percent"), window.Get("reset_at")
		if duration.Type != ojson.Number || used.Type != ojson.Number || reset.Type != ojson.Number {
			continue
		}
		if seconds := duration.Float(); seconds == 18000 || seconds == 604800 {
			q.observe(int(seconds)/60, used.Float(), at, time.Unix(reset.Int(), 0))
		}
	}
	s.quotas[id] = q
}
