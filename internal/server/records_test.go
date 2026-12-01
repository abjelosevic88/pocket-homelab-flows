package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	core "github.com/abjelosevic88/pocket-homelab-core/sdk"
	"github.com/abjelosevic88/pocket-homelab-flows/internal/config"
	"github.com/abjelosevic88/pocket-homelab-flows/internal/store"
)

// TestRecordsContract: the pocket:records route lists the person's flows and
// runs cut down to the allowlist, nobody else's, never a step's settings, a
// condition, a webhook address, a run's input, outputs, log, summary or
// error; and the scope reaches that route only. With RECORDS_FIXTURE set it
// writes the answer there (Pocket Insights' fixture; invented data only).
func TestRecordsContract(t *testing.T) {
	coreSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/api/v1/auth/introspect" {
			io.WriteString(w, `{}`)
			return
		}
		var in struct {
			Token string `json:"token"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		scope := map[string]string{"pcx_records": core.ScopeRecords, "pcx_export": core.ScopeMoveExport}[in.Token]
		if scope == "" {
			io.WriteString(w, `{"active":false}`)
			return
		}
		fmt.Fprintf(w, `{"active":true,"kind":"delegated","scope":%q,"audience":"flows","user":{"id":1,"sub":"alice","email":"alice@example.com","name":"Alice","role":"member"},"app":{"id":12,"slug":"insights","name":"Pocket Insights"}}`, scope)
	}))
	t.Cleanup(coreSrv.Close)
	a := newApp(t, func(c *config.Config) { c.CoreURL = coreSrv.URL })
	ctx := context.Background()
	alice, bob := a.ids["Alice"], a.ids["Bob"]

	flows := []*store.Flow{
		{Name: "Price drop to my phone", Description: "SECRET-DESCRIPTION", Enabled: true, TriggerKind: "event", Recipe: "price-drop",
			Trigger: store.Trigger{Topic: "wishlist.price_dropped", Conditions: []store.Condition{{Field: "price", Op: "lt", Value: "SECRET-CONDITION"}}},
			Steps: []store.Step{{ID: "s1", Kind: "notify", Name: "Tell me", Config: map[string]string{"message": "SECRET-MESSAGE {{event.subject}}"}},
				{ID: "s2", Kind: "http", Config: map[string]string{"url": "https://hooks.example/SECRET-HOOK?token=abc"}}}},
		{Name: "Morning tasks digest", Enabled: false, TriggerKind: "schedule", Trigger: store.Trigger{Repeat: "daily", Time: "07:30"},
			Steps: []store.Step{{ID: "s1", Kind: "notify", Config: map[string]string{"message": "SECRET-DIGEST"}}}},
	}
	for _, f := range flows {
		if err := a.st.CreateFlow(ctx, alice, f); err != nil {
			t.Fatal(err)
		}
	}
	bobFlow := &store.Flow{Name: "Bob's private flow", TriggerKind: "manual"}
	if err := a.st.CreateFlow(ctx, bob, bobFlow); err != nil {
		t.Fatal(err)
	}
	runs := []struct {
		uid, flow                       int64
		name, kind, status, start, done string
		step                            int
	}{
		{alice, flows[0].ID, flows[0].Name, "event", "ok", "2026-11-30T08:00:00.000Z", "2026-11-30T08:00:02.500Z", 2},
		{alice, flows[0].ID, flows[0].Name, "event", "failed", "2026-11-30T12:00:00.000Z", "2026-11-30T12:00:31.000Z", 1},
		{alice, flows[1].ID, flows[1].Name, "schedule", "stopped", "2026-12-01T06:30:00.000Z", "2026-12-01T06:30:00.250Z", 0},
		{bob, bobFlow.ID, bobFlow.Name, "manual", "ok", "2026-12-01T09:00:00.000Z", "2026-12-01T09:00:01.000Z", 0},
	}
	for i, r := range runs {
		if _, err := a.st.DB.ExecContext(ctx, `INSERT INTO runs (user_id, flow_id, flow_name, trigger_kind, trigger_ref, summary, input, status, step, attempt, outputs, log, error, started_at, finished_at, created_at)
			VALUES (?, ?, ?, ?, ?, 'SECRET-SUMMARY', '{"subject":"SECRET-INPUT"}', ?, ?, 1, '{"s1":"SECRET-OUTPUT"}', '[{"message":"SECRET-LOG"}]', ?, ?, ?, ?)`,
			r.uid, r.flow, r.name, r.kind, fmt.Sprintf("test:%d", i), r.status, r.step, map[bool]string{true: "SECRET-ERROR at hooks.example"}[r.status == "failed"], r.start, r.done, r.start); err != nil {
			t.Fatal(err)
		}
		if err := a.st.FlowFinished(ctx, r.uid, r.flow, r.status, r.done); err != nil {
			t.Fatal(err)
		}
	}

	code, raw := a.raw("pcx_records", "GET", core.RecordsPath, "", nil)
	if code != 200 {
		t.Fatalf("records: %d %s", code, raw)
	}
	body := string(raw)
	var ans core.RecordList
	if err := json.Unmarshal(raw, &ans); err != nil {
		t.Fatal(err)
	}
	if ans.Format != "pocket-records/1" || !ans.Filtered || !ans.Full || ans.Meta["schema_version"] != "1" || ans.Meta["app"] != "pocket-flows" {
		t.Fatalf("header: %s", body)
	}
	seen, count := map[string]map[string]bool{}, map[string]int{}
	byKey := map[string]map[string]any{}
	for _, c := range ans.Changes {
		if seen[c.Kind] == nil {
			seen[c.Kind] = map[string]bool{}
		}
		count[c.Kind]++
		for _, p := range core.RecordPaths(c.Record) {
			seen[c.Kind][p] = true
		}
		byKey[c.Kind+":"+c.ID] = c.Record.(map[string]any)
	}
	if count["flow"] != 2 || count["run"] != 3 {
		t.Fatalf("counts %v: %s", count, body)
	}
	for kind, fields := range records.Contract() {
		for _, f := range fields {
			if !seen[kind][f] {
				t.Errorf("listed field %s.%s is in no record", kind, f)
			}
		}
	}
	for _, bad := range []string{"Bob's private", "SECRET", "hooks.example", "token=abc", "07:30", `"config"`, `"conditions"`, `"input"`, `"outputs"`, `"log"`, `"summary"`, `"error"`, `"description"`, `"hook_token"`} {
		if strings.Contains(body, bad) {
			t.Errorf("%q crossed: %s", bad, body)
		}
	}
	f := byKey[fmt.Sprintf("flow:%d", flows[0].ID)]
	if f["trigger_app"] != "wishlist" || f["steps"] != float64(2) || f["run_count"] != float64(2) || f["fail_count"] != float64(1) || f["enabled"] != true {
		t.Errorf("flow %v", f)
	}
	if r := byKey["run:1"]; r["ok"] != true || r["duration_ms"] != float64(2500) || r["steps_done"] != float64(2) {
		t.Errorf("run %v", r)
	}
	if r := byKey["run:2"]; r["ok"] != false || r["status"] != "failed" || r["duration_ms"] != float64(31000) {
		t.Errorf("run %v", r)
	}

	// pocket:records reaches the records route and nothing else
	for _, p := range []string{"/api/v1/export.json", "/api/v1/export.csv", core.PortablePath, "/api/v1/flows", "/api/v1/runs", "/api/v1/overview"} {
		if c, _ := a.raw("pcx_records", "GET", p, "", nil); c != 403 {
			t.Errorf("pocket:records GET %s: %d", p, c)
		}
	}
	if c, _ := a.raw("pcx_records", "POST", fmt.Sprintf("/api/v1/flows/%d/run", flows[0].ID), "application/json", []byte(`{}`)); c != 403 {
		t.Errorf("pocket:records POST run: %d", c)
	}
	// move:export does not reach the records route (but still the export)
	if c, _ := a.raw("pcx_export", "GET", core.RecordsPath, "", nil); c != 403 {
		t.Errorf("move:export reached records: %d", c)
	}
	if c, _ := a.raw("pcx_export", "GET", "/api/v1/export.json", "", nil); c != 200 {
		t.Errorf("move:export export: %d", c)
	}

	if p := os.Getenv("RECORDS_FIXTURE"); p != "" {
		if err := os.WriteFile(p, raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}
