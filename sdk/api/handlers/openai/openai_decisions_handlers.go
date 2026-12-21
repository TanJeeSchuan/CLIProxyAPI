package openai

import (
	"context"
	"net/http"
	"slices"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/access"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// Decisions forwards a non-streaming structured decision request.
func (h *OpenAIAPIHandler) Decisions(c *gin.Context) {
	raw, err := handlers.ReadRequestBody(c)
	if err != nil {
		c.JSON(clienterror.HTTPStatusFromErrorOr(err, http.StatusBadRequest), handlers.ErrorResponse{Error: handlers.ErrorDetail{Message: err.Error(), Type: "invalid_request_error"}})
		return
	}
	root := ojson.ParseBytes(raw)
	model, input, questions, stream := root.Get("model"), root.Get("input"), root.Get("questions"), root.Get("stream")
	var message string
	switch {
	case !ojson.ValidBytes(raw) || !root.IsObject():
		message = "request body must be a JSON object"
	case model.Type != ojson.String || strings.TrimSpace(model.String()) == "":
		message = "model must be a non-empty string"
	case input.Type != ojson.String && !input.IsArray() && !input.IsObject():
		message = "input must be a string or structured input"
	case !questions.IsArray() || len(questions.Array()) == 0:
		message = "questions must be a non-empty array"
	case stream.Exists() && stream.Type != ojson.False:
		message = "Decisions supports only non-streaming requests. Omit stream or set it to false."
	default:
		questions.ForEach(func(_, question ojson.Result) bool {
			if !question.IsObject() {
				message = "each question must be a JSON object"
				return false
			}
			return true
		})
	}
	if message != "" {
		c.JSON(http.StatusBadRequest, handlers.ErrorResponse{Error: handlers.ErrorDetail{Message: message, Type: "invalid_request_error"}})
		return
	}
	c.Header("Content-Type", "application/json")
	ctx, cancel := h.GetContextWithCancel(h, c, c.Request.Context())
	stopKeepAlive := h.StartNonStreamingKeepAlive(c, ctx)
	resp, headers, errMsg := h.executeDecisions(ctx, strings.TrimSpace(model.String()), raw)
	stopKeepAlive()
	if errMsg != nil {
		h.WriteErrorResponse(c, errMsg)
		cancel(errMsg.Error)
		return
	}
	handlers.WriteUpstreamHeaders(c.Writer.Header(), headers)
	c.Data(http.StatusOK, "application/json", resp)
	cancel(nil)
}

// executeDecisions prefers the opt-in Codex pass-through for models it serves.
func (h *OpenAIAPIHandler) executeDecisions(ctx context.Context, model string, raw []byte) ([]byte, http.Header, *interfaces.ErrorMessage) {
	format := translator.FormatOpenAIDecisions.String()
	if h.AuthManager.HomeEnabled() || !slices.Contains(h.AuthManager.DecisionsProvidersForScope(model, access.ScopeFromContext(ctx)), "codex") {
		return h.ExecuteWithAuthManager(ctx, format, model, raw, "")
	}
	resp, errMsg := h.ExecuteProtocolWithAuthManager(ctx, handlers.ProtocolExecutionRequest{
		EntryProtocol:  format,
		ExitProtocol:   format,
		ForcedProvider: "codex",
		Model:          model,
		Body:           raw,
		Path:           "/v1/decisions",
	})
	return resp.Body, resp.Headers, errMsg
}
