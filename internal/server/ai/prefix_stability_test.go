package ai

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
	"github.com/OOKAMISAMA/APIS/internal/server/attachments"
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

func (c *stubWireLLMClient) SupportsVision() bool {
	return c.cfg.SupportsVisionEnabled()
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

type countingAttachmentStore struct {
	inner     attachments.AttachmentStore
	openCalls atomic.Int32
	opened    sync.Map // storageKey -> int32
}

func (c *countingAttachmentStore) Save(ctx context.Context, sessionID, attachmentID, ext string, r io.Reader) (*attachments.StoredBlob, error) {
	return c.inner.Save(ctx, sessionID, attachmentID, ext, r)
}

func (c *countingAttachmentStore) Open(ctx context.Context, storageKey string) (io.ReadSeekCloser, error) {
	c.openCalls.Add(1)
	if v, ok := c.opened.Load(storageKey); ok {
		v.(*atomic.Int32).Add(1)
	} else {
		cnt := &atomic.Int32{}
		cnt.Add(1)
		actual, loaded := c.opened.LoadOrStore(storageKey, cnt)
		if loaded {
			actual.(*atomic.Int32).Add(1)
		}
	}
	return c.inner.Open(ctx, storageKey)
}

func (c *countingAttachmentStore) Delete(ctx context.Context, storageKey string) error {
	return c.inner.Delete(ctx, storageKey)
}

func (c *countingAttachmentStore) DeleteSessionDir(ctx context.Context, sessionID string) error {
	return c.inner.DeleteSessionDir(ctx, sessionID)
}

func (c *countingAttachmentStore) ListSessionDirs(ctx context.Context) ([]attachments.SessionDirInfo, error) {
	return c.inner.ListSessionDirs(ctx)
}

func (c *countingAttachmentStore) CleanupStaleTempFiles(ctx context.Context, cutoff time.Time) (int, error) {
	return c.inner.CleanupStaleTempFiles(ctx, cutoff)
}

func (c *countingAttachmentStore) UsageBytes(ctx context.Context) (int64, error) {
	return c.inner.UsageBytes(ctx)
}

func (c *countingAttachmentStore) OpenCountFor(storageKey string) int32 {
	if v, ok := c.opened.Load(storageKey); ok {
		return v.(*atomic.Int32).Load()
	}
	return 0
}

func makeTestPNGBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: uint8((x * 17) % 256), G: uint8((y * 29) % 256), B: 180, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func seedDraftAttachment(
	t *testing.T,
	st store.Store,
	attStore attachments.AttachmentStore,
	sessionID, attID, filename string,
	w, h int,
) (*store.SessionAttachment, []byte) {
	t.Helper()
	raw := makeTestPNGBytes(t, w, h)
	blob, err := attStore.Save(context.Background(), sessionID, attID, ".png", bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("attStore.Save(%s): %v", attID, err)
	}
	rec := &store.SessionAttachment{
		ID:               attID,
		SessionID:        sessionID,
		Kind:             store.AttachmentKindImage,
		MIMEType:         "image/png",
		OriginalFilename: filename,
		StorageKey:       blob.StorageKey,
		SizeBytes:        blob.SizeBytes,
		Width:            w,
		Height:           h,
		SHA256:           blob.SHA256,
		CreatedAt:        time.Now().UTC(),
	}
	if err := st.Attachments().Create(context.Background(), rec); err != nil {
		t.Fatalf("Attachments.Create(%s): %v", attID, err)
	}
	return rec, raw
}

func TestPrefixStability_MultimodalHistoryByteIdentical_AllWires(t *testing.T) {
	ctx := context.Background()
	boolTrue := true

	protocols := []struct {
		name         string
		providerType store.ProviderType
		wireAPI      store.WireAPI
		modelID      string
		driver       wire.Driver
		writeResp    func(w http.ResponseWriter, reqNum int)
		extractTurn1 func(t *testing.T, raw []byte) (sysBytes, toolsBytes, firstUserMsgBytes []byte)
	}{
		{
			name:         "anthropic_messages",
			providerType: store.ProviderTypeClaude,
			wireAPI:      store.WireAPIAnthropicMessages,
			modelID:      "claude-sonnet-4-6",
			driver:       wire.NewAnthropicMessagesDriver(),
			writeResp: func(w http.ResponseWriter, reqNum int) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"model\":\"claude-sonnet-4-6\"}}\n\n")
				switch reqNum {
				case 2: // Turn 2 Step 1 -> emit tool call
					fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_t2\",\"name\":\"execute_command\",\"input\":{\"node_id\":\"node_web01\",\"command\":\"uptime\",\"reason\":\"check\"}}}\n\n")
					fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
					fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"}}\n\n")
				default:
					fmt.Fprintf(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"reply-%d\"}}\n\n", reqNum)
					fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
					fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"}}\n\n")
				}
				fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			},
			extractTurn1: func(t *testing.T, raw []byte) ([]byte, []byte, []byte) {
				t.Helper()
				var doc struct {
					System   json.RawMessage   `json:"system"`
					Tools    json.RawMessage   `json:"tools"`
					Messages []json.RawMessage `json:"messages"`
				}
				if err := json.Unmarshal(raw, &doc); err != nil {
					t.Fatalf("unmarshal anthropic: %v", err)
				}
				return doc.System, doc.Tools, doc.Messages[0]
			},
		},
		{
			name:         "openai_chat",
			providerType: store.ProviderTypeOpenAI,
			wireAPI:      store.WireAPIOpenAIChat,
			modelID:      "gpt-4o",
			driver:       wire.NewOpenAIChatDriver(),
			writeResp: func(w http.ResponseWriter, reqNum int) {
				w.Header().Set("Content-Type", "text/event-stream")
				if reqNum == 2 {
					fmt.Fprint(w, "data: {\"id\":\"c2\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_t2\",\"type\":\"function\",\"function\":{\"name\":\"execute_command\",\"arguments\":\"{\\\"node_id\\\":\\\"node_web01\\\",\\\"command\\\":\\\"uptime\\\",\\\"reason\\\":\\\"check\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n")
				} else {
					fmt.Fprintf(w, "data: {\"id\":\"c%d\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"reply-%d\"},\"finish_reason\":\"stop\"}]}\n\n", reqNum, reqNum)
				}
				fmt.Fprint(w, "data: [DONE]\n\n")
			},
			extractTurn1: func(t *testing.T, raw []byte) ([]byte, []byte, []byte) {
				t.Helper()
				var doc struct {
					Messages []json.RawMessage `json:"messages"`
					Tools    json.RawMessage   `json:"tools"`
				}
				if err := json.Unmarshal(raw, &doc); err != nil {
					t.Fatalf("unmarshal openai_chat: %v", err)
				}
				return doc.Messages[0], doc.Tools, doc.Messages[1]
			},
		},
		{
			name:         "openai_responses",
			providerType: store.ProviderTypeOpenAI,
			wireAPI:      store.WireAPIOpenAIResponses,
			modelID:      "gpt-5.4",
			driver:       wire.NewOpenAIResponsesDriver(),
			writeResp: func(w http.ResponseWriter, reqNum int) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r%d\",\"model\":\"gpt-5.4\",\"status\":\"in_progress\"}}\n\n", reqNum)
				if reqNum == 2 {
					fmt.Fprint(w, "event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"type\":\"function_call\",\"id\":\"fc_t2\",\"call_id\":\"call_t2\",\"name\":\"execute_command\",\"arguments\":\"{\\\"node_id\\\":\\\"node_web01\\\",\\\"command\\\":\\\"uptime\\\",\\\"reason\\\":\\\"check\\\"}\",\"status\":\"completed\"}}\n\n")
				} else {
					fmt.Fprintf(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"item_id\":\"msg_%d\",\"delta\":\"reply-%d\"}\n\n", reqNum, reqNum)
				}
				fmt.Fprintf(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r%d\",\"model\":\"gpt-5.4\",\"status\":\"completed\",\"output\":[]}}\n\n", reqNum)
			},
			extractTurn1: func(t *testing.T, raw []byte) ([]byte, []byte, []byte) {
				t.Helper()
				var doc struct {
					Input []json.RawMessage `json:"input"`
					Tools json.RawMessage   `json:"tools"`
				}
				if err := json.Unmarshal(raw, &doc); err != nil {
					t.Fatalf("unmarshal openai_responses: %v", err)
				}
				return doc.Input[0], doc.Tools, doc.Input[1]
			},
		},
		{
			name:         "gemini_generate",
			providerType: store.ProviderTypeGemini,
			wireAPI:      store.WireAPIGeminiGenerate,
			modelID:      "gemini-2.5-pro",
			driver:       wire.NewGeminiGenerateDriver(),
			writeResp: func(w http.ResponseWriter, reqNum int) {
				w.Header().Set("Content-Type", "text/event-stream")
				if reqNum == 2 {
					fmt.Fprint(w, `data: {"responseId":"g2","modelVersion":"gemini-2.5-pro","candidates":[{"index":0,"content":{"role":"model","parts":[{"functionCall":{"id":"gc_t2","name":"execute_command","args":{"node_id":"node_web01","command":"uptime","reason":"check"}}}]},"finishReason":"STOP"}]}`+"\n\n")
				} else {
					fmt.Fprintf(w, `data: {"responseId":"g%d","modelVersion":"gemini-2.5-pro","candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"reply-%d"}]},"finishReason":"STOP"}]}`+"\n\n", reqNum, reqNum)
				}
			},
			extractTurn1: func(t *testing.T, raw []byte) ([]byte, []byte, []byte) {
				t.Helper()
				var doc struct {
					SystemInstruction json.RawMessage   `json:"systemInstruction"`
					Tools             json.RawMessage   `json:"tools"`
					Contents          []json.RawMessage `json:"contents"`
				}
				if err := json.Unmarshal(raw, &doc); err != nil {
					t.Fatalf("unmarshal gemini: %v", err)
				}
				return doc.SystemInstruction, doc.Tools, doc.Contents[0]
			},
		},
		{
			name:         "ollama_chat",
			providerType: store.ProviderTypeOllamaPro,
			wireAPI:      store.WireAPIOllamaChat,
			modelID:      "qwen2.5vl",
			driver:       wire.NewOllamaChatDriver(),
			writeResp: func(w http.ResponseWriter, reqNum int) {
				w.Header().Set("Content-Type", "application/x-ndjson")
				if reqNum == 2 {
					fmt.Fprintln(w, `{"model":"qwen2.5vl","message":{"role":"assistant","content":"","tool_calls":[{"id":"oc_t2","function":{"name":"execute_command","arguments":{"node_id":"node_web01","command":"uptime","reason":"check"}}}]},"done":true,"done_reason":"stop"}`)
				} else {
					fmt.Fprintf(w, `{"model":"qwen2.5vl","message":{"role":"assistant","content":"reply-%d"},"done":true,"done_reason":"stop"}`+"\n", reqNum)
				}
			},
			extractTurn1: func(t *testing.T, raw []byte) ([]byte, []byte, []byte) {
				t.Helper()
				var doc struct {
					Messages []json.RawMessage `json:"messages"`
					Tools    json.RawMessage   `json:"tools"`
				}
				if err := json.Unmarshal(raw, &doc); err != nil {
					t.Fatalf("unmarshal ollama: %v", err)
				}
				return doc.Messages[0], doc.Tools, doc.Messages[1]
			},
		},
	}

	st := openPrefixTestStore(t)
	attRoot := filepath.Join(t.TempDir(), "att")
	attStore, err := attachments.NewLocalStore(attRoot)
	if err != nil {
		t.Fatalf("NewLocalStore: %v", err)
	}

	for _, proto := range protocols {
		t.Run(proto.name, func(t *testing.T) {
			sessID := "sess_mm_prefix_" + proto.name
			now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
			if _, nerr := st.Nodes().GetByID(ctx, "node_web01"); nerr != nil {
				_ = st.Settings().Set(ctx, &store.Setting{
					Key:       store.SettingKeyGlobalContext,
					ValueJSON: `"Prefer concise Chinese root-cause summaries.\r\nAlways check disk first."`,
					UpdatedAt: now,
				})
				if err := st.Nodes().Create(ctx, &store.Node{
					ID:          "node_web01",
					Name:        "web-01",
					SecretHash:  store.HashNodeSecret("sec-web01"),
					Status:      store.NodeStatusOnline,
					ConnectMode: protocol.ConnectModeDirect,
					InternalIP:  "10.0.0.10",
					OSInfo:      "Ubuntu 24.04",
					TagsJSON:    `["prod","nginx","api"]`,
					NodeContext: "Nginx ingress\r\nListen 443",
					MetricsJSON: `{"cpu_pct":15.2,"mem_pct":42.1,"disk_pct":51.0,"load_1m":0.85}`,
					CreatedAt:   now,
				}); err != nil {
					t.Fatalf("create node_web01: %v", err)
				}
			}
			if err := st.Sessions().Create(ctx, &store.Session{
				ID:        sessID,
				Title:     "Prefix Stability " + proto.name,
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

			att, pngBytes := seedDraftAttachment(t, st, attStore, sessID, "att_prefix_"+proto.name, "grafana.png", 64, 48)
			wantB64 := base64.StdEncoding.EncodeToString(pngBytes)

			var (
				mu     sync.Mutex
				bodies [][]byte
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				mu.Lock()
				bodies = append(bodies, raw)
				reqNum := len(bodies)
				mu.Unlock()
				proto.writeResp(w, reqNum)
			}))
			defer srv.Close()

			orch, err := NewOrchestrator(OrchestratorConfig{
				Store:       st,
				Attachments: attStore,
				Dispatcher:  disp,
				Guard:       guard.NewDefault(),
				SleepFn:     func(context.Context, time.Duration) error { return nil },
			})
			if err != nil {
				t.Fatalf("NewOrchestrator: %v", err)
			}
			defer func() { _ = orch.Close() }()

			client := &stubWireLLMClient{
				driver: proto.driver,
				cfg: wire.DriverConfig{
					ProviderType:   proto.providerType,
					WireAPI:        proto.wireAPI,
					BaseURL:        srv.URL,
					ModelID:        proto.modelID,
					PromptCaching:  &boolTrue,
					SupportsVision: &boolTrue,
					HTTPClient:     srv.Client(),
				},
			}

			// Turn 1: User uploads image + asks initial question.
			if _, err := orch.RunTurn(ctx, sessID, "分析这张监控截图", RunOptions{
				AttachmentIDs:    []string{att.ID},
				UnifiedLLMClient: client,
			}); err != nil {
				t.Fatalf("Turn 1 failed: %v", err)
			}

			// Turn 2: Follow-up triggers a tool call (2 requests: tool_use + final reply).
			if _, err := orch.RunTurn(ctx, sessID, "在 web-01 上复核一下负载", RunOptions{
				UnifiedLLMClient: client,
			}); err != nil {
				t.Fatalf("Turn 2 failed: %v", err)
			}

			// Turn 3: Final text follow-up.
			if _, err := orch.RunTurn(ctx, sessID, "给出总结建议", RunOptions{
				UnifiedLLMClient: client,
			}); err != nil {
				t.Fatalf("Turn 3 failed: %v", err)
			}

			if len(bodies) != 4 {
				t.Fatalf("expected 4 wire requests across 3 turns, got %d", len(bodies))
			}

			// Every request must contain the exact base64 image payload from Turn 1.
			for i, b := range bodies {
				if !bytes.Contains(b, []byte(wantB64)) {
					t.Fatalf("request %d missing hydrated base64 image payload", i+1)
				}
			}

			// Once Turn 1 becomes historical (Turn 2 Step 1, Turn 2 Step 2, Turn 3),
			// system, tools, and Turn 1's serialized user message MUST be 100% byte-identical.
			sysT2S1, toolsT2S1, u1T2S1 := proto.extractTurn1(t, bodies[1])
			for _, idx := range []int{2, 3} {
				sysN, toolsN, u1N := proto.extractTurn1(t, bodies[idx])
				if !bytes.Equal(sysT2S1, sysN) {
					t.Fatalf("req %d system bytes drifted from req 2", idx+1)
				}
				if !bytes.Equal(toolsT2S1, toolsN) {
					t.Fatalf("req %d tools bytes drifted from req 2", idx+1)
				}
				if !bytes.Equal(u1T2S1, u1N) {
					t.Fatalf("req %d Turn 1 multimodal message drifted!\nreq2: %s\nreq%d: %s", idx+1, string(u1T2S1), idx+1, string(u1N))
				}
			}
		})
	}
}

func TestPrefixStability_MultimodalWithEphemeralTail_OpenAIAndAnthropic(t *testing.T) {
	ctx := context.Background()
	boolTrue := true
	rawPNG := makeTestPNGBytes(t, 40, 30)
	b64 := base64.StdEncoding.EncodeToString(rawPNG)

	baseMsgs := []wire.UnifiedMessage{
		{
			Role: wire.RoleUser,
			Blocks: []wire.ContentBlock{
				{
					Type:         wire.BlockTypeImage,
					AttachmentID: "att_ephem_1",
					MIMEType:     "image/png",
					Width:        40,
					Height:       30,
					Filename:     "panic.png",
					ImageBase64:  b64,
				},
			},
		},
	}

	t.Run("openai_chat_preserves_image_array_and_prefix", func(t *testing.T) {
		var bodies [][]byte
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			bodies = append(bodies, raw)
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"id\":\"c1\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		}))
		defer srv.Close()

		driver := wire.NewOpenAIChatDriver()
		cfg := wire.DriverConfig{
			ProviderType:   store.ProviderTypeOpenAI,
			WireAPI:        store.WireAPIOpenAIChat,
			BaseURL:        srv.URL,
			ModelID:        "gpt-4o",
			PromptCaching:  &boolTrue,
			SupportsVision: &boolTrue,
			HTTPClient:     srv.Client(),
		}

		for _, ephem := range []string{"<live_node_telemetry>CPU 12.1%</live_node_telemetry>", "<live_node_telemetry>CPU 89.7%</live_node_telemetry>"} {
			if _, err := driver.StreamChat(ctx, cfg, wire.ChatRequest{
				SessionID:     "sess_ephem",
				Model:         "gpt-4o",
				SystemPrompt:  "static system prompt",
				EphemeralTail: ephem,
				Messages:      baseMsgs,
			}, nil); err != nil {
				t.Fatalf("StreamChat: %v", err)
			}
		}

		var doc1, doc2 struct {
			Messages []struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(bodies[0], &doc1); err != nil {
			t.Fatalf("unmarshal body1: %v", err)
		}
		if err := json.Unmarshal(bodies[1], &doc2); err != nil {
			t.Fatalf("unmarshal body2: %v", err)
		}
		var u1, u2 []json.RawMessage
		if err := json.Unmarshal(doc1.Messages[1].Content, &u1); err != nil {
			t.Fatalf("unmarshal user1 content array: %v", err)
		}
		if err := json.Unmarshal(doc2.Messages[1].Content, &u2); err != nil {
			t.Fatalf("unmarshal user2 content array: %v", err)
		}
		if len(u1) < 3 || len(u2) < 3 {
			t.Fatalf("expected [guide_text, image_url, ephemeral_text], got lens %d and %d", len(u1), len(u2))
		}
		// Static prefix parts (guide text + image_url) must be byte-identical despite changing EphemeralTail.
		if !bytes.Equal(u1[0], u2[0]) || !bytes.Equal(u1[1], u2[1]) {
			t.Fatalf("openai_chat static multimodal prefix drifted when EphemeralTail changed!\n1: %s %s\n2: %s %s",
				string(u1[0]), string(u1[1]), string(u2[0]), string(u2[1]))
		}
		if !bytes.Contains(u1[1], []byte(b64)) {
			t.Fatalf("openai_chat image block lost image_url payload: %s", string(u1[1]))
		}
	})

	t.Run("anthropic_bp3_anchors_on_static_image_block_not_ephemeral", func(t *testing.T) {
		var bodies [][]byte
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			bodies = append(bodies, raw)
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"model\":\"claude-sonnet-4-6\"}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		}))
		defer srv.Close()

		driver := wire.NewAnthropicMessagesDriver()
		cfg := wire.DriverConfig{
			ProviderType:   store.ProviderTypeClaude,
			WireAPI:        store.WireAPIAnthropicMessages,
			BaseURL:        srv.URL,
			ModelID:        "claude-sonnet-4-6",
			PromptCaching:  &boolTrue,
			SupportsVision: &boolTrue,
			HTTPClient:     srv.Client(),
		}

		for _, ephem := range []string{"<live_node_telemetry>CPU 10%</live_node_telemetry>", "<live_node_telemetry>CPU 95%</live_node_telemetry>"} {
			if _, err := driver.StreamChat(ctx, cfg, wire.ChatRequest{
				SessionID:     "sess_anth_ephem",
				Model:         "claude-sonnet-4-6",
				SystemPrompt:  "static system prompt",
				EphemeralTail: ephem,
				Messages:      baseMsgs,
			}, nil); err != nil {
				t.Fatalf("StreamChat: %v", err)
			}
		}

		type anthContentBlock struct {
			Type         string          `json:"type"`
			Text         string          `json:"text"`
			CacheControl json.RawMessage `json:"cache_control"`
		}
		var doc1, doc2 struct {
			Messages []struct {
				Role    string            `json:"role"`
				Content []json.RawMessage `json:"content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(bodies[0], &doc1); err != nil {
			t.Fatalf("unmarshal anth1: %v", err)
		}
		if err := json.Unmarshal(bodies[1], &doc2); err != nil {
			t.Fatalf("unmarshal anth2: %v", err)
		}
		c1, c2 := doc1.Messages[0].Content, doc2.Messages[0].Content
		if len(c1) != 3 || len(c2) != 3 {
			t.Fatalf("expected [guide_text, image, ephemeral_text], got %d and %d blocks", len(c1), len(c2))
		}
		// Static prefix blocks (guide_text and image) must be byte-identical.
		if !bytes.Equal(c1[0], c2[0]) || !bytes.Equal(c1[1], c2[1]) {
			t.Fatalf("anthropic static multimodal prefix drifted when EphemeralTail changed")
		}
		var imgBlk, ephemBlk anthContentBlock
		_ = json.Unmarshal(c1[1], &imgBlk)
		_ = json.Unmarshal(c1[2], &ephemBlk)
		if imgBlk.Type != "image" || len(imgBlk.CacheControl) == 0 {
			t.Fatalf("expected Anthropic BP3 cache_control anchored on static image block, got %s", string(c1[1]))
		}
		if ephemBlk.Type != "text" || len(ephemBlk.CacheControl) != 0 {
			t.Fatalf("Anthropic ephemeral tail block must NEVER carry cache_control, got %s", string(c1[2]))
		}
	})
}

func TestPrefixStability_MidSessionSwitchToTextOnlyModel(t *testing.T) {
	ctx := context.Background()
	st := openPrefixTestStore(t)
	sessID, disp := seedPrefixSession(t, st)
	rawStore, err := attachments.NewLocalStore(filepath.Join(t.TempDir(), "att"))
	if err != nil {
		t.Fatalf("NewLocalStore: %v", err)
	}
	countingStore := &countingAttachmentStore{inner: rawStore}

	att, pngBytes := seedDraftAttachment(t, st, countingStore, sessID, "att_switch_01", "oom-dmesg.png", 80, 60)
	wantB64 := base64.StdEncoding.EncodeToString(pngBytes)

	var (
		mu          sync.Mutex
		visionReqs  [][]byte
		textOnlyReq [][]byte
	)
	visionSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		visionReqs = append(visionReqs, raw)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"id\":\"v1\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"发现 Java 进程 OOM\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer visionSrv.Close()

	textSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		textOnlyReq = append(textOnlyReq, raw)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"id\":\"t1\",\"model\":\"deepseek-chat\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"继续排查建议\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer textSrv.Close()

	visionProv := &store.LLMProvider{
		ID:           "prov_vision_gpt4o",
		Name:         "GPT-4o",
		ProviderType: store.ProviderTypeOpenAI,
		WireAPI:      store.WireAPIOpenAIChat,
		AuthType:     store.AuthTypeNone,
		BaseURL:      visionSrv.URL,
		ModelID:      "gpt-4o",
	}
	textProv := &store.LLMProvider{
		ID:           "prov_text_deepseek",
		Name:         "DeepSeek Chat",
		ProviderType: store.ProviderTypeDeepSeek,
		WireAPI:      store.WireAPIOpenAIChat,
		AuthType:     store.AuthTypeAPIKey,
		BaseURL:      textSrv.URL,
		ModelID:      "deepseek-chat",
	}
	if err := st.LLMProviders().Create(ctx, visionProv); err != nil {
		t.Fatalf("create visionProv: %v", err)
	}
	if err := st.LLMProviders().Create(ctx, textProv); err != nil {
		t.Fatalf("create textProv: %v", err)
	}

	sess, _ := st.Sessions().GetByID(ctx, sessID)
	sess.LLMProviderID = &visionProv.ID
	if err := st.Sessions().Update(ctx, sess); err != nil {
		t.Fatalf("bind vision provider: %v", err)
	}

	boolTrue := true
	boolFalse := false
	orch, err := NewOrchestrator(OrchestratorConfig{
		Store:       st,
		Attachments: countingStore,
		Dispatcher:  disp,
		Guard:       guard.NewDefault(),
		ProviderFactory: funcProviderBuilder(func(p *store.LLMProvider) (wire.LLMClient, error) {
			if p.ID == visionProv.ID {
				return &stubWireLLMClient{
					driver: wire.NewOpenAIChatDriver(),
					cfg: wire.DriverConfig{
						ProviderType:   p.ProviderType,
						WireAPI:        p.WireAPI,
						BaseURL:        visionSrv.URL,
						ModelID:        p.ModelID,
						SupportsVision: &boolTrue,
						HTTPClient:     visionSrv.Client(),
					},
				}, nil
			}
			return &stubWireLLMClient{
				driver: wire.NewOpenAIChatDriver(),
				cfg: wire.DriverConfig{
					ProviderType:   p.ProviderType,
					WireAPI:        p.WireAPI,
					BaseURL:        textSrv.URL,
					ModelID:        p.ModelID,
					SupportsVision: &boolFalse,
					HTTPClient:     textSrv.Client(),
				},
			}, nil
		}),
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	defer func() { _ = orch.Close() }()

	// Turn 1 on vision model: hydrates image and sends base64.
	if _, err := orch.RunTurn(ctx, sessID, "看看这个 OOM 截图", RunOptions{
		AttachmentIDs: []string{att.ID},
	}); err != nil {
		t.Fatalf("Turn 1 (vision): %v", err)
	}
	if len(visionReqs) != 1 || !bytes.Contains(visionReqs[0], []byte(wantB64)) {
		t.Fatalf("Turn 1 on vision model must contain hydrated image base64")
	}
	opensAfterTurn1 := countingStore.openCalls.Load()

	// Switch session mid-conversation to text-only DeepSeek model.
	sess, _ = st.Sessions().GetByID(ctx, sessID)
	sess.LLMProviderID = &textProv.ID
	if err := st.Sessions().Update(ctx, sess); err != nil {
		t.Fatalf("switch to text-only provider: %v", err)
	}

	// Turn 2 & Turn 3 on text-only model: MUST NOT open disk file, MUST downgrade
	// Turn 1 image to identical placeholder bytes across Turn 2 and Turn 3.
	if _, err := orch.RunTurn(ctx, sessID, "怎么调整 JVM 堆内存？", RunOptions{}); err != nil {
		t.Fatalf("Turn 2 (text-only): %v", err)
	}
	if _, err := orch.RunTurn(ctx, sessID, "给出具体 systemd 启动参数", RunOptions{}); err != nil {
		t.Fatalf("Turn 3 (text-only): %v", err)
	}

	if countingStore.openCalls.Load() != opensAfterTurn1 {
		t.Fatalf("text-only turns must skip disk hydration entirely: opens before=%d after=%d", opensAfterTurn1, countingStore.openCalls.Load())
	}
	if len(textOnlyReq) != 2 {
		t.Fatalf("expected 2 text-only requests, got %d", len(textOnlyReq))
	}

	var doc2, doc3 struct {
		Messages []json.RawMessage `json:"messages"`
	}
	if err := json.Unmarshal(textOnlyReq[0], &doc2); err != nil {
		t.Fatalf("unmarshal text req 1: %v", err)
	}
	if err := json.Unmarshal(textOnlyReq[1], &doc3); err != nil {
		t.Fatalf("unmarshal text req 2: %v", err)
	}
	// Verify zero base64 leaked and placeholder is present & byte-identical across Turn 2 & Turn 3.
	if bytes.Contains(textOnlyReq[0], []byte(wantB64)) || bytes.Contains(textOnlyReq[1], []byte(wantB64)) {
		t.Fatalf("text-only model request leaked base64 image payload")
	}
	if !bytes.Contains(doc2.Messages[1], []byte("历史图片已省略")) || !bytes.Contains(doc2.Messages[1], []byte("oom-dmesg.png")) {
		t.Fatalf("expected downgraded image placeholder in Turn 2 message[1], got: %s", string(doc2.Messages[1]))
	}
	if !bytes.Equal(doc2.Messages[1], doc3.Messages[1]) {
		t.Fatalf("downgraded placeholder drifted between Turn 2 and Turn 3!\nT2: %s\nT3: %s", string(doc2.Messages[1]), string(doc3.Messages[1]))
	}
}
