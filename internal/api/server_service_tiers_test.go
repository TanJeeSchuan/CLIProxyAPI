package api

import (
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	internalaccess "github.com/router-for-me/CLIProxyAPI/v8/internal/access"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/access"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/modelcatalog"
)

func TestModelServiceTiers(t *testing.T) {
	const (
		source  = "gpt-6.2-sol"
		partial = "gpt-6.3-astra"
	)
	cfg, err := config.ParseConfigBytes([]byte(`
access:
  api-keys: [full]
  scoped-api-keys:
    - key: codex-only
      allow:
        - provider: codex
`))
	if err != nil {
		t.Fatal(err)
	}
	cfg.AuthDir = t.TempDir()
	keys := access.NewManager()
	if _, err = internalaccess.ApplyAccessProviders(keys, nil, cfg); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { access.UnregisterProvider(access.AccessProviderTypeConfigAPIKey) })

	sent := make(chan []byte, 8)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Errorf("read upstream request: %v", errRead)
		}
		sent <- body
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(`data: {"type":"response.completed","response":{"id":"resp_tier","object":"response","status":"completed","model":"gpt-6.2-sol","output":[{"id":"msg_tier","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}` + "\n\n"))
	}))
	defer upstream.Close()

	mgr := coreauth.NewManager(nil, nil, nil)
	mgr.SetConfig(cfg)
	mgr.RegisterExecutor(executor.NewCodexExecutor(cfg))
	mgr.RegisterExecutor(&scopedExecutor{provider: "claude"})
	reg := registry.GetGlobalRegistry()
	add := func(name, provider string, models ...*registry.ModelInfo) {
		id := t.Name() + name
		reg.RegisterClient(id, provider, models)
		t.Cleanup(func() { reg.UnregisterClient(id) })
		if _, errRegister := mgr.Register(t.Context(), &coreauth.Auth{ID: id, Provider: provider, Status: coreauth.StatusActive, Attributes: map[string]string{
			coreauth.AttributeAPIKey: "test", "base_url": upstream.URL,
		}}); errRegister != nil {
			t.Fatal(errRegister)
		}
	}
	model := func(id, metadataID string) *registry.ModelInfo {
		return &registry.ModelInfo{ID: id, MetadataModelID: metadataID, Type: "codex"}
	}
	add("codex", "codex", model(source, ""), model("tier-alias", source), model("team/"+source, source),
		model("tier-none", ""), model("tier-shared", source), model("tier-pool", source))
	add("codex-second", "codex", model("tier-pool", partial))
	add("claude", "claude", &registry.ModelInfo{ID: "tier-shared", Type: "claude"})

	server := NewServer(cfg, mgr, keys, filepath.Join(cfg.AuthDir, "config.yaml"))
	request := func(key, path, body, etag string) *httptest.ResponseRecorder {
		t.Helper()
		method := http.MethodGet
		if body != "" {
			method = http.MethodPost
		}
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("If-None-Match", etag)
		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s %s: %d %s", method, path, rec.Code, rec.Body)
		}
		return rec
	}
	tiers := func(entry ojson.Result) []modelcatalog.CodexServiceTier {
		t.Helper()
		var out []modelcatalog.CodexServiceTier
		if raw := entry.Get("service_tiers"); raw.Exists() {
			if errDecode := json.Unmarshal([]byte(raw.Raw), &out); errDecode != nil || len(out) == 0 {
				t.Fatalf("service_tiers = %s, want a non-empty array or no field: %v", raw.Raw, errDecode)
			}
		}
		return out
	}

	template := func(slug string) []modelcatalog.CodexServiceTier {
		return tiers(ojson.GetBytes(registry.GetCodexClientModelsJSON(), `models.#(slug=="`+slug+`")`))
	}
	all := template(source)
	common := slices.DeleteFunc(template(source), func(tier modelcatalog.CodexServiceTier) bool {
		return !slices.Contains(template(partial), tier)
	})
	if len(all) == 0 || len(common) == len(all) {
		t.Fatalf("catalog fixtures no longer differ: %+v, %+v", all, common)
	}

	for _, tc := range []struct {
		name, key, id string
		want          []modelcatalog.CodexServiceTier
	}{
		{"codex only", "full", source, all},
		{"alias", "full", "tier-alias", all},
		{"prefix", "full", "team/" + source, all},
		{"no tiers", "full", "tier-none", nil},
		{"shared with another provider", "full", "tier-shared", nil},
		{"shared but scoped to codex", "codex-only", "tier-shared", all},
		{"codex routes with different sources", "full", "tier-pool", common},
	} {
		t.Run(tc.name, func(t *testing.T) {
			list := ojson.GetBytes(request(tc.key, "/v1/models", "", "").Body.Bytes(), `data.#(id=="`+tc.id+`")`)
			detail := ojson.ParseBytes(request(tc.key, "/v1/models/"+tc.id, "", "").Body.Bytes())
			if got := tiers(list); !slices.Equal(got, tc.want) {
				t.Errorf("list tiers = %+v, want %+v", got, tc.want)
			}
			if got := tiers(detail); !slices.Equal(got, tc.want) {
				t.Errorf("detail tiers = %+v, want %+v", got, tc.want)
			}
		})
	}
	if body := request("full", "/v1/models?minimal=true", "", "").Body.String(); strings.Contains(body, "service_tiers") {
		t.Errorf("minimal list has tiers: %s", body)
	}

	for path, format := range map[string]string{
		"/v1/responses":        `{"model":"gpt-6.2-sol","input":"hi","service_tier":"%s"}`,
		"/v1/chat/completions": `{"model":"gpt-6.2-sol","messages":[{"role":"user","content":"hi"}],"service_tier":"%s"}`,
		"/v1/messages":         `{"model":"gpt-6.2-sol","max_tokens":8,"messages":[{"role":"user","content":"hi"}],"service_tier":"%s"}`,
	} {
		for _, tier := range all {
			request("codex-only", path, strings.Replace(format, "%s", tier.ID, 1), "")
			if got := ojson.GetBytes(<-sent, "service_tier").String(); got != tier.ID {
				t.Errorf("%s sent service_tier %q upstream, want %q", path, got, tier.ID)
			}
		}
	}

	// Only the internal catalog slug changes, so service_tiers is the only field that can move the tag.
	tag := request("codex-only", "/v1/models/tier-alias", "", "").Header().Get("ETag")
	reg.RegisterClient(t.Name()+"codex", "codex", []*registry.ModelInfo{model("tier-alias", "tier-unknown")})
	if after := request("codex-only", "/v1/models/tier-alias", "", tag); after.Header().Get("ETag") == tag || ojson.GetBytes(after.Body.Bytes(), "service_tiers").Exists() {
		t.Errorf("tier removal kept ETag %s: %s", tag, after.Body)
	}
}
