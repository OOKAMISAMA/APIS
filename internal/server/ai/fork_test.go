package ai

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

func makeTestBlocksJSON(t *testing.T, blocks []wire.ContentBlock) string {
	t.Helper()
	raw, err := marshalMessageBlocks(blocks, nil)
	if err != nil {
		t.Fatalf("marshalMessageBlocks: %v", err)
	}
	return raw
}

func makeLegacyToolCallsJSON(t *testing.T, ids ...string) string {
	t.Helper()
	tcs := make([]ToolCall, 0, len(ids))
	for _, id := range ids {
		tcs = append(tcs, ToolCall{
			ID:   id,
			Type: "function",
			Function: FunctionCall{
				Name:      ExecuteCommandToolName,
				Arguments: `{"node_id":"n1","command":"uptime"}`,
			},
		})
	}
	raw, err := json.Marshal(tcs)
	if err != nil {
		t.Fatalf("marshal tool calls: %v", err)
	}
	return string(raw)
}

func TestValidateForkBoundary_ValidAndInvalidCases(t *testing.T) {
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	messages := []store.Message{
		{
			ID:        "msg_sys_1",
			Role:      store.RoleSystem,
			Content:   "Triage handoff context",
			Seq:       1,
			CreatedAt: base,
		},
		{
			ID:        "msg_user_1",
			Role:      store.RoleUser,
			Content:   "Check CPU and disk on web-01",
			Seq:       2,
			CreatedAt: base.Add(1 * time.Second),
		},
		{
			ID:            "msg_asst_tc_batch",
			Role:          store.RoleAssistant,
			Content:       "Running two read-only checks in parallel.",
			ToolCallsJSON: makeLegacyToolCallsJSON(t, "call_1", "call_2"),
			BlocksJSON: makeTestBlocksJSON(t, []wire.ContentBlock{
				{Type: wire.BlockTypeText, Text: "Running two read-only checks in parallel."},
				{Type: wire.BlockTypeToolCall, ToolCallID: "call_1", ToolName: ExecuteCommandToolName, Arguments: `{"node_id":"n1","command":"uptime"}`},
				{Type: wire.BlockTypeToolCall, ToolCallID: "call_2", ToolName: ExecuteCommandToolName, Arguments: `{"node_id":"n1","command":"df -h"}`},
			}),
			Seq:       3,
			CreatedAt: base.Add(2 * time.Second),
		},
		{
			ID:            "msg_tool_1",
			Role:          store.RoleTool,
			Content:       "load average: 0.12",
			ToolCallsJSON: marshalToolMessageMeta("call_1", ExecuteCommandToolName),
			BlocksJSON: makeTestBlocksJSON(t, []wire.ContentBlock{
				{Type: wire.BlockTypeToolResult, ToolCallID: "call_1", ToolName: ExecuteCommandToolName, ToolResultText: "load average: 0.12"},
			}),
			Seq:       4,
			CreatedAt: base.Add(3 * time.Second),
		},
		{
			ID:            "msg_tool_2",
			Role:          store.RoleTool,
			Content:       "/dev/sda1 42% used",
			ToolCallsJSON: marshalToolMessageMeta("call_2", ExecuteCommandToolName),
			BlocksJSON: makeTestBlocksJSON(t, []wire.ContentBlock{
				{Type: wire.BlockTypeToolResult, ToolCallID: "call_2", ToolName: ExecuteCommandToolName, ToolResultText: "/dev/sda1 42% used"},
			}),
			Seq:       5,
			CreatedAt: base.Add(4 * time.Second),
		},
		{
			ID:            "msg_asst_final",
			Role:          store.RoleAssistant,
			Content:       "CPU and disk are healthy.",
			ToolCallsJSON: "[]",
			BlocksJSON: makeTestBlocksJSON(t, []wire.ContentBlock{
				{Type: wire.BlockTypeText, Text: "CPU and disk are healthy."},
			}),
			Seq:       6,
			CreatedAt: base.Add(5 * time.Second),
		},
	}

	t.Run("missing boundary returns store.ErrNotFound", func(t *testing.T) {
		if _, err := ValidateForkBoundary(messages, "msg_does_not_exist"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("got err=%v, want store.ErrNotFound", err)
		}
		if _, err := ValidateForkBoundary(messages, ""); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("empty id: got err=%v, want store.ErrNotFound", err)
		}
	})

	t.Run("system handoff message is valid boundary", func(t *testing.T) {
		plan, err := ValidateForkBoundary(messages, "msg_sys_1")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if plan.BoundaryIndex != 0 || len(plan.Slice) != 1 || plan.BoundaryMsg.ID != "msg_sys_1" {
			t.Fatalf("unexpected plan: %+v", plan)
		}
	})

	t.Run("plain user message is valid boundary", func(t *testing.T) {
		plan, err := ValidateForkBoundary(messages, "msg_user_1")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if plan.BoundaryIndex != 1 || len(plan.Slice) != 2 {
			t.Fatalf("unexpected plan: %+v", plan)
		}
	})

	t.Run("assistant with pending tool_calls is rejected", func(t *testing.T) {
		if _, err := ValidateForkBoundary(messages, "msg_asst_tc_batch"); !errors.Is(err, ErrInvalidForkBoundary) {
			t.Fatalf("got err=%v, want ErrInvalidForkBoundary", err)
		}
	})

	t.Run("intermediate tool result in concurrent batch is rejected", func(t *testing.T) {
		if _, err := ValidateForkBoundary(messages, "msg_tool_1"); !errors.Is(err, ErrInvalidForkBoundary) {
			t.Fatalf("got err=%v, want ErrInvalidForkBoundary", err)
		}
	})

	t.Run("final closing tool result in batch is valid boundary", func(t *testing.T) {
		plan, err := ValidateForkBoundary(messages, "msg_tool_2")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if plan.BoundaryIndex != 4 || len(plan.Slice) != 5 || plan.BoundaryMsg.ID != "msg_tool_2" {
			t.Fatalf("unexpected plan: %+v", plan)
		}
	})

	t.Run("closed final assistant message is valid boundary", func(t *testing.T) {
		plan, err := ValidateForkBoundary(messages, "msg_asst_final")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if plan.BoundaryIndex != 5 || len(plan.Slice) != 6 {
			t.Fatalf("unexpected plan: %+v", plan)
		}
	})
}

func TestValidateForkBoundary_LegacyToolCallsAndCanonicalOrder(t *testing.T) {
	base := time.Date(2026, 12, 26, 11, 0, 0, 0, time.UTC)

	// Deliberately provide out-of-order slice with tied created_at resolved by seq,
	// using legacy ToolCallsJSON without BlocksJSON.
	unsorted := []store.Message{
		{
			ID:            "msg_tool_b",
			Role:          store.RoleTool,
			Content:       "out b",
			ToolCallsJSON: marshalToolMessageMeta("legacy_2", ExecuteCommandToolName),
			Seq:           4,
			CreatedAt:     base.Add(1 * time.Second),
		},
		{
			ID:            "msg_asst_legacy",
			Role:          store.RoleAssistant,
			Content:       "",
			ToolCallsJSON: makeLegacyToolCallsJSON(t, "legacy_1", "legacy_2"),
			Seq:           2,
			CreatedAt:     base.Add(1 * time.Second),
		},
		{
			ID:        "msg_user",
			Role:      store.RoleUser,
			Content:   "hi",
			Seq:       1,
			CreatedAt: base,
		},
		{
			ID:            "msg_tool_a",
			Role:          store.RoleTool,
			Content:       "out a",
			ToolCallsJSON: marshalToolMessageMeta("legacy_1", ExecuteCommandToolName),
			Seq:           3,
			CreatedAt:     base.Add(1 * time.Second),
		},
	}

	if _, err := ValidateForkBoundary(unsorted, "msg_asst_legacy"); !errors.Is(err, ErrInvalidForkBoundary) {
		t.Fatalf("legacy assistant with tool_calls: got %v, want ErrInvalidForkBoundary", err)
	}
	if _, err := ValidateForkBoundary(unsorted, "msg_tool_a"); !errors.Is(err, ErrInvalidForkBoundary) {
		t.Fatalf("legacy mid-batch tool: got %v, want ErrInvalidForkBoundary", err)
	}
	plan, err := ValidateForkBoundary(unsorted, "msg_tool_b")
	if err != nil {
		t.Fatalf("legacy closing tool: unexpected err %v", err)
	}
	if len(plan.Slice) != 4 || plan.Slice[0].ID != "msg_user" || plan.Slice[1].ID != "msg_asst_legacy" || plan.Slice[2].ID != "msg_tool_a" || plan.Slice[3].ID != "msg_tool_b" {
		t.Fatalf("canonical order mismatch: %+v", plan.Slice)
	}
}

func TestValidateForkBoundary_OrphanAndMalformedToolFailClosed(t *testing.T) {
	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

	t.Run("orphaned tool message at boundary rejected", func(t *testing.T) {
		msgs := []store.Message{
			{ID: "m1", Role: store.RoleUser, Content: "hi", Seq: 1, CreatedAt: base},
			{ID: "m2", Role: store.RoleTool, Content: "orphan", ToolCallsJSON: marshalToolMessageMeta("call_ghost", ExecuteCommandToolName), Seq: 2, CreatedAt: base.Add(time.Second)},
		}
		if _, err := ValidateForkBoundary(msgs, "m2"); !errors.Is(err, ErrInvalidForkBoundary) {
			t.Fatalf("got err=%v, want ErrInvalidForkBoundary", err)
		}
	})

	t.Run("malformed assistant tool_calls_json fails closed", func(t *testing.T) {
		msgs := []store.Message{
			{ID: "m1", Role: store.RoleAssistant, Content: "bad", ToolCallsJSON: "{broken", Seq: 1, CreatedAt: base},
		}
		if _, err := ValidateForkBoundary(msgs, "m1"); !errors.Is(err, ErrInvalidForkBoundary) {
			t.Fatalf("got err=%v, want ErrInvalidForkBoundary", err)
		}
	})

	t.Run("later user message cannot mask earlier unclosed tool call", func(t *testing.T) {
		msgs := []store.Message{
			{ID: "m1", Role: store.RoleAssistant, ToolCallsJSON: makeLegacyToolCallsJSON(t, "call_dangling"), Seq: 1, CreatedAt: base},
			{ID: "m2", Role: store.RoleUser, Content: "hello again", Seq: 2, CreatedAt: base.Add(time.Second)},
		}
		if _, err := ValidateForkBoundary(msgs, "m2"); !errors.Is(err, ErrInvalidForkBoundary) {
			t.Fatalf("got err=%v, want ErrInvalidForkBoundary", err)
		}
	})

	t.Run("H-01: orphaned tool before later user/assistant boundary is rejected", func(t *testing.T) {
		msgs := []store.Message{
			{ID: "m1", Role: store.RoleUser, Content: "hi", Seq: 1, CreatedAt: base},
			{ID: "m2_orphan", Role: store.RoleTool, Content: "orphan", ToolCallsJSON: marshalToolMessageMeta("call_ghost", ExecuteCommandToolName), Seq: 2, CreatedAt: base.Add(time.Second)},
			{ID: "m3_user", Role: store.RoleUser, Content: "later normal user", Seq: 3, CreatedAt: base.Add(2 * time.Second)},
			{ID: "m4_asst", Role: store.RoleAssistant, Content: "later normal assistant", ToolCallsJSON: "[]", Seq: 4, CreatedAt: base.Add(3 * time.Second)},
		}
		for _, target := range []string{"m2_orphan", "m3_user", "m4_asst"} {
			if _, err := ValidateForkBoundary(msgs, target); !errors.Is(err, ErrInvalidForkBoundary) {
				t.Fatalf("boundary %s: got err=%v, want ErrInvalidForkBoundary", target, err)
			}
		}
	})

	t.Run("H-01: duplicate tool result for already-closed tool_call_id is rejected at boundary and later messages", func(t *testing.T) {
		msgs := []store.Message{
			{ID: "m1_user", Role: store.RoleUser, Content: "check", Seq: 1, CreatedAt: base},
			{ID: "m2_asst", Role: store.RoleAssistant, ToolCallsJSON: makeLegacyToolCallsJSON(t, "call_once"), Seq: 2, CreatedAt: base.Add(time.Second)},
			{ID: "m3_tool_ok", Role: store.RoleTool, Content: "ok", ToolCallsJSON: marshalToolMessageMeta("call_once", ExecuteCommandToolName), Seq: 3, CreatedAt: base.Add(2 * time.Second)},
			{ID: "m4_tool_dup", Role: store.RoleTool, Content: "dup", ToolCallsJSON: marshalToolMessageMeta("call_once", ExecuteCommandToolName), Seq: 4, CreatedAt: base.Add(3 * time.Second)},
			{ID: "m5_user", Role: store.RoleUser, Content: "continue", Seq: 5, CreatedAt: base.Add(4 * time.Second)},
		}
		if _, err := ValidateForkBoundary(msgs, "m3_tool_ok"); err != nil {
			t.Fatalf("first valid closing tool: unexpected err=%v", err)
		}
		if _, err := ValidateForkBoundary(msgs, "m4_tool_dup"); !errors.Is(err, ErrInvalidForkBoundary) {
			t.Fatalf("duplicate closed tool boundary: got err=%v, want ErrInvalidForkBoundary", err)
		}
		if _, err := ValidateForkBoundary(msgs, "m5_user"); !errors.Is(err, ErrInvalidForkBoundary) {
			t.Fatalf("user after duplicate closed tool: got err=%v, want ErrInvalidForkBoundary", err)
		}
	})

	t.Run("H-01: tool message missing tool_call_id or empty tool_result block poisons prefix", func(t *testing.T) {
		msgsMissingID := []store.Message{
			{ID: "m1_user", Role: store.RoleUser, Content: "hi", Seq: 1, CreatedAt: base},
			{ID: "m2_tool_empty", Role: store.RoleTool, Content: "no id", ToolCallsJSON: "{}", Seq: 2, CreatedAt: base.Add(time.Second)},
			{ID: "m3_user", Role: store.RoleUser, Content: "after", Seq: 3, CreatedAt: base.Add(2 * time.Second)},
		}
		if _, err := ValidateForkBoundary(msgsMissingID, "m3_user"); !errors.Is(err, ErrInvalidForkBoundary) {
			t.Fatalf("missing tool_call_id in prefix: got err=%v, want ErrInvalidForkBoundary", err)
		}

		msgsEmptyBlockID := []store.Message{
			{ID: "m1_user", Role: store.RoleUser, Content: "hi", Seq: 1, CreatedAt: base},
			{ID: "m2_asst", Role: store.RoleAssistant, ToolCallsJSON: makeLegacyToolCallsJSON(t, "call_1"), Seq: 2, CreatedAt: base.Add(time.Second)},
			{
				ID:   "m3_tool_bad_block",
				Role: store.RoleTool,
				BlocksJSON: makeTestBlocksJSON(t, []wire.ContentBlock{
					{Type: wire.BlockTypeToolResult, ToolCallID: "call_1", ToolResultText: "ok"},
					{Type: wire.BlockTypeToolResult, ToolCallID: "", ToolResultText: "empty id"},
				}),
				Seq:       3,
				CreatedAt: base.Add(2 * time.Second),
			},
			{ID: "m4_user", Role: store.RoleUser, Content: "after", Seq: 4, CreatedAt: base.Add(3 * time.Second)},
		}
		if _, err := ValidateForkBoundary(msgsEmptyBlockID, "m4_user"); !errors.Is(err, ErrInvalidForkBoundary) {
			t.Fatalf("empty tool_result block id: got err=%v, want ErrInvalidForkBoundary", err)
		}
	})

	t.Run("H-01: assistant declaring duplicate tool_call_id is rejected", func(t *testing.T) {
		msgs := []store.Message{
			{ID: "m1_user", Role: store.RoleUser, Content: "hi", Seq: 1, CreatedAt: base},
			{ID: "m2_asst_dup", Role: store.RoleAssistant, ToolCallsJSON: makeLegacyToolCallsJSON(t, "call_dup", "call_dup"), Seq: 2, CreatedAt: base.Add(time.Second)},
			{ID: "m3_tool_1", Role: store.RoleTool, ToolCallsJSON: marshalToolMessageMeta("call_dup", ExecuteCommandToolName), Seq: 3, CreatedAt: base.Add(2 * time.Second)},
			{ID: "m4_tool_2", Role: store.RoleTool, ToolCallsJSON: marshalToolMessageMeta("call_dup", ExecuteCommandToolName), Seq: 4, CreatedAt: base.Add(3 * time.Second)},
		}
		if _, err := ValidateForkBoundary(msgs, "m4_tool_2"); !errors.Is(err, ErrInvalidForkBoundary) {
			t.Fatalf("duplicate assistant tool_call_id: got err=%v, want ErrInvalidForkBoundary", err)
		}
	})
}

func TestComputeForkSnapshotState(t *testing.T) {
	baseMeta := PromptSnapshotMeta{
		Version:               1,
		GlobalContextHash:     "hash_global_ctx",
		KnownNodes:            map[string]string{"node_a": "hash_node_a"},
		SkillsIndexHash:       "hash_skills",
		SkillsToolEnabled:     true,
		SubagentToolEnabled:   true,
		RollupCutoffMessageID: "msg_4",
	}
	baseMetaJSON := MarshalPromptSnapshotMeta(baseMeta)

	allSlice := []store.Message{
		{ID: "msg_1", Role: store.RoleUser},
		{ID: "msg_2", Role: store.RoleAssistant},
		{ID: "msg_3", Role: store.RoleUser},
		{ID: "msg_4", Role: store.RoleAssistant},
		{ID: "msg_5", Role: store.RoleUser},
	}
	idMapAll := map[string]string{
		"msg_1": "new_1",
		"msg_2": "new_2",
		"msg_3": "new_3",
		"msg_4": "new_4",
		"msg_5": "new_5",
	}

	t.Run("no rollup on source session keeps L0 snapshot and sets RollupPreserved=false", func(t *testing.T) {
		metaNoRollup := baseMeta
		metaNoRollup.RollupCutoffMessageID = ""
		src := &store.Session{
			ID:                     "sess_src",
			SystemPromptSnapshot:   "L0 frozen prompt",
			PromptSnapshotMetaJSON: MarshalPromptSnapshotMeta(metaNoRollup),
		}
		got := ComputeForkSnapshotState(src, allSlice[:3], idMapAll)
		if got.RollupPreserved {
			t.Fatalf("expected RollupPreserved=false when source has no rollup")
		}
		if got.SystemPromptSnapshot != "L0 frozen prompt" {
			t.Fatalf("SystemPromptSnapshot = %q, want L0 frozen prompt", got.SystemPromptSnapshot)
		}
		if got.RollupAnchorMessageID != "" || got.RollupSummaryText != "" {
			t.Fatalf("expected empty rollup fields, got anchor=%q summary=%q", got.RollupAnchorMessageID, got.RollupSummaryText)
		}
		parsed := ParsePromptSnapshotMeta(got.PromptSnapshotMetaJSON)
		if !parsed.SkillsToolEnabled || !parsed.SubagentToolEnabled || parsed.GlobalContextHash != "hash_global_ctx" || parsed.RollupCutoffMessageID != "" {
			t.Fatalf("unexpected meta: %+v", parsed)
		}
	})

	t.Run("fork after rollup anchor preserves rollup and remaps anchor and cutoff IDs", func(t *testing.T) {
		src := &store.Session{
			ID:                     "sess_src",
			SystemPromptSnapshot:   "L0 frozen prompt v2",
			PromptSnapshotMetaJSON: baseMetaJSON,
			RollupAnchorMessageID:  "msg_3",
			RollupSummaryText:      "## 1. 排查目标与故障现象\n历史摘要",
		}
		got := ComputeForkSnapshotState(src, allSlice, idMapAll)
		if !got.RollupPreserved {
			t.Fatalf("expected RollupPreserved=true when rollup anchor is in slice")
		}
		if got.SystemPromptSnapshot != src.SystemPromptSnapshot {
			t.Fatalf("SystemPromptSnapshot mismatch")
		}
		if got.RollupAnchorMessageID != "new_3" {
			t.Fatalf("RollupAnchorMessageID = %q, want new_3", got.RollupAnchorMessageID)
		}
		if got.RollupSummaryText != src.RollupSummaryText {
			t.Fatalf("RollupSummaryText mismatch")
		}
		parsed := ParsePromptSnapshotMeta(got.PromptSnapshotMetaJSON)
		if parsed.RollupCutoffMessageID != "new_4" {
			t.Fatalf("RollupCutoffMessageID = %q, want new_4", parsed.RollupCutoffMessageID)
		}
		if !parsed.SkillsToolEnabled || !parsed.SubagentToolEnabled || parsed.KnownNodes["node_a"] != "hash_node_a" {
			t.Fatalf("capability flags or known nodes lost: %+v", parsed)
		}
	})

	t.Run("fork at anchor before cutoff preserves rollup and clears unmapped cutoff", func(t *testing.T) {
		src := &store.Session{
			ID:                     "sess_src",
			SystemPromptSnapshot:   "L0 frozen prompt v2",
			PromptSnapshotMetaJSON: baseMetaJSON,
			RollupAnchorMessageID:  "msg_3",
			RollupSummaryText:      "summary",
		}
		partialMap := map[string]string{
			"msg_1": "new_1",
			"msg_2": "new_2",
			"msg_3": "new_3",
		}
		got := ComputeForkSnapshotState(src, allSlice[:3], partialMap)
		if !got.RollupPreserved || got.RollupAnchorMessageID != "new_3" {
			t.Fatalf("expected RollupPreserved=true and anchor new_3, got %+v", got)
		}
		parsed := ParsePromptSnapshotMeta(got.PromptSnapshotMetaJSON)
		if parsed.RollupCutoffMessageID != "" {
			t.Fatalf("expected unmapped cutoff to be cleared (never leak source msg_4), got %q", parsed.RollupCutoffMessageID)
		}
	})

	t.Run("backtrack fork before rollup anchor clears rollup summary and anchor while keeping L0", func(t *testing.T) {
		src := &store.Session{
			ID:                     "sess_src",
			SystemPromptSnapshot:   "L0 frozen prompt v2",
			PromptSnapshotMetaJSON: baseMetaJSON,
			RollupAnchorMessageID:  "msg_3",
			RollupSummaryText:      "## Future conclusions that must not leak",
		}
		earlyMap := map[string]string{
			"msg_1": "new_1",
			"msg_2": "new_2",
		}
		got := ComputeForkSnapshotState(src, allSlice[:2], earlyMap)
		if got.RollupPreserved {
			t.Fatalf("expected RollupPreserved=false when backtracking before rollup anchor")
		}
		if got.SystemPromptSnapshot != src.SystemPromptSnapshot {
			t.Fatalf("L0 SystemPromptSnapshot must be preserved")
		}
		if got.RollupAnchorMessageID != "" {
			t.Fatalf("RollupAnchorMessageID = %q, want empty", got.RollupAnchorMessageID)
		}
		if got.RollupSummaryText != "" {
			t.Fatalf("RollupSummaryText = %q, want empty", got.RollupSummaryText)
		}
		parsed := ParsePromptSnapshotMeta(got.PromptSnapshotMetaJSON)
		if parsed.RollupCutoffMessageID != "" {
			t.Fatalf("RollupCutoffMessageID = %q, want empty", parsed.RollupCutoffMessageID)
		}
		if !parsed.SkillsToolEnabled || !parsed.SubagentToolEnabled || parsed.GlobalContextHash != "hash_global_ctx" || parsed.KnownNodes["node_a"] != "hash_node_a" {
			t.Fatalf("L0 capability flags/metadata must be preserved on backtrack fork: %+v", parsed)
		}
	})
}
