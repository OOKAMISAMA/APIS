package wire

import (
	"regexp"
	"strings"
	"testing"

	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

func TestTransformMessages_SameOriginPreservesThinkingAndSignatures(t *testing.T) {
	origin := &MessageOrigin{
		ProviderType: store.ProviderTypeGemini,
		WireAPI:      store.WireAPIGeminiGenerate,
		ModelID:      "gemini-2.5-pro",
		ResponseID:   "resp_1",
	}
	input := []UnifiedMessage{
		{
			Role: RoleUser,
			Blocks: []ContentBlock{
				{Type: BlockTypeText, Text: "check disk"},
			},
		},
		{
			Role:   RoleAssistant,
			Origin: origin,
			Blocks: []ContentBlock{
				{Type: BlockTypeThinking, Thinking: "plan df -h", ThinkingSignature: "dGhvdWdodC1zaWc="},
				{Type: BlockTypeText, Text: "Checking disk", TextSignature: "dGV4dC1zaWc="},
				{
					Type:             BlockTypeToolCall,
					ToolCallID:       "gcall_1",
					ToolName:         "execute_command",
					Arguments:        `{"node_id":"n1","command":"df -h"}`,
					ThoughtSignature: "ZmMtc2ln",
				},
			},
		},
		{
			Role: RoleToolResult,
			Blocks: []ContentBlock{
				{Type: BlockTypeToolResult, ToolCallID: "gcall_1", ToolName: "execute_command", ToolResultText: "10% used"},
			},
		},
	}

	got := TransformMessages(input, TransformTarget{
		ProviderType: store.ProviderTypeGemini,
		WireAPI:      store.WireAPIGeminiGenerate,
		ModelID:      "gemini-2.5-pro",
	})

	if len(got) != 3 {
		t.Fatalf("expected 3 messages, got %d", len(got))
	}
	asst := got[1]
	if asst.Origin == nil || asst.Origin.ResponseID != "resp_1" {
		t.Fatalf("expected same-origin metadata preserved, got %+v", asst.Origin)
	}
	if len(asst.Blocks) != 3 {
		t.Fatalf("expected all 3 blocks preserved, got %d", len(asst.Blocks))
	}
	if asst.Blocks[0].Type != BlockTypeThinking || asst.Blocks[0].ThinkingSignature != "dGhvdWdodC1zaWc=" {
		t.Fatalf("thinking block mutated: %+v", asst.Blocks[0])
	}
	if asst.Blocks[1].TextSignature != "dGV4dC1zaWc=" {
		t.Fatalf("text signature lost: %+v", asst.Blocks[1])
	}
	if asst.Blocks[2].ToolCallID != "gcall_1" || asst.Blocks[2].ThoughtSignature != "ZmMtc2ln" {
		t.Fatalf("tool call mutated: %+v", asst.Blocks[2])
	}
	// Verify input slice was not mutated even when modifying output.
	got[1].Blocks[0].Thinking = "mutated"
	if input[1].Blocks[0].Thinking != "plan df -h" {
		t.Fatalf("TransformMessages mutated caller input slice")
	}
}

func TestTransformMessages_CrossOriginStripsSignaturesAndNormalizesToolCallIDs(t *testing.T) {
	anthropicIDRe := regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

	tests := []struct {
		name           string
		rawCallID      string
		target         TransformTarget
		validateCallID func(t *testing.T, id string)
	}{
		{
			name:      "responses pipe ID to anthropic",
			rawCallID: "call_abc123|fc_item999",
			target: TransformTarget{
				ProviderType: store.ProviderTypeClaude,
				WireAPI:      store.WireAPIAnthropicMessages,
				ModelID:      "claude-sonnet-4-6",
			},
			validateCallID: func(t *testing.T, id string) {
				if !anthropicIDRe.MatchString(id) {
					t.Fatalf("anthropic tool_call_id %q does not match ^[a-zA-Z0-9_-]{1,64}$", id)
				}
				if strings.Contains(id, "|") {
					t.Fatalf("expected pipe removed from anthropic id, got %q", id)
				}
			},
		},
		{
			name:      "long responses pipe ID to openai_chat <= 40 chars",
			rawCallID: "call_very_long_identifier_exceeding_forty_characters_123456|fc_item999",
			target: TransformTarget{
				ProviderType: store.ProviderTypeOpenAI,
				WireAPI:      store.WireAPIOpenAIChat,
				ModelID:      "gpt-4o",
			},
			validateCallID: func(t *testing.T, id string) {
				if len(id) == 0 || len(id) > 40 {
					t.Fatalf("expected openai_chat id len in 1..40, got len=%d (%q)", len(id), id)
				}
				if strings.Contains(id, "|") {
					t.Fatalf("expected pipe stripped for openai_chat, got %q", id)
				}
			},
		},
		{
			name:      "short responses pipe ID unwraps call segment for openai_chat",
			rawCallID: "call_short_42|fc_item999",
			target: TransformTarget{
				ProviderType: store.ProviderTypeOpenAI,
				WireAPI:      store.WireAPIOpenAIChat,
				ModelID:      "gpt-4o",
			},
			validateCallID: func(t *testing.T, id string) {
				if id != "call_short_42" {
					t.Fatalf("expected call_short_42, got %q", id)
				}
			},
		},
		{
			name:      "anthropic ID to openai_responses synthesizes fc_ item_id",
			rawCallID: "toolu_01XYZ",
			target: TransformTarget{
				ProviderType: store.ProviderTypeOpenAI,
				WireAPI:      store.WireAPIOpenAIResponses,
				ModelID:      "gpt-5.4",
			},
			validateCallID: func(t *testing.T, id string) {
				parts := strings.Split(id, "|")
				if len(parts) != 2 {
					t.Fatalf("expected call_id|item_id, got %q", id)
				}
				if parts[0] != "toolu_01XYZ" {
					t.Fatalf("expected call_id preserved as toolu_01XYZ, got %q", parts[0])
				}
				if !strings.HasPrefix(parts[1], "fc_") || len(parts[1]) > 64 {
					t.Fatalf("expected item_id starting with fc_ and len<=64, got %q", parts[1])
				}
			},
		},
		{
			name:      "illegal chars to gemini",
			rawCallID: "call:foo/bar.baz 123",
			target: TransformTarget{
				ProviderType: store.ProviderTypeGemini,
				WireAPI:      store.WireAPIGeminiGenerate,
				ModelID:      "gemini-3-flash-preview",
			},
			validateCallID: func(t *testing.T, id string) {
				if !anthropicIDRe.MatchString(id) {
					t.Fatalf("gemini tool_call_id %q invalid", id)
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			input := []UnifiedMessage{
				{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "diagnose"}}},
				{
					Role: RoleAssistant,
					Origin: &MessageOrigin{
						ProviderType: store.ProviderTypeCodex,
						WireAPI:      store.WireAPIOpenAIResponses,
						ModelID:      "gpt-5.4",
					},
					Blocks: []ContentBlock{
						{Type: BlockTypeThinking, Thinking: "secret thought", ThinkingSignature: `{"encrypted_content":"abc"}`},
						{Type: BlockTypeThinking, Redacted: true, ThinkingSignature: "opaque-redacted"},
						{Type: BlockTypeText, Text: "running", TextSignature: `{"v":1,"id":"msg_1"}`},
						{
							Type:             BlockTypeToolCall,
							ToolCallID:       tc.rawCallID,
							ToolName:         "execute_command",
							Arguments:        `{"node_id":"n1","command":"uptime"}`,
							ThoughtSignature: "gemini-sig",
						},
					},
				},
				{
					Role: RoleToolResult,
					Blocks: []ContentBlock{
						{Type: BlockTypeToolResult, ToolCallID: tc.rawCallID, ToolName: "execute_command", ToolResultText: "up 3 days"},
					},
				},
			}

			got := TransformMessages(input, tc.target)
			if len(got) != 3 {
				t.Fatalf("expected 3 messages, got %d", len(got))
			}

			asst := got[1]
			if asst.Origin != nil {
				t.Fatalf("expected cross-origin assistant Origin cleared, got %+v", asst.Origin)
			}
			if len(asst.Blocks) != 2 {
				t.Fatalf("expected thinking blocks dropped leaving 2 blocks, got %d: %+v", len(asst.Blocks), asst.Blocks)
			}
			if asst.Blocks[0].Type != BlockTypeText || asst.Blocks[0].TextSignature != "" {
				t.Fatalf("expected text signature stripped, got %+v", asst.Blocks[0])
			}
			if asst.Blocks[1].Type != BlockTypeToolCall || asst.Blocks[1].ThoughtSignature != "" {
				t.Fatalf("expected tool call thought signature stripped, got %+v", asst.Blocks[1])
			}
			normID := asst.Blocks[1].ToolCallID
			tc.validateCallID(t, normID)

			// Verify ToolResult ToolCallID was synchronized with normalized ToolCallID.
			resMsg := got[2]
			if len(resMsg.Blocks) != 1 || resMsg.Blocks[0].Type != BlockTypeToolResult {
				t.Fatalf("unexpected tool result message: %+v", resMsg)
			}
			if resMsg.Blocks[0].ToolCallID != normID {
				t.Fatalf("tool_result tool_call_id %q != normalized tool_call id %q", resMsg.Blocks[0].ToolCallID, normID)
			}
		})
	}
}

func TestTransformMessages_DeepSeekTurnBoundary(t *testing.T) {
	dsOrigin := &MessageOrigin{
		ProviderType: store.ProviderTypeDeepSeek,
		WireAPI:      store.WireAPIOpenAIChat,
		ModelID:      "deepseek-reasoner",
	}

	input := []UnifiedMessage{
		// Turn 1 (historical, index < lastUserIdx)
		{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "check cpu"}}},
		{
			Role:   RoleAssistant,
			Origin: dsOrigin,
			Blocks: []ContentBlock{
				{Type: BlockTypeThinking, Thinking: "old turn step 1 reasoning", ThinkingSignature: "reasoning_content"},
				{Type: BlockTypeToolCall, ToolCallID: "call_old_1", ToolName: "execute_command", Arguments: `{"command":"top -bn1"}`},
			},
		},
		{
			Role: RoleToolResult,
			Blocks: []ContentBlock{
				{Type: BlockTypeToolResult, ToolCallID: "call_old_1", ToolName: "execute_command", ToolResultText: "cpu 5%"},
			},
		},
		{
			Role:   RoleAssistant,
			Origin: dsOrigin,
			Blocks: []ContentBlock{
				{Type: BlockTypeThinking, Thinking: "old turn final reasoning", ThinkingSignature: "reasoning_content"},
				{Type: BlockTypeText, Text: "CPU looks fine."},
			},
		},
		// Turn 2 (current turn starts at lastUserIdx = 4)
		{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "now check memory"}}},
		{
			Role:   RoleAssistant,
			Origin: dsOrigin,
			Blocks: []ContentBlock{
				{Type: BlockTypeThinking, Thinking: "current turn step 1 reasoning", ThinkingSignature: "reasoning_content"},
				{Type: BlockTypeToolCall, ToolCallID: "call_cur_1", ToolName: "execute_command", Arguments: `{"command":"free -m"}`},
			},
		},
		{
			Role: RoleToolResult,
			Blocks: []ContentBlock{
				{Type: BlockTypeToolResult, ToolCallID: "call_cur_1", ToolName: "execute_command", ToolResultText: "mem 50%"},
			},
		},
		// Current turn assistant WITHOUT thinking block (must get "" when flag is true)
		{
			Role:   RoleAssistant,
			Origin: dsOrigin,
			Blocks: []ContentBlock{
				{Type: BlockTypeToolCall, ToolCallID: "call_cur_2", ToolName: "execute_command", Arguments: `{"command":"vmstat 1 1"}`},
			},
		},
		{
			Role: RoleToolResult,
			Blocks: []ContentBlock{
				{Type: BlockTypeToolResult, ToolCallID: "call_cur_2", ToolName: "execute_command", ToolResultText: "vmstat ok"},
			},
		},
		// Trailing whitespace-only user message must NOT shift lastUserIdx!
		{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "   "}}},
	}

	got := TransformMessages(input, TransformTarget{
		ProviderType:                          store.ProviderTypeDeepSeek,
		WireAPI:                               store.WireAPIOpenAIChat,
		ModelID:                               "deepseek-reasoner",
		RequiresReasoningContentOnCurrentTurn: true,
	})

	if len(got) != len(input) {
		t.Fatalf("expected %d messages, got %d", len(input), len(got))
	}

	// Historical assistant messages (index 1 & 3) MUST have thinking stripped.
	for _, idx := range []int{1, 3} {
		for _, b := range got[idx].Blocks {
			if b.Type == BlockTypeThinking {
				t.Fatalf("historical assistant at index %d still has thinking block: %+v", idx, b)
			}
		}
	}

	// Current-turn assistant with thinking (index 5) MUST preserve reasoning_content.
	if len(got[5].Blocks) != 2 || got[5].Blocks[0].Type != BlockTypeThinking || got[5].Blocks[0].Thinking != "current turn step 1 reasoning" {
		t.Fatalf("expected current-turn thinking preserved at index 5, got %+v", got[5].Blocks)
	}

	// Current-turn assistant missing thinking (index 7) MUST synthesize empty "" reasoning_content.
	if len(got[7].Blocks) != 2 {
		t.Fatalf("expected synthesized empty thinking block at index 7, got %+v", got[7].Blocks)
	}
	if got[7].Blocks[0].Type != BlockTypeThinking || got[7].Blocks[0].Thinking != "" || got[7].Blocks[0].ThinkingSignature != DeepSeekReasoningSignature {
		t.Fatalf("unexpected synthesized thinking block at index 7: %+v", got[7].Blocks[0])
	}

	// When RequiresReasoningContentOnCurrentTurn is false, do NOT synthesize empty thinking,
	// while still stripping historical thinking and keeping existing current-turn thinking.
	gotNoSynth := TransformMessages(input, TransformTarget{
		ProviderType:                          store.ProviderTypeDeepSeek,
		WireAPI:                               store.WireAPIOpenAIChat,
		ModelID:                               "deepseek-reasoner",
		RequiresReasoningContentOnCurrentTurn: false,
	})
	if len(gotNoSynth[7].Blocks) != 1 || gotNoSynth[7].Blocks[0].Type != BlockTypeToolCall {
		t.Fatalf("expected no empty thinking synthesized when flag is false, got %+v", gotNoSynth[7].Blocks)
	}
	if len(gotNoSynth[5].Blocks) != 2 || gotNoSynth[5].Blocks[0].Type != BlockTypeThinking {
		t.Fatalf("expected existing current-turn thinking kept when flag is false, got %+v", gotNoSynth[5].Blocks)
	}
	for _, b := range gotNoSynth[1].Blocks {
		if b.Type == BlockTypeThinking {
			t.Fatalf("expected historical thinking stripped for deepseek even when synth flag is false")
		}
	}
}

func TestTransformMessages_OrphanToolCallSynthesis(t *testing.T) {
	input := []UnifiedMessage{
		{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "run two commands"}}},
		{
			Role: RoleAssistant,
			Blocks: []ContentBlock{
				{Type: BlockTypeToolCall, ToolCallID: "c1", ToolName: "execute_command", Arguments: `{"command":"ls"}`},
				{Type: BlockTypeToolCall, ToolCallID: "c2", ToolName: "execute_command", Arguments: `{"command":"ps"}`},
			},
		},
		// Only c1 returned before user interrupted and asked a new question.
		{
			Role: RoleToolResult,
			Blocks: []ContentBlock{
				{Type: BlockTypeToolResult, ToolCallID: "c1", ToolName: "execute_command", ToolResultText: "a.txt"},
			},
		},
		{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "stop and run df"}}},
		{
			Role: RoleAssistant,
			Blocks: []ContentBlock{
				{Type: BlockTypeToolCall, ToolCallID: "c3", ToolName: "execute_command", Arguments: `{"command":"df -h"}`},
			},
		},
		// c3 is orphaned at the very end of the transcript.
	}

	got := TransformMessages(input, TransformTarget{
		ProviderType: store.ProviderTypeOpenAI,
		WireAPI:      store.WireAPIOpenAIChat,
		ModelID:      "gpt-4o",
	})

	// Expected sequence:
	// 0: user
	// 1: assistant (c1, c2)
	// 2: tool_result (c1)
	// 3: synthetic tool_result (c2, is_error=true)
	// 4: user ("stop and run df")
	// 5: assistant (c3)
	// 6: synthetic tool_result (c3, is_error=true)
	if len(got) != 7 {
		t.Fatalf("expected 7 messages with 2 synthetic tool results, got %d: %+v", len(got), got)
	}

	checkSynth := func(idx int, wantID string) {
		t.Helper()
		m := got[idx]
		if m.Role != RoleToolResult || len(m.Blocks) != 1 {
			t.Fatalf("msg[%d] expected single tool_result, got %+v", idx, m)
		}
		b := m.Blocks[0]
		if b.Type != BlockTypeToolResult || b.ToolCallID != wantID || !b.IsError || b.ToolResultText != OrphanToolResultText {
			t.Fatalf("msg[%d] unexpected synthetic block: %+v", idx, b)
		}
	}

	checkSynth(3, "c2")
	checkSynth(6, "c3")
	if got[4].Role != RoleUser {
		t.Fatalf("expected msg[4] to be user after synthetic c2, got %s", got[4].Role)
	}
}

func TestTransformMessages_MidSystemAndAdjacentMergeForAnthropicAndGemini(t *testing.T) {
	input := []UnifiedMessage{
		{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "check web-01"}}},
		{
			Role: RoleAssistant,
			Blocks: []ContentBlock{
				{Type: BlockTypeToolCall, ToolCallID: "tc1", ToolName: "execute_command", Arguments: `{"node_id":"web-01","command":"uptime"}`},
				{Type: BlockTypeToolCall, ToolCallID: "tc2", ToolName: "execute_command", Arguments: `{"node_id":"web-01","command":"free -m"}`},
			},
		},
		{
			Role:   RoleToolResult,
			Blocks: []ContentBlock{{Type: BlockTypeToolResult, ToolCallID: "tc1", ToolName: "execute_command", ToolResultText: "up 1d"}},
		},
		{
			Role:   RoleToolResult,
			Blocks: []ContentBlock{{Type: BlockTypeToolResult, ToolCallID: "tc2", ToolName: "execute_command", ToolResultText: "mem ok"}},
		},
		{
			Role:   RoleSystem,
			Blocks: []ContentBlock{{Type: BlockTypeText, Text: "— 已将节点 web-02 加入本次排障 —"}},
		},
		{
			Role:   RoleUser,
			Blocks: []ContentBlock{{Type: BlockTypeText, Text: "顺便检查下 web-02"}},
		},
		{
			Role:   RoleAssistant,
			Blocks: []ContentBlock{{Type: BlockTypeText, Text: "好的，先总结下 web-01。"}},
		},
		{
			Role:   RoleAssistant,
			Blocks: []ContentBlock{{Type: BlockTypeText, Text: "接下来检查 web-02。"}},
		},
		{
			Role:   RoleSystem,
			Blocks: []ContentBlock{{Type: BlockTypeText, Text: "请总结本次排障结论"}},
		},
	}

	for _, wireAPI := range []store.WireAPI{store.WireAPIAnthropicMessages, store.WireAPIGeminiGenerate} {
		t.Run(string(wireAPI), func(t *testing.T) {
			got := TransformMessages(input, TransformTarget{
				ProviderType: store.ProviderTypeClaude,
				WireAPI:      wireAPI,
				ModelID:      "model-x",
			})

			// Expected strictly alternating roles:
			// 0: user ("check web-01")
			// 1: assistant (tc1, tc2)
			// 2: user (merged: ToolResult(tc1), ToolResult(tc2), Text("[系统上下文更新]\n— 已将节点 web-02 加入本次排障 —"), Text("顺便检查下 web-02"))
			// 3: assistant (merged: 2 text blocks)
			// 4: user (converted trailing system: "[系统上下文更新]\n请总结本次排障结论")
			if len(got) != 5 {
				t.Fatalf("expected 5 strictly alternating messages, got %d: %+v", len(got), got)
			}

			for i := 0; i < len(got); i++ {
				if got[i].Role == RoleSystem || got[i].Role == RoleToolResult {
					t.Fatalf("unexpected non-alternating role %q at index %d", got[i].Role, i)
				}
				if i > 0 && got[i].Role == got[i-1].Role {
					t.Fatalf("adjacent same role %q at indices %d and %d", got[i].Role, i-1, i)
				}
			}

			mergedUser := got[2]
			if mergedUser.Role != RoleUser || len(mergedUser.Blocks) != 4 {
				t.Fatalf("expected 4 merged blocks in msg[2], got %+v", mergedUser)
			}
			if mergedUser.Blocks[0].Type != BlockTypeToolResult || mergedUser.Blocks[0].ToolCallID != "tc1" {
				t.Fatalf("unexpected block 0: %+v", mergedUser.Blocks[0])
			}
			if mergedUser.Blocks[1].Type != BlockTypeToolResult || mergedUser.Blocks[1].ToolCallID != "tc2" {
				t.Fatalf("unexpected block 1: %+v", mergedUser.Blocks[1])
			}
			wantSysText := SystemContextUpdatePrefix + "— 已将节点 web-02 加入本次排障 —"
			if mergedUser.Blocks[2].Type != BlockTypeText || mergedUser.Blocks[2].Text != wantSysText {
				t.Fatalf("unexpected converted system block 2: %+v", mergedUser.Blocks[2])
			}
			if mergedUser.Blocks[3].Type != BlockTypeText || mergedUser.Blocks[3].Text != "顺便检查下 web-02" {
				t.Fatalf("unexpected block 3: %+v", mergedUser.Blocks[3])
			}

			if got[3].Role != RoleAssistant || len(got[3].Blocks) != 2 {
				t.Fatalf("expected 2 merged assistant blocks in msg[3], got %+v", got[3])
			}

			if got[4].Role != RoleUser || len(got[4].Blocks) != 1 || got[4].Blocks[0].Text != SystemContextUpdatePrefix+"请总结本次排障结论" {
				t.Fatalf("unexpected trailing converted system message: %+v", got[4])
			}

			// Verify idempotency: running TransformMessages a second time produces identical output.
			gotTwice := TransformMessages(got, TransformTarget{
				ProviderType: store.ProviderTypeClaude,
				WireAPI:      wireAPI,
				ModelID:      "model-x",
			})
			if len(gotTwice) != len(got) {
				t.Fatalf("expected idempotent length %d, got %d", len(got), len(gotTwice))
			}
			if len(gotTwice[2].Blocks) != len(got[2].Blocks) {
				t.Fatalf("expected idempotent merged blocks count %d, got %d", len(got[2].Blocks), len(gotTwice[2].Blocks))
			}
		})
	}

	// Contrast: OpenAI Chat / Responses / Ollama preserve mid-conversation system & separate tool_result messages.
	for _, wireAPI := range []store.WireAPI{store.WireAPIOpenAIChat, store.WireAPIOpenAIResponses, store.WireAPIOllamaChat} {
		t.Run("preserve_"+string(wireAPI), func(t *testing.T) {
			got := TransformMessages(input, TransformTarget{
				ProviderType: store.ProviderTypeOpenAI,
				WireAPI:      wireAPI,
				ModelID:      "gpt-4o",
			})
			if len(got) != len(input) {
				t.Fatalf("expected %d messages preserved for %s, got %d", len(input), wireAPI, len(got))
			}
			if got[4].Role != RoleSystem || got[4].Blocks[0].Text != "— 已将节点 web-02 加入本次排障 —" {
				t.Fatalf("expected native mid-conversation system preserved for %s, got %+v", wireAPI, got[4])
			}
			if got[2].Role != RoleToolResult || got[3].Role != RoleToolResult {
				t.Fatalf("expected separate tool_result messages preserved for %s", wireAPI)
			}
		})
	}
}
