package cron

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
	"github.com/OOKAMISAMA/APIS/internal/server/triage"
)

func TestBatch1_CronMaxStepsIsolatedFromAIMaxSteps(t *testing.T) {
	ctx := context.Background()

	// LLM responds with a clean warning summary so we can inspect the persisted TriageRun.MaxSteps.
	llm := &scriptedLLM{
		handler: func(ctx context.Context, callIdx int, req wire.ChatRequest) (*wire.ChatResponse, error) {
			return &wire.ChatResponse{
				Model: "gpt-test",
				Blocks: []wire.ContentBlock{
					{Type: wire.BlockTypeText, Text: "CPU elevated.\n```json\n{\"severity\":\"warning\",\"suggested_actions\":[]}\n```"},
				},
			}, nil
		},
	}

	h := setupCronHarness(t, llm, nil)

	// Set main-session ai_max_steps = 180 in settings; Cron MUST ignore it.
	if err := h.store.Settings().Set(ctx, &store.Setting{
		Key:       store.SettingKeyAIMaxSteps,
		ValueJSON: "180",
		UpdatedAt: h.clock.Now(),
	}); err != nil {
		t.Fatalf("seed ai_max_steps=180: %v", err)
	}

	// Job with explicit MaxSteps=4 -> run uses 4, NOT 180.
	job := &store.CronTriageJob{
		ID:                "crn_iso_01",
		Name:              "Isolation Check",
		Enabled:           true,
		CronExpr:          "*/15 * * * *",
		Timezone:          "UTC",
		NodeIDsJSON:       `["node_1"]`,
		SkillSlugsJSON:    `[]`,
		Objective:         "Check system load",
		MaxSteps:          4,
		TimeoutSec:        60,
		NotifyMinSeverity: store.CronNotifyMinWarning,
		CreatedAt:         h.clock.Now(),
		UpdatedAt:         h.clock.Now(),
	}
	if err := h.store.CronJobs().Create(ctx, job); err != nil {
		t.Fatalf("create cron job: %v", err)
	}

	res, err := h.sched.TriggerNow(ctx, job.ID)
	if err != nil {
		t.Fatalf("TriggerNow: %v", err)
	}
	run, err := h.store.Triage().GetRunByID(ctx, res.TriageID)
	if err != nil {
		t.Fatalf("GetRunByID: %v", err)
	}
	if run.MaxSteps != 4 {
		t.Fatalf("cron triage run MaxSteps = %d, want 4 (must not inherit ai_max_steps=180)", run.MaxSteps)
	}

	// Attempting to create a cron job with ai_max_steps (180) is rejected by Cron's [1..10] bound.
	badJob := &store.CronTriageJob{
		ID:                "crn_iso_over",
		Name:              "Over Cap Cron",
		Enabled:           true,
		CronExpr:          "*/15 * * * *",
		Timezone:          "UTC",
		NodeIDsJSON:       `["node_1"]`,
		SkillSlugsJSON:    `[]`,
		Objective:         "Check disk usage",
		MaxSteps:          180,
		TimeoutSec:        60,
		NotifyMinSeverity: store.CronNotifyMinWarning,
		CreatedAt:         h.clock.Now(),
		UpdatedAt:         h.clock.Now(),
	}
	if err := h.store.CronJobs().Create(ctx, badJob); err == nil {
		t.Fatalf("expected cron job with max_steps=180 to be rejected")
	}

	// Direct triage.Engine cron run with MaxSteps=0 falls back to DefaultCronMaxSteps (6), NOT 180.
	engRes, err := h.engine.Run(ctx, triage.RunRequest{
		Origin:     triage.OriginCronTriage,
		CronJobID:  job.ID,
		ActorLabel: "cron:default-check",
		NodeIDs:    []string{"node_1"},
		Objective:  "Check disk usage",
		MaxSteps:   0,
		TimeoutSec: 60,
	})
	if err != nil {
		t.Fatalf("engine.Run default cron steps: %v", err)
	}
	if engRes.MaxSteps != triage.DefaultCronMaxSteps {
		t.Fatalf("cron default MaxSteps = %d, want %d (must not inherit ai_max_steps=180)", engRes.MaxSteps, triage.DefaultCronMaxSteps)
	}
}

func TestBatch1_CronAlertURLsOmittedWhenConsoleURLEmpty(t *testing.T) {
	ctx := context.Background()
	llm := &scriptedLLM{
		handler: func(ctx context.Context, callIdx int, req wire.ChatRequest) (*wire.ChatResponse, error) {
			return &wire.ChatResponse{
				Model: "gpt-test",
				Blocks: []wire.ContentBlock{
					{Type: wire.BlockTypeText, Text: "Disk full.\n```json\n{\"severity\":\"critical\",\"suggested_actions\":[]}\n```"},
				},
			}, nil
		},
	}

	// Empty BaseURLResolver simulates empty console_url.
	h := setupCronHarness(t, llm, func(cfg *Config) {
		cfg.BaseURLResolver = func(context.Context) string { return "" }
	})

	job := &store.CronTriageJob{
		ID:                    "crn_empty_url",
		Name:                  "Empty Console URL Check",
		Enabled:               true,
		CronExpr:              "*/15 * * * *",
		Timezone:              "UTC",
		NodeIDsJSON:           `["node_1"]`,
		SkillSlugsJSON:        `[]`,
		Objective:             "Check disk",
		MaxSteps:              4,
		TimeoutSec:            60,
		AutoHandoffOnCritical: true,
		NotifyMinSeverity:     store.CronNotifyMinWarning,
		CreatedAt:             time.Now().UTC(),
		UpdatedAt:             time.Now().UTC(),
	}
	if err := h.store.CronJobs().Create(ctx, job); err != nil {
		t.Fatalf("create cron job: %v", err)
	}

	if _, err := h.sched.TriggerNow(ctx, job.ID); err != nil {
		t.Fatalf("TriggerNow: %v", err)
	}

	alerts := h.notifier.Alerts()
	if len(alerts) != 1 {
		t.Fatalf("expected 1 alert, got %d", len(alerts))
	}
	if alerts[0].TriageURL != "" || alerts[0].HandoffURL != "" {
		t.Fatalf("expected empty TriageURL/HandoffURL when console_url is empty, got triage=%q handoff=%q",
			alerts[0].TriageURL, alerts[0].HandoffURL)
	}

	// Now with trailing slash console_url -> no double slashes.
	h2 := setupCronHarness(t, llm, func(cfg *Config) {
		cfg.BaseURLResolver = func(context.Context) string { return "https://console.example.com///" }
	})
	if err := h2.store.CronJobs().Create(ctx, job); err != nil {
		t.Fatalf("create cron job h2: %v", err)
	}
	if _, err := h2.sched.TriggerNow(ctx, job.ID); err != nil {
		t.Fatalf("TriggerNow h2: %v", err)
	}
	alerts2 := h2.notifier.Alerts()
	if len(alerts2) != 1 {
		t.Fatalf("expected 1 alert h2, got %d", len(alerts2))
	}
	if !strings.HasPrefix(alerts2[0].TriageURL, "https://console.example.com/audit?") ||
		strings.Contains(alerts2[0].TriageURL, "console.example.com//") {
		t.Fatalf("unexpected TriageURL: %q", alerts2[0].TriageURL)
	}
	if !strings.HasPrefix(alerts2[0].HandoffURL, "https://console.example.com/workbench?") ||
		strings.Contains(alerts2[0].HandoffURL, "console.example.com//") {
		t.Fatalf("unexpected HandoffURL: %q", alerts2[0].HandoffURL)
	}
}
