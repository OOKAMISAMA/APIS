package ai

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
	"github.com/OOKAMISAMA/APIS/internal/server/guard"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

func TestExtractReasoningFromBlocksJSON_MultiProviderAndRedaction(t *testing.T) {
	mustMarshal := func(t *testing.T, blocks []wire.ContentBlock, origin *wire.MessageOrigin) string {
		t.Helper()
		raw, err := marshalMessageBlocks(blocks, origin)
		if err != nil {
			t.Fatalf("marshalMessageBlocks: %v", err)
		}
		return raw
	}

	tests := []struct {
		name           string
		blocksJSON     string
		want           string
		forbiddenParts []string
	}{
		{
			name:       "empty_and_invalid_inputs",
			blocksJSON: "",
			want:       "",
		},
		{
			name:       "empty_json_object",
			blocksJSON: "{}",
			want:       "",
		},
		{
			name:       "null_json",
			blocksJSON: "null",
			want:       "",
		},
		{
			name:       "malformed_json",
			blocksJSON: "{not-json",
			want:       "",
		},
		{
			name: "whitespace_only_thinking_omitted",
			blocksJSON: mustMarshal(t, []wire.ContentBlock{
				{
					Type:              wire.BlockTypeThinking,
					Thinking:          "   \n\t  ",
					ThinkingSignature: "reasoning_content",
				},
				{
					Type: wire.BlockTypeText,
					Text: "Final answer",
				},
			}, &wire.MessageOrigin{
				ProviderType: store.ProviderTypeDeepSeek,
				WireAPI:      store.WireAPIOpenAIChat,
				ModelID:      "deepseek-reasoner",
			}),
			want:           "",
			forbiddenParts: []string{"reasoning_content", "Final answer"},
		},
		{
			name: "deepseek_openai_chat_thinking_strips_signature",
			blocksJSON: mustMarshal(t, []wire.ContentBlock{
				{
					Type:              wire.BlockTypeThinking,
					Thinking:          "1. 检查端口监听\n2. 核对错误日志",
					ThinkingSignature: "reasoning_content",
				},
				{
					Type: wire.BlockTypeText,
					Text: "服务状态正常。",
				},
			}, &wire.MessageOrigin{
				ProviderType: store.ProviderTypeDeepSeek,
				WireAPI:      store.WireAPIOpenAIChat,
				ModelID:      "deepseek-reasoner",
			}),
			want:           "1. 检查端口监听\n2. 核对错误日志",
			forbiddenParts: []string{"reasoning_content", "服务状态正常"},
		},
		{
			name: "anthropic_skips_redacted_thinking_and_signatures",
			blocksJSON: mustMarshal(t, []wire.ContentBlock{
				{
					Type:              wire.BlockTypeThinking,
					Thinking:          "Step A: inspect nginx upstream",
					ThinkingSignature: "anth_sig_secret_123456",
				},
				{
					Type:              wire.BlockTypeThinking,
					Thinking:          "SHOULD_NEVER_LEAK_REDACTED_TEXT",
					Redacted:          true,
					ThinkingSignature: "anth_redacted_ciphertext_abcdef",
				},
				{
					Type:              wire.BlockTypeThinking,
					Thinking:          "Step B: verify systemd status",
					ThinkingSignature: "anth_sig_secret_789012",
				},
				{
					Type: wire.BlockTypeText,
					Text: "Done",
				},
			}, &wire.MessageOrigin{
				ProviderType: store.ProviderTypeClaude,
				WireAPI:      store.WireAPIAnthropicMessages,
				ModelID:      "claude-sonnet-4-6",
			}),
			want: "Step A: inspect nginx upstream\n\nStep B: verify systemd status",
			forbiddenParts: []string{
				"anth_sig_secret_123456",
				"anth_sig_secret_789012",
				"anth_redacted_ciphertext_abcdef",
				"SHOULD_NEVER_LEAK_REDACTED_TEXT",
			},
		},
		{
			name: "anthropic_redacted_only_returns_empty",
			blocksJSON: mustMarshal(t, []wire.ContentBlock{
				{
					Type:              wire.BlockTypeThinking,
					Redacted:          true,
					ThinkingSignature: "anth_redacted_only_blob",
				},
				{
					Type: wire.BlockTypeText,
					Text: "Visible text",
				},
			}, nil),
			want:           "",
			forbiddenParts: []string{"anth_redacted_only_blob"},
		},
		{
			name: "openai_responses_encrypted_only_returns_empty",
			blocksJSON: mustMarshal(t, []wire.ContentBlock{
				{
					Type:              wire.BlockTypeThinking,
					Thinking:          "",
					ThinkingSignature: `{"type":"reasoning","id":"rs_123","encrypted_content":"gAAAAAB_SECRET_CIPHERTEXT"}`,
				},
				{
					Type:          wire.BlockTypeText,
					Text:          "Response body",
					TextSignature: `{"v":1,"id":"msg_123","phase":"final_answer"}`,
				},
			}, &wire.MessageOrigin{
				ProviderType: store.ProviderTypeCodex,
				WireAPI:      store.WireAPIOpenAIResponses,
				ModelID:      "gpt-5-codex",
			}),
			want:           "",
			forbiddenParts: []string{"encrypted_content", "gAAAAAB_SECRET_CIPHERTEXT", "rs_123"},
		},
		{
			name: "openai_responses_summary_extracts_summary_without_encrypted_blob",
			blocksJSON: mustMarshal(t, []wire.ContentBlock{
				{
					Type:              wire.BlockTypeThinking,
					Thinking:          "Checking database latency spike.\n\n",
					ThinkingSignature: `{"type":"reasoning","id":"rs_456","encrypted_content":"gAAAAAB_HIDDEN_BLOB"}`,
				},
				{
					Type:              wire.BlockTypeThinking,
					Thinking:          "Comparing pg_stat_activity locks.",
					ThinkingSignature: `{"type":"reasoning","id":"rs_789","encrypted_content":"gAAAAAB_HIDDEN_BLOB_2"}`,
				},
			}, &wire.MessageOrigin{
				ProviderType: store.ProviderTypeOpenAI,
				WireAPI:      store.WireAPIOpenAIResponses,
				ModelID:      "o3",
			}),
			want:           "Checking database latency spike.\n\nComparing pg_stat_activity locks.",
			forbiddenParts: []string{"encrypted_content", "gAAAAAB_HIDDEN_BLOB", "rs_456"},
		},
		{
			name: "gemini_thought_part_and_tool_call_strips_thought_signatures",
			blocksJSON: mustMarshal(t, []wire.ContentBlock{
				{
					Type:              wire.BlockTypeThinking,
					Thinking:          "Need to inspect disk space first.",
					ThinkingSignature: "YWJjZGVmZ2g=",
				},
				{
					Type:             wire.BlockTypeToolCall,
					ToolCallID:       "gcall_1",
					ToolName:         ExecuteCommandToolName,
					Arguments:        `{"node_id":"node-1","command":"df -h","reason":"disk"}`,
					ThoughtSignature: "MTIzNDU2Nzg=",
				},
			}, &wire.MessageOrigin{
				ProviderType: store.ProviderTypeGemini,
				WireAPI:      store.WireAPIGeminiGenerate,
				ModelID:      "gemini-2.5-pro",
			}),
			want:           "Need to inspect disk space first.",
			forbiddenParts: []string{"YWJjZGVmZ2g=", "MTIzNDU2Nzg=", "gcall_1"},
		},
		{
			name: "ollama_thinking_extracted_cleanly",
			blocksJSON: mustMarshal(t, []wire.ContentBlock{
				{
					Type:     wire.BlockTypeThinking,
					Thinking: "Analyzing journalctl output...",
				},
				{
					Type: wire.BlockTypeText,
					Text: "Root cause found.",
				},
			}, &wire.MessageOrigin{
				ProviderType: store.ProviderTypeOllamaPro,
				WireAPI:      store.WireAPIOllamaChat,
				ModelID:      "qwen3:32b",
			}),
			want:           "Analyzing journalctl output...",
			forbiddenParts: []string{"Root cause found."},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ExtractReasoningFromBlocksJSON(tc.blocksJSON)
			if got != tc.want {
				t.Fatalf("ExtractReasoningFromBlocksJSON() = %q, want %q", got, tc.want)
			}
			for _, forbidden := range tc.forbiddenParts {
				if strings.Contains(got, forbidden) {
					t.Fatalf("extracted reasoning unexpectedly leaked %q in %q", forbidden, got)
				}
			}
		})
	}
}

type scriptUnifiedLLM struct {
	step int
	fn   func(step int, req wire.ChatRequest, onEvent func(wire.StreamEvent)) (*wire.ChatResponse, error)
}

func (s *scriptUnifiedLLM) StreamChat(_ context.Context, req wire.ChatRequest, onEvent func(wire.StreamEvent)) (*wire.ChatResponse, error) {
	s.step++
	return s.fn(s.step, req, onEvent)
}

func (s *scriptUnifiedLLM) TestConnection(_ context.Context) (*wire.ConnectionTestResult, error) {
	return &wire.ConnectionTestResult{OK: true, ToolCallingSupported: true}, nil
}

func TestOrchestrator_ReasoningPersistenceAndSSEConsistency(t *testing.T) {
	st := setupTestStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 8, 0, 0, 0, time.UTC)

	const nodeID = "node-reason-1"
	const sessID = "sess-reason-1"

	if err := st.Nodes().Create(ctx, &store.Node{
		ID:          nodeID,
		Name:        "app-01",
		SecretHash:  "hash",
		Status:      store.NodeStatusOnline,
		ConnectMode: protocol.ConnectModeDirect,
		CreatedAt:   now,
	}); err != nil {
		t.Fatalf("create node: %v", err)
	}
	if err := st.Sessions().Create(ctx, &store.Session{
		ID:        sessID,
		Title:     "Reasoning Consistency",
		CreatedAt: now,
		UpdatedAt: now,
	}); err != nil {
		t.Fatalf("create session: %v", err)
	}
	if err := st.Sessions().AddNode(ctx, &store.SessionNode{
		SessionID:  sessID,
		NodeID:     nodeID,
		ColorToken: "blue",
		AddedAt:    now,
	}); err != nil {
		t.Fatalf("bind node: %v", err)
	}

	disp := newMockDispatcher()
	disp.SetNodeOnline(nodeID, "")
	disp.handlerFn = func(_ context.Context, _ string, req protocol.ExecReqPayload, _ hub.TaskHandler) execBehavior {
		return execBehavior{
			chunks: []string{"nginx active (running)\n"},
			result: hub.TaskResult{
				TaskID:     req.TaskID,
				Status:     string(protocol.ExecStatusCompleted),
				ExitCode:   0,
				DurationMS: 45,
			},
		}
	}

	llm := &scriptUnifiedLLM{
		fn: func(step int, _ wire.ChatRequest, onEvent func(wire.StreamEvent)) (*wire.ChatResponse, error) {
			if step == 1 {
				// Tool-call-only intermediate turn with thinking + signature (no visible text).
				if onEvent != nil {
					onEvent(wire.StreamEvent{Type: wire.StreamEventThinkingDelta, ThinkDelta: "先检查 nginx 运行状态"})
				}
				return &wire.ChatResponse{
					ID:    "resp_step_1",
					Model: "claude-sonnet-4-6",
					Blocks: []wire.ContentBlock{
						{
							Type:              wire.BlockTypeThinking,
							Thinking:          "先检查 nginx 运行状态",
							ThinkingSignature: "sig_step1_opaque",
						},
						{
							Type:       wire.BlockTypeToolCall,
							ToolCallID: "toolu_1",
							ToolName:   ExecuteCommandToolName,
							Arguments:  `{"node_id":"node-reason-1","command":"systemctl status nginx","reason":"check nginx"}`,
						},
					},
					StopReason: wire.StopReasonToolUse,
					Origin: wire.MessageOrigin{
						ProviderType: store.ProviderTypeClaude,
						WireAPI:      store.WireAPIAnthropicMessages,
						ModelID:      "claude-sonnet-4-6",
					},
				}, nil
			}

			// Final text reply turn with readable thinking + redacted thinking block.
			if onEvent != nil {
				onEvent(wire.StreamEvent{Type: wire.StreamEventThinkingDelta, ThinkDelta: "nginx 状态正常，整理最终结论"})
				onEvent(wire.StreamEvent{Type: wire.StreamEventTextDelta, TextDelta: "Nginx 服务当前运行正常。"})
			}
			return &wire.ChatResponse{
				ID:    "resp_step_2",
				Model: "claude-sonnet-4-6",
				Blocks: []wire.ContentBlock{
					{
						Type:              wire.BlockTypeThinking,
						Thinking:          "nginx 状态正常，整理最终结论",
						ThinkingSignature: "sig_step2_opaque",
					},
					{
						Type:              wire.BlockTypeThinking,
						Redacted:          true,
						ThinkingSignature: "redacted_cipher_never_expose",
					},
					{
						Type: wire.BlockTypeText,
						Text: "Nginx 服务当前运行正常。",
					},
				},
				StopReason: wire.StopReasonStop,
				Origin: wire.MessageOrigin{
					ProviderType: store.ProviderTypeClaude,
					WireAPI:      store.WireAPIAnthropicMessages,
					ModelID:      "claude-sonnet-4-6",
				},
			}, nil
		},
	}

	tick := 0
	orch, err := NewOrchestrator(OrchestratorConfig{
		Store:            st,
		Dispatcher:       disp,
		Guard:            guard.NewDefault(),
		UnifiedLLMClient: llm,
		Now: func() time.Time {
			tick++
			return now.Add(time.Duration(tick) * time.Second)
		},
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	defer orch.Close()

	var assistantEvents []Event
	res, err := orch.RunTurn(ctx, sessID, "检查 nginx 状态", RunOptions{
		EventSink: func(ev Event) {
			if ev.Type == EventAssistantMessage {
				assistantEvents = append(assistantEvents, ev)
			}
		},
	})
	if err != nil {
		t.Fatalf("RunTurn failed: %v", err)
	}
	if res.Status != RunStatusCompleted {
		t.Fatalf("unexpected run status: %s", res.Status)
	}
	if len(assistantEvents) != 2 {
		t.Fatalf("expected 2 assistant_message events, got %d", len(assistantEvents))
	}

	msgs, err := st.Messages().ListBySession(ctx, sessID)
	if err != nil {
		t.Fatalf("ListBySession: %v", err)
	}
	var assistantMsgs []*store.Message
	for _, m := range msgs {
		if m.Role == store.RoleAssistant {
			assistantMsgs = append(assistantMsgs, m)
		}
	}
	if len(assistantMsgs) != 2 {
		t.Fatalf("expected 2 persisted assistant messages, got %d", len(assistantMsgs))
	}

	// Step 1: tool-call-only turn persisted BlocksJSON + emitted consistent reasoning_content
	if assistantMsgs[0].Content != "" {
		t.Fatalf("step 1 expected empty visible content, got %q", assistantMsgs[0].Content)
	}
	step1Extracted := ExtractReasoningFromBlocksJSON(assistantMsgs[0].BlocksJSON)
	if step1Extracted != "先检查 nginx 运行状态" {
		t.Fatalf("step 1 extracted reasoning = %q", step1Extracted)
	}
	if assistantEvents[0].ReasoningContent != step1Extracted {
		t.Fatalf("step 1 SSE reasoning %q != persisted %q", assistantEvents[0].ReasoningContent, step1Extracted)
	}

	// Step 2: text turn persisted BOTH readable + redacted thinking blocks for replay,
	// while SSE + extracted reasoning_content only expose readable thinking.
	step2Extracted := ExtractReasoningFromBlocksJSON(assistantMsgs[1].BlocksJSON)
	if step2Extracted != "nginx 状态正常，整理最终结论" {
		t.Fatalf("step 2 extracted reasoning = %q", step2Extracted)
	}
	if assistantEvents[1].ReasoningContent != step2Extracted {
		t.Fatalf("step 2 SSE reasoning %q != persisted %q", assistantEvents[1].ReasoningContent, step2Extracted)
	}
	if strings.Contains(assistantEvents[1].ReasoningContent, "redacted_cipher_never_expose") ||
		strings.Contains(assistantEvents[1].ReasoningContent, "sig_step2_opaque") {
		t.Fatalf("step 2 SSE reasoning leaked secret metadata: %q", assistantEvents[1].ReasoningContent)
	}

	// Verify redacted block & signature were preserved verbatim inside BlocksJSON for upstream replay.
	var env wire.MessageBlocksEnvelope
	if err := json.Unmarshal([]byte(assistantMsgs[1].BlocksJSON), &env); err != nil {
		t.Fatalf("unmarshal step 2 BlocksJSON: %v", err)
	}
	if len(env.Blocks) != 3 {
		t.Fatalf("expected 3 raw blocks preserved in BlocksJSON, got %d", len(env.Blocks))
	}
	if !env.Blocks[1].Redacted || env.Blocks[1].ThinkingSignature != "redacted_cipher_never_expose" {
		t.Fatalf("redacted thinking block was unexpectedly altered: %+v", env.Blocks[1])
	}
}
