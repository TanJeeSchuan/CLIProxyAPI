package codex

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

func TestFetchCatalogNormalizesUpstreamModelsAndExcludesUnsupported(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	var gotPath, gotQuery, gotAuth, gotAccount, gotUA string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		gotAuth = r.Header.Get("Authorization")
		gotAccount = r.Header.Get("Chatgpt-Account-Id")
		gotUA = r.Header.Get("User-Agent")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"models": [
				{
					"slug": "gpt-6.2-sol",
					"display_name": "GPT 6.2 Sol",
					"visibility": "list",
					"supported_in_api": true,
					"context_window": 272000,
					"input_modalities": ["text", "image"],
					"supported_reasoning_levels": [{"effort":"low"},{"effort":"high"}]
				},
				{
					"slug": "gpt-reserve",
					"display_name": "GPT Reserve",
					"description": "Unlisted upstream model",
					"visibility": "hide",
					"supported_in_api": true,
					"context_window": 400000,
					"input_modalities": ["text", "image"],
					"supported_reasoning_levels": [{"effort":"medium"},{"effort":"max"}]
				},
				{
					"slug": "gpt-web-only",
					"supported_in_api": false
				}
			]
		}`))
	}))
	defer server.Close()

	cat, err := fetchCatalogAt(context.Background(), server.Client(), server.URL+"/backend-api/codex", "tok-123", "acct-456", now)
	if err != nil {
		t.Fatalf("fetchCatalogAt() error = %v", err)
	}
	if gotPath != "/backend-api/codex/models" || gotQuery != "client_version="+CatalogClientVersion {
		t.Fatalf("request = %s?%s, want /backend-api/codex/models?client_version=%s", gotPath, gotQuery, CatalogClientVersion)
	}
	if gotAuth != "Bearer tok-123" || gotAccount != "acct-456" || gotUA != "codex_cli_rs/"+CatalogClientVersion {
		t.Fatalf("headers auth=%q acct=%q ua=%q", gotAuth, gotAccount, gotUA)
	}

	byID := make(map[string]bool)
	var reserveContext int
	var reserveLevels []string
	for _, m := range cat.Models() {
		byID[m.ID] = true
		if m.ID == "gpt-reserve" {
			reserveContext = m.ContextLength
			if m.Thinking != nil {
				reserveLevels = m.Thinking.Levels
			}
		}
	}
	if !byID["gpt-6.2-sol"] || !byID["gpt-reserve"] {
		t.Fatalf("missing expected upstream models: %v", byID)
	}
	if !byID["gpt-image-2.6"] {
		t.Fatalf("expected Codex builtin image model gpt-image-2.6 in catalog: %v", byID)
	}
	if byID["gpt-web-only"] {
		t.Fatalf("supported_in_api=false model must be excluded")
	}
	if byID["gpt-6-chat-thinking"] {
		t.Fatalf("fake model absent from upstream must not appear in live catalog")
	}
	if reserveContext != 400000 || !slices.Equal(reserveLevels, []string{"medium", "max"}) {
		t.Fatalf("gpt-reserve metadata context=%d levels=%v", reserveContext, reserveLevels)
	}
	if cat.NeedsRefresh(now.Add(CatalogMaxAge/2 - time.Second)) {
		t.Fatal("NeedsRefresh() = true before half-life")
	}
	if !cat.NeedsRefresh(now.Add(CatalogMaxAge / 2)) {
		t.Fatal("NeedsRefresh() = false at half-life")
	}
}

func TestParseCatalogRejectsEmptyModelList(t *testing.T) {
	if _, err := ParseCatalog([]byte(`{"models":[]}`), time.Now()); err == nil {
		t.Fatal("expected error for empty upstream model list")
	}
}

func TestSameModelsTracksCapabilities(t *testing.T) {
	info := &registry.ModelInfo{ID: "same", ContextLength: 128000}
	snapshot := func() *Catalog { return NewCatalog([]*registry.ModelInfo{info}, time.Now()) }
	before := snapshot()
	info.Created++
	if !before.SameModels(snapshot()) {
		t.Fatal("discovery timestamp changed catalog")
	}
	info.ContextLength++
	if before.SameModels(snapshot()) {
		t.Fatal("lost capability update")
	}
}
