package cliproxy

import (
	"context"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	claudecatalog "github.com/router-for-me/CLIProxyAPI/v8/internal/client/claude/catalog"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestClaudeCatalogRefresherReplacesStaticModelsAndSelfHeals(t *testing.T) {
	cfg := &config.Config{}
	mgr := coreauth.NewManager(nil, nil, nil)
	mgr.SetConfig(cfg)
	svc := &Service{cfg: cfg, coreManager: mgr}

	var mu sync.Mutex
	now := time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC)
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

	r := &claudeCatalogRefresher{
		service:  svc,
		cancel:   cancel,
		done:     make(chan struct{}),
		wake:     make(chan struct{}, 1),
		jobs:     make(chan *claudeCatalogJob, 1),
		results:  make(chan *claudeCatalogJob, 1),
		nowFn:    getNow,
		states:   make(map[string]*claudeCatalogState),
		inFlight: make(map[string]*claudeCatalogJob),
		onPublished: func(authID string) {
			publishedCh <- authID
		},
		fetchFn: func(_ context.Context, _ *http.Client, _ claudecatalog.FetchOptions) (*claudecatalog.Catalog, error) {
			n := fetches.Add(1)
			if n == 1 {
				return claudecatalog.NewCatalog([]*registry.ModelInfo{
					{ID: "claude-opus-5", Object: "model", OwnedBy: "anthropic", Type: "claude", ContextLength: 1000000, MaxCompletionTokens: 128000},
					{ID: "claude-soon-retired", Object: "model", OwnedBy: "anthropic", Type: "claude"},
				}, getNow()), nil
			}
			// Second fetch (after self-heal): claude-soon-retired is gone.
			return claudecatalog.NewCatalog([]*registry.ModelInfo{
				{ID: "claude-opus-5", Object: "model", OwnedBy: "anthropic", Type: "claude", ContextLength: 1000000, MaxCompletionTokens: 128000},
			}, getNow()), nil
		},
	}
	r.removeHook = mgr.AddHook(r)
	svc.claudeCatalogs = r
	go r.run(ctx)
	t.Cleanup(func() {
		cancel()
		<-r.done
	})

	authID := t.Name() + "-claude-oauth"
	auth, err := mgr.Register(t.Context(), &coreauth.Auth{
		ID:       authID,
		Provider: "claude",
		Status:   coreauth.StatusActive,
		Metadata: map[string]any{"access_token": "tok-claude-1"},
	})
	if err != nil {
		t.Fatalf("Register() error = %v", err)
	}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })

	waitForPublish := func(wantRetired bool) {
		t.Helper()
		timeout := time.After(5 * time.Second)
		for {
			select {
			case <-publishedCh:
				reg := GlobalModelRegistry()
				hasOpus5 := reg.ClientSupportsModel(auth.ID, "claude-opus-5")
				hasOld35 := reg.ClientSupportsModel(auth.ID, "claude-3-5-haiku-20241022")
				hasSoonRetired := reg.ClientSupportsModel(auth.ID, "claude-soon-retired")
				if hasOpus5 && !hasOld35 && hasSoonRetired == wantRetired {
					return
				}
			case <-timeout:
				t.Fatalf("timed out waiting for registry (wantRetired=%t): models=%v", wantRetired, GlobalModelRegistry().GetModelsForClient(auth.ID))
			}
		}
	}

	waitForPublish(true)

	// Simulate an upstream 404 model not_found_error on claude-soon-retired.
	advanceNow(claudecatalog.CatalogSelfHealMinInterval)
	r.OnResult(t.Context(), coreauth.Result{
		AuthID:   auth.ID,
		Provider: "claude",
		Model:    "claude-soon-retired",
		Success:  false,
		Error: &coreauth.Error{
			HTTPStatus: http.StatusNotFound,
			Code:       "not_found_error",
			Message:    "model: claude-soon-retired",
		},
	})

	waitForPublish(false)
	if got := fetches.Load(); got != 2 {
		t.Fatalf("fetches = %d, want 2", got)
	}
}
