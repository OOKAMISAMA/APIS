package api_test

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/ai"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
	"github.com/OOKAMISAMA/APIS/internal/server/api"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

func TestSessionEndpoints_ReasoningContentExtractionAndRedaction(t *testing.T) {
	env := newTestEnv(t)
	token, _ := env.setupAndLogin("ReasoningPass123!")
	ctx := context.Background()
	now := env.clock.Now()

	sessID := "sess_reasoning_api"
	if err := env.store.Sessions().Create(ctx, &store.Session{
		ID:        sessID,
		Title:     "Reasoning API Test",
		CreatedAt: now,
		UpdatedAt: now,
	}); err != nil {
		t.Fatalf("create session: %v", err)
	}

	marshalEnv := func(blocks []wire.ContentBlock) string {
		raw, err := json.Marshal(wire.MessageBlocksEnvelope{
			Version: 1,
			Origin: &wire.MessageOrigin{
				ProviderType: store.ProviderTypeClaude,
				WireAPI:      store.WireAPIAnthropicMessages,
				ModelID:      "claude-sonnet-4-6",
			},
			Blocks: blocks,
		})
		if err != nil {
			t.Fatalf("marshal blocks envelope: %v", err)
		}
		return string(raw)
	}

	seedMessages := []*store.Message{
		{
			ID:            "msg_user_1",
			SessionID:     sessID,
			Role:          store.RoleUser,
			Content:       "为什么 502？",
			ToolCallsJSON: "[]",
			BlocksJSON: marshalEnv([]wire.ContentBlock{
				{Type: wire.BlockTypeThinking, Thinking: "user-thinking-must-be-ignored"},
				{Type: wire.BlockTypeText, Text: "为什么 502？"},
			}),
			CreatedAt: now,
		},
		{
			ID:            "msg_asst_legacy_no_blocks",
			SessionID:     sessID,
			Role:          store.RoleAssistant,
			Content:       "历史旧消息无 BlocksJSON",
			ToolCallsJSON: "[]",
			BlocksJSON:    "",
			CreatedAt:     now.Add(1 * time.Second),
		},
		{
			ID:            "msg_asst_encrypted_only",
			SessionID:     sessID,
			Role:          store.RoleAssistant,
			Content:       "仅含加密思考密文",
			ToolCallsJSON: "[]",
			BlocksJSON: marshalEnv([]wire.ContentBlock{
				{
					Type:              wire.BlockTypeThinking,
					Thinking:          "",
					ThinkingSignature: `{"type":"reasoning","encrypted_content":"SECRET_ENCRYPTED_PAYLOAD"}`,
				},
				{
					Type:              wire.BlockTypeThinking,
					Redacted:          true,
					ThinkingSignature: "ANTHROPIC_REDACTED_SECRET",
				},
				{Type: wire.BlockTypeText, Text: "仅含加密思考密文"},
			}),
			CreatedAt: now.Add(2 * time.Second),
		},
		{
			ID:            "msg_asst_tool_only_with_thinking",
			SessionID:     sessID,
			Role:          store.RoleAssistant,
			Content:       "",
			ToolCallsJSON: `[{"id":"tc_1","type":"function","function":{"name":"execute_command","arguments":"{}"}}]`,
			BlocksJSON: marshalEnv([]wire.ContentBlock{
				{
					Type:              wire.BlockTypeThinking,
					Thinking:          "准备先查 Nginx error.log",
					ThinkingSignature: "SIG_TOOL_TURN_SECRET",
				},
				{
					Type:       wire.BlockTypeToolCall,
					ToolCallID: "tc_1",
					ToolName:   ai.ExecuteCommandToolName,
					Arguments:  `{"node_id":"n1","command":"tail -n 20 /var/log/nginx/error.log"}`,
				},
			}),
			CreatedAt: now.Add(3 * time.Second),
		},
		{
			ID:            "msg_asst_text_with_thinking",
			SessionID:     sessID,
			Role:          store.RoleAssistant,
			Content:       "已确认上游端口未监听。",
			ToolCallsJSON: "[]",
			BlocksJSON: marshalEnv([]wire.ContentBlock{
				{
					Type:              wire.BlockTypeThinking,
					Thinking:          "结合日志分析 127.0.0.1:8080 connection refused。",
					ThinkingSignature: "SIG_FINAL_SECRET",
				},
				{
					Type:              wire.BlockTypeThinking,
					Redacted:          true,
					ThinkingSignature: "REDACTED_FINAL_SECRET",
				},
				{Type: wire.BlockTypeText, Text: "已确认上游端口未监听。"},
			}),
			CreatedAt: now.Add(4 * time.Second),
		},
	}

	for _, m := range seedMessages {
		if err := env.store.Messages().Create(ctx, m); err != nil {
			t.Fatalf("create message %s: %v", m.ID, err)
		}
	}

	checkMessagesPayload := func(t *testing.T, rawBody []byte, endpoint string) {
		t.Helper()
		rawStr := string(rawBody)
		for _, forbidden := range []string{
			"blocks_json",
			"thinking_signature",
			"SECRET_ENCRYPTED_PAYLOAD",
			"ANTHROPIC_REDACTED_SECRET",
			"SIG_TOOL_TURN_SECRET",
			"SIG_FINAL_SECRET",
			"REDACTED_FINAL_SECRET",
			"user-thinking-must-be-ignored",
		} {
			if strings.Contains(rawStr, forbidden) {
				t.Fatalf("%s leaked forbidden field/value %q in response: %s", endpoint, forbidden, rawStr)
			}
		}

		var envelope struct {
			Messages []map[string]any `json:"messages"`
		}
		if err := json.Unmarshal(rawBody, &envelope); err != nil {
			t.Fatalf("%s unmarshal messages: %v", endpoint, err)
		}
		if len(envelope.Messages) != len(seedMessages) {
			t.Fatalf("%s expected %d messages, got %d", endpoint, len(seedMessages), len(envelope.Messages))
		}

		byID := make(map[string]map[string]any, len(envelope.Messages))
		for _, m := range envelope.Messages {
			id, _ := m["id"].(string)
			byID[id] = m
		}

		// User, legacy, and encrypted-only messages must OMIT reasoning_content key completely.
		for _, omitID := range []string{"msg_user_1", "msg_asst_legacy_no_blocks", "msg_asst_encrypted_only"} {
			if _, exists := byID[omitID]["reasoning_content"]; exists {
				t.Fatalf("%s expected message %s to omit reasoning_content, got %v", endpoint, omitID, byID[omitID]["reasoning_content"])
			}
		}

		if got, _ := byID["msg_asst_tool_only_with_thinking"]["reasoning_content"].(string); got != "准备先查 Nginx error.log" {
			t.Fatalf("%s tool-only reasoning_content = %q", endpoint, got)
		}
		if got, _ := byID["msg_asst_text_with_thinking"]["reasoning_content"].(string); got != "结合日志分析 127.0.0.1:8080 connection refused。" {
			t.Fatalf("%s text-turn reasoning_content = %q", endpoint, got)
		}
	}

	// 1. GET /api/v1/sessions/{id}
	detailResp, detailRaw := env.doJSON(http.MethodGet, "/api/v1/sessions/"+sessID, token, nil)
	if detailResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /sessions/{id} failed: %d %s", detailResp.StatusCode, detailRaw)
	}
	checkMessagesPayload(t, detailRaw, "GET /api/v1/sessions/{id}")

	// 2. GET /api/v1/sessions/{id}/messages
	listResp, listRaw := env.doJSON(http.MethodGet, "/api/v1/sessions/"+sessID+"/messages", token, nil)
	if listResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /sessions/{id}/messages failed: %d %s", listResp.StatusCode, listRaw)
	}
	checkMessagesPayload(t, listRaw, "GET /api/v1/sessions/{id}/messages")
}

func TestSSEAssistantMessage_MatchesPersistedReasoningContent(t *testing.T) {
	env := newTestEnv(t)
	token, _ := env.setupAndLogin("SSEReasoning123!")
	ctx := context.Background()

	nodeID := "node_sse_reason"
	if err := env.store.Nodes().Create(ctx, &store.Node{
		ID:          nodeID,
		Name:        "web-01",
		SecretHash:  "hash",
		Status:      store.NodeStatusOnline,
		ConnectMode: protocol.ConnectModeDirect,
		CreatedAt:   env.clock.Now(),
	}); err != nil {
		t.Fatalf("create node: %v", err)
	}
	env.dispatcher.SetOnline(nodeID)

	sessResp, sessRaw := env.doJSON(http.MethodPost, "/api/v1/sessions", token, map[string]any{
		"title":    "SSE Reasoning Session",
		"node_ids": []string{nodeID},
	})
	if sessResp.StatusCode != http.StatusCreated {
		t.Fatalf("create session: %d %s", sessResp.StatusCode, sessRaw)
	}
	var sess api.SessionResponse
	if err := json.Unmarshal(sessRaw, &sess); err != nil {
		t.Fatalf("decode session: %v", err)
	}

	const wantReasoning = "先梳理 CPU 负载趋势，再给出建议。"
	const wantContent = "当前节点负载平稳，无需额外变更。"

	env.llm.handler = func(_ context.Context, _ ai.ChatRequest, onDelta func(ai.StreamDelta)) (*ai.ChatResponse, error) {
		if onDelta != nil {
			onDelta(ai.StreamDelta{ReasoningContent: "先梳理 CPU 负载趋势，"})
			onDelta(ai.StreamDelta{ReasoningContent: "再给出建议。"})
			onDelta(ai.StreamDelta{Content: wantContent})
		}
		return &ai.ChatResponse{
			Content:          wantContent,
			ReasoningContent: wantReasoning,
			FinishReason:     "stop",
		}, nil
	}

	// Open SSE stream for this session before posting message.
	sseCtx, sseCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer sseCancel()
	sseReq, err := http.NewRequestWithContext(sseCtx, http.MethodGet, env.ts.URL+"/api/v1/events?session_id="+sess.ID, nil)
	if err != nil {
		t.Fatalf("new sse req: %v", err)
	}
	sseReq.Header.Set("Authorization", "Bearer "+token)

	sseHTTPResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("open sse: %v", err)
	}
	defer sseHTTPResp.Body.Close()

	assistantMsgCh := make(chan ai.Event, 2)
	completedCh := make(chan struct{}, 1)
	connectedCh := make(chan struct{}, 1)

	go func() {
		scanner := bufio.NewScanner(sseHTTPResp.Body)
		var eventName string
		for scanner.Scan() {
			line := scanner.Text()
			if strings.HasPrefix(line, "event: ") {
				eventName = strings.TrimSpace(strings.TrimPrefix(line, "event: "))
			} else if strings.HasPrefix(line, "data: ") {
				data := strings.TrimPrefix(line, "data: ")
				switch eventName {
				case "connected":
					select {
					case connectedCh <- struct{}{}:
					default:
					}
				case string(ai.EventAssistantMessage):
					var ev ai.Event
					if json.Unmarshal([]byte(data), &ev) == nil {
						assistantMsgCh <- ev
					}
				case string(ai.EventRunCompleted):
					select {
					case completedCh <- struct{}{}:
					default:
					}
					return
				}
			}
		}
	}()

	select {
	case <-connectedCh:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for SSE connected")
	}

	postResp, postRaw := env.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", token, map[string]any{
		"content": "检查节点负载",
	})
	if postResp.StatusCode != http.StatusAccepted {
		t.Fatalf("POST message failed: %d %s", postResp.StatusCode, postRaw)
	}

	var sseEv ai.Event
	select {
	case sseEv = <-assistantMsgCh:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for assistant_message SSE event")
	}

	select {
	case <-completedCh:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for run_completed SSE event")
	}

	if sseEv.Content != wantContent {
		t.Fatalf("SSE assistant_message content = %q, want %q", sseEv.Content, wantContent)
	}
	if sseEv.ReasoningContent != wantReasoning {
		t.Fatalf("SSE assistant_message reasoning_content = %q, want %q", sseEv.ReasoningContent, wantReasoning)
	}

	// Verify GET /api/v1/sessions/{id} returns the exact same reasoning_content.
	detailResp, detailRaw := env.doJSON(http.MethodGet, "/api/v1/sessions/"+sess.ID, token, nil)
	if detailResp.StatusCode != http.StatusOK {
		t.Fatalf("GET session detail: %d %s", detailResp.StatusCode, detailRaw)
	}
	var detail api.SessionDetailResponse
	if err := json.Unmarshal(detailRaw, &detail); err != nil {
		t.Fatalf("decode session detail: %v", err)
	}
	var matched *api.MessageResponse
	for i := range detail.Messages {
		if detail.Messages[i].ID == sseEv.MessageID {
			matched = &detail.Messages[i]
			break
		}
	}
	if matched == nil {
		t.Fatalf("persisted message %q not found in session detail", sseEv.MessageID)
	}
	if matched.ReasoningContent != sseEv.ReasoningContent {
		t.Fatalf("persisted reasoning_content %q != SSE reasoning_content %q", matched.ReasoningContent, sseEv.ReasoningContent)
	}
}
