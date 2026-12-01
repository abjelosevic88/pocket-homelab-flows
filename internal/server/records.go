package server

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	core "github.com/abjelosevic88/pocket-homelab-core/sdk"
	"github.com/abjelosevic88/pocket-homelab-flows/internal/store"
)

// Listed fields only (pocket:records, docs/records.md in pocket-homelab-core):
// what a reader that only analyses (Pocket Insights) may read of a person's
// flows and runs, for "did my automations save time". The SDK sends every
// flow and run cut down to the fields listed here: names, what starts a
// flow, whether it is on, which kinds of step it has, and per run when it
// ran, how it ended, how many steps it did and how long it took. Step
// settings, conditions, webhook addresses, a run's input, outputs, log,
// summary and error text never leave the app.

var (
	flowRecordFields = []string{
		"id", "name", "enabled", "trigger_kind", "trigger_app", "trigger_topic", "schedule", "steps", "step_kinds[]",
		"run_count", "fail_count", "last_run_at", "last_status", "recipe", "source", "created_at", "updated_at",
	}
	runRecordFields = []string{
		"id", "flow_id", "flow_name", "trigger_kind", "status", "ok", "steps_done", "attempt",
		"created_at", "started_at", "finished_at", "duration_ms",
	}
)

// records is the route's declaration; its Kinds are filled per server
// (s.recordsRoute), the package value serves linkAllows and the manifest.
var records = &core.Records{
	Schema: "1",
	Meta: func(*http.Request) (map[string]any, error) {
		return map[string]any{"app": "pocket-flows", "version": Version}, nil
	},
	Kinds: []core.RecordKind{{Kind: "flow", Fields: flowRecordFields}, {Kind: "run", Fields: runRecordFields}},
}

type flowRecord struct {
	ID           int64    `json:"id"`
	Name         string   `json:"name"`
	Enabled      bool     `json:"enabled"`
	TriggerKind  string   `json:"trigger_kind"`  // event | schedule | webhook | manual
	TriggerApp   string   `json:"trigger_app"`   // event: the app its topic comes from ("wishlist")
	TriggerTopic string   `json:"trigger_topic"` // event: "wishlist.price_dropped"
	Schedule     string   `json:"schedule"`      // schedule: minutes | hourly | daily | weekly | monthly | once
	Steps        int      `json:"steps"`
	StepKinds    []string `json:"step_kinds"`
	RunCount     int      `json:"run_count"`
	FailCount    int      `json:"fail_count"`
	LastRunAt    string   `json:"last_run_at"`
	LastStatus   string   `json:"last_status"`
	Recipe       string   `json:"recipe"`
	Source       string   `json:"source"`
	CreatedAt    string   `json:"created_at"`
	UpdatedAt    string   `json:"updated_at"`
}

type runRecord struct {
	ID          int64  `json:"id"`
	FlowID      int64  `json:"flow_id"`
	FlowName    string `json:"flow_name"`
	TriggerKind string `json:"trigger_kind"`
	Status      string `json:"status"` // queued | running | waiting | ok | failed | stopped | cancelled
	OK          bool   `json:"ok"`     // it did what it set out to (ok, or stopped by its own condition)
	StepsDone   int    `json:"steps_done"`
	Attempt     int    `json:"attempt"`
	CreatedAt   string `json:"created_at"`
	StartedAt   string `json:"started_at"`
	FinishedAt  string `json:"finished_at"`
	DurationMS  *int64 `json:"duration_ms"` // null until it finished
}

// recordsRoute is records with this server's listings.
func (s *Server) recordsRoute() *core.Records {
	rs := *records
	rs.Kinds = []core.RecordKind{
		{Kind: "flow", Fields: flowRecordFields, List: s.listFlowRecords},
		{Kind: "run", Fields: runRecordFields, List: s.listRunRecords},
	}
	return &rs
}

// listFlowRecords lists the person's flows.
func (s *Server) listFlowRecords(r *http.Request) (map[string]any, error) {
	flows, err := s.store.ListFlows(r.Context(), actorID(r.Context()))
	if err != nil {
		return nil, err
	}
	out := make(map[string]any, len(flows))
	for _, f := range flows {
		kinds := make([]string, 0, len(f.Steps))
		for _, st := range f.Steps {
			kinds = append(kinds, st.Kind)
		}
		rec := flowRecord{ID: f.ID, Name: f.Name, Enabled: f.Enabled, TriggerKind: f.TriggerKind, Steps: len(f.Steps), StepKinds: kinds,
			RunCount: f.RunCount, FailCount: f.FailCount, LastRunAt: f.LastRunAt, LastStatus: f.LastStatus, Recipe: f.Recipe, Source: f.Source,
			CreatedAt: f.CreatedAt, UpdatedAt: f.UpdatedAt}
		switch f.TriggerKind {
		case "event":
			rec.TriggerTopic = f.Trigger.Topic
			rec.TriggerApp, _, _ = strings.Cut(f.Trigger.Topic, ".")
		case "schedule":
			rec.Schedule = f.Trigger.Repeat
		}
		out[strconv.FormatInt(f.ID, 10)] = rec
	}
	return out, nil
}

// listRunRecords lists the person's run history (what the app keeps of it).
func (s *Server) listRunRecords(r *http.Request) (map[string]any, error) {
	ctx, uid := r.Context(), actorID(r.Context())
	out := map[string]any{}
	var before int64
	for {
		runs, err := s.store.ListRuns(ctx, uid, store.RunFilter{Before: before, Limit: 200})
		if err != nil {
			return nil, err
		}
		if len(runs) == 0 {
			return out, nil
		}
		for _, run := range runs {
			rec := runRecord{ID: run.ID, FlowID: run.FlowID, FlowName: run.FlowName, TriggerKind: run.TriggerKind, Status: run.Status,
				OK: run.Status == store.RunOK || run.Status == store.RunStopped, StepsDone: run.Step, Attempt: run.Attempt,
				CreatedAt: run.CreatedAt, StartedAt: run.StartedAt, FinishedAt: run.FinishedAt}
			if run.StartedAt != "" && run.FinishedAt != "" {
				a, e1 := time.Parse(time.RFC3339Nano, run.StartedAt)
				b, e2 := time.Parse(time.RFC3339Nano, run.FinishedAt)
				if e1 == nil && e2 == nil && !b.Before(a) {
					ms := b.Sub(a).Milliseconds()
					rec.DurationMS = &ms
				}
			}
			out[strconv.FormatInt(run.ID, 10)] = rec
		}
		before = runs[len(runs)-1].ID
	}
}
