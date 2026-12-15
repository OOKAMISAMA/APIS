package api_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/ai"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
	"github.com/OOKAMISAMA/APIS/internal/server/api"
	"github.com/OOKAMISAMA/APIS/internal/server/attachments"
	"github.com/OOKAMISAMA/APIS/internal/server/guard"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

type multimodalMockUnifiedClient struct {
	mu       sync.Mutex
	vision   bool
	requests []wire.ChatRequest
	handler  func(ctx context.Context, req wire.ChatRequest, onEvent func(wire.StreamEvent)) (*wire.ChatResponse, error)
}

func (m *multimodalMockUnifiedClient) SupportsVision() bool { return m.vision }

func (m *multimodalMockUnifiedClient) StreamChat(
	ctx context.Context,
	req wire.ChatRequest,
	onEvent func(wire.StreamEvent),
) (*wire.ChatResponse, error) {
	m.mu.Lock()
	m.requests = append(m.requests, req)
	h := m.handler
	m.mu.Unlock()
	if h != nil {
		return h(ctx, req, onEvent)
	}
	return &wire.ChatResponse{
		Model:      "gpt-4o",
		StopReason: wire.StopReasonStop,
		Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "截图分析完成"}},
	}, nil
}

func (m *multimodalMockUnifiedClient) TestConnection(_ context.Context) (*wire.ConnectionTestResult, error) {
	return &wire.ConnectionTestResult{OK: true}, nil
}

func (m *multimodalMockUnifiedClient) Requests() []wire.ChatRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := make([]wire.ChatRequest, len(m.requests))
	copy(cp, m.requests)
	return cp
}

type multimodalAPIEnv struct {
	store    *store.SQLiteStore
	attStore *attachments.LocalStore
	orch     *ai.Orchestrator
	srv      *api.Server
	handler  http.Handler
	token    string
	llm      *multimodalMockUnifiedClient
}

func newMultimodalAPIEnv(t *testing.T, llm *multimodalMockUnifiedClient) *multimodalAPIEnv {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := store.OpenSQLite(ctx, filepath.Join(tmpDir, "mm_api.db"))
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	attStore, err := attachments.NewLocalStore(filepath.Join(tmpDir, "attachments"))
	if err != nil {
		t.Fatalf("NewLocalStore: %v", err)
	}

	// Default vision-capable provider.
	if err := st.LLMProviders().Create(ctx, &store.LLMProvider{
		ID:           "llm_mm_vision",
		Name:         "Vision GPT-4o",
		ProviderType: store.ProviderTypeOpenAI,
		WireAPI:      store.WireAPIOpenAIChat,
		AuthType:     store.AuthTypeNone,
		BaseURL:      "https://api.openai.com/v1",
		ModelID:      "gpt-4o",
		Temperature:  0.1,
		MaxToolSteps: 10,
		IsDefault:    true,
	}); err != nil {
		t.Fatalf("create default vision provider: %v", err)
	}

	if llm == nil {
		llm = &multimodalMockUnifiedClient{vision: true}
	}

	broker := api.NewSSEBroker()
	t.Cleanup(broker.Close)

	orch, err := ai.NewOrchestrator(ai.OrchestratorConfig{
		Store:            st,
		Attachments:      attStore,
		Dispatcher:       newFakeDispatcher(),
		Guard:            guard.NewDefault(),
		UnifiedLLMClient: llm,
		EventSink:        broker.PublishAIEvent,
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	t.Cleanup(func() { _ = orch.Close() })

	srv, err := api.NewServer(api.ServerConfig{
		Store:                st,
		Orchestrator:         orch,
		SSEBroker:            broker,
		InitialAdminPassword: "StrongPassword123!",
		Attachments: api.AttachmentConfig{
			Store:               attStore,
			DisableBackgroundGC: true,
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	handler := srv.Handler()

	// Login to obtain admin Bearer token.
	loginBody, _ := json.Marshal(map[string]string{
		"username": "admin",
		"password": "StrongPassword123!",
	})
	loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", bytes.NewReader(loginBody))
	loginReq.Header.Set("Content-Type", "application/json")
	loginRec := httptest.NewRecorder()
	handler.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("admin login failed: %d %s", loginRec.Code, loginRec.Body.String())
	}
	var loginResp struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(loginRec.Body.Bytes(), &loginResp); err != nil || loginResp.Token == "" {
		t.Fatalf("parse login token: %v", err)
	}

	return &multimodalAPIEnv{
		store:    st,
		attStore: attStore,
		orch:     orch,
		srv:      srv,
		handler:  handler,
		token:    loginResp.Token,
		llm:      llm,
	}
}

func (e *multimodalAPIEnv) doJSON(method, target string, payload any) *httptest.ResponseRecorder {
	var body bytes.Buffer
	if payload != nil {
		_ = json.NewEncoder(&body).Encode(payload)
	}
	req := httptest.NewRequest(method, target, &body)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+e.token)
	rec := httptest.NewRecorder()
	e.handler.ServeHTTP(rec, req)
	return rec
}

func (e *multimodalAPIEnv) createSession(t *testing.T, id string, providerID *string) {
	t.Helper()
	now := time.Now().UTC()
	if err := e.store.Sessions().Create(context.Background(), &store.Session{
		ID:            id,
		Title:         "Session " + id,
		LLMProviderID: providerID,
		CreatedAt:     now,
		UpdatedAt:     now,
	}); err != nil {
		t.Fatalf("create session %s: %v", id, err)
	}
}

func makeAPITestPNG(t *testing.T, w, h int, seed byte) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: seed, G: uint8(x % 256), B: uint8(y % 256), A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func (e *multimodalAPIEnv) uploadPNG(t *testing.T, sessionID, filename string, raw []byte) api.AttachmentUploadResponse {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	hdr := make(textproto.MIMEHeader)
	hdr.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename="%s"`, filename))
	hdr.Set("Content-Type", "image/png")
	pw, err := mw.CreatePart(hdr)
	if err != nil {
		t.Fatalf("CreatePart: %v", err)
	}
	_, _ = pw.Write(raw)
	_ = mw.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/v1/sessions/"+sessionID+"/attachments", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+e.token)
	rec := httptest.NewRecorder()
	e.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("uploadPNG(%s) got %d %s", filename, rec.Code, rec.Body.String())
	}
	var resp api.AttachmentUploadResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal upload resp: %v", err)
	}
	return resp
}

func waitUntilIdle(t *testing.T, orch *ai.Orchestrator, sessionID string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if !orch.IsSessionRunning(sessionID) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("session %s still running after timeout", sessionID)
}

func TestPostSessionMessage_MultimodalAndImageOnlyEndToEnd(t *testing.T) {
	doneCh := make(chan struct{}, 2)
	llm := &multimodalMockUnifiedClient{
		vision: true,
		handler: func(ctx context.Context, req wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
			defer func() { doneCh <- struct{}{} }()
			return &wire.ChatResponse{
				Model:      "gpt-4o",
				StopReason: wire.StopReasonStop,
				Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "已识别监控异常"}},
			}, nil
		},
	}
	env := newMultimodalAPIEnv(t, llm)
	env.createSession(t, "sess_mm_e2e", nil)

	png1 := makeAPITestPNG(t, 48, 32, 10)
	png2 := makeAPITestPNG(t, 64, 48, 20)
	att1 := env.uploadPNG(t, "sess_mm_e2e", "first.png", png1)
	att2 := env.uploadPNG(t, "sess_mm_e2e", "second.png", png2)

	// 1. Send image+text message in explicit order [att2, att1].
	rec := env.doJSON(http.MethodPost, "/api/v1/sessions/sess_mm_e2e/messages", map[string]any{
		"content":        "按顺序分析这两张图",
		"attachment_ids": []string{att2.ID, att1.ID},
	})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST /messages got %d %s, want 202", rec.Code, rec.Body.String())
	}

	var postResp struct {
		Accepted    bool                       `json:"accepted"`
		SessionID   string                     `json:"session_id"`
		Status      string                     `json:"status"`
		MessageID   string                     `json:"message_id"`
		Attachments []api.MessageAttachmentDTO `json:"attachments"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &postResp); err != nil {
		t.Fatalf("unmarshal 202 response: %v", err)
	}
	if !postResp.Accepted || postResp.MessageID == "" || len(postResp.Attachments) != 2 {
		t.Fatalf("unexpected 202 response: %+v", postResp)
	}
	if postResp.Attachments[0].ID != att2.ID || postResp.Attachments[1].ID != att1.ID {
		t.Fatalf("attachments order not preserved: %+v", postResp.Attachments)
	}
	if postResp.Attachments[0].URL != "/api/v1/sessions/sess_mm_e2e/attachments/"+att2.ID {
		t.Fatalf("unexpected attachment URL: %q", postResp.Attachments[0].URL)
	}

	<-doneCh
	waitUntilIdle(t, env.orch, "sess_mm_e2e")

	// Verify LLM received hydrated base64 in exact order [att2, att1].
	reqs := llm.Requests()
	if len(reqs) != 1 {
		t.Fatalf("expected 1 LLM request, got %d", len(reqs))
	}
	wantB64_2 := base64.StdEncoding.EncodeToString(png2)
	wantB64_1 := base64.StdEncoding.EncodeToString(png1)
	userBlocks := reqs[0].Messages[0].Blocks
	if len(userBlocks) != 3 || userBlocks[0].ImageBase64 != wantB64_2 || userBlocks[1].ImageBase64 != wantB64_1 || userBlocks[2].Text != "按顺序分析这两张图" {
		t.Fatalf("unexpected hydrated Turn 1 blocks: len=%d", len(userBlocks))
	}

	// 2. Send image-only message (content == "").
	att3 := env.uploadPNG(t, "sess_mm_e2e", "only.png", makeAPITestPNG(t, 32, 32, 30))
	recImgOnly := env.doJSON(http.MethodPost, "/api/v1/sessions/sess_mm_e2e/messages", map[string]any{
		"content":        "",
		"attachment_ids": []string{att3.ID},
	})
	if recImgOnly.Code != http.StatusAccepted {
		t.Fatalf("image-only POST /messages got %d %s, want 202", recImgOnly.Code, recImgOnly.Body.String())
	}
	var imgOnlyResp struct {
		MessageID   string                     `json:"message_id"`
		Attachments []api.MessageAttachmentDTO `json:"attachments"`
	}
	_ = json.Unmarshal(recImgOnly.Body.Bytes(), &imgOnlyResp)
	if imgOnlyResp.MessageID == "" || len(imgOnlyResp.Attachments) != 1 || imgOnlyResp.Attachments[0].ID != att3.ID {
		t.Fatalf("unexpected image-only 202 response: %+v", imgOnlyResp)
	}

	<-doneCh
	waitUntilIdle(t, env.orch, "sess_mm_e2e")

	// Verify image-only message stored content == "" in DB (DefaultImageOnlyUserPrompt NOT persisted!).
	dbMsg, err := env.store.Messages().GetByID(context.Background(), imgOnlyResp.MessageID)
	if err != nil {
		t.Fatalf("GetByID image-only msg: %v", err)
	}
	if dbMsg.Content != "" {
		t.Fatalf("image-only DB content must remain empty string, got %q", dbMsg.Content)
	}
	// Verify LLM request for Turn 2 received the deterministic DefaultImageOnlyUserPrompt via TransformMessages!
	reqs = llm.Requests()
	if len(reqs) != 2 {
		t.Fatalf("expected 2 LLM requests, got %d", len(reqs))
	}
	lastUser := reqs[1].Messages[len(reqs[1].Messages)-1]
	foundGuide := false
	for _, b := range lastUser.Blocks {
		if b.Type == wire.BlockTypeText && b.Text == wire.DefaultImageOnlyUserPrompt {
			foundGuide = true
		}
	}
	if !foundGuide {
		t.Fatalf("expected DefaultImageOnlyUserPrompt injected on request side for image-only message, got blocks=%+v", lastUser.Blocks)
	}

	// 3. Verify GET /sessions/{id} and GET /sessions/{id}/messages both return attachments DTOs cleanly.
	detailRec := env.doJSON(http.MethodGet, "/api/v1/sessions/sess_mm_e2e", nil)
	if detailRec.Code != http.StatusOK {
		t.Fatalf("GET /sessions/{id} got %d %s", detailRec.Code, detailRec.Body.String())
	}
	var detail api.SessionDetailResponse
	if err := json.Unmarshal(detailRec.Body.Bytes(), &detail); err != nil {
		t.Fatalf("unmarshal detail: %v", err)
	}
	if len(detail.Messages) < 4 || len(detail.Messages[0].Attachments) != 2 || len(detail.Messages[2].Attachments) != 1 {
		t.Fatalf("unexpected GET /sessions/{id} message attachments: %+v", detail.Messages)
	}
	if len(detail.Messages[1].Attachments) != 0 {
		t.Fatalf("assistant message should have no attachments: %+v", detail.Messages[1].Attachments)
	}

	listRec := env.doJSON(http.MethodGet, "/api/v1/sessions/sess_mm_e2e/messages", nil)
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET /sessions/{id}/messages got %d %s", listRec.Code, listRec.Body.String())
	}
	var listBody struct {
		Messages []api.MessageResponse `json:"messages"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &listBody); err != nil {
		t.Fatalf("unmarshal messages list: %v", err)
	}
	if len(listBody.Messages[0].Attachments) != 2 || listBody.Messages[0].Attachments[0].ID != att2.ID {
		t.Fatalf("unexpected GET /messages attachments: %+v", listBody.Messages[0].Attachments)
	}
}

func TestPostSessionMessage_AttachmentValidationAndErrorMatrix(t *testing.T) {
	ctx := context.Background()
	llmStarted := make(chan struct{})
	releaseLLM := make(chan struct{})
	var blockOnce sync.Once
	llm := &multimodalMockUnifiedClient{
		vision: true,
		handler: func(ctx context.Context, req wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
			if strings.Contains(req.Messages[len(req.Messages)-1].Blocks[0].Text, "HOLD_SLOT") {
				blockOnce.Do(func() { close(llmStarted) })
				<-releaseLLM
			}
			return &wire.ChatResponse{
				Model:      "gpt-4o",
				StopReason: wire.StopReasonStop,
				Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "ok"}},
			}, nil
		},
	}

	env := newMultimodalAPIEnv(t, llm)
	env.createSession(t, "sess_a", nil)
	env.createSession(t, "sess_b", nil)

	// Upload 5 attachments in sess_a and 1 in sess_b.
	var attIDsA []string
	for i := 0; i < 5; i++ {
		u := env.uploadPNG(t, "sess_a", fmt.Sprintf("img_%d.png", i), makeAPITestPNG(t, 16, 16, byte(i+1)))
		attIDsA = append(attIDsA, u.ID)
	}
	attB := env.uploadPNG(t, "sess_b", "secret_b.png", makeAPITestPNG(t, 16, 16, 99))

	// 1. Empty content + empty attachments -> 400.
	if rec := env.doJSON(http.MethodPost, "/api/v1/sessions/sess_a/messages", map[string]any{"content": "   "}); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty message got %d, want 400", rec.Code)
	}

	// 2. > 4 attachments -> 400 too_many_attachments.
	recTooMany := env.doJSON(http.MethodPost, "/api/v1/sessions/sess_a/messages", map[string]any{
		"content":        "5张图",
		"attachment_ids": attIDsA,
	})
	if recTooMany.Code != http.StatusBadRequest || !strings.Contains(recTooMany.Body.String(), "too_many_attachments") {
		t.Fatalf("too many attachments got %d %s, want 400 too_many_attachments", recTooMany.Code, recTooMany.Body.String())
	}

	// 3. Duplicate ID and empty ID -> 400 duplicate_attachment_id.
	recDup := env.doJSON(http.MethodPost, "/api/v1/sessions/sess_a/messages", map[string]any{
		"content":        "重复",
		"attachment_ids": []string{attIDsA[0], attIDsA[0]},
	})
	if recDup.Code != http.StatusBadRequest || !strings.Contains(recDup.Body.String(), "duplicate_attachment_id") {
		t.Fatalf("duplicate id got %d %s, want 400 duplicate_attachment_id", recDup.Code, recDup.Body.String())
	}
	recEmptyID := env.doJSON(http.MethodPost, "/api/v1/sessions/sess_a/messages", map[string]any{
		"content":        "空ID",
		"attachment_ids": []string{""},
	})
	if recEmptyID.Code != http.StatusBadRequest || !strings.Contains(recEmptyID.Body.String(), "duplicate_attachment_id") {
		t.Fatalf("empty id got %d %s, want 400 duplicate_attachment_id", recEmptyID.Code, recEmptyID.Body.String())
	}

	// 4. Cross-session IDOR attachment binding -> 404 attachment_not_found.
	recIDOR := env.doJSON(http.MethodPost, "/api/v1/sessions/sess_a/messages", map[string]any{
		"content":        "盗用跨会话附件",
		"attachment_ids": []string{attB.ID},
	})
	if recIDOR.Code != http.StatusNotFound || !strings.Contains(recIDOR.Body.String(), "attachment_not_found") {
		t.Fatalf("cross-session bind got %d %s, want 404 attachment_not_found", recIDOR.Code, recIDOR.Body.String())
	}

	// 5. Missing physical file on disk -> 410 Gone attachment_file_missing (and slot released!).
	recMissingAtt, err := env.store.Attachments().GetByID(ctx, attIDsA[4])
	if err != nil {
		t.Fatalf("GetByID att4: %v", err)
	}
	if err := env.attStore.Delete(ctx, recMissingAtt.StorageKey); err != nil {
		t.Fatalf("delete file on disk: %v", err)
	}
	recGone := env.doJSON(http.MethodPost, "/api/v1/sessions/sess_a/messages", map[string]any{
		"content":        "文件已消失",
		"attachment_ids": []string{attIDsA[4]},
	})
	if recGone.Code != http.StatusGone || !strings.Contains(recGone.Body.String(), "attachment_file_missing") {
		t.Fatalf("missing disk file got %d %s, want 410 attachment_file_missing", recGone.Code, recGone.Body.String())
	}
	if env.orch.IsSessionRunning("sess_a") {
		t.Fatalf("session slot leaked after 410 failure")
	}

	// 6. Text-only model rejects message with attachment_ids -> 400 vision_not_supported.
	textProvID := "llm_text_only_msg_gate"
	if err := env.store.LLMProviders().Create(ctx, &store.LLMProvider{
		ID:           textProvID,
		Name:         "DeepSeek Text",
		ProviderType: store.ProviderTypeDeepSeek,
		WireAPI:      store.WireAPIOpenAIChat,
		AuthType:     store.AuthTypeAPIKey,
		BaseURL:      "https://api.deepseek.com",
		ModelID:      "deepseek-chat",
		Temperature:  0.1,
		MaxToolSteps: 10,
	}); err != nil {
		t.Fatalf("create text-only provider: %v", err)
	}
	env.createSession(t, "sess_text_gate", nil)
	attForSwitch := env.uploadPNG(t, "sess_text_gate", "draft.png", makeAPITestPNG(t, 16, 16, 44))
	// Switch session to text-only model after uploading draft.
	sessSwitch, _ := env.store.Sessions().GetByID(ctx, "sess_text_gate")
	sessSwitch.LLMProviderID = &textProvID
	_ = env.store.Sessions().Update(ctx, sessSwitch)

	recNoVision := env.doJSON(http.MethodPost, "/api/v1/sessions/sess_text_gate/messages", map[string]any{
		"content":        "带图发给纯文本模型",
		"attachment_ids": []string{attForSwitch.ID},
	})
	if recNoVision.Code != http.StatusBadRequest || !strings.Contains(recNoVision.Body.String(), "vision_not_supported") {
		t.Fatalf("text-only model message with attachment got %d %s, want 400 vision_not_supported", recNoVision.Code, recNoVision.Body.String())
	}
	if msgs, _ := env.store.Messages().ListBySession(ctx, "sess_text_gate"); len(msgs) != 0 {
		t.Fatalf("rejected vision_not_supported request must not persist any message, got %d", len(msgs))
	}

	// 7. Bind attIDsA[0] once, then attempt re-bind -> 409 attachment_already_bound.
	recOK := env.doJSON(http.MethodPost, "/api/v1/sessions/sess_a/messages", map[string]any{
		"content":        "首次绑定",
		"attachment_ids": []string{attIDsA[0]},
	})
	if recOK.Code != http.StatusAccepted {
		t.Fatalf("first bind got %d %s, want 202", recOK.Code, recOK.Body.String())
	}
	waitUntilIdle(t, env.orch, "sess_a")

	recRebind := env.doJSON(http.MethodPost, "/api/v1/sessions/sess_a/messages", map[string]any{
		"content":        "二次绑定",
		"attachment_ids": []string{attIDsA[0]},
	})
	if recRebind.Code != http.StatusConflict || !strings.Contains(recRebind.Body.String(), "attachment_already_bound") {
		t.Fatalf("rebind got %d %s, want 409 attachment_already_bound", recRebind.Code, recRebind.Body.String())
	}

	// 8. Concurrent busy session submit -> 409 Conflict AND ZERO dangling user message written!
	recHold := env.doJSON(http.MethodPost, "/api/v1/sessions/sess_b/messages", map[string]any{
		"content": "HOLD_SLOT",
	})
	if recHold.Code != http.StatusAccepted {
		t.Fatalf("HOLD_SLOT got %d %s, want 202", recHold.Code, recHold.Body.String())
	}
	<-llmStarted

	recBusy := env.doJSON(http.MethodPost, "/api/v1/sessions/sess_b/messages", map[string]any{
		"content":        "并发双击不应该入库",
		"attachment_ids": []string{attB.ID},
	})
	if recBusy.Code != http.StatusConflict {
		t.Fatalf("concurrent busy submit got %d %s, want 409", recBusy.Code, recBusy.Body.String())
	}
	close(releaseLLM)
	waitUntilIdle(t, env.orch, "sess_b")

	// Verify strictly 1 user message in sess_b and attB remains unbound draft!
	msgsB, _ := env.store.Messages().ListBySession(ctx, "sess_b")
	userCountB := 0
	for _, m := range msgsB {
		if m.Role == store.RoleUser {
			userCountB++
		}
	}
	if userCountB != 1 {
		t.Fatalf("busy 409 request leaked a dangling user message: got %d user messages", userCountB)
	}
	attBAfter, _ := env.store.Attachments().GetByID(ctx, attB.ID)
	if attBAfter.MessageID != nil {
		t.Fatalf("attachment from rejected 409 busy request was unexpectedly bound to %q", *attBAfter.MessageID)
	}
}
