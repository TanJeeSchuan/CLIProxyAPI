// Package catalog fetches and normalizes live per-account Anthropic /v1/models catalogs.
package catalog

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	log "github.com/sirupsen/logrus"
)

const (
	// Provider is the canonical provider identifier for Claude auths.
	Provider = "claude"
	// DefaultBaseURL is the default Anthropic API base URL for /v1/models discovery.
	DefaultBaseURL = "https://api.anthropic.com"
	// AnthropicVersion is the required anthropic-version header value for /v1/models.
	AnthropicVersion = "2023-06-01"
	// OAuthBetaHeader enables OAuth bearer tokens on api.anthropic.com endpoints.
	OAuthBetaHeader = "oauth-2025-04-20"
	// CatalogMaxAge controls periodic background refresh cadence (refreshed at half-life).
	CatalogMaxAge = time.Hour
	// CatalogRetryDelay bounds retries after a failed discovery attempt.
	CatalogRetryDelay = 5 * time.Minute
	// CatalogSelfHealMinInterval rate-limits reactive re-discovery triggered by model not_found errors.
	CatalogSelfHealMinInterval = 30 * time.Second

	maxCatalogPages = 5
	catalogPageSize = 100
)

// Catalog is an immutable per-account snapshot of models returned by Anthropic's
// GET /v1/models endpoint.
type Catalog struct {
	models      []*registry.ModelInfo
	fingerprint []string
	fetchedAt   time.Time
}

// FetchOptions configures a live GET /v1/models call for a Claude credential.
type FetchOptions struct {
	BaseURL        string
	AccessToken    string
	APIKey         string
	PrepareRequest func(*http.Request)
}

type upstreamModelsPage struct {
	Data    []upstreamModel `json:"data"`
	HasMore bool            `json:"has_more"`
	LastID  string          `json:"last_id"`
}

type upstreamSupported struct {
	Supported *bool `json:"supported"`
}

type upstreamEffortCaps struct {
	Supported *bool             `json:"supported"`
	Low       upstreamSupported `json:"low"`
	Medium    upstreamSupported `json:"medium"`
	High      upstreamSupported `json:"high"`
	XHigh     upstreamSupported `json:"xhigh"`
	Max       upstreamSupported `json:"max"`
}

type upstreamThinkingTypes struct {
	Enabled      upstreamSupported `json:"enabled"`
	Adaptive     upstreamSupported `json:"adaptive"`
	Disabled     upstreamSupported `json:"disabled"`
	BetweenTools upstreamSupported `json:"between_tools"`
}

type upstreamThinkingCaps struct {
	Supported *bool                  `json:"supported"`
	Types     *upstreamThinkingTypes `json:"types"`
}

type upstreamModelCapabilities struct {
	Effort     *upstreamEffortCaps   `json:"effort"`
	ImageInput *upstreamSupported    `json:"image_input"`
	PDFInput   *upstreamSupported    `json:"pdf_input"`
	Thinking   *upstreamThinkingCaps `json:"thinking"`
}

type upstreamModel struct {
	ID             string                     `json:"id"`
	Type           string                     `json:"type"`
	DisplayName    string                     `json:"display_name"`
	CreatedAt      string                     `json:"created_at"`
	MaxInputTokens int                        `json:"max_input_tokens"`
	MaxTokens      int                        `json:"max_tokens"`
	Lifecycle      string                     `json:"lifecycle"`
	Capabilities   *upstreamModelCapabilities `json:"capabilities"`
}

// NewCatalog builds an immutable Catalog snapshot from model definitions.
func NewCatalog(models []*registry.ModelInfo, fetchedAt time.Time) *Catalog {
	cloned := cloneCatalogModels(models)
	fp := make([]string, 0, len(cloned))
	for _, m := range cloned {
		if m != nil && strings.TrimSpace(m.ID) != "" {
			fp = append(fp, catalogModelFingerprint(m))
		}
	}
	slices.Sort(fp)
	return &Catalog{
		models:      cloned,
		fingerprint: fp,
		fetchedAt:   fetchedAt,
	}
}

func catalogModelFingerprint(m *registry.ModelInfo) string {
	var b strings.Builder
	b.WriteString(strings.ToLower(strings.TrimSpace(m.ID)))
	b.WriteByte('|')
	b.WriteString(strconv.Itoa(m.ContextLength))
	b.WriteByte('|')
	b.WriteString(strconv.Itoa(m.MaxCompletionTokens))
	b.WriteByte('|')
	b.WriteString(strings.Join(m.SupportedInputModalities, ","))
	b.WriteByte('|')
	if m.Thinking != nil {
		b.WriteString(strings.Join(m.Thinking.Levels, ","))
		b.WriteByte(':')
		b.WriteString(strconv.Itoa(m.Thinking.Min))
		b.WriteByte(':')
		b.WriteString(strconv.Itoa(m.Thinking.Max))
		b.WriteByte(':')
		b.WriteString(strconv.FormatBool(m.Thinking.ZeroAllowed))
		b.WriteString(strconv.FormatBool(m.Thinking.Adaptive))
	}
	return b.String()
}

// Models returns a cloned slice of models in this snapshot.
func (c *Catalog) Models() []*registry.ModelInfo {
	if c == nil || len(c.models) == 0 {
		return nil
	}
	return cloneCatalogModels(c.models)
}

// FetchedAt reports when this snapshot was retrieved from upstream.
func (c *Catalog) FetchedAt() time.Time {
	if c == nil {
		return time.Time{}
	}
	return c.fetchedAt
}

// NeedsRefresh reports whether this snapshot is absent or past half its TTL.
func (c *Catalog) NeedsRefresh(now time.Time) bool {
	if c == nil || len(c.models) == 0 || c.fetchedAt.IsZero() {
		return true
	}
	return !now.Before(c.fetchedAt.Add(CatalogMaxAge / 2))
}

// SameModels reports whether two catalogs expose the exact same model set and capabilities.
func (c *Catalog) SameModels(other *Catalog) bool {
	if c == nil && other == nil {
		return true
	}
	if c == nil || other == nil {
		return false
	}
	return slices.Equal(c.fingerprint, other.fingerprint)
}

// FetchCatalog fetches the live per-account model directory from Anthropic's
// GET /v1/models endpoint and normalizes it into registry.ModelInfo entries.
func FetchCatalog(ctx context.Context, client *http.Client, opts FetchOptions) (*Catalog, error) {
	return fetchCatalogAt(ctx, client, opts, time.Now())
}

func fetchCatalogAt(ctx context.Context, client *http.Client, opts FetchOptions, now time.Time) (*Catalog, error) {
	token := strings.TrimSpace(opts.AccessToken)
	apiKey := strings.TrimSpace(opts.APIKey)
	if token == "" && apiKey == "" {
		return nil, fmt.Errorf("claude catalog: credentials are empty")
	}
	base := normalizeAnthropicBaseURL(opts.BaseURL)
	if client == nil {
		client = http.DefaultClient
	}

	var allEntries []upstreamModel
	afterID := ""
	for page := 0; page < maxCatalogPages; page++ {
		q := url.Values{}
		q.Set("limit", strconv.Itoa(catalogPageSize))
		if afterID != "" {
			q.Set("after_id", afterID)
		}
		endpoint := base + "/v1/models?" + q.Encode()
		req, errReq := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if errReq != nil {
			return nil, fmt.Errorf("claude catalog: build request: %w", errReq)
		}
		if opts.PrepareRequest != nil {
			opts.PrepareRequest(req)
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("anthropic-version", AnthropicVersion)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("anthropic-beta", OAuthBetaHeader)
		} else {
			req.Header.Set("x-api-key", apiKey)
		}

		resp, errDo := client.Do(req)
		if errDo != nil {
			return nil, fmt.Errorf("claude catalog: fetch %s: %w", endpoint, errDo)
		}
		body, errRead := io.ReadAll(resp.Body)
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("claude catalog: close response body error: %v", errClose)
		}
		if errRead != nil {
			return nil, fmt.Errorf("claude catalog: read response: %w", errRead)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, fmt.Errorf("claude catalog: upstream HTTP %d", resp.StatusCode)
		}

		var decoded upstreamModelsPage
		if errUnmarshal := json.Unmarshal(body, &decoded); errUnmarshal != nil {
			return nil, fmt.Errorf("claude catalog: decode response: %w", errUnmarshal)
		}
		allEntries = append(allEntries, decoded.Data...)
		if !decoded.HasMore || strings.TrimSpace(decoded.LastID) == "" || decoded.LastID == afterID {
			break
		}
		afterID = strings.TrimSpace(decoded.LastID)
	}

	return buildCatalog(allEntries, now)
}

func normalizeAnthropicBaseURL(raw string) string {
	base := strings.TrimRight(strings.TrimSpace(raw), "/")
	if base == "" {
		return DefaultBaseURL
	}
	base = strings.TrimSuffix(base, "/v1/models")
	base = strings.TrimSuffix(base, "/v1")
	base = strings.TrimRight(base, "/")
	if base == "" {
		return DefaultBaseURL
	}
	return base
}

// ParseCatalog decodes a single Anthropic /v1/models payload into a Catalog snapshot.
func ParseCatalog(body []byte, fetchedAt time.Time) (*Catalog, error) {
	var raw upstreamModelsPage
	if errUnmarshal := json.Unmarshal(body, &raw); errUnmarshal != nil {
		return nil, fmt.Errorf("claude catalog: decode response: %w", errUnmarshal)
	}
	return buildCatalog(raw.Data, fetchedAt)
}

func buildCatalog(entries []upstreamModel, fetchedAt time.Time) (*Catalog, error) {
	seen := make(map[string]struct{}, len(entries))
	models := make([]*registry.ModelInfo, 0, len(entries))
	for _, entry := range entries {
		id := strings.TrimSpace(entry.ID)
		if id == "" {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(entry.Lifecycle), "retired") {
			continue
		}
		key := strings.ToLower(id)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		models = append(models, normalizeCatalogModel(entry, fetchedAt))
	}
	if len(models) == 0 {
		return nil, fmt.Errorf("claude catalog: upstream returned no models")
	}
	return NewCatalog(models, fetchedAt), nil
}

func normalizeCatalogModel(entry upstreamModel, fetchedAt time.Time) *registry.ModelInfo {
	id := strings.TrimSpace(entry.ID)
	info := registry.LookupStaticModelInfoByChannel(id, Provider)
	if info == nil {
		info = &registry.ModelInfo{
			ID:      id,
			Object:  "model",
			Created: fetchedAt.Unix(),
			OwnedBy: "anthropic",
			Type:    Provider,
		}
	} else {
		info.ID = id
		info.Object = "model"
		if strings.TrimSpace(info.OwnedBy) == "" {
			info.OwnedBy = "anthropic"
		}
		info.Type = Provider
	}

	if displayName := strings.TrimSpace(entry.DisplayName); displayName != "" {
		info.DisplayName = displayName
	} else if strings.TrimSpace(info.DisplayName) == "" {
		info.DisplayName = id
	}
	if createdAt := strings.TrimSpace(entry.CreatedAt); createdAt != "" {
		if ts, errParse := time.Parse(time.RFC3339, createdAt); errParse == nil {
			info.Created = ts.Unix()
		}
	}
	if entry.MaxInputTokens > 0 {
		info.ContextLength = entry.MaxInputTokens
		info.MaxContextLength = entry.MaxInputTokens
	}
	if entry.MaxTokens > 0 {
		info.MaxCompletionTokens = entry.MaxTokens
	}

	if caps := entry.Capabilities; caps != nil {
		if caps.ImageInput != nil || caps.PDFInput != nil {
			inMods := []string{"text"}
			if boolPtrTrue(caps.ImageInput) {
				inMods = append(inMods, "image")
			}
			if boolPtrTrue(caps.PDFInput) {
				inMods = append(inMods, "pdf")
			}
			info.SupportedInputModalities = inMods
			if len(info.SupportedOutputModalities) == 0 {
				info.SupportedOutputModalities = []string{"text"}
			}
		}
		applyLiveThinkingCapabilities(info, caps)
	}
	return info
}

func applyLiveThinkingCapabilities(info *registry.ModelInfo, caps *upstreamModelCapabilities) {
	if info == nil || caps == nil || (caps.Thinking == nil && caps.Effort == nil) {
		return
	}
	var levels []string
	if caps.Effort != nil && (caps.Effort.Supported == nil || *caps.Effort.Supported) {
		for _, pair := range []struct {
			name string
			flag upstreamSupported
		}{
			{"low", caps.Effort.Low},
			{"medium", caps.Effort.Medium},
			{"high", caps.Effort.High},
			{"xhigh", caps.Effort.XHigh},
			{"max", caps.Effort.Max},
		} {
			if pair.flag.Supported != nil && *pair.flag.Supported {
				levels = append(levels, pair.name)
			}
		}
	}

	thinkingSupported := caps.Thinking != nil && caps.Thinking.Supported != nil && *caps.Thinking.Supported
	if !thinkingSupported && len(levels) == 0 {
		info.Thinking = nil
		return
	}

	existing := info.Thinking
	next := &registry.ThinkingSupport{}
	if len(levels) > 0 {
		next.Levels = levels
	}
	if caps.Thinking != nil && caps.Thinking.Types != nil {
		types := caps.Thinking.Types
		next.Adaptive = boolPtrTrue(&types.Adaptive)
		if types.Disabled.Supported != nil {
			next.ZeroAllowed = *types.Disabled.Supported
		} else if existing != nil {
			next.ZeroAllowed = existing.ZeroAllowed
		}
		if types.Enabled.Supported != nil && *types.Enabled.Supported {
			if existing != nil && existing.Max > 0 {
				next.Min = existing.Min
				next.Max = existing.Max
			} else {
				next.Min = 1024
				next.Max = 128000
			}
		}
	} else if existing != nil {
		next.Min = existing.Min
		next.Max = existing.Max
		next.ZeroAllowed = existing.ZeroAllowed
	}
	info.Thinking = next
}

func boolPtrTrue(s *upstreamSupported) bool {
	return s != nil && s.Supported != nil && *s.Supported
}

func cloneCatalogModels(models []*registry.ModelInfo) []*registry.ModelInfo {
	if len(models) == 0 {
		return nil
	}
	out := make([]*registry.ModelInfo, 0, len(models))
	for _, m := range models {
		if m == nil {
			continue
		}
		cp := *m
		if m.Thinking != nil {
			th := *m.Thinking
			if m.Thinking.Levels != nil {
				th.Levels = append([]string(nil), m.Thinking.Levels...)
			}
			cp.Thinking = &th
		}
		if m.SupportedInputModalities != nil {
			cp.SupportedInputModalities = append([]string(nil), m.SupportedInputModalities...)
		}
		if m.SupportedOutputModalities != nil {
			cp.SupportedOutputModalities = append([]string(nil), m.SupportedOutputModalities...)
		}
		out = append(out, &cp)
	}
	return out
}
