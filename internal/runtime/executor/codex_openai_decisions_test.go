package executor

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const codexDecisionsTestBody = `{"model":"gpt-6-luna","input":"{\"message\":\"works, thanks\"}","questions":[{"type":"predicate","name":"approved","instructions":"Does the user approve?"}]}`

type codexDecisionsCapture struct {
	path    string
	headers http.Header
	body    []byte
}

func startCodexDecisionsUpstream(t *testing.T, status int, response string) <-chan codexDecisionsCapture {
	t.Helper()
	captured := make(chan codexDecisionsCapture, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		captured <- codexDecisionsCapture{path: r.URL.Path, headers: r.Header.Clone(), body: body}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(response))
	}))
	t.Cleanup(server.Close)
	previous := codexOpenAIDecisionsBaseURL
	codexOpenAIDecisionsBaseURL = server.URL
	t.Cleanup(func() { codexOpenAIDecisionsBaseURL = previous })
	return captured
}

func executeCodexDecisions(cfg *config.Config, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	auth := &cliproxyauth.Auth{
		ID:       "codex-decisions",
		Provider: "codex",
		// base_url must not redirect decisions away from api.openai.com.
		Attributes: map[string]string{"base_url": "http://127.0.0.1:1/backend-api/codex"},
		Metadata:   map[string]any{"access_token": "codex-oauth-token", "account_id": "acct-1"},
	}
	opts.SourceFormat = sdktranslator.FormatOpenAIDecisions
	return NewCodexExecutor(cfg).Execute(context.Background(), auth, cliproxyexecutor.Request{Model: "gpt-6-luna", Payload: []byte(codexDecisionsTestBody)}, opts)
}

func TestCodexDecisionsForwardsToOpenAIUnchanged(t *testing.T) {
	upstream := `{"model":"gpt-6-luna","answers":[{"name":"approved","type":"predicate","probability":0.97}],"usage":{"input_tokens":120,"input_tokens_details":{"cached_tokens":0,"cache_write_tokens":0},"output_tokens":12,"output_tokens_details":{"reasoning_tokens":0},"total_tokens":132}}`
	captured := startCodexDecisionsUpstream(t, http.StatusOK, upstream)

	resp, errExec := executeCodexDecisions(&config.Config{}, cliproxyexecutor.Options{})
	if errExec != nil {
		t.Fatalf("Execute() error = %v", errExec)
	}
	got := <-captured
	if got.path != "/v1/decisions" {
		t.Fatalf("path = %q, want /v1/decisions", got.path)
	}
	if auth := got.headers.Get("Authorization"); auth != "Bearer codex-oauth-token" {
		t.Fatalf("Authorization = %q", auth)
	}
	if ct := got.headers.Get("Content-Type"); ct != "application/json" {
		t.Fatalf("Content-Type = %q", ct)
	}
	if v := got.headers.Get("Chatgpt-Account-Id"); v != "" {
		t.Fatalf("chatgpt-account-id = %q, want absent", v)
	}
	if !bytes.Equal(got.body, []byte(codexDecisionsTestBody)) {
		t.Fatalf("upstream body = %s, want unchanged %s", got.body, codexDecisionsTestBody)
	}
	if string(resp.Payload) != upstream {
		t.Fatalf("response payload = %s, want upstream body unchanged", resp.Payload)
	}
}

func TestCodexDecisionsAppliesPayloadRulesOnceAndLast(t *testing.T) {
	captured := startCodexDecisionsUpstream(t, http.StatusOK, `{"answers":[],"usage":{"input_tokens":1,"output_tokens":1}}`)
	allModels := []config.PayloadModelRule{{Name: "gpt-6-luna"}}
	cfg := &config.Config{Payload: config.PayloadConfig{
		Override: []config.PayloadRule{{Models: allModels, Params: map[string]any{"questions.0.instructions": "overridden"}}},
		Filter:   []config.PayloadFilterRule{{Models: allModels, Params: []string{"input"}}},
	}}
	finalized := 0
	opts := cliproxyexecutor.Options{Metadata: map[string]any{
		cliproxyexecutor.FinalizedResponseFormatCallbackMetadataKey: func(string) { finalized++ },
	}}

	evalsBefore := helps.PayloadConfigEvaluationCount()
	if _, errExec := executeCodexDecisions(cfg, opts); errExec != nil {
		t.Fatalf("Execute() error = %v", errExec)
	}
	if evals := helps.PayloadConfigEvaluationCount() - evalsBefore; evals != 1 || finalized != 1 {
		t.Fatalf("payload rules evaluated %d times, finalized %d times, want 1/1", evals, finalized)
	}
	body := (<-captured).body
	if got := ojson.GetBytes(body, "questions.0.instructions").String(); got != "overridden" {
		t.Fatalf("override not on the wire: %s", body)
	}
	if ojson.GetBytes(body, "input").Exists() {
		t.Fatalf("filtered field restored after payload rules: %s", body)
	}
	if got := ojson.GetBytes(body, "questions.0.name").String(); got != "approved" {
		t.Fatalf("questions.0.name = %q, want approved: %s", got, body)
	}
}

func TestCodexDecisionsUpstreamErrors(t *testing.T) {
	cases := []struct {
		name              string
		status            int
		body              string
		wantStatus        int
		wantInBody        string
		wantRequestScoped bool
	}{
		{"401 token rejected", http.StatusUnauthorized, `{"error":{"message":"invalid token"}}`, http.StatusServiceUnavailable, `"code":"decisions_token_rejected"`, true},
		{"403 token rejected", http.StatusForbidden, `{"error":{"message":"forbidden"}}`, http.StatusServiceUnavailable, `"code":"decisions_token_rejected"`, true},
		{"404 model not found is request scoped", http.StatusNotFound, `{"error":{"code":"model_not_found","message":"no such model"}}`, http.StatusNotFound, `"code":"model_not_found"`, true},
		{"other status passes through", http.StatusUnprocessableEntity, `{"error":{"message":"bad questions"}}`, http.StatusUnprocessableEntity, `{"error":{"message":"bad questions"}}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			startCodexDecisionsUpstream(t, tc.status, tc.body)
			_, errExec := executeCodexDecisions(&config.Config{}, cliproxyexecutor.Options{})
			var se statusErr
			if !errors.As(errExec, &se) {
				t.Fatalf("Execute() error = %v, want statusErr", errExec)
			}
			if se.StatusCode() != tc.wantStatus || !strings.Contains(se.Error(), tc.wantInBody) {
				t.Fatalf("status = %d body = %s, want %d containing %s", se.StatusCode(), se.Error(), tc.wantStatus, tc.wantInBody)
			}
			if se.IsRequestScoped() != tc.wantRequestScoped {
				t.Fatalf("IsRequestScoped() = %t, want %t", se.IsRequestScoped(), tc.wantRequestScoped)
			}
		})
	}
}
