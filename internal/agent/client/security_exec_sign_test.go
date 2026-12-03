package client

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/coder/websocket"
)

func TestSecurity_ExecSigning_ConfigValidation(t *testing.T) {
	_, _, pub1 := testEd25519KeyPair(t)
	_, _, pub2 := testEd25519KeyPair(t)
	_, _, pub3 := testEd25519KeyPair(t)

	if _, err := New(Config{
		ServerURL:  "wss://apis.example.com/api/v1/agent/ws",
		NodeID:     "node-no-key",
		NodeSecret: "sec-no-key",
	}); !errors.Is(err, ErrMissingServerPublicKey) {
		t.Fatalf("missing ServerPublicKeys err = %v, want ErrMissingServerPublicKey", err)
	}

	if _, err := New(Config{
		ServerURL:        "wss://apis.example.com/api/v1/agent/ws",
		NodeID:           "node-too-many",
		NodeSecret:       "sec-too-many",
		ServerPublicKeys: []string{pub1, pub2, pub3},
	}); !errors.Is(err, ErrInvalidServerPublicKey) || !errors.Is(err, protocol.ErrTooManyPublicKeys) {
		t.Fatalf("3 ServerPublicKeys err = %v, want ErrInvalidServerPublicKey + protocol.ErrTooManyPublicKeys", err)
	}

	if _, err := New(Config{
		ServerURL:        "wss://apis.example.com/api/v1/agent/ws",
		NodeID:           "node-bad-key",
		NodeSecret:       "sec-bad-key",
		ServerPublicKeys: []string{"not-valid-base64-key"},
	}); !errors.Is(err, ErrInvalidServerPublicKey) || !errors.Is(err, protocol.ErrInvalidPublicKey) {
		t.Fatalf("invalid ServerPublicKeys err = %v, want ErrInvalidServerPublicKey + protocol.ErrInvalidPublicKey", err)
	}
}

// runDualTransportInboundTest executes a controlled inbound envelope delivery
// scenario over BOTH WSS and LongPoll transports, using an injected clock and
// returning the received OnExecReq/OnExecCancel payloads plus captured logs.
func runDualTransportInboundTest(
	t *testing.T,
	transport string,
	nodeID, nodeSecret string,
	pinnedPubKeys []string,
	clock func() time.Time,
	maxReplayEntries int,
	envelopes []*protocol.Envelope,
	wantExecCount int,
	wantCancelCount int,
) (gotReqs []protocol.ExecReqPayload, gotCancels []protocol.ExecCancelPayload, logs string) {
	t.Helper()

	var (
		mu          sync.Mutex
		logBuf      lockedBuffer
		delivered   = make(chan struct{}, 1)
		execDoneCh  = make(chan struct{}, 32)
		cancelCh    = make(chan struct{}, 32)
		pollBatch   atomic.Int32
	)
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	mux := http.NewServeMux()
	if transport == "wss" {
		mux.HandleFunc("/api/v1/agent/ws", func(w http.ResponseWriter, r *http.Request) {
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer conn.CloseNow()
			ctx := r.Context()

			// Custom mutual auth using injected clock so AuthChallenge matches test clock.
			_, frame1, err := conn.Read(ctx)
			if err != nil {
				return
			}
			env1, err := protocol.UnmarshalEnvelope(frame1)
			if err != nil || env1.Type != protocol.TypeAuthHello {
				return
			}
			var hello protocol.AuthHelloPayload
			if err := env1.DecodePayload(&hello); err != nil {
				return
			}
			key, err := protocol.DeriveAuthKey(nodeSecret)
			if err != nil {
				return
			}
			srvNonce, _ := protocol.GenerateNonceHex()
			srvTime := clock().UnixMilli()
			chEnv, _ := protocol.NewEnvelope("ch-1", protocol.TypeAuthChallenge, srvTime, protocol.AuthChallengePayload{
				ServerNonce: srvNonce,
				ServerTime:  srvTime,
				ServerProof: protocol.ComputeServerProof(key, hello.NodeID, hello.ClientNonce, srvNonce, srvTime),
			})
			rawCh, _ := protocol.MarshalEnvelope(chEnv)
			if err := conn.Write(ctx, websocket.MessageText, rawCh); err != nil {
				return
			}
			_, frame2, err := conn.Read(ctx)
			if err != nil {
				return
			}
			env2, err := protocol.UnmarshalEnvelope(frame2)
			if err != nil || env2.Type != protocol.TypeAuthReq {
				return
			}
			var authReq protocol.AuthReqPayload
			if err := env2.DecodePayload(&authReq); err != nil {
				return
			}
			if !protocol.VerifyClientProof(key, hello.NodeID, hello.ClientNonce, srvNonce, srvTime, authReq.ClientProof) {
				return
			}
			ackEnv, _ := protocol.NewEnvelope("ack-1", protocol.TypeAuthAck, srvTime, protocol.AuthAckPayload{
				OK:                   true,
				HeartbeatIntervalSec: 15,
				ServerTime:           srvTime,
				AuthMode:             protocol.AuthModeChallengeV1,
			})
			rawAck, _ := protocol.MarshalEnvelope(ackEnv)
			if err := conn.Write(ctx, websocket.MessageText, rawAck); err != nil {
				return
			}

			for _, env := range envelopes {
				raw, err := protocol.MarshalEnvelope(env)
				if err != nil {
					t.Errorf("MarshalEnvelope: %v", err)
					return
				}
				if err := conn.Write(ctx, websocket.MessageText, raw); err != nil {
					return
				}
			}
			select {
			case delivered <- struct{}{}:
			default:
			}

			for {
				_, frame, err := conn.Read(ctx)
				if err != nil {
					return
				}
				inEnv, err := protocol.UnmarshalEnvelope(frame)
				if err == nil && inEnv.Type == protocol.TypeHeartbeat {
					hbAck, _ := protocol.NewEnvelope("hb-ack", protocol.TypeHeartbeatAck, clock().UnixMilli(), protocol.HeartbeatAckPayload{ServerTime: clock().UnixMilli()})
					rawHB, _ := protocol.MarshalEnvelope(hbAck)
					_ = conn.Write(ctx, websocket.MessageText, rawHB)
				}
			}
		})
	} else {
		// LongPoll transport: reject WSS so Client runs LongPoll directly.
		mux.HandleFunc("/api/v1/agent/ws", func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "wss disabled", http.StatusBadGateway)
		})
		mux.HandleFunc("/api/v1/agent/report", func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			key, tsStr, nonce, ok := verifyMockHTTPRequest(t, r, nodeID, nodeSecret, body)
			if !ok {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			env, _ := protocol.UnmarshalEnvelope(body)
			if env != nil && env.Type == protocol.TypeAuthReq {
				ackEnv, _ := protocol.NewEnvelope("lp-ack", protocol.TypeAuthAck, clock().UnixMilli(), protocol.AuthAckPayload{
					OK:                   true,
					HeartbeatIntervalSec: 15,
					ServerTime:           clock().UnixMilli(),
					AuthMode:             protocol.AuthModeLongPollHMACV1,
				})
				rawAck, _ := protocol.MarshalEnvelope(ackEnv)
				writeSignedMockHTTP(w, r, key, nodeID, tsStr, nonce, http.StatusOK, rawAck)
				return
			}
			hbAck, _ := protocol.NewEnvelope("lp-hb", protocol.TypeHeartbeatAck, clock().UnixMilli(), protocol.HeartbeatAckPayload{ServerTime: clock().UnixMilli()})
			rawHB, _ := protocol.MarshalEnvelope(hbAck)
			writeSignedMockHTTP(w, r, key, nodeID, tsStr, nonce, http.StatusOK, rawHB)
		})
		mux.HandleFunc("/api/v1/agent/poll", func(w http.ResponseWriter, r *http.Request) {
			key, tsStr, nonce, ok := verifyMockHTTPRequest(t, r, nodeID, nodeSecret, nil)
			if !ok {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if pollBatch.Add(1) == 1 {
				respBody, _ := json.Marshal(map[string]any{"messages": envelopes})
				writeSignedMockHTTP(w, r, key, nodeID, tsStr, nonce, http.StatusOK, respBody)
				select {
				case delivered <- struct{}{}:
				default:
				}
				return
			}
			select {
			case <-r.Context().Done():
			case <-time.After(100 * time.Millisecond):
				writeSignedMockHTTP(w, r, key, nodeID, tsStr, nonce, http.StatusNoContent, nil)
			}
		})
	}

	srv := httptest.NewServer(mux)
	defer srv.Close()

	c, err := New(Config{
		ServerURL:                 "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/v1/agent/ws",
		AllowInsecureTransport:    true,
		NodeID:                    nodeID,
		NodeSecret:                nodeSecret,
		ServerPublicKeys:          pinnedPubKeys,
		WSSFallbackFailureCount:   1,
		BackoffBase:               5 * time.Millisecond,
		BackoffMax:                10 * time.Millisecond,
		JitterRand:                func() float64 { return 0.5 },
		HeartbeatIntervalOverride: 500 * time.Millisecond,
		ExecReplayMaxEntries:      maxReplayEntries,
		Now:                       clock,
		Logger:                    logger,
		OnExecReq: func(_ context.Context, req protocol.ExecReqPayload) {
			mu.Lock()
			gotReqs = append(gotReqs, req)
			mu.Unlock()
			execDoneCh <- struct{}{}
		},
		OnExecCancel: func(_ context.Context, cancel protocol.ExecCancelPayload) {
			mu.Lock()
			gotCancels = append(gotCancels, cancel)
			mu.Unlock()
			cancelCh <- struct{}{}
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- c.Run(ctx) }()

	select {
	case <-delivered:
	case <-time.After(3 * time.Second):
		cancel()
		<-runDone
		t.Fatalf("[%s] timed out waiting for server to deliver test envelopes", transport)
	}

	for i := 0; i < wantExecCount; i++ {
		select {
		case <-execDoneCh:
		case <-time.After(3 * time.Second):
			cancel()
			<-runDone
			t.Fatalf("[%s] timed out waiting for OnExecReq #%d (logs:\n%s)", transport, i+1, logBuf.String())
		}
	}
	for i := 0; i < wantCancelCount; i++ {
		select {
		case <-cancelCh:
		case <-time.After(3 * time.Second):
			cancel()
			<-runDone
			t.Fatalf("[%s] timed out waiting for OnExecCancel #%d (logs:\n%s)", transport, i+1, logBuf.String())
		}
	}

	// Give dispatchInbound a short window to finish processing any trailing rejected envelopes.
	time.Sleep(120 * time.Millisecond)

	cancel()
	<-runDone

	mu.Lock()
	defer mu.Unlock()
	return append([]protocol.ExecReqPayload(nil), gotReqs...), append([]protocol.ExecCancelPayload(nil), gotCancels...), logBuf.String()
}

func makeTestEnv(t *testing.T, id string, msgType protocol.MessageType, ts int64, payload any) *protocol.Envelope {
	t.Helper()
	env, err := protocol.NewEnvelope(id, msgType, ts, payload)
	if err != nil {
		t.Fatalf("NewEnvelope(%s): %v", id, err)
	}
	return env
}

func TestSecurity_ExecSigning_NormalAndDualKeyRotation_WSSAndLongPoll(t *testing.T) {
	_, privA, pubAB64 := testEd25519KeyPair(t)
	_, privB, pubBB64 := testEd25519KeyPair(t)
	_, privRogue, _ := testEd25519KeyPair(t)
	fixedNow := time.UnixMilli(1764118297000).UTC()
	clock := func() time.Time { return fixedNow }

	for _, transport := range []string{"wss", "longpoll"} {
		t.Run(transport, func(t *testing.T) {
			const (
				nodeID = "node-rot-01"
				secret = "sec-rot-01"
			)
			// 1. Signed with active key A
			reqA := signTestExecReq(t, privA, nodeID, protocol.ExecReqPayload{
				TaskID:         "task-key-a",
				Command:        "echo from-key-a",
				TimeoutSec:     60,
				MaxOutputBytes: protocol.DefaultMaxOutputBytes,
				Env:            map[string]string{"STAGE": "primary", "A": "1"},
			}, fixedNow.UnixMilli())

			// 2. Signed with rotation key B (no Agent config change!)
			reqB := signTestExecReq(t, privB, nodeID, protocol.ExecReqPayload{
				TaskID:         "task-key-b",
				Command:        "echo from-key-b",
				TimeoutSec:     45,
				MaxOutputBytes: 65536,
				Env:            map[string]string{"STAGE": "rotated", "B": "2"},
			}, fixedNow.UnixMilli())

			cancelB := signTestExecCancel(t, privB, nodeID, protocol.ExecCancelPayload{
				TaskID: "task-key-b",
			}, fixedNow.UnixMilli())

			// 3. Signed with unpinned rogue key C (must be rejected!)
			reqRogue := signTestExecReq(t, privRogue, nodeID, protocol.ExecReqPayload{
				TaskID:         "task-rogue-c",
				Command:        "id",
				TimeoutSec:     60,
				MaxOutputBytes: protocol.DefaultMaxOutputBytes,
			}, fixedNow.UnixMilli())

			cancelRogue := signTestExecCancel(t, privRogue, nodeID, protocol.ExecCancelPayload{
				TaskID: "task-rogue-cancel",
			}, fixedNow.UnixMilli())

			envelopes := []*protocol.Envelope{
				makeTestEnv(t, "m1", protocol.TypeExecReq, fixedNow.UnixMilli(), reqA),
				makeTestEnv(t, "m2", protocol.TypeExecReq, fixedNow.UnixMilli(), reqB),
				makeTestEnv(t, "m3", protocol.TypeExecCancel, fixedNow.UnixMilli(), cancelB),
				makeTestEnv(t, "m4", protocol.TypeExecReq, fixedNow.UnixMilli(), reqRogue),
				makeTestEnv(t, "m5", protocol.TypeExecCancel, fixedNow.UnixMilli(), cancelRogue),
			}

			gotReqs, gotCancels, logs := runDualTransportInboundTest(
				t, transport, nodeID, secret, []string{pubAB64, pubBB64}, clock, 0, envelopes, 2, 1,
			)

			if len(gotReqs) != 2 {
				t.Fatalf("[%s] got %d EXEC_REQs, want 2 (key A + key B only): %+v", transport, len(gotReqs), gotReqs)
			}
			for _, r := range gotReqs {
				if r.TaskID == "task-rogue-c" {
					t.Fatalf("[%s] SECURITY FAILURE: rogue-signed EXEC_REQ was executed!", transport)
				}
			}
			if len(gotCancels) != 1 || gotCancels[0].TaskID != "task-key-b" {
				t.Fatalf("[%s] got EXEC_CANCELs %+v, want only task-key-b", transport, gotCancels)
			}
			if !strings.Contains(logs, "severity=CRITICAL") ||
				!strings.Contains(logs, "exec_req_signature_invalid") ||
				!strings.Contains(logs, "exec_cancel_signature_invalid") {
				t.Fatalf("[%s] expected CRITICAL signature rejection logs, got:\n%s", transport, logs)
			}
		})
	}
}

func TestSecurity_ExecSigning_TamperCommandAndEnvRejected_WSSAndLongPoll(t *testing.T) {
	_, srvPriv, srvPubB64 := testEd25519KeyPair(t)
	fixedNow := time.UnixMilli(1764118297000).UTC()
	clock := func() time.Time { return fixedNow }

	for _, transport := range []string{"wss", "longpoll"} {
		t.Run(transport, func(t *testing.T) {
			const (
				nodeID = "node-tamper-01"
				secret = "sec-tamper-01"
			)

			baseReq := signTestExecReq(t, srvPriv, nodeID, protocol.ExecReqPayload{
				TaskID:         "task-orig",
				Command:        "echo safe",
				TimeoutSec:     60,
				MaxOutputBytes: 1048576,
				Env:            map[string]string{"APP": "apis", "MODE": "ro"},
			}, fixedNow.UnixMilli())

			tamperCmd := baseReq
			tamperCmd.Command = "rm -rf /"

			tamperEnvVal := baseReq
			tamperEnvVal.Env = map[string]string{"APP": "apis", "MODE": "rw"}

			tamperEnvAdd := baseReq
			tamperEnvAdd.Env = map[string]string{"APP": "apis", "MODE": "ro", "LD_PRELOAD": "/tmp/evil.so"}

			tamperEnvDel := baseReq
			tamperEnvDel.Env = map[string]string{"APP": "apis"}

			tamperTimeout := baseReq
			tamperTimeout.TimeoutSec = 300

			tamperMaxOut := baseReq
			tamperMaxOut.MaxOutputBytes = 2048

			unsignedReq := protocol.ExecReqPayload{
				TaskID:         "task-unsigned",
				Command:        "whoami",
				TimeoutSec:     60,
				MaxOutputBytes: 1048576,
				IssuedAt:       fixedNow.UnixMilli(),
			}

			baseCancel := signTestExecCancel(t, srvPriv, nodeID, protocol.ExecCancelPayload{
				TaskID: "task-orig",
			}, fixedNow.UnixMilli())
			tamperCancel := baseCancel
			tamperCancel.TaskID = "task-victim"

			// Append a final valid sentinel command so we know all preceding tampered frames were processed.
			sentinelReq := signTestExecReq(t, srvPriv, nodeID, protocol.ExecReqPayload{
				TaskID:         "task-sentinel-ok",
				Command:        "echo sentinel",
				TimeoutSec:     60,
				MaxOutputBytes: 1048576,
			}, fixedNow.UnixMilli())

			envelopes := []*protocol.Envelope{
				makeTestEnv(t, "t1", protocol.TypeExecReq, fixedNow.UnixMilli(), tamperCmd),
				makeTestEnv(t, "t2", protocol.TypeExecReq, fixedNow.UnixMilli(), tamperEnvVal),
				makeTestEnv(t, "t3", protocol.TypeExecReq, fixedNow.UnixMilli(), tamperEnvAdd),
				makeTestEnv(t, "t4", protocol.TypeExecReq, fixedNow.UnixMilli(), tamperEnvDel),
				makeTestEnv(t, "t5", protocol.TypeExecReq, fixedNow.UnixMilli(), tamperTimeout),
				makeTestEnv(t, "t6", protocol.TypeExecReq, fixedNow.UnixMilli(), tamperMaxOut),
				makeTestEnv(t, "t7", protocol.TypeExecReq, fixedNow.UnixMilli(), unsignedReq),
				makeTestEnv(t, "t8", protocol.TypeExecCancel, fixedNow.UnixMilli(), tamperCancel),
				makeTestEnv(t, "t9", protocol.TypeExecReq, fixedNow.UnixMilli(), sentinelReq),
			}

			gotReqs, gotCancels, logs := runDualTransportInboundTest(
				t, transport, nodeID, secret, []string{srvPubB64}, clock, 0, envelopes, 1, 0,
			)

			if len(gotReqs) != 1 || gotReqs[0].TaskID != "task-sentinel-ok" {
				t.Fatalf("[%s] SECURITY FAILURE: expected only sentinel EXEC_REQ, got %+v", transport, gotReqs)
			}
			if len(gotCancels) != 0 {
				t.Fatalf("[%s] SECURITY FAILURE: tampered EXEC_CANCEL executed: %+v", transport, gotCancels)
			}
			if strings.Count(logs, "exec_req_signature_invalid") < 7 {
				t.Fatalf("[%s] expected >= 7 exec_req_signature_invalid CRITICAL logs, got:\n%s", transport, logs)
			}
			if !strings.Contains(logs, "exec_cancel_signature_invalid") {
				t.Fatalf("[%s] expected exec_cancel_signature_invalid CRITICAL log, got:\n%s", transport, logs)
			}
		})
	}
}

func TestSecurity_ExecSigning_ExpiredAndFutureTimestampRejected_WSSAndLongPoll(t *testing.T) {
	_, srvPriv, srvPubB64 := testEd25519KeyPair(t)
	fixedNow := time.UnixMilli(1764118297000).UTC()
	clock := func() time.Time { return fixedNow }

	for _, transport := range []string{"wss", "longpoll"} {
		t.Run(transport, func(t *testing.T) {
			const (
				nodeID = "node-skew-01"
				secret = "sec-skew-01"
			)

			// Expired past (-121s): validly signed, must be rejected.
			expiredPast := signTestExecReq(t, srvPriv, nodeID, protocol.ExecReqPayload{
				TaskID:         "task-past-121s",
				Command:        "echo stale",
				TimeoutSec:     60,
				MaxOutputBytes: 1048576,
			}, fixedNow.Add(-121*time.Second).UnixMilli())

			// Skewed future (+121s): validly signed, must be rejected.
			skewedFuture := signTestExecReq(t, srvPriv, nodeID, protocol.ExecReqPayload{
				TaskID:         "task-future-121s",
				Command:        "echo future",
				TimeoutSec:     60,
				MaxOutputBytes: 1048576,
			}, fixedNow.Add(121*time.Second).UnixMilli())

			// Expired cancel (-121s): must be rejected.
			expiredCancel := signTestExecCancel(t, srvPriv, nodeID, protocol.ExecCancelPayload{
				TaskID: "task-cancel-stale",
			}, fixedNow.Add(-121*time.Second).UnixMilli())

			// Boundary inside window (-119s and +119s): must be accepted.
			okPastBoundary := signTestExecReq(t, srvPriv, nodeID, protocol.ExecReqPayload{
				TaskID:         "task-past-119s-ok",
				Command:        "echo ok-past",
				TimeoutSec:     60,
				MaxOutputBytes: 1048576,
			}, fixedNow.Add(-119*time.Second).UnixMilli())

			okFutureBoundary := signTestExecReq(t, srvPriv, nodeID, protocol.ExecReqPayload{
				TaskID:         "task-future-119s-ok",
				Command:        "echo ok-future",
				TimeoutSec:     60,
				MaxOutputBytes: 1048576,
			}, fixedNow.Add(119*time.Second).UnixMilli())

			envelopes := []*protocol.Envelope{
				makeTestEnv(t, "e1", protocol.TypeExecReq, fixedNow.UnixMilli(), expiredPast),
				makeTestEnv(t, "e2", protocol.TypeExecReq, fixedNow.UnixMilli(), skewedFuture),
				makeTestEnv(t, "e3", protocol.TypeExecCancel, fixedNow.UnixMilli(), expiredCancel),
				makeTestEnv(t, "e4", protocol.TypeExecReq, fixedNow.UnixMilli(), okPastBoundary),
				makeTestEnv(t, "e5", protocol.TypeExecReq, fixedNow.UnixMilli(), okFutureBoundary),
			}

			gotReqs, gotCancels, logs := runDualTransportInboundTest(
				t, transport, nodeID, secret, []string{srvPubB64}, clock, 0, envelopes, 2, 0,
			)

			if len(gotReqs) != 2 {
				t.Fatalf("[%s] got %d EXEC_REQs, want 2 boundary-valid commands: %+v", transport, len(gotReqs), gotReqs)
			}
			for _, r := range gotReqs {
				if r.TaskID == "task-past-121s" || r.TaskID == "task-future-121s" {
					t.Fatalf("[%s] SECURITY FAILURE: expired/future command %q executed!", transport, r.TaskID)
				}
			}
			if len(gotCancels) != 0 {
				t.Fatalf("[%s] SECURITY FAILURE: expired EXEC_CANCEL executed: %+v", transport, gotCancels)
			}
			if strings.Count(logs, "exec_req_expired_or_skewed") != 2 {
				t.Fatalf("[%s] expected 2 exec_req_expired_or_skewed CRITICAL logs, got:\n%s", transport, logs)
			}
			if !strings.Contains(logs, "exec_cancel_expired_or_skewed") {
				t.Fatalf("[%s] expected exec_cancel_expired_or_skewed CRITICAL log, got:\n%s", transport, logs)
			}
		})
	}
}

func TestSecurity_ExecSigning_ReplayRejectedAndCacheBounded_WSSAndLongPoll(t *testing.T) {
	_, srvPriv, srvPubB64 := testEd25519KeyPair(t)
	_, roguePriv, _ := testEd25519KeyPair(t)
	fixedNow := time.UnixMilli(1764118297000).UTC()
	clock := func() time.Time { return fixedNow }

	for _, transport := range []string{"wss", "longpoll"} {
		t.Run(transport, func(t *testing.T) {
			const (
				nodeID = "node-replay-01"
				secret = "sec-replay-01"
			)

			// 3 forged-signature messages MUST NOT consume our small bounded replay cache (capacity=2)!
			forged1 := signTestExecReq(t, roguePriv, nodeID, protocol.ExecReqPayload{TaskID: "forged-1", Command: "id", TimeoutSec: 60, MaxOutputBytes: 1048576}, fixedNow.UnixMilli())
			forged2 := signTestExecReq(t, roguePriv, nodeID, protocol.ExecReqPayload{TaskID: "forged-2", Command: "id", TimeoutSec: 60, MaxOutputBytes: 1048576}, fixedNow.UnixMilli())
			forged3 := signTestExecReq(t, roguePriv, nodeID, protocol.ExecReqPayload{TaskID: "forged-3", Command: "id", TimeoutSec: 60, MaxOutputBytes: 1048576}, fixedNow.UnixMilli())

			// Valid command delivered twice (exact same task_id + nonce + server_sig).
			validReq := signTestExecReq(t, srvPriv, nodeID, protocol.ExecReqPayload{
				TaskID:         "task-once",
				Command:        "echo once",
				TimeoutSec:     60,
				MaxOutputBytes: 1048576,
			}, fixedNow.UnixMilli())

			// Valid cancel delivered twice.
			validCancel := signTestExecCancel(t, srvPriv, nodeID, protocol.ExecCancelPayload{
				TaskID: "task-once",
			}, fixedNow.UnixMilli())

			envelopes := []*protocol.Envelope{
				makeTestEnv(t, "f1", protocol.TypeExecReq, fixedNow.UnixMilli(), forged1),
				makeTestEnv(t, "f2", protocol.TypeExecReq, fixedNow.UnixMilli(), forged2),
				makeTestEnv(t, "f3", protocol.TypeExecReq, fixedNow.UnixMilli(), forged3),
				makeTestEnv(t, "r1", protocol.TypeExecReq, fixedNow.UnixMilli(), validReq),
				makeTestEnv(t, "r2", protocol.TypeExecReq, fixedNow.UnixMilli(), validReq), // REPLAY!
				makeTestEnv(t, "c1", protocol.TypeExecCancel, fixedNow.UnixMilli(), validCancel),
				makeTestEnv(t, "c2", protocol.TypeExecCancel, fixedNow.UnixMilli(), validCancel), // REPLAY!
			}

			// Bounded capacity=2: holds validReq + validCancel, proving forged frames did NOT pollute cache.
			gotReqs, gotCancels, logs := runDualTransportInboundTest(
				t, transport, nodeID, secret, []string{srvPubB64}, clock, 2, envelopes, 1, 1,
			)

			if len(gotReqs) != 1 || gotReqs[0].TaskID != "task-once" {
				t.Fatalf("[%s] expected exactly 1 execution of task-once (replay must be rejected), got %+v", transport, gotReqs)
			}
			if len(gotCancels) != 1 || gotCancels[0].TaskID != "task-once" {
				t.Fatalf("[%s] expected exactly 1 execution of cancel task-once (replay must be rejected), got %+v", transport, gotCancels)
			}
			if !strings.Contains(logs, "exec_req_replay_detected") || !strings.Contains(logs, "exec_cancel_replay_detected") {
				t.Fatalf("[%s] expected CRITICAL replay rejection logs, got:\n%s", transport, logs)
			}
		})
	}

	// Direct deterministic unit check for execReplayCache injected clock + fail-closed capacity.
	t.Run("bounded_replay_cache_injected_clock_and_fail_closed", func(t *testing.T) {
		now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
		cache := newExecReplayCache(240*time.Second, 2)

		if !cache.CheckAndRecord("t1", "n1", now) {
			t.Fatal("first (t1, n1) must succeed")
		}
		if cache.CheckAndRecord("t1", "N1", now.Add(10*time.Second)) {
			t.Fatal("case-insensitive duplicate (t1, N1) within window must fail")
		}
		if !cache.CheckAndRecord("t2", "n2", now.Add(10*time.Second)) {
			t.Fatal("second (t2, n2) must succeed")
		}
		// Cache is now full (2/2 unexpired): must fail closed!
		if cache.CheckAndRecord("t3", "n3", now.Add(20*time.Second)) {
			t.Fatal("cache at capacity with unexpired entries must fail closed")
		}
		// Advance injected clock past 240s retention -> sweep frees expired entries.
		if !cache.CheckAndRecord("t3", "n3", now.Add(241*time.Second)) {
			t.Fatal("after advancing injected clock past 240s, sweep must allow fresh entry")
		}
	})
}

func TestSecurity_SignedRevocation_ValidExitsAndForgedRejected_WSSAndLongPoll(t *testing.T) {
	_, privA, pubAB64 := testEd25519KeyPair(t)
	_, privB, pubBB64 := testEd25519KeyPair(t)
	_, roguePriv, _ := testEd25519KeyPair(t)
	fixedNow := time.UnixMilli(1764118297000).UTC()
	clock := func() time.Time { return fixedNow }

	waitClientClose := func(ctx context.Context, conn *websocket.Conn) {
		rctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		defer cancel()
		_, _, _ = conn.Read(rctx)
	}

	t.Run("WSS_forged_and_unsigned_revocations_refuse_permanent_exit", func(t *testing.T) {
		cases := []struct {
			name           string
			wantAuditEvent string
			handler        func(t *testing.T, w http.ResponseWriter, r *http.Request)
		}{
			{
				name:           "unsigned_AUTH_ACK_revoked",
				wantAuditEvent: "forged_ws_revocation_rejected",
				handler: func(t *testing.T, w http.ResponseWriter, r *http.Request) {
					conn, err := websocket.Accept(w, r, nil)
					if err != nil {
						return
					}
					defer conn.CloseNow()
					_, _, _ = conn.Read(r.Context())
					ack, _ := protocol.NewEnvelope("rev-1", protocol.TypeAuthAck, fixedNow.UnixMilli(), protocol.AuthAckPayload{
						OK:         false,
						ErrorCode:  protocol.ErrCodeRevoked,
						Error:      "credentials revoked",
						ServerTime: fixedNow.UnixMilli(),
					})
					raw, _ := protocol.MarshalEnvelope(ack)
					_ = conn.Write(r.Context(), websocket.MessageText, raw)
					waitClientClose(r.Context(), conn)
				},
			},
			{
				name:           "wrong_key_signed_AUTH_ACK_revoked",
				wantAuditEvent: "forged_ws_revocation_rejected",
				handler: func(t *testing.T, w http.ResponseWriter, r *http.Request) {
					conn, err := websocket.Accept(w, r, nil)
					if err != nil {
						return
					}
					defer conn.CloseNow()
					_, frame, err := conn.Read(r.Context())
					if err != nil {
						return
					}
					env, _ := protocol.UnmarshalEnvelope(frame)
					var hello protocol.AuthHelloPayload
					_ = env.DecodePayload(&hello)
					badSig, _ := protocol.SignWSRevocation(roguePriv, hello.NodeID, hello.ClientNonce, fixedNow.UnixMilli())
					ack, _ := protocol.NewEnvelope("rev-2", protocol.TypeAuthAck, fixedNow.UnixMilli(), protocol.AuthAckPayload{
						OK:         false,
						ErrorCode:  protocol.ErrCodeRevoked,
						Error:      "credentials revoked",
						ServerTime: fixedNow.UnixMilli(),
						ServerSig:  badSig,
					})
					raw, _ := protocol.MarshalEnvelope(ack)
					_ = conn.Write(r.Context(), websocket.MessageText, raw)
					waitClientClose(r.Context(), conn)
				},
			},
			{
				name:           "replayed_wrong_client_nonce_AUTH_ACK_revoked",
				wantAuditEvent: "forged_ws_revocation_rejected",
				handler: func(t *testing.T, w http.ResponseWriter, r *http.Request) {
					conn, err := websocket.Accept(w, r, nil)
					if err != nil {
						return
					}
					defer conn.CloseNow()
					_, frame, err := conn.Read(r.Context())
					if err != nil {
						return
					}
					env, _ := protocol.UnmarshalEnvelope(frame)
					var hello protocol.AuthHelloPayload
					_ = env.DecodePayload(&hello)
					otherNonce, _ := protocol.GenerateNonceHex()
					replayedSig, _ := protocol.SignWSRevocation(privA, hello.NodeID, otherNonce, fixedNow.UnixMilli())
					ack, _ := protocol.NewEnvelope("rev-3", protocol.TypeAuthAck, fixedNow.UnixMilli(), protocol.AuthAckPayload{
						OK:         false,
						ErrorCode:  protocol.ErrCodeRevoked,
						Error:      "credentials revoked",
						ServerTime: fixedNow.UnixMilli(),
						ServerSig:  replayedSig,
					})
					raw, _ := protocol.MarshalEnvelope(ack)
					_ = conn.Write(r.Context(), websocket.MessageText, raw)
					waitClientClose(r.Context(), conn)
				},
			},
			{
				name:           "unsigned_ws_close_reason_ERR_REVOKED",
				wantAuditEvent: "unsigned_ws_close_revocation_ignored",
				handler: func(t *testing.T, w http.ResponseWriter, r *http.Request) {
					conn, err := websocket.Accept(w, r, nil)
					if err != nil {
						return
					}
					defer conn.CloseNow()
					_, _, _ = conn.Read(r.Context())
					_ = conn.Close(websocket.StatusPolicyViolation, string(protocol.ErrCodeRevoked))
				},
			},
			{
				name:           "unsigned_http_403_ERR_REVOKED_on_wss_upgrade",
				wantAuditEvent: "unsigned_wss_http_revocation_rejected",
				handler: func(t *testing.T, w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusForbidden)
					_, _ = w.Write([]byte(`{"error_code":"ERR_REVOKED","error":"credentials revoked"}`))
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var (
					attempts atomic.Int32
					logBuf   lockedBuffer
				)
				logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					attempts.Add(1)
					tc.handler(t, w, r)
				}))
				defer srv.Close()

				c, err := New(Config{
					ServerURL:               "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/v1/agent/ws",
					AllowInsecureTransport:  true,
					NodeID:                  "node-ws-forged-rev",
					NodeSecret:              "sec-ws-forged-rev",
					ServerPublicKeys:        []string{pubAB64, pubBB64},
					BackoffBase:             5 * time.Millisecond,
					BackoffMax:              10 * time.Millisecond,
					JitterRand:              func() float64 { return 0.5 },
					WSSFallbackFailureCount: 10,
					Now:                     clock,
					Logger:                  logger,
				})
				if err != nil {
					t.Fatalf("New: %v", err)
				}

				ctx, cancel := context.WithCancel(context.Background())
				doneCh := make(chan error, 1)
				go func() { doneCh <- c.Run(ctx) }()

				deadline := time.Now().Add(3 * time.Second)
				for attempts.Load() < 2 && time.Now().Before(deadline) {
					time.Sleep(10 * time.Millisecond)
				}
				cancel()
				runErr := <-doneCh

				if errors.Is(runErr, protocol.ErrRevoked) {
					t.Fatalf("SECURITY FAILURE: forged/unsigned revocation (%s) caused permanent protocol.ErrRevoked exit!", tc.name)
				}
				if attempts.Load() < 2 {
					t.Fatalf("expected agent to keep reconnecting after forged revocation (%s), attempts=%d", tc.name, attempts.Load())
				}
				logs := logBuf.String()
				if !strings.Contains(logs, "severity=CRITICAL") || !strings.Contains(logs, tc.wantAuditEvent) {
					t.Fatalf("expected CRITICAL %q log, got:\n%s", tc.wantAuditEvent, logs)
				}
			})
		}
	})

	t.Run("WSS_valid_signed_revocation_with_rotation_key_exits_permanently", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer conn.CloseNow()
			_, frame, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			env, _ := protocol.UnmarshalEnvelope(frame)
			var hello protocol.AuthHelloPayload
			_ = env.DecodePayload(&hello)
			// Sign revocation using rotated key B (2nd pinned public key).
			sig, err := protocol.SignWSRevocation(privB, hello.NodeID, hello.ClientNonce, fixedNow.UnixMilli())
			if err != nil {
				t.Errorf("SignWSRevocation: %v", err)
				return
			}
			ack, _ := protocol.NewEnvelope("rev-ok", protocol.TypeAuthAck, fixedNow.UnixMilli(), protocol.AuthAckPayload{
				OK:         false,
				ErrorCode:  protocol.ErrCodeRevoked,
				Error:      "credentials revoked",
				ServerTime: fixedNow.UnixMilli(),
				ServerSig:  sig,
			})
			raw, _ := protocol.MarshalEnvelope(ack)
			_ = conn.Write(r.Context(), websocket.MessageText, raw)
			waitClientClose(r.Context(), conn)
		}))
		defer srv.Close()

		c, err := New(Config{
			ServerURL:              "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/v1/agent/ws",
			AllowInsecureTransport: true,
			NodeID:                 "node-ws-valid-rev",
			NodeSecret:             "sec-ws-valid-rev",
			ServerPublicKeys:       []string{pubAB64, pubBB64},
			BackoffBase:            5 * time.Millisecond,
			BackoffMax:             10 * time.Millisecond,
			Now:                    clock,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := c.Run(ctx); !errors.Is(err, protocol.ErrRevoked) {
			t.Fatalf("Run err = %v, want protocol.ErrRevoked", err)
		}
		if attempts.Load() != 1 {
			t.Fatalf("attempts = %d, want 1", attempts.Load())
		}
	})

	t.Run("LongPoll_forged_revocation_refuses_exit_and_valid_signed_revocation_exits", func(t *testing.T) {
		const (
			nodeID = "node-lp-sec-rev"
			secret = "sec-lp-sec-rev"
		)

		// Sub-test 1: Forged / unsigned 403 ERR_REVOKED must NOT trigger permanent exit.
		for _, mode := range []string{"unsigned", "wrong_key", "wrong_nonce"} {
			t.Run("forged_"+mode, func(t *testing.T) {
				var (
					reportHits atomic.Int32
					logBuf     lockedBuffer
				)
				logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

				mux := http.NewServeMux()
				mux.HandleFunc("/api/v1/agent/ws", func(w http.ResponseWriter, r *http.Request) {
					http.Error(w, "no ws", http.StatusBadGateway)
				})
				mux.HandleFunc("/api/v1/agent/report", func(w http.ResponseWriter, r *http.Request) {
					reportHits.Add(1)
					resp := httpErrorBody{
						ErrorCode: protocol.ErrCodeRevoked,
						Error:     "credentials revoked",
					}
					switch mode {
					case "wrong_key":
						resp.ServerSig, _ = protocol.SignHTTPRevocation(roguePriv, r.Method, r.URL.Path, r.Header.Get(HeaderNodeID), r.Header.Get(HeaderTimestamp), r.Header.Get(HeaderNonce))
					case "wrong_nonce":
						otherNonce, _ := protocol.GenerateNonceHex()
						resp.ServerSig, _ = protocol.SignHTTPRevocation(privA, r.Method, r.URL.Path, r.Header.Get(HeaderNodeID), r.Header.Get(HeaderTimestamp), otherNonce)
					}
					raw, _ := json.Marshal(resp)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusForbidden)
					_, _ = w.Write(raw)
				})
				srv := httptest.NewServer(mux)
				defer srv.Close()

				c, err := New(Config{
					ServerURL:               "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/v1/agent/ws",
					AllowInsecureTransport:  true,
					NodeID:                  nodeID,
					NodeSecret:              secret,
					ServerPublicKeys:        []string{pubAB64, pubBB64},
					WSSFallbackFailureCount: 1,
					BackoffBase:             5 * time.Millisecond,
					BackoffMax:              10 * time.Millisecond,
					JitterRand:              func() float64 { return 0.5 },
					Now:                     clock,
					Logger:                  logger,
				})
				if err != nil {
					t.Fatalf("New: %v", err)
				}

				ctx, cancel := context.WithCancel(context.Background())
				doneCh := make(chan error, 1)
				go func() { doneCh <- c.Run(ctx) }()

				deadline := time.Now().Add(3 * time.Second)
				for reportHits.Load() < 2 && time.Now().Before(deadline) {
					time.Sleep(10 * time.Millisecond)
				}
				cancel()
				runErr := <-doneCh

				if errors.Is(runErr, protocol.ErrRevoked) {
					t.Fatalf("SECURITY FAILURE: forged LongPoll revocation (%s) caused permanent exit!", mode)
				}
				if reportHits.Load() < 2 {
					t.Fatalf("expected retries after forged LongPoll revocation (%s), reportHits=%d", mode, reportHits.Load())
				}
				logs := logBuf.String()
				if !strings.Contains(logs, "severity=CRITICAL") || !strings.Contains(logs, "forged_http_revocation_rejected") {
					t.Fatalf("expected CRITICAL forged_http_revocation_rejected log, got:\n%s", logs)
				}
			})
		}

		// Sub-test 2: Valid Ed25519-signed LongPoll 403 ERR_REVOKED (signed with rotation key B) exits immediately.
		t.Run("valid_signed_longpoll_revocation", func(t *testing.T) {
			var reportHits atomic.Int32
			mux := http.NewServeMux()
			mux.HandleFunc("/api/v1/agent/ws", func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, "no ws", http.StatusBadGateway)
			})
			mux.HandleFunc("/api/v1/agent/report", func(w http.ResponseWriter, r *http.Request) {
				reportHits.Add(1)
				sig, err := protocol.SignHTTPRevocation(privB, r.Method, r.URL.Path, r.Header.Get(HeaderNodeID), r.Header.Get(HeaderTimestamp), r.Header.Get(HeaderNonce))
				if err != nil {
					t.Errorf("SignHTTPRevocation: %v", err)
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				raw, _ := json.Marshal(httpErrorBody{
					ErrorCode: protocol.ErrCodeRevoked,
					Error:     "credentials revoked",
					ServerSig: sig,
				})
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write(raw)
			})
			srv := httptest.NewServer(mux)
			defer srv.Close()

			c, err := New(Config{
				ServerURL:               "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/v1/agent/ws",
				AllowInsecureTransport:  true,
				NodeID:                  nodeID,
				NodeSecret:              secret,
				ServerPublicKeys:        []string{pubAB64, pubBB64},
				WSSFallbackFailureCount: 1,
				BackoffBase:             5 * time.Millisecond,
				BackoffMax:              10 * time.Millisecond,
				Now:                     clock,
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if err := c.Run(ctx); !errors.Is(err, protocol.ErrRevoked) {
				t.Fatalf("Run err = %v, want protocol.ErrRevoked", err)
			}
			if reportHits.Load() != 1 {
				t.Fatalf("reportHits = %d, want 1", reportHits.Load())
			}
		})
	})
}

// Compile-time check: ensure ed25519.PublicKey is stdlib type (zero third-party dependency).
var _ ed25519.PublicKey
