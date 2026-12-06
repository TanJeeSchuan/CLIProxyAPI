package openai

import (
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
)

const openAIGuidePath = "/v1/guide"

func (h *OpenAIAPIHandler) buildOpenAIModelListItems(allModels []map[string]any, minimal bool) []map[string]any {
	var infoByID map[string]*registry.ModelInfo
	if !minimal {
		infos := registry.GetGlobalRegistry().GetAvailableModelInfos()
		infoByID = make(map[string]*registry.ModelInfo, len(infos))
		for _, info := range infos {
			if info != nil && info.ID != "" {
				infoByID[info.ID] = info
			}
		}
	}

	items := make([]map[string]any, len(allModels))
	for i, model := range allModels {
		id, _ := model["id"].(string)
		item := map[string]any{
			"id":     model["id"],
			"object": model["object"],
		}
		if created, exists := model["created"]; exists {
			item["created"] = created
		}
		if ownedBy, exists := model["owned_by"]; exists {
			item["owned_by"] = ownedBy
		}
		if !minimal && id != "" {
			h.enrichOpenAIModelCapabilities(item, id, model, infoByID[id])
		}
		items[i] = item
	}
	return items
}

func (h *OpenAIAPIHandler) enrichOpenAIModelCapabilities(item map[string]any, id string, raw map[string]any, info *registry.ModelInfo) {
	if displayName := openAIModelDisplayName(raw, info); displayName != "" {
		item["display_name"] = displayName
	}
	if ctxLen := openAIModelContextLength(raw, info); ctxLen > 0 {
		item["context_length"] = ctxLen
	}
	if maxOut := openAIModelMaxCompletionTokens(raw, info); maxOut > 0 {
		item["max_completion_tokens"] = maxOut
	}
	endpoints := h.supportedEndpointsForModel(id, info)
	if len(endpoints) > 0 {
		item["supported_endpoints"] = endpoints
	}
	if modalities := openAIModelModalities(info, endpoints); modalities != nil {
		item["modalities"] = modalities
	}
	if reasoning := openAIModelReasoning(info); reasoning != nil {
		item["reasoning"] = reasoning
	}
	if imageGen := openAIModelImageGeneration(id, endpoints); imageGen != nil {
		item["image_generation"] = imageGen
	}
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

func openAIModelDisplayName(raw map[string]any, info *registry.ModelInfo) string {
	if info != nil && strings.TrimSpace(info.DisplayName) != "" {
		return strings.TrimSpace(info.DisplayName)
	}
	if v, ok := raw["display_name"].(string); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return ""
}

func openAIModelContextLength(raw map[string]any, info *registry.ModelInfo) int {
	if info != nil {
		if info.MaxContextLength > 0 {
			return info.MaxContextLength
		}
		if info.ContextLength > 0 {
			return info.ContextLength
		}
	}
	for _, key := range []string{"max_context_length", "context_length"} {
		if v := intFromModelMap(raw, key); v > 0 {
			return v
		}
	}
	return 0
}

func openAIModelMaxCompletionTokens(raw map[string]any, info *registry.ModelInfo) int {
	if info != nil && info.MaxCompletionTokens > 0 {
		return info.MaxCompletionTokens
	}
	return intFromModelMap(raw, "max_completion_tokens")
}

func intFromModelMap(raw map[string]any, key string) int {
	switch v := raw[key].(type) {
	case int:
		return v
	case int64:
		return int(v)
	case float64:
		return int(v)
	default:
		return 0
	}
}

func (h *OpenAIAPIHandler) supportedEndpointsForModel(id string, info *registry.ModelInfo) []string {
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
		supportsDecisions = len(h.AuthManager.DecisionsProvidersForModel(id)) > 0
	} else if info != nil && info.SupportsDecisions {
		supportsDecisions = true
	}

	if info != nil && info.SupportsDecisions && info.Type != "openai-compatibility" && info.Type != "codex" {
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
	items := h.buildOpenAIModelListItems(h.Models(), false)

	counts := map[string]int{}
	for _, item := range items {
		eps, _ := item["supported_endpoints"].([]string)
		for _, ep := range eps {
			counts[ep]++
		}
	}

	endpoints := []map[string]any{
		{"method": "GET", "path": "/v1/models", "purpose": "List currently available models with live capabilities (?minimal=true for bare OpenAI fields)"},
		{"method": "GET", "path": "/v1/models/{id}", "purpose": "Inspect live capabilities for a single model"},
		{"method": "GET", "path": "/v1/guide", "purpose": "This API guide (Markdown by default; Accept: application/json or ?format=json for JSON)"},
		{"method": "POST", "path": "/v1/chat/completions", "purpose": "OpenAI Chat Completions (streaming, tools, reasoning)"},
		{"method": "POST", "path": "/v1/responses", "purpose": "OpenAI Responses API (also GET /v1/responses WebSocket and POST /v1/responses/compact)"},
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
					"modalities", "supported_endpoints", "reasoning", "image_generation",
				},
				"rule": "Always check supported_endpoints before calling a model; specialized models only accept their listed endpoints.",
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
	fmt.Fprintf(&b, "Call `GET %s/v1/models` to get the live model catalog (pass `?minimal=true` for bare OpenAI `{id, object, created, owned_by}` entries, or `GET %s/v1/models/<id>` for one model). Each entry includes:\n\n", base, base)
	b.WriteString("- `supported_endpoints`: exact `/v1/*` paths the model accepts. Always check this before routing (e.g. image models only accept `/v1/images/*`, decision-only models only accept `/v1/decisions`).\n")
	b.WriteString("- `context_length`, `max_completion_tokens`: token limits when known.\n")
	b.WriteString("- `modalities`: `{input, output}` modalities (e.g. `text`, `image`).\n")
	b.WriteString("- `reasoning`: supported thinking `levels` (and/or `min_budget`/`max_budget`, `zero_allowed`).\n")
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
