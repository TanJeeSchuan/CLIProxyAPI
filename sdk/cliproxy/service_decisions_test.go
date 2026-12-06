package cliproxy

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/watcher/synthesizer"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/access"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestOpenAICompatibleModelSupportsDecisionsWhenOptedIn(t *testing.T) {
	const alias = "compat-decisions-alias"
	const model = "gpt-6-luna-decisions"
	const chatOnlyModel = "compat-chat-only"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		wire := ojson.ParseBytes(body)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/chat/completions":
			if wire.Get("model").String() != model || !wire.Get("messages").Exists() {
				t.Errorf("unexpected chat request: %s %s", r.URL.Path, body)
			}
			_, _ = io.WriteString(w, `{"id":"chat","choices":[]}`)
		case "/custom/decisions":
			if wire.Get("model").String() != model || !wire.Get("questions").Exists() {
				t.Errorf("unexpected decisions request: %s %s", r.URL.Path, body)
			}
			_, _ = io.WriteString(w, `{"model":"gpt-6-luna-decisions","answers":[{"name":"urgent","probability":0.95}]}`)
		default:
			t.Errorf("unexpected upstream path: %s %s", r.URL.Path, body)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()
	cfg, err := config.ParseConfigBytes(fmt.Appendf(nil, `config-version: 8
api-keys:
  openai-compatibility:
    - name: partner
      base-url: %s/v1
      decisions-url: %s/custom/decisions
      keys: []
      models:
        - {name: %s, alias: %s, decisions: true}
        - {name: %s}
`, upstream.URL, upstream.URL, model, alias, chatOnlyModel))
	if err != nil {
		t.Fatal(err)
	}
	cfg.AuthDir = t.TempDir()
	cfg.APIKeys = []string{"test-client"}
	m := coreauth.NewManager(nil, nil, nil)
	m.SetConfig(cfg)
	s := &Service{cfg: cfg, coreManager: m}
	auths, err := synthesizer.NewConfigSynthesizer().Synthesize(&synthesizer.SynthesisContext{
		Config: cfg, Now: time.Now(), IDGenerator: synthesizer.NewStableIDGenerator(),
	})
	if err != nil || len(auths) != 1 {
		t.Fatalf("synthesize provider: %d credentials, %v", len(auths), err)
	}
	auth, err := m.Register(t.Context(), auths[0])
	if err != nil || !s.refreshModelRegistrationForAuth(auth) {
		t.Fatalf("register provider: %v", err)
	}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })
	server := api.NewServer(cfg, m, access.NewManager(), filepath.Join(cfg.AuthDir, "config.yaml"))
	request := func(method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer test-client")
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		server.Handler().ServeHTTP(w, r)
		return w
	}

	catalog := request(http.MethodGet, "/v1/models?client_version=pi", "")
	if catalog.Code != http.StatusOK {
		t.Fatalf("catalog HTTP %d: %s", catalog.Code, catalog.Body.String())
	}
	if entry := ojson.GetBytes(catalog.Body.Bytes(), fmt.Sprintf("models.#(slug==%q)", alias)); !entry.Exists() || !entry.Get("supports_decisions").Bool() {
		t.Fatalf("catalog for %s: expected supports_decisions=true, got %s", alias, entry.Raw)
	}
	if entry := ojson.GetBytes(catalog.Body.Bytes(), fmt.Sprintf("models.#(slug==%q)", chatOnlyModel)); !entry.Exists() || entry.Get("supports_decisions").Exists() {
		t.Fatalf("catalog for %s: expected no supports_decisions, got %s", chatOnlyModel, entry.Raw)
	}

	// Opted-in openai-compatibility model serves /v1/decisions at the arbitrary endpoint.
	decBody := fmt.Sprintf(`{"model":%q,"input":"urgent?","questions":[{"type":"predicate","name":"urgent"}]}`, alias)
	if w := request(http.MethodPost, "/v1/decisions", decBody); w.Code != http.StatusOK || ojson.GetBytes(w.Body.Bytes(), "answers.0.probability").Float() != 0.95 {
		t.Fatalf("Decisions for %s: HTTP %d, %s", alias, w.Code, w.Body.String())
	}

	// Non-opted-in openai-compatibility model still returns 404 on /v1/decisions.
	chatOnlyBody := fmt.Sprintf(`{"model":%q,"input":"urgent?","questions":[{"type":"predicate","name":"urgent"}]}`, chatOnlyModel)
	if w := request(http.MethodPost, "/v1/decisions", chatOnlyBody); w.Code != http.StatusNotFound {
		t.Fatalf("Decisions for %s: HTTP %d, want 404: %s", chatOnlyModel, w.Code, w.Body.String())
	}

	// Chat completions on the compatible alias still routes to /v1/chat/completions.
	w := request(http.MethodPost, "/v1/chat/completions", fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hello"}]}`, alias))
	if w.Code != http.StatusOK || ojson.GetBytes(w.Body.Bytes(), "id").String() != "chat" {
		t.Fatalf("chat on the compatible alias: HTTP %d, %s", w.Code, w.Body.String())
	}
}
