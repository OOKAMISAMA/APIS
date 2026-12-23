package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/ai"
	"github.com/OOKAMISAMA/APIS/internal/server/api"
	"github.com/OOKAMISAMA/APIS/internal/server/guard"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

type hookStore struct {
	store.Store
	providers store.LLMProviderRepository
}

func (h *hookStore) LLMProviders() store.LLMProviderRepository {
	return h.providers
}

type pauseOnceProviderRepo struct {
	store.LLMProviderRepository
	mu        sync.Mutex
	armed     bool
	hitCh     chan struct{}
	releaseCh chan struct{}
}

func (r *pauseOnceProviderRepo) GetByID(ctx context.Context, id string) (*store.LLMProvider, error) {
	p, err := r.LLMProviderRepository.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	shouldPause := r.armed
	if shouldPause {
		r.armed = false
	}
	r.mu.Unlock()
	if shouldPause {
		close(r.hitCh)
		<-r.releaseCh
	}
	return p, nil
}

func TestBatch5_B2_StaleMetadataEditNeverOverwritesNewOriginAPIKey(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	masterKey := bytes.Repeat([]byte{0x52}, 32)
	enc, err := store.NewEncryptor(masterKey)
	if err != nil {
		t.Fatalf("NewEncryptor: %v", err)
	}

	hookRepo := &pauseOnceProviderRepo{
		LLMProviderRepository: st.LLMProviders(),
		hitCh:                 make(chan struct{}),
		releaseCh:             make(chan struct{}),
	}
	wrappedStore := &hookStore{Store: st, providers: hookRepo}

	clk := newFakeClock()
	srv, err := api.NewServer(api.ServerConfig{
		Store:        wrappedStore,
		CookieSecure: false,
		MasterKey:    masterKey,
		Now:          clk.Now,
		StartedAt:    clk.Now(),
	})
	if err != nil {
		t.Fatalf("api.NewServer: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	handler := srv.Handler()

	// Setup admin and obtain bearer token.
	setupReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/v1/auth/setup", strings.NewReader(`{"password":"Batch5Admin#2026"}`))
	setupReq.Header.Set("Content-Type", "application/json")
	setupReq.Header.Set("Origin", "http://127.0.0.1:8080")
	setupRec := httptest.NewRecorder()
	handler.ServeHTTP(setupRec, setupReq)
	if setupRec.Code != http.StatusOK {
		t.Fatalf("setup failed: %d %s", setupRec.Code, setupRec.Body.String())
	}
	var setupResp api.AuthTokenResponse
	if err := json.Unmarshal(setupRec.Body.Bytes(), &setupResp); err != nil {
		t.Fatalf("decode setup: %v", err)
	}
	token := setupResp.Token

	// Create initial provider on origin-one with old secret key.
	createBody := `{
		"name": "Initial Provider",
		"provider_type": "openai",
		"wire_api": "openai_chat",
		"auth_type": "api_key",
		"base_url": "https://origin-one.example/v1",
		"api_key": "sk-old-secret-111111",
		"model_id": "gpt-4o"
	}`
	createReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/v1/settings/llm-providers", strings.NewReader(createBody))
	createReq.Header.Set("Content-Type", "application/json")
	createReq.Header.Set("Authorization", "Bearer "+token)
	createRec := httptest.NewRecorder()
	handler.ServeHTTP(createRec, createReq)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create provider failed: %d %s", createRec.Code, createRec.Body.String())
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode create: %v", err)
	}

	// Arm pause for Request A (metadata-only edit: only changing name).
	hookRepo.mu.Lock()
	hookRepo.armed = true
	hookRepo.mu.Unlock()

	recA := httptest.NewRecorder()
	doneA := make(chan struct{})
	go func() {
		defer close(doneA)
		reqA := httptest.NewRequest(http.MethodPut, "http://127.0.0.1:8080/api/v1/settings/llm-providers/"+created.ID,
			strings.NewReader(`{"name":"Renamed By A"}`))
		reqA.Header.Set("Content-Type", "application/json")
		reqA.Header.Set("Authorization", "Bearer "+token)
		handler.ServeHTTP(recA, reqA)
	}()

	// Wait until Request A has read the stale snapshot (origin-one + old key).
	<-hookRepo.hitCh

	// Request B concurrently migrates base_url cross-origin to origin-two with a brand-new API key.
	reqB := httptest.NewRequest(http.MethodPut, "http://127.0.0.1:8080/api/v1/settings/llm-providers/"+created.ID,
		strings.NewReader(`{"base_url":"https://origin-two.example/v1","api_key":"sk-new-secret-222222"}`))
	reqB.Header.Set("Content-Type", "application/json")
	reqB.Header.Set("Authorization", "Bearer "+token)
	recB := httptest.NewRecorder()
	handler.ServeHTTP(recB, reqB)
	if recB.Code != http.StatusOK {
		close(hookRepo.releaseCh)
		<-doneA
		t.Fatalf("Request B cross-origin update failed: %d %s", recB.Code, recB.Body.String())
	}

	// Resume Request A and let it finish.
	close(hookRepo.releaseCh)
	<-doneA
	if recA.Code != http.StatusOK {
		t.Fatalf("Request A metadata-only edit failed: %d %s", recA.Code, recA.Body.String())
	}

	// Inspect DB: MUST preserve origin-two AND sk-new-secret-222222 (NEVER old secret!).
	after, err := st.LLMProviders().GetByID(ctx, created.ID)
	if err != nil {
		t.Fatalf("GetByID after race: %v", err)
	}
	if after.BaseURL != "https://origin-two.example/v1" {
		t.Fatalf("B-2 FAILURE: base_url reverted/corrupted to %q, want origin-two", after.BaseURL)
	}
	plain, err := enc.Decrypt(after.APIKeyEncrypted)
	if err != nil {
		t.Fatalf("Decrypt after race: %v", err)
	}
	if plain != "sk-new-secret-222222" {
		t.Fatalf("B-2 SECURITY FAILURE: stale metadata edit overwrote API key with %q on new origin %q (want sk-new-secret-222222)",
			plain, after.BaseURL)
	}
	if after.Name != "Renamed By A" {
		t.Fatalf("expected metadata name update to apply, got %q", after.Name)
	}

	// Also verify concurrent API key rotation against stale base_url / key returns 409 Conflict!
	hookRepo.mu.Lock()
	hookRepo.hitCh = make(chan struct{})
	hookRepo.releaseCh = make(chan struct{})
	hookRepo.armed = true
	hookRepo.mu.Unlock()

	recC := httptest.NewRecorder()
	doneC := make(chan struct{})
	go func() {
		defer close(doneC)
		reqC := httptest.NewRequest(http.MethodPut, "http://127.0.0.1:8080/api/v1/settings/llm-providers/"+created.ID,
			strings.NewReader(`{"api_key":"sk-stale-origin-two-key"}`))
		reqC.Header.Set("Content-Type", "application/json")
		reqC.Header.Set("Authorization", "Bearer "+token)
		handler.ServeHTTP(recC, reqC)
	}()

	<-hookRepo.hitCh

	reqD := httptest.NewRequest(http.MethodPut, "http://127.0.0.1:8080/api/v1/settings/llm-providers/"+created.ID,
		strings.NewReader(`{"base_url":"https://origin-three.example/v1","api_key":"sk-origin-three-key"}`))
	reqD.Header.Set("Content-Type", "application/json")
	reqD.Header.Set("Authorization", "Bearer "+token)
	recD := httptest.NewRecorder()
	handler.ServeHTTP(recD, reqD)
	if recD.Code != http.StatusOK {
		close(hookRepo.releaseCh)
		<-doneC
		t.Fatalf("Request D failed: %d %s", recD.Code, recD.Body.String())
	}

	close(hookRepo.releaseCh)
	<-doneC
	if recC.Code != http.StatusConflict {
		t.Fatalf("B-2 FAILURE: stale api_key update after concurrent origin change got HTTP %d, want 409 Conflict (%s)",
			recC.Code, recC.Body.String())
	}
	afterD, err := st.LLMProviders().GetByID(ctx, created.ID)
	if err != nil {
		t.Fatalf("GetByID after D: %v", err)
	}
	plainD, err := enc.Decrypt(afterD.APIKeyEncrypted)
	if err != nil {
		t.Fatalf("Decrypt after D: %v", err)
	}
	if afterD.BaseURL != "https://origin-three.example/v1" || plainD != "sk-origin-three-key" {
		t.Fatalf("B-2 FAILURE: DB corrupted after rejected C: base_url=%q key=%q", afterD.BaseURL, plainD)
	}
}

type hookSessionStore struct {
	store.Store
	sessions store.SessionRepository
}

func (h *hookSessionStore) Sessions() store.SessionRepository {
	return h.sessions
}

type pauseOnceListFilteredSessionRepo struct {
	store.SessionRepository
	mu        sync.Mutex
	armed     bool
	hitCh     chan struct{}
	releaseCh chan struct{}
}

func (r *pauseOnceListFilteredSessionRepo) maybePause() {
	r.mu.Lock()
	shouldPause := r.armed
	if shouldPause {
		r.armed = false
	}
	r.mu.Unlock()
	if shouldPause {
		close(r.hitCh)
		<-r.releaseCh
	}
}

func (r *pauseOnceListFilteredSessionRepo) ListFiltered(ctx context.Context, filter store.SessionFilter) ([]*store.SessionListRow, int, error) {
	rows, total, err := r.SessionRepository.ListFiltered(ctx, filter)
	if err != nil {
		return nil, 0, err
	}
	r.maybePause()
	return rows, total, nil
}

func (r *pauseOnceListFilteredSessionRepo) ListIDsByNode(ctx context.Context, nodeID string) ([]string, error) {
	ids, err := r.SessionRepository.ListIDsByNode(ctx, nodeID)
	if err != nil {
		return nil, err
	}
	r.maybePause()
	return ids, nil
}

// TestBatch6_R09_DeleteNodeGlobalBarrierBlocksConcurrentAddSessionNodes
// replicates the 4th-round audit probe for R-09 end-to-end through real HTTP
// handlers, Orchestrator, and SQLite:
//  1. Pausing handleDeleteNode right after ListFiltered (now inside the global
//     scopeMembershipMu.Lock()) MUST block concurrent handleAddSessionNodes
//     until node deletion finishes;
//  2. Holding a per-session MutateSessionScope write barrier after
//     handleAddSessionNodes MUST block handleDeleteNode from returning 200
//     until the barrier is released, with zero deadlock.
func TestBatch6_R09_DeleteNodeGlobalBarrierBlocksConcurrentAddSessionNodes(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	sessHook := &pauseOnceListFilteredSessionRepo{
		SessionRepository: st.Sessions(),
		hitCh:             make(chan struct{}),
		releaseCh:         make(chan struct{}),
	}
	wrappedStore := &hookSessionStore{Store: st, sessions: sessHook}

	disp := newFakeDispatcher()
	orch, err := ai.NewOrchestrator(ai.OrchestratorConfig{
		Store:      wrappedStore,
		Dispatcher: disp,
		Guard:      guard.NewDefault(),
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	t.Cleanup(func() { _ = orch.Close() })

	clk := newFakeClock()
	srv, err := api.NewServer(api.ServerConfig{
		Store:        wrappedStore,
		Orchestrator: orch,
		CookieSecure: false,
		MasterKey:    bytes.Repeat([]byte{0x61}, 32),
		Now:          clk.Now,
		StartedAt:    clk.Now(),
	})
	if err != nil {
		t.Fatalf("api.NewServer: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	handler := srv.Handler()

	// Setup admin and obtain bearer token.
	setupReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/v1/auth/setup", strings.NewReader(`{"password":"Batch6Admin#2026"}`))
	setupReq.Header.Set("Content-Type", "application/json")
	setupReq.Header.Set("Origin", "http://127.0.0.1:8080")
	setupRec := httptest.NewRecorder()
	handler.ServeHTTP(setupRec, setupReq)
	if setupRec.Code != http.StatusOK {
		t.Fatalf("setup failed: %d %s", setupRec.Code, setupRec.Body.String())
	}
	var setupResp api.AuthTokenResponse
	if err := json.Unmarshal(setupRec.Body.Bytes(), &setupResp); err != nil {
		t.Fatalf("decode setup: %v", err)
	}
	token := setupResp.Token

	now := clk.Now()
	for _, nid := range []string{"node_r09_a", "node_r09_b"} {
		if err := st.Nodes().Create(ctx, &store.Node{
			ID:         nid,
			Name:       nid,
			SecretHash: store.HashNodeSecret("secret-" + nid),
			Status:     store.NodeStatusOnline,
			CreatedAt:  now,
		}); err != nil {
			t.Fatalf("seed node %s: %v", nid, err)
		}
	}
	if err := st.Sessions().Create(ctx, &store.Session{
		ID:        "sess_r09_1",
		Title:     "R09 Probe Session",
		CreatedAt: now,
		UpdatedAt: now,
	}); err != nil {
		t.Fatalf("seed session: %v", err)
	}

	// Probe 1: Pause handleDeleteNode immediately after ListFiltered returns (0 rows).
	// Concurrent handleAddSessionNodes MUST block on scopeMembershipMu.RLock() until
	// handleDeleteNode finishes deleting node_r09_a, and then fail (cannot bind deleted node).
	sessHook.mu.Lock()
	sessHook.armed = true
	sessHook.mu.Unlock()

	delRecA := httptest.NewRecorder()
	delDoneA := make(chan struct{})
	go func() {
		defer close(delDoneA)
		req := httptest.NewRequest(http.MethodDelete, "http://127.0.0.1:8080/api/v1/nodes/node_r09_a", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		handler.ServeHTTP(delRecA, req)
	}()

	select {
	case <-sessHook.hitCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for handleDeleteNode to reach ListFiltered")
	}

	addRecA := httptest.NewRecorder()
	addDoneA := make(chan struct{})
	go func() {
		defer close(addDoneA)
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/v1/sessions/sess_r09_1/nodes",
			strings.NewReader(`{"node_id":"node_r09_a"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		handler.ServeHTTP(addRecA, req)
	}()

	select {
	case <-addDoneA:
		close(sessHook.releaseCh)
		<-delDoneA
		t.Fatalf("R-09 FAILURE: handleAddSessionNodes completed (HTTP %d) while handleDeleteNode held global barrier after ListFiltered", addRecA.Code)
	case <-time.After(100 * time.Millisecond):
		// Expected: blocked behind handleDeleteNode's exclusive scopeMembershipMu.Lock().
	}

	close(sessHook.releaseCh)
	<-delDoneA
	<-addDoneA

	if delRecA.Code != http.StatusOK {
		t.Fatalf("handleDeleteNode(node_r09_a) got HTTP %d, want 200: %s", delRecA.Code, delRecA.Body.String())
	}
	if addRecA.Code == http.StatusOK {
		t.Fatalf("R-09 FAILURE: handleAddSessionNodes returned 200 after node_r09_a was deleted: %s", addRecA.Body.String())
	}
	if bindings, err := st.Sessions().ListNodes(ctx, "sess_r09_1"); err != nil {
		t.Fatalf("ListNodes: %v", err)
	} else if len(bindings) != 0 {
		t.Fatalf("R-09 FAILURE: expected 0 bindings after deleted node race, got %d", len(bindings))
	}

	// Probe 2: Bind node_r09_b via handleAddSessionNodes, then hold MutateSessionScope
	// write barrier on sess_r09_1. Concurrent handleDeleteNode MUST block and NOT return 200
	// while the session write barrier is held.
	addReqB := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/v1/sessions/sess_r09_1/nodes",
		strings.NewReader(`{"node_id":"node_r09_b"}`))
	addReqB.Header.Set("Content-Type", "application/json")
	addReqB.Header.Set("Authorization", "Bearer "+token)
	addRecB := httptest.NewRecorder()
	handler.ServeHTTP(addRecB, addReqB)
	if addRecB.Code != http.StatusOK {
		t.Fatalf("bind node_r09_b failed: HTTP %d %s", addRecB.Code, addRecB.Body.String())
	}

	barrierHeld := make(chan struct{})
	releaseBarrier := make(chan struct{})
	barrierDone := make(chan error, 1)
	go func() {
		barrierDone <- orch.MutateSessionScope(ctx, "sess_r09_1", nil, func(context.Context) error {
			close(barrierHeld)
			<-releaseBarrier
			return nil
		})
	}()
	<-barrierHeld

	delRecB := httptest.NewRecorder()
	delDoneB := make(chan struct{})
	go func() {
		defer close(delDoneB)
		req := httptest.NewRequest(http.MethodDelete, "http://127.0.0.1:8080/api/v1/nodes/node_r09_b", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		handler.ServeHTTP(delRecB, req)
	}()

	select {
	case <-delDoneB:
		close(releaseBarrier)
		<-barrierDone
		t.Fatalf("R-09 FAILURE: handleDeleteNode(node_r09_b) returned HTTP %d while sess_r09_1 write barrier was held", delRecB.Code)
	case <-time.After(100 * time.Millisecond):
		// Expected: blocked until sess_r09_1 barrier releases.
	}

	close(releaseBarrier)
	if err := <-barrierDone; err != nil {
		t.Fatalf("barrier failed: %v", err)
	}
	select {
	case <-delDoneB:
	case <-time.After(3 * time.Second):
		t.Fatal("handleDeleteNode(node_r09_b) deadlocked after releasing barrier")
	}
	if delRecB.Code != http.StatusOK {
		t.Fatalf("handleDeleteNode(node_r09_b) got HTTP %d, want 200: %s", delRecB.Code, delRecB.Body.String())
	}
	if bindings, err := st.Sessions().ListNodes(ctx, "sess_r09_1"); err != nil {
		t.Fatalf("ListNodes after delete: %v", err)
	} else if len(bindings) != 0 {
		t.Fatalf("expected 0 bindings after node_r09_b deletion, got %d", len(bindings))
	}
}
