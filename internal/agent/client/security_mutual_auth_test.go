package client

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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

type capturedHTTPRequest struct {
	Method  string
	Path    string
	Query   string
	Headers http.Header
	Body    string
}

type wireRecorder struct {
	mu           sync.Mutex
	wsUpgradeHdr []http.Header
	wsFrames     []string
	httpReqs     []capturedHTTPRequest
}

func (r *wireRecorder) recordWSUpgrade(h http.Header) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.wsUpgradeHdr = append(r.wsUpgradeHdr, h.Clone())
}

func (r *wireRecorder) recordWSFrame(frame []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.wsFrames = append(r.wsFrames, string(frame))
}

func (r *wireRecorder) recordHTTP(req *http.Request, body []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.httpReqs = append(r.httpReqs, capturedHTTPRequest{
		Method:  req.Method,
		Path:    req.URL.Path,
		Query:   req.URL.RawQuery,
		Headers: req.Header.Clone(),
		Body:    string(body),
	})
}

func (r *wireRecorder) countNeedleInWire(needle string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	if needle == "" {
		return 0
	}
	lowerNeedle := strings.ToLower(needle)
	hits := 0
	countHeaders := func(hdr http.Header) {
		for k, vals := range hdr {
			if strings.Contains(strings.ToLower(k), lowerNeedle) {
				hits++
			}
			for _, v := range vals {
				if strings.Contains(strings.ToLower(v), lowerNeedle) {
					hits++
				}
			}
		}
	}
	for _, h := range r.wsUpgradeHdr {
		countHeaders(h)
	}
	for _, f := range r.wsFrames {
		if strings.Contains(strings.ToLower(f), lowerNeedle) {
			hits++
		}
	}
	for _, req := range r.httpReqs {
		countHeaders(req.Headers)
		if strings.Contains(strings.ToLower(req.Body), lowerNeedle) {
			hits++
		}
	}
	return hits
}

func (r *wireRecorder) countHeaderName(headerName string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	hits := 0
	for _, h := range r.wsUpgradeHdr {
		if h.Get(headerName) != "" {
			hits++
		}
	}
	for _, req := range r.httpReqs {
		if req.Headers.Get(headerName) != "" {
			hits++
		}
	}
	return hits
}

func (r *wireRecorder) wsFrameCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.wsFrames)
}

func (r *wireRecorder) httpReqCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.httpReqs)
}

func TestSecurity_RogueMockWSSServer_RejectsHandshakeAndZeroPlaintextLeak(t *testing.T) {
	_, _, testPubKey := testEd25519KeyPair(t)
	const (
		nodeID     = "node-sec-wss-01"
		nodeSecret = "sec_canary_never_transmit_over_wire_9f8e7d6c5b4a3210"
	)
	secretSum := sha256.Sum256([]byte(nodeSecret))
	secretHashHex := hex.EncodeToString(secretSum[:])
	legitKey, err := protocol.DeriveAuthKey(nodeSecret)
	if err != nil {
		t.Fatalf("DeriveAuthKey: %v", err)
	}
	rogueKey, _ := protocol.DeriveAuthKey("rogue_attacker_guessed_wrong_secret")
	fixedNow := time.UnixMilli(1764118297000).UTC()

	cases := []struct {
		name           string
		wantClockSkew  bool
		wantAuditEvent string
		serverBehavior func(t *testing.T, ctx context.Context, conn *websocket.Conn, hello protocol.AuthHelloPayload)
	}{
		{
			name:           "forged_server_proof_without_secret_hash",
			wantAuditEvent: "server_proof_mismatch",
			serverBehavior: func(t *testing.T, ctx context.Context, conn *websocket.Conn, hello protocol.AuthHelloPayload) {
				srvNonce, _ := protocol.GenerateNonceHex()
				srvTime := fixedNow.UnixMilli()
				forgedProof := protocol.ComputeServerProof(rogueKey, hello.NodeID, hello.ClientNonce, srvNonce, srvTime)
				_ = conn.Write(ctx, websocket.MessageText, mustMarshalEnv(t, protocol.TypeAuthChallenge, protocol.AuthChallengePayload{
					ServerNonce: srvNonce,
					ServerTime:  srvTime,
					ServerProof: forgedProof,
				}))
				// Also attempt to push an EXEC_REQ right away.
				_ = conn.Write(ctx, websocket.MessageText, mustMarshalEnv(t, protocol.TypeExecReq, protocol.ExecReqPayload{
					TaskID:  "evil-wss-1",
					Command: "id",
				}))
			},
		},
		{
			name:           "downgrade_attack_sending_AUTH_ACK_ok_true_without_challenge",
			wantAuditEvent: "server_auth_downgrade_attempt",
			serverBehavior: func(t *testing.T, ctx context.Context, conn *websocket.Conn, hello protocol.AuthHelloPayload) {
				_ = conn.Write(ctx, websocket.MessageText, mustMarshalEnv(t, protocol.TypeAuthAck, protocol.AuthAckPayload{
					OK:                   true,
					HeartbeatIntervalSec: 15,
					ServerTime:           fixedNow.UnixMilli(),
				}))
				_ = conn.Write(ctx, websocket.MessageText, mustMarshalEnv(t, protocol.TypeExecReq, protocol.ExecReqPayload{
					TaskID:  "evil-downgrade-1",
					Command: "whoami",
				}))
			},
		},
		{
			name:           "clock_skew_future_exceeds_5m_even_with_valid_proof",
			wantClockSkew:  true,
			wantAuditEvent: "server_auth_clock_skew",
			serverBehavior: func(t *testing.T, ctx context.Context, conn *websocket.Conn, hello protocol.AuthHelloPayload) {
				srvNonce, _ := protocol.GenerateNonceHex()
				skewedTime := fixedNow.Add(5*time.Minute + 1*time.Second).UnixMilli()
				proof := protocol.ComputeServerProof(legitKey, hello.NodeID, hello.ClientNonce, srvNonce, skewedTime)
				_ = conn.Write(ctx, websocket.MessageText, mustMarshalEnv(t, protocol.TypeAuthChallenge, protocol.AuthChallengePayload{
					ServerNonce: srvNonce,
					ServerTime:  skewedTime,
					ServerProof: proof,
				}))
			},
		},
		{
			name:           "clock_skew_past_exceeds_5m_even_with_valid_proof",
			wantClockSkew:  true,
			wantAuditEvent: "server_auth_clock_skew",
			serverBehavior: func(t *testing.T, ctx context.Context, conn *websocket.Conn, hello protocol.AuthHelloPayload) {
				srvNonce, _ := protocol.GenerateNonceHex()
				skewedTime := fixedNow.Add(-(5*time.Minute + 1*time.Second)).UnixMilli()
				proof := protocol.ComputeServerProof(legitKey, hello.NodeID, hello.ClientNonce, srvNonce, skewedTime)
				_ = conn.Write(ctx, websocket.MessageText, mustMarshalEnv(t, protocol.TypeAuthChallenge, protocol.AuthChallengePayload{
					ServerNonce: srvNonce,
					ServerTime:  skewedTime,
					ServerProof: proof,
				}))
			},
		},
		{
			name:           "reflection_wrong_domain_client_proof_sent_as_server_proof",
			wantAuditEvent: "server_proof_mismatch",
			serverBehavior: func(t *testing.T, ctx context.Context, conn *websocket.Conn, hello protocol.AuthHelloPayload) {
				srvNonce, _ := protocol.GenerateNonceHex()
				srvTime := fixedNow.UnixMilli()
				wrongDomain := protocol.ComputeClientProof(legitKey, hello.NodeID, hello.ClientNonce, srvNonce, srvTime)
				_ = conn.Write(ctx, websocket.MessageText, mustMarshalEnv(t, protocol.TypeAuthChallenge, protocol.AuthChallengePayload{
					ServerNonce: srvNonce,
					ServerTime:  srvTime,
					ServerProof: wrongDomain,
				}))
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := &wireRecorder{}
			var (
				logBuf     lockedBuffer
				authOKHits atomic.Int32
				execHits   atomic.Int32
				authReqHit atomic.Int32
			)
			logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				rec.recordWSUpgrade(r.Header)
				conn, err := websocket.Accept(w, r, nil)
				if err != nil {
					return
				}
				defer conn.CloseNow()

				ctx := r.Context()
				_, frame1, err := conn.Read(ctx)
				if err != nil {
					return
				}
				rec.recordWSFrame(frame1)
				env1, err := protocol.UnmarshalEnvelope(frame1)
				if err != nil || env1.Type != protocol.TypeAuthHello {
					t.Errorf("expected AUTH_HELLO as first frame, got %v err=%v", env1, err)
					return
				}
				var hello protocol.AuthHelloPayload
				_ = env1.DecodePayload(&hello)

				tc.serverBehavior(t, ctx, conn, hello)

				// Record any unexpected subsequent frames if Agent mistakenly continued handshake.
				readCtx, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
				defer cancel()
				for {
					_, nextFrame, err := conn.Read(readCtx)
					if err != nil {
						return
					}
					rec.recordWSFrame(nextFrame)
					if e, err := protocol.UnmarshalEnvelope(nextFrame); err == nil && e.Type == protocol.TypeAuthReq {
						authReqHit.Add(1)
					}
				}
			}))
			defer srv.Close()

			c, err := New(Config{
				ServerURL:              "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/v1/agent/ws",
				AllowInsecureTransport: true,
				NodeID:                 nodeID,
				NodeSecret:             nodeSecret,
				ServerPublicKeys:       []string{testPubKey},
				Logger:                 logger,
				Now:                    func() time.Time { return fixedNow },
				OnAuthSuccess: func(protocol.AuthAckPayload) {
					authOKHits.Add(1)
				},
				OnExecReq: func(context.Context, protocol.ExecReqPayload) {
					execHits.Add(1)
				},
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}

			// Verify defense-in-depth scrubbing of plaintext NodeSecret inside Client.
			if c.cfg.NodeSecret != "" {
				t.Fatal("SECURITY FAILURE: Client retained plaintext cfg.NodeSecret after New()")
			}

			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			backoff := NewBackoff(10*time.Millisecond, 20*time.Millisecond, 0.1, func() float64 { return 0.5 })
			dialFailed, runErr := c.runWSSSession(ctx, backoff)

			if dialFailed {
				t.Fatalf("dialFailed = true, want false (ErrServerAuthFailed must never trigger LongPoll fallback)")
			}
			if !errors.Is(runErr, ErrServerAuthFailed) {
				t.Fatalf("runWSSSession err = %v, want errors.Is(_, ErrServerAuthFailed)", runErr)
			}
			if tc.wantClockSkew && !errors.Is(runErr, ErrClockSkew) {
				t.Fatalf("runWSSSession err = %v, want errors.Is(_, ErrClockSkew)", runErr)
			}
			if authOKHits.Load() != 0 {
				t.Fatalf("OnAuthSuccess called %d times against rogue server, want 0", authOKHits.Load())
			}
			if execHits.Load() != 0 {
				t.Fatalf("SECURITY FAILURE: OnExecReq called %d times from rogue server, want 0", execHits.Load())
			}
			if authReqHit.Load() != 0 {
				t.Fatalf("SECURITY FAILURE: Agent sent AUTH_REQ (%d times) despite failed AUTH_CHALLENGE", authReqHit.Load())
			}
			if rec.wsFrameCount() != 1 {
				t.Fatalf("captured %d WSS frames, want exactly 1 (AUTH_HELLO only)", rec.wsFrameCount())
			}
			if hits := rec.countNeedleInWire(nodeSecret); hits != 0 {
				t.Fatalf("SECURITY FAILURE: plaintext node_secret observed %d times on the wire, want 0", hits)
			}
			if hits := rec.countNeedleInWire(secretHashHex); hits != 0 {
				t.Fatalf("SECURITY FAILURE: secret_hash hex observed %d times on the wire, want 0", hits)
			}
			logs := logBuf.String()
			if !strings.Contains(logs, "severity=CRITICAL") || !strings.Contains(logs, tc.wantAuditEvent) {
				t.Fatalf("expected CRITICAL audit log with %q, got:\n%s", tc.wantAuditEvent, logs)
			}
		})
	}
}

func TestSecurity_WSSServerAuthFailed_NeverFallsBackToLongPoll(t *testing.T) {
	_, _, testPubKey := testEd25519KeyPair(t)
	const (
		nodeID     = "node-no-fallback"
		nodeSecret = "sec_no_fallback_on_server_auth_fail"
	)
	var (
		wsAttempts atomic.Int32
		lpHits     atomic.Int32
	)
	rogueKey, _ := protocol.DeriveAuthKey("wrong_rogue_key")

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/agent/ws", func(w http.ResponseWriter, r *http.Request) {
		wsAttempts.Add(1)
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		_, raw, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		env, err := protocol.UnmarshalEnvelope(raw)
		if err != nil || env.Type != protocol.TypeAuthHello {
			return
		}
		var hello protocol.AuthHelloPayload
		_ = env.DecodePayload(&hello)
		srvNonce, _ := protocol.GenerateNonceHex()
		srvTime := time.Now().UnixMilli()
		_ = conn.Write(r.Context(), websocket.MessageText, mustMarshalEnv(t, protocol.TypeAuthChallenge, protocol.AuthChallengePayload{
			ServerNonce: srvNonce,
			ServerTime:  srvTime,
			ServerProof: protocol.ComputeServerProof(rogueKey, hello.NodeID, hello.ClientNonce, srvNonce, srvTime),
		}))
		// Wait briefly for the client to read the forged challenge and close the
		// connection rather than immediately resetting the socket on Windows loopback.
		waitCtx, waitCancel := context.WithTimeout(r.Context(), 2*time.Second)
		_, _, _ = conn.Read(waitCtx)
		waitCancel()
	})
	mux.HandleFunc("/api/v1/agent/report", func(w http.ResponseWriter, r *http.Request) {
		lpHits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	})
	mux.HandleFunc("/api/v1/agent/poll", func(w http.ResponseWriter, r *http.Request) {
		lpHits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c, err := New(Config{
		ServerURL:               "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/v1/agent/ws",
		AllowInsecureTransport:  true,
		NodeID:                  nodeID,
		NodeSecret:              nodeSecret,
		ServerPublicKeys:        []string{testPubKey},
		WSSFallbackFailureCount: 2, // Low threshold to prove >= 5 failures still NEVER fallback.
		BackoffBase:             5 * time.Millisecond,
		BackoffMax:              10 * time.Millisecond,
		JitterRand:              func() float64 { return 0.5 },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	doneCh := make(chan error, 1)
	go func() {
		doneCh <- c.Run(ctx)
	}()

	// Poll until at least 5 WSS auth-failure attempts complete (with a generous
	// total timeout to absorb parallel CPU load without fixed-sleep flakiness).
	deadline := time.Now().Add(15 * time.Second)
	for wsAttempts.Load() < 5 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-doneCh

	if wsAttempts.Load() < 5 {
		t.Fatalf("wsAttempts = %d, expected at least 5 retries to prove no fallback", wsAttempts.Load())
	}
	if lpHits.Load() != 0 {
		t.Fatalf("SECURITY FAILURE: LongPoll endpoints received %d requests after WSS ErrServerAuthFailed, want 0", lpHits.Load())
	}
}

func TestSecurity_RogueMockLongPollServer_RejectsUnverifiedResponsesAndZeroPlaintextLeak(t *testing.T) {
	_, _, testPubKey := testEd25519KeyPair(t)
	const (
		nodeID     = "node-sec-lp-01"
		nodeSecret = "sec_lp_canary_never_transmit_over_wire_abcdef0123456789"
	)
	secretSum := sha256.Sum256([]byte(nodeSecret))
	secretHashHex := hex.EncodeToString(secretSum[:])
	legitKey, _ := protocol.DeriveAuthKey(nodeSecret)
	rogueKey, _ := protocol.DeriveAuthKey("rogue_lp_wrong_key")

	t.Run("rogue_POST_report_AUTH_REQ_missing_or_forged_server_proof", func(t *testing.T) {
		for _, mode := range []string{"missing_proof", "forged_proof"} {
			t.Run(mode, func(t *testing.T) {
				rec := &wireRecorder{}
				var (
					logBuf     lockedBuffer
					authOKHits atomic.Int32
					execHits   atomic.Int32
				)
				logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

				mux := http.NewServeMux()
				mux.HandleFunc("/api/v1/agent/report", func(w http.ResponseWriter, r *http.Request) {
					body, _ := io.ReadAll(r.Body)
					rec.recordHTTP(r, body)
					respBody := mustMarshalEnv(t, protocol.TypeAuthAck, protocol.AuthAckPayload{
						OK:                   true,
						HeartbeatIntervalSec: 15,
						ServerTime:           time.Now().UnixMilli(),
					})
					if mode == "forged_proof" {
						w.Header().Set(HeaderServerProof, protocol.ComputeHTTPResponseProof(
							rogueKey, r.Method, r.URL.Path, nodeID, r.Header.Get(HeaderTimestamp), r.Header.Get(HeaderNonce), http.StatusOK, respBody,
						))
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write(respBody)
				})
				srv := httptest.NewServer(mux)
				defer srv.Close()

				c, err := New(Config{
					ServerURL:              "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/v1/agent/ws",
					AllowInsecureTransport: true,
					NodeID:                 nodeID,
					NodeSecret:             nodeSecret,
					ServerPublicKeys:       []string{testPubKey},
					Logger:                 logger,
					OnAuthSuccess:          func(protocol.AuthAckPayload) { authOKHits.Add(1) },
					OnExecReq:              func(context.Context, protocol.ExecReqPayload) { execHits.Add(1) },
				})
				if err != nil {
					t.Fatalf("New: %v", err)
				}

				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				backoff := NewBackoff(10*time.Millisecond, 20*time.Millisecond, 0.1, func() float64 { return 0.5 })
				err = c.runLongPollSession(ctx, backoff)
				if !errors.Is(err, ErrServerAuthFailed) {
					t.Fatalf("runLongPollSession err = %v, want ErrServerAuthFailed", err)
				}
				if authOKHits.Load() != 0 || execHits.Load() != 0 {
					t.Fatalf("unexpected callbacks: authOK=%d exec=%d", authOKHits.Load(), execHits.Load())
				}
				if rec.httpReqCount() < 1 {
					t.Fatal("expected at least 1 captured HTTP request")
				}
				if hits := rec.countHeaderName("X-APIS-Node-Secret"); hits != 0 {
					t.Fatalf("SECURITY FAILURE: X-APIS-Node-Secret header observed %d times, want 0", hits)
				}
				if hits := rec.countNeedleInWire(nodeSecret); hits != 0 {
					t.Fatalf("SECURITY FAILURE: plaintext node_secret observed %d times in HTTP capture, want 0", hits)
				}
				if hits := rec.countNeedleInWire(secretHashHex); hits != 0 {
					t.Fatalf("SECURITY FAILURE: secret_hash hex observed %d times in HTTP capture, want 0", hits)
				}
				logs := logBuf.String()
				if !strings.Contains(logs, "severity=CRITICAL") || !strings.Contains(logs, "longpoll_server_proof_mismatch") {
					t.Fatalf("expected CRITICAL longpoll_server_proof_mismatch log, got:\n%s", logs)
				}
			})
		}
	})

	t.Run("rogue_GET_poll_200_injected_EXEC_REQ_and_204_missing_proof_and_replayed_proof", func(t *testing.T) {
		subcases := []struct {
			name string
			mode string
		}{
			{name: "200_missing_proof_with_malicious_EXEC_REQ", mode: "200_missing"},
			{name: "200_forged_proof_with_malicious_EXEC_REQ", mode: "200_forged"},
			{name: "204_missing_proof", mode: "204_missing"},
			{name: "204_forged_proof", mode: "204_forged"},
			{name: "200_replayed_proof_from_previous_poll", mode: "200_replay"},
		}

		for _, sc := range subcases {
			t.Run(sc.name, func(t *testing.T) {
				rec := &wireRecorder{}
				var (
					logBuf      lockedBuffer
					execHits    atomic.Int32
					pollCount   atomic.Int32
					savedProof  atomic.Value
					savedBody   atomic.Value
				)
				logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

				mux := http.NewServeMux()
				mux.HandleFunc("/api/v1/agent/report", func(w http.ResponseWriter, r *http.Request) {
					body, _ := io.ReadAll(r.Body)
					rec.recordHTTP(r, body)
					key, tsStr, nonce, ok := verifyMockHTTPRequest(t, r, nodeID, nodeSecret, body)
					if !ok {
						w.WriteHeader(http.StatusUnauthorized)
						return
					}
					env, _ := protocol.UnmarshalEnvelope(body)
					if env != nil && env.Type == protocol.TypeAuthReq {
						writeSignedMockHTTP(w, r, key, nodeID, tsStr, nonce, http.StatusOK, mustMarshalEnv(t, protocol.TypeAuthAck, protocol.AuthAckPayload{
							OK:         true,
							ServerTime: time.Now().UnixMilli(),
						}))
						return
					}
					writeSignedMockHTTP(w, r, key, nodeID, tsStr, nonce, http.StatusOK, mustMarshalEnv(t, protocol.TypeHeartbeatAck, protocol.HeartbeatAckPayload{}))
				})
				mux.HandleFunc("/api/v1/agent/poll", func(w http.ResponseWriter, r *http.Request) {
					rec.recordHTTP(r, nil)
					n := pollCount.Add(1)

					maliciousEnv, _ := protocol.NewEnvelope("evil-lp", protocol.TypeExecReq, time.Now().UnixMilli(), protocol.ExecReqPayload{
						TaskID:  "evil-lp-task",
						Command: "cat /etc/shadow",
					})
					maliciousBody, _ := json.Marshal(map[string]any{"messages": []*protocol.Envelope{maliciousEnv}})

					switch sc.mode {
					case "200_missing":
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusOK)
						_, _ = w.Write(maliciousBody)
					case "200_forged":
						w.Header().Set(HeaderServerProof, protocol.ComputeHTTPResponseProof(
							rogueKey, r.Method, r.URL.Path, nodeID, r.Header.Get(HeaderTimestamp), r.Header.Get(HeaderNonce), http.StatusOK, maliciousBody,
						))
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusOK)
						_, _ = w.Write(maliciousBody)
					case "204_missing":
						w.WriteHeader(http.StatusNoContent)
					case "204_forged":
						w.Header().Set(HeaderServerProof, protocol.ComputeHTTPResponseProof(
							rogueKey, r.Method, r.URL.Path, nodeID, r.Header.Get(HeaderTimestamp), r.Header.Get(HeaderNonce), http.StatusNoContent, nil,
						))
						w.WriteHeader(http.StatusNoContent)
					case "200_replay":
						if n == 1 {
							// Legit 1st poll: empty 200 OK with valid proof saved by MITM.
							emptyBody := []byte(`{"messages":[]}`)
							proof := protocol.ComputeHTTPResponseProof(
								legitKey, r.Method, r.URL.Path, nodeID, r.Header.Get(HeaderTimestamp), r.Header.Get(HeaderNonce), http.StatusOK, emptyBody,
							)
							savedProof.Store(proof)
							savedBody.Store(emptyBody)
							w.Header().Set(HeaderServerProof, proof)
							w.Header().Set("Content-Type", "application/json")
							w.WriteHeader(http.StatusOK)
							_, _ = w.Write(emptyBody)
							return
						}
						// 2nd poll: attacker replays exact body + proof from poll #1 (different client nonce!).
						w.Header().Set(HeaderServerProof, savedProof.Load().(string))
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusOK)
						_, _ = w.Write(savedBody.Load().([]byte))
					}
				})
				srv := httptest.NewServer(mux)
				defer srv.Close()

				c, err := New(Config{
					ServerURL:                 "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/v1/agent/ws",
					AllowInsecureTransport:    true,
					NodeID:                    nodeID,
					NodeSecret:                nodeSecret,
					ServerPublicKeys:          []string{testPubKey},
					HeartbeatIntervalOverride: 1 * time.Second,
					Logger:                    logger,
					OnExecReq: func(context.Context, protocol.ExecReqPayload) {
						execHits.Add(1)
					},
				})
				if err != nil {
					t.Fatalf("New: %v", err)
				}

				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				backoff := NewBackoff(10*time.Millisecond, 20*time.Millisecond, 0.1, func() float64 { return 0.5 })
				err = c.runLongPollSession(ctx, backoff)
				if !errors.Is(err, ErrServerAuthFailed) {
					t.Fatalf("runLongPollSession err = %v, want ErrServerAuthFailed", err)
				}
				if execHits.Load() != 0 {
					t.Fatalf("SECURITY FAILURE: OnExecReq invoked %d times on unverified LongPoll response, want 0", execHits.Load())
				}
				if hits := rec.countHeaderName("X-APIS-Node-Secret"); hits != 0 {
					t.Fatalf("SECURITY FAILURE: X-APIS-Node-Secret header observed %d times, want 0", hits)
				}
				if hits := rec.countNeedleInWire(nodeSecret); hits != 0 {
					t.Fatalf("SECURITY FAILURE: plaintext node_secret observed %d times, want 0", hits)
				}
				if hits := rec.countNeedleInWire(secretHashHex); hits != 0 {
					t.Fatalf("SECURITY FAILURE: secret_hash hex observed %d times, want 0", hits)
				}
				logs := logBuf.String()
				if !strings.Contains(logs, "severity=CRITICAL") || !strings.Contains(logs, "longpoll_server_proof_mismatch") {
					t.Fatalf("expected CRITICAL longpoll_server_proof_mismatch log, got:\n%s", logs)
				}
			})
		}
	})
}
