package access

import (
	"context"
	"errors"
	"path"
	"strings"
)

// ScopedKey is an inbound secret. An empty allowlist grants no routes.
type ScopedKey struct {
	Name  string `yaml:"name" json:"name"`
	Key   string `yaml:"key" json:"key"`
	Allow Scope  `yaml:"allow" json:"allow"`
}

type Scope []Rule
type Rule struct {
	Provider string   `yaml:"provider" json:"provider"`
	AuthKind string   `yaml:"auth-kind,omitempty" json:"auth-kind,omitempty"`
	Models   []string `yaml:"models,omitempty" json:"models,omitempty"`
}

func ValidateKeys(keys []string, scoped []ScopedKey) error {
	seen := make(map[string]bool)
	for _, key := range keys {
		seen[strings.TrimSpace(key)] = true
	}
	for _, k := range scoped {
		key := strings.TrimSpace(k.Key)
		if key == "" || seen[key] {
			return errors.New("access.scoped-api-keys: empty or duplicate key")
		}
		seen[key] = true
		for _, r := range k.Allow {
			if strings.TrimSpace(r.Provider) == "" || (r.AuthKind != "" && r.AuthKind != "oauth" && r.AuthKind != "apikey") {
				return errors.New("access.scoped-api-keys: invalid provider or auth-kind")
			}
			for _, pattern := range r.Models {
				if _, err := path.Match(pattern, ""); err != nil || pattern == "" {
					return errors.New("access.scoped-api-keys: invalid model pattern")
				}
			}
		}
	}
	return nil
}

// Allows matches the exact executor provider and the published, suffix-free ID.
func (s *Scope) Allows(provider, kind, model string) bool {
	if s == nil {
		return true
	}
	for _, rule := range *s {
		if !strings.EqualFold(rule.Provider, provider) || (rule.AuthKind != "" && rule.AuthKind != kind) {
			continue
		}
		if rule.Models == nil {
			return true
		}
		for _, pattern := range rule.Models {
			if ok, _ := path.Match(pattern, model); ok {
				return true
			}
		}
	}
	return false
}

type scopeKey struct{}

func WithScope(ctx context.Context, scope *Scope) context.Context {
	return context.WithValue(ctx, scopeKey{}, scope)
}
func ScopeFromContext(ctx context.Context) *Scope {
	if ctx == nil {
		return nil
	}
	s, _ := ctx.Value(scopeKey{}).(*Scope)
	return s
}

const DeniedBody = `{"error":{"type":"permission_error","code":"model_access_denied","message":"This API key cannot access the requested model or route."}}`
