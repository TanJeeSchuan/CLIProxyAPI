package api

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	internalaccess "github.com/router-for-me/CLIProxyAPI/v8/internal/access"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/access"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type scopedExecutor struct {
	coreauth.ProviderExecutor
	provider string
	calls    int
}

func (e *scopedExecutor) Identifier() string { return e.provider }
func (e *scopedExecutor) Execute(context.Context, *coreauth.Auth, executor.Request, executor.Options) (executor.Response, error) {
	e.calls++
	return executor.Response{Payload: []byte(`{"id":"ok","choices":[]}`)}, nil
}

func TestScopedHTTP(t *testing.T) {
	cfg, err := config.ParseConfigBytes([]byte(`
access:
  api-keys: [full]
  scoped-api-keys:
    - name: caduceus
      key: pool
      allow:
        - provider: codex
    - key: second
      allow:
        - provider: claude
    - key: empty
      allow: []
`))
	if err != nil {
		t.Fatal(err)
	}
	cfg.AuthDir = t.TempDir()
	cfg.Decisions.Enabled = true
	keys := access.NewManager()
	if _, err = internalaccess.ApplyAccessProviders(keys, nil, cfg); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { access.UnregisterProvider(access.AccessProviderTypeConfigAPIKey) })
	mgr := coreauth.NewManager(nil, nil, nil)
	mgr.SetConfig(cfg)
	reg := registry.GetGlobalRegistry()
	add := func(provider string, models ...*registry.ModelInfo) *scopedExecutor {
		e := &scopedExecutor{provider: provider}
		mgr.RegisterExecutor(e)
		id := t.Name() + provider
		reg.RegisterClient(id, provider, models)
		t.Cleanup(func() { reg.UnregisterClient(id) })
		if _, err := mgr.Register(t.Context(), &coreauth.Auth{ID: id, Provider: provider, Status: coreauth.StatusActive}); err != nil {
			t.Fatal(err)
		}
		return e
	}
	codex := add("codex", &registry.ModelInfo{ID: "gpt-6-luna", Type: "codex", ContextLength: 32768, MaxCompletionTokens: 8192})
	claude := add("claude", &registry.ModelInfo{ID: "gpt-6-luna", Type: "claude", ContextLength: 8000, MaxCompletionTokens: 2000, Thinking: &registry.ThinkingSupport{Adaptive: true}}, &registry.ModelInfo{ID: "hidden/secret", Type: "claude"})
	server := NewServer(cfg, mgr, keys, filepath.Join(cfg.AuthDir, "config.yaml"))
	request := func(key, path, body, etag string) *httptest.ResponseRecorder {
		method := http.MethodGet
		if body != "" {
			method = http.MethodPost
		}
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if etag != "" {
			req.Header.Set("If-None-Match", etag)
		}
		if strings.Contains(path, "anthropic") {
			req.Header.Set("Anthropic-Version", "2023-06-01")
		}
		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, req)
		return rec
	}
	list := request("pool", "/v1/models", "", "")
	tag := list.Header().Get("ETag")
	first := ojson.GetBytes(list.Body.Bytes(), "data.0")
	if list.Code != 200 || strings.Contains(list.Body.String(), "hidden/secret") || first.Get("preferred_endpoint").String() != "/v1/responses" || first.Get("context_length").Int() != 32768 || first.Get("max_completion_tokens").Int() != 8192 || !strings.Contains(first.Get("supported_endpoints").String(), "/v1/decisions") || first.Get("reasoning").Exists() {
		t.Fatalf("pool: %d %s", list.Code, list.Body)
	}
	if tag != fmt.Sprintf(`W/"%x"`, sha256.Sum256(list.Body.Bytes())) || list.Header().Get("Cache-Control") != "private, no-cache" {
		t.Fatalf("headers %v", list.Header())
	}
	for _, match := range []string{tag, `"old", ` + tag[2:], "*"} {
		if rec := request("pool", "/v1/models", "", match); rec.Code != 304 || rec.Body.Len() != 0 || rec.Header().Get("ETag") != tag {
			t.Fatalf("conditional GET: %d %v %s", rec.Code, rec.Header(), rec.Body)
		}
	}
	other := request("second", "/v1/models", "", tag)
	if other.Code != 200 || other.Header().Get("ETag") == tag || !strings.Contains(other.Body.String(), `"adaptive":true`) || strings.Contains(other.Body.String(), "/v1/decisions") || !strings.Contains(other.Body.String(), `"preferred_endpoint":"/v1/messages"`) {
		t.Fatalf("other key: %d %s", other.Code, other.Body)
	}
	if rec := request("full", "/v1/models/gpt-6-luna", "", ""); rec.Code != 200 || strings.Contains(rec.Body.String(), "preferred_endpoint") {
		t.Fatalf("ambiguous route: %d %s", rec.Code, rec.Body)
	}
	for _, path := range []string{"/v1/models?minimal=1", "/v1/models?client_version=pi", "/v1/models?anthropic=1"} {
		if rec := request("pool", path, "", ""); rec.Code != 200 || strings.Contains(rec.Body.String(), "hidden/secret") || !strings.Contains(rec.Body.String(), "gpt-6-luna") {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body)
		}
	}
	if rec := request("pool", "/v1/models/hidden/secret", "", ""); rec.Code != 404 {
		t.Fatalf("detail: %d %s", rec.Code, rec.Body)
	}
	if rec := request("empty", "/v1/guide?format=json", "", ""); rec.Code != 200 || ojson.GetBytes(rec.Body.Bytes(), "available_models").Int() != 0 || strings.Contains(rec.Body.String(), "/v1/decisions") {
		t.Fatalf("empty: %d %s", rec.Code, rec.Body)
	}
	for _, path := range []string{"/v1/messages", "/v1/messages/count_tokens", "/v1/chat/completions", "/v1/responses", "/v1/decisions"} {
		body := `{"model":"hidden/secret","messages":[{"role":"user","content":"hi"}],"max_tokens":8,"input":"hi","questions":[{}]}`
		rec := request("pool", path, body, "")
		if rec.Code != 403 || ojson.GetBytes(rec.Body.Bytes(), "error.code").String() != "model_access_denied" || ojson.GetBytes(rec.Body.Bytes(), "error.type").String() != "permission_error" {
			t.Errorf("%s denial: %d %s", path, rec.Code, rec.Body)
		}
	}
	if rec := request("pool", "/v1/chat/completions", `{"model":"hidden/secret","messages":[{"role":"user","content":"hi"}],"stream":true}`, ""); rec.Code != 403 || ojson.GetBytes(rec.Body.Bytes(), "error.code").String() != "model_access_denied" {
		t.Errorf("stream denial: %d %s", rec.Code, rec.Body)
	}
	if rec := request("pool", "/v1/responses", "", ""); rec.Code != 403 {
		t.Errorf("WebSocket upgrade: %d", rec.Code)
	}
	if rec := request("pool", "/v1/chat/completions", `{"model":"gpt-6-luna","messages":[{"role":"user","content":"hi"}]}`, ""); rec.Code != 200 || codex.calls != 1 || claude.calls != 0 {
		t.Fatalf("shared route: %d %s, calls codex=%d claude=%d", rec.Code, rec.Body, codex.calls, claude.calls)
	}
}
