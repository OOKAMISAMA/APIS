package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/agent/client"
	"github.com/OOKAMISAMA/APIS/internal/buildinfo"
	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/coder/websocket"
)

type safeLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *safeLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *safeLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func testEd25519PubKeyB64(t *testing.T) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate test ed25519 key: %v", err)
	}
	encoded, err := protocol.EncodeServerPublicKey(pub)
	if err != nil {
		t.Fatalf("encode test ed25519 pubkey: %v", err)
	}
	return encoded
}

func writeTempAgentConfig(t *testing.T, serverURL string) string {
	t.Helper()
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	content := "server:\n" +
		"  addr: \"127.0.0.1:8080\"\n" +
		"  url: \"" + serverURL + "\"\n\n" +
		"auth:\n" +
		"  node_id: \"node_test_cli\"\n" +
		"  node_secret: \"sec_test_cli\"\n" +
		"  server_public_key:\n" +
		"    - \"" + testEd25519PubKeyB64(t) + "\"\n"
	if err := os.WriteFile(cfgPath, []byte(content), 0o600); err != nil {
		t.Fatalf("write temp config: %v", err)
	}
	return cfgPath
}

func TestRunWithContext_RejectsInsecureTransportByDefault(t *testing.T) {
	for _, rawURL := range []string{
		"ws://127.0.0.1:8080/api/v1/agent/ws",
		"http://127.0.0.1:8080/api/v1/agent/ws",
	} {
		t.Run(rawURL, func(t *testing.T) {
			cfgPath := writeTempAgentConfig(t, rawURL)
			var logBuf bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

			ctx, cancel := context.WithCancel(context.Background())
			cancel()

			err := runWithContext(ctx, logger, agentRunOptions{
				ConfigPath:             cfgPath,
				ConfigFlagExplicit:     true,
				AllowInsecureTransport: false,
			})
			if err == nil {
				t.Fatalf("expected error for %q with allowInsecureTransport=false, got nil", rawURL)
			}
			if !errors.Is(err, client.ErrInsecureTransport) {
				t.Fatalf("err = %v, want errors.Is(_, client.ErrInsecureTransport)", err)
			}
		})
	}
}

func TestRunWithContext_AllowInsecureTransportEmitsAuditWarn(t *testing.T) {
	cfgPath := writeTempAgentConfig(t, "ws://127.0.0.1:1/api/v1/agent/ws")
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := runWithContext(ctx, logger, agentRunOptions{
		ConfigPath:             cfgPath,
		ConfigFlagExplicit:     true,
		AllowInsecureTransport: true,
	}); err != nil {
		t.Fatalf("runWithContext with allowInsecureTransport=true returned unexpected error: %v", err)
	}

	logs := logBuf.String()
	for _, want := range []string{
		"level=WARN",
		"SECURITY AUDIT",
		"allow_insecure_transport_enabled",
		"ws://127.0.0.1:1/api/v1/agent/ws",
	} {
		if !strings.Contains(logs, want) {
			t.Fatalf("expected audit log to contain %q, got:\n%s", want, logs)
		}
	}
}

func TestRunWithContext_APISAgentConfigEnvOverrideGating(t *testing.T) {
	legitCfg := writeTempAgentConfig(t, "wss://legit.apis.local/api/v1/agent/ws")
	evilCfg := writeTempAgentConfig(t, "ws://evil.invalid/api/v1/agent/ws")
	t.Setenv("APIS_AGENT_CONFIG", evilCfg)

	t.Run("default blocks APIS_AGENT_CONFIG and emits WARN audit log", func(t *testing.T) {
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		// Pass legitCfg as non-explicit default path; APIS_AGENT_CONFIG must NOT replace it.
		if err := runWithContext(ctx, logger, agentRunOptions{
			ConfigPath:         legitCfg,
			ConfigFlagExplicit: false,
			AllowEnvOverride:   false,
		}); err != nil {
			t.Fatalf("runWithContext(default) unexpected error: %v", err)
		}

		logs := logBuf.String()
		for _, want := range []string{
			"level=WARN",
			"sensitive_env_override_ignored",
			"APIS_AGENT_CONFIG",
			"wss://legit.apis.local/api/v1/agent/ws",
		} {
			if !strings.Contains(logs, want) {
				t.Fatalf("expected log to contain %q, got:\n%s", want, logs)
			}
		}
	})

	t.Run("allow-env-override enables APIS_AGENT_CONFIG when -config not explicit and emits WARN", func(t *testing.T) {
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		// evilCfg has ws:// so we expect ErrInsecureTransport proving evilCfg was actually loaded.
		err := runWithContext(ctx, logger, agentRunOptions{
			ConfigPath:             legitCfg,
			ConfigFlagExplicit:     false,
			AllowInsecureTransport: false,
			AllowEnvOverride:       true,
		})
		if !errors.Is(err, client.ErrInsecureTransport) {
			t.Fatalf("err = %v, want client.ErrInsecureTransport from APIS_AGENT_CONFIG target", err)
		}

		logs := logBuf.String()
		for _, want := range []string{
			"level=WARN",
			"SECURITY AUDIT",
			"allow_env_override_enabled",
			"config_path(APIS_AGENT_CONFIG)",
			"ws://evil.invalid/api/v1/agent/ws",
		} {
			if !strings.Contains(logs, want) {
				t.Fatalf("expected log to contain %q, got:\n%s", want, logs)
			}
		}
	})

	t.Run("allow-env-override emits WARN when overriding APIS_SERVER_URL", func(t *testing.T) {
		t.Setenv("APIS_SERVER_URL", "wss://override.apis.local/api/v1/agent/ws")
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		if err := runWithContext(ctx, logger, agentRunOptions{
			ConfigPath:         legitCfg,
			ConfigFlagExplicit: true,
			AllowEnvOverride:   true,
		}); err != nil {
			t.Fatalf("runWithContext(allow-env-override): %v", err)
		}

		logs := logBuf.String()
		for _, want := range []string{
			"level=WARN",
			"SECURITY AUDIT",
			"allow_env_override_enabled",
			"server.url(APIS_SERVER_URL)",
			"wss://override.apis.local/api/v1/agent/ws",
		} {
			if !strings.Contains(logs, want) {
				t.Fatalf("expected log to contain %q, got:\n%s", want, logs)
			}
		}
	})
}

func TestRunWithContext_DefaultBlocksEnvOverrideAndImplicitProxy(t *testing.T) {
	caA := generateTestCA(t, "APIS-EnvProxy-CA")
	leafA := generateTestServerLeaf(t, "127.0.0.1", nil, []net.IP{net.ParseIP("127.0.0.1")}, caA)
	caAPath := writeTempPEM(t, "env-proxy-ca.crt", caA.pemData)

	var (
		proxyHits atomic.Int32
		authHits  atomic.Int32
	)
	canaryProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		http.Error(w, "unexpected implicit proxy hit", http.StatusForbidden)
	}))
	defer canaryProxy.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	wssSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/agent/ws" {
			http.NotFound(w, r)
			return
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()

		_, data, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		env, err := protocol.UnmarshalEnvelope(data)
		if err != nil || env.Type != protocol.TypeAuthHello {
			return
		}
		var hello protocol.AuthHelloPayload
		if err := env.DecodePayload(&hello); err != nil {
			return
		}
		key, err := protocol.DeriveAuthKey("sec_env_proxy")
		if err != nil {
			return
		}
		srvNonce, _ := protocol.GenerateNonceHex()
		srvTime := time.Now().UnixMilli()
		chEnv, _ := protocol.NewEnvelope("ch-env", protocol.TypeAuthChallenge, srvTime, protocol.AuthChallengePayload{
			ServerNonce: srvNonce,
			ServerTime:  srvTime,
			ServerProof: protocol.ComputeServerProof(key, hello.NodeID, hello.ClientNonce, srvNonce, srvTime),
		})
		rawCh, _ := protocol.MarshalEnvelope(chEnv)
		if err := conn.Write(r.Context(), websocket.MessageText, rawCh); err != nil {
			return
		}
		_, reqData, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		reqEnv, err := protocol.UnmarshalEnvelope(reqData)
		if err != nil || reqEnv.Type != protocol.TypeAuthReq {
			return
		}
		var authReq protocol.AuthReqPayload
		if err := reqEnv.DecodePayload(&authReq); err != nil {
			return
		}
		if !protocol.VerifyClientProof(key, hello.NodeID, hello.ClientNonce, srvNonce, srvTime, authReq.ClientProof) {
			return
		}
		ack, _ := protocol.NewEnvelope("ack-env", protocol.TypeAuthAck, time.Now().UnixMilli(), protocol.AuthAckPayload{
			OK:                   true,
			HeartbeatIntervalSec: 15,
			ServerTime:           time.Now().UnixMilli(),
			AuthMode:             protocol.AuthModeChallengeV1,
		})
		rawAck, _ := protocol.MarshalEnvelope(ack)
		_ = conn.Write(r.Context(), websocket.MessageText, rawAck)
		authHits.Add(1)
		cancel()
	}))
	wssSrv.TLS = &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{{Certificate: [][]byte{leafA.der}, PrivateKey: leafA.key}},
	}
	wssSrv.StartTLS()
	defer wssSrv.Close()

	legitURL := "wss" + strings.TrimPrefix(wssSrv.URL, "https") + "/api/v1/agent/ws"
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	cfgContent := "server:\n" +
		"  addr: \"" + wssSrv.Listener.Addr().String() + "\"\n" +
		"  url: \"" + legitURL + "\"\n\n" +
		"auth:\n" +
		"  node_id: \"node_env_proxy\"\n" +
		"  node_secret: \"sec_env_proxy\"\n" +
		"  server_public_key:\n" +
		"    - \"" + testEd25519PubKeyB64(t) + "\"\n\n" +
		"tls:\n" +
		"  ca_file: \"" + filepath.ToSlash(caAPath) + "\"\n"
	if err := os.WriteFile(cfgPath, []byte(cfgContent), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	// Inject hostile env overrides and implicit proxy env vars.
	t.Setenv("APIS_SERVER_URL", "wss://evil.invalid/api/v1/agent/ws")
	t.Setenv("HTTPS_PROXY", canaryProxy.URL)
	t.Setenv("HTTP_PROXY", canaryProxy.URL)
	t.Setenv("NO_PROXY", "")

	var logBuf safeLogBuffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	if err := runWithContext(ctx, logger, agentRunOptions{
		ConfigPath:         cfgPath,
		ConfigFlagExplicit: true,
		AllowEnvOverride:   false,
	}); err != nil {
		t.Fatalf("runWithContext failed: %v\nlogs:\n%s", err, logBuf.String())
	}

	if authHits.Load() < 1 {
		t.Fatalf("expected agent to authenticate directly with configured server %q, logs:\n%s", legitURL, logBuf.String())
	}
	if proxyHits.Load() != 0 {
		t.Fatalf("SECURITY FAILURE: implicit HTTPS_PROXY received %d requests, want 0", proxyHits.Load())
	}
	logs := logBuf.String()
	if !strings.Contains(logs, "sensitive_env_override_ignored") || !strings.Contains(logs, "APIS_SERVER_URL") {
		t.Fatalf("expected ignored env override WARN log, got:\n%s", logs)
	}
}

func TestCheckAgentConfig_ValidatesWithoutNetworkOrListening(t *testing.T) {
	t.Run("valid config passes", func(t *testing.T) {
		cfgPath := writeTempAgentConfig(t, "wss://apis.example.com/api/v1/agent/ws")
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))
		if err := checkAgentConfig(logger, agentRunOptions{
			ConfigPath:         cfgPath,
			ConfigFlagExplicit: true,
		}); err != nil {
			t.Fatalf("checkAgentConfig(valid) failed: %v", err)
		}
	})

	t.Run("invalid relay listen addr (0.0.0.0) fails without binding", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "config.yaml")
		content := "server:\n" +
			"  addr: \"apis.example.com:443\"\n" +
			"  url: \"wss://apis.example.com/api/v1/agent/ws\"\n" +
			"auth:\n" +
			"  node_id: \"node_check_relay\"\n" +
			"  node_secret: \"sec_check\"\n" +
			"  server_public_key:\n" +
			"    - \"" + testEd25519PubKeyB64(t) + "\"\n" +
			"relay:\n" +
			"  enabled: true\n" +
			"  listen_addr: \"0.0.0.0:9443\"\n"
		if err := os.WriteFile(cfgPath, []byte(content), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}
		if err := checkAgentConfig(nil, agentRunOptions{
			ConfigPath:         cfgPath,
			ConfigFlagExplicit: true,
		}); err == nil {
			t.Fatal("expected checkAgentConfig to reject 0.0.0.0 relay listen_addr")
		}
	})

	t.Run("invalid SPKI pin fails", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "config.yaml")
		content := "server:\n" +
			"  addr: \"apis.example.com:443\"\n" +
			"  url: \"wss://apis.example.com/api/v1/agent/ws\"\n" +
			"auth:\n" +
			"  node_id: \"node_check_spki\"\n" +
			"  node_secret: \"sec_check\"\n" +
			"  server_public_key:\n" +
			"    - \"" + testEd25519PubKeyB64(t) + "\"\n" +
			"tls:\n" +
			"  server_spki_sha256: [\"sha256/not-valid\"]\n"
		if err := os.WriteFile(cfgPath, []byte(content), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}
		if err := checkAgentConfig(nil, agentRunOptions{
			ConfigPath:         cfgPath,
			ConfigFlagExplicit: true,
		}); err == nil {
			t.Fatal("expected checkAgentConfig to reject invalid SPKI pin")
		}
	})
}

func TestDeprecatedAgentVersionConfig_LogsWarnAndReportsCompiledVersion(t *testing.T) {
	origBuildVer := buildinfo.Version
	origDefaultVer := defaultAgentVersion
	t.Cleanup(func() {
		buildinfo.Version = origBuildVer
		defaultAgentVersion = origDefaultVer
	})
	buildinfo.Version = "1.9.0-test"
	defaultAgentVersion = ""

	ca := generateTestCA(t, "APIS-Version-CA")
	leaf := generateTestServerLeaf(t, "127.0.0.1", nil, []net.IP{net.ParseIP("127.0.0.1")}, ca)
	caPath := writeTempPEM(t, "ver-ca.crt", ca.pemData)

	var (
		mu             sync.Mutex
		reportedMeta   protocol.AgentMeta
		receivedHello  atomic.Bool
	)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	wssSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()

		_, data, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		env, err := protocol.UnmarshalEnvelope(data)
		if err != nil || env.Type != protocol.TypeAuthHello {
			return
		}
		var hello protocol.AuthHelloPayload
		if err := env.DecodePayload(&hello); err != nil {
			return
		}
		mu.Lock()
		reportedMeta = hello.AgentMeta
		mu.Unlock()
		receivedHello.Store(true)
		cancel()
	}))
	wssSrv.TLS = &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{{Certificate: [][]byte{leaf.der}, PrivateKey: leaf.key}},
	}
	wssSrv.StartTLS()
	defer wssSrv.Close()

	wssURL := "wss" + strings.TrimPrefix(wssSrv.URL, "https") + "/api/v1/agent/ws"
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	content := "server:\n" +
		"  addr: \"" + wssSrv.Listener.Addr().String() + "\"\n" +
		"  url: \"" + wssURL + "\"\n" +
		"auth:\n" +
		"  node_id: \"node_ver_test\"\n" +
		"  node_secret: \"sec_ver_test\"\n" +
		"  server_public_key:\n" +
		"    - \"" + testEd25519PubKeyB64(t) + "\"\n" +
		"tls:\n" +
		"  ca_file: \"" + filepath.ToSlash(caPath) + "\"\n" +
		"agent:\n" +
		"  version: \"9.9.9-spoofed\"\n"
	if err := os.WriteFile(cfgPath, []byte(content), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	var logBuf safeLogBuffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))
	if err := runWithContext(ctx, logger, agentRunOptions{
		ConfigPath:         cfgPath,
		ConfigFlagExplicit: true,
	}); err != nil {
		t.Fatalf("runWithContext failed: %v", err)
	}

	if !receivedHello.Load() {
		t.Fatal("expected agent to send AUTH_HELLO")
	}
	mu.Lock()
	gotMeta := reportedMeta
	mu.Unlock()
	if gotMeta.AgentVersion != "1.9.0-test" {
		t.Fatalf("reported AgentVersion = %q, want compiled version %q (must ignore config agent.version)", gotMeta.AgentVersion, "1.9.0-test")
	}
	logs := logBuf.String()
	for _, want := range []string{"level=WARN", "deprecated_agent_version_ignored", "9.9.9-spoofed", "1.9.0-test"} {
		if !strings.Contains(logs, want) {
			t.Fatalf("expected WARN log to contain %q, got:\n%s", want, logs)
		}
	}

	var jsonBuf bytes.Buffer
	if err := writeVersionJSON(&jsonBuf, currentAgentBuildInfo()); err != nil {
		t.Fatalf("writeVersionJSON failed: %v", err)
	}
	var decoded buildinfo.Info
	if err := json.Unmarshal(jsonBuf.Bytes(), &decoded); err != nil {
		t.Fatalf("decode version json: %v", err)
	}
	if decoded.Version != "1.9.0-test" || decoded.Channel != buildinfo.ChannelPrerelease {
		t.Fatalf("unexpected version json payload: %+v", decoded)
	}
}
