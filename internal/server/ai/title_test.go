package ai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
	"github.com/OOKAMISAMA/APIS/internal/server/attachments"
	"github.com/OOKAMISAMA/APIS/internal/server/guard"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

func TestSanitizeSessionTitle(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "plain chinese title",
			raw:  "Nginx 502 网关错误排查",
			want: "Nginx 502 网关错误排查",
		},
		{
			name: "strip think tags and multiline explanation",
			raw:  "<think>\n用户希望排查 nginx 502 问题\n应该提炼成简洁标题\n</think>\n\nNginx 502 故障排查\n\n原因说明：这是额外的解释文本。",
			want: "Nginx 502 故障排查",
		},
		{
			name: "strip unclosed think block completely",
			raw:  "<think>still reasoning about postgres connection pool...",
			want: "",
		},
		{
			name: "strip thought and reasoning tags",
			raw:  "<thought>thinking</thought><reasoning>more</reasoning>「PostgreSQL 连接超时排查」",
			want: "PostgreSQL 连接超时排查",
		},
		{
			name: "strip markdown heading bold code and quotes",
			raw:  "### **标题：《`Redis` 内存暴涨分析》！**",
			want: "Redis 内存暴涨分析",
		},
		{
			name: "strip english prefix and quotes",
			raw:  `Title: "High CPU Usage on api-01."`,
			want: "High CPU Usage on api-01",
		},
		{
			name: "strip session title prefix on previous line",
			raw:  "**会话标题：**\n- `Docker` 容器频繁 OOM 重启排查。",
			want: "Docker 容器频繁 OOM 重启排查",
		},
		{
			name: "collapse internal whitespace and ansi",
			raw:  "\x1b[32m  磁盘\t\t空间   告警排查 \x1b[0m",
			want: "磁盘 空间 告警排查",
		},
		{
			name: "overlong mixed cjk and ascii truncated safely",
			raw:  "生产环境 Kubernetes 集群 Ingress Nginx 上游连接池耗尽导致大面积 502 Bad Gateway 故障深度排查与恢复记录",
			want: "生产环境 Kubernetes 集群 Ingress Nginx 上游连接池耗尽",
		},
		{
			name: "empty and punctuation only return empty",
			raw:  "   \n\t  ...！！！  ",
			want: "",
		},
		{
			name: "default placeholder rejected",
			raw:  "「新排障会话」",
			want: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := SanitizeSessionTitle(tc.raw)
			if got != tc.want {
				t.Fatalf("SanitizeSessionTitle(%q) = %q, want %q", tc.raw, got, tc.want)
			}
			if !utf8.ValidString(got) {
				t.Fatalf("SanitizeSessionTitle(%q) produced invalid UTF-8: %q", tc.raw, got)
			}
			if utf8.RuneCountInString(got) > autoTitleMaxRunes {
				t.Fatalf("SanitizeSessionTitle(%q) length = %d runes, want <= %d", tc.raw, utf8.RuneCountInString(got), autoTitleMaxRunes)
			}
		})
	}
}

func TestBuildAutoTitleInputSanitizesAndRedacts(t *testing.T) {
	rawUser := "\x1b[31m排查 API 502\x1b[0m Bearer super-secret-token-12345 sk-ant-api03-abcdef1234567890abcdef1234567890 " + strings.Repeat("长", 500)
	nodes := []string{"web-01", "db-01", "cache-01", "mq-01", "gw-01", "extra-06"}
	rawAsst := "正在检查 \x1b[32mnginx\x1b[0m 状态 " + strings.Repeat("x", 400)

	got := buildAutoTitleInput(rawUser, nodes, rawAsst)
	if strings.Contains(got, "\x1b[") {
		t.Fatalf("expected ANSI codes stripped, got %q", got)
	}
	if strings.Contains(got, "super-secret-token-12345") || strings.Contains(got, "sk-ant-api03-") {
		t.Fatalf("expected secrets redacted, got %q", got)
	}
	if strings.Contains(got, "extra-06") {
		t.Fatalf("expected at most %d nodes included, got %q", autoTitleMaxNodeNames, got)
	}
	if !strings.Contains(got, "web-01, db-01") {
		t.Fatalf("expected target nodes present, got %q", got)
	}
	if utf8.RuneCountInString(got) > 900 {
		t.Fatalf("expected bounded input length, got %d runes", utf8.RuneCountInString(got))
	}
}

func TestResolveAutoTitleRequestParams(t *testing.T) {
	cases := []struct {
		name             string
		resolved         resolvedLLM
		wantTok          int
		wantLevel        wire.ThinkingLevel
		wantBudget       int
		wantOmitThinking bool
	}{
		{
			name: "standard openai chat",
			resolved: resolvedLLM{
				modelID:  "gpt-4o-mini",
				provider: &store.LLMProvider{ProviderType: store.ProviderTypeOpenAI, WireAPI: store.WireAPIOpenAIChat},
			},
			wantTok:    autoTitleMaxTokensStandard,
			wantLevel:  wire.ThinkingLevelOff,
			wantBudget: 0,
		},
		{
			name: "openai reasoning model",
			resolved: resolvedLLM{
				modelID:  "o3-mini",
				provider: &store.LLMProvider{ProviderType: store.ProviderTypeOpenAI, WireAPI: store.WireAPIOpenAIResponses},
			},
			wantTok:    autoTitleMaxTokensReasoning,
			wantLevel:  wire.ThinkingLevelLow,
			wantBudget: 0,
		},
		{
			name: "openai gpt-6 reasoning model",
			resolved: resolvedLLM{
				modelID:  "gpt-6-sol",
				provider: &store.LLMProvider{ProviderType: store.ProviderTypeOpenAI, WireAPI: store.WireAPIOpenAIResponses},
			},
			wantTok:    autoTitleMaxTokensReasoning,
			wantLevel:  wire.ThinkingLevelLow,
			wantBudget: 0,
		},
		{
			name: "codex uses low reasoning effort to avoid timeout",
			resolved: resolvedLLM{
				modelID:  "gpt-5.4",
				provider: &store.LLMProvider{ProviderType: store.ProviderTypeCodex, WireAPI: store.WireAPIOpenAIResponses},
			},
			wantTok:    autoTitleMaxTokensReasoning,
			wantLevel:  wire.ThinkingLevelLow,
			wantBudget: 0,
		},
		{
			name: "gemini 3 flash model uses minimal",
			resolved: resolvedLLM{
				modelID:  "gemini-3-flash-preview",
				provider: &store.LLMProvider{ProviderType: store.ProviderTypeGemini, WireAPI: store.WireAPIGeminiGenerate},
			},
			wantTok:    autoTitleMaxTokensReasoning,
			wantLevel:  wire.ThinkingLevelMinimal,
			wantBudget: 0,
		},
		{
			name: "gemini 3 pro model uses low instead of unsupported minimal",
			resolved: resolvedLLM{
				modelID:  "gemini-3-pro-preview",
				provider: &store.LLMProvider{ProviderType: store.ProviderTypeGemini, WireAPI: store.WireAPIGeminiGenerate},
			},
			wantTok:    autoTitleMaxTokensReasoning,
			wantLevel:  wire.ThinkingLevelLow,
			wantBudget: 0,
		},
		{
			name: "gemini 2.5 pro via third-party openai gateway still gets reasoning headroom",
			resolved: resolvedLLM{
				modelID:  "google/gemini-2.5-pro",
				provider: &store.LLMProvider{ProviderType: store.ProviderTypeOpenAI, WireAPI: store.WireAPIOpenAIChat},
			},
			wantTok:    autoTitleMaxTokensReasoning,
			wantLevel:  wire.ThinkingLevelOff,
			wantBudget: 0,
		},
		{
			name: "ollama non-reasoning model omits thinking toggle to avoid HTTP 400",
			resolved: resolvedLLM{
				modelID:  "llama3.3",
				provider: &store.LLMProvider{ProviderType: store.ProviderTypeOllamaPro, WireAPI: store.WireAPIOllamaChat},
			},
			wantTok:          autoTitleMaxTokensStandard,
			wantLevel:        "",
			wantBudget:       0,
			wantOmitThinking: true,
		},
		{
			name: "gemini 2.5 pro caps thinking budget strictly below max tokens",
			resolved: resolvedLLM{
				modelID:  "gemini-2.5-pro",
				provider: &store.LLMProvider{ProviderType: store.ProviderTypeGemini, WireAPI: store.WireAPIGeminiGenerate},
			},
			wantTok:    autoTitleMaxTokensReasoning,
			wantLevel:  wire.ThinkingLevelLow,
			wantBudget: autoTitleGemini25ProThinkingBudget,
		},
		{
			name: "gemini 2.5 pro with max_tokens=256 sets exact minimum thinking budget 128",
			resolved: resolvedLLM{
				modelID:   "gemini-2.5-pro",
				maxTokens: 256,
				provider:  &store.LLMProvider{ProviderType: store.ProviderTypeGemini, WireAPI: store.WireAPIGeminiGenerate},
			},
			wantTok:    256,
			wantLevel:  wire.ThinkingLevelLow,
			wantBudget: autoTitleGemini25ProThinkingBudget,
		},
		{
			name: "gemini 2.5 pro with max_tokens=128 omits explicit thinking config",
			resolved: resolvedLLM{
				modelID:   "gemini-2.5-pro",
				maxTokens: 128,
				provider:  &store.LLMProvider{ProviderType: store.ProviderTypeGemini, WireAPI: store.WireAPIGeminiGenerate},
			},
			wantTok:          128,
			wantLevel:        "",
			wantBudget:       0,
			wantOmitThinking: true,
		},
		{
			name: "gemini 2.5 pro with max_tokens=64 omits explicit thinking config instead of clamping below 128",
			resolved: resolvedLLM{
				modelID:   "gemini-2.5-pro",
				maxTokens: 64,
				provider:  &store.LLMProvider{ProviderType: store.ProviderTypeGemini, WireAPI: store.WireAPIGeminiGenerate},
			},
			wantTok:          64,
			wantLevel:        "",
			wantBudget:       0,
			wantOmitThinking: true,
		},
		{
			name: "deepseek reasoner turns thinking off with headroom",
			resolved: resolvedLLM{
				modelID:  "deepseek-reasoner",
				provider: &store.LLMProvider{ProviderType: store.ProviderTypeDeepSeek, WireAPI: store.WireAPIOpenAIChat},
			},
			wantTok:    autoTitleMaxTokensReasoning,
			wantLevel:  wire.ThinkingLevelOff,
			wantBudget: 0,
		},
		{
			name: "qwen3 model gets reasoning token headroom",
			resolved: resolvedLLM{
				modelID:  "qwen3.5-plus",
				provider: &store.LLMProvider{ProviderType: store.ProviderTypeOpenAI, WireAPI: store.WireAPIOpenAIChat},
			},
			wantTok:    autoTitleMaxTokensReasoning,
			wantLevel:  wire.ThinkingLevelOff,
			wantBudget: 0,
		},
		{
			name: "respects lower provider max_tokens cap",
			resolved: resolvedLLM{
				modelID:   "gpt-4o",
				maxTokens: 64,
				provider:  &store.LLMProvider{ProviderType: store.ProviderTypeOpenAI, WireAPI: store.WireAPIOpenAIChat},
			},
			wantTok:    64,
			wantLevel:  wire.ThinkingLevelOff,
			wantBudget: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotTok, gotLevel, gotBudget, gotOmit := resolveAutoTitleRequestParams(tc.resolved)
			if gotTok != tc.wantTok || gotLevel != tc.wantLevel || gotBudget != tc.wantBudget || gotOmit != tc.wantOmitThinking {
				t.Fatalf("resolveAutoTitleRequestParams() = (%d, %q, %d, %v), want (%d, %q, %d, %v)",
					gotTok, gotLevel, gotBudget, gotOmit, tc.wantTok, tc.wantLevel, tc.wantBudget, tc.wantOmitThinking)
			}
			if gotBudget > 0 && gotTok > 0 && gotBudget >= gotTok {
				t.Fatalf("thinkingBudget (%d) must be strictly less than maxTokens (%d)", gotBudget, gotTok)
			}
		})
	}
}

func TestAutoTitleGemini25ProLowMaxTokensSerializedJSONOmitsThinkingConfig(t *testing.T) {
	driver := wire.NewGeminiGenerateDriver()

	providerConfigs := []struct {
		name           string
		thinkingLevel  wire.ThinkingLevel
		thinkingBudget int
	}{
		{name: "provider_level_low", thinkingLevel: wire.ThinkingLevelLow},
		{name: "provider_budget_128", thinkingBudget: 128},
		{name: "provider_level_low_and_budget_128", thinkingLevel: wire.ThinkingLevelLow, thinkingBudget: 128},
	}

	for _, pc := range providerConfigs {
		for _, maxTok := range []int{64, 128} {
			t.Run(fmt.Sprintf("%s_maxTokens_%d", pc.name, maxTok), func(t *testing.T) {
				var capturedBody []byte
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					defer r.Body.Close()
					capturedBody, _ = io.ReadAll(r.Body)
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = w.Write([]byte("data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"Nginx 502 排查\"}]},\"finishReason\":\"STOP\"}]}\n\n"))
				}))
				defer srv.Close()

				resolved := resolvedLLM{
					modelID:   "gemini-2.5-pro",
					maxTokens: maxTok,
					provider: &store.LLMProvider{
						ProviderType: store.ProviderTypeGemini,
						WireAPI:      store.WireAPIGeminiGenerate,
						ModelID:      "gemini-2.5-pro",
					},
				}
				gotMax, gotLevel, gotBudget, gotOmit := resolveAutoTitleRequestParams(resolved)
				if !gotOmit {
					t.Fatalf("expected omitThinkingConfig=true for maxTokens=%d", maxTok)
				}

				cfg := wire.DriverConfig{
					ProviderType:   store.ProviderTypeGemini,
					WireAPI:        store.WireAPIGeminiGenerate,
					BaseURL:        srv.URL + "/v1beta",
					APIKey:         "test-key",
					ModelID:        "gemini-2.5-pro",
					MaxTokens:      maxTok,
					ThinkingLevel:  pc.thinkingLevel,
					ThinkingBudget: pc.thinkingBudget,
					HTTPClient:     srv.Client(),
				}
				_, err := driver.StreamChat(context.Background(), cfg, wire.ChatRequest{
					Model:              "gemini-2.5-pro",
					SystemPrompt:       autoTitleSystemPrompt,
					Messages:           []wire.UnifiedMessage{{Role: wire.RoleUser, Blocks: []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "排查 502"}}}},
					MaxTokens:          gotMax,
					ThinkingLevel:      gotLevel,
					ThinkingBudget:     gotBudget,
					OmitThinkingConfig: gotOmit,
				}, nil)
				if err != nil {
					t.Fatalf("StreamChat error: %v", err)
				}

				rawStr := string(capturedBody)
				if strings.Contains(rawStr, "thinkingConfig") || strings.Contains(rawStr, "thinkingBudget") || strings.Contains(rawStr, "2048") {
					t.Fatalf("L-08 FAILURE: Gemini wire JSON leaked thinkingConfig for maxTokens=%d (%s): %s", maxTok, pc.name, rawStr)
				}
				var decoded map[string]any
				if err := json.Unmarshal(capturedBody, &decoded); err != nil {
					t.Fatalf("decode captured JSON: %v", err)
				}
				genCfg, ok := decoded["generationConfig"].(map[string]any)
				if !ok {
					t.Fatalf("missing generationConfig in JSON: %s", rawStr)
				}
				if got, _ := genCfg["maxOutputTokens"].(float64); int(got) != maxTok {
					t.Fatalf("maxOutputTokens = %v, want %d (json=%s)", genCfg["maxOutputTokens"], maxTok, rawStr)
				}
				if _, hasThinking := genCfg["thinkingConfig"]; hasThinking {
					t.Fatalf("L-08 FAILURE: thinkingConfig must be absent from generationConfig: %s", rawStr)
				}
			})
		}
	}
}

func TestBuildFallbackSessionTitle(t *testing.T) {
	cases := []struct {
		name       string
		userText   string
		imageCount int
		want       string
	}{
		{
			name:     "redacts secrets and strips ansi",
			userText: "\x1b[31m排查 API 502\x1b[0m Bearer super-secret-token-123456",
			want:     "排查 API 502 Bearer [REDACTED]",
		},
		{
			name:     "truncates long request safely",
			userText: "生产环境 Kubernetes 集群 Ingress Nginx 上游连接池耗尽导致大面积 502 错误排查",
			want:     "生产环境 Kubernetes 集群 Ingress N",
		},
		{
			name:       "image only fallback",
			userText:   "   ",
			imageCount: 2,
			want:       "截图排障 (2 张图)",
		},
		{
			name:     "rejects default placeholder",
			userText: store.DefaultSessionTitle,
			want:     "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := BuildFallbackSessionTitle(tc.userText, tc.imageCount)
			if tc.name == "redacts secrets and strips ansi" {
				if strings.Contains(got, "super-secret-token-123456") || strings.Contains(got, "\x1b[") {
					t.Fatalf("BuildFallbackSessionTitle leaked secret or ANSI: %q", got)
				}
				if !strings.Contains(got, "排查 API 502") {
					t.Fatalf("BuildFallbackSessionTitle lost core subject: %q", got)
				}
				return
			}
			if got != tc.want {
				t.Fatalf("BuildFallbackSessionTitle(%q, %d) = %q, want %q", tc.userText, tc.imageCount, got, tc.want)
			}
			if utf8.RuneCountInString(got) > autoTitleFallbackMaxRunes {
				t.Fatalf("fallback title length %d exceeds %d: %q", utf8.RuneCountInString(got), autoTitleFallbackMaxRunes, got)
			}
		})
	}
}

type titleTestUnifiedClient struct {
	fn func(ctx context.Context, req wire.ChatRequest, onEvent func(wire.StreamEvent)) (*wire.ChatResponse, error)
}

func (c *titleTestUnifiedClient) StreamChat(ctx context.Context, req wire.ChatRequest, onEvent func(wire.StreamEvent)) (*wire.ChatResponse, error) {
	return c.fn(ctx, req, onEvent)
}

func (c *titleTestUnifiedClient) TestConnection(context.Context) (*wire.ConnectionTestResult, error) {
	return &wire.ConnectionTestResult{OK: true}, nil
}

type noopTitleDispatcher struct{}

func (d *noopTitleDispatcher) DispatchCommand(_ context.Context, nodeID string, req protocol.ExecReqPayload, _ hub.TaskHandler) (DispatchedTask, error) {
	ch := make(chan hub.TaskResult, 1)
	ch <- hub.TaskResult{TaskID: req.TaskID, NodeID: nodeID, Status: "completed", ExitCode: 0}
	return &immediateDispatchedTask{ch: ch}, nil
}
func (d *noopTitleDispatcher) CancelCommand(context.Context, string, string) error { return nil }
func (d *noopTitleDispatcher) GetNodeState(nodeID string) (hub.NodeState, bool) {
	return hub.NodeState{NodeID: nodeID, Status: store.NodeStatusOnline}, true
}

func openAutoTitleTestEnv(t *testing.T, titleTimeout time.Duration, client wire.LLMClient, sink func(Event)) (*store.SQLiteStore, *Orchestrator) {
	t.Helper()
	st, err := store.OpenSQLite(context.Background(), filepath.Join(t.TempDir(), "autotitle.db"))
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	orch, err := NewOrchestrator(OrchestratorConfig{
		Store:            st,
		Dispatcher:       &noopTitleDispatcher{},
		Guard:            guard.NewDefault(),
		UnifiedLLMClient: client,
		AutoTitleTimeout: titleTimeout,
		EventSink:        sink,
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	t.Cleanup(func() { _ = orch.Close() })
	return st, orch
}

func seedTitleSession(t *testing.T, st *store.SQLiteStore, sessID, title string, source store.SessionTitleSource) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	if _, err := st.Nodes().GetByID(ctx, "node_web1"); err != nil {
		if err := st.Nodes().Create(ctx, &store.Node{
			ID:          "node_web1",
			Name:        "web-01",
			SecretHash:  store.HashNodeSecret("sec-web1"),
			Status:      store.NodeStatusOnline,
			ConnectMode: protocol.ConnectModeDirect,
			CreatedAt:   now,
		}); err != nil {
			t.Fatalf("create node: %v", err)
		}
	}
	if err := st.Sessions().Create(ctx, &store.Session{
		ID:          sessID,
		Title:       title,
		TitleSource: source,
		CreatedAt:   now,
		UpdatedAt:   now,
	}); err != nil {
		t.Fatalf("create session: %v", err)
	}
	if err := st.Sessions().AddNode(ctx, &store.SessionNode{
		SessionID:  sessID,
		NodeID:     "node_web1",
		ColorToken: "blue",
		AddedAt:    now,
	}); err != nil {
		t.Fatalf("bind node: %v", err)
	}
}

func TestAutoTitle_FirstTurnTriggerAndIdempotency(t *testing.T) {
	ctx := context.Background()
	var (
		mu              sync.Mutex
		titleCalls      int
		capturedReq     wire.ChatRequest
		titleEvents     []Event
		titleEventReady = make(chan Event, 4)
	)

	client := &titleTestUnifiedClient{
		fn: func(ctx context.Context, req wire.ChatRequest, onEvent func(wire.StreamEvent)) (*wire.ChatResponse, error) {
			if req.SystemPrompt == autoTitleSystemPrompt {
				mu.Lock()
				titleCalls++
				capturedReq = req
				mu.Unlock()
				return &wire.ChatResponse{
					Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "<think>分析主题</think>\n**标题：「Nginx 502 上游超时排查」**"}},
					StopReason: wire.StopReasonStop,
				}, nil
			}
			return &wire.ChatResponse{
				Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "已确认 web-01 上游后端响应超时，建议检查 PHP-FPM 进程池。"}},
				StopReason: wire.StopReasonStop,
			}, nil
		},
	}

	st, orch := openAutoTitleTestEnv(t, 5*time.Second, client, func(ev Event) {
		if ev.Type == EventSessionTitleUpdated {
			mu.Lock()
			titleEvents = append(titleEvents, ev)
			mu.Unlock()
			titleEventReady <- ev
		}
	})

	sessID := "sess_auto_1"
	seedTitleSession(t, st, sessID, store.DefaultSessionTitle, store.SessionTitleSourceDefault)

	// Round 1: should trigger auto-title asynchronously.
	if _, err := orch.RunTurn(ctx, sessID, "web-01 节点 Nginx 报 502 Bad Gateway，请帮我排查原因", RunOptions{}); err != nil {
		t.Fatalf("RunTurn 1: %v", err)
	}

	var ev Event
	select {
	case ev = <-titleEventReady:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for EventSessionTitleUpdated")
	}

	if ev.SessionID != sessID || ev.Title != "Nginx 502 上游超时排查" || ev.TitleSource != store.SessionTitleSourceAuto || ev.UpdatedAt == nil {
		t.Fatalf("unexpected title event: %+v", ev)
	}

	// Verify sidecar request isolation (zero tools, no prompt caching, no session affinity coupling).
	mu.Lock()
	req := capturedReq
	mu.Unlock()
	if len(req.Tools) != 0 || req.ToolChoice != "" {
		t.Fatalf("sidecar title request must not include tools: %+v", req.Tools)
	}
	if req.PromptCaching == nil || *req.PromptCaching {
		t.Fatalf("sidecar title request must disable prompt caching, got %v", req.PromptCaching)
	}
	if req.SessionID != "" || req.AffinityKey != "" {
		t.Fatalf("sidecar title request must not bind main session affinity, got session=%q key=%q", req.SessionID, req.AffinityKey)
	}

	// Verify DB persisted title and ZERO extra messages leaked into conversation history.
	sess, err := st.Sessions().GetByID(ctx, sessID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if sess.Title != "Nginx 502 上游超时排查" || sess.TitleSource != store.SessionTitleSourceAuto {
		t.Fatalf("persisted session = (%q, %q), want auto title", sess.Title, sess.TitleSource)
	}
	msgs, err := st.Messages().ListBySession(ctx, sessID)
	if err != nil {
		t.Fatalf("ListBySession: %v", err)
	}
	if len(msgs) != 2 {
		t.Fatalf("expected exactly 2 messages (user+assistant), got %d (sidecar leaked into history!)", len(msgs))
	}

	// Round 2 and Round 3: must NOT trigger auto-title again or overwrite the title.
	if _, err := orch.RunTurn(ctx, sessID, "再帮我看看磁盘空间和内存使用情况", RunOptions{}); err != nil {
		t.Fatalf("RunTurn 2: %v", err)
	}
	if _, err := orch.RunTurn(ctx, sessID, "如何永久调大 worker_connections？", RunOptions{}); err != nil {
		t.Fatalf("RunTurn 3: %v", err)
	}
	_ = orch.Close()

	mu.Lock()
	defer mu.Unlock()
	if titleCalls != 1 {
		t.Fatalf("title sidecar LLM calls = %d, want exactly 1", titleCalls)
	}
	if len(titleEvents) != 1 {
		t.Fatalf("EventSessionTitleUpdated count = %d, want exactly 1", len(titleEvents))
	}
}

func TestAutoTitle_SkipsCustomNamedSession(t *testing.T) {
	ctx := context.Background()
	var titleCalls atomic.Int32
	var titleEvents atomic.Int32

	client := &titleTestUnifiedClient{
		fn: func(ctx context.Context, req wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
			if req.SystemPrompt == autoTitleSystemPrompt {
				titleCalls.Add(1)
				return &wire.ChatResponse{Blocks: []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "不应覆盖"}}}, nil
			}
			return &wire.ChatResponse{Blocks: []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "已排查完成"}}, StopReason: wire.StopReasonStop}, nil
		},
	}

	st, orch := openAutoTitleTestEnv(t, 5*time.Second, client, func(ev Event) {
		if ev.Type == EventSessionTitleUpdated {
			titleEvents.Add(1)
		}
	})

	sessID := "sess_custom"
	seedTitleSession(t, st, sessID, "手动指定的数据库排障", store.SessionTitleSourceManual)

	if _, err := orch.RunTurn(ctx, sessID, "数据库连不上了", RunOptions{}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	_ = orch.Close()

	if titleCalls.Load() != 0 {
		t.Fatalf("expected 0 sidecar title calls for custom-named session, got %d", titleCalls.Load())
	}
	if titleEvents.Load() != 0 {
		t.Fatalf("expected 0 title events, got %d", titleEvents.Load())
	}
	sess, _ := st.Sessions().GetByID(ctx, sessID)
	if sess.Title != "手动指定的数据库排障" || sess.TitleSource != store.SessionTitleSourceManual {
		t.Fatalf("custom title modified: %+v", sess)
	}
}

func TestAutoTitle_ApprovalWaitBoundaryAndConcurrentDedup(t *testing.T) {
	ctx := context.Background()
	var (
		mainStep        atomic.Int32
		titleCalls      atomic.Int32
		titleEventReady = make(chan Event, 4)
		approvalReady   = make(chan PendingApproval, 4)
	)

	client := &titleTestUnifiedClient{
		fn: func(ctx context.Context, req wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
			if req.SystemPrompt == autoTitleSystemPrompt {
				titleCalls.Add(1)
				return &wire.ChatResponse{
					Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "Nginx 服务重启与配置重载"}},
					StopReason: wire.StopReasonStop,
				}, nil
			}
			if mainStep.Add(1) == 1 {
				// Emit two concurrent L2 commands so two goroutines enter waitForApproval simultaneously.
				return &wire.ChatResponse{
					Blocks: []wire.ContentBlock{
						{Type: wire.BlockTypeText, Text: "准备重载并重启服务"},
						{Type: wire.BlockTypeToolCall, ToolCallID: "call_1", ToolName: ExecuteCommandToolName, Arguments: `{"node_id":"node_web1","command":"systemctl reload nginx","reason":"reload"}`},
						{Type: wire.BlockTypeToolCall, ToolCallID: "call_2", ToolName: ExecuteCommandToolName, Arguments: `{"node_id":"node_web1","command":"systemctl restart php-fpm","reason":"restart"}`},
					},
					StopReason: wire.StopReasonToolUse,
				}, nil
			}
			return &wire.ChatResponse{
				Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "已处理完成"}},
				StopReason: wire.StopReasonStop,
			}, nil
		},
	}

	st, orch := openAutoTitleTestEnv(t, 5*time.Second, client, func(ev Event) {
		switch ev.Type {
		case EventSessionTitleUpdated:
			titleEventReady <- ev
		case EventApprovalRequired:
			if ev.Approval != nil {
				approvalReady <- *ev.Approval
			}
		}
	})

	sessID := "sess_approval_boundary"
	seedTitleSession(t, st, sessID, store.DefaultSessionTitle, store.SessionTitleSourceDefault)

	runDone := make(chan error, 1)
	go func() {
		_, err := orch.RunTurn(ctx, sessID, "帮我重载 nginx 并重启 php-fpm", RunOptions{})
		runDone <- err
	}()

	// Wait for both parallel L2 approvals to appear.
	var approvals []PendingApproval
	for i := 0; i < 2; i++ {
		select {
		case ap := <-approvalReady:
			approvals = append(approvals, ap)
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for approval %d", i+1)
		}
	}

	// Auto-title must complete DURING the approval wait boundary (before user even approves!).
	select {
	case ev := <-titleEventReady:
		if ev.Title != "Nginx 服务重启与配置重载" {
			t.Fatalf("unexpected auto title: %q", ev.Title)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for auto title during approval wait")
	}

	// Reject both approvals and let the turn complete.
	for _, ap := range approvals {
		if err := orch.SubmitApproval(ctx, ApprovalDecision{TaskID: ap.TaskID, Action: ApprovalActionReject, RejectReason: "暂不执行"}); err != nil {
			t.Fatalf("SubmitApproval: %v", err)
		}
	}
	if err := <-runDone; err != nil {
		t.Fatalf("RunTurn failed: %v", err)
	}
	_ = orch.Close()

	if titleCalls.Load() != 1 {
		t.Fatalf("concurrent approval boundary + run completion must call title LLM exactly once, got %d", titleCalls.Load())
	}
}

func TestAutoTitle_RaceManualRenameWins(t *testing.T) {
	ctx := context.Background()
	titleStarted := make(chan struct{})
	releaseTitle := make(chan struct{})
	var titleEvents atomic.Int32

	client := &titleTestUnifiedClient{
		fn: func(ctx context.Context, req wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
			if req.SystemPrompt == autoTitleSystemPrompt {
				close(titleStarted)
				<-releaseTitle
				return &wire.ChatResponse{
					Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "AI 延迟生成的标题"}},
					StopReason: wire.StopReasonStop,
				}, nil
			}
			return &wire.ChatResponse{
				Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "已开始分析日志"}},
				StopReason: wire.StopReasonStop,
			}, nil
		},
	}

	st, orch := openAutoTitleTestEnv(t, 5*time.Second, client, func(ev Event) {
		if ev.Type == EventSessionTitleUpdated {
			titleEvents.Add(1)
		}
	})

	sessID := "sess_manual_race"
	seedTitleSession(t, st, sessID, store.DefaultSessionTitle, store.SessionTitleSourceDefault)

	if _, err := orch.RunTurn(ctx, sessID, "排查订单接口延迟抖动", RunOptions{}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}

	select {
	case <-titleStarted:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for sidecar title LLM call to start")
	}

	// Simulate user manually renaming the session BEFORE the sidecar LLM returns.
	sess, err := st.Sessions().GetByID(ctx, sessID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	sess.Title = "用户手动命名-订单延迟"
	sess.TitleSource = store.SessionTitleSourceManual
	sess.UpdatedAt = time.Now().UTC()
	if err := st.Sessions().Update(ctx, sess); err != nil {
		t.Fatalf("manual rename Update: %v", err)
	}

	// Now unblock the sidecar LLM response and wait for background goroutines to drain.
	close(releaseTitle)
	_ = orch.Close()

	after, err := st.Sessions().GetByID(ctx, sessID)
	if err != nil {
		t.Fatalf("GetByID after close: %v", err)
	}
	if after.Title != "用户手动命名-订单延迟" || after.TitleSource != store.SessionTitleSourceManual {
		t.Fatalf("manual title was overwritten! got (%q, %q)", after.Title, after.TitleSource)
	}
	if titleEvents.Load() != 0 {
		t.Fatalf("expected 0 auto-title SSE events when manual rename won race, got %d", titleEvents.Load())
	}
}

func TestAutoTitle_SilentDegradation(t *testing.T) {
	cases := []struct {
		name      string
		sidecarFn func(ctx context.Context) (*wire.ChatResponse, error)
	}{
		{
			name: "timeout",
			sidecarFn: func(ctx context.Context) (*wire.ChatResponse, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			},
		},
		{
			name: "upstream error",
			sidecarFn: func(context.Context) (*wire.ChatResponse, error) {
				return nil, errors.New("upstream 503 unavailable")
			},
		},
		{
			name: "empty or think-only output",
			sidecarFn: func(context.Context) (*wire.ChatResponse, error) {
				return &wire.ChatResponse{
					Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "<think>only reasoning</think>   "}},
					StopReason: wire.StopReasonStop,
				}, nil
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			var runErrEvents, titleEvents atomic.Int32

			client := &titleTestUnifiedClient{
				fn: func(ctx context.Context, req wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
					if req.SystemPrompt == autoTitleSystemPrompt {
						return tc.sidecarFn(ctx)
					}
					return &wire.ChatResponse{
						Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "主对话正常回复"}},
						StopReason: wire.StopReasonStop,
					}, nil
				},
			}

			st, orch := openAutoTitleTestEnv(t, 80*time.Millisecond, client, func(ev Event) {
				switch ev.Type {
				case EventRunError:
					runErrEvents.Add(1)
				case EventSessionTitleUpdated:
					titleEvents.Add(1)
				}
			})

			sessID := "sess_degrade_" + strings.ReplaceAll(tc.name, " ", "_")
			seedTitleSession(t, st, sessID, store.DefaultSessionTitle, store.SessionTitleSourceDefault)

			res, err := orch.RunTurn(ctx, sessID, "检查系统负载异常", RunOptions{})
			if err != nil || res.Status != RunStatusCompleted {
				t.Fatalf("main RunTurn must succeed despite title degradation: res=%+v err=%v", res, err)
			}

			// Wait for background goroutine to finish cleanly (timeout is 80ms).
			time.Sleep(150 * time.Millisecond)
			_ = orch.Close()

			if runErrEvents.Load() != 0 {
				t.Fatalf("sidecar failure must not emit EventRunError, got %d", runErrEvents.Load())
			}
			if titleEvents.Load() != 0 {
				t.Fatalf("degraded sidecar must not emit EventSessionTitleUpdated, got %d", titleEvents.Load())
			}
			sess, err := st.Sessions().GetByID(ctx, sessID)
			if err != nil {
				t.Fatalf("GetByID: %v", err)
			}
			if sess.Title != store.DefaultSessionTitle || sess.TitleSource != store.SessionTitleSourceDefault {
				t.Fatalf("expected default title preserved on degradation, got (%q, %q)", sess.Title, sess.TitleSource)
			}
		})
	}
}

type visionTitleTestClient struct {
	fn func(ctx context.Context, req wire.ChatRequest, onEvent func(wire.StreamEvent)) (*wire.ChatResponse, error)
}

func (c *visionTitleTestClient) SupportsVision() bool { return true }
func (c *visionTitleTestClient) StreamChat(ctx context.Context, req wire.ChatRequest, onEvent func(wire.StreamEvent)) (*wire.ChatResponse, error) {
	return c.fn(ctx, req, onEvent)
}
func (c *visionTitleTestClient) TestConnection(_ context.Context) (*wire.ConnectionTestResult, error) {
	return &wire.ConnectionTestResult{OK: true}, nil
}

func TestAutoTitle_ImageOnlyAndMultimodalFirstTurn(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name           string
		userText       string
		imageCount     int
		wantUserPrefix string
		wantTitle      string
	}{
		{
			name:           "image_only_first_turn",
			userText:       "",
			imageCount:     2,
			wantUserPrefix: "[用户上传了 2 张排障截图]",
			wantTitle:      "Grafana CPU 飙升排障",
		},
		{
			name:           "image_plus_text_first_turn",
			userText:       "帮我看看 14:20 内存曲线",
			imageCount:     1,
			wantUserPrefix: "[附 1 张图] 帮我看看 14:20 内存曲线",
			wantTitle:      "内存曲线异常排查",
		},
	}

	st, err := store.OpenSQLite(ctx, filepath.Join(t.TempDir(), "title_mm.db"))
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	attStore, err := attachments.NewLocalStore(filepath.Join(t.TempDir(), "att"))
	if err != nil {
		t.Fatalf("NewLocalStore: %v", err)
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mu            sync.Mutex
				titleReqSeen  *wire.ChatRequest
				titleEventCh  = make(chan Event, 2)
			)

			client := &visionTitleTestClient{
				fn: func(ctx context.Context, req wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
					if req.SystemPrompt == autoTitleSystemPrompt {
						cp := req
						mu.Lock()
						titleReqSeen = &cp
						mu.Unlock()
						return &wire.ChatResponse{
							Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: tc.wantTitle}},
							StopReason: wire.StopReasonStop,
						}, nil
					}
					return &wire.ChatResponse{
						Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "从截图可以看到 14:20 web-01 CPU 飙升至 98%，疑似 JVM Full GC。"}},
						StopReason: wire.StopReasonStop,
					}, nil
				},
			}

			orch, err := NewOrchestrator(OrchestratorConfig{
				Store:            st,
				Attachments:      attStore,
				Dispatcher:       newMockDispatcher(),
				Guard:            guard.NewDefault(),
				UnifiedLLMClient: client,
				AutoTitleTimeout: 5 * time.Second,
				EventSink: func(ev Event) {
					if ev.Type == EventSessionTitleUpdated {
						titleEventCh <- ev
					}
				},
			})
			if err != nil {
				t.Fatalf("NewOrchestrator: %v", err)
			}

			sessID := "sess_" + tc.name
			seedTitleSession(t, st, sessID, store.DefaultSessionTitle, store.SessionTitleSourceDefault)

			attIDs := make([]string, 0, tc.imageCount)
			for i := 0; i < tc.imageCount; i++ {
				att, _ := seedDraftAttachment(t, st, attStore, sessID, "att_"+tc.name+"_"+string(rune('a'+i)), "shot.png", 32, 24)
				attIDs = append(attIDs, att.ID)
			}

			res, err := orch.RunTurn(ctx, sessID, tc.userText, RunOptions{
				AttachmentIDs: attIDs,
			})
			if err != nil || res.Status != RunStatusCompleted {
				t.Fatalf("RunTurn failed: res=%+v err=%v", res, err)
			}

			select {
			case ev := <-titleEventCh:
				if ev.Title != tc.wantTitle || ev.TitleSource != store.SessionTitleSourceAuto {
					t.Fatalf("unexpected title event: %+v", ev)
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("timed out waiting for auto-title on %s", tc.name)
			}
			_ = orch.Close()

			mu.Lock()
			req := titleReqSeen
			mu.Unlock()
			if req == nil {
				t.Fatalf("expected sidecar title request")
			}

			// Verify ZERO image blocks or binary payloads in sidecar request, and exact text prefix + assistant hint.
			var combined strings.Builder
			for _, m := range req.Messages {
				for _, b := range m.Blocks {
					if b.Type == wire.BlockTypeImage || b.ImageBase64 != "" || len(b.ImageData) > 0 {
						t.Fatalf("auto-title sidecar MUST NOT carry image payload: %+v", b)
					}
					combined.WriteString(b.Text)
				}
			}
			gotPrompt := combined.String()
			if !strings.Contains(gotPrompt, tc.wantUserPrefix) {
				t.Fatalf("title prompt missing %q: %s", tc.wantUserPrefix, gotPrompt)
			}
			if !strings.Contains(gotPrompt, "CPU 飙升至 98%") {
				t.Fatalf("title prompt missing first assistant visual diagnosis summary: %s", gotPrompt)
			}
		})
	}
}

func TestAutoTitle_TriggersOnSecondTurnAfterFirstTurnError(t *testing.T) {
	ctx := context.Background()
	var (
		failMainTurn    atomic.Bool
		titleCalls      atomic.Int32
		titleEventReady = make(chan Event, 2)
	)
	failMainTurn.Store(true)

	client := &titleTestUnifiedClient{
		fn: func(ctx context.Context, req wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
			if req.SystemPrompt == autoTitleSystemPrompt {
				titleCalls.Add(1)
				return &wire.ChatResponse{
					Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "MySQL 慢查询排查"}},
					StopReason: wire.StopReasonStop,
				}, nil
			}
			if failMainTurn.Load() {
				return nil, wire.NewAPIError(401, "authentication_error", "", "temporary auth failure")
			}
			return &wire.ChatResponse{
				Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "已开始分析 MySQL 慢查询日志。"}},
				StopReason: wire.StopReasonStop,
			}, nil
		},
	}

	st, orch := openAutoTitleTestEnv(t, 5*time.Second, client, func(ev Event) {
		if ev.Type == EventSessionTitleUpdated {
			titleEventReady <- ev
		}
	})

	sessID := "sess_turn1_error_turn2_ok"
	seedTitleSession(t, st, sessID, store.DefaultSessionTitle, store.SessionTitleSourceDefault)

	// Turn 1 fails before any auto-title boundary is reached.
	if _, err := orch.RunTurn(ctx, sessID, "帮我排查 db-01 MySQL 慢查询堆积问题", RunOptions{}); err == nil {
		t.Fatalf("expected RunTurn 1 to fail")
	}

	// Turn 2 succeeds (history now has userCount == 2); session MUST still be auto-named!
	failMainTurn.Store(false)
	if _, err := orch.RunTurn(ctx, sessID, "再试一次", RunOptions{}); err != nil {
		t.Fatalf("RunTurn 2 failed: %v", err)
	}

	select {
	case ev := <-titleEventReady:
		if ev.Title != "MySQL 慢查询排查" || ev.TitleSource != store.SessionTitleSourceAuto {
			t.Fatalf("unexpected title event: %+v", ev)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for auto-title on turn 2 after turn 1 failure")
	}
	_ = orch.Close()

	if titleCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 sidecar title call, got %d", titleCalls.Load())
	}
}

func TestAutoTitle_RetriesAcrossTurnsAfterTransientSidecarFailure(t *testing.T) {
	ctx := context.Background()
	var (
		titleCalls      atomic.Int32
		titleEventReady = make(chan Event, 2)
	)

	client := &titleTestUnifiedClient{
		fn: func(ctx context.Context, req wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
			if req.SystemPrompt == autoTitleSystemPrompt {
				n := titleCalls.Add(1)
				if n == 1 {
					// Simulate non-retryable empty output on turn 1.
					return &wire.ChatResponse{
						Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: ""}},
						StopReason: wire.StopReasonStop,
					}, nil
				}
				return &wire.ChatResponse{
					Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "Redis 内存淘汰排查"}},
					StopReason: wire.StopReasonStop,
				}, nil
			}
			return &wire.ChatResponse{
				Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "正在检查 Redis 内存使用情况。"}},
				StopReason: wire.StopReasonStop,
			}, nil
		},
	}

	st, orch := openAutoTitleTestEnv(t, 5*time.Second, client, func(ev Event) {
		if ev.Type == EventSessionTitleUpdated {
			titleEventReady <- ev
		}
	})

	sessID := "sess_retry_across_turns"
	seedTitleSession(t, st, sessID, store.DefaultSessionTitle, store.SessionTitleSourceDefault)

	// Turn 1: sidecar returns empty text -> keeps default title, does NOT permanently lock out.
	if _, err := orch.RunTurn(ctx, sessID, "Redis 内存持续上涨触发淘汰，帮我定位大 key", RunOptions{}); err != nil {
		t.Fatalf("RunTurn 1: %v", err)
	}
	// Wait for turn 1's background goroutine to finish.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		orch.mu.Lock()
		_, busy := orch.titleInFlight[sessID]
		attempts := orch.titleAttempts[sessID]
		orch.mu.Unlock()
		if !busy && attempts == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Turn 2: sidecar retries and succeeds!
	if _, err := orch.RunTurn(ctx, sessID, "继续看看 mem_fragmentation_ratio", RunOptions{}); err != nil {
		t.Fatalf("RunTurn 2: %v", err)
	}

	select {
	case ev := <-titleEventReady:
		if ev.Title != "Redis 内存淘汰排查" {
			t.Fatalf("unexpected title: %q", ev.Title)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for retried auto-title on turn 2")
	}

	// Turn 3: already named, must not trigger again.
	if _, err := orch.RunTurn(ctx, sessID, "还有其他建议吗", RunOptions{}); err != nil {
		t.Fatalf("RunTurn 3: %v", err)
	}
	_ = orch.Close()

	if titleCalls.Load() != 2 {
		t.Fatalf("expected 2 sidecar calls total (1 failed + 1 succeeded), got %d", titleCalls.Load())
	}
}

func TestAutoTitle_InFlightRetryOnRateLimitAndLengthTruncation(t *testing.T) {
	t.Run("rate_limit_retry", func(t *testing.T) {
		ctx := context.Background()
		var (
			sidecarCalls    atomic.Int32
			titleEventReady = make(chan Event, 2)
		)

		client := &titleTestUnifiedClient{
			fn: func(ctx context.Context, req wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
				if req.SystemPrompt == autoTitleSystemPrompt {
					if sidecarCalls.Add(1) == 1 {
						return nil, wire.NewAPIError(429, "rate_limit_error", "rate_limit", "too many requests")
					}
					return &wire.ChatResponse{
						Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "磁盘 IO 飙高排查"}},
						StopReason: wire.StopReasonStop,
					}, nil
				}
				return &wire.ChatResponse{
					Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "已开始检查 iostat"}},
					StopReason: wire.StopReasonStop,
				}, nil
			},
		}

		st, orch := openAutoTitleTestEnv(t, 5*time.Second, client, func(ev Event) {
			if ev.Type == EventSessionTitleUpdated {
				titleEventReady <- ev
			}
		})

		sessID := "sess_inflight_429"
		seedTitleSession(t, st, sessID, store.DefaultSessionTitle, store.SessionTitleSourceDefault)

		if _, err := orch.RunTurn(ctx, sessID, "服务器磁盘 IO await 很高", RunOptions{}); err != nil {
			t.Fatalf("RunTurn: %v", err)
		}

		select {
		case ev := <-titleEventReady:
			if ev.Title != "磁盘 IO 飙高排查" {
				t.Fatalf("unexpected title: %q", ev.Title)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for auto-title after 429 retry")
		}
		_ = orch.Close()

		if sidecarCalls.Load() != 2 {
			t.Fatalf("expected 2 in-flight calls (1st 429 + 2nd ok), got %d", sidecarCalls.Load())
		}
	})

	t.Run("length_truncation_bumps_max_tokens", func(t *testing.T) {
		ctx := context.Background()
		var (
			mu              sync.Mutex
			seenMaxTokens   []int
			titleEventReady = make(chan Event, 2)
		)

		client := &titleTestUnifiedClient{
			fn: func(ctx context.Context, req wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
				if req.SystemPrompt == autoTitleSystemPrompt {
					mu.Lock()
					seenMaxTokens = append(seenMaxTokens, req.MaxTokens)
					callNum := len(seenMaxTokens)
					mu.Unlock()
					if callNum == 1 {
						return &wire.ChatResponse{
							Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeThinking, Thinking: "long reasoning exhausted budget"}},
							StopReason: wire.StopReasonLength,
						}, nil
					}
					return &wire.ChatResponse{
						Blocks: []wire.ContentBlock{
							{Type: wire.BlockTypeThinking, Thinking: "brief thought"},
							{Type: wire.BlockTypeText, Text: "K8s Pod OOMKilled 排查"},
						},
						StopReason: wire.StopReasonStop,
					}, nil
				}
				return &wire.ChatResponse{
					Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "正在查看 pod events"}},
					StopReason: wire.StopReasonStop,
				}, nil
			},
		}

		st, orch := openAutoTitleTestEnv(t, 5*time.Second, client, func(ev Event) {
			if ev.Type == EventSessionTitleUpdated {
				titleEventReady <- ev
			}
		})

		sessID := "sess_inflight_length"
		seedTitleSession(t, st, sessID, store.DefaultSessionTitle, store.SessionTitleSourceDefault)

		if _, err := orch.RunTurn(ctx, sessID, "业务容器频繁 OOMKilled 重启", RunOptions{}); err != nil {
			t.Fatalf("RunTurn: %v", err)
		}

		select {
		case ev := <-titleEventReady:
			if ev.Title != "K8s Pod OOMKilled 排查" {
				t.Fatalf("unexpected title: %q", ev.Title)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for auto-title after length retry")
		}
		_ = orch.Close()

		mu.Lock()
		defer mu.Unlock()
		if len(seenMaxTokens) != 2 || seenMaxTokens[1] <= seenMaxTokens[0] {
			t.Fatalf("expected maxTokens bump on length retry, got %v", seenMaxTokens)
		}
	})
}

func TestAutoTitle_DeterministicFallbackAfterExhaustedAttempts(t *testing.T) {
	ctx := context.Background()
	var (
		sidecarCalls    atomic.Int32
		titleEventReady = make(chan Event, 2)
	)

	client := &titleTestUnifiedClient{
		fn: func(ctx context.Context, req wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
			if req.SystemPrompt == autoTitleSystemPrompt {
				sidecarCalls.Add(1)
				return &wire.ChatResponse{
					Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: ""}},
					StopReason: wire.StopReasonStop,
				}, nil
			}
			return &wire.ChatResponse{
				Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "已收到排查请求"}},
				StopReason: wire.StopReasonStop,
			}, nil
		},
	}

	st, orch := openAutoTitleTestEnv(t, 5*time.Second, client, func(ev Event) {
		if ev.Type == EventSessionTitleUpdated {
			titleEventReady <- ev
		}
	})

	sessID := "sess_fallback_exhausted"
	seedTitleSession(t, st, sessID, store.DefaultSessionTitle, store.SessionTitleSourceDefault)

	waitIdle := func(wantAttempts int) {
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			orch.mu.Lock()
			_, busy := orch.titleInFlight[sessID]
			attempts := orch.titleAttempts[sessID]
			orch.mu.Unlock()
			if !busy && attempts >= wantAttempts {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for auto-title attempt %d to settle", wantAttempts)
	}

	for turn := 1; turn <= autoTitleMaxAttempts; turn++ {
		msg := "请帮我排查 Nginx 504 网关超时"
		if turn > 1 {
			msg = "继续排查"
		}
		if _, err := orch.RunTurn(ctx, sessID, msg, RunOptions{}); err != nil {
			t.Fatalf("RunTurn %d: %v", turn, err)
		}
		waitIdle(turn)
	}

	select {
	case ev := <-titleEventReady:
		if ev.Title != "请帮我排查 Nginx 504 网关超时" || ev.TitleSource != store.SessionTitleSourceAuto {
			t.Fatalf("unexpected fallback title event: %+v", ev)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("expected deterministic fallback title after %d exhausted LLM attempts", autoTitleMaxAttempts)
	}

	// A 4th turn must not invoke sidecar again.
	if _, err := orch.RunTurn(ctx, sessID, "第四轮消息", RunOptions{}); err != nil {
		t.Fatalf("RunTurn 4: %v", err)
	}
	_ = orch.Close()

	if sidecarCalls.Load() != autoTitleMaxAttempts {
		t.Fatalf("expected exactly %d sidecar attempts, got %d", autoTitleMaxAttempts, sidecarCalls.Load())
	}
}

func TestAutoTitle_SelfHealsInvalidRequestByOmittingThinkingConfig(t *testing.T) {
	ctx := context.Background()
	var (
		mu              sync.Mutex
		seenReqs        []wire.ChatRequest
		titleEventReady = make(chan Event, 2)
	)

	client := &titleTestUnifiedClient{
		fn: func(ctx context.Context, req wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
			if req.SystemPrompt == autoTitleSystemPrompt {
				mu.Lock()
				seenReqs = append(seenReqs, req)
				callNum := len(seenReqs)
				mu.Unlock()
				if callNum == 1 {
					return nil, wire.NewAPIError(400, "invalid_request_error", "", "model does not support thinking parameter")
				}
				return &wire.ChatResponse{
					Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "Gateway 400 自愈命名"}},
					StopReason: wire.StopReasonStop,
				}, nil
			}
			return &wire.ChatResponse{
				Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "已开始排查"}},
				StopReason: wire.StopReasonStop,
			}, nil
		},
	}

	st, orch := openAutoTitleTestEnv(t, 5*time.Second, client, func(ev Event) {
		if ev.Type == EventSessionTitleUpdated {
			titleEventReady <- ev
		}
	})

	sessID := "sess_400_omit_thinking"
	seedTitleSession(t, st, sessID, store.DefaultSessionTitle, store.SessionTitleSourceDefault)

	if _, err := orch.RunTurn(ctx, sessID, "排查上游网关异常", RunOptions{}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}

	select {
	case ev := <-titleEventReady:
		if ev.Title != "Gateway 400 自愈命名" {
			t.Fatalf("unexpected title: %q", ev.Title)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for auto-title after 400 thinking fallback")
	}
	_ = orch.Close()

	mu.Lock()
	defer mu.Unlock()
	if len(seenReqs) != 2 {
		t.Fatalf("expected 2 in-flight calls, got %d", len(seenReqs))
	}
	if seenReqs[0].OmitThinkingConfig {
		t.Fatalf("expected 1st call OmitThinkingConfig=false")
	}
	if !seenReqs[1].OmitThinkingConfig || seenReqs[1].ThinkingLevel != "" || seenReqs[1].ThinkingBudget != 0 {
		t.Fatalf("expected 2nd call to omit thinking config, got omit=%v level=%q budget=%d",
			seenReqs[1].OmitThinkingConfig, seenReqs[1].ThinkingLevel, seenReqs[1].ThinkingBudget)
	}
}

func TestAutoTitle_RetriesHiddenReasoningInlineThinkAndNetOpError(t *testing.T) {
	t.Run("hidden_reasoning_tokens_with_stop_reason", func(t *testing.T) {
		ctx := context.Background()
		var (
			mu              sync.Mutex
			seenMax         []int
			titleEventReady = make(chan Event, 2)
		)
		client := &titleTestUnifiedClient{
			fn: func(ctx context.Context, req wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
				if req.SystemPrompt == autoTitleSystemPrompt {
					mu.Lock()
					seenMax = append(seenMax, req.MaxTokens)
					n := len(seenMax)
					mu.Unlock()
					if n == 1 {
						return &wire.ChatResponse{
							Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: ""}},
							StopReason: wire.StopReasonStop,
							Usage:      &wire.TokenUsage{OutputTokens: 512, ReasoningTokens: 512},
						}, nil
					}
					return &wire.ChatResponse{
						Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "隐藏推理重试成功"}},
						StopReason: wire.StopReasonStop,
					}, nil
				}
				return &wire.ChatResponse{
					Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "收到请求"}},
					StopReason: wire.StopReasonStop,
				}, nil
			},
		}

		st, orch := openAutoTitleTestEnv(t, 5*time.Second, client, func(ev Event) {
			if ev.Type == EventSessionTitleUpdated {
				titleEventReady <- ev
			}
		})
		sessID := "sess_hidden_reasoning"
		seedTitleSession(t, st, sessID, store.DefaultSessionTitle, store.SessionTitleSourceDefault)

		if _, err := orch.RunTurn(ctx, sessID, "排查数据库连接池满", RunOptions{}); err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		select {
		case ev := <-titleEventReady:
			if ev.Title != "隐藏推理重试成功" {
				t.Fatalf("unexpected title: %q", ev.Title)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for auto-title after hidden reasoning retry")
		}
		_ = orch.Close()

		mu.Lock()
		defer mu.Unlock()
		if len(seenMax) != 2 || seenMax[1] <= seenMax[0] {
			t.Fatalf("expected bumped maxTokens on hidden reasoning retry, got %v", seenMax)
		}
	})

	t.Run("inline_think_tag_with_stop_reason", func(t *testing.T) {
		ctx := context.Background()
		var (
			calls           atomic.Int32
			titleEventReady = make(chan Event, 2)
		)
		client := &titleTestUnifiedClient{
			fn: func(ctx context.Context, req wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
				if req.SystemPrompt == autoTitleSystemPrompt {
					if calls.Add(1) == 1 {
						return &wire.ChatResponse{
							Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "<think>still thinking about the problem..."}},
							StopReason: wire.StopReasonStop,
						}, nil
					}
					return &wire.ChatResponse{
						Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "内联思考标签重试成功"}},
						StopReason: wire.StopReasonStop,
					}, nil
				}
				return &wire.ChatResponse{
					Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "收到请求"}},
					StopReason: wire.StopReasonStop,
				}, nil
			},
		}

		st, orch := openAutoTitleTestEnv(t, 5*time.Second, client, func(ev Event) {
			if ev.Type == EventSessionTitleUpdated {
				titleEventReady <- ev
			}
		})
		sessID := "sess_inline_think"
		seedTitleSession(t, st, sessID, store.DefaultSessionTitle, store.SessionTitleSourceDefault)

		if _, err := orch.RunTurn(ctx, sessID, "排查服务内存泄漏", RunOptions{}); err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		select {
		case ev := <-titleEventReady:
			if ev.Title != "内联思考标签重试成功" {
				t.Fatalf("unexpected title: %q", ev.Title)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for auto-title after inline think retry")
		}
		_ = orch.Close()
	})
}

func TestAutoTitle_RetriggersPendingBoundaryAfterInFlightFailure(t *testing.T) {
	ctx := context.Background()
	var (
		mainStep        atomic.Int32
		titleCalls      atomic.Int32
		firstStarted    = make(chan struct{})
		releaseFirst    = make(chan struct{})
		titleEventReady = make(chan Event, 2)
		approvalReady   = make(chan PendingApproval, 2)
	)

	client := &titleTestUnifiedClient{
		fn: func(ctx context.Context, req wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
			if req.SystemPrompt == autoTitleSystemPrompt {
				n := titleCalls.Add(1)
				if n == 1 {
					close(firstStarted)
					<-releaseFirst
					// Simulate first attempt (triggered during approval wait) failing.
					return &wire.ChatResponse{
						Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: ""}},
						StopReason: wire.StopReasonStop,
					}, nil
				}
				return &wire.ChatResponse{
					Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "Nginx 重载审批排障"}},
					StopReason: wire.StopReasonStop,
				}, nil
			}
			if mainStep.Add(1) == 1 {
				return &wire.ChatResponse{
					Blocks: []wire.ContentBlock{
						{Type: wire.BlockTypeText, Text: "准备重载 nginx"},
						{Type: wire.BlockTypeToolCall, ToolCallID: "call_1", ToolName: ExecuteCommandToolName, Arguments: `{"node_id":"node_web1","command":"systemctl reload nginx","reason":"reload"}`},
					},
					StopReason: wire.StopReasonToolUse,
				}, nil
			}
			return &wire.ChatResponse{
				Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "已取消重载并完成检查"}},
				StopReason: wire.StopReasonStop,
			}, nil
		},
	}

	st, orch := openAutoTitleTestEnv(t, 5*time.Second, client, func(ev Event) {
		switch ev.Type {
		case EventSessionTitleUpdated:
			titleEventReady <- ev
		case EventApprovalRequired:
			if ev.Approval != nil {
				approvalReady <- *ev.Approval
			}
		}
	})

	sessID := "sess_pending_retrigger"
	seedTitleSession(t, st, sessID, store.DefaultSessionTitle, store.SessionTitleSourceDefault)

	runDone := make(chan error, 1)
	go func() {
		_, err := orch.RunTurn(ctx, sessID, "帮我重载 nginx 配置", RunOptions{})
		runDone <- err
	}()

	var ap PendingApproval
	select {
	case ap = <-approvalReady:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for approval")
	}

	// Ensure attempt 1 is actively in flight before resolving approval & finishing turn.
	select {
	case <-firstStarted:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for attempt 1 to start")
	}

	// Reject approval so the turn finishes (calling maybeTriggerAutoTitle while attempt 1 is still busy).
	if err := orch.SubmitApproval(ctx, ApprovalDecision{TaskID: ap.TaskID, Action: ApprovalActionReject, RejectReason: "暂不执行"}); err != nil {
		t.Fatalf("SubmitApproval: %v", err)
	}
	if err := <-runDone; err != nil {
		t.Fatalf("RunTurn failed: %v", err)
	}

	// Now let attempt 1 fail; the recorded pending completion trigger must automatically re-run attempt 2!
	close(releaseFirst)

	select {
	case ev := <-titleEventReady:
		if ev.Title != "Nginx 重载审批排障" {
			t.Fatalf("unexpected auto title: %q", ev.Title)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for retriggered auto-title after in-flight failure")
	}
	_ = orch.Close()

	if titleCalls.Load() != 2 {
		t.Fatalf("expected 2 sidecar calls (1 failed approval-wait + 1 retriggered completion), got %d", titleCalls.Load())
	}
}

func TestBuildManualAutoTitlePromptInputBoundsLongHistoryAndSkipsToolLogs(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	history := []*store.Message{
		{ID: "m0", Role: store.RoleSystem, Content: "— 已将节点 web-01 加入本次排障 —", CreatedAt: now},
		{ID: "m1", Role: store.RoleUser, Content: "排查 API 502 错误 " + strings.Repeat("甲", 600), CreatedAt: now.Add(time.Second)},
		{ID: "m2", Role: store.RoleAssistant, Content: "我先检查 nginx 日志", CreatedAt: now.Add(2 * time.Second)},
		{ID: "m3", Role: store.RoleTool, Content: "SUPER_HUGE_RAW_COMMAND_OUTPUT_MUST_NOT_APPEAR " + strings.Repeat("Z", 5000), CreatedAt: now.Add(3 * time.Second)},
		{ID: "m4", Role: store.RoleUser, Content: "发现上游 8080 端口连接拒绝", CreatedAt: now.Add(4 * time.Second)},
		{ID: "m5", Role: store.RoleAssistant, Content: "正在检查 systemd 服务状态", CreatedAt: now.Add(5 * time.Second)},
		{ID: "m6", Role: store.RoleUser, Content: "带密钥 Bearer sk-secret-token-999999999999 请继续定位 OOM 原因", CreatedAt: now.Add(6 * time.Second)},
		{ID: "m7", Role: store.RoleAssistant, Content: "确认 Java 进程触发 OOM Killer 导致 502 " + strings.Repeat("乙", 400), CreatedAt: now.Add(7 * time.Second)},
	}

	got, ok := buildManualAutoTitlePromptInput(ctx, nil, "sess_long", history, []string{"web-01", "app-01"})
	if !ok {
		t.Fatalf("expected hasConversation=true")
	}
	if strings.Contains(got, "SUPER_HUGE_RAW_COMMAND_OUTPUT_MUST_NOT_APPEAR") {
		t.Fatalf("tool output leaked into manual auto-title prompt: %q", got)
	}
	if strings.Contains(got, "sk-secret-token-999999999999") {
		t.Fatalf("secret was not redacted in manual auto-title prompt: %q", got)
	}
	if !strings.Contains(got, "排查 API 502 错误") {
		t.Fatalf("expected initial user request preserved, got %q", got)
	}
	if !strings.Contains(got, "OOM Killer") {
		t.Fatalf("expected recent conversation highlight preserved, got %q", got)
	}
	if utf8.RuneCountInString(got) > 1500 {
		t.Fatalf("expected bounded manual title prompt <= 1500 runes, got %d", utf8.RuneCountInString(got))
	}

	// System-only and tool-only history must be rejected as empty conversation.
	emptyPrompt, hasConv := buildManualAutoTitlePromptInput(ctx, nil, "sess_empty", []*store.Message{
		{ID: "s1", Role: store.RoleSystem, Content: "— 节点变更 —"},
		{ID: "t1", Role: store.RoleTool, Content: "stdout"},
	}, nil)
	if hasConv || emptyPrompt != "" {
		t.Fatalf("expected empty conversation for system/tool-only history, got (%q, %v)", emptyPrompt, hasConv)
	}
}

func TestGenerateSessionTitleManualOverwriteConcurrencyAndEmptyGuard(t *testing.T) {
	ctx := context.Background()

	var llmCalls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})

	client := &titleTestUnifiedClient{
		fn: func(reqCtx context.Context, req wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
			n := llmCalls.Add(1)
			if n == 1 {
				close(started)
				select {
				case <-release:
				case <-reqCtx.Done():
					return nil, reqCtx.Err()
				}
			}
			return &wire.ChatResponse{
				Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "Java 服务 OOM 导致 502 排查"}},
				StopReason: wire.StopReasonStop,
			}, nil
		},
	}

	var (
		evMu   sync.Mutex
		events []Event
	)
	st, orch := openAutoTitleTestEnv(t, 5*time.Second, client, func(ev Event) {
		evMu.Lock()
		events = append(events, ev)
		evMu.Unlock()
	})

	// 1. Empty session -> ErrSessionEmptyForTitle, zero LLM calls.
	emptySessID := "sess_manual_empty"
	seedTitleSession(t, st, emptySessID, "原标题", store.SessionTitleSourceManual)
	if _, err := orch.GenerateSessionTitle(ctx, emptySessID, RunOptions{}); !errors.Is(err, ErrSessionEmptyForTitle) {
		t.Fatalf("empty session GenerateSessionTitle err = %v, want ErrSessionEmptyForTitle", err)
	}
	if llmCalls.Load() != 0 {
		t.Fatalf("empty session triggered %d LLM calls, want 0", llmCalls.Load())
	}

	// 2. Session with existing manual title -> concurrent calls: one succeeds and overwrites manual title,
	//    the other receives ErrAutoTitleInProgress with only 1 total LLM call.
	sessID := "sess_manual_overwrite"
	seedTitleSession(t, st, sessID, "人工自定义标题", store.SessionTitleSourceManual)
	now := time.Now().UTC()
	if err := st.Messages().Create(ctx, &store.Message{
		ID:            "msg_u1",
		SessionID:     sessID,
		Role:          store.RoleUser,
		Content:       "生产接口 502，怀疑是 Java OOM",
		ToolCallsJSON: "[]",
		CreatedAt:     now,
	}); err != nil {
		t.Fatalf("create user message: %v", err)
	}

	type callOutcome struct {
		res *AutoTitleResult
		err error
	}
	firstDone := make(chan callOutcome, 1)
	go func() {
		res, err := orch.GenerateSessionTitle(ctx, sessID, RunOptions{})
		firstDone <- callOutcome{res: res, err: err}
	}()

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for first GenerateSessionTitle LLM call")
	}

	// Second concurrent call on same session must fail fast with ErrAutoTitleInProgress.
	if _, err := orch.GenerateSessionTitle(ctx, sessID, RunOptions{}); !errors.Is(err, ErrAutoTitleInProgress) {
		t.Fatalf("concurrent GenerateSessionTitle err = %v, want ErrAutoTitleInProgress", err)
	}

	close(release)
	out := <-firstDone
	if out.err != nil {
		t.Fatalf("first GenerateSessionTitle failed: %v", out.err)
	}
	if out.res == nil || out.res.Title != "Java 服务 OOM 导致 502 排查" || out.res.TitleSource != store.SessionTitleSourceAuto {
		t.Fatalf("unexpected AutoTitleResult: %+v", out.res)
	}
	if llmCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 LLM call across concurrent requests, got %d", llmCalls.Load())
	}

	persisted, err := st.Sessions().GetByID(ctx, sessID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if persisted.Title != "Java 服务 OOM 导致 502 排查" || persisted.TitleSource != store.SessionTitleSourceAuto {
		t.Fatalf("persisted session mismatch: title=%q source=%q", persisted.Title, persisted.TitleSource)
	}

	evMu.Lock()
	var foundForceEvent bool
	for _, ev := range events {
		if ev.Type == EventSessionTitleUpdated && ev.SessionID == sessID && ev.Title == "Java 服务 OOM 导致 502 排查" && ev.Force {
			foundForceEvent = true
		}
	}
	evMu.Unlock()
	if !foundForceEvent {
		t.Fatalf("expected EventSessionTitleUpdated with Force=true")
	}
}

func TestGenerateSessionTitleOptimisticLockConflictAndUpdatedAtTolerance(t *testing.T) {
	t.Run("concurrent_manual_rename_returns_conflict_without_overwriting_or_emitting_sse", func(t *testing.T) {
		ctx := context.Background()
		started := make(chan struct{})
		release := make(chan struct{})

		client := &titleTestUnifiedClient{
			fn: func(reqCtx context.Context, req wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
				close(started)
				select {
				case <-release:
				case <-reqCtx.Done():
					return nil, reqCtx.Err()
				}
				return &wire.ChatResponse{
					Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "迟到的 AI 标题不应覆盖"}},
					StopReason: wire.StopReasonStop,
				}, nil
			},
		}

		var titleEvents atomic.Int32
		st, orch := openAutoTitleTestEnv(t, 5*time.Second, client, func(ev Event) {
			if ev.Type == EventSessionTitleUpdated {
				titleEvents.Add(1)
			}
		})

		sessID := "sess_f02_conflict"
		seedTitleSession(t, st, sessID, "旧标题", store.SessionTitleSourceAuto)
		if err := st.Messages().Create(ctx, &store.Message{
			ID:            "msg_f02_c1",
			SessionID:     sessID,
			Role:          store.RoleUser,
			Content:       "排查容器 OOMKilled",
			ToolCallsJSON: "[]",
			CreatedAt:     time.Now().UTC(),
		}); err != nil {
			t.Fatalf("create message: %v", err)
		}

		errCh := make(chan error, 1)
		go func() {
			_, err := orch.GenerateSessionTitle(ctx, sessID, RunOptions{})
			errCh <- err
		}()

		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for LLM call to start")
		}

		// Concurrent manual rename while LLM is blocked.
		sess, err := st.Sessions().GetByID(ctx, sessID)
		if err != nil {
			t.Fatalf("GetByID: %v", err)
		}
		sess.Title = "人工最新命名"
		sess.TitleSource = store.SessionTitleSourceManual
		sess.UpdatedAt = time.Now().UTC().Add(time.Second)
		if err := st.Sessions().Update(ctx, sess); err != nil {
			t.Fatalf("Update manual rename: %v", err)
		}

		close(release)
		gotErr := <-errCh
		if !errors.Is(gotErr, ErrAutoTitleConflict) {
			t.Fatalf("GenerateSessionTitle err = %v, want ErrAutoTitleConflict", gotErr)
		}

		after, err := st.Sessions().GetByID(ctx, sessID)
		if err != nil {
			t.Fatalf("GetByID after conflict: %v", err)
		}
		if after.Title != "人工最新命名" || after.TitleSource != store.SessionTitleSourceManual {
			t.Fatalf("manual title overwritten: got (%q, %q)", after.Title, after.TitleSource)
		}
		if titleEvents.Load() != 0 {
			t.Fatalf("expected 0 SSE title events on conflict, got %d", titleEvents.Load())
		}
	})

	t.Run("updated_at_refresh_without_title_change_still_succeeds", func(t *testing.T) {
		ctx := context.Background()
		started := make(chan struct{})
		release := make(chan struct{})

		client := &titleTestUnifiedClient{
			fn: func(reqCtx context.Context, req wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
				close(started)
				select {
				case <-release:
				case <-reqCtx.Done():
					return nil, reqCtx.Err()
				}
				return &wire.ChatResponse{
					Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "容器 OOM 与内存限制排查"}},
					StopReason: wire.StopReasonStop,
				}, nil
			},
		}

		var titleEvents atomic.Int32
		st, orch := openAutoTitleTestEnv(t, 5*time.Second, client, func(ev Event) {
			if ev.Type == EventSessionTitleUpdated && ev.Force {
				titleEvents.Add(1)
			}
		})

		sessID := "sess_f02_touch_ok"
		seedTitleSession(t, st, sessID, "旧自动标题", store.SessionTitleSourceAuto)
		now := time.Now().UTC()
		if err := st.Messages().Create(ctx, &store.Message{
			ID:            "msg_f02_t1",
			SessionID:     sessID,
			Role:          store.RoleUser,
			Content:       "排查容器 OOMKilled",
			ToolCallsJSON: "[]",
			CreatedAt:     now,
		}); err != nil {
			t.Fatalf("create message: %v", err)
		}

		type outcome struct {
			res *AutoTitleResult
			err error
		}
		doneCh := make(chan outcome, 1)
		go func() {
			res, err := orch.GenerateSessionTitle(ctx, sessID, RunOptions{})
			doneCh <- outcome{res: res, err: err}
		}()

		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for LLM call to start")
		}

		// Simulate message/node activity bumping updated_at without changing title/title_source.
		if err := st.Sessions().TouchUpdatedAt(ctx, sessID, now.Add(5*time.Second)); err != nil {
			t.Fatalf("TouchUpdatedAt: %v", err)
		}

		close(release)
		out := <-doneCh
		if out.err != nil {
			t.Fatalf("GenerateSessionTitle failed despite unchanged title: %v", out.err)
		}
		if out.res == nil || out.res.Title != "容器 OOM 与内存限制排查" {
			t.Fatalf("unexpected AutoTitleResult: %+v", out.res)
		}
		if titleEvents.Load() != 1 {
			t.Fatalf("expected 1 forced SSE title event, got %d", titleEvents.Load())
		}
	})
}
