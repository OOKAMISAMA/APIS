package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/ai"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
	"github.com/OOKAMISAMA/APIS/internal/server/attachments"
	"github.com/OOKAMISAMA/APIS/internal/server/guard"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

type p3bCountingLLM struct {
	calls   atomic.Int32
	handler func(ctx context.Context, callIdx int, req wire.ChatRequest, onEvent func(wire.StreamEvent)) (*wire.ChatResponse, error)
}

func (m *p3bCountingLLM) SupportsVision() bool { return true }

func (m *p3bCountingLLM) StreamChat(
	ctx context.Context,
	req wire.ChatRequest,
	onEvent func(wire.StreamEvent),
) (*wire.ChatResponse, error) {
	idx := int(m.calls.Add(1))
	if m.handler != nil {
		return m.handler(ctx, idx, req, onEvent)
	}
	return &wire.ChatResponse{
		Model:      "gpt-4o",
		StopReason: wire.StopReasonStop,
		Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "mock ok"}},
	}, nil
}

func (m *p3bCountingLLM) TestConnection(_ context.Context) (*wire.ConnectionTestResult, error) {
	return &wire.ConnectionTestResult{OK: true}, nil
}

type p3bFakeDispatcher struct {
	mu     sync.Mutex
	states map[string]hub.NodeState
}

func newP3BFakeDispatcher() *p3bFakeDispatcher {
	return &p3bFakeDispatcher{states: make(map[string]hub.NodeState)}
}

func (d *p3bFakeDispatcher) DispatchCommand(
	_ context.Context,
	nodeID string,
	req protocol.ExecReqPayload,
	_ hub.TaskHandler,
) (ai.DispatchedTask, error) {
	ch := make(chan hub.TaskResult, 1)
	ch <- hub.TaskResult{
		TaskID:     req.TaskID,
		NodeID:     nodeID,
		ExitCode:   0,
		Status:     string(protocol.ExecStatusCompleted),
		DurationMS: 12,
	}
	close(ch)
	return &fakeDispatchedTask{ch: ch}, nil
}

func (d *p3bFakeDispatcher) CancelCommand(_ context.Context, _, _ string) error { return nil }

func (d *p3bFakeDispatcher) GetNodeState(nodeID string) (hub.NodeState, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	st, ok := d.states[nodeID]
	return st, ok
}

// faultInjectStore wraps a real store.Store to inject a deterministic error
// into Sessions().ForkSession while letting tests inspect on-disk state right
// before the transaction fails.
type faultInjectStore struct {
	store.Store
	sessRepo *faultInjectSessionRepo
}

func (s *faultInjectStore) Sessions() store.SessionRepository {
	return s.sessRepo
}

type faultInjectSessionRepo struct {
	store.SessionRepository
	beforeFork func(params store.ForkSessionParams) error
}

func (r *faultInjectSessionRepo) ForkSession(ctx context.Context, params store.ForkSessionParams) (*store.ForkSessionResult, error) {
	if r.beforeFork != nil {
		if err := r.beforeFork(params); err != nil {
			return nil, err
		}
	}
	return r.SessionRepository.ForkSession(ctx, params)
}

type p3bHarness struct {
	t           *testing.T
	tmpDir      string
	dbPath      string
	store       *store.SQLiteStore
	wrapped     store.Store
	attStore    *attachments.LocalStore
	orch        *ai.Orchestrator
	llm         *p3bCountingLLM
	dispatcher  *p3bFakeDispatcher
	server      *Server
	handler     http.Handler
	adminToken  string
	adminCookie *http.Cookie
	now         time.Time
}

type p3bHarnessOpts struct {
	llmHandler func(ctx context.Context, callIdx int, req wire.ChatRequest, onEvent func(wire.StreamEvent)) (*wire.ChatResponse, error)
	wrapStore  func(base *store.SQLiteStore) store.Store
	maxAttSess int
}

func newP3BHarness(t *testing.T, opts p3bHarnessOpts) *p3bHarness {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "phase3b_api.db")

	st, err := store.OpenSQLite(ctx, dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	attStore, err := attachments.NewLocalStore(filepath.Join(tmpDir, "attachments"))
	if err != nil {
		t.Fatalf("NewLocalStore: %v", err)
	}

	if err := st.LLMProviders().Create(ctx, &store.LLMProvider{
		ID:           "prov_p3b",
		Name:         "P3B Vision GPT-4o",
		ProviderType: store.ProviderTypeOpenAI,
		WireAPI:      store.WireAPIOpenAIChat,
		AuthType:     store.AuthTypeNone,
		BaseURL:      "https://api.example.invalid/v1",
		ModelID:      "gpt-4o",
		Temperature:  0.1,
		MaxToolSteps: 10,
		IsDefault:    true,
	}); err != nil {
		t.Fatalf("create default llm provider: %v", err)
	}

	llm := &p3bCountingLLM{handler: opts.llmHandler}
	disp := newP3BFakeDispatcher()
	broker := NewSSEBroker()
	t.Cleanup(broker.Close)

	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }

	var activeStore store.Store = st
	if opts.wrapStore != nil {
		activeStore = opts.wrapStore(st)
	}

	orch, err := ai.NewOrchestrator(ai.OrchestratorConfig{
		Store:            activeStore,
		Attachments:      attStore,
		Dispatcher:       disp,
		Guard:            guard.NewDefault(),
		UnifiedLLMClient: llm,
		Now:              nowFn,
		EventSink:        broker.PublishAIEvent,
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	t.Cleanup(func() { _ = orch.Close() })

	maxPerSess := opts.maxAttSess
	if maxPerSess <= 0 {
		maxPerSess = 200
	}

	// Seed admin password hash once without triggering 64 MiB Argon2id per subtest
	// (avoids unnecessary Windows ThreadSanitizer shadow memory pressure).
	if err := st.Settings().Set(ctx, &store.Setting{
		Key:       store.SettingKeyAdminPasswordHash,
		ValueJSON: `"$argon2id$v=19$m=65536,t=3,p=2$cDNidGVzdHNhbHQxMjM0NQ$cDNidGVzdGhhc2gxMjM0NTY3ODkwMTIzNDU2Nzg5MDE"`,
		UpdatedAt: now,
	}); err != nil {
		t.Fatalf("seed admin password hash: %v", err)
	}

	srv, err := NewServer(ServerConfig{
		Store:        activeStore,
		Orchestrator: orch,
		SSEBroker:    broker,
		JWTSecret:    []byte("p3b-redteam-jwt-secret-key-32-bytes!"),
		Now:          nowFn,
		Attachments: AttachmentConfig{
			Store:               attStore,
			MaxPerSession:       maxPerSess,
			MaxTotalBytes:       512 * 1024 * 1024,
			MaxTotalBytesSet:    true,
			DisableBackgroundGC: true,
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	handler := srv.Handler()

	adminToken, _, err := srv.auth.issueToken()
	if err != nil {
		t.Fatalf("issue admin token: %v", err)
	}

	return &p3bHarness{
		t:          t,
		tmpDir:     tmpDir,
		dbPath:     dbPath,
		store:      st,
		wrapped:    activeStore,
		attStore:   attStore,
		orch:       orch,
		llm:        llm,
		dispatcher: disp,
		server:     srv,
		handler:    handler,
		adminToken: adminToken,
		now:        now,
	}
}

func (h *p3bHarness) doAdminJSON(method, path string, body any) *httptest.ResponseRecorder {
	h.t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			h.t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, reader)
	req.Header.Set("Authorization", "Bearer "+h.adminToken)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	return rec
}

func (h *p3bHarness) doServiceTokenJSON(method, path, rawServiceToken string, body any) *httptest.ResponseRecorder {
	h.t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			h.t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, reader)
	req.Header.Set("Authorization", "Bearer "+rawServiceToken)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	return rec
}

func (h *p3bHarness) seedNode(id, name string) {
	h.t.Helper()
	if err := h.store.Nodes().Create(context.Background(), &store.Node{
		ID:          id,
		Name:        name,
		SecretHash:  "hash_" + id,
		Status:      store.NodeStatusOnline,
		ConnectMode: protocol.ConnectModeDirect,
		CreatedAt:   h.now,
	}); err != nil {
		h.t.Fatalf("seedNode %s: %v", id, err)
	}
}

func (h *p3bHarness) createTinyPNG(c color.RGBA) []byte {
	h.t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for y := 0; y < 8; y++ {
		for x := 0; x < 8; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		h.t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func (h *p3bHarness) uploadAttachment(sessionID, filename string, pngBytes []byte) AttachmentUploadResponse {
	h.t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	hdr := make(textproto.MIMEHeader)
	hdr.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename="%s"`, filename))
	hdr.Set("Content-Type", "image/png")
	part, err := mw.CreatePart(hdr)
	if err != nil {
		h.t.Fatalf("create multipart part: %v", err)
	}
	if _, err := part.Write(pngBytes); err != nil {
		h.t.Fatalf("write multipart bytes: %v", err)
	}
	if err := mw.Close(); err != nil {
		h.t.Fatalf("close multipart writer: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/sessions/"+sessionID+"/attachments", &body)
	req.Header.Set("Authorization", "Bearer "+h.adminToken)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		h.t.Fatalf("upload attachment failed: status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp AttachmentUploadResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		h.t.Fatalf("decode upload resp: %v", err)
	}
	return resp
}

func mustMarshalBlocksEnvelope(t *testing.T, blocks []wire.ContentBlock) string {
	t.Helper()
	raw, err := json.Marshal(wire.MessageBlocksEnvelope{
		Version: 1,
		Blocks:  blocks,
	})
	if err != nil {
		t.Fatalf("marshal blocks envelope: %v", err)
	}
	return string(raw)
}

func mustDecodeAPIError(t *testing.T, rec *httptest.ResponseRecorder) (code, msg string) {
	t.Helper()
	var payload map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode api error (status=%d body=%s): %v", rec.Code, rec.Body.String(), err)
	}
	return payload["code"], payload["error"]
}

func queryTableCount(t *testing.T, dbPath, table string) int {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open sqlite for count: %v", err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow("SELECT COUNT(1) FROM " + table).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

// TestSecurity_P3B01_ForkBoundaryAtomicityAndRuntimeMutex verifies P3B-01:
//   - Running session -> 409 SESSION_RUNNING_CANNOT_FORK
//   - Pending approval session (both in-memory orchestrator & DB status) -> 409 SESSION_PENDING_APPROVAL_CANNOT_FORK
//   - Assistant with tool_calls -> 409 INVALID_FORK_BOUNDARY
//   - Intermediate tool message in concurrent batch -> 409 INVALID_FORK_BOUNDARY
//   - Valid user / closing tool / closed assistant -> 201 Created with ZERO AI inference triggered
func TestSecurity_P3B01_ForkBoundaryAtomicityAndRuntimeMutex(t *testing.T) {
	ctx := context.Background()

	// Part A: Running session & Pending approval conflict ordering.
	t.Run("running_and_pending_approval_return_distinct_409", func(t *testing.T) {
		releaseLLM := make(chan struct{})
		enteredLLM := make(chan struct{})
		var llmEnteredOnce sync.Once

		h := newP3BHarness(t, p3bHarnessOpts{
			llmHandler: func(ctx context.Context, callIdx int, _ wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
				if callIdx == 1 {
					// Step 1: hold inside LLM stream to simulate active running session without pending approvals.
					llmEnteredOnce.Do(func() { close(enteredLLM) })
					select {
					case <-releaseLLM:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
					// Emit an L2 mutating command that triggers human-in-the-loop pending approval.
					return &wire.ChatResponse{
						Model:      "gpt-4o",
						StopReason: wire.StopReasonToolUse,
						Blocks: []wire.ContentBlock{
							{
								Type:       wire.BlockTypeToolCall,
								ToolCallID: "call_l2_restart",
								ToolName:   ai.ExecuteCommandToolName,
								Arguments:  `{"node_id":"node_p3b01","command":"systemctl restart nginx"}`,
							},
						},
					}, nil
				}
				return &wire.ChatResponse{
					Model:      "gpt-4o",
					StopReason: wire.StopReasonStop,
					Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "done"}},
				}, nil
			},
		})
		h.seedNode("node_p3b01", "web-01")
		if err := h.store.Sessions().Create(ctx, &store.Session{
			ID:        "sess_live",
			Title:     "Live Troubleshooting",
			CreatedAt: h.now,
			UpdatedAt: h.now,
		}); err != nil {
			t.Fatalf("create session: %v", err)
		}
		if err := h.store.Sessions().AddNode(ctx, &store.SessionNode{
			SessionID:  "sess_live",
			NodeID:     "node_p3b01",
			ColorToken: "blue",
			AddedAt:    h.now,
		}); err != nil {
			t.Fatalf("bind node: %v", err)
		}
		if err := h.store.Messages().Create(ctx, &store.Message{
			ID:        "msg_seed_u1",
			SessionID: "sess_live",
			Role:      store.RoleUser,
			Content:   "seed user msg",
			Seq:       1,
			CreatedAt: h.now,
		}); err != nil {
			t.Fatalf("seed message: %v", err)
		}

		// Launch RunTurn in background.
		runDone := make(chan struct{})
		go func() {
			defer close(runDone)
			_, _ = h.orch.RunTurn(context.Background(), "sess_live", "restart nginx if needed", ai.RunOptions{})
		}()

		select {
		case <-enteredLLM:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for orchestrator RunTurn to enter LLM stream")
		}

		// While actively streaming (no pending approval yet) -> 409 SESSION_RUNNING_CANNOT_FORK.
		recRunning := h.doAdminJSON(http.MethodPost, "/api/v1/sessions/sess_live/fork", map[string]any{
			"up_to_message_id": "msg_seed_u1",
		})
		if recRunning.Code != http.StatusConflict {
			t.Fatalf("running session fork status = %d, want 409; body=%s", recRunning.Code, recRunning.Body.String())
		}
		if code, _ := mustDecodeAPIError(t, recRunning); code != errCodeSessionRunningCannotFork {
			t.Fatalf("running session fork code = %q, want %q", code, errCodeSessionRunningCannotFork)
		}

		// Release LLM so orchestrator suspends waiting for L2 approval (both activeRuns AND pending are live!).
		close(releaseLLM)
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if len(h.orch.ListPendingApprovals("sess_live")) > 0 {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if len(h.orch.ListPendingApprovals("sess_live")) == 0 {
			t.Fatal("expected pending L2 approval to register in orchestrator")
		}

		// With pending approval active (even while RunTurn is still open) -> MUST prioritize 409 SESSION_PENDING_APPROVAL_CANNOT_FORK.
		recPending := h.doAdminJSON(http.MethodPost, "/api/v1/sessions/sess_live/fork", map[string]any{
			"up_to_message_id": "msg_seed_u1",
		})
		if recPending.Code != http.StatusConflict {
			t.Fatalf("pending approval fork status = %d, want 409; body=%s", recPending.Code, recPending.Body.String())
		}
		if code, _ := mustDecodeAPIError(t, recPending); code != errCodeSessionPendingApprovalCannotFork {
			t.Fatalf("pending approval fork code = %q, want %q", code, errCodeSessionPendingApprovalCannotFork)
		}

		// Abort run cleanly so test exits fast without leaks.
		_ = h.orch.AbortSession(ctx, "sess_live")
		select {
		case <-runDone:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for aborted RunTurn to finish")
		}
	})

	// Part B: Turn boundaries (illegal -> 409, legal -> 201 + 0 LLM calls).
	t.Run("turn_boundary_validation_and_zero_inference", func(t *testing.T) {
		h := newP3BHarness(t, p3bHarnessOpts{})
		h.seedNode("node_b1", "api-01")

		if err := h.store.Sessions().Create(ctx, &store.Session{
			ID:        "sess_b1",
			Title:     "Gateway 502",
			CreatedAt: h.now,
			UpdatedAt: h.now,
		}); err != nil {
			t.Fatalf("create session: %v", err)
		}
		_ = h.store.Sessions().AddNode(ctx, &store.SessionNode{
			SessionID:  "sess_b1",
			NodeID:     "node_b1",
			ColorToken: "blue",
			AddedAt:    h.now,
		})

		msgs := []*store.Message{
			{
				ID:        "m_u1",
				SessionID: "sess_b1",
				Role:      store.RoleUser,
				Content:   "Check nginx & systemd",
				Seq:       1,
				CreatedAt: h.now,
			},
			{
				ID:            "m_a1_tc",
				SessionID:     "sess_b1",
				Role:          store.RoleAssistant,
				Content:       "Running parallel diagnostics",
				ToolCallsJSON: `[{"id":"tc_1","type":"function","function":{"name":"execute_command","arguments":"{}"}},{"id":"tc_2","type":"function","function":{"name":"execute_command","arguments":"{}"}}]`,
				BlocksJSON: mustMarshalBlocksEnvelope(t, []wire.ContentBlock{
					{Type: wire.BlockTypeText, Text: "Running parallel diagnostics"},
					{Type: wire.BlockTypeToolCall, ToolCallID: "tc_1", ToolName: ai.ExecuteCommandToolName, Arguments: `{}`},
					{Type: wire.BlockTypeToolCall, ToolCallID: "tc_2", ToolName: ai.ExecuteCommandToolName, Arguments: `{}`},
				}),
				Seq:       2,
				CreatedAt: h.now.Add(1 * time.Second),
			},
			{
				ID:            "m_t1",
				SessionID:     "sess_b1",
				Role:          store.RoleTool,
				Content:       "nginx active",
				ToolCallsJSON: `{"tool_call_id":"tc_1","name":"execute_command"}`,
				BlocksJSON: mustMarshalBlocksEnvelope(t, []wire.ContentBlock{
					{Type: wire.BlockTypeToolResult, ToolCallID: "tc_1", ToolName: ai.ExecuteCommandToolName, ToolResultText: "nginx active"},
				}),
				Seq:       3,
				CreatedAt: h.now.Add(2 * time.Second),
			},
			{
				ID:            "m_t2",
				SessionID:     "sess_b1",
				Role:          store.RoleTool,
				Content:       "php-fpm failed",
				ToolCallsJSON: `{"tool_call_id":"tc_2","name":"execute_command"}`,
				BlocksJSON: mustMarshalBlocksEnvelope(t, []wire.ContentBlock{
					{Type: wire.BlockTypeToolResult, ToolCallID: "tc_2", ToolName: ai.ExecuteCommandToolName, ToolResultText: "php-fpm failed"},
				}),
				Seq:       4,
				CreatedAt: h.now.Add(3 * time.Second),
			},
			{
				ID:            "m_a2_done",
				SessionID:     "sess_b1",
				Role:          store.RoleAssistant,
				Content:       "Root cause is php-fpm.",
				ToolCallsJSON: "[]",
				BlocksJSON: mustMarshalBlocksEnvelope(t, []wire.ContentBlock{
					{Type: wire.BlockTypeText, Text: "Root cause is php-fpm."},
				}),
				Seq:       5,
				CreatedAt: h.now.Add(4 * time.Second),
			},
		}
		for _, m := range msgs {
			if err := h.store.Messages().Create(ctx, m); err != nil {
				t.Fatalf("seed message %s: %v", m.ID, err)
			}
		}

		// Illegal: assistant with tool_calls -> 409 INVALID_FORK_BOUNDARY.
		for _, badID := range []string{"m_a1_tc", "m_t1"} {
			rec := h.doAdminJSON(http.MethodPost, "/api/v1/sessions/sess_b1/fork", map[string]any{
				"up_to_message_id": badID,
			})
			if rec.Code != http.StatusConflict {
				t.Fatalf("boundary %s: status=%d, want 409; body=%s", badID, rec.Code, rec.Body.String())
			}
			if code, _ := mustDecodeAPIError(t, rec); code != errCodeInvalidForkBoundary {
				t.Fatalf("boundary %s: code=%q, want %q", badID, code, errCodeInvalidForkBoundary)
			}
		}

		// Legal: user (m_u1), closing tool (m_t2), closed assistant (m_a2_done).
		validCases := []struct {
			msgID     string
			wantCount int
		}{
			{msgID: "m_u1", wantCount: 1},
			{msgID: "m_t2", wantCount: 4},
			{msgID: "m_a2_done", wantCount: 5},
		}
		for _, tc := range validCases {
			rec := h.doAdminJSON(http.MethodPost, "/api/v1/sessions/sess_b1/fork", map[string]any{
				"up_to_message_id": tc.msgID,
			})
			if rec.Code != http.StatusCreated {
				t.Fatalf("valid boundary %s: status=%d, want 201; body=%s", tc.msgID, rec.Code, rec.Body.String())
			}
			var resp ForkSessionResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode fork resp: %v", err)
			}
			if resp.CopiedMessageCount != tc.wantCount {
				t.Fatalf("boundary %s: copied_message_count=%d, want %d", tc.msgID, resp.CopiedMessageCount, tc.wantCount)
			}
			if resp.Session.Title != "Gateway 502 (分支)" || resp.Session.TitleSource != store.SessionTitleSourceManual {
				t.Fatalf("unexpected default title/source: %q / %q", resp.Session.Title, resp.Session.TitleSource)
			}
			if resp.Session.ForkedFromSessionID != "sess_b1" || resp.Session.ForkedFromMessageID != tc.msgID || resp.Session.ForkedFromTitle != "Gateway 502" {
				t.Fatalf("unexpected lineage in SessionResponse: %+v", resp.Session)
			}
			if !strings.HasPrefix(resp.RedirectURL, "/workbench?session="+resp.Session.ID) {
				t.Fatalf("unexpected redirect_url: %q", resp.RedirectURL)
			}
		}

		// Verify GET /api/v1/sessions list also projects forked_from_* fields.
		listRec := h.doAdminJSON(http.MethodGet, "/api/v1/sessions", nil)
		if listRec.Code != http.StatusOK {
			t.Fatalf("list sessions status=%d", listRec.Code)
		}
		var listResp SessionListResponse
		if err := json.Unmarshal(listRec.Body.Bytes(), &listResp); err != nil {
			t.Fatalf("decode list sessions: %v", err)
		}
		forkedListed := 0
		for _, s := range listResp.Sessions {
			if s.ForkedFromSessionID == "sess_b1" && s.ForkedFromTitle == "Gateway 502" && s.ForkedFromMessageID != "" {
				forkedListed++
			}
		}
		if forkedListed != 3 {
			t.Fatalf("expected 3 forked sessions with lineage in GET /api/v1/sessions, got %d", forkedListed)
		}

		// Hard invariant: Fork NEVER triggers AI inference.
		if gotCalls := h.llm.calls.Load(); gotCalls != 0 {
			t.Fatalf("fork triggered %d LLM calls, want 0", gotCalls)
		}
	})
}

// TestSecurity_P3B02_ZeroAutoModeCarryoverAndImmutableAuditLedger verifies P3B-02:
//   - Active auto_mode_until on source is unconditionally reset to NULL on fork.
//   - scope_generation is reset to 0 on fork.
//   - Deleted source nodes are filtered out and reported in dropped_node_ids.
//   - command_executions, external_executions, triage_runs, and triage_executions
//     gain STRICTLY ZERO new rows on fork.
func TestSecurity_P3B02_ZeroAutoModeCarryoverAndImmutableAuditLedger(t *testing.T) {
	ctx := context.Background()
	h := newP3BHarness(t, p3bHarnessOpts{})

	h.seedNode("node_alive", "alive-01")
	h.seedNode("node_deleted", "deleted-02")

	autoUntil := h.now.Add(30 * time.Minute)
	if err := h.store.Sessions().Create(ctx, &store.Session{
		ID:            "sess_sec",
		Title:         "Auto Mode Active Session",
		AutoModeUntil: &autoUntil,
		CreatedAt:     h.now,
		UpdatedAt:     h.now,
	}); err != nil {
		t.Fatalf("create session: %v", err)
	}
	_ = h.store.Sessions().AddNode(ctx, &store.SessionNode{SessionID: "sess_sec", NodeID: "node_alive", ColorToken: "blue", AddedAt: h.now})
	_ = h.store.Sessions().AddNode(ctx, &store.SessionNode{SessionID: "sess_sec", NodeID: "node_deleted", ColorToken: "purple", AddedAt: h.now.Add(time.Second)})
	// Delete node_deleted so session_nodes cascades while session_node_history records it.
	if err := h.store.Nodes().Delete(ctx, "node_deleted"); err != nil {
		t.Fatalf("delete node_deleted: %v", err)
	}

	if err := h.store.Messages().Create(ctx, &store.Message{
		ID:        "msg_sec_1",
		SessionID: "sess_sec",
		Role:      store.RoleUser,
		Content:   "Investigate alerts",
		Seq:       1,
		CreatedAt: h.now,
	}); err != nil {
		t.Fatalf("seed message: %v", err)
	}

	// Seed audit tables (command_executions, triage_runs, triage_executions).
	exitZero := 0
	if err := h.store.CommandExecutions().Create(ctx, &store.CommandExecution{
		ID:              "exec_src_1",
		SessionID:       "sess_sec",
		NodeID:          "node_alive",
		OriginalCommand: "uptime",
		FinalCommand:    "uptime",
		RiskLevel:       store.RiskLevelL1,
		TriggerType:     store.TriggerL1Auto,
		Status:          "completed",
		ExitCode:        &exitZero,
		DurationMS:      150,
		CreatedAt:       h.now,
	}); err != nil {
		t.Fatalf("seed command execution: %v", err)
	}
	parentID := "sess_sec"
	if err := h.store.Triage().CreateRun(ctx, &store.TriageRun{
		ID:               "tri_src_1",
		OriginKind:       store.TriageOriginWebSubagent,
		ParentSessionID:  &parentID,
		ParentToolCallID: "call_sub_1",
		NodeIDsJSON:      `["node_alive"]`,
		Objective:        "Inspect dmesg",
		Status:           store.TriageRunStatusCompleted,
		StepsUsed:        2,
		MaxSteps:         5,
		StartedAt:        h.now,
		CreatedAt:        h.now,
	}); err != nil {
		t.Fatalf("seed triage run: %v", err)
	}
	if err := h.store.Triage().CreateExecution(ctx, &store.TriageExecution{
		ID:            "texec_src_1",
		TriageRunID:   "tri_src_1",
		StepIndex:     1,
		NodeID:        "node_alive",
		Command:       "dmesg | tail -n 20",
		CommandSHA256: "deadbeef0123456789abcdef0123456789abcdef0123456789abcdef01234567",
		RiskLevel:     store.RiskLevelL1,
		Status:        store.TriageExecStatusCompleted,
		StartedAt:     &h.now,
		CreatedAt:     h.now,
	}); err != nil {
		t.Fatalf("seed triage execution: %v", err)
	}

	beforeCmd := queryTableCount(t, h.dbPath, "command_executions")
	beforeExt := queryTableCount(t, h.dbPath, "external_executions")
	beforeTri := queryTableCount(t, h.dbPath, "triage_runs")
	beforeTEx := queryTableCount(t, h.dbPath, "triage_executions")

	rec := h.doAdminJSON(http.MethodPost, "/api/v1/sessions/sess_sec/fork", map[string]any{
		"up_to_message_id": "msg_sec_1",
		"title":            "Safe Fork",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("fork failed: status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp ForkSessionResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode fork resp: %v", err)
	}

	// Assert zero auto_mode_until carryover and scope_generation == 0.
	if resp.Session.AutoModeUntil != nil {
		t.Fatalf("forked session MUST NOT inherit auto_mode_until, got %v", resp.Session.AutoModeUntil)
	}
	dbFork, err := h.store.Sessions().GetByID(ctx, resp.Session.ID)
	if err != nil {
		t.Fatalf("load forked session from db: %v", err)
	}
	if dbFork.AutoModeUntil != nil {
		t.Fatalf("db forked session auto_mode_until = %v, want nil", dbFork.AutoModeUntil)
	}
	if dbFork.ScopeGeneration != 0 {
		t.Fatalf("db forked session scope_generation = %d, want 0", dbFork.ScopeGeneration)
	}
	if len(resp.RetainedNodeIDs) != 1 || resp.RetainedNodeIDs[0] != "node_alive" {
		t.Fatalf("retained_node_ids = %v, want [node_alive]", resp.RetainedNodeIDs)
	}
	if len(resp.DroppedNodeIDs) != 1 || resp.DroppedNodeIDs[0] != "node_deleted" {
		t.Fatalf("dropped_node_ids = %v, want [node_deleted]", resp.DroppedNodeIDs)
	}

	// Assert 0 new audit rows across all 4 immutable audit tables.
	if got := queryTableCount(t, h.dbPath, "command_executions"); got != beforeCmd {
		t.Fatalf("command_executions count changed: %d -> %d", beforeCmd, got)
	}
	if got := queryTableCount(t, h.dbPath, "external_executions"); got != beforeExt {
		t.Fatalf("external_executions count changed: %d -> %d", beforeExt, got)
	}
	if got := queryTableCount(t, h.dbPath, "triage_runs"); got != beforeTri {
		t.Fatalf("triage_runs count changed: %d -> %d", beforeTri, got)
	}
	if got := queryTableCount(t, h.dbPath, "triage_executions"); got != beforeTEx {
		t.Fatalf("triage_executions count changed: %d -> %d", beforeTEx, got)
	}
}

// TestSecurity_P3B03_SnapshotRollupRemapAndBacktrackNoLeak verifies P3B-03:
//   - Fork AFTER rollup anchor: preserves L0 SystemPromptSnapshot & RollupSummaryText,
//     remaps RollupAnchorMessageID & RollupCutoffMessageID to NEW message IDs (never source IDs),
//     sets rollup_preserved=true.
//   - Fork BEFORE rollup anchor (backtrack): keeps L0 SystemPromptSnapshot & capability flags,
//     clears RollupAnchorMessageID, RollupSummaryText, RollupCutoffMessageID, sets rollup_preserved=false.
//   - Both forks force cache_stats_json='{}' and affinity_epoch=0.
func TestSecurity_P3B03_SnapshotRollupRemapAndBacktrackNoLeak(t *testing.T) {
	ctx := context.Background()
	h := newP3BHarness(t, p3bHarnessOpts{})

	metaJSON := ai.MarshalPromptSnapshotMeta(ai.PromptSnapshotMeta{
		Version:               1,
		GlobalContextHash:     "gctx_abc",
		KnownNodes:            map[string]string{"n1": "card_hash_1"},
		SkillsIndexHash:       "skills_xyz",
		SkillsToolEnabled:     true,
		SubagentToolEnabled:   true,
		RollupCutoffMessageID: "msg_r4",
	})
	cacheStatsJSON := store.MarshalSessionCacheStats(store.SessionCacheStats{
		Version:              1,
		Requests:             8,
		CacheHitRequests:     6,
		TotalInputTokens:     5000,
		TotalCacheReadTokens: 15000,
		TotalOutputTokens:    1200,
		RollupCount:          1,
	})

	if err := h.store.Sessions().Create(ctx, &store.Session{
		ID:                     "sess_rollup",
		Title:                  "Rollup Source",
		SystemPromptSnapshot:   "FROZEN_L0_SYSTEM_PROMPT",
		PromptSnapshotMetaJSON: metaJSON,
		AffinityEpoch:          4,
		CacheStatsJSON:         cacheStatsJSON,
		RollupAnchorMessageID:  "msg_r3",
		RollupSummaryText:      "## Future Rollup Summary Secret",
		CreatedAt:              h.now,
		UpdatedAt:              h.now,
	}); err != nil {
		t.Fatalf("create rollup source session: %v", err)
	}

	for i, id := range []string{"msg_r1", "msg_r2", "msg_r3", "msg_r4", "msg_r5"} {
		role := store.RoleUser
		if i%2 == 1 {
			role = store.RoleAssistant
		}
		if err := h.store.Messages().Create(ctx, &store.Message{
			ID:        id,
			SessionID: "sess_rollup",
			Role:      role,
			Content:   "content " + id,
			Seq:       int64(i + 1),
			CreatedAt: h.now.Add(time.Duration(i) * time.Second),
		}); err != nil {
			t.Fatalf("seed %s: %v", id, err)
		}
	}

	// Case 1: Fork AFTER rollup anchor (at msg_r5).
	recAfter := h.doAdminJSON(http.MethodPost, "/api/v1/sessions/sess_rollup/fork", map[string]any{
		"up_to_message_id": "msg_r5",
		"title":            "After Anchor",
	})
	if recAfter.Code != http.StatusCreated {
		t.Fatalf("after-anchor fork status=%d body=%s", recAfter.Code, recAfter.Body.String())
	}
	var respAfter ForkSessionResponse
	if err := json.Unmarshal(recAfter.Body.Bytes(), &respAfter); err != nil {
		t.Fatalf("decode after resp: %v", err)
	}
	if !respAfter.RollupPreserved {
		t.Fatalf("expected rollup_preserved=true for fork after anchor")
	}
	dbAfter, err := h.store.Sessions().GetByID(ctx, respAfter.Session.ID)
	if err != nil {
		t.Fatalf("load dbAfter: %v", err)
	}
	afterMsgs, err := h.store.Messages().ListBySession(ctx, respAfter.Session.ID)
	if err != nil {
		t.Fatalf("list afterMsgs: %v", err)
	}
	if len(afterMsgs) != 5 {
		t.Fatalf("afterMsgs len=%d, want 5", len(afterMsgs))
	}
	if dbAfter.SystemPromptSnapshot != "FROZEN_L0_SYSTEM_PROMPT" {
		t.Fatalf("L0 snapshot lost")
	}
	if dbAfter.RollupSummaryText != "## Future Rollup Summary Secret" {
		t.Fatalf("rollup summary not preserved")
	}
	// Exact remapping: index 2 corresponds to old msg_r3, index 3 corresponds to old msg_r4.
	if dbAfter.RollupAnchorMessageID != afterMsgs[2].ID || dbAfter.RollupAnchorMessageID == "msg_r3" {
		t.Fatalf("RollupAnchorMessageID=%q, want remapped %q", dbAfter.RollupAnchorMessageID, afterMsgs[2].ID)
	}
	afterMeta := ai.ParsePromptSnapshotMeta(dbAfter.PromptSnapshotMetaJSON)
	if afterMeta.RollupCutoffMessageID != afterMsgs[3].ID || afterMeta.RollupCutoffMessageID == "msg_r4" {
		t.Fatalf("RollupCutoffMessageID=%q, want remapped %q", afterMeta.RollupCutoffMessageID, afterMsgs[3].ID)
	}
	if dbAfter.AffinityEpoch != 0 || dbAfter.CacheStatsJSON != "{}" {
		t.Fatalf("accounting not reset: epoch=%d cache_stats=%q", dbAfter.AffinityEpoch, dbAfter.CacheStatsJSON)
	}

	// Case 2: Backtrack fork BEFORE rollup anchor (at msg_r2).
	recBefore := h.doAdminJSON(http.MethodPost, "/api/v1/sessions/sess_rollup/fork", map[string]any{
		"up_to_message_id": "msg_r2",
		"title":            "Before Anchor Backtrack",
	})
	if recBefore.Code != http.StatusCreated {
		t.Fatalf("before-anchor fork status=%d body=%s", recBefore.Code, recBefore.Body.String())
	}
	var respBefore ForkSessionResponse
	if err := json.Unmarshal(recBefore.Body.Bytes(), &respBefore); err != nil {
		t.Fatalf("decode before resp: %v", err)
	}
	if respBefore.RollupPreserved {
		t.Fatalf("expected rollup_preserved=false for backtrack fork before anchor")
	}
	dbBefore, err := h.store.Sessions().GetByID(ctx, respBefore.Session.ID)
	if err != nil {
		t.Fatalf("load dbBefore: %v", err)
	}
	if dbBefore.SystemPromptSnapshot != "FROZEN_L0_SYSTEM_PROMPT" {
		t.Fatalf("L0 snapshot must still be preserved on backtrack fork")
	}
	if dbBefore.RollupAnchorMessageID != "" || dbBefore.RollupSummaryText != "" {
		t.Fatalf("future rollup leaked on backtrack fork: anchor=%q summary=%q", dbBefore.RollupAnchorMessageID, dbBefore.RollupSummaryText)
	}
	beforeMeta := ai.ParsePromptSnapshotMeta(dbBefore.PromptSnapshotMetaJSON)
	if beforeMeta.RollupCutoffMessageID != "" {
		t.Fatalf("RollupCutoffMessageID leaked on backtrack fork: %q", beforeMeta.RollupCutoffMessageID)
	}
	if !beforeMeta.SkillsToolEnabled || !beforeMeta.SubagentToolEnabled || beforeMeta.GlobalContextHash != "gctx_abc" {
		t.Fatalf("L0 capability flags lost on backtrack fork: %+v", beforeMeta)
	}
	if dbBefore.AffinityEpoch != 0 || dbBefore.CacheStatsJSON != "{}" {
		t.Fatalf("accounting not reset on backtrack fork: epoch=%d cache_stats=%q", dbBefore.AffinityEpoch, dbBefore.CacheStatsJSON)
	}
}

// TestSecurity_P3B04_AttachmentSecurityIsolationAndZeroOrphans verifies P3B-04:
//   - Deleting source session after fork leaves cloned branch attachment fully readable and preserves lineage title.
//   - Path traversal (`../`) in storage_key is hard-rejected.
//   - Symlink source attachment file or session directory is hard-rejected.
//   - Exceeding 50 attachments or 100 MiB total returns 422 FORK_ATTACHMENT_LIMIT_EXCEEDED with 0 orphan files.
//   - Injected SQLite tx commit failure cleans up 100% of pre-cloned physical files (0 disk orphans).
//   - Missing source physical file gracefully degrades image block to text placeholder without creating bad DB row.
func TestSecurity_P3B04_AttachmentSecurityIsolationAndZeroOrphans(t *testing.T) {
	ctx := context.Background()

	t.Run("independent_clone_survives_source_deletion_and_keeps_lineage", func(t *testing.T) {
		h := newP3BHarness(t, p3bHarnessOpts{})
		if err := h.store.Sessions().Create(ctx, &store.Session{
			ID:        "sess_img_src",
			Title:     "Disk Graph Analysis",
			CreatedAt: h.now,
			UpdatedAt: h.now,
		}); err != nil {
			t.Fatalf("create source session: %v", err)
		}

		pngData := h.createTinyPNG(color.RGBA{R: 20, G: 180, B: 90, A: 255})
		uploaded := h.uploadAttachment("sess_img_src", "grafana.png", pngData)

		// Bind attachment to user message.
		msg := &store.Message{
			ID:        "msg_img_1",
			SessionID: "sess_img_src",
			Role:      store.RoleUser,
			Content:   "See dashboard screenshot",
			BlocksJSON: mustMarshalBlocksEnvelope(t, []wire.ContentBlock{
				{
					Type:         wire.BlockTypeImage,
					AttachmentID: uploaded.ID,
					MIMEType:     uploaded.MIMEType,
					Width:        uploaded.Width,
					Height:       uploaded.Height,
					SizeBytes:    uploaded.SizeBytes,
					Filename:     uploaded.Filename,
				},
				{Type: wire.BlockTypeText, Text: "See dashboard screenshot"},
			}),
			Seq:       1,
			CreatedAt: h.now,
		}
		if _, err := h.store.Attachments().CreateMessageWithAttachments(ctx, msg, []string{uploaded.ID}, h.now); err != nil {
			t.Fatalf("bind attachment: %v", err)
		}

		// Fork session.
		rec := h.doAdminJSON(http.MethodPost, "/api/v1/sessions/sess_img_src/fork", map[string]any{
			"up_to_message_id": "msg_img_1",
			"title":            "Disk Graph Branch",
		})
		if rec.Code != http.StatusCreated {
			t.Fatalf("fork status=%d body=%s", rec.Code, rec.Body.String())
		}
		var forkResp ForkSessionResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &forkResp); err != nil {
			t.Fatalf("decode fork resp: %v", err)
		}
		if forkResp.CopiedAttachmentCount != 1 || forkResp.OmittedAttachmentCount != 0 {
			t.Fatalf("attachment counts=(%d,%d), want (1,0)", forkResp.CopiedAttachmentCount, forkResp.OmittedAttachmentCount)
		}

		// Delete source session via HTTP API (removes source DB rows AND source attachment dir!).
		delRec := h.doAdminJSON(http.MethodDelete, "/api/v1/sessions/sess_img_src", nil)
		if delRec.Code != http.StatusOK {
			t.Fatalf("delete source session status=%d body=%s", delRec.Code, delRec.Body.String())
		}

		// Fetch forked session detail -> lineage preserves title while parent id is cleared, and image attachment is intact.
		detailRec := h.doAdminJSON(http.MethodGet, "/api/v1/sessions/"+forkResp.Session.ID, nil)
		if detailRec.Code != http.StatusOK {
			t.Fatalf("get forked session status=%d body=%s", detailRec.Code, detailRec.Body.String())
		}
		var detail SessionDetailResponse
		if err := json.Unmarshal(detailRec.Body.Bytes(), &detail); err != nil {
			t.Fatalf("decode detail: %v", err)
		}
		if detail.Session.ForkedFromSessionID != "" || detail.Session.ForkedFromTitle != "Disk Graph Analysis" || detail.Session.ForkedFromMessageID != "msg_img_1" {
			t.Fatalf("unexpected lineage after parent delete: %+v", detail.Session)
		}
		if len(detail.Messages) != 1 || len(detail.Messages[0].Attachments) != 1 {
			t.Fatalf("expected 1 cloned attachment on forked message, got %+v", detail.Messages)
		}
		clonedAtt := detail.Messages[0].Attachments[0]
		if clonedAtt.ID == uploaded.ID {
			t.Fatalf("cloned attachment must receive a new attachment_id, got same %q", clonedAtt.ID)
		}

		// Download cloned image bytes and verify byte-identical content!
		dlRec := h.doAdminJSON(http.MethodGet, clonedAtt.URL, nil)
		if dlRec.Code != http.StatusOK {
			t.Fatalf("download cloned attachment failed after source delete: status=%d body=%s", dlRec.Code, dlRec.Body.String())
		}
		if !bytes.Equal(dlRec.Body.Bytes(), pngData) {
			t.Fatalf("downloaded cloned attachment bytes mismatch")
		}
	})

	t.Run("missing_source_physical_file_degrades_to_readonly_text_block", func(t *testing.T) {
		h := newP3BHarness(t, p3bHarnessOpts{})
		_ = h.store.Sessions().Create(ctx, &store.Session{ID: "sess_miss", Title: "Missing File", CreatedAt: h.now, UpdatedAt: h.now})
		pngData := h.createTinyPNG(color.RGBA{R: 255, G: 0, B: 0, A: 255})
		validAtt := h.uploadAttachment("sess_miss", "alive.png", pngData)
		missingAtt := h.uploadAttachment("sess_miss", "vanished.png", pngData)

		msg := &store.Message{
			ID:        "msg_miss_1",
			SessionID: "sess_miss",
			Role:      store.RoleUser,
			Content:   "",
			BlocksJSON: mustMarshalBlocksEnvelope(t, []wire.ContentBlock{
				{Type: wire.BlockTypeImage, AttachmentID: validAtt.ID, MIMEType: validAtt.MIMEType, Width: 8, Height: 8, SizeBytes: validAtt.SizeBytes, Filename: "alive.png"},
				{Type: wire.BlockTypeImage, AttachmentID: missingAtt.ID, MIMEType: missingAtt.MIMEType, Width: 8, Height: 8, SizeBytes: missingAtt.SizeBytes, Filename: "vanished.png"},
			}),
			Seq:       1,
			CreatedAt: h.now,
		}
		if _, err := h.store.Attachments().CreateMessageWithAttachments(ctx, msg, []string{validAtt.ID, missingAtt.ID}, h.now); err != nil {
			t.Fatalf("bind attachments: %v", err)
		}

		// Remove vanished.png physically from disk.
		missingRec, _ := h.store.Attachments().GetByID(ctx, missingAtt.ID)
		if err := h.attStore.Delete(ctx, missingRec.StorageKey); err != nil {
			t.Fatalf("delete vanished physical file: %v", err)
		}

		rec := h.doAdminJSON(http.MethodPost, "/api/v1/sessions/sess_miss/fork", map[string]any{
			"up_to_message_id": "msg_miss_1",
		})
		if rec.Code != http.StatusCreated {
			t.Fatalf("fork with missing file status=%d body=%s", rec.Code, rec.Body.String())
		}
		var forkResp ForkSessionResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &forkResp); err != nil {
			t.Fatalf("decode fork resp: %v", err)
		}
		if forkResp.CopiedAttachmentCount != 1 || forkResp.OmittedAttachmentCount != 1 {
			t.Fatalf("counts=(%d,%d), want (1,1)", forkResp.CopiedAttachmentCount, forkResp.OmittedAttachmentCount)
		}

		// Verify only 1 attachment row exists in DB for forked session (no broken record).
		forkAtts, err := h.store.Attachments().ListBySession(ctx, forkResp.Session.ID)
		if err != nil {
			t.Fatalf("list fork attachments: %v", err)
		}
		if len(forkAtts) != 1 {
			t.Fatalf("fork attachments in DB = %d, want 1", len(forkAtts))
		}

		// Verify blocks_json degraded the missing BlockTypeImage into a read-only BlockTypeText placeholder.
		forkMsgs, err := h.store.Messages().ListBySession(ctx, forkResp.Session.ID)
		if err != nil || len(forkMsgs) != 1 {
			t.Fatalf("list fork msgs: len=%d err=%v", len(forkMsgs), err)
		}
		var env wire.MessageBlocksEnvelope
		if err := json.Unmarshal([]byte(forkMsgs[0].BlocksJSON), &env); err != nil {
			t.Fatalf("unmarshal cloned blocks_json: %v", err)
		}
		if len(env.Blocks) != 2 {
			t.Fatalf("expected 2 blocks, got %d", len(env.Blocks))
		}
		if env.Blocks[0].Type != wire.BlockTypeImage || env.Blocks[0].AttachmentID != forkAtts[0].ID {
			t.Fatalf("block[0] should point to cloned attachment %q, got %+v", forkAtts[0].ID, env.Blocks[0])
		}
		if env.Blocks[1].Type != wire.BlockTypeText || !strings.Contains(env.Blocks[1].Text, "vanished.png") {
			t.Fatalf("block[1] should be degraded text placeholder mentioning vanished.png, got %+v", env.Blocks[1])
		}
	})

	t.Run("path_traversal_and_symlink_blocked_with_zero_orphans", func(t *testing.T) {
		h := newP3BHarness(t, p3bHarnessOpts{})
		_ = h.store.Sessions().Create(ctx, &store.Session{ID: "sess_evil", Title: "Evil Path", CreatedAt: h.now, UpdatedAt: h.now})
		pngData := h.createTinyPNG(color.RGBA{R: 1, G: 2, B: 3, A: 255})
		att1 := h.uploadAttachment("sess_evil", "normal.png", pngData)
		att2 := h.uploadAttachment("sess_evil", "tampered.png", pngData)

		msg := &store.Message{
			ID:        "msg_evil_1",
			SessionID: "sess_evil",
			Role:      store.RoleUser,
			Content:   "test security",
			BlocksJSON: mustMarshalBlocksEnvelope(t, []wire.ContentBlock{
				{Type: wire.BlockTypeImage, AttachmentID: att1.ID, MIMEType: "image/png", Width: 8, Height: 8, SizeBytes: att1.SizeBytes, Filename: "normal.png"},
				{Type: wire.BlockTypeImage, AttachmentID: att2.ID, MIMEType: "image/png", Width: 8, Height: 8, SizeBytes: att2.SizeBytes, Filename: "tampered.png"},
			}),
			Seq:       1,
			CreatedAt: h.now,
		}
		if _, err := h.store.Attachments().CreateMessageWithAttachments(ctx, msg, []string{att1.ID, att2.ID}, h.now); err != nil {
			t.Fatalf("bind evil attachments: %v", err)
		}

		// Tamper att2.storage_key directly in SQLite with ../ path traversal.
		rawDB, err := sql.Open("sqlite", h.dbPath)
		if err != nil {
			t.Fatalf("open raw sqlite: %v", err)
		}
		if _, err := rawDB.Exec(`UPDATE session_attachments SET storage_key = '../outside_secret.png' WHERE id = ?`, att2.ID); err != nil {
			_ = rawDB.Close()
			t.Fatalf("tamper storage_key: %v", err)
		}
		_ = rawDB.Close()

		// Place an outside secret file so an unguarded path traversal would succeed.
		outsideSecret := filepath.Join(filepath.Dir(h.attStore.RootDir()), "outside_secret.png")
		if err := os.WriteFile(outsideSecret, []byte("TOP_SECRET"), 0o600); err != nil {
			t.Fatalf("write outside secret: %v", err)
		}

		recTrav := h.doAdminJSON(http.MethodPost, "/api/v1/sessions/sess_evil/fork", map[string]any{
			"up_to_message_id": "msg_evil_1",
		})
		if recTrav.Code != http.StatusBadRequest {
			t.Fatalf("path traversal fork status=%d, want 400; body=%s", recTrav.Code, recTrav.Body.String())
		}
		if code, _ := mustDecodeAPIError(t, recTrav); code != errCodeInvalidAttachmentPath {
			t.Fatalf("path traversal code=%q, want %q", code, errCodeInvalidAttachmentPath)
		}
		// Verify 0 orphan directories were left behind after att1 had already been cloned!
		dirsAfterTrav, _ := h.attStore.ListSessionDirs(ctx)
		if len(dirsAfterTrav) != 1 || dirsAfterTrav[0].SessionID != "sess_evil" {
			t.Fatalf("expected only sess_evil dir on disk after traversal abort, got %+v", dirsAfterTrav)
		}

		// Now restore att2 storage_key and replace the physical file with a symlink to outsideSecret.
		validKey := "sess_evil/" + att2.ID + ".png"
		rawDB, _ = sql.Open("sqlite", h.dbPath)
		_, _ = rawDB.Exec(`UPDATE session_attachments SET storage_key = ? WHERE id = ?`, validKey, att2.ID)
		_ = rawDB.Close()

		targetFile := filepath.Join(h.attStore.RootDir(), "sess_evil", att2.ID+".png")
		_ = os.Remove(targetFile)
		if symErr := os.Symlink(outsideSecret, targetFile); symErr != nil {
			if runtime.GOOS == "windows" {
				t.Logf("skipping os.Symlink sub-assertion on unprivileged Windows: %v", symErr)
				return
			}
			t.Fatalf("create symlink: %v", symErr)
		}

		recSym := h.doAdminJSON(http.MethodPost, "/api/v1/sessions/sess_evil/fork", map[string]any{
			"up_to_message_id": "msg_evil_1",
		})
		if recSym.Code != http.StatusBadRequest {
			t.Fatalf("symlink fork status=%d, want 400; body=%s", recSym.Code, recSym.Body.String())
		}
		if code, _ := mustDecodeAPIError(t, recSym); code != errCodeInvalidAttachmentPath {
			t.Fatalf("symlink code=%q, want %q", code, errCodeInvalidAttachmentPath)
		}
		dirsAfterSym, _ := h.attStore.ListSessionDirs(ctx)
		if len(dirsAfterSym) != 1 || dirsAfterSym[0].SessionID != "sess_evil" {
			t.Fatalf("expected 0 orphan dirs after symlink abort, got %+v", dirsAfterSym)
		}
	})

	t.Run("over_50_attachments_returns_422_and_zero_orphans", func(t *testing.T) {
		h := newP3BHarness(t, p3bHarnessOpts{maxAttSess: 100})
		_ = h.store.Sessions().Create(ctx, &store.Session{ID: "sess_51", Title: "Many Images", CreatedAt: h.now, UpdatedAt: h.now})
		pngData := h.createTinyPNG(color.RGBA{R: 10, G: 20, B: 30, A: 255})

		blocks := make([]wire.ContentBlock, 0, MaxForkAttachments+1)
		attIDs := make([]string, 0, MaxForkAttachments+1)
		for i := 0; i < MaxForkAttachments+1; i++ {
			up := h.uploadAttachment("sess_51", fmt.Sprintf("img_%02d.png", i), pngData)
			attIDs = append(attIDs, up.ID)
			blocks = append(blocks, wire.ContentBlock{
				Type:         wire.BlockTypeImage,
				AttachmentID: up.ID,
				MIMEType:     up.MIMEType,
				Width:        up.Width,
				Height:       up.Height,
				SizeBytes:    up.SizeBytes,
				Filename:     up.Filename,
			})
		}
		msg := &store.Message{
			ID:         "msg_51",
			SessionID:  "sess_51",
			Role:       store.RoleUser,
			Content:    "51 images",
			BlocksJSON: mustMarshalBlocksEnvelope(t, blocks),
			Seq:        1,
			CreatedAt:  h.now,
		}
		if _, err := h.store.Attachments().CreateMessageWithAttachments(ctx, msg, attIDs, h.now); err != nil {
			t.Fatalf("bind 51 attachments: %v", err)
		}

		rec := h.doAdminJSON(http.MethodPost, "/api/v1/sessions/sess_51/fork", map[string]any{
			"up_to_message_id": "msg_51",
		})
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("51 attachments status=%d, want 422; body=%s", rec.Code, rec.Body.String())
		}
		if code, _ := mustDecodeAPIError(t, rec); code != errCodeForkAttachmentLimitExceeded {
			t.Fatalf("51 attachments code=%q, want %q", code, errCodeForkAttachmentLimitExceeded)
		}
		dirs, _ := h.attStore.ListSessionDirs(ctx)
		if len(dirs) != 1 || dirs[0].SessionID != "sess_51" {
			t.Fatalf("expected 0 orphan dirs after 51-attachment 422, got %+v", dirs)
		}
	})

	t.Run("over_100MiB_total_bytes_returns_422_and_zero_orphans", func(t *testing.T) {
		h := newP3BHarness(t, p3bHarnessOpts{})
		_ = h.store.Sessions().Create(ctx, &store.Session{ID: "sess_100m", Title: "Huge Images", CreatedAt: h.now, UpdatedAt: h.now})
		pngData := h.createTinyPNG(color.RGBA{R: 50, G: 60, B: 70, A: 255})
		attA := h.uploadAttachment("sess_100m", "big_a.png", pngData)
		attB := h.uploadAttachment("sess_100m", "big_b.png", pngData)

		msg := &store.Message{
			ID:        "msg_100m",
			SessionID: "sess_100m",
			Role:      store.RoleUser,
			Content:   "two huge images",
			BlocksJSON: mustMarshalBlocksEnvelope(t, []wire.ContentBlock{
				{Type: wire.BlockTypeImage, AttachmentID: attA.ID, MIMEType: "image/png", Width: 8, Height: 8, SizeBytes: attA.SizeBytes, Filename: "big_a.png"},
				{Type: wire.BlockTypeImage, AttachmentID: attB.ID, MIMEType: "image/png", Width: 8, Height: 8, SizeBytes: attB.SizeBytes, Filename: "big_b.png"},
			}),
			Seq:       1,
			CreatedAt: h.now,
		}
		if _, err := h.store.Attachments().CreateMessageWithAttachments(ctx, msg, []string{attA.ID, attB.ID}, h.now); err != nil {
			t.Fatalf("bind huge attachments: %v", err)
		}

		// Expand both physical files on disk to 51 MiB each (total 102 MiB > 100 MiB)
		// while leaving DB size_bytes tiny to prove io.LimitReader / real file size enforcement.
		const eachSize = 51 * 1024 * 1024
		for _, id := range []string{attA.ID, attB.ID} {
			p := filepath.Join(h.attStore.RootDir(), "sess_100m", id+".png")
			f, err := os.OpenFile(p, os.O_WRONLY, 0)
			if err != nil {
				t.Fatalf("open %s for truncate: %v", p, err)
			}
			if err := f.Truncate(eachSize); err != nil {
				_ = f.Close()
				t.Fatalf("truncate %s: %v", p, err)
			}
			_ = f.Close()
		}

		rec := h.doAdminJSON(http.MethodPost, "/api/v1/sessions/sess_100m/fork", map[string]any{
			"up_to_message_id": "msg_100m",
		})
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("102MiB attachments status=%d, want 422; body=%s", rec.Code, rec.Body.String())
		}
		if code, _ := mustDecodeAPIError(t, rec); code != errCodeForkAttachmentLimitExceeded {
			t.Fatalf("102MiB code=%q, want %q", code, errCodeForkAttachmentLimitExceeded)
		}
		dirs, _ := h.attStore.ListSessionDirs(ctx)
		if len(dirs) != 1 || dirs[0].SessionID != "sess_100m" {
			t.Fatalf("expected 0 orphan dirs after 100MiB 422, got %+v", dirs)
		}
	})

	t.Run("injected_tx_failure_cleans_up_100_percent_of_precloned_files", func(t *testing.T) {
		var (
			sawPreClonedOnDisk bool
			failedNewSessionID string
		)
		var attStoreRef *attachments.LocalStore

		h := newP3BHarness(t, p3bHarnessOpts{
			wrapStore: func(base *store.SQLiteStore) store.Store {
				return &faultInjectStore{
					Store: base,
					sessRepo: &faultInjectSessionRepo{
						SessionRepository: base.Sessions(),
						beforeFork: func(params store.ForkSessionParams) error {
							failedNewSessionID = params.NewSession.ID
							// Confirm physical files were ALREADY cloned outside the SQLite tx.
							if attStoreRef != nil && len(params.Attachments) > 0 {
								p := filepath.Join(attStoreRef.RootDir(), filepath.FromSlash(params.Attachments[0].StorageKey))
								if _, err := os.Stat(p); err == nil {
									sawPreClonedOnDisk = true
								}
							}
							return errors.New("injected sqlite tx commit failure")
						},
					},
				}
			},
		})
		attStoreRef = h.attStore

		_ = h.store.Sessions().Create(ctx, &store.Session{ID: "sess_txfail", Title: "TX Fail", CreatedAt: h.now, UpdatedAt: h.now})
		pngData := h.createTinyPNG(color.RGBA{R: 99, G: 88, B: 77, A: 255})
		up := h.uploadAttachment("sess_txfail", "cleanup.png", pngData)
		msg := &store.Message{
			ID:        "msg_txfail_1",
			SessionID: "sess_txfail",
			Role:      store.RoleUser,
			Content:   "tx fail test",
			BlocksJSON: mustMarshalBlocksEnvelope(t, []wire.ContentBlock{
				{Type: wire.BlockTypeImage, AttachmentID: up.ID, MIMEType: "image/png", Width: 8, Height: 8, SizeBytes: up.SizeBytes, Filename: "cleanup.png"},
			}),
			Seq:       1,
			CreatedAt: h.now,
		}
		if _, err := h.store.Attachments().CreateMessageWithAttachments(ctx, msg, []string{up.ID}, h.now); err != nil {
			t.Fatalf("bind attachment: %v", err)
		}

		rec := h.doAdminJSON(http.MethodPost, "/api/v1/sessions/sess_txfail/fork", map[string]any{
			"up_to_message_id": "msg_txfail_1",
		})
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("injected tx fail status=%d, want 500; body=%s", rec.Code, rec.Body.String())
		}
		if !sawPreClonedOnDisk {
			t.Fatalf("expected attachment to be pre-cloned on disk OUTSIDE SQLite tx before ForkSession was invoked")
		}
		if failedNewSessionID == "" {
			t.Fatalf("expected ForkSession to be invoked")
		}
		// Assert 0 disk orphans: new session dir MUST NOT exist anymore!
		orphanDir := filepath.Join(h.attStore.RootDir(), failedNewSessionID)
		if _, err := os.Stat(orphanDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("orphan directory %s still exists after tx failure: err=%v", orphanDir, err)
		}
		dirs, _ := h.attStore.ListSessionDirs(ctx)
		if len(dirs) != 1 || dirs[0].SessionID != "sess_txfail" {
			t.Fatalf("expected only sess_txfail on disk, got %+v", dirs)
		}
	})
}

// TestSecurity_P3B05_LineageRetentionAndFTS5ThroughAPI verifies P3B-05 end-to-end
// through HTTP APIs: deleting a parent session keeps child fork readable with
// preserved forked_from_title and FTS5 search hits the newly forked session.
func TestSecurity_P3B05_LineageRetentionAndFTS5ThroughAPI(t *testing.T) {
	ctx := context.Background()
	h := newP3BHarness(t, p3bHarnessOpts{})

	_ = h.store.Sessions().Create(ctx, &store.Session{ID: "sess_p5", Title: "CoreDNS Outage", CreatedAt: h.now, UpdatedAt: h.now})
	_ = h.store.Messages().Create(ctx, &store.Message{
		ID:        "msg_p5_1",
		SessionID: "sess_p5",
		Role:      store.RoleUser,
		Content:   "Diagnose coredns_unique_needle_7741 timeout",
		Seq:       1,
		CreatedAt: h.now,
	})

	rec := h.doAdminJSON(http.MethodPost, "/api/v1/sessions/sess_p5/fork", map[string]any{
		"up_to_message_id": "msg_p5_1",
		"title":            "CoreDNS Alt Branch",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("fork status=%d body=%s", rec.Code, rec.Body.String())
	}
	var forkResp ForkSessionResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &forkResp)

	// Delete parent session.
	delRec := h.doAdminJSON(http.MethodDelete, "/api/v1/sessions/sess_p5", nil)
	if delRec.Code != http.StatusOK {
		t.Fatalf("delete parent status=%d body=%s", delRec.Code, delRec.Body.String())
	}

	// Diagnostics on child fork shows has_parent=true, parent_deleted=true, parent_exists=false, forked_from_title="CoreDNS Outage".
	diagRec := h.doAdminJSON(http.MethodGet, "/api/v1/sessions/"+forkResp.Session.ID+"/diagnostics", nil)
	if diagRec.Code != http.StatusOK {
		t.Fatalf("diagnostics status=%d body=%s", diagRec.Code, diagRec.Body.String())
	}
	var diag SessionDiagnosticsResponse
	_ = json.Unmarshal(diagRec.Body.Bytes(), &diag)
	if !diag.Lineage.HasParent || diag.Lineage.ParentExists || !diag.Lineage.ParentDeleted || diag.Lineage.ForkedFromTitle != "CoreDNS Outage" {
		t.Fatalf("unexpected lineage after parent delete: %+v", diag.Lineage)
	}

	// FTS5 search endpoint finds cloned message in forked session.
	searchRec := h.doAdminJSON(http.MethodGet, "/api/v1/sessions/search?q=coredns_unique_needle_7741", nil)
	if searchRec.Code != http.StatusOK {
		t.Fatalf("search status=%d body=%s", searchRec.Code, searchRec.Body.String())
	}
	var searchResp SessionSearchResponse
	_ = json.Unmarshal(searchRec.Body.Bytes(), &searchResp)
	found := false
	for _, item := range searchResp.Items {
		if item.SessionID == forkResp.Session.ID {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected FTS5 search to hit forked session %s, got %+v", forkResp.Session.ID, searchResp.Items)
	}
}

// TestSecurity_P3B06_DiagnosticsSnapshotConsistencyAndMetrics verifies P3B-06:
//   - Accurate 4-dimension aggregation: cache_hit_rate, L1/L2/L3 counts, P95,
//     Top 10 slowest commands order, subagent token & step totals, parent/child lineage.
//   - Strictly read-only (zero DB writes / updated_at untouched).
func TestSecurity_P3B06_DiagnosticsSnapshotConsistencyAndMetrics(t *testing.T) {
	ctx := context.Background()
	h := newP3BHarness(t, p3bHarnessOpts{})
	h.seedNode("node_d1", "db-01")

	metaJSON := ai.MarshalPromptSnapshotMeta(ai.PromptSnapshotMeta{
		Version:               1,
		GlobalContextHash:     "gctx_diag",
		KnownNodes:            map[string]string{"node_d1": "h1"},
		SkillsToolEnabled:     true,
		SubagentToolEnabled:   true,
		RollupCutoffMessageID: "msg_d2",
	})
	cacheJSON := store.MarshalSessionCacheStats(store.SessionCacheStats{
		Version:               1,
		Requests:              5,
		CacheHitRequests:      4,
		TotalInputTokens:      2000,
		TotalCacheReadTokens:  7500,
		TotalCacheWriteTokens: 500,
		TotalOutputTokens:     900,
		LastHitRate:           0.80,
		LastContextTokens:     3200,
		RollupCount:           1,
		WarmingCount:          2,
		LastProviderType:      "openai",
		LastModelID:           "gpt-4o",
	})

	_ = h.store.Sessions().Create(ctx, &store.Session{
		ID:                     "sess_diag",
		Title:                  "Diagnostics Target",
		SystemPromptSnapshot:   "L0 snapshot",
		PromptSnapshotMetaJSON: metaJSON,
		AffinityEpoch:          2,
		CacheStatsJSON:         cacheJSON,
		RollupAnchorMessageID:  "msg_d1",
		RollupSummaryText:      "summary",
		CreatedAt:              h.now,
		UpdatedAt:              h.now,
	})
	_ = h.store.Messages().Create(ctx, &store.Message{ID: "msg_d1", SessionID: "sess_diag", Role: store.RoleUser, Content: "u1", Seq: 1, CreatedAt: h.now})
	_ = h.store.Messages().Create(ctx, &store.Message{ID: "msg_d2", SessionID: "sess_diag", Role: store.RoleAssistant, Content: "a1", Seq: 2, CreatedAt: h.now.Add(time.Second)})

	// Seed 12 finished commands (durations 100..1200ms) + 1 rejected L3 command to verify Top 10 & P95 & risk counts.
	exit0 := 0
	for i := 1; i <= 12; i++ {
		risk := store.RiskLevelL1
		trig := store.TriggerL1Auto
		if i > 9 {
			risk = store.RiskLevelL2
			trig = store.TriggerApproved
		}
		if err := h.store.CommandExecutions().Create(ctx, &store.CommandExecution{
			ID:              fmt.Sprintf("exec_d_%02d", i),
			SessionID:       "sess_diag",
			NodeID:          "node_d1",
			OriginalCommand: fmt.Sprintf("cmd-%02d", i),
			FinalCommand:    fmt.Sprintf("cmd-%02d", i),
			RiskLevel:       risk,
			TriggerType:     trig,
			Status:          "completed",
			ExitCode:        &exit0,
			DurationMS:      int64(i * 100),
			CreatedAt:       h.now.Add(time.Duration(i) * time.Second),
		}); err != nil {
			t.Fatalf("seed exec %d: %v", i, err)
		}
	}
	_ = h.store.CommandExecutions().Create(ctx, &store.CommandExecution{
		ID:              "exec_d_l3",
		SessionID:       "sess_diag",
		NodeID:          "node_d1",
		OriginalCommand: "rm -rf /",
		FinalCommand:    "rm -rf /",
		RiskLevel:       store.RiskLevelL3,
		TriggerType:     store.TriggerRejected,
		Status:          "blocked",
		DurationMS:      0,
		CreatedAt:       h.now.Add(20 * time.Second),
	})

	// Seed 2 subagent triage runs.
	parentID := "sess_diag"
	_ = h.store.Triage().CreateRun(ctx, &store.TriageRun{
		ID:               "tri_d1",
		OriginKind:       store.TriageOriginWebSubagent,
		ParentSessionID:  &parentID,
		NodeIDsJSON:      `["node_d1"]`,
		Objective:        "Check IO",
		Status:           store.TriageRunStatusCompleted,
		StepsUsed:        3,
		MaxSteps:         8,
		ModelID:          "gpt-4o-mini",
		PromptTokens:     1000,
		CompletionTokens: 200,
		CachedTokens:     400,
		DurationMS:       1500,
		StartedAt:        h.now,
		CreatedAt:        h.now.Add(30 * time.Second),
	})
	_ = h.store.Triage().CreateRun(ctx, &store.TriageRun{
		ID:               "tri_d2",
		OriginKind:       store.TriageOriginWebSubagent,
		ParentSessionID:  &parentID,
		NodeIDsJSON:      `["node_d1"]`,
		Objective:        "Check Locks",
		Status:           store.TriageRunStatusPartial,
		StepsUsed:        5,
		MaxSteps:         5,
		ModelID:          "gpt-4o-mini",
		PromptTokens:     3000,
		CompletionTokens: 600,
		CachedTokens:     1600,
		DurationMS:       2500,
		StartedAt:        h.now.Add(40 * time.Second),
		CreatedAt:        h.now.Add(40 * time.Second),
	})

	// Create 1 child fork via API so lineage has 1 child.
	forkRec := h.doAdminJSON(http.MethodPost, "/api/v1/sessions/sess_diag/fork", map[string]any{
		"up_to_message_id": "msg_d2",
		"title":            "Diag Child Fork",
	})
	if forkRec.Code != http.StatusCreated {
		t.Fatalf("child fork failed: status=%d body=%s", forkRec.Code, forkRec.Body.String())
	}
	var forkResp ForkSessionResponse
	_ = json.Unmarshal(forkRec.Body.Bytes(), &forkResp)

	beforeSess, _ := h.store.Sessions().GetByID(ctx, "sess_diag")

	// Call GET /api/v1/sessions/sess_diag/diagnostics.
	rec := h.doAdminJSON(http.MethodGet, "/api/v1/sessions/sess_diag/diagnostics", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("diagnostics status=%d body=%s", rec.Code, rec.Body.String())
	}
	var diag SessionDiagnosticsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &diag); err != nil {
		t.Fatalf("decode diagnostics: %v", err)
	}

	// 1. Cache & context assertions.
	if diag.SessionID != "sess_diag" || diag.MessageCount != 2 {
		t.Fatalf("unexpected header: id=%q messages=%d", diag.SessionID, diag.MessageCount)
	}
	if diag.CacheAndContext.TotalPromptTokens != 10000 {
		t.Fatalf("total_prompt_tokens=%d, want 10000", diag.CacheAndContext.TotalPromptTokens)
	}
	if math.Abs(diag.CacheAndContext.CacheHitRate-0.75) > 1e-6 {
		t.Fatalf("cache_hit_rate=%v, want 0.75", diag.CacheAndContext.CacheHitRate)
	}
	if !diag.CacheAndContext.PromptFrozen || !diag.CacheAndContext.RollupActive || !diag.CacheAndContext.SkillsToolEnabled || !diag.CacheAndContext.SubagentToolEnabled || diag.CacheAndContext.AffinityEpoch != 2 {
		t.Fatalf("unexpected cache_and_context flags: %+v", diag.CacheAndContext)
	}

	// 2. Commands assertions: 13 total (9 L1, 3 L2, 1 L3), 12 finished, P95 = ceil(0.95*12)=12th = 1200ms, Top 10 sorted DESC.
	if diag.Commands.TotalCount != 13 || diag.Commands.L1Count != 9 || diag.Commands.L2Count != 3 || diag.Commands.L3Count != 1 {
		t.Fatalf("unexpected command counts: %+v", diag.Commands)
	}
	if diag.Commands.FinishedCount != 12 || diag.Commands.P95DurationMS != 1200 {
		t.Fatalf("finished=%d p95=%d, want 12 / 1200", diag.Commands.FinishedCount, diag.Commands.P95DurationMS)
	}
	if len(diag.Commands.SlowestCommands) != 10 {
		t.Fatalf("slowest_commands len=%d, want 10", len(diag.Commands.SlowestCommands))
	}
	if diag.Commands.SlowestCommands[0].DurationMS != 1200 || diag.Commands.SlowestCommands[9].DurationMS != 300 {
		t.Fatalf("slowest_commands ordering wrong: first=%d last=%d", diag.Commands.SlowestCommands[0].DurationMS, diag.Commands.SlowestCommands[9].DurationMS)
	}

	// 3. Subagents assertions.
	if diag.Subagents.TotalRuns != 2 || diag.Subagents.TotalSteps != 8 || diag.Subagents.TotalDurationMS != 4000 {
		t.Fatalf("unexpected subagent totals: %+v", diag.Subagents)
	}
	if diag.Subagents.TotalPromptTokens != 4000 || diag.Subagents.TotalCompletionTokens != 800 || diag.Subagents.TotalCachedTokens != 2000 {
		t.Fatalf("unexpected subagent tokens: %+v", diag.Subagents)
	}
	if math.Abs(diag.Subagents.CacheHitRate-0.5) > 1e-6 {
		t.Fatalf("subagent cache_hit_rate=%v, want 0.5", diag.Subagents.CacheHitRate)
	}
	if len(diag.Subagents.RecentRuns) != 2 || diag.Subagents.RecentRuns[0].ID != "tri_d2" {
		t.Fatalf("unexpected recent_runs order: %+v", diag.Subagents.RecentRuns)
	}

	// 4. Lineage assertions.
	if diag.Lineage.HasParent || diag.Lineage.TotalChildForks != 1 || len(diag.Lineage.ChildForks) != 1 || diag.Lineage.ChildForks[0].ID != forkResp.Session.ID {
		t.Fatalf("unexpected lineage: %+v", diag.Lineage)
	}

	// Zero-write side effect verification: session updated_at must remain identical.
	afterSess, _ := h.store.Sessions().GetByID(ctx, "sess_diag")
	if !afterSess.UpdatedAt.Equal(beforeSess.UpdatedAt) {
		t.Fatalf("diagnostics mutated session updated_at: %v -> %v", beforeSess.UpdatedAt, afterSess.UpdatedAt)
	}
}

// TestSecurity_P3B07_RouteDomainIsolationAndInputValidation verifies P3B-07:
//   - Valid apis_st_ Service Token calling POST /fork and GET /diagnostics MUST return 403 SERVICE_TOKEN_FORBIDDEN_ON_ADMIN_ROUTE.
//   - Title > 120 runes, empty explicit title, NUL byte, or control characters MUST return 400 INVALID_REQUEST.
//   - Missing up_to_message_id returns 400 INVALID_REQUEST.
//   - Non-existent session returns 404 NOT_FOUND on both endpoints.
//   - Omitted title on a 120-rune source title is safely UTF-8 truncated to <= 120 runes with " (分支)".
func TestSecurity_P3B07_RouteDomainIsolationAndInputValidation(t *testing.T) {
	ctx := context.Background()
	h := newP3BHarness(t, p3bHarnessOpts{})

	h.seedNode("node_p7", "edge-01")

	// Create a valid active Service Token via Admin API.
	stRec := h.doAdminJSON(http.MethodPost, "/api/v1/settings/service-tokens", map[string]any{
		"name":           "p3b-redteam-token",
		"actor_label":    "redteam-agent",
		"node_scope_ids": []string{"node_p7"},
	})
	if stRec.Code != http.StatusCreated {
		t.Fatalf("create service token failed: status=%d body=%s", stRec.Code, stRec.Body.String())
	}
	var stResp CreateServiceTokenResponse
	if err := json.Unmarshal(stRec.Body.Bytes(), &stResp); err != nil || !strings.HasPrefix(stResp.RawToken, "apis_st_") {
		t.Fatalf("unexpected service token response: %s", stRec.Body.String())
	}

	longTitle := strings.Repeat("排", 120)
	_ = h.store.Sessions().Create(ctx, &store.Session{
		ID:        "sess_p7",
		Title:     longTitle,
		CreatedAt: h.now,
		UpdatedAt: h.now,
	})
	_ = h.store.Messages().Create(ctx, &store.Message{
		ID:        "msg_p7_1",
		SessionID: "sess_p7",
		Role:      store.RoleUser,
		Content:   "hello",
		Seq:       1,
		CreatedAt: h.now,
	})

	// 1. Service Token physical route-domain isolation (403 on both routes).
	recForkST := h.doServiceTokenJSON(http.MethodPost, "/api/v1/sessions/sess_p7/fork", stResp.RawToken, map[string]any{
		"up_to_message_id": "msg_p7_1",
	})
	if recForkST.Code != http.StatusForbidden {
		t.Fatalf("service token POST /fork status=%d, want 403; body=%s", recForkST.Code, recForkST.Body.String())
	}
	if code, _ := mustDecodeAPIError(t, recForkST); code != errCodeServiceTokenForbiddenOnAdminRoute {
		t.Fatalf("service token POST /fork code=%q, want %q", code, errCodeServiceTokenForbiddenOnAdminRoute)
	}

	recDiagST := h.doServiceTokenJSON(http.MethodGet, "/api/v1/sessions/sess_p7/diagnostics", stResp.RawToken, nil)
	if recDiagST.Code != http.StatusForbidden {
		t.Fatalf("service token GET /diagnostics status=%d, want 403; body=%s", recDiagST.Code, recDiagST.Body.String())
	}
	if code, _ := mustDecodeAPIError(t, recDiagST); code != errCodeServiceTokenForbiddenOnAdminRoute {
		t.Fatalf("service token GET /diagnostics code=%q, want %q", code, errCodeServiceTokenForbiddenOnAdminRoute)
	}

	// 2. Invalid title inputs (400 INVALID_REQUEST).
	badTitles := []struct {
		name  string
		title string
	}{
		{"too_long_121_runes", strings.Repeat("a", 121)},
		{"too_long_121_cjk_runes", strings.Repeat("测", 121)},
		{"contains_nul", "valid\x00evil"},
		{"contains_bell_ctrl", "valid\x07title"},
		{"contains_newline", "line1\nline2"},
		{"empty_explicit", ""},
		{"whitespace_only", "    "},
	}
	for _, tc := range badTitles {
		rec := h.doAdminJSON(http.MethodPost, "/api/v1/sessions/sess_p7/fork", map[string]any{
			"up_to_message_id": "msg_p7_1",
			"title":            tc.title,
		})
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("bad title %s: status=%d, want 400; body=%s", tc.name, rec.Code, rec.Body.String())
		}
		if code, _ := mustDecodeAPIError(t, rec); code != errCodeInvalidRequest {
			t.Fatalf("bad title %s: code=%q, want %q", tc.name, code, errCodeInvalidRequest)
		}
	}

	// 3. Missing up_to_message_id -> 400 INVALID_REQUEST.
	recNoMsg := h.doAdminJSON(http.MethodPost, "/api/v1/sessions/sess_p7/fork", map[string]any{})
	if recNoMsg.Code != http.StatusBadRequest {
		t.Fatalf("missing up_to_message_id status=%d, want 400", recNoMsg.Code)
	}

	// 4. Non-existent session -> 404 NOT_FOUND on both /fork and /diagnostics.
	recNotFoundFork := h.doAdminJSON(http.MethodPost, "/api/v1/sessions/sess_missing_404/fork", map[string]any{
		"up_to_message_id": "msg_p7_1",
	})
	if recNotFoundFork.Code != http.StatusNotFound {
		t.Fatalf("404 fork status=%d, want 404; body=%s", recNotFoundFork.Code, recNotFoundFork.Body.String())
	}
	recNotFoundDiag := h.doAdminJSON(http.MethodGet, "/api/v1/sessions/sess_missing_404/diagnostics", nil)
	if recNotFoundDiag.Code != http.StatusNotFound {
		t.Fatalf("404 diag status=%d, want 404; body=%s", recNotFoundDiag.Code, recNotFoundDiag.Body.String())
	}

	// 5. Omitted title on 120-rune CJK source title is safely UTF-8 truncated to <= 120 runes with " (分支)".
	recAutoTitle := h.doAdminJSON(http.MethodPost, "/api/v1/sessions/sess_p7/fork", map[string]any{
		"up_to_message_id": "msg_p7_1",
	})
	if recAutoTitle.Code != http.StatusCreated {
		t.Fatalf("default title fork status=%d body=%s", recAutoTitle.Code, recAutoTitle.Body.String())
	}
	var autoResp ForkSessionResponse
	_ = json.Unmarshal(recAutoTitle.Body.Bytes(), &autoResp)
	if !utf8.ValidString(autoResp.Session.Title) || utf8.RuneCountInString(autoResp.Session.Title) > 120 {
		t.Fatalf("default title invalid UTF-8 or >120 runes: len=%d title=%q", utf8.RuneCountInString(autoResp.Session.Title), autoResp.Session.Title)
	}
	if !strings.HasSuffix(autoResp.Session.Title, " (分支)") {
		t.Fatalf("default title missing suffix: %q", autoResp.Session.Title)
	}
}

// TestSecurity_H01_OrphanAndDuplicateToolPrefixRejected verifies H-01:
//   - An orphaned tool result earlier in the prefix poisons ALL subsequent boundaries
//     (e.g., a later plain user message MUST return 409 INVALID_FORK_BOUNDARY).
//   - A duplicate tool result for an already-closed tool_call_id MUST return
//     409 INVALID_FORK_BOUNDARY both as the boundary itself and on subsequent messages.
func TestSecurity_H01_OrphanAndDuplicateToolPrefixRejected(t *testing.T) {
	ctx := context.Background()

	t.Run("orphan_tool_followed_by_plain_user_returns_409", func(t *testing.T) {
		h := newP3BHarness(t, p3bHarnessOpts{})
		if err := h.store.Sessions().Create(ctx, &store.Session{
			ID:        "sess_h01_orphan",
			Title:     "Orphan Prefix Probe",
			CreatedAt: h.now,
			UpdatedAt: h.now,
		}); err != nil {
			t.Fatalf("create session: %v", err)
		}
		msgs := []*store.Message{
			{ID: "m_u1", SessionID: "sess_h01_orphan", Role: store.RoleUser, Content: "hello", Seq: 1, CreatedAt: h.now},
			{ID: "m_t_orphan", SessionID: "sess_h01_orphan", Role: store.RoleTool, Content: "ghost", ToolCallsJSON: `{"tool_call_id":"call_ghost","name":"execute_command"}`, Seq: 2, CreatedAt: h.now.Add(time.Second)},
			{ID: "m_u2_after", SessionID: "sess_h01_orphan", Role: store.RoleUser, Content: "continue please", Seq: 3, CreatedAt: h.now.Add(2 * time.Second)},
		}
		for _, m := range msgs {
			if err := h.store.Messages().Create(ctx, m); err != nil {
				t.Fatalf("seed message %s: %v", m.ID, err)
			}
		}

		recOrphan := h.doAdminJSON(http.MethodPost, "/api/v1/sessions/sess_h01_orphan/fork", map[string]any{
			"up_to_message_id": "m_t_orphan",
		})
		if recOrphan.Code != http.StatusConflict {
			t.Fatalf("orphan tool boundary status=%d, want 409; body=%s", recOrphan.Code, recOrphan.Body.String())
		}
		if code, _ := mustDecodeAPIError(t, recOrphan); code != errCodeInvalidForkBoundary {
			t.Fatalf("orphan tool boundary code=%q, want %q", code, errCodeInvalidForkBoundary)
		}

		recLaterUser := h.doAdminJSON(http.MethodPost, "/api/v1/sessions/sess_h01_orphan/fork", map[string]any{
			"up_to_message_id": "m_u2_after",
		})
		if recLaterUser.Code != http.StatusConflict {
			t.Fatalf("user after orphan tool status=%d, want 409; body=%s", recLaterUser.Code, recLaterUser.Body.String())
		}
		if code, _ := mustDecodeAPIError(t, recLaterUser); code != errCodeInvalidForkBoundary {
			t.Fatalf("user after orphan tool code=%q, want %q", code, errCodeInvalidForkBoundary)
		}
	})

	t.Run("duplicate_closed_tool_result_returns_409", func(t *testing.T) {
		h := newP3BHarness(t, p3bHarnessOpts{})
		if err := h.store.Sessions().Create(ctx, &store.Session{
			ID:        "sess_h01_dup",
			Title:     "Duplicate Tool Probe",
			CreatedAt: h.now,
			UpdatedAt: h.now,
		}); err != nil {
			t.Fatalf("create session: %v", err)
		}
		msgs := []*store.Message{
			{ID: "m_u1", SessionID: "sess_h01_dup", Role: store.RoleUser, Content: "check uptime", Seq: 1, CreatedAt: h.now},
			{
				ID:            "m_a1",
				SessionID:     "sess_h01_dup",
				Role:          store.RoleAssistant,
				ToolCallsJSON: `[{"id":"tc_dup_1","type":"function","function":{"name":"execute_command","arguments":"{}"}}]`,
				BlocksJSON: mustMarshalBlocksEnvelope(t, []wire.ContentBlock{
					{Type: wire.BlockTypeToolCall, ToolCallID: "tc_dup_1", ToolName: ai.ExecuteCommandToolName, Arguments: `{}`},
				}),
				Seq:       2,
				CreatedAt: h.now.Add(time.Second),
			},
			{
				ID:            "m_t1_ok",
				SessionID:     "sess_h01_dup",
				Role:          store.RoleTool,
				Content:       "up 5 days",
				ToolCallsJSON: `{"tool_call_id":"tc_dup_1","name":"execute_command"}`,
				BlocksJSON: mustMarshalBlocksEnvelope(t, []wire.ContentBlock{
					{Type: wire.BlockTypeToolResult, ToolCallID: "tc_dup_1", ToolName: ai.ExecuteCommandToolName, ToolResultText: "up 5 days"},
				}),
				Seq:       3,
				CreatedAt: h.now.Add(2 * time.Second),
			},
			{
				ID:            "m_t2_dup",
				SessionID:     "sess_h01_dup",
				Role:          store.RoleTool,
				Content:       "duplicate result",
				ToolCallsJSON: `{"tool_call_id":"tc_dup_1","name":"execute_command"}`,
				BlocksJSON: mustMarshalBlocksEnvelope(t, []wire.ContentBlock{
					{Type: wire.BlockTypeToolResult, ToolCallID: "tc_dup_1", ToolName: ai.ExecuteCommandToolName, ToolResultText: "duplicate result"},
				}),
				Seq:       4,
				CreatedAt: h.now.Add(3 * time.Second),
			},
			{ID: "m_u2_after_dup", SessionID: "sess_h01_dup", Role: store.RoleUser, Content: "next question", Seq: 5, CreatedAt: h.now.Add(4 * time.Second)},
		}
		for _, m := range msgs {
			if err := h.store.Messages().Create(ctx, m); err != nil {
				t.Fatalf("seed message %s: %v", m.ID, err)
			}
		}

		// Valid first closing tool still succeeds.
		recValid := h.doAdminJSON(http.MethodPost, "/api/v1/sessions/sess_h01_dup/fork", map[string]any{
			"up_to_message_id": "m_t1_ok",
		})
		if recValid.Code != http.StatusCreated {
			t.Fatalf("first valid closing tool status=%d, want 201; body=%s", recValid.Code, recValid.Body.String())
		}

		// Duplicate already-closed tool boundary -> 409 INVALID_FORK_BOUNDARY.
		recDup := h.doAdminJSON(http.MethodPost, "/api/v1/sessions/sess_h01_dup/fork", map[string]any{
			"up_to_message_id": "m_t2_dup",
		})
		if recDup.Code != http.StatusConflict {
			t.Fatalf("duplicate closed tool status=%d, want 409; body=%s", recDup.Code, recDup.Body.String())
		}
		if code, _ := mustDecodeAPIError(t, recDup); code != errCodeInvalidForkBoundary {
			t.Fatalf("duplicate closed tool code=%q, want %q", code, errCodeInvalidForkBoundary)
		}

		// Later user after duplicate tool -> 409 INVALID_FORK_BOUNDARY.
		recAfterDup := h.doAdminJSON(http.MethodPost, "/api/v1/sessions/sess_h01_dup/fork", map[string]any{
			"up_to_message_id": "m_u2_after_dup",
		})
		if recAfterDup.Code != http.StatusConflict {
			t.Fatalf("user after duplicate tool status=%d, want 409; body=%s", recAfterDup.Code, recAfterDup.Body.String())
		}
		if code, _ := mustDecodeAPIError(t, recAfterDup); code != errCodeInvalidForkBoundary {
			t.Fatalf("user after duplicate tool code=%q, want %q", code, errCodeInvalidForkBoundary)
		}
	})
}

// TestSecurity_H02_AtomicForkFenceEliminatesRuntimeTOCTOU reproduces the DSH
// red-team concurrency probe (H-02) and asserts strict mutual exclusion between
// POST /api/v1/sessions/{id}/fork and concurrent RunTurn / POST /messages:
//   - Inside the ForkSession commit window (while the dual-layer fork barrier is held),
//     both orch.RunTurn and HTTP POST /messages are deterministically rejected with
//     ai.ErrSessionForking / 409 Conflict (0 LLM calls).
//   - When RunTurn races against Fork on a session with image attachments, an active
//     LLM run and a 201 Fork commit NEVER overlap, failed forks leave 0 orphan
//     attachment directories, and subsequent RunTurn works cleanly once fences release.
func TestSecurity_H02_AtomicForkFenceEliminatesRuntimeTOCTOU(t *testing.T) {
	ctx := context.Background()

	t.Run("run_turn_and_http_message_blocked_inside_fork_commit_window", func(t *testing.T) {
		enteredForkTx := make(chan struct{})
		releaseForkTx := make(chan struct{})
		var forkHookOnce sync.Once

		h := newP3BHarness(t, p3bHarnessOpts{
			wrapStore: func(base *store.SQLiteStore) store.Store {
				return &faultInjectStore{
					Store: base,
					sessRepo: &faultInjectSessionRepo{
						SessionRepository: base.Sessions(),
						beforeFork: func(_ store.ForkSessionParams) error {
							forkHookOnce.Do(func() { close(enteredForkTx) })
							<-releaseForkTx
							return nil
						},
					},
				}
			},
		})
		h.seedNode("node_h02_a", "web-01")
		if err := h.store.Sessions().Create(ctx, &store.Session{
			ID:        "sess_h02_fence",
			Title:     "Fence Commit Probe",
			CreatedAt: h.now,
			UpdatedAt: h.now,
		}); err != nil {
			t.Fatalf("create session: %v", err)
		}
		_ = h.store.Sessions().AddNode(ctx, &store.SessionNode{
			SessionID:  "sess_h02_fence",
			NodeID:     "node_h02_a",
			ColorToken: "blue",
			AddedAt:    h.now,
		})
		if err := h.store.Messages().Create(ctx, &store.Message{
			ID:        "msg_h02_1",
			SessionID: "sess_h02_fence",
			Role:      store.RoleUser,
			Content:   "seed",
			Seq:       1,
			CreatedAt: h.now,
		}); err != nil {
			t.Fatalf("seed message: %v", err)
		}

		// Launch fork; it will pause right at ForkSession while holding both fences.
		forkRecCh := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			forkRecCh <- h.doAdminJSON(http.MethodPost, "/api/v1/sessions/sess_h02_fence/fork", map[string]any{
				"up_to_message_id": "msg_h02_1",
			})
		}()

		select {
		case <-enteredForkTx:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for fork to enter ForkSession commit window")
		}

		// DSH probe: attempt direct orch.RunTurn inside commit window -> MUST fail with ErrSessionForking.
		_, runErr := h.orch.RunTurn(ctx, "sess_h02_fence", "concurrent run inside fork window", ai.RunOptions{})
		if !errors.Is(runErr, ai.ErrSessionForking) {
			close(releaseForkTx)
			t.Fatalf("RunTurn inside fork commit window err=%v, want ai.ErrSessionForking", runErr)
		}
		if gotCalls := h.llm.calls.Load(); gotCalls != 0 {
			close(releaseForkTx)
			t.Fatalf("LLM was invoked %d times while fork fence was held, want 0", gotCalls)
		}

		// Also attempt HTTP POST /messages inside commit window -> MUST return 409 Conflict.
		msgRec := h.doAdminJSON(http.MethodPost, "/api/v1/sessions/sess_h02_fence/messages", map[string]any{
			"content": "concurrent http message during fork",
		})
		if msgRec.Code != http.StatusConflict {
			close(releaseForkTx)
			t.Fatalf("POST /messages during fork status=%d, want 409; body=%s", msgRec.Code, msgRec.Body.String())
		}

		// Release ForkSession -> fork MUST succeed with 201 Created.
		close(releaseForkTx)
		forkRec := <-forkRecCh
		if forkRec.Code != http.StatusCreated {
			t.Fatalf("fork status=%d, want 201; body=%s", forkRec.Code, forkRec.Body.String())
		}

		// Once fork completes and defers release both fences, subsequent RunTurn MUST succeed.
		res, afterErr := h.orch.RunTurn(ctx, "sess_h02_fence", "post-fork run", ai.RunOptions{})
		if afterErr != nil {
			t.Fatalf("RunTurn after fork completed failed: %v", afterErr)
		}
		if res == nil || h.llm.calls.Load() != 1 {
			t.Fatalf("expected post-fork RunTurn to execute cleanly (calls=%d)", h.llm.calls.Load())
		}
	})

	t.Run("concurrent_fork_and_run_turn_strict_mutual_exclusion_and_zero_orphan_attachments", func(t *testing.T) {
		var (
			llmActive atomic.Int32
			overlap   atomic.Bool
			runGateMu sync.Mutex
			llmDelay  = 15 * time.Millisecond
		)

		h := newP3BHarness(t, p3bHarnessOpts{
			wrapStore: func(base *store.SQLiteStore) store.Store {
				return &faultInjectStore{
					Store: base,
					sessRepo: &faultInjectSessionRepo{
						SessionRepository: base.Sessions(),
						beforeFork: func(_ store.ForkSessionParams) error {
							if llmActive.Load() > 0 {
								overlap.Store(true)
							}
							time.Sleep(5 * time.Millisecond)
							if llmActive.Load() > 0 {
								overlap.Store(true)
							}
							return nil
						},
					},
				}
			},
			llmHandler: func(ctx context.Context, _ int, _ wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
				llmActive.Add(1)
				defer llmActive.Add(-1)
				runGateMu.Lock()
				d := llmDelay
				runGateMu.Unlock()
				select {
				case <-time.After(d):
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				return &wire.ChatResponse{
					Model:      "gpt-4o",
					StopReason: wire.StopReasonStop,
					Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "ok"}},
				}, nil
			},
		})
		h.seedNode("node_h02_b", "api-02")
		if err := h.store.Sessions().Create(ctx, &store.Session{
			ID:        "sess_h02_race",
			Title:     "Concurrent Race Session",
			CreatedAt: h.now,
			UpdatedAt: h.now,
		}); err != nil {
			t.Fatalf("create session: %v", err)
		}
		_ = h.store.Sessions().AddNode(ctx, &store.SessionNode{
			SessionID:  "sess_h02_race",
			NodeID:     "node_h02_b",
			ColorToken: "blue",
			AddedAt:    h.now,
		})

		// Attach a real PNG so every rejected fork exercises attachment clone + orphan cleanup.
		pngData := h.createTinyPNG(color.RGBA{R: 10, G: 120, B: 220, A: 255})
		uploaded := h.uploadAttachment("sess_h02_race", "race.png", pngData)
		msg := &store.Message{
			ID:        "msg_h02_img",
			SessionID: "sess_h02_race",
			Role:      store.RoleUser,
			Content:   "check screenshot",
			BlocksJSON: mustMarshalBlocksEnvelope(t, []wire.ContentBlock{
				{
					Type:         wire.BlockTypeImage,
					AttachmentID: uploaded.ID,
					MIMEType:     uploaded.MIMEType,
					Width:        uploaded.Width,
					Height:       uploaded.Height,
					SizeBytes:    uploaded.SizeBytes,
					Filename:     uploaded.Filename,
				},
				{Type: wire.BlockTypeText, Text: "check screenshot"},
			}),
			Seq:       1,
			CreatedAt: h.now,
		}
		if _, err := h.store.Attachments().CreateMessageWithAttachments(ctx, msg, []string{uploaded.ID}, h.now); err != nil {
			t.Fatalf("bind attachment: %v", err)
		}

		expectedDirs := map[string]struct{}{"sess_h02_race": {}}

		const rounds = 10
		for i := 0; i < rounds; i++ {
			start := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(2)

			var (
				forkRec *httptest.ResponseRecorder
				runErr  error
			)

			go func() {
				defer wg.Done()
				<-start
				forkRec = h.doAdminJSON(http.MethodPost, "/api/v1/sessions/sess_h02_race/fork", map[string]any{
					"up_to_message_id": "msg_h02_img",
				})
			}()

			go func(round int) {
				defer wg.Done()
				<-start
				_, runErr = h.orch.RunTurn(ctx, "sess_h02_race", fmt.Sprintf("probe-%d", round), ai.RunOptions{})
			}(i)

			close(start)
			wg.Wait()

			if overlap.Load() {
				t.Fatalf("round %d: detected ForkSession overlapping with active LLM StreamChat!", i)
			}

			switch forkRec.Code {
			case http.StatusCreated:
				var resp ForkSessionResponse
				if err := json.Unmarshal(forkRec.Body.Bytes(), &resp); err != nil {
					t.Fatalf("round %d: decode fork resp: %v", i, err)
				}
				expectedDirs[resp.Session.ID] = struct{}{}
				if runErr != nil && !errors.Is(runErr, ai.ErrSessionForking) {
					t.Fatalf("round %d: unexpected RunTurn error alongside 201 fork: %v", i, runErr)
				}
			case http.StatusConflict:
				code, _ := mustDecodeAPIError(t, forkRec)
				if code != errCodeSessionRunningCannotFork && code != errCodeSessionPendingApprovalCannotFork {
					t.Fatalf("round %d: unexpected 409 fork code=%q", i, code)
				}
			default:
				t.Fatalf("round %d: unexpected fork status=%d body=%s", i, forkRec.Code, forkRec.Body.String())
			}

			// Verify zero orphan attachment directories on disk after every round.
			entries, err := os.ReadDir(h.attStore.RootDir())
			if err != nil {
				t.Fatalf("round %d: readdir attachments: %v", i, err)
			}
			for _, ent := range entries {
				if _, ok := expectedDirs[ent.Name()]; !ok {
					t.Fatalf("round %d: orphan attachment directory leaked on disk: %q", i, ent.Name())
				}
			}
		}

		// After all concurrent rounds settle, RunTurn MUST remain fully operational.
		if _, err := h.orch.RunTurn(ctx, "sess_h02_race", "final health check", ai.RunOptions{}); err != nil {
			t.Fatalf("final post-race RunTurn failed: %v", err)
		}
	})
}
