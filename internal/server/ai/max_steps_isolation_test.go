package ai

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/guard"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

func TestBatch1_AIMaxSteps_MainSessionReadsSettingAndSubagentIsolated(t *testing.T) {
	ctx := context.Background()
	st := setupTestStore(t)
	disp := newMockDispatcher()
	sessionID := seedBasicTopology(t, st, disp)

	// Seed a provider with legacy MaxToolSteps = 15.
	prov := &store.LLMProvider{
		ID:              "llm_batch1_steps",
		Name:            "Primary Provider",
		ProviderType:    store.ProviderTypeOpenAI,
		WireAPI:         store.WireAPIOpenAIChat,
		AuthType:        store.AuthTypeNone,
		BaseURL:         "https://api.example.com/v1",
		ModelID:         "gpt-4o",
		Temperature:     0.1,
		MaxToolSteps:    15,
		ExtraConfigJSON: "{}",
		IsDefault:       true,
	}
	if err := st.LLMProviders().Create(ctx, prov); err != nil {
		t.Fatalf("create provider: %v", err)
	}
	sess, err := st.Sessions().GetByID(ctx, sessionID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	sess.LLMProviderID = &prov.ID
	if err := st.Sessions().Update(ctx, sess); err != nil {
		t.Fatalf("Update session: %v", err)
	}

	makeLoopLLM := func(n int) *mockLLMClient {
		steps := make([]scriptStepFn, 0, n)
		for i := 0; i < n; i++ {
			idx := i
			steps = append(steps, func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
				return &ChatResponse{
					ToolCalls: []ToolCall{toolCallJSON(fmt.Sprintf("tc_b1_%d", idx), "node_app", "uptime", "check")},
				}, nil
			})
		}
		return &mockLLMClient{steps: steps}
	}

	// 1. Configure ai_max_steps = 7 -> main session stops at 7 (not provider's 15).
	if err := st.Settings().Set(ctx, &store.Setting{
		Key:       store.SettingKeyAIMaxSteps,
		ValueJSON: "7",
		UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("set ai_max_steps=7: %v", err)
	}

	llm1 := makeLoopLLM(30)
	orch, err := NewOrchestrator(OrchestratorConfig{
		Store:      st,
		Dispatcher: disp,
		Guard:      guard.NewDefault(),
		LLMClient:  llm1,
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	defer orch.Close()

	res1, err := orch.RunTurn(ctx, sessionID, "check with ai_max_steps=7", RunOptions{LLMClient: llm1})
	if err != nil {
		t.Fatalf("RunTurn (ai_max_steps=7): %v", err)
	}
	if res1.Status != RunStatusPausedStepLimit || res1.StepsUsed != 7 {
		t.Fatalf("expected paused_step_limit at 7 steps, got status=%q steps=%d", res1.Status, res1.StepsUsed)
	}

	// 2. Configure ai_max_steps = 180 -> main session reads 180, while subagent keeps independent default 6 / cap 10.
	if err := st.Settings().Set(ctx, &store.Setting{
		Key:       store.SettingKeyAIMaxSteps,
		ValueJSON: "180",
		UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("set ai_max_steps=180: %v", err)
	}

	if got := orch.resolveMaxSteps(0, sess, ctx); got != 180 {
		t.Fatalf("resolveMaxSteps with ai_max_steps=180 = %d, want 180", got)
	}

	// Verify subagent argument parsing & execution strictly uses SubagentDefaultMaxSteps=6 / SubagentMaxMaxSteps=10.
	parsedDefault, err := ParseSpawnSubagentArgs(`{"node_ids":["node_app"],"objective":"check cpu"}`)
	if err != nil {
		t.Fatalf("ParseSpawnSubagentArgs default: %v", err)
	}
	if parsedDefault.MaxSteps != SubagentDefaultMaxSteps {
		t.Fatalf("subagent default max_steps = %d, want %d (must not inherit ai_max_steps=180)", parsedDefault.MaxSteps, SubagentDefaultMaxSteps)
	}
	if _, err := ParseSpawnSubagentArgs(`{"node_ids":["node_app"],"objective":"check cpu","max_steps":180}`); err == nil {
		t.Fatalf("expected subagent max_steps=180 to be rejected (cap is %d)", SubagentMaxMaxSteps)
	}

	// 3. Legacy ai_max_steps = 0 in settings falls back to DefaultAIMaxSteps (50).
	if err := st.Settings().Set(ctx, &store.Setting{
		Key:       store.SettingKeyAIMaxSteps,
		ValueJSON: "0",
		UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("set ai_max_steps=0: %v", err)
	}
	if got := orch.resolveMaxSteps(0, sess, ctx); got != DefaultAIMaxSteps {
		t.Fatalf("resolveMaxSteps with legacy ai_max_steps=0 = %d, want %d", got, DefaultAIMaxSteps)
	}
}
