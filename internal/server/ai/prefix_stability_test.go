package ai

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
	"github.com/OOKAMISAMA/APIS/internal/server/guard"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

type stubWireLLMClient struct {
	driver wire.Driver
	cfg    wire.DriverConfig
}

func (c *stubWireLLMClient) StreamChat(ctx context.Context, req wire.ChatRequest, onEvent func(wire.StreamEvent)) (*wire.ChatResponse, error) {
	return c.driver.StreamChat(ctx, c.cfg, req, onEvent)
}

func (c *stubWireLLMClient) TestConnection(ctx context.Context) (*wire.ConnectionTestResult, error) {
	return c.driver.TestConnection(ctx, c.cfg)
}

func (c *stubWireLLMClient) SupportsAffinityRouting() bool {
	return c.cfg.SupportsAffinityRouting()
}

type heartbeatMutatingDispatcher struct {
	mu       sync.Mutex
	states   map[string]hub.NodeState
	execCall int
}

func (d *heartbeatMutatingDispatcher) DispatchCommand(
	_ context.Context,
	nodeID string,
	req protocol.ExecReqPayload,
	handler hub.TaskHandler,
) (DispatchedTask, error) {
	d.mu.Lock()
	d.execCall++
	step := d.execCall
	// Mutate heartbeat metrics randomly on every command execution to simulate continuous agent heartbeats.
	if st, ok := d.states[nodeID]; ok {
		st.Metrics = &protocol.HeartbeatPayload{
			CPUPct:  11.1 * float64(step+1),
			MemPct:  22.2 * float64(step+1),
			DiskPct: 33.3 + float64(step),
			Load1m:  0.45 * float64(step+2),
		}
		d.states[nodeID] = st
	}
	d.mu.Unlock()

	if handler.OnStream != nil {
		handler.OnStream(protocol.ExecStreamPayload{
			TaskID: req.TaskID,
			Stream: protocol.StreamStdout,
			Chunk:  fmt.Sprintf("step-%d-ok\n", step),
		})
	}
	ch := make(chan hub.TaskResult, 1)
	ch <- hub.TaskResult{
		TaskID:     req.TaskID,
		NodeID:     nodeID,
		Status:     "completed",
		ExitCode:   0,
		DurationMS: 12,
	}
	return &immediateDispatchedTask{ch: ch}, nil
}

func (d *heartbeatMutatingDispatcher) CancelCommand(_ context.Context, _, _ string) error {
	return nil
}

func (d *heartbeatMutatingDispatcher) GetNodeState(nodeID string) (hub.NodeState, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	st, ok := d.states[nodeID]
	return st, ok
}

type immediateDispatchedTask struct {
	ch chan hub.TaskResult
}

func (t *immediateDispatchedTask) Done() <-chan hub.TaskResult { return t.ch }
func (t *immediateDispatchedTask) Wait(ctx context.Context) (hub.TaskResult, error) {
	select {
	case res := <-t.ch:
		return res, nil
	case <-ctx.Done():
		return hub.TaskResult{}, ctx.Err()
	}
}

func openPrefixTestStore(t *testing.T) *store.SQLiteStore {
	t.Helper()
	st, err := store.OpenSQLite(context.Background(), filepath.Join(t.TempDir(), "prefix.db"))
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func seedPrefixSession(t *testing.T, st store.Store) (string, *heartbeatMutatingDispatcher) {
	t.Helper()
	ctx := context.Background()
	now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)

	if err := st.Settings().Set(ctx, &store.Setting{
		Key:       store.SettingKeyGlobalContext,
		ValueJSON: `"Prefer concise Chinese root-cause summaries.\r\nAlways check disk first."`,
		UpdatedAt: now,
	}); err != nil {
		t.Fatalf("set global context: %v", err)
	}

	if err := st.Nodes().Create(ctx, &store.Node{
		ID:          "node_web01",
		Name:        "web-01",
		SecretHash:  store.HashNodeSecret("sec-web01"),
		Status:      store.NodeStatusOnline,
		ConnectMode: protocol.ConnectModeDirect,
		InternalIP:  "10.0.0.10",
		OSInfo:      "Ubuntu 24.04",
		TagsJSON:    `["prod","nginx","api"]`, // unsorted intentionally
		NodeContext: "Nginx ingress\r\nListen 443",
		MetricsJSON: `{"cpu_pct":15.2,"mem_pct":42.1,"disk_pct":51.0,"load_1m":0.85}`,
		CreatedAt:   now,
	}); err != nil {
		t.Fatalf("create node_web01: %v", err)
	}

	sessID := "sess_prefix_test"
	if err := st.Sessions().Create(ctx, &store.Session{
		ID:        sessID,
		Title:     "Prefix Stability",
		CreatedAt: now,
		UpdatedAt: now,
	}); err != nil {
		t.Fatalf("create session: %v", err)
	}
	if err := st.Sessions().AddNode(ctx, &store.SessionNode{
		SessionID:  sessID,
		NodeID:     "node_web01",
		ColorToken: "emerald",
		AddedAt:    now,
	}); err != nil {
		t.Fatalf("add node_web01: %v", err)
	}

	disp := &heartbeatMutatingDispatcher{
		states: map[string]hub.NodeState{
			"node_web01": {
				NodeID:      "node_web01",
				Status:      store.NodeStatusOnline,
				ConnectMode: protocol.ConnectModeDirect,
				Metrics: &protocol.HeartbeatPayload{
					CPUPct:  15.2,
					MemPct:  42.1,
					DiskPct: 51.0,
					Load1m:  0.85,
				},
			},
		},
	}
	return sessID, disp
}

func TestStaticPrefixByteIdenticalAcrossHeartbeats(t *testing.T) {
	ctx := context.Background()
	boolTrue := true

	protocols := []struct {
		name         string
		providerType store.ProviderType
		wireAPI      store.WireAPI
		modelID      string
		driver       wire.Driver
		writeStep    func(w http.ResponseWriter, step int)
		extract      func(t *testing.T, raw []byte) (systemBytes, toolsBytes []byte)
	}{
		{
			name:         "anthropic_messages",
			providerType: store.ProviderTypeClaude,
			wireAPI:      store.WireAPIAnthropicMessages,
			modelID:      "claude-sonnet-4-6",
			driver:       wire.NewAnthropicMessagesDriver(),
			writeStep: func(w http.ResponseWriter, step int) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "event: message_start\n"+
					`data: {"type":"message_start","message":{"id":"m1","model":"claude-sonnet-4-6","usage":{"input_tokens":100,"cache_read_input_tokens":4000,"cache_creation_input_tokens":500,"output_tokens":1}}}`+"\n\n")
				if step < 3 {
					fmt.Fprintf(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_%d\",\"name\":\"execute_command\",\"input\":{\"node_id\":\"node_web01\",\"command\":\"uptime\",\"reason\":\"check\"}}}\n\n", step)
					fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
					fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":20}}\n\n")
				} else {
					fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"all good\"}}\n\n")
					fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
					fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":10}}\n\n")
				}
				fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			},
			extract: func(t *testing.T, raw []byte) ([]byte, []byte) {
				t.Helper()
				var doc map[string]json.RawMessage
				if err := json.Unmarshal(raw, &doc); err != nil {
					t.Fatalf("unmarshal anthropic body: %v", err)
				}
				// Verify Anthropic BP3 never marks ephemeral tail and total breakpoints <= 3.
				bpCount := bytes.Count(raw, []byte(`"cache_control"`))
				if bpCount > 3 || bpCount < 1 {
					t.Fatalf("anthropic cache_control breakpoints = %d, want 1..3", bpCount)
				}
				var msgs []struct {
					Role    string `json:"role"`
					Content []struct {
						Type         string          `json:"type"`
						Text         string          `json:"text"`
						CacheControl json.RawMessage `json:"cache_control"`
					} `json:"content"`
				}
				if err := json.Unmarshal(doc["messages"], &msgs); err != nil {
					t.Fatalf("unmarshal anthropic messages: %v", err)
				}
				for _, m := range msgs {
					for _, b := range m.Content {
						if strings.Contains(b.Text, "<live_node_telemetry>") && len(b.CacheControl) > 0 {
							t.Fatalf("anthropic BP3 must NEVER mark ephemeral telemetry block: %s", string(raw))
						}
					}
				}
				return doc["system"], doc["tools"]
			},
		},
		{
			name:         "openai_chat",
			providerType: store.ProviderTypeOpenAI,
			wireAPI:      store.WireAPIOpenAIChat,
			modelID:      "gpt-4o",
			driver:       wire.NewOpenAIChatDriver(),
			writeStep: func(w http.ResponseWriter, step int) {
				w.Header().Set("Content-Type", "text/event-stream")
				if step < 3 {
					fmt.Fprintf(w, "data: {\"id\":\"c%d\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_%d\",\"type\":\"function\",\"function\":{\"name\":\"execute_command\",\"arguments\":\"{\\\"node_id\\\":\\\"node_web01\\\",\\\"command\\\":\\\"uptime\\\",\\\"reason\\\":\\\"check\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n", step, step)
				} else {
					fmt.Fprint(w, "data: {\"id\":\"c3\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"all good\"},\"finish_reason\":\"stop\"}]}\n\n")
				}
				fmt.Fprint(w, "data: [DONE]\n\n")
			},
			extract: func(t *testing.T, raw []byte) ([]byte, []byte) {
				t.Helper()
				var doc struct {
					Messages []json.RawMessage `json:"messages"`
					Tools    json.RawMessage   `json:"tools"`
				}
				if err := json.Unmarshal(raw, &doc); err != nil {
					t.Fatalf("unmarshal openai_chat body: %v", err)
				}
				return doc.Messages[0], doc.Tools
			},
		},
		{
			name:         "openai_responses",
			providerType: store.ProviderTypeOpenAI,
			wireAPI:      store.WireAPIOpenAIResponses,
			modelID:      "gpt-5.4",
			driver:       wire.NewOpenAIResponsesDriver(),
			writeStep: func(w http.ResponseWriter, step int) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r%d\",\"model\":\"gpt-5.4\",\"status\":\"in_progress\"}}\n\n", step)
				if step < 3 {
					fmt.Fprintf(w, "event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"type\":\"function_call\",\"id\":\"fc_%d\",\"call_id\":\"call_%d\",\"name\":\"execute_command\",\"arguments\":\"{\\\"node_id\\\":\\\"node_web01\\\",\\\"command\\\":\\\"uptime\\\",\\\"reason\\\":\\\"check\\\"}\",\"status\":\"completed\"}}\n\n", step, step)
				} else {
					fmt.Fprint(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"item_id\":\"msg_1\",\"delta\":\"all good\"}\n\n")
				}
				fmt.Fprintf(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r%d\",\"model\":\"gpt-5.4\",\"status\":\"completed\",\"output\":[]}}\n\n", step)
			},
			extract: func(t *testing.T, raw []byte) ([]byte, []byte) {
				t.Helper()
				var doc struct {
					Input []json.RawMessage `json:"input"`
					Tools json.RawMessage   `json:"tools"`
				}
				if err := json.Unmarshal(raw, &doc); err != nil {
					t.Fatalf("unmarshal openai_responses body: %v", err)
				}
				return doc.Input[0], doc.Tools
			},
		},
		{
			name:         "gemini_generate",
			providerType: store.ProviderTypeGemini,
			wireAPI:      store.WireAPIGeminiGenerate,
			modelID:      "gemini-2.5-pro",
			driver:       wire.NewGeminiGenerateDriver(),
			writeStep: func(w http.ResponseWriter, step int) {
				w.Header().Set("Content-Type", "text/event-stream")
				if step < 3 {
					fmt.Fprintf(w, `data: {"responseId":"g%d","modelVersion":"gemini-2.5-pro","candidates":[{"index":0,"content":{"role":"model","parts":[{"functionCall":{"id":"gc_%d","name":"execute_command","args":{"node_id":"node_web01","command":"uptime","reason":"check"}}}]},"finishReason":"STOP"}]}`+"\n\n", step, step)
				} else {
					fmt.Fprint(w, `data: {"responseId":"g3","modelVersion":"gemini-2.5-pro","candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"all good"}]},"finishReason":"STOP"}]}`+"\n\n")
				}
			},
			extract: func(t *testing.T, raw []byte) ([]byte, []byte) {
				t.Helper()
				var doc map[string]json.RawMessage
				if err := json.Unmarshal(raw, &doc); err != nil {
					t.Fatalf("unmarshal gemini body: %v", err)
				}
				return doc["systemInstruction"], doc["tools"]
			},
		},
		{
			name:         "ollama_chat",
			providerType: store.ProviderTypeOllamaPro,
			wireAPI:      store.WireAPIOllamaChat,
			modelID:      "qwen3-coder",
			driver:       wire.NewOllamaChatDriver(),
			writeStep: func(w http.ResponseWriter, step int) {
				w.Header().Set("Content-Type", "application/x-ndjson")
				if step < 3 {
					fmt.Fprintf(w, `{"model":"qwen3-coder","message":{"role":"assistant","content":"","tool_calls":[{"id":"oc_%d","function":{"name":"execute_command","arguments":{"node_id":"node_web01","command":"uptime","reason":"check"}}}]},"done":true,"done_reason":"stop","prompt_eval_count":500,"eval_count":20}`+"\n", step)
				} else {
					fmt.Fprintln(w, `{"model":"qwen3-coder","message":{"role":"assistant","content":"all good"},"done":true,"done_reason":"stop","prompt_eval_count":700,"eval_count":10}`)
				}
			},
			extract: func(t *testing.T, raw []byte) ([]byte, []byte) {
				t.Helper()
				var doc struct {
					Messages []json.RawMessage `json:"messages"`
					Tools    json.RawMessage   `json:"tools"`
				}
				if err := json.Unmarshal(raw, &doc); err != nil {
					t.Fatalf("unmarshal ollama body: %v", err)
				}
				return doc.Messages[0], doc.Tools
			},
		},
	}

	for _, proto := range protocols {
		t.Run(proto.name, func(t *testing.T) {
			st := openPrefixTestStore(t)
			sessID, disp := seedPrefixSession(t, st)

			var (
				mu     sync.Mutex
				bodies [][]byte
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				mu.Lock()
				bodies = append(bodies, raw)
				step := len(bodies)
				mu.Unlock()
				proto.writeStep(w, step)
			}))
			defer srv.Close()

			orch, err := NewOrchestrator(OrchestratorConfig{
				Store:      st,
				Dispatcher: disp,
				Guard:      guard.NewDefault(),
				SleepFn:    func(context.Context, time.Duration) error { return nil },
			})
			if err != nil {
				t.Fatalf("NewOrchestrator: %v", err)
			}
			defer func() { _ = orch.Close() }()

			client := &stubWireLLMClient{
				driver: proto.driver,
				cfg: wire.DriverConfig{
					ProviderType:  proto.providerType,
					WireAPI:       proto.wireAPI,
					BaseURL:       srv.URL,
					ModelID:       proto.modelID,
					PromptCaching: &boolTrue,
					HTTPClient:    srv.Client(),
				},
			}

			res, err := orch.RunTurn(ctx, sessID, "排查 web-01 负载情况", RunOptions{
				UnifiedLLMClient: client,
			})
			if err != nil {
				t.Fatalf("RunTurn failed: %v", err)
			}
			if res.Status != RunStatusCompleted || res.StepsUsed != 2 {
				t.Fatalf("unexpected RunResult: %+v", res)
			}
			if len(bodies) != 3 {
				t.Fatalf("expected 3 wire requests, got %d", len(bodies))
			}

			sys1, tools1 := proto.extract(t, bodies[0])
			if bytes.Contains(sys1, []byte("CPU ")) || bytes.Contains(sys1, []byte("Load1m")) {
				t.Fatalf("frozen system prompt must NEVER contain live heartbeat metrics: %s", string(sys1))
			}
			// Step 1 (new user turn) must contain ephemeral telemetry; Step 2 & 3 (tool_result steps without status change) must NOT.
			if !bytes.Contains(bodies[0], []byte("live_node_telemetry")) {
				t.Fatalf("step 1 (new user turn) missing ephemeral live_node_telemetry: %s", string(bodies[0]))
			}
			if bytes.Contains(bodies[1], []byte("live_node_telemetry")) || bytes.Contains(bodies[2], []byte("live_node_telemetry")) {
				t.Fatalf("tool_result steps without topology event must NOT re-inject routine live_node_telemetry")
			}

			for i := 1; i < len(bodies); i++ {
				sysN, toolsN := proto.extract(t, bodies[i])
				if !bytes.Equal(sys1, sysN) {
					t.Fatalf("step %d system bytes drifted!\nstep1: %s\nstep%d: %s", i+1, string(sys1), i+1, string(sysN))
				}
				if !bytes.Equal(tools1, toolsN) {
					t.Fatalf("step %d tools bytes drifted!\nstep1: %s\nstep%d: %s", i+1, string(tools1), i+1, string(toolsN))
				}
			}
		})
	}
}

func TestMidSessionNodeAddRemoveSingleDeltaPreservesPrefix(t *testing.T) {
	ctx := context.Background()
	st := openPrefixTestStore(t)
	sessID, disp := seedPrefixSession(t, st)

	var (
		mu       sync.Mutex
		requests []wire.ChatRequest
	)
	mockClient := &funcUnifiedClient{
		streamFn: func(_ context.Context, req wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
			mu.Lock()
			requests = append(requests, req)
			mu.Unlock()
			return &wire.ChatResponse{
				Model:      "claude-sonnet-4-6",
				Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "acknowledged"}},
				StopReason: wire.StopReasonStop,
			}, nil
		},
	}

	orch, err := NewOrchestrator(OrchestratorConfig{
		Store:      st,
		Dispatcher: disp,
		Guard:      guard.NewDefault(),
		SleepFn:    func(context.Context, time.Duration) error { return nil },
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	defer func() { _ = orch.Close() }()

	// Turn 1: freezes system_prompt_snapshot with node_web01 and initial GlobalContext.
	if _, err := orch.RunTurn(ctx, sessID, "第一轮检查", RunOptions{UnifiedLLMClient: mockClient}); err != nil {
		t.Fatalf("Turn 1: %v", err)
	}
	sessAfter1, err := st.Sessions().GetByID(ctx, sessID)
	if err != nil {
		t.Fatalf("GetByID after turn 1: %v", err)
	}
	frozenSnapshot := sessAfter1.SystemPromptSnapshot
	if frozenSnapshot == "" {
		t.Fatalf("expected system_prompt_snapshot to be lazily frozen on Turn 1")
	}

	// Mid-session changes:
	// 1. Add node_db02 via single-entry API convention (1 message + SyncFrozenMetaNodeChanges).
	now := time.Now().UTC()
	dbNode := &store.Node{
		ID:          "node_db02",
		Name:        "db-02",
		SecretHash:  store.HashNodeSecret("sec-db02"),
		Status:      store.NodeStatusOnline,
		ConnectMode: protocol.ConnectModeDirect,
		InternalIP:  "10.0.0.20",
		OSInfo:      "Debian 12",
		TagsJSON:    `["postgres","primary"]`,
		NodeContext: "Primary PostgreSQL 16",
		CreatedAt:   now,
	}
	if err := st.Nodes().Create(ctx, dbNode); err != nil {
		t.Fatalf("create node_db02: %v", err)
	}
	if err := st.Sessions().AddNode(ctx, &store.SessionNode{
		SessionID:  sessID,
		NodeID:     dbNode.ID,
		ColorToken: "blue",
		AddedAt:    now,
	}); err != nil {
		t.Fatalf("AddNode db02: %v", err)
	}
	dbInfo := NodeContextFromStore(dbNode)
	if err := st.Messages().Create(ctx, &store.Message{
		ID:            newID("msg"),
		SessionID:     sessID,
		Role:          store.RoleSystem,
		Content:       "— 已将节点 db-02 加入本次排障 —",
		ToolCallsJSON: "[]",
		BlocksJSON:    BuildNodeAddedDeltaBlocksJSON(dbInfo),
		CreatedAt:     now.Add(time.Millisecond),
	}); err != nil {
		t.Fatalf("create node-added divider: %v", err)
	}
	if err := SyncFrozenMetaNodeChanges(ctx, st, sessID, []NodeContextInfo{dbInfo}, nil, now.Add(time.Millisecond)); err != nil {
		t.Fatalf("SyncFrozenMetaNodeChanges add: %v", err)
	}

	// 2. Remove node_web01 via single-entry API convention.
	if err := st.Sessions().RemoveNode(ctx, sessID, "node_web01"); err != nil {
		t.Fatalf("RemoveNode web01: %v", err)
	}
	if err := st.Messages().Create(ctx, &store.Message{
		ID:            newID("msg"),
		SessionID:     sessID,
		Role:          store.RoleSystem,
		Content:       "— 已将节点 web-01 移出本次排障 —",
		ToolCallsJSON: "[]",
		BlocksJSON:    BuildNodeRemovedDeltaBlocksJSON("node_web01", "web-01"),
		CreatedAt:     now.Add(2 * time.Millisecond),
	}); err != nil {
		t.Fatalf("create node-removed divider: %v", err)
	}
	if err := SyncFrozenMetaNodeChanges(ctx, st, sessID, nil, []string{"node_web01"}, now.Add(2*time.Millisecond)); err != nil {
		t.Fatalf("SyncFrozenMetaNodeChanges remove: %v", err)
	}

	// 3. Modify GlobalContext in settings table (picked up once in preparePromptState).
	if err := st.Settings().Set(ctx, &store.Setting{
		Key:       store.SettingKeyGlobalContext,
		ValueJSON: `"Updated global preference: check PostgreSQL locks first."`,
		UpdatedAt: now.Add(3 * time.Millisecond),
	}); err != nil {
		t.Fatalf("update global context: %v", err)
	}

	// Turn 2: must preserve frozen snapshot byte-for-byte, have NO duplicate node system messages,
	// and inject exactly 1 GlobalContext delta message.
	if _, err := orch.RunTurn(ctx, sessID, "第二轮排查数据库", RunOptions{UnifiedLLMClient: mockClient}); err != nil {
		t.Fatalf("Turn 2: %v", err)
	}

	sessAfter2, err := st.Sessions().GetByID(ctx, sessID)
	if err != nil {
		t.Fatalf("GetByID after turn 2: %v", err)
	}
	if sessAfter2.SystemPromptSnapshot != frozenSnapshot {
		t.Fatalf("system_prompt_snapshot mutated mid-session!")
	}
	if requests[1].SystemPrompt != frozenSnapshot {
		t.Fatalf("Turn 2 SystemPrompt does not match frozen snapshot!")
	}

	msgsAfter2, err := st.Messages().ListBySession(ctx, sessID)
	if err != nil {
		t.Fatalf("ListBySession after turn 2: %v", err)
	}
	sysCount2 := 0
	for _, m := range msgsAfter2 {
		if m.Role == store.RoleSystem {
			sysCount2++
		}
	}
	// Expect exactly 3 system messages: 1 node-added + 1 node-removed + 1 GlobalContext update (ZERO double writes).
	if sysCount2 != 3 {
		t.Fatalf("expected exactly 3 system messages (no double write), got %d", sysCount2)
	}

	// Verify LLM actually received the rich db-02 card & GlobalContext delta in Turn 2 messages.
	var turn2Text strings.Builder
	for _, m := range requests[1].Messages {
		for _, b := range m.Blocks {
			turn2Text.WriteString(b.Text)
			turn2Text.WriteByte('\n')
		}
	}
	if !strings.Contains(turn2Text.String(), "node_db02") || !strings.Contains(turn2Text.String(), "Primary PostgreSQL 16") {
		t.Fatalf("Turn 2 LLM messages missing structured node_db02 delta card")
	}
	if !strings.Contains(turn2Text.String(), "check PostgreSQL locks first") {
		t.Fatalf("Turn 2 LLM messages missing updated GlobalContext delta")
	}

	// Turn 3: with no further changes, ZERO new system Delta messages may be injected.
	if _, err := orch.RunTurn(ctx, sessID, "第三轮确认", RunOptions{UnifiedLLMClient: mockClient}); err != nil {
		t.Fatalf("Turn 3: %v", err)
	}
	msgsAfter3, err := st.Messages().ListBySession(ctx, sessID)
	if err != nil {
		t.Fatalf("ListBySession after turn 3: %v", err)
	}
	sysCount3 := 0
	for _, m := range msgsAfter3 {
		if m.Role == store.RoleSystem {
			sysCount3++
		}
	}
	if sysCount3 != sysCount2 {
		t.Fatalf("Turn 3 re-injected duplicate system Delta! sysCount2=%d sysCount3=%d", sysCount2, sysCount3)
	}
	if requests[2].SystemPrompt != frozenSnapshot {
		t.Fatalf("Turn 3 SystemPrompt drifted from frozen snapshot")
	}
}

func TestDeterminismAcross100Runs(t *testing.T) {
	ctx := context.Background()
	boolTrue := true

	nodes := []NodeContextInfo{
		{
			ID:          "node_a",
			Name:        "alpha",
			Status:      store.NodeStatusOnline,
			ConnectMode: protocol.ConnectModeDirect,
			InternalIP:  "10.0.0.1",
			OSInfo:      "Ubuntu 24.04",
			Tags:        []string{"z-tag", "a-tag", "m-tag"},
			NodeContext: "Line 1\r\nLine 2",
			Metrics:     &protocol.HeartbeatPayload{CPUPct: 45.5, MemPct: 60.0, DiskPct: 70.0, Load1m: 1.23},
		},
	}
	sysPrompt := BuildStaticSystemPrompt("Global line 1\r\nGlobal line 2", nodes)
	ephem := BuildEphemeralNodeTelemetry(nodes)

	req := wire.ChatRequest{
		SessionID:     "sess_det",
		AffinityKey:   "sess_det-e0",
		Model:         "test-model",
		SystemPrompt:  sysPrompt,
		EphemeralTail: ephem,
		Tools:         []wire.ToolDefinition{ExecuteCommandToolUnified()},
		ToolChoice:    "auto",
		Messages: []wire.UnifiedMessage{
			{Role: wire.RoleUser, Blocks: []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "check system"}}},
		},
	}

	drivers := []struct {
		name    string
		driver  wire.Driver
		wireAPI store.WireAPI
		prov    store.ProviderType
		writeOK func(w http.ResponseWriter)
	}{
		{
			name: "anthropic", driver: wire.NewAnthropicMessagesDriver(), wireAPI: store.WireAPIAnthropicMessages, prov: store.ProviderTypeClaude,
			writeOK: func(w http.ResponseWriter) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"model\":\"test-model\"}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			},
		},
		{
			name: "openai_chat", driver: wire.NewOpenAIChatDriver(), wireAPI: store.WireAPIOpenAIChat, prov: store.ProviderTypeOpenAI,
			writeOK: func(w http.ResponseWriter) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"id\":\"c\",\"model\":\"test-model\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			},
		},
		{
			name: "openai_responses", driver: wire.NewOpenAIResponsesDriver(), wireAPI: store.WireAPIOpenAIResponses, prov: store.ProviderTypeOpenAI,
			writeOK: func(w http.ResponseWriter) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r\",\"model\":\"test-model\",\"status\":\"completed\",\"output\":[]}}\n\n")
			},
		},
		{
			name: "gemini", driver: wire.NewGeminiGenerateDriver(), wireAPI: store.WireAPIGeminiGenerate, prov: store.ProviderTypeGemini,
			writeOK: func(w http.ResponseWriter) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"responseId\":\"g\",\"modelVersion\":\"test-model\",\"candidates\":[{\"index\":0,\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"ok\"}]},\"finishReason\":\"STOP\"}]}\n\n")
			},
		},
		{
			name: "ollama", driver: wire.NewOllamaChatDriver(), wireAPI: store.WireAPIOllamaChat, prov: store.ProviderTypeOllamaPro,
			writeOK: func(w http.ResponseWriter) {
				w.Header().Set("Content-Type", "application/x-ndjson")
				fmt.Fprintln(w, `{"model":"test-model","message":{"role":"assistant","content":"ok"},"done":true,"done_reason":"stop"}`)
			},
		},
	}

	for _, d := range drivers {
		t.Run(d.name, func(t *testing.T) {
			var (
				mu       sync.Mutex
				lastHash string
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				sum := sha256.Sum256(raw)
				h := hex.EncodeToString(sum[:])
				mu.Lock()
				if lastHash == "" {
					lastHash = h
				} else if lastHash != h {
					t.Errorf("%s non-deterministic serialization: want sha256 %s, got %s", d.name, lastHash, h)
				}
				mu.Unlock()
				d.writeOK(w)
			}))
			defer srv.Close()

			cfg := wire.DriverConfig{
				ProviderType:  d.prov,
				WireAPI:       d.wireAPI,
				BaseURL:       srv.URL,
				ModelID:       "test-model",
				PromptCaching: &boolTrue,
				HTTPClient:    srv.Client(),
			}

			for i := 0; i < 100; i++ {
				if _, err := d.driver.StreamChat(ctx, cfg, req, nil); err != nil {
					t.Fatalf("%s run %d failed: %v", d.name, i, err)
				}
			}
		})
	}
}

type funcUnifiedClient struct {
	supportsAffinity bool
	streamFn         func(ctx context.Context, req wire.ChatRequest, onEvent func(wire.StreamEvent)) (*wire.ChatResponse, error)
}

func (f *funcUnifiedClient) SupportsAffinityRouting() bool { return f.supportsAffinity }
func (f *funcUnifiedClient) StreamChat(ctx context.Context, req wire.ChatRequest, onEvent func(wire.StreamEvent)) (*wire.ChatResponse, error) {
	return f.streamFn(ctx, req, onEvent)
}
func (f *funcUnifiedClient) TestConnection(_ context.Context) (*wire.ConnectionTestResult, error) {
	return &wire.ConnectionTestResult{OK: true}, nil
}
