package hub_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

func openTestStore(t *testing.T) *store.SQLiteStore {
	t.Helper()
	st, err := store.OpenSQLite(context.Background(), ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func seedNode(t *testing.T, st store.Store, id, secret string, mode protocol.ConnectMode, viaRelay string, relayListen string) {
	t.Helper()
	var via *string
	if viaRelay != "" {
		v := viaRelay
		via = &v
	}
	err := st.Nodes().Create(context.Background(), &store.Node{
		ID:              id,
		Name:            id,
		SecretHash:      store.HashNodeSecret(secret),
		Status:          store.NodeStatusOffline,
		ConnectMode:     mode,
		ViaRelayNodeID:  via,
		RelayListenAddr: relayListen,
	})
	if err != nil {
		t.Fatalf("seed node %q: %v", id, err)
	}
}

func startTestHubServer(t *testing.T, st store.Store, cfg hub.Config) (*hub.Hub, *httptest.Server) {
	t.Helper()
	h, err := hub.New(st, cfg)
	if err != nil {
		t.Fatalf("new hub: %v", err)
	}
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	ts := httptest.NewServer(mux)
	t.Cleanup(func() {
		_ = h.Close()
		ts.Close()
	})
	return h, ts
}

func wsURL(ts *httptest.Server) string {
	return "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/agent/ws"
}

func dialAndAuthWS(t *testing.T, ctx context.Context, url, nodeID, nodeSecret string, meta protocol.AgentMeta) (*websocket.Conn, protocol.AuthAckPayload) {
	t.Helper()
	conn, _, err := websocket.Dial(ctx, url, nil)
	if err != nil {
		t.Fatalf("ws dial: %v", err)
	}
	clientNonce, err := protocol.GenerateNonceHex()
	if err != nil {
		t.Fatalf("generate client nonce: %v", err)
	}
	helloEnv, err := protocol.NewEnvelope("hello-1", protocol.TypeAuthHello, time.Now().UnixMilli(), protocol.AuthHelloPayload{
		NodeID:      nodeID,
		ClientNonce: clientNonce,
		AgentMeta:   meta,
		ProtocolVer: protocol.AuthProtocolV2,
	})
	if err != nil {
		t.Fatalf("new auth hello env: %v", err)
	}
	helloRaw, err := protocol.MarshalEnvelope(helloEnv)
	if err != nil {
		t.Fatalf("marshal auth hello: %v", err)
	}
	if err := conn.Write(ctx, websocket.MessageText, helloRaw); err != nil {
		t.Fatalf("write auth hello: %v", err)
	}

	_, respRaw, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read challenge or early ack: %v", err)
	}
	respEnv, err := protocol.UnmarshalEnvelope(respRaw)
	if err != nil {
		t.Fatalf("unmarshal challenge/ack: %v", err)
	}
	if respEnv.Type == protocol.TypeAuthAck {
		var ack protocol.AuthAckPayload
		if err := respEnv.DecodePayload(&ack); err != nil {
			t.Fatalf("decode early auth ack: %v", err)
		}
		return conn, ack
	}
	if respEnv.Type != protocol.TypeAuthChallenge {
		t.Fatalf("expected AUTH_CHALLENGE or AUTH_ACK, got %s", respEnv.Type)
	}

	var ch protocol.AuthChallengePayload
	if err := respEnv.DecodePayload(&ch); err != nil {
		t.Fatalf("decode auth challenge: %v", err)
	}
	key, err := protocol.DeriveAuthKey(nodeSecret)
	if err != nil {
		t.Fatalf("derive key: %v", err)
	}
	// Note: for wrong-secret negative tests we still compute client_proof with
	// the test's wrong secret so the server rejects AUTH_REQ with ERR_AUTH_FAILED.
	clientProof := protocol.ComputeClientProof(key, nodeID, clientNonce, ch.ServerNonce, ch.ServerTime)
	reqEnv, err := protocol.NewEnvelope("auth-1", protocol.TypeAuthReq, time.Now().UnixMilli(), protocol.AuthReqPayload{
		NodeID:      nodeID,
		ClientProof: clientProof,
	})
	if err != nil {
		t.Fatalf("new auth req env: %v", err)
	}
	reqRaw, err := protocol.MarshalEnvelope(reqEnv)
	if err != nil {
		t.Fatalf("marshal auth req: %v", err)
	}
	if err := conn.Write(ctx, websocket.MessageText, reqRaw); err != nil {
		t.Fatalf("write auth req: %v", err)
	}

	_, ackRaw, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read auth ack: %v", err)
	}
	ackEnv, err := protocol.UnmarshalEnvelope(ackRaw)
	if err != nil {
		t.Fatalf("unmarshal auth ack: %v", err)
	}
	if ackEnv.Type != protocol.TypeAuthAck {
		t.Fatalf("expected AUTH_ACK, got %s", ackEnv.Type)
	}
	var ack protocol.AuthAckPayload
	if err := ackEnv.DecodePayload(&ack); err != nil {
		t.Fatalf("decode auth ack: %v", err)
	}
	// When auth succeeded, assert server_proof was also cryptographically valid.
	if ack.OK && !protocol.VerifyServerProof(key, nodeID, clientNonce, ch.ServerNonce, ch.ServerTime, ch.ServerProof) {
		t.Fatalf("server_proof failed verification on successful handshake")
	}
	return conn, ack
}

func signTestHTTPReq(t *testing.T, req *http.Request, nodeID, secret string, body []byte) (string, string, [protocol.AuthKeyBytes]byte) {
	t.Helper()
	key, err := protocol.DeriveAuthKey(secret)
	if err != nil {
		t.Fatalf("derive key: %v", err)
	}
	nonce, err := protocol.GenerateNonceHex()
	if err != nil {
		t.Fatalf("generate nonce: %v", err)
	}
	tsStr := strconv.FormatInt(time.Now().UnixMilli(), 10)
	sig := protocol.ComputeHTTPRequestSignature(key, req.Method, req.URL.Path, nodeID, tsStr, nonce, body)
	req.Header.Set(hub.HeaderNodeID, nodeID)
	req.Header.Set(hub.HeaderTimestamp, tsStr)
	req.Header.Set(hub.HeaderNonce, nonce)
	req.Header.Set(hub.HeaderSignature, sig)
	return tsStr, nonce, key
}

func sendWSEnvelope(t *testing.T, ctx context.Context, conn *websocket.Conn, msgType protocol.MessageType, payload any) {
	t.Helper()
	env, err := protocol.NewEnvelope("msg-"+string(msgType), msgType, time.Now().UnixMilli(), payload)
	if err != nil {
		t.Fatalf("new envelope %s: %v", msgType, err)
	}
	raw, err := protocol.MarshalEnvelope(env)
	if err != nil {
		t.Fatalf("marshal envelope %s: %v", msgType, err)
	}
	if err := conn.Write(ctx, websocket.MessageText, raw); err != nil {
		t.Fatalf("write %s: %v", msgType, err)
	}
}

func readWSEnvelope(t *testing.T, ctx context.Context, conn *websocket.Conn) *protocol.Envelope {
	t.Helper()
	_, raw, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read ws frame: %v", err)
	}
	env, err := protocol.UnmarshalEnvelope(raw)
	if err != nil {
		t.Fatalf("unmarshal ws frame: %v", err)
	}
	return env
}

func waitForCondition(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", desc)
}

func TestWSS_AuthTimeout_Invalid_Revoked_Superseded(t *testing.T) {
	st := openTestStore(t)
	seedNode(t, st, "node-1", "secret-1", protocol.ConnectModeDirect, "", "")
	seedNode(t, st, "node-revoked", "secret-rev", protocol.ConnectModeDirect, "", "")
	if err := st.Nodes().UpdateSecretHash(context.Background(), "node-revoked", hub.RevokedSecretHash); err != nil {
		t.Fatalf("mark revoked: %v", err)
	}

	ctx := context.Background()

	// 1. Silent connection must be closed on AuthTimeout without activating any session.
	// Use a dedicated Hub with short AuthTimeout so parallel CPU scheduling jitter
	// does not spuriously expire the handshake deadline in cases 2-4 below.
	hTimeout, tsTimeout := startTestHubServer(t, st, hub.Config{
		AuthTimeout:       300 * time.Millisecond,
		HeartbeatInterval: 15 * time.Second,
		OfflineTimeout:    45 * time.Second,
		SweepInterval:     50 * time.Millisecond,
	})
	silentConn, _, err := websocket.Dial(ctx, wsURL(tsTimeout), nil)
	if err != nil {
		t.Fatalf("dial silent: %v", err)
	}
	readCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	_, _, readErr := silentConn.Read(readCtx)
	cancel()
	if readErr == nil || errors.Is(readErr, context.DeadlineExceeded) {
		t.Fatalf("expected silent connection to be closed by server on AuthTimeout, got err=%v", readErr)
	}
	if st1, ok := hTimeout.GetNodeState("node-1"); ok && st1.Status == store.NodeStatusOnline {
		t.Fatalf("silent unauthenticated connection must never activate node-1, got %+v", st1)
	}

	h, ts := startTestHubServer(t, st, hub.Config{
		AuthTimeout:       5 * time.Second,
		HeartbeatInterval: 15 * time.Second,
		OfflineTimeout:    45 * time.Second,
		SweepInterval:     50 * time.Millisecond,
	})

	// 2. Wrong secret receives AUTH_ACK with ERR_AUTH_FAILED and never activates session.
	badConn, badAck := dialAndAuthWS(t, ctx, wsURL(ts), "node-1", "wrong-secret", protocol.AgentMeta{})
	_ = badConn.CloseNow()
	if badAck.OK || badAck.ErrorCode != protocol.ErrCodeAuthFailed {
		t.Fatalf("expected ERR_AUTH_FAILED, got %+v", badAck)
	}
	if stBad, ok := h.GetNodeState("node-1"); ok && stBad.Status == store.NodeStatusOnline {
		t.Fatalf("wrong-secret auth must never activate node-1, got %+v", stBad)
	}

	// 3. Revoked node receives AUTH_ACK with ERR_REVOKED and never activates session.
	revConn, revAck := dialAndAuthWS(t, ctx, wsURL(ts), "node-revoked", "secret-rev", protocol.AgentMeta{})
	_ = revConn.CloseNow()
	if revAck.OK || !revAck.IsRevoked() {
		t.Fatalf("expected ERR_REVOKED, got %+v", revAck)
	}
	if stRev, ok := h.GetNodeState("node-revoked"); ok && stRev.Status == store.NodeStatusOnline {
		t.Fatalf("revoked node auth must never activate node-revoked, got %+v", stRev)
	}

	// 4. Valid auth succeeds, then superseded by a second connection without marking offline.
	conn1, ack1 := dialAndAuthWS(t, ctx, wsURL(ts), "node-1", "secret-1", protocol.AgentMeta{
		OSInfo:      "Debian 12",
		InternalIP:  "10.0.1.1",
		ConnectMode: protocol.ConnectModeDirect,
	})
	if !ack1.OK || ack1.HeartbeatIntervalSec != 15 {
		t.Fatalf("unexpected ack1: %+v", ack1)
	}

	conn2, ack2 := dialAndAuthWS(t, ctx, wsURL(ts), "node-1", "secret-1", protocol.AgentMeta{
		ConnectMode: protocol.ConnectModeDirect,
	})
	defer conn2.CloseNow()
	if !ack2.OK {
		t.Fatalf("unexpected ack2: %+v", ack2)
	}

	// conn1 should be closed by the server (peer close / EOF / WSAECONNRESET are all expected;
	// only client-side DeadlineExceeded indicates the server failed to close conn1).
	rCtx, rCancel := context.WithTimeout(ctx, 3*time.Second)
	_, _, err = conn1.Read(rCtx)
	rCancel()
	if err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected superseded conn1 to be closed by server, got err=%v", err)
	}

	// Give conn1 defer cleanup time to run; node-1 MUST remain online!
	time.Sleep(50 * time.Millisecond)
	state, ok := h.GetNodeState("node-1")
	if !ok || state.Status != store.NodeStatusOnline {
		t.Fatalf("expected node-1 to stay online after supersede, got %+v (ok=%v)", state, ok)
	}
}

func TestHeartbeatTimeoutAndRelayLostLinkage(t *testing.T) {
	st := openTestStore(t)
	seedNode(t, st, "gw-01", "sec-gw", protocol.ConnectModeDirect, "", "10.0.0.5:9443")
	seedNode(t, st, "db-01", "sec-db1", protocol.ConnectModeRelay, "gw-01", "")
	seedNode(t, st, "db-02", "sec-db2", protocol.ConnectModeRelay, "gw-01", "")

	var (
		evMu   sync.Mutex
		events []hub.NodeStatusEvent
	)

	h, ts := startTestHubServer(t, st, hub.Config{
		HeartbeatInterval: 100 * time.Millisecond,
		OfflineTimeout:    800 * time.Millisecond,
		SweepInterval:     40 * time.Millisecond,
		OnNodeStatus: func(ev hub.NodeStatusEvent) {
			evMu.Lock()
			events = append(events, ev)
			evMu.Unlock()
		},
	})

	ctx := context.Background()
	gwConn, gwAck := dialAndAuthWS(t, ctx, wsURL(ts), "gw-01", "sec-gw", protocol.AgentMeta{
		ConnectMode:     protocol.ConnectModeDirect,
		RelayListenAddr: "10.0.0.5:9443",
	})
	defer gwConn.CloseNow()
	if !gwAck.OK {
		t.Fatalf("gw auth failed: %+v", gwAck)
	}

	db1Conn, db1Ack := dialAndAuthWS(t, ctx, wsURL(ts), "db-01", "sec-db1", protocol.AgentMeta{
		ConnectMode:    protocol.ConnectModeRelay,
		ViaRelayNodeID: "gw-01",
	})
	defer db1Conn.CloseNow()
	if !db1Ack.OK {
		t.Fatalf("db1 auth failed: %+v", db1Ack)
	}

	db2Conn, db2Ack := dialAndAuthWS(t, ctx, wsURL(ts), "db-02", "sec-db2", protocol.AgentMeta{
		ConnectMode:    protocol.ConnectModeRelay,
		ViaRelayNodeID: "gw-01",
	})
	defer db2Conn.CloseNow()
	if !db2Ack.OK {
		t.Fatalf("db2 auth failed: %+v", db2Ack)
	}

	// Send one heartbeat on gw-01 and verify HEARTBEAT_ACK.
	sendWSEnvelope(t, ctx, gwConn, protocol.TypeHeartbeat, protocol.HeartbeatPayload{
		CPUPct: 12.5,
		MemPct: 40.0,
	})
	hbAck := readWSEnvelope(t, ctx, gwConn)
	if hbAck.Type != protocol.TypeHeartbeatAck {
		t.Fatalf("expected HEARTBEAT_ACK, got %s", hbAck.Type)
	}

	// Stop sending heartbeats on gw-01 (keep db-01 & db-02 quiet or disconnect db-01 afterwards).
	// Wait for gw-01 to time out -> offline, and db-01/db-02 -> relay_lost.
	waitForCondition(t, 2*time.Second, "gw-01 offline and downstream relay_lost", func() bool {
		gwS, _ := h.GetNodeState("gw-01")
		db1S, _ := h.GetNodeState("db-01")
		db2S, _ := h.GetNodeState("db-02")
		return gwS.Status == store.NodeStatusOffline &&
			db1S.Status == store.NodeStatusRelayLost &&
			db2S.Status == store.NodeStatusRelayLost
	})

	// Race guard test: now close db-01's WSS connection while gw-01 is offline.
	// db-01 MUST remain relay_lost (never overwritten to offline)!
	_ = db1Conn.Close(websocket.StatusNormalClosure, "downstream dropped")
	time.Sleep(80 * time.Millisecond)

	db1State, _ := h.GetNodeState("db-01")
	if db1State.Status != store.NodeStatusRelayLost {
		t.Fatalf("race guard violated: db-01 status became %q, want relay_lost", db1State.Status)
	}

	// Verify SQLite persistence matches Hub memory.
	for _, id := range []string{"db-01", "db-02"} {
		n, err := st.Nodes().GetByID(ctx, id)
		if err != nil {
			t.Fatalf("get %s from db: %v", id, err)
		}
		if n.Status != store.NodeStatusRelayLost {
			t.Fatalf("db status for %s = %q, want relay_lost", id, n.Status)
		}
	}

	// Verify OnNodeStatus emitted relay_lost events.
	evMu.Lock()
	var sawDB1RelayLost, sawDB2RelayLost bool
	for _, ev := range events {
		if ev.NodeID == "db-01" && ev.NewStatus == store.NodeStatusRelayLost {
			sawDB1RelayLost = true
		}
		if ev.NodeID == "db-02" && ev.NewStatus == store.NodeStatusRelayLost {
			sawDB2RelayLost = true
		}
	}
	evMu.Unlock()
	if !sawDB1RelayLost || !sawDB2RelayLost {
		t.Fatalf("missing relay_lost status events: db1=%v db2=%v", sawDB1RelayLost, sawDB2RelayLost)
	}
}

func TestLongPolling_Auth_Report_Poll_Dispatch_And_Revoke(t *testing.T) {
	st := openTestStore(t)
	seedNode(t, st, "lp-01", "sec-lp-01", protocol.ConnectModeDirect, "", "")

	h, ts := startTestHubServer(t, st, hub.Config{
		LongPollTimeout: 200 * time.Millisecond,
		OfflineTimeout:  5 * time.Second,
		SweepInterval:   50 * time.Millisecond,
	})

	client := ts.Client()
	doReport := func(nodeID, secret string, env *protocol.Envelope) *http.Response {
		raw, err := protocol.MarshalEnvelope(env)
		if err != nil {
			t.Fatalf("marshal report env: %v", err)
		}
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/agent/report", bytes.NewReader(raw))
		tsStr, nonce, key := signTestHTTPReq(t, req, nodeID, secret, raw)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("do report: %v", err)
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			respBody, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if !protocol.VerifyHTTPResponseProof(key, req.Method, req.URL.Path, nodeID, tsStr, nonce, resp.StatusCode, respBody, resp.Header.Get(hub.HeaderServerProof)) {
				t.Fatalf("POST /report %d returned invalid or missing %s", resp.StatusCode, hub.HeaderServerProof)
			}
			resp.Body = io.NopCloser(bytes.NewReader(respBody))
		}
		return resp
	}
	doPoll := func(nodeID, secret string) *http.Response {
		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/agent/poll", nil)
		tsStr, nonce, key := signTestHTTPReq(t, req, nodeID, secret, nil)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("do poll: %v", err)
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			respBody, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if !protocol.VerifyHTTPResponseProof(key, req.Method, req.URL.Path, nodeID, tsStr, nonce, resp.StatusCode, respBody, resp.Header.Get(hub.HeaderServerProof)) {
				t.Fatalf("GET /poll %d returned invalid or missing %s", resp.StatusCode, hub.HeaderServerProof)
			}
			resp.Body = io.NopCloser(bytes.NewReader(respBody))
		}
		return resp
	}

	// 1. Invalid credentials -> 401 with ERR_AUTH_FAILED.
	badPoll := doPoll("lp-01", "wrong")
	defer badPoll.Body.Close()
	if badPoll.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", badPoll.StatusCode)
	}
	var errBody struct {
		ErrorCode protocol.ErrorCode `json:"error_code"`
		Error     string             `json:"error"`
	}
	_ = json.NewDecoder(badPoll.Body).Decode(&errBody)
	if errBody.ErrorCode != protocol.ErrCodeAuthFailed {
		t.Fatalf("expected ERR_AUTH_FAILED, got %+v", errBody)
	}

	// 2. AUTH_REQ via signed POST /api/v1/agent/report -> 200 OK + AUTH_ACK envelope + X-APIS-Server-Proof.
	authEnv, _ := protocol.NewEnvelope("m1", protocol.TypeAuthReq, time.Now().UnixMilli(), protocol.AuthReqPayload{
		NodeID: "lp-01",
		AgentMeta: &protocol.AgentMeta{
			ConnectMode: protocol.ConnectModeDirect,
		},
	})
	authResp := doReport("lp-01", "sec-lp-01", authEnv)
	defer authResp.Body.Close()
	if authResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on AUTH_REQ report, got %d", authResp.StatusCode)
	}
	var ackEnv protocol.Envelope
	if err := json.NewDecoder(authResp.Body).Decode(&ackEnv); err != nil {
		t.Fatalf("decode AUTH_ACK: %v", err)
	}
	var ack protocol.AuthAckPayload
	if err := ackEnv.DecodePayload(&ack); err != nil || !ack.OK {
		t.Fatalf("unexpected AUTH_ACK: %+v err=%v", ack, err)
	}

	// 3. HEARTBEAT via POST /api/v1/agent/report -> 200 OK + HEARTBEAT_ACK envelope.
	hbEnv, _ := protocol.NewEnvelope("m2", protocol.TypeHeartbeat, time.Now().UnixMilli(), protocol.HeartbeatPayload{
		CPUPct: 22.2,
	})
	hbResp := doReport("lp-01", "sec-lp-01", hbEnv)
	defer hbResp.Body.Close()
	if hbResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on HEARTBEAT report, got %d", hbResp.StatusCode)
	}
	var hbAckEnv protocol.Envelope
	if err := json.NewDecoder(hbResp.Body).Decode(&hbAckEnv); err != nil || hbAckEnv.Type != protocol.TypeHeartbeatAck {
		t.Fatalf("expected HEARTBEAT_ACK envelope, got %+v err=%v", hbAckEnv, err)
	}

	// 4. Idle poll returns 204 No Content on LongPollTimeout.
	idleResp := doPoll("lp-01", "sec-lp-01")
	idleResp.Body.Close()
	if idleResp.StatusCode != http.StatusNoContent {
		t.Fatalf("expected 204 on idle poll, got %d", idleResp.StatusCode)
	}

	// 5. Start blocking poll, dispatch command, receive EXEC_REQ, report EXEC_STREAM + EXEC_DONE.
	var (
		streamMu sync.Mutex
		chunks   []string
	)
	pollDone := make(chan *http.Response, 1)
	go func() {
		pollDone <- doPoll("lp-01", "sec-lp-01")
	}()
	time.Sleep(30 * time.Millisecond)

	handle, err := h.DispatchCommand(context.Background(), "lp-01", protocol.ExecReqPayload{
		TaskID:  "task-lp-1",
		Command: "uptime",
	}, hub.TaskHandler{
		OnStream: func(s protocol.ExecStreamPayload) {
			streamMu.Lock()
			chunks = append(chunks, s.Chunk)
			streamMu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("dispatch command over long-poll: %v", err)
	}

	pollResp := <-pollDone
	defer pollResp.Body.Close()
	if pollResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on poll with queued message, got %d", pollResp.StatusCode)
	}
	var pollData struct {
		Messages []*protocol.Envelope `json:"messages"`
	}
	if err := json.NewDecoder(pollResp.Body).Decode(&pollData); err != nil {
		t.Fatalf("decode poll messages: %v", err)
	}
	if len(pollData.Messages) != 1 || pollData.Messages[0].Type != protocol.TypeExecReq {
		t.Fatalf("expected 1 EXEC_REQ, got %+v", pollData.Messages)
	}

	// Report EXEC_STREAM & EXEC_DONE.
	streamEnv, _ := protocol.NewEnvelope("m3", protocol.TypeExecStream, time.Now().UnixMilli(), protocol.ExecStreamPayload{
		TaskID: "task-lp-1",
		Seq:    1,
		Stream: protocol.StreamStdout,
		Chunk:  "up 10 days\n",
	})
	sResp := doReport("lp-01", "sec-lp-01", streamEnv)
	sResp.Body.Close()
	if sResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on EXEC_STREAM report, got %d", sResp.StatusCode)
	}

	doneEnv, _ := protocol.NewEnvelope("m4", protocol.TypeExecDone, time.Now().UnixMilli(), protocol.ExecDonePayload{
		TaskID:     "task-lp-1",
		ExitCode:   0,
		Status:     protocol.ExecStatusCompleted,
		DurationMS: 42,
	})
	dResp := doReport("lp-01", "sec-lp-01", doneEnv)
	dResp.Body.Close()
	if dResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on EXEC_DONE report, got %d", dResp.StatusCode)
	}

	res, err := handle.Wait(context.Background())
	if err != nil {
		t.Fatalf("wait handle: %v", err)
	}
	if res.Status != string(protocol.ExecStatusCompleted) || res.ExitCode != 0 {
		t.Fatalf("unexpected task result: %+v", res)
	}
	streamMu.Lock()
	if len(chunks) != 1 || chunks[0] != "up 10 days\n" {
		t.Fatalf("unexpected stream chunks: %v", chunks)
	}
	streamMu.Unlock()

	// 6. Revoke while a poll request is waiting -> immediately returns 403 ERR_REVOKED.
	revokePollDone := make(chan *http.Response, 1)
	go func() {
		revokePollDone <- doPoll("lp-01", "sec-lp-01")
	}()
	time.Sleep(30 * time.Millisecond)

	if err := h.RevokeNode(context.Background(), "lp-01"); err != nil {
		t.Fatalf("revoke lp-01: %v", err)
	}

	revPollResp := <-revokePollDone
	defer revPollResp.Body.Close()
	if revPollResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 immediately on revoke during poll, got %d", revPollResp.StatusCode)
	}
	var revErrBody struct {
		ErrorCode protocol.ErrorCode `json:"error_code"`
	}
	_ = json.NewDecoder(revPollResp.Body).Decode(&revErrBody)
	if revErrBody.ErrorCode != protocol.ErrCodeRevoked {
		t.Fatalf("expected ERR_REVOKED, got %+v", revErrBody)
	}
}

func TestExecDisconnectGracePeriod_ResumeAndConnectionLost(t *testing.T) {
	st := openTestStore(t)
	seedNode(t, st, "exec-1", "sec-1", protocol.ConnectModeDirect, "", "")

	h, ts := startTestHubServer(t, st, hub.Config{
		ExecDisconnectGrace: 800 * time.Millisecond,
		OfflineTimeout:      5 * time.Second,
		SweepInterval:       50 * time.Millisecond,
	})
	ctx := context.Background()

	// Case A: Disconnect mid-command -> reconnect within grace -> HEARTBEAT includes task_id -> finishes EXEC_DONE.
	conn1, ack := dialAndAuthWS(t, ctx, wsURL(ts), "exec-1", "sec-1", protocol.AgentMeta{})
	if !ack.OK {
		t.Fatalf("auth failed")
	}

	handleA, err := h.DispatchCommand(ctx, "exec-1", protocol.ExecReqPayload{
		TaskID:  "task-resume",
		Command: "sleep 1",
	}, hub.TaskHandler{})
	if err != nil {
		t.Fatalf("dispatch task-resume: %v", err)
	}
	envA := readWSEnvelope(t, ctx, conn1)
	if envA.Type != protocol.TypeExecReq {
		t.Fatalf("expected EXEC_REQ, got %s", envA.Type)
	}

	// Drop connection mid-command.
	_ = conn1.CloseNow()
	time.Sleep(60 * time.Millisecond)

	// Reconnect within grace (500ms) and send HEARTBEAT listing "task-resume".
	conn2, ack2 := dialAndAuthWS(t, ctx, wsURL(ts), "exec-1", "sec-1", protocol.AgentMeta{})
	defer conn2.CloseNow()
	if !ack2.OK {
		t.Fatalf("reconnect auth failed")
	}
	sendWSEnvelope(t, ctx, conn2, protocol.TypeHeartbeat, protocol.HeartbeatPayload{
		RunningTasks: []string{"task-resume"},
	})
	_ = readWSEnvelope(t, ctx, conn2) // HEARTBEAT_ACK

	// Sleep past original grace window to prove grace timer was cancelled!
	time.Sleep(900 * time.Millisecond)

	sendWSEnvelope(t, ctx, conn2, protocol.TypeExecDone, protocol.ExecDonePayload{
		TaskID:     "task-resume",
		ExitCode:   0,
		Status:     protocol.ExecStatusCompleted,
		DurationMS: 310,
	})
	resA, err := handleA.Wait(ctx)
	if err != nil {
		t.Fatalf("wait handleA: %v", err)
	}
	if resA.Status != string(protocol.ExecStatusCompleted) {
		t.Fatalf("expected completed after resume, got %+v", resA)
	}

	// Case B: Disconnect mid-command -> reconnect -> HEARTBEAT omits task_id -> immediate CONNECTION_LOST.
	handleB, err := h.DispatchCommand(ctx, "exec-1", protocol.ExecReqPayload{
		TaskID:  "task-omitted",
		Command: "systemctl restart nginx",
	}, hub.TaskHandler{})
	if err != nil {
		t.Fatalf("dispatch task-omitted: %v", err)
	}
	_ = readWSEnvelope(t, ctx, conn2) // EXEC_REQ
	_ = conn2.CloseNow()
	time.Sleep(40 * time.Millisecond)

	conn3, _ := dialAndAuthWS(t, ctx, wsURL(ts), "exec-1", "sec-1", protocol.AgentMeta{})
	defer conn3.CloseNow()
	sendWSEnvelope(t, ctx, conn3, protocol.TypeHeartbeat, protocol.HeartbeatPayload{
		RunningTasks: []string{},
	})
	_ = readWSEnvelope(t, ctx, conn3) // HEARTBEAT_ACK

	resB, err := handleB.Wait(ctx)
	if err != nil {
		t.Fatalf("wait handleB: %v", err)
	}
	if resB.Status != protocol.TaskStatusConnectionLost || resB.ErrorMsg != hub.ConnectionLostWarning {
		t.Fatalf("expected CONNECTION_LOST with warning, got %+v", resB)
	}

	// Case C: Disconnect mid-command and never reconnect -> grace timer expires -> CONNECTION_LOST.
	handleC, err := h.DispatchCommand(ctx, "exec-1", protocol.ExecReqPayload{
		TaskID:  "task-timeout",
		Command: "long-cmd",
	}, hub.TaskHandler{})
	if err != nil {
		t.Fatalf("dispatch task-timeout: %v", err)
	}
	_ = readWSEnvelope(t, ctx, conn3) // EXEC_REQ
	_ = conn3.CloseNow()

	waitCtx, waitCancel := context.WithTimeout(ctx, 2*time.Second)
	defer waitCancel()
	resC, err := handleC.Wait(waitCtx)
	if err != nil {
		t.Fatalf("wait handleC: %v", err)
	}
	if resC.Status != protocol.TaskStatusConnectionLost || resC.ErrorMsg != hub.ConnectionLostWarning {
		t.Fatalf("expected CONNECTION_LOST after grace expiry, got %+v", resC)
	}
}

func TestHub_50ConcurrentVirtualAgents_DispatchAndRelayLost(t *testing.T) {
	st := openTestStore(t)

	const totalAgents = 50
	const relayID = "relay-gw-00"
	const downstreamCount = 10

	// Seed 1 relay node, 10 downstream nodes via relay, and 39 direct nodes = 50 total.
	seedNode(t, st, relayID, "sec-"+relayID, protocol.ConnectModeDirect, "", "10.10.0.1:9443")
	for i := 1; i <= downstreamCount; i++ {
		id := fmt.Sprintf("down-%02d", i)
		seedNode(t, st, id, "sec-"+id, protocol.ConnectModeRelay, relayID, "")
	}
	for i := downstreamCount + 1; i < totalAgents; i++ {
		id := fmt.Sprintf("direct-%02d", i)
		seedNode(t, st, id, "sec-"+id, protocol.ConnectModeDirect, "", "")
	}

	h, ts := startTestHubServer(t, st, hub.Config{
		HeartbeatInterval: 250 * time.Millisecond,
		OfflineTimeout:    3000 * time.Millisecond,
		SweepInterval:     80 * time.Millisecond,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

	type virtualAgent struct {
		id              string
		secret          string
		mode            protocol.ConnectMode
		viaRelay        string
		relayListenAddr string
		conn            *websocket.Conn
		stopHB          chan struct{}
	}

	agents := make([]*virtualAgent, 0, totalAgents)
	agents = append(agents, &virtualAgent{id: relayID, secret: "sec-" + relayID, mode: protocol.ConnectModeDirect, relayListenAddr: "10.10.0.1:9443", stopHB: make(chan struct{})})
	for i := 1; i <= downstreamCount; i++ {
		id := fmt.Sprintf("down-%02d", i)
		agents = append(agents, &virtualAgent{id: id, secret: "sec-" + id, mode: protocol.ConnectModeRelay, viaRelay: relayID, stopHB: make(chan struct{})})
	}
	for i := downstreamCount + 1; i < totalAgents; i++ {
		id := fmt.Sprintf("direct-%02d", i)
		agents = append(agents, &virtualAgent{id: id, secret: "sec-" + id, mode: protocol.ConnectModeDirect, stopHB: make(chan struct{})})
	}

	// Connect all 50 agents concurrently and run their message loops.
	var (
		connectWG sync.WaitGroup
		loopWG    sync.WaitGroup
		loopCtx, loopCancel = context.WithCancel(ctx)
	)
	defer func() {
		loopCancel()
		for _, a := range agents {
			if a.conn != nil {
				_ = a.conn.CloseNow()
			}
		}
		loopWG.Wait()
	}()

	var connMu sync.Mutex
	for _, a := range agents {
		a := a
		connectWG.Add(1)
		go func() {
			defer connectWG.Done()
			c, ack := dialAndAuthWS(t, ctx, wsURL(ts), a.id, a.secret, protocol.AgentMeta{
				ConnectMode:     a.mode,
				ViaRelayNodeID:  a.viaRelay,
				RelayListenAddr: a.relayListenAddr,
			})
			if !ack.OK {
				t.Errorf("agent %s auth failed: %+v", a.id, ack)
				return
			}
			connMu.Lock()
			a.conn = c
			connMu.Unlock()

			// Agent read/echo loop + heartbeat ticker.
			loopWG.Add(1)
			go func() {
				defer loopWG.Done()
				var writeMu sync.Mutex
				writeEnv := func(mt protocol.MessageType, p any) error {
					env, err := protocol.NewEnvelope("m", mt, time.Now().UnixMilli(), p)
					if err != nil {
						return err
					}
					raw, err := protocol.MarshalEnvelope(env)
					if err != nil {
						return err
					}
					writeMu.Lock()
					defer writeMu.Unlock()
					return c.Write(loopCtx, websocket.MessageText, raw)
				}

				hbDone := make(chan struct{})
				go func() {
					defer close(hbDone)
					tk := time.NewTicker(200 * time.Millisecond)
					defer tk.Stop()
					for {
						select {
						case <-loopCtx.Done():
							return
						case <-a.stopHB:
							return
						case <-tk.C:
							if err := writeEnv(protocol.TypeHeartbeat, protocol.HeartbeatPayload{CPUPct: 5.0}); err != nil {
								return
							}
						}
					}
				}()
				defer func() { <-hbDone }()

				for {
					_, raw, err := c.Read(loopCtx)
					if err != nil {
						return
					}
					env, err := protocol.UnmarshalEnvelope(raw)
					if err != nil {
						continue
					}
					if env.Type == protocol.TypeExecReq {
						var req protocol.ExecReqPayload
						if err := env.DecodePayload(&req); err != nil {
							continue
						}
						_ = writeEnv(protocol.TypeExecStream, protocol.ExecStreamPayload{
							TaskID: req.TaskID,
							Seq:    1,
							Stream: protocol.StreamStdout,
							Chunk:  "ok:" + a.id,
						})
						_ = writeEnv(protocol.TypeExecDone, protocol.ExecDonePayload{
							TaskID:     req.TaskID,
							ExitCode:   0,
							Status:     protocol.ExecStatusCompleted,
							DurationMS: 5,
						})
					}
				}
			}()
		}()
	}
	connectWG.Wait()

	// Dispatch commands concurrently to ALL 50 agents at once.
	var (
		dispatchWG sync.WaitGroup
		completed  atomic.Int32
	)
	for _, a := range agents {
		a := a
		dispatchWG.Add(1)
		go func() {
			defer dispatchWG.Done()
			var gotChunk atomic.Bool
			handle, err := h.DispatchCommand(ctx, a.id, protocol.ExecReqPayload{
				TaskID:  "concurrent-" + a.id,
				Command: "echo hello",
			}, hub.TaskHandler{
				OnStream: func(s protocol.ExecStreamPayload) {
					if s.Chunk == "ok:"+a.id {
						gotChunk.Store(true)
					}
				},
			})
			if err != nil {
				t.Errorf("dispatch %s: %v", a.id, err)
				return
			}
			res, err := handle.Wait(ctx)
			if err != nil {
				t.Errorf("wait %s: %v", a.id, err)
				return
			}
			if res.Status != string(protocol.ExecStatusCompleted) || !gotChunk.Load() {
				t.Errorf("agent %s unexpected result=%+v gotChunk=%v", a.id, res, gotChunk.Load())
				return
			}
			completed.Add(1)
		}()
	}
	dispatchWG.Wait()

	if completed.Load() != totalAgents {
		t.Fatalf("expected %d completed concurrent dispatches, got %d", totalAgents, completed.Load())
	}

	// Now stop heartbeats on relay-gw-00 and verify all 10 downstream nodes become relay_lost
	// while direct nodes remain online!
	close(agents[0].stopHB)

	waitForCondition(t, 10*time.Second, "relay offline and 10 downstream relay_lost", func() bool {
		gwS, ok := h.GetNodeState(relayID)
		if !ok || gwS.Status != store.NodeStatusOffline {
			return false
		}
		for i := 1; i <= downstreamCount; i++ {
			id := fmt.Sprintf("down-%02d", i)
			s, ok := h.GetNodeState(id)
			if !ok || s.Status != store.NodeStatusRelayLost {
				return false
			}
		}
		return true
	})

	// Direct nodes should still be online.
	for i := downstreamCount + 1; i < totalAgents; i++ {
		id := fmt.Sprintf("direct-%02d", i)
		s, ok := h.GetNodeState(id)
		if !ok || s.Status != store.NodeStatusOnline {
			t.Fatalf("direct node %s unexpectedly status=%q", id, s.Status)
		}
	}

	// Verify CancelCommand error when node is offline/revoked.
	if err := h.CancelCommand(ctx, relayID, "any-task"); !errors.Is(err, hub.ErrNodeOffline) {
		t.Fatalf("expected ErrNodeOffline for CancelCommand on offline relay, got %v", err)
	}
}

func TestHub_PersistsAgentVersionArchAndCapabilities_WSSAndLongPoll(t *testing.T) {
	st := openTestStore(t)
	seedNode(t, st, "node-wss-meta", "sec-wss-meta", protocol.ConnectModeDirect, "", "")
	seedNode(t, st, "node-lp-meta", "sec-lp-meta", protocol.ConnectModeDirect, "", "")

	_, ts := startTestHubServer(t, st, hub.Config{
		HeartbeatInterval: time.Second,
		OfflineTimeout:    5 * time.Second,
		LongPollTimeout:   200 * time.Millisecond,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1. WSS authentication persists version, commit, os, arch, capabilities, self_update.
	conn, ack := dialAndAuthWS(t, ctx, wsURL(ts), "node-wss-meta", "sec-wss-meta", protocol.AgentMeta{
		AgentVersion: "v1.4.0",
		GitCommit:    "abc1234",
		OS:           "Linux",
		OSInfo:       "Debian GNU/Linux 12",
		Arch:         "AMD64",
		InternalIP:   "10.0.0.10",
		ConnectMode:  protocol.ConnectModeDirect,
		Capabilities: []string{protocol.CapSelfUpdateV1, protocol.CapSelfUpdateV1},
		SelfUpdate: &protocol.SelfUpdateCapability{
			Supported:        true,
			RuntimeMode:      "systemd",
			VerifyReleaseSig: protocol.SelfUpdateVerifyStrict,
		},
	})
	if !ack.OK {
		t.Fatalf("WSS auth failed: %+v", ack)
	}
	_ = conn.Close(websocket.StatusNormalClosure, "done")

	gotWSS, err := st.Nodes().GetByID(ctx, "node-wss-meta")
	if err != nil {
		t.Fatalf("GetByID(node-wss-meta): %v", err)
	}
	if gotWSS.AgentVersion != "1.4.0" || gotWSS.AgentCommit != "abc1234" || gotWSS.OSName != "linux" || gotWSS.Arch != "amd64" {
		t.Fatalf("WSS metadata not persisted properly: %+v", gotWSS)
	}
	if gotWSS.CapabilitiesJSON != `["self_update_v1"]` {
		t.Fatalf("WSS CapabilitiesJSON = %q, want [\"self_update_v1\"]", gotWSS.CapabilitiesJSON)
	}
	if !strings.Contains(gotWSS.SelfUpdateJSON, `"supported":true`) || !strings.Contains(gotWSS.SelfUpdateJSON, `"verify_release_sig":"strict"`) {
		t.Fatalf("WSS SelfUpdateJSON = %q", gotWSS.SelfUpdateJSON)
	}

	// 2. LongPoll authentication persists the exact same fields.
	lpMeta := protocol.AgentMeta{
		AgentVersion: "1.4.0-rc.1",
		GitCommit:    "beef999",
		OS:           "linux",
		OSInfo:       "Ubuntu 24.04",
		Arch:         "arm64",
		InternalIP:   "10.0.0.11",
		ConnectMode:  protocol.ConnectModeDirect,
		Capabilities: []string{protocol.CapSelfUpdateV1},
		SelfUpdate: &protocol.SelfUpdateCapability{
			Supported:        false,
			Reason:           "binary_dir_not_writable",
			RuntimeMode:      "systemd",
			VerifyReleaseSig: protocol.SelfUpdateVerifyServerOnly,
		},
	}
	authEnv, err := protocol.NewEnvelope("lp-auth-meta", protocol.TypeAuthReq, time.Now().UnixMilli(), protocol.AuthReqPayload{
		NodeID:    "node-lp-meta",
		AgentMeta: &lpMeta,
	})
	if err != nil {
		t.Fatalf("new lp auth env: %v", err)
	}
	body, err := protocol.MarshalEnvelope(authEnv)
	if err != nil {
		t.Fatalf("marshal lp auth env: %v", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/api/v1/agent/report", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("new lp request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	tsStr := strconv.FormatInt(time.Now().UnixMilli(), 10)
	nonce, err := protocol.GenerateNonceHex()
	if err != nil {
		t.Fatalf("GenerateNonceHex: %v", err)
	}
	key, err := protocol.DeriveAuthKey("sec-lp-meta")
	if err != nil {
		t.Fatalf("DeriveAuthKey: %v", err)
	}
	sig := protocol.ComputeHTTPRequestSignature(key, http.MethodPost, "/api/v1/agent/report", "node-lp-meta", tsStr, nonce, body)
	req.Header.Set(hub.HeaderNodeID, "node-lp-meta")
	req.Header.Set(hub.HeaderTimestamp, tsStr)
	req.Header.Set(hub.HeaderNonce, nonce)
	req.Header.Set(hub.HeaderSignature, sig)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /api/v1/agent/report: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("LongPoll auth status = %d, want 200", resp.StatusCode)
	}

	gotLP, err := st.Nodes().GetByID(ctx, "node-lp-meta")
	if err != nil {
		t.Fatalf("GetByID(node-lp-meta): %v", err)
	}
	if gotLP.AgentVersion != "1.4.0-rc.1" || gotLP.AgentCommit != "beef999" || gotLP.OSName != "linux" || gotLP.Arch != "arm64" {
		t.Fatalf("LongPoll metadata not persisted properly: %+v", gotLP)
	}
	if !strings.Contains(gotLP.SelfUpdateJSON, `"reason":"binary_dir_not_writable"`) {
		t.Fatalf("LongPoll SelfUpdateJSON = %q", gotLP.SelfUpdateJSON)
	}
}
