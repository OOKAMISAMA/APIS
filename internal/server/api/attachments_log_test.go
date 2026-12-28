package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/ai"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
	"github.com/OOKAMISAMA/APIS/internal/server/attachments"
	"github.com/OOKAMISAMA/APIS/internal/server/guard"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

type logTestMockLLM struct {
	mu       sync.Mutex
	vision   bool
	requests []wire.ChatRequest
	handler  func(ctx context.Context, req wire.ChatRequest, onEvent func(wire.StreamEvent)) (*wire.ChatResponse, error)
}

func (m *logTestMockLLM) SupportsVision() bool { return m.vision }

func (m *logTestMockLLM) StreamChat(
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
		Model:      "deepseek-chat",
		StopReason: wire.StopReasonStop,
		Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "ok"}},
	}, nil
}

func (m *logTestMockLLM) TestConnection(_ context.Context) (*wire.ConnectionTestResult, error) {
	return &wire.ConnectionTestResult{OK: true}, nil
}

type logTestNoopDispatcher struct{}

func (d *logTestNoopDispatcher) DispatchCommand(
	_ context.Context,
	nodeID string,
	req protocol.ExecReqPayload,
	_ hub.TaskHandler,
) (ai.DispatchedTask, error) {
	ch := make(chan hub.TaskResult, 1)
	ch <- hub.TaskResult{
		TaskID:   req.TaskID,
		NodeID:   nodeID,
		ExitCode: 0,
		Status:   string(protocol.ExecStatusCompleted),
	}
	close(ch)
	return &fakeDispatchedTask{ch: ch}, nil
}

func (d *logTestNoopDispatcher) CancelCommand(_ context.Context, _, _ string) error { return nil }
func (d *logTestNoopDispatcher) GetNodeState(_ string) (hub.NodeState, bool)       { return hub.NodeState{}, false }

type logAPIEnv struct {
	store    *store.SQLiteStore
	attStore *attachments.LocalStore
	orch     *ai.Orchestrator
	broker   *SSEBroker
	srv      *Server
	handler  http.Handler
	token    string
	llm      *logTestMockLLM
}

type logAPIEnvOpts struct {
	llm         *logTestMockLLM
	maxBytes    int64
	maxLogBytes int64
}

func newLogAPIEnv(t *testing.T, opts logAPIEnvOpts) *logAPIEnv {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := store.OpenSQLite(ctx, filepath.Join(tmpDir, "log_api.db"))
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
		ID:           "llm_vision_default",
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

	// Non-vision text-only provider (DeepSeek).
	if err := st.LLMProviders().Create(ctx, &store.LLMProvider{
		ID:           "llm_text_only",
		Name:         "DeepSeek Text Only",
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

	// Seed admin password hash once without triggering 64 MiB Argon2id per test
	// (avoids unnecessary Windows ThreadSanitizer shadow memory pressure).
	now := time.Now().UTC()
	if err := st.Settings().Set(ctx, &store.Setting{
		Key:       store.SettingKeyAdminPasswordHash,
		ValueJSON: `"$argon2id$v=19$m=65536,t=3,p=2$bG9nYXR0dGVzdHNhbHQxMjM0$bG9nYXR0dGVzdGhhc2gxMjM0NTY3ODkwMTIzNDU2Nzg5MDE"`,
		UpdatedAt: now,
	}); err != nil {
		t.Fatalf("seed admin password hash: %v", err)
	}

	llm := opts.llm
	if llm == nil {
		llm = &logTestMockLLM{vision: false}
	}

	broker := NewSSEBroker()
	t.Cleanup(broker.Close)

	orch, err := ai.NewOrchestrator(ai.OrchestratorConfig{
		Store:            st,
		Attachments:      attStore,
		Dispatcher:       &logTestNoopDispatcher{},
		Guard:            guard.NewDefault(),
		UnifiedLLMClient: llm,
		EventSink:        broker.PublishAIEvent,
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	t.Cleanup(func() { _ = orch.Close() })

	srv, err := NewServer(ServerConfig{
		Store:        st,
		Orchestrator: orch,
		SSEBroker:    broker,
		JWTSecret:    []byte("log-attachments-jwt-secret-key-32b!"),
		Attachments: AttachmentConfig{
			Store:               attStore,
			MaxBytes:            opts.maxBytes,
			MaxLogBytes:         opts.maxLogBytes,
			MaxPerSession:       100,
			MaxTotalBytes:       512 * 1024 * 1024,
			MaxTotalBytesSet:    true,
			DisableBackgroundGC: true,
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	token, _, err := srv.auth.issueToken()
	if err != nil {
		t.Fatalf("issue admin token: %v", err)
	}

	return &logAPIEnv{
		store:    st,
		attStore: attStore,
		orch:     orch,
		broker:   broker,
		srv:      srv,
		handler:  srv.Handler(),
		token:    token,
		llm:      llm,
	}
}

func makeLogTestPNG(t *testing.T, w, h int, seed byte) []byte {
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

func waitLogSessionIdle(t *testing.T, orch *ai.Orchestrator, sessionID string) {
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

func (e *logAPIEnv) createSession(t *testing.T, id string, providerID *string) {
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

func (e *logAPIEnv) doJSON(method, target string, payload any) *httptest.ResponseRecorder {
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

func (e *logAPIEnv) uploadRaw(t *testing.T, sessionID, filename, contentType string, raw []byte) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	hdr := make(textproto.MIMEHeader)
	hdr.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename="%s"`, filename))
	if contentType != "" {
		hdr.Set("Content-Type", contentType)
	}
	pw, err := mw.CreatePart(hdr)
	if err != nil {
		t.Fatalf("CreatePart: %v", err)
	}
	if _, err := pw.Write(raw); err != nil {
		t.Fatalf("Write part: %v", err)
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("Close multipart writer: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/sessions/"+sessionID+"/attachments", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+e.token)
	rec := httptest.NewRecorder()
	e.handler.ServeHTTP(rec, req)
	return rec
}

func (e *logAPIEnv) uploadLogMustSucceed(t *testing.T, sessionID, filename string, raw []byte) AttachmentUploadResponse {
	t.Helper()
	rec := e.uploadRaw(t, sessionID, filename, "text/plain", raw)
	if rec.Code != http.StatusCreated {
		t.Fatalf("uploadLog(%s) got %d %s, want 201", filename, rec.Code, rec.Body.String())
	}
	var resp AttachmentUploadResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal uploadLog resp: %v", err)
	}
	return resp
}

func (e *logAPIEnv) uploadPNGMustSucceed(t *testing.T, sessionID, filename string, raw []byte) AttachmentUploadResponse {
	t.Helper()
	rec := e.uploadRaw(t, sessionID, filename, "image/png", raw)
	if rec.Code != http.StatusCreated {
		t.Fatalf("uploadPNG(%s) got %d %s, want 201", filename, rec.Code, rec.Body.String())
	}
	var resp AttachmentUploadResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal uploadPNG resp: %v", err)
	}
	return resp
}

func TestLogAttachments_NonVisionModelAllowsLogsAndBlocksImages(t *testing.T) {
	ctx := context.Background()
	doneCh := make(chan struct{}, 2)
	llm := &logTestMockLLM{
		vision: false,
		handler: func(ctx context.Context, req wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
			defer func() { doneCh <- struct{}{} }()
			return &wire.ChatResponse{
				Model:      "deepseek-chat",
				StopReason: wire.StopReasonStop,
				Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "已完成日志分析"}},
			}, nil
		},
	}
	env := newLogAPIEnv(t, logAPIEnvOpts{llm: llm})

	textProvID := "llm_text_only"
	env.createSession(t, "sess_text_only", &textProvID)

	// 1. Non-vision model allows uploading small text_log (inline_full) and redacts secrets.
	smallLog := strings.Join([]string{
		"2026-12-28 10:00:01 INFO startup complete",
		"2026-12-28 10:00:02 ERROR Authorization: Bearer sk-secret-token-abcdef123456 failed",
		"2026-12-28 10:00:03 ERROR ORA-01555: snapshot too old",
	}, "\n")
	smallResp := env.uploadLogMustSucceed(t, "sess_text_only", "app.log", []byte(smallLog))
	if smallResp.Kind != store.AttachmentKindTextLog {
		t.Fatalf("kind = %q, want %q", smallResp.Kind, store.AttachmentKindTextLog)
	}
	if smallResp.Encoding != "utf-8" {
		t.Fatalf("encoding = %q, want utf-8", smallResp.Encoding)
	}
	if smallResp.LineCount != 3 {
		t.Fatalf("line_count = %d, want 3", smallResp.LineCount)
	}
	if smallResp.RedactionCount < 1 {
		t.Fatalf("redaction_count = %d, want >= 1", smallResp.RedactionCount)
	}
	if smallResp.HydrationMode != "inline_full" {
		t.Fatalf("hydration_mode = %q, want inline_full", smallResp.HydrationMode)
	}
	if smallResp.Width != 0 || smallResp.Height != 0 {
		t.Fatalf("expected width=0 height=0 for text_log, got %dx%d", smallResp.Width, smallResp.Height)
	}

	// 2. Large log (>400 lines) reports hydration_mode=digest_tool.
	var largeBuf strings.Builder
	for i := 1; i <= 450; i++ {
		fmt.Fprintf(&largeBuf, "2026-12-28 10:01:%02d INFO line %d normal event\n", i%60, i)
	}
	largeResp := env.uploadLogMustSucceed(t, "sess_text_only", "large.log", []byte(largeBuf.String()))
	if largeResp.HydrationMode != "digest_tool" {
		t.Fatalf("large log hydration_mode = %q, want digest_tool", largeResp.HydrationMode)
	}
	if largeResp.LineCount != 450 {
		t.Fatalf("large log line_count = %d, want 450", largeResp.LineCount)
	}

	// 3. Same non-vision session MUST reject PNG upload with 400 vision_not_supported.
	pngBytes := makeLogTestPNG(t, 16, 16, 42)
	recImg := env.uploadRaw(t, "sess_text_only", "screen.png", "image/png", pngBytes)
	if recImg.Code != http.StatusBadRequest || !strings.Contains(recImg.Body.String(), "vision_not_supported") {
		t.Fatalf("non-vision image upload got %d %s, want 400 vision_not_supported", recImg.Code, recImg.Body.String())
	}

	// 4. Non-vision session allows sending message with pure text_log attachments.
	postRec := env.doJSON(http.MethodPost, "/api/v1/sessions/sess_text_only/messages", map[string]any{
		"content":        "分析这份日志",
		"attachment_ids": []string{smallResp.ID},
	})
	if postRec.Code != http.StatusAccepted {
		t.Fatalf("POST /messages with text_log on non-vision model got %d %s, want 202", postRec.Code, postRec.Body.String())
	}
	var postBody struct {
		Accepted    bool                   `json:"accepted"`
		MessageID   string                 `json:"message_id"`
		Attachments []MessageAttachmentDTO `json:"attachments"`
	}
	if err := json.Unmarshal(postRec.Body.Bytes(), &postBody); err != nil {
		t.Fatalf("unmarshal 202 body: %v", err)
	}
	if len(postBody.Attachments) != 1 {
		t.Fatalf("expected 1 attachment DTO, got %d", len(postBody.Attachments))
	}
	dto := postBody.Attachments[0]
	if dto.Kind != store.AttachmentKindTextLog || dto.Encoding != "utf-8" || dto.LineCount != 3 || dto.RedactionCount < 1 || dto.HydrationMode != "inline_full" {
		t.Fatalf("unexpected POST attachment DTO: %+v", dto)
	}

	<-doneCh
	waitLogSessionIdle(t, env.orch, "sess_text_only")

	// 5. GET /sessions/{id} returns complete log attachment DTOs from blocks_json.
	detailRec := env.doJSON(http.MethodGet, "/api/v1/sessions/sess_text_only", nil)
	if detailRec.Code != http.StatusOK {
		t.Fatalf("GET /sessions/{id} got %d %s", detailRec.Code, detailRec.Body.String())
	}
	var detail SessionDetailResponse
	if err := json.Unmarshal(detailRec.Body.Bytes(), &detail); err != nil {
		t.Fatalf("unmarshal detail: %v", err)
	}
	if len(detail.Messages) < 1 || len(detail.Messages[0].Attachments) != 1 {
		t.Fatalf("expected message[0] log attachment in session detail, got %+v", detail.Messages)
	}
	histAtt := detail.Messages[0].Attachments[0]
	if histAtt.ID != smallResp.ID || histAtt.Kind != store.AttachmentKindTextLog || histAtt.Encoding != "utf-8" || histAtt.LineCount != 3 || histAtt.HydrationMode != "inline_full" {
		t.Fatalf("unexpected history log attachment DTO: %+v", histAtt)
	}

	// 6. Session switched from vision -> text-only: mixed [text_log, image] message is blocked with 400 vision_not_supported.
	env.createSession(t, "sess_mixed_gate", nil) // starts on default vision provider
	imgDraft := env.uploadPNGMustSucceed(t, "sess_mixed_gate", "shot.png", pngBytes)
	logDraft := env.uploadLogMustSucceed(t, "sess_mixed_gate", "mix.log", []byte("INFO hello\n"))
	if imgDraft.Kind != store.AttachmentKindImage {
		t.Fatalf("image upload kind = %q, want image", imgDraft.Kind)
	}

	sessSwitch, err := env.store.Sessions().GetByID(ctx, "sess_mixed_gate")
	if err != nil {
		t.Fatalf("load sess_mixed_gate: %v", err)
	}
	sessSwitch.LLMProviderID = &textProvID
	if err := env.store.Sessions().Update(ctx, sessSwitch); err != nil {
		t.Fatalf("switch sess_mixed_gate provider: %v", err)
	}

	recMixed := env.doJSON(http.MethodPost, "/api/v1/sessions/sess_mixed_gate/messages", map[string]any{
		"content":        "同时带日志和图片",
		"attachment_ids": []string{logDraft.ID, imgDraft.ID},
	})
	if recMixed.Code != http.StatusBadRequest || !strings.Contains(recMixed.Body.String(), "vision_not_supported") {
		t.Fatalf("mixed log+image on text-only model got %d %s, want 400 vision_not_supported", recMixed.Code, recMixed.Body.String())
	}
	if msgs, _ := env.store.Messages().ListBySession(ctx, "sess_mixed_gate"); len(msgs) != 0 {
		t.Fatalf("rejected mixed message must not persist any DB message, got %d", len(msgs))
	}

	// Sending ONLY logDraft on the same switched text-only session MUST succeed.
	recLogOnly := env.doJSON(http.MethodPost, "/api/v1/sessions/sess_mixed_gate/messages", map[string]any{
		"content":        "只发日志",
		"attachment_ids": []string{logDraft.ID},
	})
	if recLogOnly.Code != http.StatusAccepted {
		t.Fatalf("pure log after provider switch got %d %s, want 202", recLogOnly.Code, recLogOnly.Body.String())
	}
	<-doneCh
	waitLogSessionIdle(t, env.orch, "sess_mixed_gate")
}

func TestLogAttachments_IndependentSizeLimitsAndBinaryRejection(t *testing.T) {
	// Part A: Verify default 5 MiB image / 10 MiB log limits are wired and enforced independently.
	defaultEnv := newLogAPIEnv(t, logAPIEnvOpts{
		llm: &logTestMockLLM{vision: true},
	})
	defaultEnv.createSession(t, "sess_default_limits", nil)

	if got := defaultEnv.srv.attachmentMaxBytes(); got != 5*1024*1024 {
		t.Fatalf("default image max bytes = %d, want 5 MiB", got)
	}
	if got := defaultEnv.srv.attachmentMaxLogBytes(); got != 10*1024*1024 {
		t.Fatalf("default log max bytes = %d, want 10 MiB", got)
	}

	// Image payload > 5 MiB (5 MiB + 16 KiB) MUST fail with 413 attachment_too_large even though log cap is 10 MiB.
	oversizedPNG := make([]byte, int(attachments.DefaultMaxBytes)+16*1024)
	copy(oversizedPNG, makeLogTestPNG(t, 8, 8, 7))
	recBigImg := defaultEnv.uploadRaw(t, "sess_default_limits", "huge.png", "image/png", oversizedPNG)
	oversizedPNG = nil
	if recBigImg.Code != http.StatusRequestEntityTooLarge || !strings.Contains(recBigImg.Body.String(), "attachment_too_large") {
		t.Fatalf("5MiB+16KiB PNG got %d %s, want 413 attachment_too_large", recBigImg.Code, recBigImg.Body.String())
	}

	// Log payload > 10 MiB (10 MiB + 16 KiB) MUST fail with 413 attachment_too_large (fast-rejected before regexes).
	oversizedLog := bytes.Repeat([]byte("INFO log line padding\n"), (int(attachments.DefaultMaxLogBytes)/22)+1024)
	recHugeLog := defaultEnv.uploadRaw(t, "sess_default_limits", "huge.log", "text/plain", oversizedLog)
	oversizedLog = nil
	runtime.GC()
	debug.FreeOSMemory()
	if recHugeLog.Code != http.StatusRequestEntityTooLarge || !strings.Contains(recHugeLog.Body.String(), "attachment_too_large") {
		t.Fatalf("10MiB+ log got %d %s, want 413 attachment_too_large", recHugeLog.Code, recHugeLog.Body.String())
	}

	// Part B: Verify explicit independent caps (image=64KiB, log=256KiB) allow log > imageMaxBytes while rejecting image > imageMaxBytes and log > logMaxBytes.
	customEnv := newLogAPIEnv(t, logAPIEnvOpts{
		llm:         &logTestMockLLM{vision: true},
		maxBytes:    64 * 1024,
		maxLogBytes: 256 * 1024,
	})
	customEnv.createSession(t, "sess_custom_limits", nil)

	img80KB := make([]byte, 80*1024)
	copy(img80KB, makeLogTestPNG(t, 8, 8, 9))
	recImg80 := customEnv.uploadRaw(t, "sess_custom_limits", "over_img_cap.png", "image/png", img80KB)
	if recImg80.Code != http.StatusRequestEntityTooLarge || !strings.Contains(recImg80.Body.String(), "attachment_too_large") {
		t.Fatalf("80KiB PNG with 64KiB image cap got %d %s, want 413", recImg80.Code, recImg80.Body.String())
	}

	// 128 KiB log exceeds imageMaxBytes (64 KiB) but is within logMaxBytes (256 KiB) -> 201 Created!
	log128KB := strings.Repeat("2026-12-28 10:00:00 INFO ok event payload\n", 3100)
	resp128KB := customEnv.uploadLogMustSucceed(t, "sess_custom_limits", "mid.log", []byte(log128KB))
	if resp128KB.Kind != store.AttachmentKindTextLog || resp128KB.HydrationMode != "digest_tool" {
		t.Fatalf("unexpected 128KiB log response: %+v", resp128KB)
	}

	// 300 KiB log exceeds logMaxBytes (256 KiB) -> 413 attachment_too_large.
	log300KB := strings.Repeat("2026-12-28 10:00:00 INFO ok event payload\n", 7500)
	recLog300 := customEnv.uploadRaw(t, "sess_custom_limits", "over_log_cap.log", "text/plain", []byte(log300KB))
	if recLog300.Code != http.StatusRequestEntityTooLarge || !strings.Contains(recLog300.Body.String(), "attachment_too_large") {
		t.Fatalf("300KiB log with 256KiB log cap got %d %s, want 413", recLog300.Code, recLog300.Body.String())
	}

	// Part C: ELF and ZIP disguised as .log MUST be rejected with 415 unsupported_media_type.
	elfDisguised := append([]byte{0x7f, 'E', 'L', 'F', 2, 1, 1, 0}, bytes.Repeat([]byte{0x00}, 64)...)
	recELF := defaultEnv.uploadRaw(t, "sess_default_limits", "fake.log", "text/plain", elfDisguised)
	if recELF.Code != http.StatusUnsupportedMediaType || !strings.Contains(recELF.Body.String(), "unsupported_media_type") {
		t.Fatalf("ELF disguised as .log got %d %s, want 415 unsupported_media_type", recELF.Code, recELF.Body.String())
	}

	zipDisguised := []byte{'P', 'K', 0x03, 0x04, 0x14, 0x00, 0x00, 0x00, 0x08, 0x00, 't', 'e', 's', 't'}
	recZIP := defaultEnv.uploadRaw(t, "sess_default_limits", "archive.log", "text/plain", zipDisguised)
	if recZIP.Code != http.StatusUnsupportedMediaType || !strings.Contains(recZIP.Body.String(), "unsupported_media_type") {
		t.Fatalf("ZIP disguised as .log got %d %s, want 415 unsupported_media_type", recZIP.Code, recZIP.Body.String())
	}
}

func TestLogAttachments_SafeDownloadHeadersAndIDORProtection(t *testing.T) {
	ctx := context.Background()
	env := newLogAPIEnv(t, logAPIEnvOpts{
		llm: &logTestMockLLM{vision: true},
	})
	env.createSession(t, "sess_dl_a", nil)
	env.createSession(t, "sess_dl_b", nil)

	// 1. Upload HTML payload disguised as .html -> stored as redacted text_log, served with strict anti-XSS headers.
	rawLog := "<html><script>alert(1)</script></html>\nAuthorization: Bearer sk-live-secret-token-999999\n"
	xssAtt := env.uploadLogMustSucceed(t, "sess_dl_a", "evil.html", []byte(rawLog))

	req := httptest.NewRequest(http.MethodGet, "/api/v1/sessions/sess_dl_a/attachments/"+xssAtt.ID, nil)
	req.Header.Set("Authorization", "Bearer "+env.token)
	rec := httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("download text_log got %d %s, want 200", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/plain; charset=utf-8" {
		t.Fatalf("Content-Type = %q, want text/plain; charset=utf-8", ct)
	}
	if xcto := rec.Header().Get("X-Content-Type-Options"); xcto != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q, want nosniff", xcto)
	}
	if csp := rec.Header().Get("Content-Security-Policy"); csp != "default-src 'none'; sandbox" {
		t.Fatalf("Content-Security-Policy = %q, want default-src 'none'; sandbox", csp)
	}
	cd := rec.Header().Get("Content-Disposition")
	if !strings.HasPrefix(cd, "attachment; ") {
		t.Fatalf("Content-Disposition = %q, must start with 'attachment; '", cd)
	}
	if strings.Contains(strings.ToLower(cd), "inline") {
		t.Fatalf("Content-Disposition must never be inline: %q", cd)
	}
	if strings.Contains(rec.Body.String(), "sk-live-secret-token-999999") {
		t.Fatalf("downloaded log leaked raw Bearer secret: %q", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "[REDACTED]") {
		t.Fatalf("expected redaction marker in downloaded log: %q", rec.Body.String())
	}

	// 2. Verify Content-Disposition header injection sanitization (quotes, semicolons, CRLF, path traversal).
	disp, serveName := safeLogDownloadDisposition("att_hdr_test", "../../evil.log\"; filename=\"pwn.html\r\nX-Injected: pwned")
	if !strings.HasPrefix(disp, "attachment; ") || strings.Contains(strings.ToLower(disp), "inline") {
		t.Fatalf("unsafe disposition: %q", disp)
	}
	if strings.ContainsAny(disp, "\r\n") {
		t.Fatalf("disposition contains CR/LF: %q", disp)
	}
	if strings.Count(disp, `"`) != 2 {
		t.Fatalf("disposition allowed quote breakout: %q", disp)
	}
	if mt, params, perr := mime.ParseMediaType(disp); perr != nil || mt != "attachment" || len(params) != 1 || params["filename"] == "" {
		t.Fatalf("disposition failed strict RFC 6266 parse: disp=%q mt=%q params=%v err=%v", disp, mt, params, perr)
	}
	if serveName != "att_hdr_test.log" {
		t.Fatalf("serveName = %q, want att_hdr_test.log", serveName)
	}

	// Also verify end-to-end HTTP download when DB original_filename contains injection chars.
	injBlob, err := env.attStore.Save(ctx, "sess_dl_a", "att_inj_001", ".log", strings.NewReader("INFO safe body\n"))
	if err != nil {
		t.Fatalf("save inj blob: %v", err)
	}
	if err := env.store.Attachments().Create(ctx, &store.SessionAttachment{
		ID:               "att_inj_001",
		SessionID:        "sess_dl_a",
		Kind:             store.AttachmentKindTextLog,
		MIMEType:         "text/plain; charset=utf-8",
		OriginalFilename: "bad\"; filename=\"xss.html\r\nX-Evil: 1",
		StorageKey:       injBlob.StorageKey,
		SizeBytes:        injBlob.SizeBytes,
		Encoding:         "utf-8",
		LineCount:        1,
		SHA256:           injBlob.SHA256,
		CreatedAt:        time.Now().UTC(),
	}); err != nil {
		t.Fatalf("create inj attachment: %v", err)
	}
	reqInj := httptest.NewRequest(http.MethodGet, "/api/v1/sessions/sess_dl_a/attachments/att_inj_001", nil)
	reqInj.Header.Set("Authorization", "Bearer "+env.token)
	recInj := httptest.NewRecorder()
	env.handler.ServeHTTP(recInj, reqInj)
	if recInj.Code != http.StatusOK {
		t.Fatalf("download inj log got %d %s", recInj.Code, recInj.Body.String())
	}
	cdInj := recInj.Header().Get("Content-Disposition")
	if !strings.HasPrefix(cdInj, "attachment; ") || strings.ContainsAny(cdInj, "\r\n") || strings.Count(cdInj, `"`) != 2 {
		t.Fatalf("HTTP download header injection not sanitized: %q", cdInj)
	}
	if mt, params, perr := mime.ParseMediaType(cdInj); perr != nil || mt != "attachment" || len(params) != 1 || params["filename"] == "" {
		t.Fatalf("HTTP download disposition failed strict RFC 6266 parse: disp=%q mt=%q params=%v err=%v", cdInj, mt, params, perr)
	}
	if recInj.Header().Get("X-Evil") != "" {
		t.Fatalf("unexpected injected header X-Evil=%q", recInj.Header().Get("X-Evil"))
	}

	// 3. Non-ASCII filename emits safe ASCII fallback + RFC 6266 filename*=UTF-8''...
	cnAtt := env.uploadLogMustSucceed(t, "sess_dl_a", "数据库报错.log", []byte("ERROR ORA-01555\n"))
	reqCN := httptest.NewRequest(http.MethodGet, "/api/v1/sessions/sess_dl_a/attachments/"+cnAtt.ID, nil)
	reqCN.Header.Set("Authorization", "Bearer "+env.token)
	recCN := httptest.NewRecorder()
	env.handler.ServeHTTP(recCN, reqCN)
	if recCN.Code != http.StatusOK {
		t.Fatalf("download non-ASCII log got %d", recCN.Code)
	}
	cdCN := recCN.Header().Get("Content-Disposition")
	if !strings.HasPrefix(cdCN, "attachment; ") || !strings.Contains(cdCN, "filename*=UTF-8''") {
		t.Fatalf("unexpected non-ASCII Content-Disposition: %q", cdCN)
	}

	// 4. Cross-session IDOR download -> uniform 404 attachment_not_found.
	reqIDOR := httptest.NewRequest(http.MethodGet, "/api/v1/sessions/sess_dl_b/attachments/"+xssAtt.ID, nil)
	reqIDOR.Header.Set("Authorization", "Bearer "+env.token)
	recIDOR := httptest.NewRecorder()
	env.handler.ServeHTTP(recIDOR, reqIDOR)
	if recIDOR.Code != http.StatusNotFound || !strings.Contains(recIDOR.Body.String(), "attachment_not_found") {
		t.Fatalf("cross-session download got %d %s, want 404 attachment_not_found", recIDOR.Code, recIDOR.Body.String())
	}

	// 5. Image attachment preserves inline + ETag 304 semantics unchanged.
	imgAtt := env.uploadPNGMustSucceed(t, "sess_dl_a", "ok.png", makeLogTestPNG(t, 12, 12, 3))
	reqImg := httptest.NewRequest(http.MethodGet, "/api/v1/sessions/sess_dl_a/attachments/"+imgAtt.ID, nil)
	reqImg.Header.Set("Authorization", "Bearer "+env.token)
	recImg := httptest.NewRecorder()
	env.handler.ServeHTTP(recImg, reqImg)
	if recImg.Code != http.StatusOK {
		t.Fatalf("download image got %d", recImg.Code)
	}
	if ct := recImg.Header().Get("Content-Type"); ct != "image/png" {
		t.Fatalf("image Content-Type = %q, want image/png", ct)
	}
	if cdImg := recImg.Header().Get("Content-Disposition"); !strings.HasPrefix(cdImg, "inline; ") {
		t.Fatalf("image Content-Disposition = %q, want inline", cdImg)
	}
	etag := recImg.Header().Get("ETag")
	if etag == "" {
		t.Fatalf("expected non-empty ETag on image download")
	}
	req304 := httptest.NewRequest(http.MethodGet, "/api/v1/sessions/sess_dl_a/attachments/"+imgAtt.ID, nil)
	req304.Header.Set("Authorization", "Bearer "+env.token)
	req304.Header.Set("If-None-Match", etag)
	rec304 := httptest.NewRecorder()
	env.handler.ServeHTTP(rec304, req304)
	if rec304.Code != http.StatusNotModified {
		t.Fatalf("image conditional GET got %d, want 304", rec304.Code)
	}
}

func TestLogAttachments_PreviewPaginationByteCapAndValidation(t *testing.T) {
	env := newLogAPIEnv(t, logAPIEnvOpts{
		llm: &logTestMockLLM{vision: true},
	})
	env.createSession(t, "sess_prev_a", nil)
	env.createSession(t, "sess_prev_b", nil)

	// 1. Normal pagination over 50 lines.
	var sb50 strings.Builder
	for i := 1; i <= 50; i++ {
		if i%10 == 0 {
			fmt.Fprintf(&sb50, "2026-12-28 11:00:%02d ERROR ORA-01555 failure #%d\n", i, i)
		} else {
			fmt.Fprintf(&sb50, "2026-12-28 11:00:%02d INFO regular line %d\n", i, i)
		}
	}
	att50 := env.uploadLogMustSucceed(t, "sess_prev_a", "fifty.log", []byte(sb50.String()))

	recP1 := env.doJSON(http.MethodGet, "/api/v1/sessions/sess_prev_a/attachments/"+att50.ID+"/preview?start_line=1&limit=20", nil)
	if recP1.Code != http.StatusOK {
		t.Fatalf("preview page 1 got %d %s, want 200", recP1.Code, recP1.Body.String())
	}
	if cc := recP1.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("preview Cache-Control = %q, want no-store", cc)
	}
	if xcto := recP1.Header().Get("X-Content-Type-Options"); xcto != "nosniff" {
		t.Fatalf("preview X-Content-Type-Options = %q, want nosniff", xcto)
	}
	var p1 LogAttachmentPreviewResponse
	if err := json.Unmarshal(recP1.Body.Bytes(), &p1); err != nil {
		t.Fatalf("unmarshal p1: %v", err)
	}
	if p1.StartLine != 1 || p1.EndLine != 20 || p1.ReturnedLines != 20 || len(p1.Lines) != 20 {
		t.Fatalf("unexpected p1 range: start=%d end=%d returned=%d len=%d", p1.StartLine, p1.EndLine, p1.ReturnedLines, len(p1.Lines))
	}
	if p1.Lines[0].Number != 1 || !strings.Contains(p1.Lines[0].Text, "regular line 1") {
		t.Fatalf("unexpected p1 first line: %+v", p1.Lines[0])
	}
	if p1.Truncated || p1.NextStartLine != 21 {
		t.Fatalf("p1 truncated=%v next_start_line=%d, want false / 21", p1.Truncated, p1.NextStartLine)
	}
	if p1.Summary == nil || p1.Summary.LevelCounts.Error != 5 {
		t.Fatalf("expected summary with 5 errors, got %+v", p1.Summary)
	}

	// Last page (41..50): next_start_line must be 0.
	recP3 := env.doJSON(http.MethodGet, "/api/v1/sessions/sess_prev_a/attachments/"+att50.ID+"/preview?start_line=41&limit=20", nil)
	if recP3.Code != http.StatusOK {
		t.Fatalf("preview page 3 got %d %s", recP3.Code, recP3.Body.String())
	}
	var p3 LogAttachmentPreviewResponse
	_ = json.Unmarshal(recP3.Body.Bytes(), &p3)
	if p3.StartLine != 41 || p3.EndLine != 50 || len(p3.Lines) != 10 || p3.NextStartLine != 0 || p3.Truncated {
		t.Fatalf("unexpected last page: %+v", p3)
	}

	// 2. 128 KiB response byte cap truncation + seamless cursor resume.
	var sbBig strings.Builder
	const totalBigLines = 220
	pad := strings.Repeat("X", 980)
	for i := 1; i <= totalBigLines; i++ {
		fmt.Fprintf(&sbBig, "LINE_%03d_%s\n", i, pad)
	}
	attBig := env.uploadLogMustSucceed(t, "sess_prev_a", "big_preview.log", []byte(sbBig.String()))

	seenLines := make(map[int]string, totalBigLines)
	sawTruncated := false
	cursor := 1
	for page := 0; page < 10 && cursor > 0; page++ {
		rec := env.doJSON(http.MethodGet, fmt.Sprintf("/api/v1/sessions/sess_prev_a/attachments/%s/preview?start_line=%d&limit=220", attBig.ID, cursor), nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("big preview page %d (cursor=%d) got %d %s", page, cursor, rec.Code, rec.Body.String())
		}
		if len(rec.Body.Bytes()) > 128*1024 {
			t.Fatalf("preview response exceeded 128 KiB cap: got %d bytes", len(rec.Body.Bytes()))
		}
		var resp LogAttachmentPreviewResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal big preview page %d: %v", page, err)
		}
		if resp.Truncated {
			sawTruncated = true
			if resp.NextStartLine != resp.EndLine+1 {
				t.Fatalf("truncated page next_start_line=%d, want end_line+1 (%d)", resp.NextStartLine, resp.EndLine+1)
			}
		}
		for _, ln := range resp.Lines {
			if _, dup := seenLines[ln.Number]; dup {
				t.Fatalf("duplicate line number %d across paginated preview", ln.Number)
			}
			seenLines[ln.Number] = ln.Text
		}
		cursor = resp.NextStartLine
	}
	if !sawTruncated {
		t.Fatalf("expected at least one 128 KiB truncated page for ~220KiB log")
	}
	if len(seenLines) != totalBigLines {
		t.Fatalf("collected %d unique lines across preview pages, want %d", len(seenLines), totalBigLines)
	}

	// 3. Invalid query parameters -> 400.
	for _, q := range []string{
		"start_line=0",
		"start_line=-5",
		"start_line=abc",
		"limit=0",
		"limit=501",
		"limit=xyz",
	} {
		rec := env.doJSON(http.MethodGet, "/api/v1/sessions/sess_prev_a/attachments/"+att50.ID+"/preview?"+q, nil)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("preview with %s got %d %s, want 400", q, rec.Code, rec.Body.String())
		}
	}

	// 4. Image attachment rejected on /preview -> 400 unsupported_attachment_kind.
	imgAtt := env.uploadPNGMustSucceed(t, "sess_prev_a", "pic.png", makeLogTestPNG(t, 16, 16, 1))
	recImgPrev := env.doJSON(http.MethodGet, "/api/v1/sessions/sess_prev_a/attachments/"+imgAtt.ID+"/preview", nil)
	if recImgPrev.Code != http.StatusBadRequest || !strings.Contains(recImgPrev.Body.String(), "unsupported_attachment_kind") {
		t.Fatalf("image preview got %d %s, want 400 unsupported_attachment_kind", recImgPrev.Code, recImgPrev.Body.String())
	}

	// 5. Cross-session IDOR and non-existent attachment -> uniform 404 attachment_not_found.
	recIDOR := env.doJSON(http.MethodGet, "/api/v1/sessions/sess_prev_b/attachments/"+att50.ID+"/preview", nil)
	if recIDOR.Code != http.StatusNotFound || !strings.Contains(recIDOR.Body.String(), "attachment_not_found") {
		t.Fatalf("cross-session preview got %d %s, want 404 attachment_not_found", recIDOR.Code, recIDOR.Body.String())
	}
	recMissing := env.doJSON(http.MethodGet, "/api/v1/sessions/sess_prev_a/attachments/att_nonexistent_123/preview", nil)
	if recMissing.Code != http.StatusNotFound || !strings.Contains(recMissing.Body.String(), "attachment_not_found") {
		t.Fatalf("missing attachment preview got %d %s, want 404 attachment_not_found", recMissing.Code, recMissing.Body.String())
	}
}

func TestLogAttachments_ForkRemapsBlocksToolCallsAndClonesFilesIndependently(t *testing.T) {
	ctx := context.Background()
	var (
		mu       sync.Mutex
		turnStep int
		targetID string
		doneCh   = make(chan struct{}, 4)
	)
	llm := &logTestMockLLM{
		vision: false,
		handler: func(ctx context.Context, req wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
			mu.Lock()
			turnStep++
			step := turnStep
			attID := targetID
			mu.Unlock()

			switch step {
			case 1:
				return &wire.ChatResponse{
					Model:      "deepseek-chat",
					StopReason: wire.StopReasonToolUse,
					Blocks: []wire.ContentBlock{
						{
							Type:       wire.BlockTypeToolCall,
							ToolCallID: "call_inspect_1",
							ToolName:   ai.InspectLogAttachmentToolName,
							Arguments:  fmt.Sprintf(`{"attachment_id":%q,"action":"search","query":"ORA-01555"}`, attID),
						},
					},
				}, nil
			case 2:
				defer func() { doneCh <- struct{}{} }()
				return &wire.ChatResponse{
					Model:      "deepseek-chat",
					StopReason: wire.StopReasonStop,
					Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "已通过日志检索定位 ORA-01555。"}},
				}, nil
			case 3:
				return &wire.ChatResponse{
					Model:      "deepseek-chat",
					StopReason: wire.StopReasonToolUse,
					Blocks: []wire.ContentBlock{
						{
							Type:       wire.BlockTypeToolCall,
							ToolCallID: "call_inspect_fork",
							ToolName:   ai.InspectLogAttachmentToolName,
							Arguments:  fmt.Sprintf(`{"attachment_id":%q,"action":"slice","start_line":1,"limit":10}`, attID),
						},
					},
				}, nil
			default:
				defer func() { doneCh <- struct{}{} }()
				lastMsg := req.Messages[len(req.Messages)-1]
				if len(lastMsg.Blocks) == 0 || lastMsg.Blocks[0].IsError || !strings.Contains(lastMsg.Blocks[0].ToolResultText, "ORA-01555") {
					return &wire.ChatResponse{
						Model:      "deepseek-chat",
						StopReason: wire.StopReasonStop,
						Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "FORK_INSPECT_FAILED: " + fmt.Sprintf("%+v", lastMsg.Blocks)}},
					}, nil
				}
				return &wire.ChatResponse{
					Model:      "deepseek-chat",
					StopReason: wire.StopReasonStop,
					Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "FORK_INSPECT_OK"}},
				}, nil
			}
		},
	}

	env := newLogAPIEnv(t, logAPIEnvOpts{llm: llm})
	textProvID := "llm_text_only"
	env.createSession(t, "sess_fork_src", &textProvID)

	var logBuf strings.Builder
	for i := 1; i <= 420; i++ {
		if i == 5 {
			fmt.Fprintf(&logBuf, "2026-12-28 12:00:05 ERROR ORA-01555: snapshot too old token=Bearer sk-secret-fork-123456\n")
		} else {
			fmt.Fprintf(&logBuf, "2026-12-28 12:00:00 INFO filler line %d\n", i)
		}
	}
	liveLog := env.uploadLogMustSucceed(t, "sess_fork_src", "alert.log", []byte(logBuf.String()))
	missingLog := env.uploadLogMustSucceed(t, "sess_fork_src", "gone.log", []byte("INFO will be removed before fork\n"))

	mu.Lock()
	targetID = liveLog.ID
	mu.Unlock()

	postRec := env.doJSON(http.MethodPost, "/api/v1/sessions/sess_fork_src/messages", map[string]any{
		"content":        "排查 ORA-01555",
		"attachment_ids": []string{liveLog.ID, missingLog.ID},
	})
	if postRec.Code != http.StatusAccepted {
		t.Fatalf("POST /messages got %d %s", postRec.Code, postRec.Body.String())
	}
	<-doneCh
	waitLogSessionIdle(t, env.orch, "sess_fork_src")

	// Delete missingLog's physical file from disk to verify graceful degradation during fork.
	missingRec, err := env.store.Attachments().GetByID(ctx, missingLog.ID)
	if err != nil {
		t.Fatalf("GetByID missingLog: %v", err)
	}
	if err := env.attStore.Delete(ctx, missingRec.StorageKey); err != nil {
		t.Fatalf("delete missingLog file: %v", err)
	}

	srcMsgs, err := env.store.Messages().ListBySession(ctx, "sess_fork_src")
	if err != nil || len(srcMsgs) < 4 {
		t.Fatalf("expected >=4 messages in source session, got %d err=%v", len(srcMsgs), err)
	}
	lastSrcMsg := srcMsgs[len(srcMsgs)-1]

	forkRec := env.doJSON(http.MethodPost, "/api/v1/sessions/sess_fork_src/fork", map[string]any{
		"up_to_message_id": lastSrcMsg.ID,
		"title":            "Log Fork Branch",
	})
	if forkRec.Code != http.StatusCreated {
		t.Fatalf("POST /fork got %d %s, want 201", forkRec.Code, forkRec.Body.String())
	}
	var forkResp ForkSessionResponse
	if err := json.Unmarshal(forkRec.Body.Bytes(), &forkResp); err != nil {
		t.Fatalf("unmarshal forkResp: %v", err)
	}
	if forkResp.CopiedAttachmentCount != 1 || forkResp.OmittedAttachmentCount != 1 {
		t.Fatalf("copied=%d omitted=%d, want 1 / 1", forkResp.CopiedAttachmentCount, forkResp.OmittedAttachmentCount)
	}

	forkSessionID := forkResp.Session.ID
	forkAtts, err := env.store.Attachments().ListBySession(ctx, forkSessionID)
	if err != nil || len(forkAtts) != 1 {
		t.Fatalf("expected 1 cloned attachment in forked session, got %d err=%v", len(forkAtts), err)
	}
	clonedAtt := forkAtts[0]
	if clonedAtt.ID == liveLog.ID {
		t.Fatalf("cloned attachment must have a brand new ID, still got %q", clonedAtt.ID)
	}
	if clonedAtt.Kind != store.AttachmentKindTextLog || clonedAtt.Encoding != "utf-8" ||
		clonedAtt.LineCount != liveLog.LineCount || clonedAtt.RedactionCount != liveLog.RedactionCount ||
		strings.TrimSpace(clonedAtt.SummaryJSON) == "" {
		t.Fatalf("cloned log metadata not preserved: %+v", clonedAtt)
	}
	if !strings.HasPrefix(clonedAtt.StorageKey, forkSessionID+"/") {
		t.Fatalf("cloned StorageKey %q must live under forked session dir %q", clonedAtt.StorageKey, forkSessionID)
	}

	forkMsgs, err := env.store.Messages().ListBySession(ctx, forkSessionID)
	if err != nil || len(forkMsgs) != len(srcMsgs) {
		t.Fatalf("fork message count=%d, want %d (err=%v)", len(forkMsgs), len(srcMsgs), err)
	}

	var userEnv wire.MessageBlocksEnvelope
	if err := json.Unmarshal([]byte(forkMsgs[0].BlocksJSON), &userEnv); err != nil {
		t.Fatalf("unmarshal forked user blocks: %v", err)
	}
	foundClonedLogBlock := false
	foundDegradedLogText := false
	for _, blk := range userEnv.Blocks {
		if blk.Type == wire.BlockTypeLogAttachment && blk.AttachmentID == clonedAtt.ID {
			foundClonedLogBlock = true
		}
		if blk.Type == wire.BlockTypeText && strings.Contains(blk.Text, "原会话日志附件已缺失") && strings.Contains(blk.Text, "gone.log") {
			foundDegradedLogText = true
		}
	}
	if !foundClonedLogBlock || !foundDegradedLogText {
		t.Fatalf("forked user blocks not properly rewritten: blocks=%+v", userEnv.Blocks)
	}

	if strings.Contains(forkMsgs[1].BlocksJSON, liveLog.ID) || !strings.Contains(forkMsgs[1].BlocksJSON, clonedAtt.ID) {
		t.Fatalf("forked assistant BlocksJSON not remapped: %s", forkMsgs[1].BlocksJSON)
	}
	if strings.Contains(forkMsgs[1].ToolCallsJSON, liveLog.ID) || !strings.Contains(forkMsgs[1].ToolCallsJSON, clonedAtt.ID) {
		t.Fatalf("forked assistant ToolCallsJSON not remapped: %s", forkMsgs[1].ToolCallsJSON)
	}
	if strings.Contains(forkMsgs[2].ToolCallsJSON, liveLog.ID) || !strings.Contains(forkMsgs[2].ToolCallsJSON, clonedAtt.ID) {
		t.Fatalf("forked tool ToolCallsJSON not remapped: %s", forkMsgs[2].ToolCallsJSON)
	}

	// Delete source session's physical file to prove forked file copy is strictly independent.
	liveRec, err := env.store.Attachments().GetByID(ctx, liveLog.ID)
	if err != nil {
		t.Fatalf("GetByID liveLog: %v", err)
	}
	if err := env.attStore.Delete(ctx, liveRec.StorageKey); err != nil {
		t.Fatalf("delete source liveLog file: %v", err)
	}

	mu.Lock()
	targetID = clonedAtt.ID
	mu.Unlock()
	postForkRec := env.doJSON(http.MethodPost, "/api/v1/sessions/"+forkSessionID+"/messages", map[string]any{
		"content": "继续查看前 10 行",
	})
	if postForkRec.Code != http.StatusAccepted {
		t.Fatalf("POST /messages in forked session got %d %s", postForkRec.Code, postForkRec.Body.String())
	}
	<-doneCh
	waitLogSessionIdle(t, env.orch, forkSessionID)

	afterForkMsgs, _ := env.store.Messages().ListBySession(ctx, forkSessionID)
	finalForkMsg := afterForkMsgs[len(afterForkMsgs)-1]
	if finalForkMsg.Content != "FORK_INSPECT_OK" {
		t.Fatalf("forked inspect_log_attachment follow-up failed: got %q", finalForkMsg.Content)
	}
}

func TestLogAttachments_DiagnosticsMetricsAndSSEZeroBodyLeak(t *testing.T) {
	ctx := context.Background()
	const secretLogSentinel = "UNIQUE_RAW_LOG_BODY_SENTINEL_987654321"

	var (
		mu       sync.Mutex
		step     int
		logAttID string
		doneCh   = make(chan struct{}, 2)
	)
	llm := &logTestMockLLM{
		vision: true,
		handler: func(ctx context.Context, req wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
			mu.Lock()
			step++
			cur := step
			attID := logAttID
			mu.Unlock()

			switch cur {
			case 1:
				return &wire.ChatResponse{
					Model:      "gpt-4o",
					StopReason: wire.StopReasonToolUse,
					Blocks: []wire.ContentBlock{
						{
							Type:       wire.BlockTypeToolCall,
							ToolCallID: "call_diag_search",
							ToolName:   ai.InspectLogAttachmentToolName,
							Arguments:  fmt.Sprintf(`{"attachment_id":%q,"action":"search","query":"ORA-01555"}`, attID),
						},
						{
							Type:       wire.BlockTypeToolCall,
							ToolCallID: "call_diag_slice",
							ToolName:   ai.InspectLogAttachmentToolName,
							Arguments:  fmt.Sprintf(`{"attachment_id":%q,"action":"slice","start_line":1,"limit":5}`, attID),
						},
					},
				}, nil
			default:
				defer func() { doneCh <- struct{}{} }()
				return &wire.ChatResponse{
					Model:      "gpt-4o",
					StopReason: wire.StopReasonStop,
					Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "诊断统计测试完成"}},
				}, nil
			}
		},
	}

	env := newLogAPIEnv(t, logAPIEnvOpts{llm: llm})
	env.createSession(t, "sess_diag_log", nil)
	env.createSession(t, "sess_diag_other", nil)

	log1Content := fmt.Sprintf("2026-12-28 13:00:01 INFO %s\n2026-12-28 13:00:02 ERROR ORA-01555: snapshot too old\n", secretLogSentinel)
	log2Content := "2026-12-28 13:05:00 WARN disk usage 85%\n"
	att1 := env.uploadLogMustSucceed(t, "sess_diag_log", "db_alert.log", []byte(log1Content))
	att2 := env.uploadLogMustSucceed(t, "sess_diag_log", "sys_warn.log", []byte(log2Content))
	_ = env.uploadPNGMustSucceed(t, "sess_diag_log", "chart.png", makeLogTestPNG(t, 16, 16, 9))
	_ = env.uploadLogMustSucceed(t, "sess_diag_other", "other.log", []byte("INFO unrelated session log\n"))

	mu.Lock()
	logAttID = att1.ID
	mu.Unlock()

	ts := httptest.NewServer(env.handler)
	t.Cleanup(ts.Close)

	sseCtx, sseCancel := context.WithCancel(ctx)
	defer sseCancel()
	sseReq, err := http.NewRequestWithContext(sseCtx, http.MethodGet, ts.URL+"/api/v1/events?session_id=sess_diag_log", nil)
	if err != nil {
		t.Fatalf("new SSE request: %v", err)
	}
	sseReq.Header.Set("Authorization", "Bearer "+env.token)
	sseResp, err := ts.Client().Do(sseReq)
	if err != nil {
		t.Fatalf("connect SSE: %v", err)
	}
	defer sseResp.Body.Close()
	if sseResp.StatusCode != http.StatusOK {
		t.Fatalf("SSE status = %d, want 200", sseResp.StatusCode)
	}

	type rawSSEFrame struct {
		event string
		data  string
	}
	framesCh := make(chan rawSSEFrame, 64)
	connectedCh := make(chan struct{}, 1)
	go func() {
		scanner := bufio.NewScanner(sseResp.Body)
		scanner.Buffer(make([]byte, 64*1024), 512*1024)
		var curEvent string
		for scanner.Scan() {
			line := scanner.Text()
			if strings.HasPrefix(line, "event: ") {
				curEvent = strings.TrimPrefix(line, "event: ")
			} else if strings.HasPrefix(line, "data: ") {
				data := strings.TrimPrefix(line, "data: ")
				if curEvent == "connected" {
					select {
					case connectedCh <- struct{}{}:
					default:
					}
				}
				framesCh <- rawSSEFrame{event: curEvent, data: data}
				curEvent = ""
			}
		}
		close(framesCh)
	}()

	select {
	case <-connectedCh:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for SSE connected event")
	}

	postRec := env.doJSON(http.MethodPost, "/api/v1/sessions/sess_diag_log/messages", map[string]any{
		"content":        "分析 db_alert.log",
		"attachment_ids": []string{att1.ID, att2.ID},
	})
	if postRec.Code != http.StatusAccepted {
		t.Fatalf("POST /messages got %d %s", postRec.Code, postRec.Body.String())
	}

	<-doneCh
	waitLogSessionIdle(t, env.orch, "sess_diag_log")

	var toolResultEvents []ai.Event
	deadline := time.After(3 * time.Second)
	for sawCompleted := false; !sawCompleted; {
		select {
		case frame, ok := <-framesCh:
			if !ok {
				sawCompleted = true
				break
			}
			if frame.event == string(ai.EventToolResult) {
				if strings.Contains(frame.data, secretLogSentinel) {
					t.Fatalf("SSE EventToolResult leaked raw log content: %s", frame.data)
				}
				var ev ai.Event
				if err := json.Unmarshal([]byte(frame.data), &ev); err != nil {
					t.Fatalf("unmarshal SSE tool_result: %v", err)
				}
				if ev.ToolName == ai.InspectLogAttachmentToolName {
					if ev.Content != "" || ev.Chunk != "" {
						t.Fatalf("SSE tool_result must not carry content/chunk: %+v", ev)
					}
					if ev.LogInspect == nil || ev.LogInspect.AttachmentID != att1.ID || ev.LogInspect.Filename != "db_alert.log" {
						t.Fatalf("SSE tool_result missing expected log_inspect metadata: %+v", ev)
					}
					toolResultEvents = append(toolResultEvents, ev)
				}
			}
			if frame.event == string(ai.EventRunCompleted) {
				sawCompleted = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for SSE tool_result & run_completed frames (got %d tool_result)", len(toolResultEvents))
		}
	}
	sseCancel()
	_, _ = io.Copy(io.Discard, sseResp.Body)

	if len(toolResultEvents) != 2 {
		t.Fatalf("expected 2 SSE EventToolResult frames for inspect_log_attachment, got %d", len(toolResultEvents))
	}
	actionsSeen := map[string]bool{}
	for _, ev := range toolResultEvents {
		actionsSeen[ev.LogInspect.Action] = true
		if ev.LogInspect.Action == ai.LogInspectActionSearch {
			if ev.LogInspect.Query != "ORA-01555" || ev.LogInspect.MatchCount != 1 {
				t.Fatalf("unexpected search SSE metadata: %+v", ev.LogInspect)
			}
		}
		if ev.LogInspect.Action == ai.LogInspectActionSlice {
			if ev.LogInspect.StartLine != 1 || ev.LogInspect.EndLine != 2 {
				t.Fatalf("unexpected slice SSE metadata: %+v", ev.LogInspect)
			}
		}
	}
	if !actionsSeen[ai.LogInspectActionSearch] || !actionsSeen[ai.LogInspectActionSlice] {
		t.Fatalf("expected both search and slice SSE events, saw %+v", actionsSeen)
	}

	diagRec := env.doJSON(http.MethodGet, "/api/v1/sessions/sess_diag_log/diagnostics", nil)
	if diagRec.Code != http.StatusOK {
		t.Fatalf("GET /diagnostics got %d %s, want 200", diagRec.Code, diagRec.Body.String())
	}
	var diag SessionDiagnosticsResponse
	if err := json.Unmarshal(diagRec.Body.Bytes(), &diag); err != nil {
		t.Fatalf("unmarshal diagnostics: %v", err)
	}

	cc := diag.CacheAndContext
	if !cc.LogInspectToolEnabled {
		t.Fatalf("expected log_inspect_tool_enabled=true")
	}
	if cc.LogAttachmentsCount != 2 {
		t.Fatalf("log_attachments_count = %d, want 2 (images and other sessions excluded)", cc.LogAttachmentsCount)
	}
	wantTotalBytes := att1.SizeBytes + att2.SizeBytes
	if cc.LogAttachmentsTotalBytes != wantTotalBytes {
		t.Fatalf("log_attachments_total_bytes = %d, want %d", cc.LogAttachmentsTotalBytes, wantTotalBytes)
	}
	if cc.LogInspectCallsCount != 2 {
		t.Fatalf("log_inspect_calls_count = %d, want 2", cc.LogInspectCallsCount)
	}
}
