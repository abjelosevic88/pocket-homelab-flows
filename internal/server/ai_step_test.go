package server

import (
	"context"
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
	"github.com/abjelosevic88/pocket-homelab-flows/internal/store"
)

// fakePocket plays Pocket Core (the Pocket AI link for alice) and Pocket AI
// (models and text generation), and records the model each request named.
type fakePocket struct {
	mu         sync.Mutex
	models     []string
	background []bool
	noKey      bool // the person has no Anthropic API key in Pocket AI
	old        bool // Pocket AI before 0.155.0: no background field
}

const fakeSetupURL = "https://ai.example/settings/app-defaults#api-key"

func (f *fakePocket) marks() []bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]bool(nil), f.background...)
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
			f.mu.Lock()
			hasKey := !f.noKey
			f.mu.Unlock()
			json.NewEncoder(w).Encode(map[string]any{"api_key": hasKey, "setup_url": fakeSetupURL, "default_model": "sonnet", "default_name": "Sonnet", "models": []map[string]string{
				{"id": "sonnet", "name": "Sonnet"}, {"id": "codex/gpt-5.5", "name": "Codex · GPT-5.5"}, {"id": "opencode/kimi-k2", "name": "OpenCode · Kimi K2"}}})
		case "/api/v1/inference":
			var raw map[string]any
			json.NewDecoder(r.Body).Decode(&raw)
			var in struct {
				Model      string `json:"model"`
				Background bool   `json:"background"`
			}
			b, _ := json.Marshal(raw)
			json.Unmarshal(b, &in)
			f.mu.Lock()
			if _, has := raw["background"]; has && f.old { // strict decoder, generic answer (issue #2)
				f.mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(map[string]any{"error": "provide a prompt and system instructions totaling at most 300,000 bytes"})
				return
			}
			f.models = append(f.models, in.Model)
			f.background = append(f.background, in.Background)
			refuse := in.Background && f.noKey
			f.mu.Unlock()
			if refuse { // Pocket AI 0.155: background work needs the person's API key
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusForbidden)
				json.NewEncoder(w).Encode(map[string]any{"error": "Automatic AI work needs an Anthropic API key in Pocket AI.", "code": "api_key_required", "setup_url": fakeSetupURL})
				return
			}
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

func newPocketApp(t *testing.T) (*fakePocket, *app) {
	fake, srv := newFakePocket(t)
	a := newApp(t, func(c *config.Config) {
		c.CoreURL = srv.URL
		if err := os.WriteFile(filepath.Join(c.DataDir, "core.token"), []byte("app"), 0o600); err != nil {
			t.Fatal(err)
		}
	})
	return fake, a
}

// A run its trigger started by itself (event, schedule, webhook) asks Pocket
// AI as background work; a run the person started (Run now) does not.
func TestAskAIBackgroundByTrigger(t *testing.T) {
	fake, a := newPocketApp(t)
	f := a.ok(a.alice, "POST", "/api/v1/flows", map[string]any{"name": "Hook AI", "trigger_kind": "webhook", "steps": []map[string]any{
		{"id": "ask", "kind": "ai", "config": map[string]string{"prompt": "Sum up {{text}}"}},
	}})
	fid := int64(numOf(f, "id"))
	// Run now in the editor: the person's own request
	run := a.expect(202, a.alice, "POST", fmt.Sprintf("/api/v1/flows/%d/run", fid), map[string]any{"input": map[string]any{"text": "hi"}})
	if r := a.waitRun(a.alice, int64(numOf(run, "id"))); r["status"] != "ok" {
		t.Fatalf("manual run %v: %v", r["status"], r["error"])
	}
	// the webhook: by itself
	m := a.expect(202, "", "POST", strings.TrimPrefix(f["hook_url"].(string), "http://flows.test"), map[string]any{"text": "hi"})
	if r := a.waitRun(a.alice, int64(numOf(m, "run_id"))); r["status"] != "ok" {
		t.Fatalf("webhook run %v: %v", r["status"], r["error"])
	}
	// a schedule and an event: by themselves too
	ctx := context.Background()
	sf, err := a.st.GetFlow(ctx, a.ids["Alice"], fid)
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{store.TriggerSchedule, store.TriggerEvent} {
		r, err := a.s.enqueue(ctx, sf, kind, kind+":1", kind, map[string]any{"text": "hi"})
		if err != nil || r == nil {
			t.Fatalf("enqueue %s: %v", kind, err)
		}
		if got := a.waitRun(a.alice, r.ID); got["status"] != "ok" {
			t.Fatalf("%s run %v: %v", kind, got["status"], got["error"])
		}
	}
	if got := fake.marks(); fmt.Sprint(got) != "[false true true true]" {
		t.Fatalf("background marks (manual, webhook, schedule, event): %v", got)
	}
	for kind, want := range map[string]bool{store.TriggerManual: false, store.TriggerSchedule: true, store.TriggerEvent: true, store.TriggerWebhook: true} {
		if runsByItself(kind) != want {
			t.Fatalf("runsByItself(%s) = %v", kind, !want)
		}
	}
}

// Without an Anthropic API key Pocket AI refuses background work: the step
// fails at once (no tries later) and the run log says why and where to add a
// key. Run now still works, and the editor is told a key is needed.
func TestAskAIAPIKeyRequired(t *testing.T) {
	fake, a := newPocketApp(t)
	fake.mu.Lock()
	fake.noKey = true
	fake.mu.Unlock()
	if k := a.ok(a.alice, "GET", "/api/v1/ai/key", nil); k["needs_key"] != true || k["setup_url"] != fakeSetupURL {
		t.Fatalf("ai key: %v", k)
	}
	f := a.ok(a.alice, "POST", "/api/v1/flows", map[string]any{"name": "Hook AI", "trigger_kind": "webhook", "steps": []map[string]any{
		{"id": "ask", "kind": "ai", "config": map[string]string{"prompt": "Sum up {{text}}"}},
	}})
	m := a.expect(202, "", "POST", strings.TrimPrefix(f["hook_url"].(string), "http://flows.test"), map[string]any{"text": "hi"})
	r := a.waitRun(a.alice, int64(numOf(m, "run_id")))
	if r["status"] != "failed" || numOf(r, "attempt") != 0 {
		t.Fatalf("refused run: %v attempt %v (%v)", r["status"], r["attempt"], r["log"])
	}
	log, _ := r["log"].([]any)
	last, _ := log[len(log)-1].(map[string]any)
	msg, _ := last["message"].(string)
	if last["status"] != "failed" || !strings.Contains(msg, "Anthropic API key") || !strings.Contains(msg, "Set it up: "+fakeSetupURL) {
		t.Fatalf("log: %v", log)
	}
	if !strings.Contains(fmt.Sprint(r["error"]), fakeSetupURL) {
		t.Fatalf("run error: %v", r["error"])
	}
	if n := len(fake.marks()); n != 1 {
		t.Fatalf("Pocket AI asked %d times, want 1", n)
	}
	// Run now: the person's request, not refused
	run := a.expect(202, a.alice, "POST", fmt.Sprintf("/api/v1/flows/%d/run", int64(numOf(f, "id"))), map[string]any{"input": map[string]any{"text": "hi"}})
	if r := a.waitRun(a.alice, int64(numOf(run, "id"))); r["status"] != "ok" {
		t.Fatalf("manual run %v: %v", r["status"], r["error"])
	}
	// with a key added (and the cache dropped by a settings save) the note goes
	fake.mu.Lock()
	fake.noKey = false
	fake.mu.Unlock()
	a.ok(a.alice, "PUT", "/api/v1/settings", map[string]any{"ai_provider": "auto"})
	if k := a.ok(a.alice, "GET", "/api/v1/ai/key", nil); k["needs_key"] != false {
		t.Fatalf("ai key with a key: %v", k)
	}
}

// Pocket AI before 0.155.0 does not know the background field and answers
// "at most 300,000 bytes" (GitHub issue #2): the step fails at once and
// says to update Pocket AI; Run now still works.
func TestAskAIPocketAITooOld(t *testing.T) {
	fake, a := newPocketApp(t)
	fake.mu.Lock()
	fake.old = true
	fake.mu.Unlock()
	f := a.ok(a.alice, "POST", "/api/v1/flows", map[string]any{"name": "Hook AI", "trigger_kind": "webhook", "steps": []map[string]any{
		{"id": "ask", "kind": "ai", "config": map[string]string{"prompt": "Sum up {{text}}", "json": "true"}},
	}})
	m := a.expect(202, "", "POST", strings.TrimPrefix(f["hook_url"].(string), "http://flows.test"), map[string]any{})
	r := a.waitRun(a.alice, int64(numOf(m, "run_id")))
	if r["status"] != "failed" || numOf(r, "attempt") != 0 {
		t.Fatalf("old Pocket AI run: %v attempt %v (%v)", r["status"], r["attempt"], r["log"])
	}
	if e := fmt.Sprint(r["error"]); !strings.Contains(e, "Pocket AI 0.155.0 or newer") || strings.Contains(e, "300,000") {
		t.Fatalf("run error: %v", e)
	}
	run := a.expect(202, a.alice, "POST", fmt.Sprintf("/api/v1/flows/%d/run", int64(numOf(f, "id"))), map[string]any{"input": map[string]any{"text": "hi"}})
	if r := a.waitRun(a.alice, int64(numOf(run, "id"))); r["status"] != "ok" {
		t.Fatalf("manual run %v: %v", r["status"], r["error"])
	}
	if pocketAITooOld(fmt.Errorf("Pocket AI HTTP 502: Pocket AI could not generate an answer")) {
		t.Fatal("a real failure taken for an old Pocket AI")
	}
}
