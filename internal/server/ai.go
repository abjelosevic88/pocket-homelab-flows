package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	core "github.com/abjelosevic88/pocket-homelab-core/sdk"
	"github.com/abjelosevic88/pocket-homelab-flows/internal/ai"
	"github.com/abjelosevic88/pocket-homelab-flows/internal/catalog"
	"github.com/abjelosevic88/pocket-homelab-flows/internal/store"
)

// aiFor is the person's AI: Pocket AI through Core, their own
// OpenAI-compatible key, or nil with why.
func (s *Server) aiFor(ctx context.Context, uid int64, st store.Settings) (*ai.Client, string, string) {
	email := ""
	if u, err := s.store.GetUser(ctx, uid); err == nil {
		email = u.Email
	}
	pocket, status := s.core.SelectAI(ctx, email, st.AIProvider, st.OpenAIKey != "")
	if pocket != nil {
		if !status.Ready {
			return nil, "", "Pocket AI: " + status.Detail
		}
		c := ai.New("", "", "", 150*time.Second)
		c.Pocket = pocket.WithModel(st.AIPocketModel)
		return c, "pocket", ""
	}
	if st.OpenAIKey == "" {
		return nil, "", status.Detail
	}
	return ai.New(st.OpenAIBaseURL, st.OpenAIKey, st.OpenAIModel, 150*time.Second), "openai", ""
}

func (s *Server) handleAIStatus(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	st, _ := s.store.GetSettings(ctx, actorID(ctx))
	cl, used, why := s.aiFor(ctx, actorID(ctx), st)
	writeJSON(w, http.StatusOK, map[string]any{"ready": cl != nil, "provider": used, "detail": why})
}

func (s *Server) handleAIModels(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	c, status := s.core.SelectAI(ctx, userFrom(ctx).Email, "pocket", false)
	if c == nil || !status.Ready {
		writeErr(w, http.StatusServiceUnavailable, status.Detail)
		return
	}
	models, err := c.Models(ctx)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, models)
}

func validAIProvider(v string) bool { return core.ValidAIProvider(v) }

func validPocketModel(v string) bool { return core.ValidInferenceModel(v) }

// handleDraft turns a sentence ("when a price drops on my wishlist, send me a
// push") into a flow draft with the catalog's events and steps. Nothing is
// saved: the editor opens with the draft.
func (s *Server) handleDraft(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	uid := actorID(ctx)
	st, _ := s.store.GetSettings(ctx, uid)
	cl, _, why := s.aiFor(ctx, uid, st)
	if cl == nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": firstNonEmpty(why, "no AI connected (Settings → AI)")})
		return
	}
	var in struct {
		Text string `json:"text"`
	}
	if err := decode(r, &in); err != nil || strings.TrimSpace(in.Text) == "" {
		writeErr(w, http.StatusBadRequest, "describe the flow")
		return
	}
	var b strings.Builder
	b.WriteString("Events that can start a flow (topic: meaning):\n")
	for _, a := range catalog.Apps {
		for _, t := range a.Events {
			b.WriteString(t.Topic + ": " + t.Name + "\n")
		}
	}
	b.WriteString("\nStep kinds (kind: what it does; config keys):\n")
	for _, k := range catalog.Steps {
		keys := []string{}
		for _, f := range k.Fields {
			keys = append(keys, f.Key)
		}
		b.WriteString(k.Kind + ": " + k.Name + "; config " + strings.Join(keys, ", ") + "\n")
	}
	prompt := "Build a Pocket Flows automation from this request: " + strings.TrimSpace(in.Text) + "\n\n" + b.String() + `
Answer with ONE JSON object: {"name": short name, "description": one sentence, "trigger_kind": "event"|"schedule"|"webhook"|"manual",
"trigger": for event {"topic": a topic above, "conditions": [{"field","op","value"}]}; for schedule {"repeat": "minutes"|"hourly"|"daily"|"weekly"|"monthly", "every": n, "time": "HH:MM", "days": ISO weekdays like "12345", "day_of_month": n},
"steps": [{"id": "s1", "kind": a kind above, "config": {key: value strings}, "only_if": [conditions]}]}.
Comparisons (op): equals, not_equals, contains, not_contains, starts_with, ends_with, gt, gte, lt, lte, exists, missing, matches.
In config values use placeholders {{field}} for fields of the event or webhook body (e.g. {{title}}), {{steps.s1.text}} for an earlier step's answer, {{today}}, {{time}}, {{me.name}}.
Leave picker ids (list_id, account_id, calendar_id, habit_id, item_id, team, category, category_id) empty: the person picks them.
Use only the kinds and topics listed. Keep it to the fewest steps that do what was asked.`
	text, err := cl.Complete(ctx, "You design small personal automations. Answer with JSON only.", prompt, true)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	text = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(text), "```json"), "```"), "```"))
	var draft flowInput
	if err := json.Unmarshal([]byte(text), &draft); err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": "the AI's answer was not a flow; try saying it differently"})
		return
	}
	f := &store.Flow{Name: draft.Name, Description: draft.Description, Enabled: false, TriggerKind: firstNonEmpty(draft.TriggerKind, store.TriggerManual), Trigger: draft.Trigger, Steps: draft.Steps}
	if f.Steps == nil {
		f.Steps = []store.Step{}
	}
	if msg := s.checkFlow(f); msg != "" {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": "the draft did not work out (" + msg + "); try saying it differently"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "flow": s.view(f, false)})
}

// aiModelsPicker answers the Ask AI step's Model list: every model Pocket AI
// offers, grouped by engine, after "Default" (the person's Pocket AI model in
// Settings → AI). Per-step models need Pocket AI: with an own OpenAI key it
// says the step uses that model instead.
func (s *Server) aiModelsPicker(w http.ResponseWriter, r *http.Request, u *store.User, st store.Settings) {
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	fail := func(msg string) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": msg, "options": []catalog.Option{}})
	}
	c, used, why := s.aiFor(ctx, u.ID, st)
	if c == nil {
		fail(firstNonEmpty(why, "No AI connected (Settings → AI)"))
		return
	}
	if used != "pocket" {
		fail("Uses your OpenAI model (" + c.Model + "); a model per step needs Pocket AI (Settings → AI)")
		return
	}
	list, err := c.Pocket.Models(ctx)
	if err != nil {
		fail("Could not load the models from Pocket AI: " + err.Error())
		return
	}
	def := list.DefaultName
	if st.AIPocketModel != "" { // Flows' own choice wins over Pocket AI's default
		def = st.AIPocketModel
		for _, m := range list.Models {
			if m.ID == st.AIPocketModel {
				def = m.Name
			}
		}
	}
	type option struct {
		Value string `json:"value"`
		Label string `json:"label"`
		Group string `json:"group"`
		Hint  string `json:"hint,omitempty"`
	}
	opts := []option{}
	for _, m := range list.Models {
		opts = append(opts, option{Value: m.ID, Label: m.Name, Group: modelGroup(m.ID, m.Name), Hint: m.Description})
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "options": opts, "default_label": "Default · " + def})
}

// modelGroup is a Pocket AI model's engine, for headings: "codex/gpt-5.5"
// named "Codex · GPT-5.5" is under Codex; a plain id is a Claude model.
func modelGroup(id, name string) string {
	if !strings.Contains(id, "/") {
		return "Claude"
	}
	if g, _, ok := strings.Cut(name, " · "); ok {
		return g
	}
	engine, _, _ := strings.Cut(id, "/")
	return engine
}

// runsByItself: a run of this trigger kind starts without the person
// pressing anything (an event, a schedule, a webhook), so its AI requests
// are the app's own work.
func runsByItself(triggerKind string) bool { return triggerKind != store.TriggerManual }

// apiKeyMessage is Pocket AI's refusal of a background request, for the run
// log: its sentence and where to add a key.
func apiKeyMessage(e *core.APIKeyRequiredError) string {
	msg := strings.TrimSpace(e.Message)
	if msg == "" {
		msg = "This flow runs by itself, so its AI step needs an AI API key in Pocket AI."
	}
	if e.SetupURL != "" {
		msg = strings.TrimRight(msg, ".") + ". Set it up: " + e.SetupURL
	}
	return msg
}

// pocketAITooOldMessage: Ask AI in a flow that runs by itself is marked as
// background work, which Pocket AI understands from 0.155.0. An older Pocket
// AI turns down the unknown field with its generic "at most 300,000 bytes"
// answer (GitHub issue #2), so the run log says what is really wrong.
const pocketAITooOldMessage = "This flow runs by itself (an event, a schedule or a webhook), and its Ask AI step needs Pocket AI 0.155.0 or newer for that. Update Pocket AI (Pocket Core → Apps → Pocket AI), then run the flow again. Run now works with any version."

// pocketAITooOld: Pocket AI refused a background request as unreadable
// because it predates the background field (before 0.155.0 it reads
// requests strictly and calls every unreadable one too long).
func pocketAITooOld(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "HTTP 400") && (strings.Contains(msg, "300,000 bytes") || strings.Contains(msg, `unknown field "background"`))
}

// aiKeyState: whether Pocket AI would refuse this person's background
// requests (no Anthropic API key there), remembered a few minutes.
type aiKeyState struct {
	NeedsKey bool   `json:"needs_key"`
	SetupURL string `json:"setup_url,omitempty"`
	at       time.Time
}

const aiKeyTTL = 3 * time.Minute

// aiKeyFor answers whether the person's flows that run by themselves can use
// Ask AI: only Pocket AI asks for a key (an own OpenAI key is the person's
// already), and only when it says so (older Pocket AI sends no setup link).
func (s *Server) aiKeyFor(ctx context.Context, uid int64, st store.Settings) aiKeyState {
	s.aiKeyMu.Lock()
	if c, ok := s.aiKey[uid]; ok && time.Since(c.at) < aiKeyTTL {
		s.aiKeyMu.Unlock()
		return c
	}
	s.aiKeyMu.Unlock()
	out := aiKeyState{at: time.Now()}
	if cl, used, _ := s.aiFor(ctx, uid, st); cl != nil && used == "pocket" {
		mctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		list, err := cl.Pocket.Models(mctx)
		cancel()
		if err != nil {
			return out // not known: say nothing, ask again next time
		}
		out.NeedsKey, out.SetupURL = !list.APIKey && list.SetupURL != "", list.SetupURL
	}
	s.noteAIKey(uid, out)
	return out
}

// noteAIKey remembers what a real request learned (a refusal: a key is needed).
func (s *Server) noteAIKey(uid int64, k aiKeyState) {
	k.at = time.Now()
	s.aiKeyMu.Lock()
	if s.aiKey == nil {
		s.aiKey = map[int64]aiKeyState{}
	}
	s.aiKey[uid] = k
	s.aiKeyMu.Unlock()
}

func (s *Server) forgetAIKey(uid int64) {
	s.aiKeyMu.Lock()
	delete(s.aiKey, uid)
	s.aiKeyMu.Unlock()
}

// handleAIKey tells the editor whether to say that a flow running by itself
// needs an Anthropic API key in Pocket AI for its Ask AI steps.
func (s *Server) handleAIKey(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	uid := actorID(ctx)
	st, _ := s.store.GetSettings(ctx, uid)
	writeJSON(w, http.StatusOK, s.aiKeyFor(ctx, uid, st))
}
