package hub

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

func TestBatch3_SEC13_PerNodeQuotaIsolatesOtherNodes(t *testing.T) {
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	// Global cap = 20, per-node cap should prevent node-evil from filling the global cache.
	cache := newNonceReplayCacheWithPerNode(10*time.Minute, 20, 5)

	for i := 0; i < 5; i++ {
		if !cache.CheckAndRecord("node-evil", strconv.Itoa(i), now) {
			t.Fatalf("expected evil node nonce %d within per-node cap to succeed", i)
		}
	}
	// 6th nonce for node-evil must be rejected by per-node fair-share quota.
	if cache.CheckAndRecord("node-evil", "5", now) {
		t.Fatal("SECURITY FAILURE (SEC-13): node-evil exceeded per-node fair-share quota")
	}
	// Innocent node-good MUST still be accepted!
	if !cache.CheckAndRecord("node-good", "0", now) {
		t.Fatal("SECURITY FAILURE (SEC-13): node-evil exhausted replay cache and blocked node-good")
	}

	// After window elapses, node-evil recovers cleanly on sweep/next check.
	if !cache.CheckAndRecord("node-evil", "after-window", now.Add(11*time.Minute)) {
		t.Fatal("expected node-evil to recover after replay window expires")
	}
}

func TestBatch3_SEC13_InvalidReportJSONDoesNotConsumeReplayQuota(t *testing.T) {
	st, err := store.OpenSQLite(context.Background(), ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer st.Close()

	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	h, err := New(st, Config{
		MaxReplayEntries:        10,
		MaxReplayEntriesPerNode: 4,
		Now:                     func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	defer h.Close()

	// Seed two authenticated nodes: node-evil and node-good.
	seedNode := func(id, secret string) {
		if err := st.Nodes().Create(context.Background(), &store.Node{
			ID:         id,
			Name:       id,
			SecretHash: store.HashNodeSecret(secret),
			Status:     store.NodeStatusOffline,
			CreatedAt:  now,
		}); err != nil {
			t.Fatalf("create node %s: %v", id, err)
		}
	}
	const evilSecret = "evil-secret-value-0123456789abcdef"
	const goodSecret = "good-secret-value-0123456789abcdef"
	seedNode("node-evil", evilSecret)
	seedNode("node-good", goodSecret)

	mux := http.NewServeMux()
	h.RegisterRoutes(mux)

	randNonce := func() string {
		n, err := protocol.GenerateNonceHex()
		if err != nil {
			t.Fatalf("GenerateNonceHex: %v", err)
		}
		return n
	}

	sendSigned := func(method, path, nodeID, secret string, body []byte) *httptest.ResponseRecorder {
		tsStr := strconv.FormatInt(now.UnixMilli(), 10)
		nonce := randNonce()
		key, err := protocol.DeriveAuthKey(secret)
		if err != nil {
			t.Fatalf("derive key: %v", err)
		}
		sig := protocol.ComputeHTTPRequestSignature(key, method, path, nodeID, tsStr, nonce, body)
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		req.Header.Set(protocol.HeaderNodeID, nodeID)
		req.Header.Set(protocol.HeaderTimestamp, tsStr)
		req.Header.Set(protocol.HeaderNonce, nonce)
		req.Header.Set(protocol.HeaderSignature, sig)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// Send 12 valid-HMAC requests with invalid JSON body from node-evil (exceeds per-node cap 4 AND global cap 10).
	for i := 0; i < 12; i++ {
		rec := sendSigned(http.MethodPost, "/api/v1/agent/report", "node-evil", evilSecret, []byte(`{not-valid-json`))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("invalid JSON report #%d got HTTP %d (%s), want 400", i, rec.Code, rec.Body.String())
		}
	}

	// Send a valid AUTH_REQ from node-evil: should still succeed because invalid JSON did NOT consume quota!
	authEnv, err := protocol.NewEnvelope("msg_1", protocol.TypeAuthReq, now.UnixMilli(), protocol.AuthReqPayload{
		NodeID: "node-evil",
	})
	if err != nil {
		t.Fatalf("NewEnvelope: %v", err)
	}
	rawAuth, _ := protocol.MarshalEnvelope(authEnv)
	recEvilValid := sendSigned(http.MethodPost, "/api/v1/agent/report", "node-evil", evilSecret, rawAuth)
	if recEvilValid.Code != http.StatusOK {
		t.Fatalf("SECURITY FAILURE (SEC-13): invalid JSON consumed replay quota; valid request got HTTP %d (%s)", recEvilValid.Code, recEvilValid.Body.String())
	}

	// Now fill node-evil's quota with valid HEARTBEAT envelopes (4 total including AUTH_REQ above).
	hbEnv, _ := protocol.NewEnvelope("msg_hb", protocol.TypeHeartbeat, now.UnixMilli(), protocol.HeartbeatPayload{})
	rawHB, _ := protocol.MarshalEnvelope(hbEnv)
	for i := 0; i < 3; i++ {
		rec := sendSigned(http.MethodPost, "/api/v1/agent/report", "node-evil", evilSecret, rawHB)
		if rec.Code != http.StatusOK {
			t.Fatalf("valid heartbeat #%d failed: %d %s", i, rec.Code, rec.Body.String())
		}
	}
	// Next valid request from node-evil hits its per-node quota -> 401 replay_detected.
	recBlocked := sendSigned(http.MethodPost, "/api/v1/agent/report", "node-evil", evilSecret, rawHB)
	if recBlocked.Code != http.StatusUnauthorized {
		t.Fatalf("expected node-evil over per-node quota to get 401, got %d (%s)", recBlocked.Code, recBlocked.Body.String())
	}

	// node-good MUST remain completely unaffected!
	goodAuthEnv, _ := protocol.NewEnvelope("msg_good", protocol.TypeAuthReq, now.UnixMilli(), protocol.AuthReqPayload{
		NodeID: "node-good",
	})
	rawGoodAuth, _ := protocol.MarshalEnvelope(goodAuthEnv)
	recGood := sendSigned(http.MethodPost, "/api/v1/agent/report", "node-good", goodSecret, rawGoodAuth)
	if recGood.Code != http.StatusOK {
		t.Fatalf("SECURITY FAILURE (SEC-13): node-good blocked after node-evil filled its quota: HTTP %d (%s)", recGood.Code, recGood.Body.String())
	}
}
