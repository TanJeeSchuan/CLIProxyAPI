package cliproxy

import (
	"context"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestCodexCatalogRefresherReplacesStaticModelsAndSelfHeals(t *testing.T) {
	cfg := &config.Config{}
	mgr := coreauth.NewManager(nil, nil, nil)
	mgr.SetConfig(cfg)
	svc := &Service{cfg: cfg, coreManager: mgr}

	var mu sync.Mutex
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advanceNow := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	var fetches atomic.Int32
	publishedCh := make(chan string, 8)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	r := &codexCatalogRefresher{
		service:  svc,
		cancel:   cancel,
		done:     make(chan struct{}),
		wake:     make(chan struct{}, 1),
		jobs:     make(chan *codexCatalogJob, 1),
		results:  make(chan *codexCatalogJob, 1),
		nowFn:    getNow,
		states:   make(map[string]*codexCatalogState),
		inFlight: make(map[string]*codexCatalogJob),
		onPublished: func(authID string) {
			publishedCh <- authID
		},
		fetchFn: func(_ context.Context, _ *http.Client, _, _, _ string) (*codex.Catalog, error) {
			n := fetches.Add(1)
			if n == 1 {
				return codex.NewCatalog([]*registry.ModelInfo{
					{ID: "gpt-6.2-sol", Object: "model", OwnedBy: "openai", Type: "codex"},
					{ID: "gpt-soon-revoked", Object: "model", OwnedBy: "openai", Type: "codex"},
				}, getNow()), nil
			}
			// Second fetch (after self-heal): gpt-soon-revoked is gone.
			return codex.NewCatalog([]*registry.ModelInfo{
				{ID: "gpt-6.2-sol", Object: "model", OwnedBy: "openai", Type: "codex"},
			}, getNow()), nil
		},
	}
	r.removeHook = mgr.AddHook(r)
	svc.codexCatalogs = r
	go r.run(ctx)
	t.Cleanup(func() {
		cancel()
		<-r.done
	})

	authID := t.Name() + "-codex-oauth"
	auth, err := mgr.Register(t.Context(), &coreauth.Auth{
		ID:         authID,
		Provider:   "codex",
		Status:     coreauth.StatusActive,
		Attributes: map[string]string{"plan_type": "plus"},
		Metadata:   map[string]any{"access_token": "tok-1", "account_id": "acct-1"},
	})
	if err != nil {
		t.Fatalf("Register() error = %v", err)
	}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })

	waitForPublish := func(wantRevoked bool) {
		t.Helper()
		timeout := time.After(5 * time.Second)
		for {
			select {
			case <-publishedCh:
				reg := GlobalModelRegistry()
				hasSol := reg.ClientSupportsModel(auth.ID, "gpt-6.2-sol")
				hasFake := reg.ClientSupportsModel(auth.ID, "gpt-6-chat-thinking")
				hasRevoked := reg.ClientSupportsModel(auth.ID, "gpt-soon-revoked")
				if hasSol && !hasFake && hasRevoked == wantRevoked {
					return
				}
			case <-timeout:
				t.Fatalf("timed out waiting for registry (wantRevoked=%t): models=%v", wantRevoked, GlobalModelRegistry().GetModelsForClient(auth.ID))
			}
		}
	}

	waitForPublish(true)

	// Simulate an upstream model_not_in_access failure on gpt-soon-revoked.
	advanceNow(codex.CatalogSelfHealMinInterval)
	r.OnResult(t.Context(), coreauth.Result{
		AuthID:   auth.ID,
		Provider: "codex",
		Model:    "gpt-soon-revoked",
		Success:  false,
		Error: &coreauth.Error{
			HTTPStatus: http.StatusBadRequest,
			Code:       "model_not_found",
			Message:    "The 'gpt-soon-revoked' model is not supported when using Codex with a ChatGPT account.",
		},
	})

	waitForPublish(false)
	if got := fetches.Load(); got != 2 {
		t.Fatalf("fetches = %d, want 2", got)
	}
}
