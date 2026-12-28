package auth

import (
	"context"
	"net/http"
	"slices"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/access"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/modelcatalog"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func accessDenied() error {
	return &executor.RequestTerminatedError{HTTPStatus: http.StatusForbidden, Header: http.Header{"Content-Type": {"application/json"}}, Body: []byte(access.DeniedBody)}
}

func scopeAllows(scope *access.Scope, a *Auth, model string) bool {
	if scope == nil {
		return true
	}
	return a != nil && scope.Allows(executorKeyFromAuth(a), a.AuthKind(), strings.TrimSpace(thinking.ParseSuffix(model).ModelName))
}

// Authorize the published route before cooldown, affinity, lazy discovery or retries.
// Availability failures on an authorized pool must retain their original status.
func (m *Manager) scopedProviders(ctx context.Context, providers []string, req executor.Request, opts executor.Options) ([]string, error) {
	scope := access.ScopeFromContext(ctx)
	if scope == nil {
		return providers, nil
	}
	if m.HomeEnabled() {
		return nil, accessDenied()
	}
	model := authSelectionModelFromOptions(opts, req.Model)
	eligibility := authSelectionEligibilityForRequest(ctx, opts)
	if opts.SourceFormat == translator.FormatOpenAIDecisions {
		eligibility.codexDecisions = m.runtimeConfigSnapshot().Decisions
	}
	reg := registry.GetGlobalRegistry()
	var allowed []string
	m.mu.RLock()
	defer m.mu.RUnlock()
	pin := pinnedAuthIDFromMetadata(opts.Metadata)
	for _, a := range m.auths {
		if pin != "" && a.ID != pin {
			continue
		}
		provider := canonicalSchedulingProvider(executorKeyFromAuth(a))
		if !slices.Contains(providers, provider) || slices.Contains(allowed, provider) || isAuthDisabled(a) {
			continue
		}
		if !scopeAllows(scope, a, model) || !scopeAllows(scope, a, req.Model) || !scopeAllows(scope, a, requestedModelAliasFromOptions(opts, req.Model)) || !m.authSupportsRouteModel(reg, a, model) {
			continue
		}
		if eligibility.decisions && !eligibility.allows(a, model) {
			continue
		}
		allowed = append(allowed, provider)
	}
	if len(allowed) == 0 {
		return nil, accessDenied()
	}
	return slices.DeleteFunc(slices.Clone(providers), func(p string) bool { return !slices.Contains(allowed, p) }), nil
}

// A retry may replace the credential. Check the actual credential before every call.
func dispatchAuthorized[T any](ctx context.Context, a *Auth, route string, req executor.Request, opts executor.Options, call func(context.Context, *Auth, executor.Request, executor.Options) (T, error)) (T, error) {
	if scope := access.ScopeFromContext(ctx); scope != nil && !scopeAllows(scope, a, route) {
		var zero T
		return zero, accessDenied()
	}
	return call(ctx, a, req, opts)
}

// CatalogModels projects the same credential boundary used during selection.
// Never consult the registry's global last-writer metadata for a scoped caller.
func (m *Manager) CatalogModels(scope *access.Scope) []*registry.ModelInfo {
	if scope != nil {
		if m == nil || m.HomeEnabled() {
			return nil
		}
		m.mu.RLock()
		defer m.mu.RUnlock()
	}
	routes := registry.GetGlobalRegistry().AvailableRoutes(func(client, id string) bool {
		if scope == nil {
			return true
		}
		a := m.auths[client]
		if isAuthDisabled(a) || !scopeAllows(scope, a, id) {
			return false
		}
		_, ok := m.executorLocked(executorKeyFromAuth(a))
		return ok
	})
	byID := make(map[string]*registry.ModelInfo)
	var models []*registry.ModelInfo
	for _, info := range routes {
		if info.MaxContextLength > 0 {
			info.ContextLength = info.MaxContextLength
		}
		if current := byID[info.ID]; current != nil {
			// A classifier sharing an ID with a chat route contributes only Decisions.
			if info.DecisionsOnly() {
				continue
			}
			if current.DecisionsOnly() {
				*current = *info
				continue
			}
			if current.PreferredEndpoint != info.PreferredEndpoint {
				current.PreferredEndpoint = ""
			}
			current.ServiceTiers = slices.DeleteFunc(current.ServiceTiers, func(tier modelcatalog.CodexServiceTier) bool {
				return !slices.Contains(info.ServiceTiers, tier)
			})
			current.ContextLength = min(current.ContextLength, info.ContextLength)
			current.MaxContextLength = 0
			current.MaxCompletionTokens = min(current.MaxCompletionTokens, info.MaxCompletionTokens)
			continue
		}
		byID[info.ID] = info
		models = append(models, info)
	}
	slices.SortFunc(models, func(a, b *registry.ModelInfo) int { return strings.Compare(a.ID, b.ID) })
	return models
}
