package config

import "testing"

func TestInvalidScopeNeverWidensAccess(t *testing.T) {
	for _, rule := range []string{"model: [foo]", "auth_kind: oauth", "auth-kind: ''", "auth-kind: invalid", "models: []", "models: null", "models: ['[']"} {
		if _, err := ParseConfigBytes([]byte("access:\n  scoped-api-keys:\n    - key: test\n      allow:\n        - provider: codex\n          " + rule + "\n")); err == nil {
			t.Errorf("accepted invalid restriction %q", rule)
		}
	}
	if _, err := ParseConfigBytes([]byte("access:\n  api-keys: [test]\n  scoped-api-keys: [{key: test}]\n")); err == nil {
		t.Fatal("accepted ambiguous key")
	}
}
