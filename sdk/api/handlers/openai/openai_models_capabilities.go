package openai

import (
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	translatorcommon "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
	sdkaccess "github.com/router-for-me/CLIProxyAPI/v8/sdk/access"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/modelcatalog"
)

const openAIGuidePath = "/v1/guide"

func (h *OpenAIAPIHandler) buildOpenAIModelListItems(c *gin.Context, minimal bool) []map[string]any {
	scope := sdkaccess.ScopeFromContext(c.Request.Context())
	models := h.AuthManager.CatalogModels(scope)
	items := make([]map[string]any, 0, len(models))
	for _, info := range models {
		item := map[string]any{"id": info.ID, "object": "model", "owned_by": info.OwnedBy}
		if info.Created > 0 {
			item["created"] = info.Created
		}
		if !minimal {
			h.enrichOpenAIModelCapabilities(item, info, scope)
		}
		items = append(items, item)
	}
	return items
}

func (h *OpenAIAPIHandler) enrichOpenAIModelCapabilities(item map[string]any, info *registry.ModelInfo, scope *sdkaccess.Scope) {
	id := info.ID
	if info.DisplayName != "" {
		item["display_name"] = info.DisplayName
	}
	if info.ContextLength > 0 {
		item["context_length"] = info.ContextLength
	}
	if info.MaxCompletionTokens > 0 {
		item["max_completion_tokens"] = info.MaxCompletionTokens
	}
	endpoints := h.supportedEndpointsForModel(id, info, scope)
	item["supported_endpoints"] = endpoints
	if len(endpoints) == 1 || slices.Contains(endpoints, "/v1/images/generations") {
		item["preferred_endpoint"] = endpoints[0]
	} else if slices.Contains(endpoints, info.PreferredEndpoint) {
		item["preferred_endpoint"] = info.PreferredEndpoint
	}
	if modalities := openAIModelModalities(info, endpoints); modalities != nil {
		item["modalities"] = modalities
	}
	if reasoning := openAIModelReasoning(info); reasoning != nil {
		item["reasoning"] = reasoning
	}
	if tiers := openAIModelServiceTiers(info); len(tiers) > 0 {
		item["service_tiers"] = tiers
	}
	if imageGen := openAIModelImageGeneration(id, endpoints); imageGen != nil {
		item["image_generation"] = imageGen
	}
}

// openAIModelServiceTiers drops catalog tiers that request translation would strip,
// so every listed ID reaches the upstream unchanged.
func openAIModelServiceTiers(info *registry.ModelInfo) []modelcatalog.CodexServiceTier {
	return slices.DeleteFunc(info.ServiceTiers, func(tier modelcatalog.CodexServiceTier) bool {
		return translatorcommon.NormalizeCodexServiceTier(ojson.Result{Type: ojson.String, Str: tier.ID}) != tier.ID
	})
}

func openAIModelImageGeneration(id string, endpoints []string) map[string]any {
	if !slices.Contains(endpoints, "/v1/images/generations") {
		return nil
	}
	if isCodexImagesToolModel(id) {
		return map[string]any{
			"sizes":              []string{"1024x1024", "1024x1536", "1536x1024", "auto"},
			"aspect_ratios":      []string{"1:1", "2:3", "3:4", "9:16", "3:2", "4:3", "16:9"},
			"qualities":          []string{"low", "medium", "high", "auto"},
			"backgrounds":        []string{"transparent", "opaque", "auto"},
			"output_formats":     []string{"png", "jpeg", "webp"},
			"output_compression": map[string]int{"min": 0, "max": 100},
			"moderation":         []string{"low", "auto"},
			"input_fidelity":     []string{"low", "high"},
			"response_formats":   []string{"b64_json", "url"},
			"partial_images":     map[string]int{"min": 0, "max": 3},
			"streaming":          true,
			"edit_mask":          true,
			"multi_image_edits":  true,
		}
	}
	if isXAIImagesModel(id) {
		return map[string]any{
			"aspect_ratios":    []string{"1:1", "16:9", "9:16", "4:3", "3:4", "3:2", "2:3", "2:1", "1:2", "19.5:9", "9:19.5", "20:9", "9:20"},
			"resolutions":      []string{"1k", "2k"},
			"qualities":        []string{"low", "medium", "high"},
			"response_formats": []string{"b64_json", "url"},
			"streaming":        true,
		}
	}
	return nil
}

func (h *OpenAIAPIHandler) supportedEndpointsForModel(id string, info *registry.ModelInfo, scope *sdkaccess.Scope) []string {
	if (info != nil && info.Type == registry.OpenAIImageModelType) || handlers.IsImageOnlyModel(id) {
		return []string{"/v1/images/generations", "/v1/images/edits"}
	}
	if handlers.IsSpeechOnlyModel(id) {
		return []string{"/v1/audio/speech", "/v1/tts"}
	}
	if isSupportedVideosModel(id) {
		return []string{"/v1/videos", "/v1/videos/generations", "/v1/videos/edits"}
	}

	supportsDecisions := false
	if h != nil && h.AuthManager != nil {
		supportsDecisions = len(h.AuthManager.DecisionsProvidersForScope(id, scope)) > 0
	} else if info != nil && info.SupportsDecisions {
		supportsDecisions = true
	}

	if info.DecisionsOnly() {
		return []string{"/v1/decisions"}
	}

	endpoints := []string{"/v1/chat/completions", "/v1/responses", "/v1/messages"}
	if supportsDecisions {
		endpoints = append(endpoints, "/v1/decisions")
	}
	return endpoints
}

func openAIModelModalities(info *registry.ModelInfo, endpoints []string) map[string][]string {
	input := normalizeLowerUnique(nil)
	output := normalizeLowerUnique(nil)
	if info != nil {
		input = normalizeLowerUnique(info.SupportedInputModalities)
		output = normalizeLowerUnique(info.SupportedOutputModalities)
	}
	if len(input) == 0 && len(output) == 0 {
		if slices.Contains(endpoints, "/v1/images/generations") {
			return map[string][]string{"input": {"text", "image"}, "output": {"image"}}
		}
		if slices.Contains(endpoints, "/v1/audio/speech") {
			return map[string][]string{"input": {"text"}, "output": {"audio"}}
		}
		if slices.Contains(endpoints, "/v1/videos") {
			return map[string][]string{"input": {"text", "image"}, "output": {"video"}}
		}
		return nil
	}
	out := make(map[string][]string, 2)
	if len(input) > 0 {
		out["input"] = input
	}
	if len(output) > 0 {
		out["output"] = output
	}
	return out
}

func normalizeLowerUnique(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	out := make([]string, 0, len(values))
	for _, v := range values {
		norm := strings.ToLower(strings.TrimSpace(v))
		if norm != "" && !slices.Contains(out, norm) {
			out = append(out, norm)
		}
	}
	return out
}

func openAIModelReasoning(info *registry.ModelInfo) map[string]any {
	if info == nil || info.Thinking == nil {
		return nil
	}
	th := info.Thinking
	out := make(map[string]any, 4)
	if len(th.Levels) > 0 {
		out["levels"] = append([]string(nil), th.Levels...)
	}
	if th.Max > 0 {
		out["min_budget"] = th.Min
		out["max_budget"] = th.Max
	}
	if th.Adaptive {
		out["adaptive"] = true
	}
	if th.ZeroAllowed {
		out["zero_allowed"] = true
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func requestPublicBaseURL(c *gin.Context) string {
	if c == nil || c.Request == nil {
		return "http://127.0.0.1:8317"
	}
	scheme := "http"
	if cfScheme := strings.ToLower(strings.TrimSpace(ojson.Get(c.GetHeader("CF-Visitor"), "scheme").String())); cfScheme == "https" || cfScheme == "http" {
		scheme = cfScheme
	} else if proto := strings.TrimSpace(c.GetHeader("X-Forwarded-Proto")); proto != "" {
		scheme = strings.TrimSpace(strings.Split(proto, ",")[0])
	} else if c.Request.TLS != nil {
		scheme = "https"
	}
	host := strings.TrimSpace(c.GetHeader("X-Forwarded-Host"))
	if host != "" {
		host = strings.TrimSpace(strings.Split(host, ",")[0])
	} else {
		host = strings.TrimSpace(c.Request.Host)
	}
	if host == "" {
		host = "127.0.0.1:8317"
	}
	return scheme + "://" + host
}

func prefersJSONGuide(c *gin.Context) bool {
	if c == nil {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(c.Query("format")), "json") {
		return true
	}
	accept := strings.ToLower(c.GetHeader("Accept"))
	return strings.Contains(accept, "application/json") &&
		!strings.Contains(accept, "text/markdown") &&
		!strings.Contains(accept, "text/plain")
}

// OpenAIGuide serves an authenticated, generic, live-generated setup and capability guide
// at GET /v1 and GET /v1/guide for agents and human operators.
func (h *OpenAIAPIHandler) OpenAIGuide(c *gin.Context) {
	base := requestPublicBaseURL(c)
	items := h.buildOpenAIModelListItems(c, false)

	counts := map[string]int{}
	for _, item := range items {
		eps, _ := item["supported_endpoints"].([]string)
		for _, ep := range eps {
			counts[ep]++
		}
	}

	responsesPurpose := "OpenAI Responses API (also POST /v1/responses/compact)"
	if sdkaccess.ScopeFromContext(c.Request.Context()) == nil {
		responsesPurpose += " and GET /v1/responses WebSocket"
	}
	endpoints := []map[string]any{
		{"method": "GET", "path": "/v1/models", "purpose": "List currently available models with live capabilities (?minimal=true for bare OpenAI fields)"},
		{"method": "GET", "path": "/v1/models/{id}", "purpose": "Inspect live capabilities for a single model"},
		{"method": "GET", "path": "/v1/guide", "purpose": "This API guide (Markdown by default; Accept: application/json or ?format=json for JSON)"},
		{"method": "POST", "path": "/v1/chat/completions", "purpose": "OpenAI Chat Completions (streaming, tools, reasoning)"},
		{"method": "POST", "path": "/v1/responses", "purpose": responsesPurpose},
		{"method": "POST", "path": "/v1/messages", "purpose": "Anthropic Messages API (also POST /v1/messages/count_tokens)"},
	}
	if counts["/v1/decisions"] > 0 {
		endpoints = append(endpoints, map[string]any{
			"method": "POST", "path": "/v1/decisions", "purpose": fmt.Sprintf("OpenAI Decisions classifier API (%d models available)", counts["/v1/decisions"]),
		})
	}
	if counts["/v1/images/generations"] > 0 {
		endpoints = append(endpoints, map[string]any{
			"method": "POST", "path": "/v1/images/generations", "purpose": fmt.Sprintf("OpenAI Images generation/edits (/v1/images/edits; %d models available)", counts["/v1/images/generations"]),
		})
	}
	if counts["/v1/audio/speech"] > 0 {
		endpoints = append(endpoints, map[string]any{
			"method": "POST", "path": "/v1/audio/speech", "purpose": fmt.Sprintf("Text-to-speech (/v1/tts; %d models available)", counts["/v1/audio/speech"]),
		})
	}
	if counts["/v1/videos"] > 0 {
		endpoints = append(endpoints, map[string]any{
			"method": "POST", "path": "/v1/videos/generations", "purpose": fmt.Sprintf("Video generation/edits (%d models available)", counts["/v1/videos"]),
		})
	}

	if prefersJSONGuide(c) {
		c.JSON(http.StatusOK, gin.H{
			"base_url": base,
			"auth": gin.H{
				"openai_compatible": "Authorization: Bearer <API_KEY>",
				"anthropic":         "x-api-key: <API_KEY> (or Authorization: Bearer <API_KEY>) + anthropic-version: 2023-06-01",
			},
			"available_models": len(items),
			"endpoint_counts":  counts,
			"endpoints":        endpoints,
			"models_schema": gin.H{
				"fields": []string{
					"id", "object", "created", "owned_by", "display_name",
					"context_length", "max_completion_tokens",
					"modalities", "supported_endpoints", "preferred_endpoint", "reasoning", "service_tiers", "image_generation",
				},
				"preferred_endpoint": "Recommended public protocol when authorized routes agree. Choose the operation using supported_endpoints.",
				"reasoning":          "Optional levels, min_budget, max_budget, zero_allowed, adaptive. Adaptive effort and budgets can coexist.",
				"service_tiers":      "Optional speed tiers {id, name, description} that every authorized route accepts. Send an id as the top-level service_tier. Omit service_tier for ordinary service.",
				"access":             "Only authorized routes contribute. Hidden detail IDs return 404. Forbidden requests return 403 model_access_denied.",
				"validation":         "Echo the ETag verbatim in If-None-Match on GET /v1/models. A 304 retains the cached catalog for this key.",
				"rule":               "Always check supported_endpoints before calling a model; specialized models only accept their listed endpoints.",
			},
			"features": gin.H{
				"reasoning_suffix": "Append (<level>) or (<token_budget>) to any model ID with reasoning metadata, e.g. model(high) or model(none) when zero_allowed is true.",
				"cross_protocol":   "Models listing /v1/chat/completions, /v1/responses, and /v1/messages are automatically translated across those protocols.",
			},
			"sdk_env": gin.H{
				"openai":    gin.H{"OPENAI_BASE_URL": base + "/v1", "OPENAI_API_KEY": "<API_KEY>"},
				"anthropic": gin.H{"ANTHROPIC_BASE_URL": base, "ANTHROPIC_API_KEY": "<API_KEY>"},
			},
		})
		return
	}

	var b strings.Builder
	fmt.Fprintf(&b, "# AI API Gateway (%s)\n\n", base)
	fmt.Fprintf(&b, "Live available models: %d.\n\n", len(items))
	b.WriteString("## Authentication\n\n")
	b.WriteString("- OpenAI-compatible endpoints (`/v1/models`, `/v1/chat/completions`, `/v1/responses`, `/v1/decisions`, `/v1/images/*`): `Authorization: Bearer <API_KEY>`\n")
	b.WriteString("- Anthropic-compatible endpoints (`/v1/messages`, `/v1/messages/count_tokens`): `x-api-key: <API_KEY>` (or `Authorization: Bearer <API_KEY>`) and `anthropic-version: 2023-06-01`\n\n")
	b.WriteString("## Endpoints\n\n")
	for _, ep := range endpoints {
		fmt.Fprintf(&b, "- `%s %s` — %s\n", ep["method"], ep["path"], ep["purpose"])
	}
	b.WriteString("\n## Model Discovery & Capabilities\n\n")
	fmt.Fprintf(&b, "Call `GET %s/v1/models` to get the live model catalog (pass `?minimal=true` for bare OpenAI `{id, object, created, owned_by}` entries, or `GET %s/v1/models/<id>` for one model). Only routes authorized for your key contribute. Hidden model details return 404. Forbidden execution returns 403 with code model_access_denied. Cache the catalog separately per key and send its ETag in If-None-Match. Keep the cached catalog on 304. Each entry can include:\n\n", base, base)
	b.WriteString("- `supported_endpoints`: exact `/v1/*` paths the model accepts. Always check this before routing (e.g. image models only accept `/v1/images/*`, decision-only models only accept `/v1/decisions`).\n")
	b.WriteString("- `preferred_endpoint`: recommended public protocol when authorized routes agree. Select generation or editing by operation.\n")
	b.WriteString("- `context_length`, `max_completion_tokens`: token limits when known.\n")
	b.WriteString("- `modalities`: `{input, output}` modalities (e.g. `text`, `image`).\n")
	b.WriteString("- `reasoning`: supported thinking `levels` (and/or `min_budget`/`max_budget`, `zero_allowed`). `adaptive: true` indicates adaptive effort support, which can coexist with budgets.\n")
	b.WriteString("- `service_tiers`: optional speed tiers `{id, name, description}` that every authorized route accepts. Send an `id` as the top-level `service_tier`, or omit `service_tier` for ordinary service.\n")
	b.WriteString("- `image_generation`: for image models, supported `sizes`, `aspect_ratios`, `qualities`, `backgrounds`, `output_formats`, `output_compression`, `moderation`, `input_fidelity`, `response_formats`, `partial_images`, `streaming`, `edit_mask`, and `multi_image_edits`.\n\n")
	b.WriteString("## Reasoning Controls & Translation\n\n")
	b.WriteString("- Any model listing `/v1/chat/completions`, `/v1/responses`, and `/v1/messages` can be called via whichever protocol your client prefers.\n")
	b.WriteString("- For models with `reasoning`, pass standard protocol fields (`reasoning_effort`, `reasoning.effort`, `thinking`) or append a suffix to the model ID such as `model(high)` or `model(none)` (when `zero_allowed: true`).\n\n")
	b.WriteString("## Quick Setup\n\n")
	b.WriteString("```bash\n")
	fmt.Fprintf(&b, "# OpenAI-compatible SDKs\nexport OPENAI_BASE_URL=%s/v1\nexport OPENAI_API_KEY=<API_KEY>\n\n", base)
	fmt.Fprintf(&b, "# Anthropic-compatible SDKs\nexport ANTHROPIC_BASE_URL=%s\nexport ANTHROPIC_API_KEY=<API_KEY>\n\n", base)
	fmt.Fprintf(&b, "# Discover live models and capabilities\ncurl -sS -H \"Authorization: Bearer $OPENAI_API_KEY\" %s/v1/models\n", base)
	b.WriteString("```\n")

	c.Data(http.StatusOK, "text/markdown; charset=utf-8", []byte(b.String()))
}
