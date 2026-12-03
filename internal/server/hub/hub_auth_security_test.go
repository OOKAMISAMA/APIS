package hub_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
)

func TestHubSecurity_RejectsLegacyPlaintextAuthOnWSSAndLongPoll(t *testing.T) {
	st := openTestStore(t)
	seedNode(t, st, "node-legacy", "sec-legacy-123", protocol.ConnectModeDirect, "", "")

	_, ts := startTestHubServer(t, st, hub.Config{
		AuthTimeout:     2 * time.Second,
		LongPollTimeout: 200 * time.Millisecond,
	})
	ctx := context.Background()

	t.Run("WSS rejects legacy AUTH_REQ first frame", func(t *testing.T) {
		conn, _, err := websocket.Dial(ctx, wsURL(ts), nil)
		if err != nil {
			t.Fatalf("ws dial: %v", err)
		}
		defer conn.CloseNow()

		// Send legacy AUTH_REQ directly as frame 1.
		legacyEnv, err := protocol.NewEnvelope("legacy-1", protocol.TypeAuthReq, time.Now().UnixMilli(), map[string]any{
			"node_id":     "node-legacy",
			"node_secret": "sec-legacy-123",
		})
		if err != nil {
			t.Fatalf("new envelope: %v", err)
		}
		raw, _ := protocol.MarshalEnvelope(legacyEnv)
		if err := conn.Write(ctx, websocket.MessageText, raw); err != nil {
			t.Fatalf("write legacy AUTH_REQ: %v", err)
		}

		_, ackRaw, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("read AUTH_ACK: %v", err)
		}
		ackEnv, err := protocol.UnmarshalEnvelope(ackRaw)
		if err != nil || ackEnv.Type != protocol.TypeAuthAck {
			t.Fatalf("expected AUTH_ACK, got %v err=%v", ackEnv, err)
		}
		var ack protocol.AuthAckPayload
		if err := ackEnv.DecodePayload(&ack); err != nil {
			t.Fatalf("decode AUTH_ACK: %v", err)
		}
		if ack.OK || ack.ErrorCode != protocol.ErrCodeAuthUpgradeRequired {
			t.Fatalf("expected ERR_AUTH_UPGRADE_REQUIRED, got %+v", ack)
		}
	})

	t.Run("LongPoll rejects deprecated X-APIS-Node-Secret header", func(t *testing.T) {
		for _, ep := range []struct {
			method string
			path   string
			body   []byte
		}{
			{method: http.MethodGet, path: "/api/v1/agent/poll"},
			{method: http.MethodPost, path: "/api/v1/agent/report", body: []byte(`{"msg_id":"m1","type":"HEARTBEAT","ts":1764118297000,"payload":{}}`)},
		} {
			req, _ := http.NewRequest(ep.method, ts.URL+ep.path, bytes.NewReader(ep.body))
			req.Header.Set(hub.HeaderNodeID, "node-legacy")
			req.Header.Set("X-APIS-Node-Secret", "sec-legacy-123")
			resp, err := ts.Client().Do(req)
			if err != nil {
				t.Fatalf("do %s %s: %v", ep.method, ep.path, err)
			}
			var errBody struct {
				ErrorCode protocol.ErrorCode `json:"error_code"`
			}
			_ = json.NewDecoder(resp.Body).Decode(&errBody)
			resp.Body.Close()

			if resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("%s %s status = %d, want 401", ep.method, ep.path, resp.StatusCode)
			}
			if errBody.ErrorCode != protocol.ErrCodeAuthUpgradeRequired {
				t.Fatalf("%s %s error_code = %q, want %q", ep.method, ep.path, errBody.ErrorCode, protocol.ErrCodeAuthUpgradeRequired)
			}
		}
	})
}

func TestHubSecurity_LongPollAntiReplayClockSkewAndQueryRejection(t *testing.T) {
	st := openTestStore(t)
	const (
		nodeID = "lp-sec-01"
		secret = "sec-lp-anti-replay-01"
	)
	seedNode(t, st, nodeID, secret, protocol.ConnectModeDirect, "", "")

	var (
		clockMu sync.Mutex
		now     = time.UnixMilli(1764118297000).UTC()
	)
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advanceNow := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	_, ts := startTestHubServer(t, st, hub.Config{
		LongPollTimeout:   50 * time.Millisecond,
		AuthClockSkew:     5 * time.Minute,
		NonceReplayWindow: 10 * time.Minute,
		SweepInterval:     50 * time.Millisecond,
		Now:               getNow,
	})

	key, err := protocol.DeriveAuthKey(secret)
	if err != nil {
		t.Fatalf("DeriveAuthKey: %v", err)
	}

	buildSignedReq := func(method, path, rawQuery string, tsMs int64, nonce string, body []byte) *http.Request {
		fullURL := ts.URL + path
		if rawQuery != "" {
			fullURL += "?" + rawQuery
		}
		req, _ := http.NewRequest(method, fullURL, bytes.NewReader(body))
		tsStr := strconv.FormatInt(tsMs, 10)
		sig := protocol.ComputeHTTPRequestSignature(key, method, path, nodeID, tsStr, nonce, body)
		req.Header.Set(hub.HeaderNodeID, nodeID)
		req.Header.Set(hub.HeaderTimestamp, tsStr)
		req.Header.Set(hub.HeaderNonce, nonce)
		req.Header.Set(hub.HeaderSignature, sig)
		return req
	}

	// 1. Non-empty query string MUST be rejected even with a valid signature over r.URL.Path.
	t.Run("rejects unsigned query parameters on /poll and /report", func(t *testing.T) {
		nonce1, _ := protocol.GenerateNonceHex()
		req1 := buildSignedReq(http.MethodGet, "/api/v1/agent/poll", "evil=1", getNow().UnixMilli(), nonce1, nil)
		resp1, err := ts.Client().Do(req1)
		if err != nil {
			t.Fatalf("GET /poll?evil=1: %v", err)
		}
		var errBody struct {
			ErrorCode protocol.ErrorCode `json:"error_code"`
		}
		_ = json.NewDecoder(resp1.Body).Decode(&errBody)
		resp1.Body.Close()
		if resp1.StatusCode != http.StatusBadRequest || errBody.ErrorCode != protocol.ErrCodeInvalidMessage {
			t.Fatalf("GET /poll?evil=1 got status=%d code=%q, want 400 ERR_INVALID_MESSAGE", resp1.StatusCode, errBody.ErrorCode)
		}

		hbEnv, _ := protocol.NewEnvelope("hb-q", protocol.TypeHeartbeat, getNow().UnixMilli(), protocol.HeartbeatPayload{})
		hbRaw, _ := protocol.MarshalEnvelope(hbEnv)
		nonce2, _ := protocol.GenerateNonceHex()
		req2 := buildSignedReq(http.MethodPost, "/api/v1/agent/report", "foo=bar", getNow().UnixMilli(), nonce2, hbRaw)
		resp2, err := ts.Client().Do(req2)
		if err != nil {
			t.Fatalf("POST /report?foo=bar: %v", err)
		}
		resp2.Body.Close()
		if resp2.StatusCode != http.StatusBadRequest {
			t.Fatalf("POST /report?foo=bar status = %d, want 400", resp2.StatusCode)
		}
	})

	// 2. Clock skew > ±5m MUST be rejected with 401 ERR_CLOCK_SKEW.
	t.Run("rejects clock skew beyond 5m", func(t *testing.T) {
		for _, delta := range []time.Duration{5*time.Minute + 1*time.Second, -(5*time.Minute + 1*time.Second)} {
			nonce, _ := protocol.GenerateNonceHex()
			req := buildSignedReq(http.MethodGet, "/api/v1/agent/poll", "", getNow().Add(delta).UnixMilli(), nonce, nil)
			resp, err := ts.Client().Do(req)
			if err != nil {
				t.Fatalf("do skewed poll: %v", err)
			}
			var errBody struct {
				ErrorCode protocol.ErrorCode `json:"error_code"`
			}
			_ = json.NewDecoder(resp.Body).Decode(&errBody)
			resp.Body.Close()
			if resp.StatusCode != http.StatusUnauthorized || errBody.ErrorCode != protocol.ErrCodeClockSkew {
				t.Fatalf("delta=%v got status=%d code=%q, want 401 ERR_CLOCK_SKEW", delta, resp.StatusCode, errBody.ErrorCode)
			}
		}
	})

	// 3. Replaying an identical valid signed request (POST /report and GET /poll) MUST be blocked with 401 ERR_REPLAY_DETECTED.
	t.Run("blocks replayed nonce within replay window and verifies 204 X-APIS-Server-Proof", func(t *testing.T) {
		hbEnv, _ := protocol.NewEnvelope("hb-replay", protocol.TypeHeartbeat, getNow().UnixMilli(), protocol.HeartbeatPayload{CPUPct: 5})
		hbRaw, _ := protocol.MarshalEnvelope(hbEnv)
		nonce, _ := protocol.GenerateNonceHex()
		tsMs := getNow().UnixMilli()
		tsStr := strconv.FormatInt(tsMs, 10)

		// First request succeeds with valid X-APIS-Server-Proof.
		req1 := buildSignedReq(http.MethodPost, "/api/v1/agent/report", "", tsMs, nonce, hbRaw)
		resp1, err := ts.Client().Do(req1)
		if err != nil {
			t.Fatalf("first report: %v", err)
		}
		resp1Body, _ := io.ReadAll(resp1.Body)
		resp1.Body.Close()
		if resp1.StatusCode != http.StatusOK {
			t.Fatalf("first report status = %d, want 200", resp1.StatusCode)
		}
		if !protocol.VerifyHTTPResponseProof(key, http.MethodPost, "/api/v1/agent/report", nodeID, tsStr, nonce, http.StatusOK, resp1Body, resp1.Header.Get(hub.HeaderServerProof)) {
			t.Fatal("first report returned invalid X-APIS-Server-Proof")
		}

		// Exact replay of same nonce -> 401 ERR_REPLAY_DETECTED.
		reqReplay := buildSignedReq(http.MethodPost, "/api/v1/agent/report", "", tsMs, nonce, hbRaw)
		respReplay, err := ts.Client().Do(reqReplay)
		if err != nil {
			t.Fatalf("replayed report: %v", err)
		}
		var errBody struct {
			ErrorCode protocol.ErrorCode `json:"error_code"`
		}
		_ = json.NewDecoder(respReplay.Body).Decode(&errBody)
		respReplay.Body.Close()
		if respReplay.StatusCode != http.StatusUnauthorized || errBody.ErrorCode != protocol.ErrCodeReplayDetected {
			t.Fatalf("replayed report got status=%d code=%q, want 401 ERR_REPLAY_DETECTED", respReplay.StatusCode, errBody.ErrorCode)
		}

		// Verify 204 No Content on GET /poll also carries valid X-APIS-Server-Proof and blocks replay.
		pollNonce, _ := protocol.GenerateNonceHex()
		pollReq1 := buildSignedReq(http.MethodGet, "/api/v1/agent/poll", "", tsMs, pollNonce, nil)
		pollResp1, err := ts.Client().Do(pollReq1)
		if err != nil {
			t.Fatalf("first poll: %v", err)
		}
		pollResp1.Body.Close()
		if pollResp1.StatusCode != http.StatusNoContent {
			t.Fatalf("first idle poll status = %d, want 204", pollResp1.StatusCode)
		}
		if !protocol.VerifyHTTPResponseProof(key, http.MethodGet, "/api/v1/agent/poll", nodeID, tsStr, pollNonce, http.StatusNoContent, nil, pollResp1.Header.Get(hub.HeaderServerProof)) {
			t.Fatal("204 idle poll returned invalid or missing X-APIS-Server-Proof")
		}

		pollReplay := buildSignedReq(http.MethodGet, "/api/v1/agent/poll", "", tsMs, pollNonce, nil)
		pollRespReplay, err := ts.Client().Do(pollReplay)
		if err != nil {
			t.Fatalf("replayed poll: %v", err)
		}
		var pollErrBody struct {
			ErrorCode protocol.ErrorCode `json:"error_code"`
		}
		_ = json.NewDecoder(pollRespReplay.Body).Decode(&pollErrBody)
		pollRespReplay.Body.Close()
		if pollRespReplay.StatusCode != http.StatusUnauthorized || pollErrBody.ErrorCode != protocol.ErrCodeReplayDetected {
			t.Fatalf("replayed poll got status=%d code=%q, want 401 ERR_REPLAY_DETECTED", pollRespReplay.StatusCode, pollErrBody.ErrorCode)
		}

		// Advance clock past replay window (11m) -> sweeper cleans expired entries and fresh request succeeds.
		advanceNow(11 * time.Minute)
		time.Sleep(80 * time.Millisecond)
		freshNonce, _ := protocol.GenerateNonceHex()
		freshReq := buildSignedReq(http.MethodPost, "/api/v1/agent/report", "", getNow().UnixMilli(), freshNonce, hbRaw)
		freshResp, err := ts.Client().Do(freshReq)
		if err != nil {
			t.Fatalf("fresh report after sweep: %v", err)
		}
		freshResp.Body.Close()
		if freshResp.StatusCode != http.StatusOK {
			t.Fatalf("fresh report after sweep status = %d, want 200", freshResp.StatusCode)
		}
	})

	t.Run("invalid HMAC does not exhaust MaxReplayEntries cache", TestHubSecurity_InvalidHMACDoesNotExhaustReplayCache)
}

func TestHubSecurity_InvalidHMACDoesNotExhaustReplayCache(t *testing.T) {
	st := openTestStore(t)
	const (
		nodeID = "lp-replay-cap-01"
		secret = "sec-lp-replay-cap-01"
	)
	seedNode(t, st, nodeID, secret, protocol.ConnectModeDirect, "", "")

	fixedNow := time.UnixMilli(1764118297000).UTC()
	_, ts := startTestHubServer(t, st, hub.Config{
		LongPollTimeout:   50 * time.Millisecond,
		AuthClockSkew:     5 * time.Minute,
		NonceReplayWindow: 10 * time.Minute,
		MaxReplayEntries:  2,
		SweepInterval:     1 * time.Hour,
		Now:               func() time.Time { return fixedNow },
	})

	key, err := protocol.DeriveAuthKey(secret)
	if err != nil {
		t.Fatalf("DeriveAuthKey: %v", err)
	}
	wrongKey, err := protocol.DeriveAuthKey("wrong-attacker-secret")
	if err != nil {
		t.Fatalf("DeriveAuthKey(wrong): %v", err)
	}

	hbEnv, _ := protocol.NewEnvelope("hb-cap", protocol.TypeHeartbeat, fixedNow.UnixMilli(), protocol.HeartbeatPayload{CPUPct: 12})
	hbRaw, _ := protocol.MarshalEnvelope(hbEnv)
	tsStr := strconv.FormatInt(fixedNow.UnixMilli(), 10)

	sendSigned := func(method, path string, signKey [32]byte, nonce string, body []byte) (*http.Response, []byte) {
		t.Helper()
		req, err := http.NewRequest(method, ts.URL+path, bytes.NewReader(body))
		if err != nil {
			t.Fatalf("new request %s %s: %v", method, path, err)
		}
		sig := protocol.ComputeHTTPRequestSignature(signKey, method, path, nodeID, tsStr, nonce, body)
		req.Header.Set(hub.HeaderNodeID, nodeID)
		req.Header.Set(hub.HeaderTimestamp, tsStr)
		req.Header.Set(hub.HeaderNonce, nonce)
		req.Header.Set(hub.HeaderSignature, sig)
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("do %s %s: %v", method, path, err)
		}
		respBody, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp, respBody
	}

	// 1) Flood 5 consecutive requests with invalid HMAC (exceeding MaxReplayEntries=2).
	//    Verify HMAC happens BEFORE replayCache insertion, so none of these consume cache capacity.
	for i := 0; i < 5; i++ {
		nonce, _ := protocol.GenerateNonceHex()
		method := http.MethodPost
		path := "/api/v1/agent/report"
		body := hbRaw
		if i%2 == 1 {
			method = http.MethodGet
			path = "/api/v1/agent/poll"
			body = nil
		}
		resp, respBody := sendSigned(method, path, wrongKey, nonce, body)
		var errBody struct {
			ErrorCode protocol.ErrorCode `json:"error_code"`
		}
		_ = json.Unmarshal(respBody, &errBody)
		if resp.StatusCode != http.StatusUnauthorized || errBody.ErrorCode != protocol.ErrCodeAuthFailed {
			t.Fatalf("invalid HMAC request #%d (%s %s): got status=%d code=%q, want 401 ERR_AUTH_FAILED",
				i+1, method, path, resp.StatusCode, errBody.ErrorCode)
		}
	}

	// 2) Immediately following the 5 forged requests, legitimate signed requests MUST succeed.
	validNonce1, _ := protocol.GenerateNonceHex()
	resp1, body1 := sendSigned(http.MethodPost, "/api/v1/agent/report", key, validNonce1, hbRaw)
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("valid POST /report after 5 invalid HMACs: status=%d body=%q, want 200", resp1.StatusCode, string(body1))
	}
	if !protocol.VerifyHTTPResponseProof(key, http.MethodPost, "/api/v1/agent/report", nodeID, tsStr, validNonce1, http.StatusOK, body1, resp1.Header.Get(hub.HeaderServerProof)) {
		t.Fatal("valid POST /report returned invalid X-APIS-Server-Proof")
	}

	validNonce2, _ := protocol.GenerateNonceHex()
	resp2, _ := sendSigned(http.MethodGet, "/api/v1/agent/poll", key, validNonce2, nil)
	if resp2.StatusCode != http.StatusNoContent {
		t.Fatalf("valid GET /poll #2 after 5 invalid HMACs: status=%d, want 204", resp2.StatusCode)
	}
	if !protocol.VerifyHTTPResponseProof(key, http.MethodGet, "/api/v1/agent/poll", nodeID, tsStr, validNonce2, http.StatusNoContent, nil, resp2.Header.Get(hub.HeaderServerProof)) {
		t.Fatal("valid GET /poll #2 returned invalid X-APIS-Server-Proof")
	}

	// 3) Confirm MaxReplayEntries=2 cap is genuinely active: a 3rd distinct valid request
	//    within the same window must fail closed with 401 ERR_REPLAY_DETECTED.
	validNonce3, _ := protocol.GenerateNonceHex()
	resp3, body3 := sendSigned(http.MethodPost, "/api/v1/agent/report", key, validNonce3, hbRaw)
	var errBody3 struct {
		ErrorCode protocol.ErrorCode `json:"error_code"`
	}
	_ = json.Unmarshal(body3, &errBody3)
	if resp3.StatusCode != http.StatusUnauthorized || errBody3.ErrorCode != protocol.ErrCodeReplayDetected {
		t.Fatalf("3rd valid request with MaxReplayEntries=2: got status=%d code=%q, want 401 ERR_REPLAY_DETECTED",
			resp3.StatusCode, errBody3.ErrorCode)
	}
}
