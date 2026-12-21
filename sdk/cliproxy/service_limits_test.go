package cliproxy

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/modelconfig"
	"gopkg.in/yaml.v3"
)

func TestConfiguredCompletionLimit(t *testing.T) {
	var compat config.OpenAICompatibility
	if err := yaml.Unmarshal([]byte("models:\n  - name: upstream\n    alias: public\n    max-completion-tokens: 4096\n  - name: unknown\n"), &compat); err != nil {
		t.Fatal(err)
	}
	models := buildOpenAICompatibilityConfigModels(&compat)
	if len(models) != 2 || models[0].ID != "public" || models[0].MaxCompletionTokens != 4096 || models[1].MaxCompletionTokens != 0 {
		t.Fatalf("configured limits: %+v", models)
	}
	before := modelconfig.ComputeOpenAICompatModelsHash(compat.Models)
	compat.Models[0].MaxCompletionTokens++
	if before == modelconfig.ComputeOpenAICompatModelsHash(compat.Models) {
		t.Fatal("limit change ignored on reload")
	}
}
