package executor

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const compatDecisionsTestBody = `{"model":"alias-decision","input":"{\"message\":\"ship it\"}","questions":[{"type":"predicate","name":"approved","instructions":"Does the user approve?"}]}`

func TestOpenAICompatDecisionsForwardsToArbitraryBaseURL(t *testing.T) {
	upstreamResp := `{"model":"upstream-decision","answers":[{"name":"approved","type":"predicate","probability":0.95}],"usage":{"input_tokens":50,"output_tokens":5,"total_tokens":55}}`
	var gotPath string
	var gotAuth string
	var gotCustom string
	var gotBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotCustom = r.Header.Get("X-Custom-Header")
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Upstream-Trace", "trace-123")
		_, _ = w.Write([]byte(upstreamResp))
	}))
	defer server.Close()

	auth := &cliproxyauth.Auth{
		ID:       "compat-decisions",
		Provider: "custom-decisions",
		Attributes: map[string]string{
			"base_url":               server.URL + "/inference/go/openai/v1/",
			"api_key":                "sk-custom-key",
			"header:X-Custom-Header": "custom-val",
		},
	}
	exec := NewOpenAICompatExecutor("custom-decisions", &config.Config{})
	resp, errExec := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "upstream-decision",
		Payload: []byte(compatDecisionsTestBody),
	}, cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatOpenAIDecisions,
	})
	if errExec != nil {
		t.Fatalf("Execute() error = %v", errExec)
	}
	if gotPath != "/inference/go/openai/v1/decisions" {
		t.Fatalf("path = %q, want /inference/go/openai/v1/decisions", gotPath)
	}
	if gotAuth != "Bearer sk-custom-key" {
		t.Fatalf("Authorization = %q, want Bearer sk-custom-key", gotAuth)
	}
	if gotCustom != "custom-val" {
		t.Fatalf("X-Custom-Header = %q, want custom-val", gotCustom)
	}
	if gotModel := ojson.GetBytes(gotBody, "model").String(); gotModel != "upstream-decision" {
		t.Fatalf("rewritten model = %q, want upstream-decision: %s", gotModel, gotBody)
	}
	if string(resp.Payload) != upstreamResp {
		t.Fatalf("response payload = %s, want %s", resp.Payload, upstreamResp)
	}
	if gotTrace := resp.Headers.Get("X-Upstream-Trace"); gotTrace != "trace-123" {
		t.Fatalf("X-Upstream-Trace = %q, want trace-123", gotTrace)
	}
}

func TestOpenAICompatDecisionsUsesExplicitDecisionsURL(t *testing.T) {
	var gotPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"answers":[{"name":"approved","probability":0.91}]}`))
	}))
	defer server.Close()

	auth := &cliproxyauth.Auth{
		ID:       "compat-decisions-custom-url",
		Provider: "custom-decisions",
		Attributes: map[string]string{
			"base_url":      "http://127.0.0.1:1/zen/v1",
			"decisions_url": server.URL + "/custom/decisions-endpoint",
			"api_key":       "sk-custom-key",
		},
	}
	resp, errExec := NewOpenAICompatExecutor("custom-decisions", &config.Config{}).Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "upstream-decision",
		Payload: []byte(compatDecisionsTestBody),
	}, cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatOpenAIDecisions,
	})
	if errExec != nil {
		t.Fatalf("Execute() error = %v", errExec)
	}
	if gotPath != "/custom/decisions-endpoint" {
		t.Fatalf("path = %q, want /custom/decisions-endpoint", gotPath)
	}
	if got := ojson.GetBytes(resp.Payload, "answers.0.probability").Float(); got != 0.91 {
		t.Fatalf("probability = %v, want 0.91", got)
	}
}

func TestOpenAICompatDecisionsAppliesPayloadRulesOnceAndLast(t *testing.T) {
	var gotBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"answers":[],"usage":{"input_tokens":1,"output_tokens":1}}`))
	}))
	defer server.Close()

	allModels := []config.PayloadModelRule{{Name: "upstream-decision"}}
	cfg := &config.Config{Payload: config.PayloadConfig{
		Override: []config.PayloadRule{{Models: allModels, Params: map[string]any{"questions.0.instructions": "overridden"}}},
		Filter:   []config.PayloadFilterRule{{Models: allModels, Params: []string{"input"}}},
	}}
	finalized := 0
	opts := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatOpenAIDecisions,
		Metadata: map[string]any{
			cliproxyexecutor.FinalizedResponseFormatCallbackMetadataKey: func(string) { finalized++ },
		},
	}
	auth := &cliproxyauth.Auth{
		ID:         "compat-decisions-payload",
		Provider:   "custom-decisions",
		Attributes: map[string]string{"base_url": server.URL + "/v1", "api_key": "sk-test"},
	}

	evalsBefore := helps.PayloadConfigEvaluationCount()
	if _, errExec := NewOpenAICompatExecutor("custom-decisions", cfg).Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "upstream-decision",
		Payload: []byte(compatDecisionsTestBody),
	}, opts); errExec != nil {
		t.Fatalf("Execute() error = %v", errExec)
	}
	if evals := helps.PayloadConfigEvaluationCount() - evalsBefore; evals != 1 || finalized != 1 {
		t.Fatalf("payload rules evaluated %d times, finalized %d times, want 1/1", evals, finalized)
	}
	if got := ojson.GetBytes(gotBody, "questions.0.instructions").String(); got != "overridden" {
		t.Fatalf("override not applied: %s", gotBody)
	}
	if ojson.GetBytes(gotBody, "input").Exists() {
		t.Fatalf("filtered field still present: %s", gotBody)
	}
}

func TestOpenAICompatDecisionsPropagatesUpstreamStatusAndRetryAfter(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "45")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"slow down"}}`))
	}))
	defer server.Close()

	auth := &cliproxyauth.Auth{
		ID:         "compat-decisions-429",
		Provider:   "custom-decisions",
		Attributes: map[string]string{"base_url": server.URL + "/v1", "api_key": "sk-test"},
	}
	_, errExec := NewOpenAICompatExecutor("custom-decisions", &config.Config{}).Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "upstream-decision",
		Payload: []byte(compatDecisionsTestBody),
	}, cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatOpenAIDecisions,
	})
	var se statusErr
	if !errors.As(errExec, &se) {
		t.Fatalf("Execute() error = %v, want statusErr", errExec)
	}
	if se.StatusCode() != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", se.StatusCode())
	}
	if se.retryAfter == nil || *se.retryAfter != 45*time.Second {
		t.Fatalf("retryAfter = %v, want 45s", se.retryAfter)
	}
}
