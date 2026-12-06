package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/abjelosevic88/pocket-homelab-flows/internal/config"
)

// fakePocket plays Pocket Core (the Pocket AI link for alice) and Pocket AI
// (models and text generation), and records the model each request named.
type fakePocket struct {
	mu     sync.Mutex
	models []string
}

func (f *fakePocket) asked() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.models...)
}

func newFakePocket(t *testing.T) (*fakePocket, *httptest.Server) {
	f := &fakePocket{}
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/links/status":
			json.NewEncoder(w).Encode([]map[string]any{{"app": "ai", "scope": "inference:write", "state": "on", "on": true}})
		case "/api/v1/links/token":
			json.NewEncoder(w).Encode(map[string]any{"access_token": "pcx_test", "expires_in": 300, "scope": "inference:write", "app": "ai", "url": srv.URL})
		case "/api/v1/inference/models":
			json.NewEncoder(w).Encode(map[string]any{"default_model": "sonnet", "default_name": "Sonnet", "models": []map[string]string{
				{"id": "sonnet", "name": "Sonnet"}, {"id": "codex/gpt-5.5", "name": "Codex · GPT-5.5"}, {"id": "opencode/kimi-k2", "name": "OpenCode · Kimi K2"}}})
		case "/api/v1/inference":
			var in struct {
				Model string `json:"model"`
			}
			json.NewDecoder(r.Body).Decode(&in)
			f.mu.Lock()
			f.models = append(f.models, in.Model)
			f.mu.Unlock()
			used := in.Model
			if used == "" {
				used = "sonnet"
			}
			json.NewEncoder(w).Encode(map[string]any{"text": "answer from " + used, "model": "pocket-ai/" + used})
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	return f, srv
}

// An Ask AI step can pick any model Pocket AI offers for itself; its answer
// says which model wrote it.
func TestAskAIStepModel(t *testing.T) {
	fake, srv := newFakePocket(t)
	a := newApp(t, func(c *config.Config) {
		c.CoreURL = srv.URL
		if err := os.WriteFile(filepath.Join(c.DataDir, "core.token"), []byte("app"), 0o600); err != nil {
			t.Fatal(err)
		}
	})
	f := a.ok(a.alice, "POST", "/api/v1/flows", map[string]any{"name": "Ask", "trigger_kind": "manual", "steps": []map[string]any{
		{"id": "default", "kind": "ai", "config": map[string]string{"prompt": "Say hi to {{who}}"}},
		{"id": "codex", "kind": "ai", "config": map[string]string{"prompt": "Say hi", "model": "codex/gpt-5.5"}},
	}})
	run := a.expect(202, a.alice, "POST", fmt.Sprintf("/api/v1/flows/%d/run", int64(numOf(f, "id"))), map[string]any{"input": map[string]any{"who": "world"}})
	r := a.waitRun(a.alice, int64(numOf(run, "id")))
	if r["status"] != "ok" {
		t.Fatalf("run %v: %v %v", r["status"], r["error"], r["log"])
	}
	if got := fake.asked(); len(got) != 2 || got[0] != "" || got[1] != "codex/gpt-5.5" {
		t.Fatalf("models asked for: %q", got)
	}
	raw, _ := json.Marshal(r)
	for _, want := range []string{`(sonnet) answer from sonnet`, `(codex/gpt-5.5) answer from codex/gpt-5.5`} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("run log lacks %q: %s", want, raw)
		}
	}

	// the step's Model list: every engine, grouped, after the default
	p := a.ok(a.alice, "GET", "/api/v1/pickers?name=ai.models", nil)
	opts, _ := p["options"].([]any)
	if p["ok"] != true || p["default_label"] != "Default · Sonnet" || len(opts) != 3 {
		t.Fatalf("picker: %v", p)
	}
	codex := opts[1].(map[string]any)
	if codex["value"] != "codex/gpt-5.5" || codex["label"] != "Codex · GPT-5.5" || codex["group"] != "Codex" || opts[0].(map[string]any)["group"] != "Claude" {
		t.Fatalf("codex option: %v", opts)
	}
	// Flows' own model choice is the step default
	a.ok(a.alice, "PUT", "/api/v1/settings", map[string]any{"ai_pocket_model": "opencode/kimi-k2"})
	if p := a.ok(a.alice, "GET", "/api/v1/pickers?name=ai.models", nil); p["default_label"] != "Default · OpenCode · Kimi K2" {
		t.Fatalf("default label: %v", p["default_label"])
	}
}

// With an own OpenAI key a step's Pocket AI model is not sent to OpenAI: the
// step keeps the OpenAI model, and the Model list says why it is empty.
func TestAskAIStepModelWithOpenAI(t *testing.T) {
	var mu sync.Mutex
	var asked []string
	openai := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Model string `json:"model"`
		}
		json.NewDecoder(r.Body).Decode(&in)
		mu.Lock()
		asked = append(asked, in.Model)
		mu.Unlock()
		json.NewEncoder(w).Encode(map[string]any{"choices": []map[string]any{{"message": map[string]string{"content": "hello"}}}})
	}))
	defer openai.Close()
	a := newApp(t, nil)
	a.ok(a.alice, "PUT", "/api/v1/settings", map[string]any{"ai_provider": "openai", "openai_api_key": "sk-test", "openai_base_url": openai.URL, "openai_model": "gpt-4o-mini"})
	f := a.ok(a.alice, "POST", "/api/v1/flows", map[string]any{"name": "Ask", "trigger_kind": "manual", "steps": []map[string]any{
		{"id": "codex", "kind": "ai", "config": map[string]string{"prompt": "Say hi", "model": "codex/gpt-5.5"}},
	}})
	run := a.expect(202, a.alice, "POST", fmt.Sprintf("/api/v1/flows/%d/run", int64(numOf(f, "id"))), map[string]any{})
	r := a.waitRun(a.alice, int64(numOf(run, "id")))
	mu.Lock()
	defer mu.Unlock()
	if r["status"] != "ok" || len(asked) != 1 || asked[0] != "gpt-4o-mini" {
		t.Fatalf("run %v %v, asked %q", r["status"], r["error"], asked)
	}
	if p := a.ok(a.alice, "GET", "/api/v1/pickers?name=ai.models", nil); p["ok"] != false || !strings.Contains(p["error"].(string), "gpt-4o-mini") {
		t.Fatalf("picker with OpenAI: %v", p)
	}
}
