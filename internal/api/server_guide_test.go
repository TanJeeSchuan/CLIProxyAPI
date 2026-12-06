package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/access"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

type staticGuideKeyProvider struct {
	key string
}

func (p staticGuideKeyProvider) Identifier() string { return "test-api-key" }

func (p staticGuideKeyProvider) Authenticate(_ context.Context, r *http.Request) (*access.Result, *access.AuthError) {
	got := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	if got == "" {
		return nil, access.NewNoCredentialsError()
	}
	if got != p.key {
		return nil, access.NewInvalidCredentialError()
	}
	return &access.Result{Provider: p.Identifier(), Principal: "test"}, nil
}

func TestV1GuideRequiresAPIKey(t *testing.T) {
	cfg := &config.Config{}
	cfg.AuthDir = t.TempDir()
	cfg.APIKeys = []string{"guide-secret-key"}
	accessMgr := access.NewManager()
	accessMgr.SetProviders([]access.Provider{
		staticGuideKeyProvider{key: "guide-secret-key"},
	})
	mgr := coreauth.NewManager(nil, nil, nil)
	mgr.SetConfig(cfg)
	server := NewServer(cfg, mgr, accessMgr, filepath.Join(cfg.AuthDir, "config.yaml"))

	for _, path := range []string{"/v1", "/v1/", "/v1/guide"} {
		unauth := httptest.NewRecorder()
		server.Handler().ServeHTTP(unauth, httptest.NewRequest(http.MethodGet, path, nil))
		if unauth.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated GET %s = %d, want 401: %s", path, unauth.Code, unauth.Body.String())
		}

		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer guide-secret-key")
		req.Header.Set("X-Forwarded-Proto", "https")
		req.Header.Set("X-Forwarded-Host", "api.tanjs.dev")
		authed := httptest.NewRecorder()
		server.Handler().ServeHTTP(authed, req)
		if authed.Code != http.StatusOK {
			t.Fatalf("authenticated GET %s = %d, want 200: %s", path, authed.Code, authed.Body.String())
		}
		if !strings.Contains(authed.Body.String(), "https://api.tanjs.dev") {
			t.Fatalf("GET %s body missing forwarded base URL: %s", path, authed.Body.String())
		}
	}
}
