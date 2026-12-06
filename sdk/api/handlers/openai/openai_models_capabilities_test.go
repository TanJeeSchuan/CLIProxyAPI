package openai

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestOpenAIModelsRichCapabilitiesAndMinimalEscapeHatch(t *testing.T) {
	gin.SetMode(gin.TestMode)
	reg := registry.GetGlobalRegistry()

	cfg := &internalconfig.Config{SDKConfig: sdkconfig.SDKConfig{Decisions: internalconfig.DecisionsConfig{Enabled: true}}}
	mgr := coreauth.NewManager(nil, nil, nil)
	mgr.SetConfig(cfg)
	mgr.RegisterExecutor(&codexDecisionsExecutor{})

	codexAuth := &coreauth.Auth{ID: t.Name() + "-codex", Provider: "codex", Status: coreauth.StatusActive}
	if _, err := mgr.Register(t.Context(), codexAuth); err != nil {
		t.Fatalf("Register(codex) error = %v", err)
	}
	pluginClientID := t.Name() + "-ocg"

	reg.RegisterClient(codexAuth.ID, "codex", []*registry.ModelInfo{
		{
			ID:                       "cap-test-chat",
			Object:                   "model",
			OwnedBy:                  "openai",
			Type:                     "codex",
			DisplayName:              "Cap Test Chat",
			ContextLength:            272000,
			MaxCompletionTokens:      128000,
			SupportedInputModalities: []string{"TEXT", "IMAGE"},
			Thinking:                 &registry.ThinkingSupport{Levels: []string{"low", "high"}, ZeroAllowed: true},
		},
		{
			ID:                       "gpt-6-luna",
			Object:                   "model",
			OwnedBy:                  "openai",
			Type:                     "codex",
			DisplayName:              "GPT 6 Luna",
			ContextLength:            200000,
			SupportedInputModalities: []string{"TEXT"},
		},
		{
			ID:      "gpt-image-2.6",
			Object:  "model",
			OwnedBy: "openai",
			Type:    registry.OpenAIImageModelType,
		},
	})
	reg.RegisterClient(pluginClientID, "opencode-go", []*registry.ModelInfo{
		{
			ID:                "opencode-go/cap-test-decision",
			Object:            "model",
			OwnedBy:           "opencode-go",
			Type:              "opencode-go",
			DisplayName:       "Cap Test Decision",
			SupportsDecisions: true,
		},
	})
	t.Cleanup(func() {
		reg.UnregisterClient(codexAuth.ID)
		reg.UnregisterClient(pluginClientID)
	})

	h := NewOpenAIAPIHandler(handlers.NewBaseAPIHandlers(&cfg.SDKConfig, mgr))
	router := gin.New()
	router.GET("/v1/models", h.OpenAIModels)

	// Default: rich capabilities + guide pointer + Link header.
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v1/models status = %d body = %s", rec.Code, rec.Body.String())
	}
	if link := rec.Header().Get("Link"); link != `</v1/guide>; rel="describedby"` {
		t.Fatalf("Link header = %q, want </v1/guide>; rel=\"describedby\"", link)
	}
	body := rec.Body.Bytes()
	if got := ojson.GetBytes(body, "guide").String(); got != "/v1/guide" {
		t.Fatalf("guide = %q, want /v1/guide", got)
	}

	chatEntry := ojson.GetBytes(body, `data.#(id=="cap-test-chat")`)
	if !chatEntry.Exists() {
		t.Fatalf("cap-test-chat missing from /v1/models: %s", body)
	}
	if chatEntry.Get("display_name").String() != "Cap Test Chat" ||
		chatEntry.Get("context_length").Int() != 272000 ||
		chatEntry.Get("max_completion_tokens").Int() != 128000 ||
		!chatEntry.Get("reasoning.zero_allowed").Bool() {
		t.Fatalf("cap-test-chat capabilities incomplete: %s", chatEntry.Raw)
	}
	if !strings.Contains(chatEntry.Get("supported_endpoints").Raw, "/v1/chat/completions") ||
		strings.Contains(chatEntry.Get("supported_endpoints").Raw, "/v1/decisions") {
		t.Fatalf("cap-test-chat supported_endpoints = %s", chatEntry.Get("supported_endpoints").Raw)
	}

	lunaEntry := ojson.GetBytes(body, `data.#(id=="gpt-6-luna")`)
	if !strings.Contains(lunaEntry.Get("supported_endpoints").Raw, "/v1/decisions") ||
		!strings.Contains(lunaEntry.Get("supported_endpoints").Raw, "/v1/responses") {
		t.Fatalf("gpt-6-luna supported_endpoints = %s", lunaEntry.Get("supported_endpoints").Raw)
	}

	decOnly := ojson.GetBytes(body, `data.#(id=="opencode-go/cap-test-decision")`)
	if decOnly.Get("supported_endpoints").Raw != `["/v1/decisions"]` {
		t.Fatalf("decision-only supported_endpoints = %s, want [\"/v1/decisions\"]", decOnly.Get("supported_endpoints").Raw)
	}

	imgEntry := ojson.GetBytes(body, `data.#(id=="gpt-image-2.6")`)
	if imgEntry.Get("supported_endpoints").Raw != `["/v1/images/generations","/v1/images/edits"]` {
		t.Fatalf("image supported_endpoints = %s", imgEntry.Get("supported_endpoints").Raw)
	}
	if !strings.Contains(imgEntry.Get("image_generation.sizes").Raw, "1024x1536") ||
		!strings.Contains(imgEntry.Get("image_generation.qualities").Raw, "high") ||
		!strings.Contains(imgEntry.Get("image_generation.backgrounds").Raw, "transparent") ||
		!strings.Contains(imgEntry.Get("image_generation.output_formats").Raw, "webp") ||
		!strings.Contains(imgEntry.Get("image_generation.input_fidelity").Raw, "high") ||
		!imgEntry.Get("image_generation.streaming").Bool() ||
		!imgEntry.Get("image_generation.edit_mask").Bool() {
		t.Fatalf("image_generation options incomplete: %s", imgEntry.Raw)
	}

	// Minimal escape hatch: bare 4 fields, no guide key.
	recMin := httptest.NewRecorder()
	router.ServeHTTP(recMin, httptest.NewRequest(http.MethodGet, "/v1/models?minimal=true", nil))
	minBody := recMin.Body.Bytes()
	if ojson.GetBytes(minBody, "guide").Exists() {
		t.Fatalf("minimal=true should omit guide: %s", minBody)
	}
	minChat := ojson.GetBytes(minBody, `data.#(id=="cap-test-chat")`)
	if minChat.Get("supported_endpoints").Exists() || minChat.Get("context_length").Exists() {
		t.Fatalf("minimal=true should omit capability fields: %s", minChat.Raw)
	}
}

func TestOpenAIGuideMarkdownAndJSON(t *testing.T) {
	gin.SetMode(gin.TestMode)
	reg := registry.GetGlobalRegistry()
	clientID := t.Name() + "-client"
	reg.RegisterClient(clientID, "codex", []*registry.ModelInfo{
		{ID: "guide-test-model", Object: "model", OwnedBy: "openai", Type: "codex"},
		{ID: "gpt-image-2.6", Object: "model", OwnedBy: "openai", Type: registry.OpenAIImageModelType},
	})
	t.Cleanup(func() { reg.UnregisterClient(clientID) })

	h := NewOpenAIAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil))
	router := gin.New()
	router.GET("/v1", h.OpenAIGuide)
	router.GET("/v1/guide", h.OpenAIGuide)

	// Default Markdown with CF-Visitor HTTPS overriding HTTP X-Forwarded-Proto (Cloudflare Tunnel -> Caddy).
	req := httptest.NewRequest(http.MethodGet, "/v1/guide", nil)
	req.Header.Set("CF-Visitor", `{"scheme":"https"}`)
	req.Header.Set("X-Forwarded-Proto", "http")
	req.Header.Set("X-Forwarded-Host", "api.tanjs.dev")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v1/guide status = %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/markdown") {
		t.Fatalf("Content-Type = %q, want text/markdown", ct)
	}
	md := rec.Body.String()
	for _, want := range []string{
		"https://api.tanjs.dev",
		"OPENAI_BASE_URL=https://api.tanjs.dev/v1",
		"ANTHROPIC_BASE_URL=https://api.tanjs.dev",
		"/v1/models",
		"supported_endpoints",
		"/v1/images/generations",
	} {
		if !strings.Contains(md, want) {
			t.Fatalf("guide markdown missing %q:\n%s", want, md)
		}
	}

	// JSON format negotiation.
	reqJSON := httptest.NewRequest(http.MethodGet, "/v1", nil)
	reqJSON.Header.Set("Accept", "application/json")
	reqJSON.Header.Set("X-Forwarded-Proto", "https")
	reqJSON.Header.Set("X-Forwarded-Host", "api.tanjs.dev")
	recJSON := httptest.NewRecorder()
	router.ServeHTTP(recJSON, reqJSON)
	if recJSON.Code != http.StatusOK {
		t.Fatalf("GET /v1 JSON status = %d", recJSON.Code)
	}
	if got := ojson.GetBytes(recJSON.Body.Bytes(), "base_url").String(); got != "https://api.tanjs.dev" {
		t.Fatalf("base_url = %q, want https://api.tanjs.dev", got)
	}
	if got := ojson.GetBytes(recJSON.Body.Bytes(), "sdk_env.openai.OPENAI_BASE_URL").String(); got != "https://api.tanjs.dev/v1" {
		t.Fatalf("OPENAI_BASE_URL = %q", got)
	}
}
