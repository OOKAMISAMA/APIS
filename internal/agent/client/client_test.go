package client

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/coder/websocket"
)

func mustMarshalEnv(t *testing.T, msgType protocol.MessageType, payload any) []byte {
	t.Helper()
	env, err := protocol.NewEnvelope("test-msg", msgType, time.Now().UnixMilli(), payload)
	if err != nil {
		t.Fatalf("NewEnvelope(%s): %v", msgType, err)
	}
	data, err := protocol.MarshalEnvelope(env)
	if err != nil {
		t.Fatalf("MarshalEnvelope(%s): %v", msgType, err)
	}
	return data
}

func TestDeriveLongPollURLsAndValidation(t *testing.T) {
	tests := []struct {
		name       string
		serverURL  string
		pollOvr    string
		reportOvr  string
		wantPoll   string
		wantReport string
	}{
		{
			name:       "wss standard path",
			serverURL:  "wss://apis.example.com/api/v1/agent/ws",
			wantPoll:   "https://apis.example.com/api/v1/agent/poll",
			wantReport: "https://apis.example.com/api/v1/agent/report",
		},
		{
			name:       "ws local port",
			serverURL:  "ws://127.0.0.1:8080/api/v1/agent/ws",
			wantPoll:   "http://127.0.0.1:8080/api/v1/agent/poll",
			wantReport: "http://127.0.0.1:8080/api/v1/agent/report",
		},
		{
			name:       "explicit overrides",
			serverURL:  "wss://apis.example.com/api/v1/agent/ws",
			pollOvr:    "https://custom.example.com/p",
			reportOvr:  "https://custom.example.com/r",
			wantPoll:   "https://custom.example.com/p",
			wantReport: "https://custom.example.com/r",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, err := New(Config{
				ServerURL:  tc.serverURL,
				PollURL:    tc.pollOvr,
				ReportURL:  tc.reportOvr,
				NodeID:     "node-1",
				NodeSecret: "secret-1",
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			if c.PollURL() != tc.wantPoll {
				t.Fatalf("PollURL = %q, want %q", c.PollURL(), tc.wantPoll)
			}
			if c.ReportURL() != tc.wantReport {
				t.Fatalf("ReportURL = %q, want %q", c.ReportURL(), tc.wantReport)
			}
			if c.TransportMode() != TransportDisconnected {
				t.Fatalf("initial mode = %q, want %q", c.TransportMode(), TransportDisconnected)
			}
		})
	}

	if _, err := New(Config{ServerURL: "ws://127.0.0.1/ws", NodeID: "n", NodeSecret: "s", ProxyURL: "http://127.0.0.1:3128", RelayViaAddr: "127.0.0.1:9443"}); err == nil {
		t.Fatal("expected error when both ProxyURL and RelayViaAddr are set")
	}
	if _, err := New(Config{ServerURL: "ftp://127.0.0.1/ws", NodeID: "n", NodeSecret: "s"}); err == nil {
		t.Fatal("expected error for unsupported ServerURL scheme")
	}
	if _, err := New(Config{ServerURL: "ws://127.0.0.1/ws", NodeID: "n", NodeSecret: "s", ProxyURL: "ftp://127.0.0.1:21"}); err == nil {
		t.Fatal("expected error for unsupported ProxyURL scheme")
	}
}

func TestBackoffProgressionAndJitterBounds(t *testing.T) {
	expected := []time.Duration{
		1 * time.Second,
		2 * time.Second,
		4 * time.Second,
		8 * time.Second,
		16 * time.Second,
		30 * time.Second,
		30 * time.Second,
		30 * time.Second,
	}

	// Deterministic mid-point jitter (0.5 -> factor 1.0).
	bMid := NewBackoff(1*time.Second, 30*time.Second, 0.20, func() float64 { return 0.5 })
	for i, want := range expected {
		if got := bMid.Next(); got != want {
			t.Fatalf("attempt %d: got %v, want %v", i, got, want)
		}
	}
	bMid.Reset()
	if got := bMid.Next(); got != 1*time.Second {
		t.Fatalf("after Reset: got %v, want 1s", got)
	}

	// Lower jitter bound (0.0 -> 0.8x) and upper jitter bound (1.0 -> 1.2x).
	bLow := NewBackoff(1*time.Second, 30*time.Second, 0.20, func() float64 { return 0.0 })
	bHigh := NewBackoff(1*time.Second, 30*time.Second, 0.20, func() float64 { return 1.0 })
	for i, base := range expected {
		wantLow := time.Duration(float64(base) * 0.80)
		wantHigh := time.Duration(float64(base) * 1.20)
		if got := bLow.Next(); got != wantLow {
			t.Fatalf("attempt %d low bound: got %v, want %v", i, got, wantLow)
		}
		if got := bHigh.Next(); got != wantHigh {
			t.Fatalf("attempt %d high bound: got %v, want %v", i, got, wantHigh)
		}
	}

	// Random jitter stays strictly within ±20% across many samples.
	bRand := NewBackoff(1*time.Second, 30*time.Second, 0.20, nil)
	for sample := 0; sample < 200; sample++ {
		bRand.Reset()
		for _, base := range expected {
			got := bRand.Next()
			minAllowed := time.Duration(float64(base) * 0.80)
			maxAllowed := time.Duration(float64(base) * 1.20)
			if got < minAllowed || got > maxAllowed {
				t.Fatalf("random backoff %v out of ±20%% bounds [%v, %v] for base %v", got, minAllowed, maxAllowed, base)
			}
		}
	}
}

func TestWSSConnectAuthHeartbeatAndExec(t *testing.T) {
	var (
		authReceived      atomic.Int32
		heartbeatReceived atomic.Int32
		streamReceived    = make(chan protocol.ExecStreamPayload, 10)
		doneReceived      = make(chan protocol.ExecDonePayload, 2)
		execReqHandled    = make(chan protocol.ExecReqPayload, 2)
		execCancelHandled = make(chan protocol.ExecCancelPayload, 2)
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		ctx := r.Context()

		// 1. Read AUTH_REQ
		_, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		env, err := protocol.UnmarshalEnvelope(data)
		if err != nil || env.Type != protocol.TypeAuthReq {
			t.Errorf("expected AUTH_REQ, got env=%v err=%v", env, err)
			return
		}
		var authReq protocol.AuthReqPayload
		if err := env.DecodePayload(&authReq); err != nil {
			t.Errorf("decode AUTH_REQ: %v", err)
			return
		}
		if authReq.NodeID != "node-alpha" || authReq.NodeSecret != "sec-alpha" || authReq.ConnectMode != protocol.ConnectModeDirect {
			t.Errorf("unexpected AUTH_REQ: %+v", authReq)
			return
		}
		authReceived.Add(1)

		// Send AUTH_ACK
		ackBytes := mustMarshalEnv(t, protocol.TypeAuthAck, protocol.AuthAckPayload{
			OK:                   true,
			HeartbeatIntervalSec: 15,
			ServerTime:           time.Now().UnixMilli(),
		})
		if err := conn.Write(ctx, websocket.MessageText, ackBytes); err != nil {
			return
		}

		// Send EXEC_REQ and EXEC_CANCEL from server
		reqBytes := mustMarshalEnv(t, protocol.TypeExecReq, protocol.ExecReqPayload{
			TaskID:  "task-1",
			Command: "uname -a",
		})
		_ = conn.Write(ctx, websocket.MessageText, reqBytes)

		cancelBytes := mustMarshalEnv(t, protocol.TypeExecCancel, protocol.ExecCancelPayload{
			TaskID: "task-2",
		})
		_ = conn.Write(ctx, websocket.MessageText, cancelBytes)

		// Read client frames
		for {
			_, frame, err := conn.Read(ctx)
			if err != nil {
				return
			}
			inEnv, err := protocol.UnmarshalEnvelope(frame)
			if err != nil {
				continue
			}
			switch inEnv.Type {
			case protocol.TypeHeartbeat:
				var hb protocol.HeartbeatPayload
				if err := inEnv.DecodePayload(&hb); err == nil {
					if hb.CPUPct == 42.5 && len(hb.RunningTasks) == 1 && hb.RunningTasks[0] == "task-1" {
						heartbeatReceived.Add(1)
					}
				}
				hbAck := mustMarshalEnv(t, protocol.TypeHeartbeatAck, protocol.HeartbeatAckPayload{
					ServerTime: time.Now().UnixMilli(),
				})
				_ = conn.Write(ctx, websocket.MessageText, hbAck)

			case protocol.TypeExecStream:
				var st protocol.ExecStreamPayload
				if err := inEnv.DecodePayload(&st); err == nil {
					streamReceived <- st
				}

			case protocol.TypeExecDone:
				var dn protocol.ExecDonePayload
				if err := inEnv.DecodePayload(&dn); err == nil {
					doneReceived <- dn
				}
			}
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/v1/agent/ws"

	var modesMu sync.Mutex
	var modes []TransportMode
	connectedCh := make(chan struct{}, 1)
	execFinishedCh := make(chan struct{}, 1)

	var c *Client
	var err error
	c, err = New(Config{
		ServerURL:                 wsURL,
		NodeID:                    "node-alpha",
		NodeSecret:                "sec-alpha",
		AgentVersion:              "1.0.0",
		OSInfo:                    "linux",
		Arch:                      "amd64",
		HeartbeatIntervalOverride: 40 * time.Millisecond,
		MetricsProvider: func(ctx context.Context) Metrics {
			return Metrics{CPUPct: 42.5, MemPct: 55.0, DiskPct: 20.0, Load1m: 0.75, UptimeSec: 120}
		},
		RunningTasksProvider: func(ctx context.Context) []string {
			return []string{"task-1"}
		},
		OnExecReq: func(ctx context.Context, req protocol.ExecReqPayload) {
			defer func() {
				select {
				case execFinishedCh <- struct{}{}:
				default:
				}
			}()
			execReqHandled <- req
			if err := c.SendExecStream(ctx, protocol.ExecStreamPayload{
				TaskID: req.TaskID,
				Seq:    1,
				Stream: protocol.StreamStdout,
				Chunk:  "Linux node-alpha\n",
			}); err != nil {
				t.Errorf("SendExecStream: %v", err)
			}
			if err := c.SendExecDone(ctx, protocol.ExecDonePayload{
				TaskID:     req.TaskID,
				ExitCode:   0,
				Status:     protocol.ExecStatusCompleted,
				DurationMS: 12,
			}); err != nil {
				t.Errorf("SendExecDone: %v", err)
			}
		},
		OnExecCancel: func(ctx context.Context, cancel protocol.ExecCancelPayload) {
			execCancelHandled <- cancel
		},
		OnModeChange: func(mode TransportMode) {
			modesMu.Lock()
			modes = append(modes, mode)
			modesMu.Unlock()
			if mode == TransportWSS {
				select {
				case connectedCh <- struct{}{}:
				default:
				}
			}
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	runErrCh := make(chan error, 1)
	go func() {
		runErrCh <- c.Run(ctx)
	}()

	select {
	case <-connectedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for WSS connect")
	}

	if c.TransportMode() != TransportWSS {
		t.Fatalf("TransportMode = %q, want %q", c.TransportMode(), TransportWSS)
	}

	select {
	case req := <-execReqHandled:
		if req.TaskID != "task-1" || req.Command != "uname -a" {
			t.Fatalf("unexpected EXEC_REQ: %+v", req)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for EXEC_REQ")
	}

	select {
	case can := <-execCancelHandled:
		if can.TaskID != "task-2" {
			t.Fatalf("unexpected EXEC_CANCEL: %+v", can)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for EXEC_CANCEL")
	}

	select {
	case st := <-streamReceived:
		if st.TaskID != "task-1" || st.Chunk != "Linux node-alpha\n" {
			t.Fatalf("unexpected EXEC_STREAM: %+v", st)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for EXEC_STREAM")
	}

	select {
	case dn := <-doneReceived:
		if dn.TaskID != "task-1" || dn.Status != protocol.ExecStatusCompleted {
			t.Fatalf("unexpected EXEC_DONE: %+v", dn)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for EXEC_DONE")
	}

	// Wait for at least 2 heartbeats.
	deadline := time.Now().Add(2 * time.Second)
	for heartbeatReceived.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}
	if heartbeatReceived.Load() < 2 {
		t.Fatalf("expected >= 2 heartbeats, got %d", heartbeatReceived.Load())
	}

	select {
	case <-execFinishedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for OnExecReq goroutine to finish")
	}

	cancel()
	select {
	case err := <-runErrCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run returned %v, want context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not exit on context cancel")
	}

	if c.TransportMode() != TransportDisconnected {
		t.Fatalf("final TransportMode = %q, want %q", c.TransportMode(), TransportDisconnected)
	}
	if authReceived.Load() != 1 {
		t.Fatalf("authReceived = %d, want 1", authReceived.Load())
	}
}

func TestWSSRevokedStopsImmediately(t *testing.T) {
	var dialCount atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dialCount.Add(1)
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		ctx := r.Context()
		_, _, err = conn.Read(ctx)
		if err != nil {
			return
		}
		ack := mustMarshalEnv(t, protocol.TypeAuthAck, protocol.AuthAckPayload{
			OK:        false,
			ErrorCode: protocol.ErrCodeRevoked,
			Error:     "credentials revoked",
		})
		_ = conn.Write(ctx, websocket.MessageText, ack)
		_ = conn.Close(websocket.StatusPolicyViolation, string(protocol.ErrCodeRevoked))
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/v1/agent/ws"
	c, err := New(Config{
		ServerURL:   wsURL,
		NodeID:      "node-revoked",
		NodeSecret:  "sec-revoked",
		BackoffBase: 10 * time.Millisecond,
		BackoffMax:  20 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	err = c.Run(ctx)
	if !errors.Is(err, protocol.ErrRevoked) {
		t.Fatalf("Run returned %v, want protocol.ErrRevoked", err)
	}
	if dialCount.Load() != 1 {
		t.Fatalf("dialCount = %d, want 1 (must stop reconnecting immediately on ERR_REVOKED)", dialCount.Load())
	}
}

func TestHalfOpenTCPDetectionTriggersReconnect(t *testing.T) {
	var connCount atomic.Int32
	reconnectedCh := make(chan struct{}, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := connCount.Add(1)
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		ctx := r.Context()

		if _, _, err := conn.Read(ctx); err != nil {
			return
		}
		ack := mustMarshalEnv(t, protocol.TypeAuthAck, protocol.AuthAckPayload{
			OK:         true,
			ServerTime: time.Now().UnixMilli(),
		})
		if err := conn.Write(ctx, websocket.MessageText, ack); err != nil {
			return
		}

		if n >= 2 {
			select {
			case reconnectedCh <- struct{}{}:
			default:
			}
		}

		for {
			_, data, err := conn.Read(ctx)
			if err != nil {
				return
			}
			env, err := protocol.UnmarshalEnvelope(data)
			if err != nil {
				continue
			}
			if env.Type == protocol.TypeHeartbeat {
				if n == 1 {
					// Simulate half-open connection: intentionally drop all HEARTBEAT_ACKs.
					continue
				}
				hbAck := mustMarshalEnv(t, protocol.TypeHeartbeatAck, protocol.HeartbeatAckPayload{
					ServerTime: time.Now().UnixMilli(),
				})
				_ = conn.Write(ctx, websocket.MessageText, hbAck)
			}
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/v1/agent/ws"
	c, err := New(Config{
		ServerURL:                 wsURL,
		NodeID:                    "node-halfopen",
		NodeSecret:                "sec-halfopen",
		HeartbeatIntervalOverride: 40 * time.Millisecond,
		MaxMissedHeartbeatAcks:    2,
		BackoffBase:               20 * time.Millisecond,
		BackoffMax:                50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	doneCh := make(chan error, 1)
	go func() {
		doneCh <- c.Run(ctx)
	}()

	select {
	case <-reconnectedCh:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for reconnect after half-open detection (connCount=%d)", connCount.Load())
	}

	cancel()
	<-doneCh
}

func TestWSSFallbackToHTTPSLongPolling(t *testing.T) {
	var (
		wsAttempts      atomic.Int32
		lpAuthCount     atomic.Int32
		lpPollCount     atomic.Int32
		lpHBCount       atomic.Int32
		streamCh        = make(chan protocol.ExecStreamPayload, 4)
		doneCh          = make(chan protocol.ExecDonePayload, 4)
		execHandledCh   = make(chan protocol.ExecReqPayload, 4)
		cancelHandledCh = make(chan protocol.ExecCancelPayload, 4)
		longPollModeCh  = make(chan struct{}, 1)
	)

	mux := http.NewServeMux()

	// Reject all WSS upgrade attempts (simulating a strict firewall stripping Upgrade).
	mux.HandleFunc("/api/v1/agent/ws", func(w http.ResponseWriter, r *http.Request) {
		wsAttempts.Add(1)
		http.Error(w, "upgrade blocked by firewall", http.StatusBadGateway)
	})

	checkHeaders := func(w http.ResponseWriter, r *http.Request) bool {
		if r.Header.Get(HeaderNodeID) != "node-lp" || r.Header.Get(HeaderNodeSecret) != "sec-lp" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error_code":"ERR_AUTH_FAILED","error":"bad headers"}`))
			return false
		}
		return true
	}

	mux.HandleFunc("/api/v1/agent/report", func(w http.ResponseWriter, r *http.Request) {
		if !checkHeaders(w, r) {
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		env, err := protocol.UnmarshalEnvelope(body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		switch env.Type {
		case protocol.TypeAuthReq:
			lpAuthCount.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(mustMarshalEnv(t, protocol.TypeAuthAck, protocol.AuthAckPayload{
				OK:                   true,
				HeartbeatIntervalSec: 15,
				ServerTime:           time.Now().UnixMilli(),
			}))

		case protocol.TypeHeartbeat:
			lpHBCount.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(mustMarshalEnv(t, protocol.TypeHeartbeatAck, protocol.HeartbeatAckPayload{
				ServerTime: time.Now().UnixMilli(),
			}))

		case protocol.TypeExecStream:
			var st protocol.ExecStreamPayload
			if err := env.DecodePayload(&st); err == nil {
				streamCh <- st
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))

		case protocol.TypeExecDone:
			var dn protocol.ExecDonePayload
			if err := env.DecodePayload(&dn); err == nil {
				doneCh <- dn
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	})

	mux.HandleFunc("/api/v1/agent/poll", func(w http.ResponseWriter, r *http.Request) {
		if !checkHeaders(w, r) {
			return
		}
		n := lpPollCount.Add(1)
		switch n {
		case 1:
			// Simulate idle timeout -> 204 No Content -> client immediately re-polls.
			w.WriteHeader(http.StatusNoContent)
		case 2:
			reqEnv, _ := protocol.NewEnvelope("m1", protocol.TypeExecReq, time.Now().UnixMilli(), protocol.ExecReqPayload{
				TaskID:  "lp-task-1",
				Command: "uptime",
			})
			cancelEnv, _ := protocol.NewEnvelope("m2", protocol.TypeExecCancel, time.Now().UnixMilli(), protocol.ExecCancelPayload{
				TaskID: "lp-task-cancel",
			})
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"messages": []*protocol.Envelope{reqEnv, cancelEnv},
			})
		default:
			// Hold briefly until request cancelled.
			select {
			case <-r.Context().Done():
			case <-time.After(100 * time.Millisecond):
				w.WriteHeader(http.StatusNoContent)
			}
		}
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/v1/agent/ws"

	execFinishedCh := make(chan struct{}, 1)
	var c *Client
	var err error
	c, err = New(Config{
		ServerURL:                 wsURL,
		NodeID:                    "node-lp",
		NodeSecret:                "sec-lp",
		WSSFallbackFailureCount:   3,
		BackoffBase:               10 * time.Millisecond,
		BackoffMax:                20 * time.Millisecond,
		HeartbeatIntervalOverride: 40 * time.Millisecond,
		OnModeChange: func(mode TransportMode) {
			if mode == TransportLongPoll {
				select {
				case longPollModeCh <- struct{}{}:
				default:
				}
			}
		},
		OnExecReq: func(ctx context.Context, req protocol.ExecReqPayload) {
			defer func() {
				select {
				case execFinishedCh <- struct{}{}:
				default:
				}
			}()
			execHandledCh <- req
			if err := c.SendExecStream(ctx, protocol.ExecStreamPayload{
				TaskID: req.TaskID,
				Seq:    1,
				Stream: protocol.StreamStdout,
				Chunk:  "up 42 days\n",
			}); err != nil {
				t.Errorf("long-poll SendExecStream: %v", err)
			}
			if err := c.SendExecDone(ctx, protocol.ExecDonePayload{
				TaskID:     req.TaskID,
				ExitCode:   0,
				Status:     protocol.ExecStatusCompleted,
				DurationMS: 5,
			}); err != nil {
				t.Errorf("long-poll SendExecDone: %v", err)
			}
		},
		OnExecCancel: func(ctx context.Context, cancel protocol.ExecCancelPayload) {
			cancelHandledCh <- cancel
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	runErrCh := make(chan error, 1)
	go func() {
		runErrCh <- c.Run(ctx)
	}()

	select {
	case <-longPollModeCh:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for long-poll fallback (wsAttempts=%d)", wsAttempts.Load())
	}

	if wsAttempts.Load() != 3 {
		t.Fatalf("wsAttempts = %d, want 3 before fallback", wsAttempts.Load())
	}
	if c.TransportMode() != TransportLongPoll {
		t.Fatalf("TransportMode = %q, want %q", c.TransportMode(), TransportLongPoll)
	}

	select {
	case req := <-execHandledCh:
		if req.TaskID != "lp-task-1" {
			t.Fatalf("unexpected EXEC_REQ: %+v", req)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for long-poll EXEC_REQ")
	}

	select {
	case can := <-cancelHandledCh:
		if can.TaskID != "lp-task-cancel" {
			t.Fatalf("unexpected EXEC_CANCEL: %+v", can)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for long-poll EXEC_CANCEL")
	}

	select {
	case st := <-streamCh:
		if st.TaskID != "lp-task-1" || st.Chunk != "up 42 days\n" {
			t.Fatalf("unexpected long-poll EXEC_STREAM: %+v", st)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for long-poll EXEC_STREAM")
	}

	select {
	case dn := <-doneCh:
		if dn.TaskID != "lp-task-1" || dn.Status != protocol.ExecStatusCompleted {
			t.Fatalf("unexpected long-poll EXEC_DONE: %+v", dn)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for long-poll EXEC_DONE")
	}

	deadline := time.Now().Add(2 * time.Second)
	for lpHBCount.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}
	if lpHBCount.Load() < 2 {
		t.Fatalf("expected >= 2 long-poll heartbeats, got %d", lpHBCount.Load())
	}

	select {
	case <-execFinishedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for long-poll OnExecReq goroutine to finish")
	}

	cancel()
	if err := <-runErrCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("Run returned %v, want context.Canceled", err)
	}
}

func TestLongPollRevokedStopsImmediately(t *testing.T) {
	var pollCalls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/agent/ws", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "no ws", http.StatusBadGateway)
	})
	mux.HandleFunc("/api/v1/agent/report", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		env, _ := protocol.UnmarshalEnvelope(body)
		if env != nil && env.Type == protocol.TypeAuthReq {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(mustMarshalEnv(t, protocol.TypeAuthAck, protocol.AuthAckPayload{
				OK:         true,
				ServerTime: time.Now().UnixMilli(),
			}))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(mustMarshalEnv(t, protocol.TypeHeartbeatAck, protocol.HeartbeatAckPayload{}))
	})
	mux.HandleFunc("/api/v1/agent/poll", func(w http.ResponseWriter, r *http.Request) {
		pollCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error_code":"ERR_REVOKED","error":"credentials revoked"}`))
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	c, err := New(Config{
		ServerURL:                 "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/v1/agent/ws",
		NodeID:                    "node-lp-rev",
		NodeSecret:                "sec-lp-rev",
		WSSFallbackFailureCount:   1,
		BackoffBase:               10 * time.Millisecond,
		HeartbeatIntervalOverride: 1 * time.Second,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	err = c.Run(ctx)
	if !errors.Is(err, protocol.ErrRevoked) {
		t.Fatalf("Run returned %v, want protocol.ErrRevoked", err)
	}
	if pollCalls.Load() != 1 {
		t.Fatalf("pollCalls = %d, want 1", pollCalls.Load())
	}
}

func TestHTTPProxyDialerWiring(t *testing.T) {
	var targetAuthed atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		ctx := r.Context()
		_, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		env, err := protocol.UnmarshalEnvelope(data)
		if err != nil || env.Type != protocol.TypeAuthReq {
			return
		}
		var req protocol.AuthReqPayload
		if err := env.DecodePayload(&req); err == nil && req.ConnectMode == protocol.ConnectModeProxy {
			targetAuthed.Add(1)
		}
		_ = conn.Write(ctx, websocket.MessageText, mustMarshalEnv(t, protocol.TypeAuthAck, protocol.AuthAckPayload{
			OK:         true,
			ServerTime: time.Now().UnixMilli(),
		}))
		for {
			_, frame, err := conn.Read(ctx)
			if err != nil {
				return
			}
			inEnv, err := protocol.UnmarshalEnvelope(frame)
			if err == nil && inEnv.Type == protocol.TypeHeartbeat {
				_ = conn.Write(ctx, websocket.MessageText, mustMarshalEnv(t, protocol.TypeHeartbeatAck, protocol.HeartbeatAckPayload{}))
			}
		}
	}))
	defer target.Close()

	// Start a minimal HTTP forward/CONNECT proxy that handles both HTTP upgrade
	// forwarding and CONNECT tunneling.
	var proxyHits atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "hijack unsupported", http.StatusInternalServerError)
			return
		}
		upstreamAddr := r.Host
		upstream, err := net.DialTimeout("tcp", upstreamAddr, 3*time.Second)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		clientConn, bufRW, err := hj.Hijack()
		if err != nil {
			_ = upstream.Close()
			return
		}
		defer clientConn.Close()
		defer upstream.Close()

		if r.Method == http.MethodConnect {
			_, _ = clientConn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
		} else {
			// Forward original HTTP/1.1 Upgrade request to upstream.
			outReq := r.Clone(r.Context())
			outReq.RequestURI = ""
			outReq.URL.Scheme = ""
			outReq.URL.Host = ""
			if err := outReq.Write(upstream); err != nil {
				return
			}
		}

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = io.Copy(upstream, bufRW)
		}()
		go func() {
			defer wg.Done()
			_, _ = io.Copy(clientConn, upstream)
		}()
		wg.Wait()
	}))
	defer proxySrv.Close()

	connectedCh := make(chan struct{}, 1)
	wsURL := "ws" + strings.TrimPrefix(target.URL, "http") + "/api/v1/agent/ws"
	c, err := New(Config{
		ServerURL:                 wsURL,
		NodeID:                    "node-http-proxy",
		NodeSecret:                "sec-proxy",
		ProxyURL:                  proxySrv.URL,
		HeartbeatIntervalOverride: 50 * time.Millisecond,
		OnModeChange: func(mode TransportMode) {
			if mode == TransportWSS {
				select {
				case connectedCh <- struct{}{}:
				default:
				}
			}
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	doneCh := make(chan error, 1)
	go func() { doneCh <- c.Run(ctx) }()

	select {
	case <-connectedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out connecting through HTTP proxy")
	}

	if proxyHits.Load() < 1 {
		t.Fatal("expected HTTP proxy to receive connection")
	}
	if targetAuthed.Load() < 1 {
		t.Fatal("expected target server to receive AUTH_REQ with ConnectModeProxy")
	}

	cancel()
	<-doneCh
}

func TestSOCKS5ProxyDialerWiring(t *testing.T) {
	var targetAuthed atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		ctx := r.Context()
		_, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		env, err := protocol.UnmarshalEnvelope(data)
		if err == nil && env.Type == protocol.TypeAuthReq {
			var req protocol.AuthReqPayload
			if err := env.DecodePayload(&req); err == nil && req.ConnectMode == protocol.ConnectModeProxy {
				targetAuthed.Add(1)
			}
		}
		_ = conn.Write(ctx, websocket.MessageText, mustMarshalEnv(t, protocol.TypeAuthAck, protocol.AuthAckPayload{
			OK:         true,
			ServerTime: time.Now().UnixMilli(),
		}))
		for {
			_, frame, err := conn.Read(ctx)
			if err != nil {
				return
			}
			inEnv, err := protocol.UnmarshalEnvelope(frame)
			if err == nil && inEnv.Type == protocol.TypeHeartbeat {
				_ = conn.Write(ctx, websocket.MessageText, mustMarshalEnv(t, protocol.TypeHeartbeatAck, protocol.HeartbeatAckPayload{}))
			}
		}
	}))
	defer target.Close()

	// Start a minimal RFC 1928 SOCKS5 server (no-auth, CONNECT IPv4/domain).
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen socks5: %v", err)
	}
	defer ln.Close()

	var socksHits atomic.Int32
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			socksHits.Add(1)
			go handleMinimalSOCKS5(conn)
		}
	}()

	for _, scheme := range []string{"socks5", "socks5h"} {
		t.Run(scheme, func(t *testing.T) {
			beforeHits := socksHits.Load()
			connectedCh := make(chan struct{}, 1)
			wsURL := "ws" + strings.TrimPrefix(target.URL, "http") + "/api/v1/agent/ws"

			c, err := New(Config{
				ServerURL:                 wsURL,
				NodeID:                    "node-socks-" + scheme,
				NodeSecret:                "sec-socks",
				ProxyURL:                  scheme + "://" + ln.Addr().String(),
				HeartbeatIntervalOverride: 50 * time.Millisecond,
				OnModeChange: func(mode TransportMode) {
					if mode == TransportWSS {
						select {
						case connectedCh <- struct{}{}:
						default:
						}
					}
				},
			})
			if err != nil {
				t.Fatalf("New(%s): %v", scheme, err)
			}

			ctx, cancel := context.WithCancel(context.Background())
			doneCh := make(chan error, 1)
			go func() { doneCh <- c.Run(ctx) }()

			select {
			case <-connectedCh:
			case <-time.After(3 * time.Second):
				t.Fatalf("timed out connecting through %s proxy", scheme)
			}

			if socksHits.Load() <= beforeHits {
				t.Fatalf("expected %s proxy to handle connection", scheme)
			}
			cancel()
			<-doneCh
		})
	}

	if targetAuthed.Load() < 2 {
		t.Fatalf("targetAuthed = %d, want >= 2", targetAuthed.Load())
	}
}

func handleMinimalSOCKS5(conn net.Conn) {
	defer conn.Close()
	r := bufio.NewReader(conn)

	// Greeting: VER, NMETHODS, METHODS...
	hdr := make([]byte, 2)
	if _, err := io.ReadFull(r, hdr); err != nil || hdr[0] != 0x05 {
		return
	}
	methods := make([]byte, int(hdr[1]))
	if _, err := io.ReadFull(r, methods); err != nil {
		return
	}
	// Choose no-auth (0x00).
	if _, err := conn.Write([]byte{0x05, 0x00}); err != nil {
		return
	}

	// Request: VER, CMD, RSV, ATYP
	reqHdr := make([]byte, 4)
	if _, err := io.ReadFull(r, reqHdr); err != nil || reqHdr[0] != 0x05 || reqHdr[1] != 0x01 {
		return
	}

	var host string
	switch reqHdr[3] {
	case 0x01: // IPv4
		ip := make([]byte, 4)
		if _, err := io.ReadFull(r, ip); err != nil {
			return
		}
		host = net.IP(ip).String()
	case 0x03: // Domain
		lb, err := r.ReadByte()
		if err != nil {
			return
		}
		dom := make([]byte, int(lb))
		if _, err := io.ReadFull(r, dom); err != nil {
			return
		}
		host = string(dom)
	case 0x04: // IPv6
		ip := make([]byte, 16)
		if _, err := io.ReadFull(r, ip); err != nil {
			return
		}
		host = net.IP(ip).String()
	default:
		return
	}

	portBuf := make([]byte, 2)
	if _, err := io.ReadFull(r, portBuf); err != nil {
		return
	}
	port := binary.BigEndian.Uint16(portBuf)

	targetAddr := net.JoinHostPort(host, strconvItoa(int(port)))
	upstream, err := net.DialTimeout("tcp", targetAddr, 3*time.Second)
	if err != nil {
		_, _ = conn.Write([]byte{0x05, 0x05, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
		return
	}
	defer upstream.Close()

	// Reply success.
	if _, err := conn.Write([]byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, 0, 0}); err != nil {
		return
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(upstream, r)
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(conn, upstream)
	}()
	wg.Wait()
}

func strconvItoa(n int) string {
	if n == 0 {
		return "0"
	}
	var digits [12]byte
	i := len(digits)
	for n > 0 {
		i--
		digits[i] = byte('0' + n%10)
		n /= 10
	}
	return string(digits[i:])
}

func TestRelayViaAddrPreservesSNIAndHost(t *testing.T) {
	// Generate a self-signed TLS cert valid ONLY for "apis.relay.test" (not 127.0.0.1).
	const logicalHost = "apis.relay.test"
	cert, pool := generateTestCert(t, logicalHost)

	var (
		gotSNI   string
		gotHost  string
		gotAuth  protocol.AuthReqPayload
		resultMu sync.Mutex
	)

	tlsSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		ctx := r.Context()

		_, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		env, err := protocol.UnmarshalEnvelope(data)
		if err != nil || env.Type != protocol.TypeAuthReq {
			return
		}
		var req protocol.AuthReqPayload
		_ = env.DecodePayload(&req)

		resultMu.Lock()
		if r.TLS != nil {
			gotSNI = r.TLS.ServerName
		}
		gotHost = r.Host
		gotAuth = req
		resultMu.Unlock()

		_ = conn.Write(ctx, websocket.MessageText, mustMarshalEnv(t, protocol.TypeAuthAck, protocol.AuthAckPayload{
			OK:         true,
			ServerTime: time.Now().UnixMilli(),
		}))
		for {
			_, frame, err := conn.Read(ctx)
			if err != nil {
				return
			}
			inEnv, err := protocol.UnmarshalEnvelope(frame)
			if err == nil && inEnv.Type == protocol.TypeHeartbeat {
				_ = conn.Write(ctx, websocket.MessageText, mustMarshalEnv(t, protocol.TypeHeartbeatAck, protocol.HeartbeatAckPayload{}))
			}
		}
	}))
	tlsSrv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	tlsSrv.StartTLS()
	defer tlsSrv.Close()

	targetURL, err := url.Parse(tlsSrv.URL)
	if err != nil {
		t.Fatalf("parse server URL: %v", err)
	}

	// Start a blind L4 TCP relay forwarding exclusively to tlsSrv's address.
	relayLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen relay: %v", err)
	}
	defer relayLn.Close()

	var relayHits atomic.Int32
	go func() {
		for {
			downstream, err := relayLn.Accept()
			if err != nil {
				return
			}
			relayHits.Add(1)
			go func(ds net.Conn) {
				defer ds.Close()
				up, err := net.DialTimeout("tcp", targetURL.Host, 3*time.Second)
				if err != nil {
					return
				}
				defer up.Close()
				var wg sync.WaitGroup
				wg.Add(2)
				go func() { defer wg.Done(); _, _ = io.Copy(up, ds) }()
				go func() { defer wg.Done(); _, _ = io.Copy(ds, up) }()
				wg.Wait()
			}(downstream)
		}
	}()

	connectedCh := make(chan struct{}, 1)
	c, err := New(Config{
		// Logical hostname does not resolve in DNS; RelayViaAddr handles the TCP dial.
		ServerURL:                 "wss://" + logicalHost + ":443/api/v1/agent/ws",
		RelayViaAddr:              relayLn.Addr().String(),
		ViaRelayNodeID:            "node-gw01",
		NodeID:                    "node-db01",
		NodeSecret:                "sec-db01",
		TLSConfig:                 &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
		HeartbeatIntervalOverride: 50 * time.Millisecond,
		OnModeChange: func(mode TransportMode) {
			if mode == TransportWSS {
				select {
				case connectedCh <- struct{}{}:
				default:
				}
			}
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	doneCh := make(chan error, 1)
	go func() { doneCh <- c.Run(ctx) }()

	select {
	case <-connectedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out connecting through L4 TLS blind relay")
	}

	cancel()
	<-doneCh

	if relayHits.Load() < 1 {
		t.Fatal("expected relay listener to forward connection")
	}
	resultMu.Lock()
	defer resultMu.Unlock()
	if gotSNI != logicalHost {
		t.Fatalf("TLS SNI = %q, want %q", gotSNI, logicalHost)
	}
	if !strings.HasPrefix(gotHost, logicalHost) {
		t.Fatalf("HTTP Host = %q, want prefix %q", gotHost, logicalHost)
	}
	if gotAuth.ConnectMode != protocol.ConnectModeRelay {
		t.Fatalf("ConnectMode = %q, want %q", gotAuth.ConnectMode, protocol.ConnectModeRelay)
	}
	if gotAuth.ViaRelayNodeID != "node-gw01" {
		t.Fatalf("ViaRelayNodeID = %q, want %q", gotAuth.ViaRelayNodeID, "node-gw01")
	}
}

func generateTestCert(t *testing.T, dnsName string) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: dnsName},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{dnsName},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("CreateCertificate: %v", err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("ParseCertificate: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(parsed)
	return tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  priv,
		Leaf:        parsed,
	}, pool
}

func TestConcurrentSendsAndDisconnectedError(t *testing.T) {
	c, err := New(Config{
		ServerURL:  "ws://127.0.0.1:1/api/v1/agent/ws",
		NodeID:     "node-disc",
		NodeSecret: "sec-disc",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := c.SendExecStream(context.Background(), protocol.ExecStreamPayload{TaskID: "t1"}); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("SendExecStream when disconnected: got %v, want ErrNotConnected", err)
	}
	if err := c.SendExecDone(context.Background(), protocol.ExecDonePayload{TaskID: "t1"}); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("SendExecDone when disconnected: got %v, want ErrNotConnected", err)
	}

	var receivedStreams atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		ctx := r.Context()
		if _, _, err := conn.Read(ctx); err != nil {
			return
		}
		_ = conn.Write(ctx, websocket.MessageText, mustMarshalEnv(t, protocol.TypeAuthAck, protocol.AuthAckPayload{
			OK:         true,
			ServerTime: time.Now().UnixMilli(),
		}))
		for {
			_, frame, err := conn.Read(ctx)
			if err != nil {
				return
			}
			env, err := protocol.UnmarshalEnvelope(frame)
			if err != nil {
				continue
			}
			switch env.Type {
			case protocol.TypeHeartbeat:
				_ = conn.Write(ctx, websocket.MessageText, mustMarshalEnv(t, protocol.TypeHeartbeatAck, protocol.HeartbeatAckPayload{}))
			case protocol.TypeExecStream:
				receivedStreams.Add(1)
			}
		}
	}))
	defer srv.Close()

	connectedCh := make(chan struct{}, 1)
	c2, err := New(Config{
		ServerURL:                 "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/v1/agent/ws",
		NodeID:                    "node-conc",
		NodeSecret:                "sec-conc",
		HeartbeatIntervalOverride: 50 * time.Millisecond,
		OnModeChange: func(mode TransportMode) {
			if mode == TransportWSS {
				select {
				case connectedCh <- struct{}{}:
				default:
				}
			}
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	doneCh := make(chan error, 1)
	go func() { doneCh <- c2.Run(ctx) }()

	select {
	case <-connectedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for WSS connect")
	}

	const workers = 20
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		seq := int64(i + 1)
		go func() {
			defer wg.Done()
			_ = c2.TransportMode()
			if err := c2.SendExecStream(ctx, protocol.ExecStreamPayload{
				TaskID: "conc-task",
				Seq:    seq,
				Stream: protocol.StreamStdout,
				Chunk:  "line\n",
			}); err != nil {
				t.Errorf("concurrent SendExecStream(%d): %v", seq, err)
			}
		}()
	}
	wg.Wait()

	deadline := time.Now().Add(2 * time.Second)
	for receivedStreams.Load() < workers && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if receivedStreams.Load() != workers {
		t.Fatalf("receivedStreams = %d, want %d", receivedStreams.Load(), workers)
	}

	cancel()
	<-doneCh
}
