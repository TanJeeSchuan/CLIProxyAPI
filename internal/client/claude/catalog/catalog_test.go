package catalog

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"
)

func TestFetchCatalogOAuthPaginationAndCapabilities(t *testing.T) {
	var seenPaths []string
	var seenAuth, seenBeta, seenVersion, seenUA string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenPaths = append(seenPaths, r.URL.RequestURI())
		seenAuth = r.Header.Get("Authorization")
		seenBeta = r.Header.Get("anthropic-beta")
		seenVersion = r.Header.Get("anthropic-version")
		seenUA = r.Header.Get("User-Agent")
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("after_id") == "" {
			_, _ = w.Write([]byte(`{
				"data": [
					{
						"id": "claude-sonnet-4-6",
						"display_name": "Claude Sonnet 4.6",
						"created_at": "2026-02-17T00:00:00Z",
						"max_input_tokens": 1000000,
						"max_tokens": 128000,
						"lifecycle": "active",
						"capabilities": {
							"effort": {"supported": true, "low": {"supported": true}, "medium": {"supported": true}, "high": {"supported": true}, "xhigh": {"supported": false}, "max": {"supported": true}},
							"image_input": {"supported": true},
							"pdf_input": {"supported": true},
							"thinking": {"supported": true, "types": {"enabled": {"supported": true}, "adaptive": {"supported": true}, "disabled": {"supported": true}}}
						}
					},
					{
						"id": "claude-sonnet-5-5",
						"display_name": "Claude Sonnet 5.5",
						"created_at": "2026-09-28T00:00:00Z",
						"max_input_tokens": 1000000,
						"max_tokens": 128000,
						"lifecycle": "active",
						"capabilities": {
							"effort": {"supported": true, "low": {"supported": true}, "medium": {"supported": true}, "high": {"supported": true}, "xhigh": {"supported": true}, "max": {"supported": true}},
							"image_input": {"supported": true},
							"pdf_input": {"supported": true},
							"thinking": {"supported": true, "types": {"enabled": {"supported": false}, "adaptive": {"supported": true}, "disabled": {"supported": false}}}
						}
					},
					{
						"id": "claude-old-retired",
						"display_name": "Retired Model",
						"lifecycle": "retired"
					}
				],
				"has_more": true,
				"last_id": "claude-old-retired"
			}`))
			return
		}
		_, _ = w.Write([]byte(`{
			"data": [
				{
					"id": "claude-opus-4-5-20251101",
					"display_name": "Claude Opus 4.5",
					"created_at": "2025-11-24T00:00:00Z",
					"max_input_tokens": 200000,
					"max_tokens": 64000,
					"lifecycle": "deprecated",
					"capabilities": {
						"effort": {"supported": true, "low": {"supported": true}, "medium": {"supported": true}, "high": {"supported": true}, "xhigh": {"supported": false}, "max": {"supported": false}},
						"image_input": {"supported": true},
						"pdf_input": {"supported": true},
						"thinking": {"supported": true, "types": {"enabled": {"supported": true}, "adaptive": {"supported": false}, "disabled": {"supported": true}}}
					}
				},
				{
					"id": "claude-haiku-4-5-20251001",
					"display_name": "Claude Haiku 4.5",
					"created_at": "2025-10-15T00:00:00Z",
					"max_input_tokens": 200000,
					"max_tokens": 64000,
					"lifecycle": "active",
					"capabilities": {
						"effort": {"supported": false, "low": {"supported": false}, "medium": {"supported": false}, "high": {"supported": false}, "xhigh": {"supported": false}, "max": {"supported": false}},
						"image_input": {"supported": true},
						"pdf_input": {"supported": true},
						"thinking": {"supported": true, "types": {"enabled": {"supported": true}, "adaptive": {"supported": false}, "disabled": {"supported": true}}}
					}
				}
			],
			"has_more": false,
			"last_id": "claude-haiku-4-5-20251001"
		}`))
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC)
	cat, err := fetchCatalogAt(t.Context(), srv.Client(), FetchOptions{
		BaseURL:     srv.URL + "/v1",
		AccessToken: "oauth-token-123",
		PrepareRequest: func(r *http.Request) {
			r.Header.Set("User-Agent", "claude-cli/2.1.258 (external, cli)")
		},
	}, now)
	if err != nil {
		t.Fatalf("fetchCatalogAt() error = %v", err)
	}
	if len(seenPaths) != 2 || seenPaths[0] != "/v1/models?limit=100" || seenPaths[1] != "/v1/models?after_id=claude-old-retired&limit=100" {
		t.Fatalf("unexpected request paths: %v", seenPaths)
	}
	if seenAuth != "Bearer oauth-token-123" || seenBeta != OAuthBetaHeader || seenVersion != AnthropicVersion || seenUA != "claude-cli/2.1.258 (external, cli)" {
		t.Fatalf("unexpected headers: auth=%q beta=%q version=%q ua=%q", seenAuth, seenBeta, seenVersion, seenUA)
	}

	byID := make(map[string]int)
	models := cat.Models()
	for i, m := range models {
		byID[m.ID] = i
	}
	if _, retiredPresent := byID["claude-old-retired"]; retiredPresent {
		t.Fatal("retired model should be filtered out")
	}
	if len(models) != 4 {
		t.Fatalf("len(models) = %d, want 4", len(models))
	}

	sonnet46 := models[byID["claude-sonnet-4-6"]]
	if sonnet46.ContextLength != 1000000 || sonnet46.MaxContextLength != 1000000 || sonnet46.MaxCompletionTokens != 128000 {
		t.Fatalf("claude-sonnet-4-6 limits = %d/%d/%d, want 1000000/1000000/128000", sonnet46.ContextLength, sonnet46.MaxContextLength, sonnet46.MaxCompletionTokens)
	}
	if !slices.Equal(sonnet46.SupportedInputModalities, []string{"text", "image", "pdf"}) {
		t.Fatalf("claude-sonnet-4-6 modalities = %v", sonnet46.SupportedInputModalities)
	}
	if sonnet46.Thinking == nil || !sonnet46.Thinking.Adaptive || !slices.Equal(sonnet46.Thinking.Levels, []string{"low", "medium", "high", "max"}) || !sonnet46.Thinking.ZeroAllowed || sonnet46.Thinking.Max <= 0 {
		t.Fatalf("claude-sonnet-4-6 thinking = %+v", sonnet46.Thinking)
	}

	sonnet55 := models[byID["claude-sonnet-5-5"]]
	if sonnet55.Thinking == nil || sonnet55.Thinking.ZeroAllowed || sonnet55.Thinking.Max != 0 || !slices.Equal(sonnet55.Thinking.Levels, []string{"low", "medium", "high", "xhigh", "max"}) {
		t.Fatalf("claude-sonnet-5-5 thinking = %+v, want adaptive levels with ZeroAllowed=false and Max=0", sonnet55.Thinking)
	}

	opus45 := models[byID["claude-opus-4-5-20251101"]]
	if opus45.Thinking == nil || opus45.Thinking.Adaptive || !slices.Equal(opus45.Thinking.Levels, []string{"low", "medium", "high"}) || !opus45.Thinking.ZeroAllowed {
		t.Fatalf("claude-opus-4-5-20251101 thinking = %+v", opus45.Thinking)
	}

	haiku45 := models[byID["claude-haiku-4-5-20251001"]]
	if haiku45.Thinking == nil || len(haiku45.Thinking.Levels) != 0 || haiku45.Thinking.Max <= 0 || !haiku45.Thinking.ZeroAllowed {
		t.Fatalf("claude-haiku-4-5-20251001 thinking = %+v", haiku45.Thinking)
	}
}

func TestFetchCatalogAPIKeyHeader(t *testing.T) {
	var seenAPIKey, seenAuth, seenBeta string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAPIKey = r.Header.Get("x-api-key")
		seenAuth = r.Header.Get("Authorization")
		seenBeta = r.Header.Get("anthropic-beta")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"claude-opus-5","display_name":"Claude Opus 5"}],"has_more":false}`))
	}))
	defer srv.Close()

	cat, err := FetchCatalog(t.Context(), srv.Client(), FetchOptions{
		BaseURL: srv.URL,
		APIKey:  "sk-ant-test",
	})
	if err != nil {
		t.Fatalf("FetchCatalog() error = %v", err)
	}
	if seenAPIKey != "sk-ant-test" || seenAuth != "" || seenBeta != "" {
		t.Fatalf("unexpected headers for API key auth: x-api-key=%q auth=%q beta=%q", seenAPIKey, seenAuth, seenBeta)
	}
	if len(cat.Models()) != 1 || cat.Models()[0].ID != "claude-opus-5" {
		t.Fatalf("unexpected models: %+v", cat.Models())
	}
}
