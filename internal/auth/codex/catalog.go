package codex

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	log "github.com/sirupsen/logrus"
)

const (
	// Provider is the canonical provider identifier for Codex auths.
	Provider = "codex"
	// DefaultCatalogBaseURL is the ChatGPT Codex backend URL used for per-account /models discovery.
	DefaultCatalogBaseURL = "https://chatgpt.com/backend-api/codex"
	// CatalogClientVersion is sent to /models so upstream returns all models the account can call
	// rather than hiding entries behind an older minimal_client_version gate.
	CatalogClientVersion = "1.0.0"
	// CatalogMaxAge controls periodic background refresh cadence (refreshed at half-life).
	CatalogMaxAge = time.Hour
	// CatalogRetryDelay bounds retries after a failed discovery attempt.
	CatalogRetryDelay = 5 * time.Minute
	// CatalogSelfHealMinInterval rate-limits reactive re-discovery triggered by model_not_in_access errors.
	CatalogSelfHealMinInterval = 30 * time.Second
)

// Catalog is an immutable per-account snapshot of models returned by ChatGPT's
// /backend-api/codex/models endpoint, plus Codex built-in image models.
type Catalog struct {
	models      []*registry.ModelInfo
	fingerprint []registry.ModelInfo
	fetchedAt   time.Time
}

type upstreamCatalogResponse struct {
	Models []upstreamCatalogModel `json:"models"`
}

type upstreamCatalogModel struct {
	Slug                     string   `json:"slug"`
	DisplayName              string   `json:"display_name"`
	Description              string   `json:"description"`
	Visibility               string   `json:"visibility"`
	SupportedInAPI           *bool    `json:"supported_in_api"`
	ContextWindow            int      `json:"context_window"`
	InputModalities          []string `json:"input_modalities"`
	SupportedReasoningLevels []struct {
		Effort string `json:"effort"`
	} `json:"supported_reasoning_levels"`
}

// NewCatalog builds an immutable Catalog snapshot from model definitions.
func NewCatalog(models []*registry.ModelInfo, fetchedAt time.Time) *Catalog {
	cloned := cloneCatalogModels(models)
	fp := make([]registry.ModelInfo, 0, len(cloned))
	for _, m := range cloned {
		if m != nil && strings.TrimSpace(m.ID) != "" {
			// Discovery time is synthetic for new models. Ignore it on refresh.
			snapshot := *m
			snapshot.Created = 0
			snapshot.ID = strings.ToLower(strings.TrimSpace(m.ID))
			fp = append(fp, snapshot)
		}
	}
	slices.SortFunc(fp, func(a, b registry.ModelInfo) int { return strings.Compare(a.ID, b.ID) })
	return &Catalog{
		models:      cloned,
		fingerprint: fp,
		fetchedAt:   fetchedAt,
	}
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

// SameModels reports whether two catalogs expose the same models and capabilities.
func (c *Catalog) SameModels(other *Catalog) bool {
	if c == nil && other == nil {
		return true
	}
	if c == nil || other == nil {
		return false
	}
	return reflect.DeepEqual(c.fingerprint, other.fingerprint)
}

// FetchCatalog fetches the live per-account model directory from ChatGPT's
// /backend-api/codex/models endpoint and normalizes it into registry.ModelInfo entries.
func FetchCatalog(ctx context.Context, client *http.Client, baseURL, accessToken, accountID string) (*Catalog, error) {
	return fetchCatalogAt(ctx, client, baseURL, accessToken, accountID, time.Now())
}

func fetchCatalogAt(ctx context.Context, client *http.Client, baseURL, accessToken, accountID string, now time.Time) (*Catalog, error) {
	token := strings.TrimSpace(accessToken)
	if token == "" {
		return nil, fmt.Errorf("codex catalog: access token is empty")
	}
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		base = DefaultCatalogBaseURL
	}
	if client == nil {
		client = http.DefaultClient
	}
	endpoint := base + "/models?client_version=" + CatalogClientVersion
	req, errReq := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if errReq != nil {
		return nil, fmt.Errorf("codex catalog: build request: %w", errReq)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if acct := strings.TrimSpace(accountID); acct != "" {
		req.Header.Set("Chatgpt-Account-Id", acct)
	}
	req.Header.Set("User-Agent", "codex_cli_rs/"+CatalogClientVersion)
	req.Header.Set("Accept", "application/json")

	resp, errDo := client.Do(req)
	if errDo != nil {
		return nil, fmt.Errorf("codex catalog: fetch %s: %w", endpoint, errDo)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("codex catalog: close response body error: %v", errClose)
		}
	}()
	body, errRead := io.ReadAll(resp.Body)
	if errRead != nil {
		return nil, fmt.Errorf("codex catalog: read response: %w", errRead)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("codex catalog: upstream HTTP %d", resp.StatusCode)
	}
	return ParseCatalog(body, now)
}

// ParseCatalog decodes a /backend-api/codex/models payload into a Catalog snapshot.
func ParseCatalog(body []byte, fetchedAt time.Time) (*Catalog, error) {
	var raw upstreamCatalogResponse
	if errUnmarshal := json.Unmarshal(body, &raw); errUnmarshal != nil {
		return nil, fmt.Errorf("codex catalog: decode response: %w", errUnmarshal)
	}
	seen := make(map[string]struct{}, len(raw.Models))
	models := make([]*registry.ModelInfo, 0, len(raw.Models))
	for _, entry := range raw.Models {
		slug := strings.TrimSpace(entry.Slug)
		if slug == "" {
			continue
		}
		if entry.SupportedInAPI != nil && !*entry.SupportedInAPI {
			continue
		}
		key := strings.ToLower(slug)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		models = append(models, normalizeCatalogModel(entry, fetchedAt))
	}
	if len(models) == 0 {
		return nil, fmt.Errorf("codex catalog: upstream returned no API-supported models")
	}
	models = registry.WithCodexBuiltins(models)
	return NewCatalog(models, fetchedAt), nil
}

func normalizeCatalogModel(entry upstreamCatalogModel, fetchedAt time.Time) *registry.ModelInfo {
	slug := strings.TrimSpace(entry.Slug)
	info := registry.LookupStaticModelInfoByChannel(slug, Provider)
	if info == nil {
		displayName := strings.TrimSpace(entry.DisplayName)
		if displayName == "" {
			displayName = slug
		}
		info = &registry.ModelInfo{
			ID:          slug,
			Object:      "model",
			Created:     fetchedAt.Unix(),
			OwnedBy:     "openai",
			Type:        Provider,
			DisplayName: displayName,
			Description: strings.TrimSpace(entry.Description),
		}
	}
	if entry.ContextWindow > 0 && info.ContextLength == 0 {
		info.ContextLength = entry.ContextWindow
	}
	if len(entry.InputModalities) > 0 && len(info.SupportedInputModalities) == 0 {
		modalities := make([]string, 0, len(entry.InputModalities))
		for _, m := range entry.InputModalities {
			if trimmed := strings.ToUpper(strings.TrimSpace(m)); trimmed != "" {
				modalities = append(modalities, trimmed)
			}
		}
		if len(modalities) > 0 {
			info.SupportedInputModalities = modalities
		}
	}
	if len(entry.SupportedReasoningLevels) > 0 && info.Thinking == nil {
		levels := make([]string, 0, len(entry.SupportedReasoningLevels))
		for _, lvl := range entry.SupportedReasoningLevels {
			if effort := strings.ToLower(strings.TrimSpace(lvl.Effort)); effort != "" && !slices.Contains(levels, effort) {
				levels = append(levels, effort)
			}
		}
		if len(levels) > 0 {
			info.Thinking = &registry.ThinkingSupport{
				Levels:      levels,
				ZeroAllowed: slices.Contains(levels, "none"),
			}
		}
	}
	return info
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
