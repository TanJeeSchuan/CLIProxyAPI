package executor

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
)

const codexOpenAIDecisionsPath = "/v1/decisions"

// The Codex backend has no decisions route, while api.openai.com accepts the
// Codex OAuth access token for it. Tests point this at an httptest server.
var codexOpenAIDecisionsBaseURL = "https://api.openai.com"

func isCodexOpenAIDecisionsRequest(opts cliproxyexecutor.Options) bool {
	return opts.SourceFormat == sdktranslator.FormatOpenAIDecisions
}

// executeOpenAIDecisions forwards a /v1/decisions body unchanged (apart from
// payload rules) and returns the upstream 2xx body unchanged.
func (e *CodexExecutor) executeOpenAIDecisions(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (resp cliproxyexecutor.Response, err error) {
	model := thinking.ParseSuffix(req.Model).ModelName
	apiKey, _ := codexCredsForRequest(ctx, auth, opts.Headers)

	reporter := helps.NewExecutorUsageReporter(ctx, e, model, auth)
	defer reporter.TrackFailure(ctx, &err)

	original := req.Payload
	if len(opts.OriginalRequest) > 0 {
		original = opts.OriginalRequest
	}
	body := helps.NewPayloadFinalizer(e.cfg, e.Identifier(), model, "openai", "", original, req, opts, auth)(req.Payload)

	url := strings.TrimSuffix(codexOpenAIDecisionsBaseURL, "/") + codexOpenAIDecisionsPath
	httpReq, errReq := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if errReq != nil {
		return resp, fmt.Errorf("codex executor: build decisions request: %w", errReq)
	}
	httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	httpReq.Header.Set("Content-Type", "application/json")
	recordCodexOpenAIImageRequest(ctx, e.cfg, e.Identifier(), auth, url, httpReq.Header.Clone(), body)

	httpClient := reporter.TrackHTTPClient(helps.NewProxyAwareHTTPClient(ctx, e.cfg, auth, 0))
	httpResp, errDo := httpClient.Do(httpReq)
	if errDo != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, errDo)
		return resp, fmt.Errorf("codex executor: decisions request: %w", errDo)
	}
	defer func() {
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("codex executor: close decisions response body error: %v", errClose)
		}
	}()

	helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())
	data, errRead := io.ReadAll(httpResp.Body)
	helps.AppendAPIResponseChunk(ctx, e.cfg, data)
	if errRead != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, errRead)
		return resp, fmt.Errorf("codex executor: read decisions response: %w", errRead)
	}
	switch {
	case httpResp.StatusCode == http.StatusUnauthorized || httpResp.StatusCode == http.StatusForbidden:
		helps.LogWithRequestID(ctx).Debugf("decisions token rejected, status: %d, error message: %s", httpResp.StatusCode, helps.SummarizeErrorBody(httpResp.Header.Get("Content-Type"), data))
		return resp, codexDecisionsTokenRejectedErr(httpResp.StatusCode)
	case httpResp.StatusCode == http.StatusNotFound:
		// api.openai.com/v1/decisions is a separate side path from chatgpt.com/backend-api/codex:
		// a model_not_found here must never cool down chat/responses for the same model.
		helps.LogWithRequestID(ctx).Debugf("decisions model not found, status: %d, error message: %s", httpResp.StatusCode, helps.SummarizeErrorBody(httpResp.Header.Get("Content-Type"), data))
		return resp, statusErr{code: httpResp.StatusCode, msg: string(data), requestScoped: true}
	case httpResp.StatusCode < 200 || httpResp.StatusCode >= 300:
		helps.LogWithRequestID(ctx).Debugf("decisions request error, status: %d, error message: %s", httpResp.StatusCode, helps.SummarizeErrorBody(httpResp.Header.Get("Content-Type"), data))
		return resp, statusErr{code: httpResp.StatusCode, msg: string(data)}
	}

	reporter.Publish(ctx, helps.ParseOpenAIUsage(data))
	reporter.EnsurePublished(ctx)
	return cliproxyexecutor.Response{Payload: data, Headers: httpResp.Header.Clone()}, nil
}

// codexDecisionsTokenRejectedErr reports that OpenAI no longer accepts this
// account's subscription token for decisions, distinct from a generic failure.
// It is request-scoped so the auth keeps serving chat traffic for the same model
// instead of entering a cooldown that would also hide this code behind auth_unavailable.
func codexDecisionsTokenRejectedErr(upstreamStatus int) statusErr {
	doc := ojson.NewDoc([]byte(`{"error":{"type":"server_error","code":"decisions_token_rejected"}}`))
	_ = doc.Set("error.message", fmt.Sprintf("This Codex account cannot use decisions: api.openai.com rejected its token (HTTP %d).", upstreamStatus))
	return statusErr{code: http.StatusServiceUnavailable, msg: doc.String(), requestScoped: true}
}
