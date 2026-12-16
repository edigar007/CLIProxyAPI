package cliproxy

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	runtimeexecutor "github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestWeeklyFillFirstKeepsCurrentUntilExhaustion(t *testing.T) {
	cfg := &config.Config{}
	cfg.Routing.Strategy = "fill-first-weekly"
	sel := newRoutingSelector(normalizedRoutingRuntimeState(cfg))
	at := time.Now().Add(-time.Minute)
	credential := func(id string, used int) *auth.Auth {
		a := &auth.Auth{ID: id, Provider: "codex", Metadata: map[string]any{"account_id": "shared", "access_token": "synthetic"}}
		at = at.Add(time.Second)
		a.Quota.ObserveResponseHeadersForProvider("codex", http.Header{
			"X-Codex-Secondary-Window-Minutes":      {"10080"},
			"X-Codex-Secondary-Used-Percent":        {strconv.Itoa(used)},
			"X-Codex-Secondary-Reset-After-Seconds": {"3600"},
		}, at)
		return a
	}
	a, b, c := credential("a", 72), credential("b", 1), credential("c", 23)
	pick := func(model, want string) {
		t.Helper()
		got, err := sel.Pick(t.Context(), "mixed", model, executor.Options{}, []*auth.Auth{a, b, c})
		if err != nil {
			t.Fatal(err)
		}
		if got.ID != want {
			t.Fatalf("picked %s, want %s", got.ID, want)
		}
	}
	pick("model-a", "b")
	b = credential("b", 30)
	pick("model-b", "b")
	b.Unavailable = true
	b.NextRetryAfter = time.Now().Add(time.Hour)
	pick("model-a", "c")
	b = credential("b", 0)
	pick("model-a", "c")
}

func TestWeeklyFillFirstRefreshMixedCredentials(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.Header.Get("ChatGPT-Account-Id") != "shared" {
			t.Error("unexpected usage request")
			w.WriteHeader(400)
			return
		}
		used, ok := map[string]int{"Bearer oauth": 72, "Bearer at-pat": 1}[r.Header.Get("Authorization")]
		if !ok {
			w.WriteHeader(401)
			return
		}
		fmt.Fprintf(w, `{"rate_limit":{"primary_window":{"limit_window_seconds":604800,"used_percent":%d,"reset_at":%d},"secondary_window":{"limit_window_seconds":18000,"used_percent":0,"reset_at":%d}}}`, used, time.Now().Unix()+86400, time.Now().Unix()+600)
	}))
	defer server.Close()
	t.Setenv("CODEX_USAGE_URL", server.URL)
	cfg := &config.Config{}
	cfg.Routing.Strategy = "fill-first-weekly"
	m := auth.NewManager(nil, newRoutingSelector(normalizedRoutingRuntimeState(cfg)), nil)
	m.SetConfig(cfg)
	for id, token := range map[string]string{"a": "oauth", "b": "at-pat"} {
		meta := map[string]any{"access_token": token, "account_id": "shared"}
		if id == "a" {
			meta["refresh_token"] = "synthetic"
		}
		if _, err := m.Register(t.Context(), &auth.Auth{ID: id, Provider: "codex", Metadata: meta}); err != nil {
			t.Fatal(err)
		}
	}
	m.RefreshWeeklyQuotas(t.Context())
	got, err := m.Selector().Pick(t.Context(), "codex", "model", executor.Options{}, m.List())
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != "b" {
		t.Fatalf("picked %s, want PAT b", got.ID)
	}
}

func TestWeeklyFillFirstManagerPriorityAndFiveHourLimit(t *testing.T) {
	cfg := &config.Config{}
	cfg.Routing.Strategy = "fill-first-weekly"
	m := auth.NewManager(nil, newRoutingSelector(normalizedRoutingRuntimeState(cfg)), nil)
	m.RegisterExecutor(runtimeexecutor.NewCodexExecutor(cfg))
	at := time.Now().Add(-time.Minute)
	register := func(id, priority, week, short string) {
		at = at.Add(time.Second)
		a := &auth.Auth{ID: id, Provider: "codex", Attributes: map[string]string{"priority": priority}}
		a.Quota.ObserveResponseHeadersForProvider("codex", http.Header{
			"X-Codex-Primary-Window-Minutes": {"300"}, "X-Codex-Primary-Used-Percent": {short}, "X-Codex-Primary-Reset-After-Seconds": {"600"},
			"X-Codex-Secondary-Window-Minutes": {"10080"}, "X-Codex-Secondary-Used-Percent": {week}, "X-Codex-Secondary-Reset-After-Seconds": {"3600"},
		}, at)
		if _, err := m.Register(t.Context(), a); err != nil {
			t.Fatal(err)
		}
	}
	pick := func(want string) {
		t.Helper()
		got, err := m.SelectAuth(t.Context(), "codex", "", executor.Options{})
		if err != nil {
			t.Fatal(err)
		}
		if got.ID != want {
			t.Fatalf("picked %s, want %s", got.ID, want)
		}
	}
	register("a", "4", "50", "50")
	register("b", "4", "50", "20")
	register("c", "3", "0", "0")
	pick("b")
	register("b", "4", "50", "100")
	pick("a")
	register("a", "4", "100", "5")
	pick("c")
	register("c", "3", "0", "100")
	if _, err := m.SelectAuth(t.Context(), "codex", "", executor.Options{}); err == nil {
		t.Fatal("all credentials exhausted")
	}
	register("b", "4", "50", "0")
	pick("b")
}

func TestWeeklyFillFirstDoesNotLockPartialStartupSnapshot(t *testing.T) {
	cfg := &config.Config{}
	cfg.Routing.Strategy = "fill-first-weekly"
	m := auth.NewManager(nil, newRoutingSelector(normalizedRoutingRuntimeState(cfg)), nil)
	for _, id := range []string{"a", "b"} {
		if _, err := m.Register(t.Context(), &auth.Auth{ID: id, Provider: "codex", Metadata: map[string]any{"access_token": id}}); err != nil {
			t.Fatal(err)
		}
	}
	pick := func() string {
		a, err := m.Selector().Pick(t.Context(), "codex", "model", executor.Options{}, m.List())
		if err != nil {
			t.Error(err)
			return ""
		}
		return a.ID
	}
	var requests atomic.Int32
	last := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		used := 70
		if requests.Add(1) == 2 {
			// The second probe is still in flight while the first client request arrives.
			pick()
			last <- strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			used = 1
		}
		fmt.Fprintf(w, `{"rate_limit":{"secondary_window":{"limit_window_seconds":604800,"used_percent":%d,"reset_at":%d}}}`, used, time.Now().Unix()+3600)
	}))
	defer server.Close()
	t.Setenv("CODEX_USAGE_URL", server.URL)
	m.RefreshWeeklyQuotas(t.Context())
	if requests.Load() != 2 {
		t.Fatalf("got %d probes", requests.Load())
	}
	if got, want := pick(), <-last; got != want {
		t.Fatalf("stuck on %s after startup, want %s", got, want)
	}
}

func TestWeeklyFillFirstConfigAndTransport(t *testing.T) {
	cfg, err := config.ParseConfigBytes([]byte("routing:\n  strategy: fill-first-weekly\n  quota-refresh-interval: 10m\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Routing.QuotaRefreshInterval != "10m" {
		t.Fatal("refresh interval lost")
	}
	sel := newRoutingSelector(normalizedRoutingRuntimeState(cfg))
	a := &auth.Auth{ID: "a", Provider: "codex"}
	b := &auth.Auth{ID: "b", Provider: "codex", Attributes: map[string]string{"websockets": "true"}}
	candidates := []*auth.Auth{b, a}
	pick := func(ctx context.Context, want string) {
		t.Helper()
		got, errPick := sel.Pick(ctx, "mixed", "model", executor.Options{}, candidates)
		if errPick != nil {
			t.Fatal(errPick)
		}
		if got.ID != want {
			t.Fatalf("picked %s, want %s", got.ID, want)
		}
	}
	pick(t.Context(), "a")
	pick(executor.WithDownstreamWebsocket(t.Context()), "b")
	b.Quota.ObserveResponseHeadersForProvider("codex", http.Header{
		"X-Codex-Secondary-Window-Minutes":      {"10080"},
		"X-Codex-Secondary-Used-Percent":        {"1"},
		"X-Codex-Secondary-Reset-After-Seconds": {"60"},
	}, time.Now().Add(-time.Hour))
	pick(t.Context(), "a")
	cfg.Routing.Strategy = "fill-first"
	sel = newRoutingSelector(normalizedRoutingRuntimeState(cfg))
	b.Quota.ObservedAt = time.Now()
	pick(t.Context(), "a")
}
