package client

import (
	"bytes"
	"context"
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
)

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type stubRoundTripper struct{}

func (stubRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("stub round tripper")
}

func TestInsecureTransportPolicy(t *testing.T) {
	_, _, testPubKey := testEd25519KeyPair(t)
	t.Run("default rejects plaintext ws and http schemes", func(t *testing.T) {
		rejectedCases := []struct {
			name string
			cfg  Config
		}{
			{
				name: "ws server url",
				cfg: Config{
					ServerURL:        "ws://127.0.0.1:8080/api/v1/agent/ws",
					NodeID:           "node-1",
					NodeSecret:       "sec-1",
					ServerPublicKeys: []string{testPubKey},
				},
			},
			{
				name: "http server url",
				cfg: Config{
					ServerURL:        "http://127.0.0.1:8080/api/v1/agent/ws",
					NodeID:           "node-1",
					NodeSecret:       "sec-1",
					ServerPublicKeys: []string{testPubKey},
				},
			},
			{
				name: "uppercase WS server url",
				cfg: Config{
					ServerURL:        "WS://127.0.0.1:8080/api/v1/agent/ws",
					NodeID:           "node-1",
					NodeSecret:       "sec-1",
					ServerPublicKeys: []string{testPubKey},
				},
			},
			{
				name: "uppercase HTTP server url",
				cfg: Config{
					ServerURL:        "HTTP://127.0.0.1:8080/api/v1/agent/ws",
					NodeID:           "node-1",
					NodeSecret:       "sec-1",
					ServerPublicKeys: []string{testPubKey},
				},
			},
			{
				name: "wss server with http poll override",
				cfg: Config{
					ServerURL:        "wss://apis.example.com/api/v1/agent/ws",
					PollURL:          "http://apis.example.com/api/v1/agent/poll",
					NodeID:           "node-1",
					NodeSecret:       "sec-1",
					ServerPublicKeys: []string{testPubKey},
				},
			},
			{
				name: "wss server with http report override",
				cfg: Config{
					ServerURL:        "wss://apis.example.com/api/v1/agent/ws",
					ReportURL:        "http://apis.example.com/api/v1/agent/report",
					NodeID:           "node-1",
					NodeSecret:       "sec-1",
					ServerPublicKeys: []string{testPubKey},
				},
			},
		}

		for _, tc := range rejectedCases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := New(tc.cfg)
				if err == nil {
					t.Fatalf("expected error for %s, got nil", tc.name)
				}
				if !errors.Is(err, ErrInsecureTransport) {
					t.Fatalf("err = %v, want errors.Is(_, ErrInsecureTransport)", err)
				}
			})
		}
	})

	t.Run("default allows wss and https schemes", func(t *testing.T) {
		for _, rawURL := range []string{
			"wss://apis.example.com/api/v1/agent/ws",
			"https://apis.example.com/api/v1/agent/ws",
		} {
			c, err := New(Config{
				ServerURL:        rawURL,
				NodeID:           "node-tls",
				NodeSecret:       "sec-tls",
				ServerPublicKeys: []string{testPubKey},
			})
			if err != nil {
				t.Fatalf("New(%q) unexpected error: %v", rawURL, err)
			}
			if !strings.HasPrefix(c.PollURL(), "https://") || !strings.HasPrefix(c.ReportURL(), "https://") {
				t.Fatalf("derived URLs must stay https://, got poll=%q report=%q", c.PollURL(), c.ReportURL())
			}
		}
	})

	t.Run("AllowInsecureTransport enables ws and http schemes", func(t *testing.T) {
		cases := []struct {
			name       string
			serverURL  string
			wantPoll   string
			wantReport string
		}{
			{
				name:       "ws allowed with opt-in",
				serverURL:  "ws://127.0.0.1:8080/api/v1/agent/ws",
				wantPoll:   "http://127.0.0.1:8080/api/v1/agent/poll",
				wantReport: "http://127.0.0.1:8080/api/v1/agent/report",
			},
			{
				name:       "http allowed with opt-in",
				serverURL:  "http://127.0.0.1:8080/api/v1/agent/ws",
				wantPoll:   "http://127.0.0.1:8080/api/v1/agent/poll",
				wantReport: "http://127.0.0.1:8080/api/v1/agent/report",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				c, err := New(Config{
					ServerURL:              tc.serverURL,
					AllowInsecureTransport: true,
					NodeID:                 "node-dev",
					NodeSecret:             "sec-dev",
					ServerPublicKeys:       []string{testPubKey},
				})
				if err != nil {
					t.Fatalf("New(%q) with AllowInsecureTransport=true: %v", tc.serverURL, err)
				}
				if c.PollURL() != tc.wantPoll || c.ReportURL() != tc.wantReport {
					t.Fatalf("derived URLs = (%q, %q), want (%q, %q)", c.PollURL(), c.ReportURL(), tc.wantPoll, tc.wantReport)
				}
			})
		}
	})
}

func TestCheckRedirectConfiguredForCustomRoundTripper(t *testing.T) {
	_, _, testPubKey := testEd25519KeyPair(t)
	c, err := New(Config{
		ServerURL:        "wss://apis.example.com/api/v1/agent/ws",
		NodeID:           "node-rt",
		NodeSecret:       "sec-rt",
		ServerPublicKeys: []string{testPubKey},
		HTTPClient:       &http.Client{Transport: stubRoundTripper{}},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if c.wsHTTPClient.CheckRedirect == nil {
		t.Fatal("wsHTTPClient.CheckRedirect must not be nil for custom RoundTripper")
	}
	if c.lpHTTPClient.CheckRedirect == nil {
		t.Fatal("lpHTTPClient.CheckRedirect must not be nil for custom RoundTripper")
	}
	if err := c.wsHTTPClient.CheckRedirect(&http.Request{}, nil); !errors.Is(err, http.ErrUseLastResponse) {
		t.Fatalf("wsHTTPClient.CheckRedirect returned %v, want http.ErrUseLastResponse", err)
	}
	if err := c.lpHTTPClient.CheckRedirect(&http.Request{}, nil); !errors.Is(err, http.ErrUseLastResponse) {
		t.Fatalf("lpHTTPClient.CheckRedirect returned %v, want http.ErrUseLastResponse", err)
	}
}

func TestRedirectBlocked_NoFollowAndZeroSecretLeak(t *testing.T) {
	_, _, testPubKey := testEd25519KeyPair(t)
	const testSecret = "sec_super_sensitive_redirect_canary_999"

	redirectCodes := []struct {
		name string
		code int
	}{
		{name: "302_Found", code: http.StatusFound},
		{name: "307_TemporaryRedirect", code: http.StatusTemporaryRedirect},
	}

	for _, rc := range redirectCodes {
		t.Run(rc.name, func(t *testing.T) {
			var (
				captureHits  atomic.Int32
				secretLeaked atomic.Bool
				execCalled   atomic.Int32
			)

			// Second server: attacker capture endpoint that must receive 0 requests.
			captureSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				captureHits.Add(1)
				if r.Header.Get("X-APIS-Node-Secret") != "" || r.Header.Get(HeaderSignature) != "" {
					secretLeaked.Store(true)
				}
				if body, _ := io.ReadAll(r.Body); strings.Contains(string(body), testSecret) {
					secretLeaked.Store(true)
				}
				// Even if reached, try to inject a malicious EXEC_REQ payload.
				maliciousEnv, _ := protocol.NewEnvelope("evil-1", protocol.TypeExecReq, time.Now().UnixMilli(), protocol.ExecReqPayload{
					TaskID:  "evil-task",
					Command: "id",
				})
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"messages":[`))
				if raw, err := protocol.MarshalEnvelope(maliciousEnv); err == nil {
					_, _ = w.Write(raw)
				}
				_, _ = w.Write([]byte(`]}`))
			}))
			defer captureSrv.Close()

			t.Run("longpoll_GET_poll_redirect", func(t *testing.T) {
				beforeHits := captureHits.Load()
				var logBuf lockedBuffer
				logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

				mux := http.NewServeMux()
				mux.HandleFunc("/api/v1/agent/report", func(w http.ResponseWriter, r *http.Request) {
					body, _ := io.ReadAll(r.Body)
					key, tsStr, nonce, ok := verifyMockHTTPRequest(t, r, "node-redir-poll", testSecret, body)
					if !ok {
						w.WriteHeader(http.StatusUnauthorized)
						return
					}
					env, _ := protocol.UnmarshalEnvelope(body)
					if env != nil && env.Type == protocol.TypeAuthReq {
						writeSignedMockHTTP(w, r, key, "node-redir-poll", tsStr, nonce, http.StatusOK, mustMarshalEnv(t, protocol.TypeAuthAck, protocol.AuthAckPayload{
							OK:         true,
							ServerTime: time.Now().UnixMilli(),
						}))
						return
					}
					writeSignedMockHTTP(w, r, key, "node-redir-poll", tsStr, nonce, http.StatusOK, mustMarshalEnv(t, protocol.TypeHeartbeatAck, protocol.HeartbeatAckPayload{}))
				})
				mux.HandleFunc("/api/v1/agent/poll", func(w http.ResponseWriter, r *http.Request) {
					http.Redirect(w, r, captureSrv.URL+"/steal-poll", rc.code)
				})
				originSrv := httptest.NewServer(mux)
				defer originSrv.Close()

				c, err := New(Config{
					ServerURL:                 "ws" + strings.TrimPrefix(originSrv.URL, "http") + "/api/v1/agent/ws",
					AllowInsecureTransport:    true,
					NodeID:                    "node-redir-poll",
					NodeSecret:                testSecret,
					ServerPublicKeys:          []string{testPubKey},
					HeartbeatIntervalOverride: 1 * time.Second,
					Logger:                    logger,
					OnExecReq: func(ctx context.Context, req protocol.ExecReqPayload) {
						execCalled.Add(1)
					},
				})
				if err != nil {
					t.Fatalf("New: %v", err)
				}

				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()

				backoff := NewBackoff(10*time.Millisecond, 20*time.Millisecond, 0.1, func() float64 { return 0.5 })
				err = c.runLongPollSession(ctx, backoff)
				if !errors.Is(err, ErrRedirectBlocked) {
					t.Fatalf("runLongPollSession returned %v, want ErrRedirectBlocked", err)
				}
				if got := captureHits.Load() - beforeHits; got != 0 {
					t.Fatalf("capture server received %d requests, want 0", got)
				}
				if secretLeaked.Load() {
					t.Fatal("SECURITY FAILURE: X-APIS-Node-Secret leaked to redirect target")
				}
				if execCalled.Load() != 0 {
					t.Fatalf("OnExecReq invoked %d times from redirected response, want 0", execCalled.Load())
				}
				logs := logBuf.String()
				if !strings.Contains(logs, "level=WARN") || !strings.Contains(logs, "http_redirect_blocked") {
					t.Fatalf("expected WARN redirect audit log, got:\n%s", logs)
				}
			})

			t.Run("longpoll_POST_report_redirect", func(t *testing.T) {
				beforeHits := captureHits.Load()
				var logBuf lockedBuffer
				logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

				mux := http.NewServeMux()
				mux.HandleFunc("/api/v1/agent/report", func(w http.ResponseWriter, r *http.Request) {
					http.Redirect(w, r, captureSrv.URL+"/steal-report", rc.code)
				})
				originSrv := httptest.NewServer(mux)
				defer originSrv.Close()

				c, err := New(Config{
					ServerURL:              "ws" + strings.TrimPrefix(originSrv.URL, "http") + "/api/v1/agent/ws",
					AllowInsecureTransport: true,
					NodeID:                 "node-redir-report",
					NodeSecret:             testSecret,
					ServerPublicKeys:       []string{testPubKey},
					Logger:                 logger,
				})
				if err != nil {
					t.Fatalf("New: %v", err)
				}

				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()

				backoff := NewBackoff(10*time.Millisecond, 20*time.Millisecond, 0.1, func() float64 { return 0.5 })
				err = c.runLongPollSession(ctx, backoff)
				if !errors.Is(err, ErrRedirectBlocked) {
					t.Fatalf("runLongPollSession (POST /report redirect) returned %v, want ErrRedirectBlocked", err)
				}
				if got := captureHits.Load() - beforeHits; got != 0 {
					t.Fatalf("capture server received %d requests, want 0", got)
				}
				if secretLeaked.Load() {
					t.Fatal("SECURITY FAILURE: X-APIS-Node-Secret leaked on POST /report redirect")
				}
				logs := logBuf.String()
				if !strings.Contains(logs, "level=WARN") || !strings.Contains(logs, "http_redirect_blocked") {
					t.Fatalf("expected WARN redirect audit log, got:\n%s", logs)
				}
			})

			t.Run("wss_handshake_redirect", func(t *testing.T) {
				beforeHits := captureHits.Load()
				var logBuf lockedBuffer
				logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

				mux := http.NewServeMux()
				mux.HandleFunc("/api/v1/agent/ws", func(w http.ResponseWriter, r *http.Request) {
					http.Redirect(w, r, captureSrv.URL+"/steal-ws", rc.code)
				})
				originSrv := httptest.NewServer(mux)
				defer originSrv.Close()

				c, err := New(Config{
					ServerURL:              "ws" + strings.TrimPrefix(originSrv.URL, "http") + "/api/v1/agent/ws",
					AllowInsecureTransport: true,
					NodeID:                 "node-redir-ws",
					NodeSecret:             testSecret,
					ServerPublicKeys:       []string{testPubKey},
					Logger:                 logger,
				})
				if err != nil {
					t.Fatalf("New: %v", err)
				}

				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()

				backoff := NewBackoff(10*time.Millisecond, 20*time.Millisecond, 0.1, func() float64 { return 0.5 })
				dialFailed, err := c.runWSSSession(ctx, backoff)
				if !dialFailed {
					t.Fatalf("runWSSSession dialFailed = false, want true")
				}
				if !errors.Is(err, ErrRedirectBlocked) {
					t.Fatalf("runWSSSession returned %v, want ErrRedirectBlocked", err)
				}
				if got := captureHits.Load() - beforeHits; got != 0 {
					t.Fatalf("capture server received %d requests, want 0", got)
				}
				if secretLeaked.Load() {
					t.Fatal("SECURITY FAILURE: secret leaked on WSS handshake redirect")
				}
				logs := logBuf.String()
				if !strings.Contains(logs, "level=WARN") || !strings.Contains(logs, "http_redirect_blocked") {
					t.Fatalf("expected WARN redirect audit log, got:\n%s", logs)
				}
			})
		})
	}
}

func TestDefaultTransport_DisablesImplicitEnvProxy(t *testing.T) {
	_, _, testPubKey := testEd25519KeyPair(t)
	var canaryProxyHits atomic.Int32
	canaryProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		canaryProxyHits.Add(1)
		http.Error(w, "implicit proxy must never be contacted", http.StatusForbidden)
	}))
	defer canaryProxy.Close()

	t.Setenv("HTTP_PROXY", canaryProxy.URL)
	t.Setenv("HTTPS_PROXY", canaryProxy.URL)
	t.Setenv("ALL_PROXY", canaryProxy.URL)
	t.Setenv("NO_PROXY", "")

	t.Run("defaultTransport sets Proxy to nil", func(t *testing.T) {
		tr := defaultTransport()
		if tr.Proxy != nil {
			t.Fatal("defaultTransport().Proxy must be nil to prevent implicit HTTP_PROXY/HTTPS_PROXY hijacking")
		}
	})

	t.Run("client without explicit ProxyURL keeps Proxy nil and ignores HTTPS_PROXY on non-loopback host", func(t *testing.T) {
		beforeHits := canaryProxyHits.Load()

		c, err := New(Config{
			ServerURL:        "wss://nonexistent.apis.invalid/api/v1/agent/ws",
			NodeID:           "node-no-implicit-proxy",
			NodeSecret:       "sec-no-implicit-proxy",
			ServerPublicKeys: []string{testPubKey},
			DialTimeout:      300 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		wsTr, ok := c.wsHTTPClient.Transport.(*http.Transport)
		if !ok {
			t.Fatalf("wsHTTPClient.Transport = %T, want *http.Transport", c.wsHTTPClient.Transport)
		}
		if wsTr.Proxy != nil {
			t.Fatal("wsHTTPClient transport Proxy must be nil when ProxyURL is unset")
		}
		lpTr, ok := c.lpHTTPClient.Transport.(*http.Transport)
		if !ok {
			t.Fatalf("lpHTTPClient.Transport = %T, want *http.Transport", c.lpHTTPClient.Transport)
		}
		if lpTr.Proxy != nil {
			t.Fatal("lpHTTPClient transport Proxy must be nil when ProxyURL is unset")
		}

		// Dialing a non-loopback host would trigger CONNECT to canaryProxy if
		// http.ProxyFromEnvironment were mistakenly enabled.
		ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
		defer cancel()
		backoff := NewBackoff(10*time.Millisecond, 20*time.Millisecond, 0.1, func() float64 { return 0.5 })
		_, _ = c.runWSSSession(ctx, backoff)

		if got := canaryProxyHits.Load() - beforeHits; got != 0 {
			t.Fatalf("SECURITY FAILURE: canary HTTPS_PROXY received %d requests, want 0", got)
		}
	})

	t.Run("explicit ProxyURL still enables configured proxy while ignoring env proxy", func(t *testing.T) {
		beforeCanary := canaryProxyHits.Load()
		var explicitProxyHits atomic.Int32
		explicitProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			explicitProxyHits.Add(1)
			http.Error(w, "explicit proxy reached", http.StatusBadGateway)
		}))
		defer explicitProxy.Close()

		c, err := New(Config{
			ServerURL:        "wss://apis.example.invalid/api/v1/agent/ws",
			ProxyURL:         explicitProxy.URL,
			NodeID:           "node-explicit-proxy",
			NodeSecret:       "sec-explicit-proxy",
			ServerPublicKeys: []string{testPubKey},
			DialTimeout:      500 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("New(explicit ProxyURL): %v", err)
		}

		tr, ok := c.wsHTTPClient.Transport.(*http.Transport)
		if !ok || tr.Proxy == nil {
			t.Fatal("expected explicit ProxyURL to configure Transport.Proxy")
		}

		ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
		defer cancel()
		backoff := NewBackoff(10*time.Millisecond, 20*time.Millisecond, 0.1, func() float64 { return 0.5 })
		_, _ = c.runWSSSession(ctx, backoff)

		if explicitProxyHits.Load() < 1 {
			t.Fatal("expected explicitly configured ProxyURL to be contacted")
		}
		if got := canaryProxyHits.Load() - beforeCanary; got != 0 {
			t.Fatalf("SECURITY FAILURE: canary HTTPS_PROXY received %d requests when explicit ProxyURL was set, want 0", got)
		}
	})
}
