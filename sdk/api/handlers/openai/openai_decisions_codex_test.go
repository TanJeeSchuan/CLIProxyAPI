package openai

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type codexDecisionsExecutor struct{ calls []sdktranslator.Format }

func (*codexDecisionsExecutor) Identifier() string { return "codex" }

func (e *codexDecisionsExecutor) Execute(_ context.Context, _ *coreauth.Auth, _ coreexecutor.Request, opts coreexecutor.Options) (coreexecutor.Response, error) {
	e.calls = append(e.calls, opts.SourceFormat)
	return coreexecutor.Response{Payload: []byte(decisionsKeepAliveResponse)}, nil
}

func (*codexDecisionsExecutor) ExecuteStream(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	return nil, errors.New("unexpected streaming execution")
}

func (*codexDecisionsExecutor) Refresh(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	return auth, nil
}

func (*codexDecisionsExecutor) CountTokens(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, errors.New("unexpected token count")
}

func (*codexDecisionsExecutor) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	return nil, errors.New("unexpected HTTP execution")
}

func TestDecisionsCodexPassThrough(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name    string
		enabled bool
	}{
		{name: "enabled", enabled: true},
		{name: "disabled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			executor := &codexDecisionsExecutor{}
			manager := coreauth.NewManager(nil, nil, nil)
			cfg := &internalconfig.Config{SDKConfig: sdkconfig.SDKConfig{Decisions: internalconfig.DecisionsConfig{Enabled: tc.enabled}}}
			manager.SetConfig(cfg)
			manager.RegisterExecutor(executor)
			auth := &coreauth.Auth{ID: t.Name(), Provider: "codex", Status: coreauth.StatusActive}
			if _, errRegister := manager.Register(t.Context(), auth); errRegister != nil {
				t.Fatalf("register auth: %v", errRegister)
			}
			registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: "gpt-6-luna"}})
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })

			if providers := manager.DecisionsProvidersForModel("gpt-6-luna"); slices.Contains(providers, "codex") != tc.enabled {
				t.Fatalf("decisions providers = %v with Codex enabled = %t", providers, tc.enabled)
			}
			router := gin.New()
			router.POST("/v1/decisions", NewOpenAIAPIHandler(handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager)).Decisions)
			request := httptest.NewRequest(http.MethodPost, "/v1/decisions", strings.NewReader(`{"model":"gpt-6-luna","input":"urgent ticket","questions":[{"type":"predicate","name":"urgent","instructions":"Is it urgent?"}]}`))
			request.Header.Set("Content-Type", "application/json")
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, request)

			if !tc.enabled {
				if len(executor.calls) != 0 || recorder.Code == http.StatusOK {
					t.Fatalf("disabled pass-through reached Codex: status=%d calls=%v body=%s", recorder.Code, executor.calls, recorder.Body.String())
				}
				return
			}
			if recorder.Code != http.StatusOK || strings.TrimSpace(recorder.Body.String()) != decisionsKeepAliveResponse {
				t.Fatalf("status = %d body = %s", recorder.Code, recorder.Body.String())
			}
			if len(executor.calls) != 1 || executor.calls[0] != sdktranslator.FormatOpenAIDecisions {
				t.Fatalf("codex executor calls = %v, want one %s call", executor.calls, sdktranslator.FormatOpenAIDecisions)
			}
		})
	}
}

func TestDecisionsCodexPassThroughRestrictsModelsAndExcludesAPIKeys(t *testing.T) {
	gin.SetMode(gin.TestMode)
	executor := &codexDecisionsExecutor{}
	manager := coreauth.NewManager(nil, nil, nil)
	cfg := &internalconfig.Config{SDKConfig: sdkconfig.SDKConfig{Decisions: internalconfig.DecisionsConfig{Enabled: true}}}
	manager.SetConfig(cfg)
	manager.RegisterExecutor(executor)

	oauthAuth := &coreauth.Auth{ID: t.Name() + "-oauth", Provider: "codex", Status: coreauth.StatusActive}
	apiKeyAuth := &coreauth.Auth{
		ID:         t.Name() + "-apikey",
		Provider:   "codex",
		Status:     coreauth.StatusActive,
		Attributes: map[string]string{"api_key": "sk-deepseek-key"},
	}
	if _, errReg := manager.Register(t.Context(), oauthAuth); errReg != nil {
		t.Fatalf("register oauth auth: %v", errReg)
	}
	if _, errReg := manager.Register(t.Context(), apiKeyAuth); errReg != nil {
		t.Fatalf("register apikey auth: %v", errReg)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(oauthAuth.ID, oauthAuth.Provider, []*registry.ModelInfo{
		{ID: "gpt-6-luna"},
		{ID: "gpt-6.2-sol"},
	})
	reg.RegisterClient(apiKeyAuth.ID, apiKeyAuth.Provider, []*registry.ModelInfo{
		{ID: "deepseek/deepseek-flash"},
		{ID: "gpt-6-luna"},
	})
	t.Cleanup(func() {
		reg.UnregisterClient(oauthAuth.ID)
		reg.UnregisterClient(apiKeyAuth.ID)
	})

	if providers := manager.DecisionsProvidersForModel("gpt-6-luna"); !slices.Contains(providers, "codex") {
		t.Fatalf("gpt-6-luna decisions providers = %v, want codex", providers)
	}
	if providers := manager.DecisionsProvidersForModel("gpt-6.2-sol"); len(providers) != 0 {
		t.Fatalf("non-decisions Codex model gpt-6.2-sol providers = %v, want empty", providers)
	}
	if providers := manager.DecisionsProvidersForModel("deepseek/deepseek-flash"); len(providers) != 0 {
		t.Fatalf("api-keys.codex model deepseek/deepseek-flash providers = %v, want empty", providers)
	}

	router := gin.New()
	router.POST("/v1/decisions", NewOpenAIAPIHandler(handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager)).Decisions)
	for _, blocked := range []string{"gpt-6.2-sol", "deepseek/deepseek-flash"} {
		req := httptest.NewRequest(http.MethodPost, "/v1/decisions", strings.NewReader(`{"model":"`+blocked+`","input":"x","questions":[{"type":"predicate","name":"ok","instructions":"ok?"}]}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("POST /v1/decisions model=%s status = %d, want 404: %s", blocked, rec.Code, rec.Body.String())
		}
	}
	if len(executor.calls) != 0 {
		t.Fatalf("blocked models invoked codex executor %d times, want 0", len(executor.calls))
	}
}
