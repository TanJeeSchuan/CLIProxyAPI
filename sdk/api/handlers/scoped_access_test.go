package handlers

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/access"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestScopedDirectPluginDenied(t *testing.T) {
	h := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, coreauth.NewManager(nil, nil, nil))
	host := &handlerDirectExecutorRouteHost{}
	host.hasRouters = true
	host.route = func(context.Context, pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, bool) {
		return pluginapi.ModelRouteResponse{Handled: true, TargetKind: pluginapi.ModelRouteTargetExecutor, Target: "hidden"}, true
	}
	h.SetModelRouterHost(host)
	ctx := access.WithScope(context.Background(), &access.Scope{{Provider: "codex"}})
	_, _, err := h.ExecuteWithAuthManager(ctx, "openai", "plugin-only-route", nil, "")
	if err == nil || err.StatusCode != 403 || host.called || host.lastPluginID != "" {
		t.Fatalf("direct route: %v called=%t plugin=%s", err, host.called, host.lastPluginID)
	}
}

func TestETagUsesInterceptedCatalog(t *testing.T) {
	h := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil)
	body := []byte(`{"data":[{"id":"first"}]}`)
	h.SetPluginHost(&handlerInterceptorTestHost{interceptResponse: func(context.Context, pluginapi.ResponseInterceptRequest) pluginapi.ResponseInterceptResponse {
		return pluginapi.ResponseInterceptResponse{Body: body}
	}})
	get := func(tag string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest("GET", "/v1/models", nil)
		c.Request.Header.Set("If-None-Match", tag)
		h.WriteModelListResponse(c, "openai", gin.H{"data": []string{}})
		return rec
	}
	first := get("")
	body = []byte(`{"data":[{"id":"second"}]}`)
	second := get(first.Header().Get("ETag"))
	if second.Code != 200 || second.Body.String() != string(body) || first.Header().Get("ETag") == second.Header().Get("ETag") {
		t.Fatalf("stale catalog %d %s", second.Code, second.Body)
	}
}

func TestScopedInterceptorCannotRestoreHiddenRoutes(t *testing.T) {
	h := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil)
	h.SetPluginHost(&handlerInterceptorTestHost{interceptResponse: func(context.Context, pluginapi.ResponseInterceptRequest) pluginapi.ResponseInterceptResponse {
		return pluginapi.ResponseInterceptResponse{Body: []byte(`{"data":[{"id":"allowed","context_length":12345},{"id":"hidden"}]}`)}
	}})
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequestWithContext(access.WithScope(t.Context(), &access.Scope{{Provider: "codex"}}), "GET", "/v1/models", nil)
	h.WriteModelListResponse(c, "openai", []byte(`{"data":[{"id":"allowed","context_length":8192},{"id":"removed"}]}`))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "8192") || strings.Contains(rec.Body.String(), "hidden") || strings.Contains(rec.Body.String(), "removed") {
		t.Fatalf("invalid scoped catalog %d %s", rec.Code, rec.Body)
	}
}
