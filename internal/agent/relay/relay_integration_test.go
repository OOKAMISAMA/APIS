package relay_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/agent/client"
	"github.com/OOKAMISAMA/APIS/internal/agent/relay"
	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/api"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

const testServerDNSName = "apis.test.internal"

type tlsHandshakeInfo struct {
	Version    uint16
	ServerName string
}

type dualAgentTLSEnv struct {
	store      *store.SQLiteStore
	hub        *hub.Hub
	regSvc     *api.RegistrationService
	server     *httptest.Server
	caPool     *x509.CertPool
	httpClient *http.Client

	evMu   sync.Mutex
	events []hub.NodeStatusEvent

	tlsMu         sync.Mutex
	wsTLSObserved []tlsHandshakeInfo
}

func newDualAgentTLSEnv(t *testing.T, hubCfg hub.Config) *dualAgentTLSEnv {
	t.Helper()

	serverCert, caPool := generateTestServerCert(t, testServerDNSName)

	dbPath := filepath.Join(t.TempDir(), "apis_relay_integration.db")
	st, err := store.OpenSQLite(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("store.OpenSQLite(%s): %v", dbPath, err)
	}

	env := &dualAgentTLSEnv{
		store:  st,
		caPool: caPool,
	}

	origOnStatus := hubCfg.OnNodeStatus
	hubCfg.OnNodeStatus = func(ev hub.NodeStatusEvent) {
		env.evMu.Lock()
		env.events = append(env.events, ev)
		env.evMu.Unlock()
		if origOnStatus != nil {
			origOnStatus(ev)
		}
	}

	h, err := hub.New(st, hubCfg)
	if err != nil {
		_ = st.Close()
		t.Fatalf("hub.New: %v", err)
	}
	env.hub = h

	regSvc, err := api.NewRegistrationService(st, h, api.RegisterConfig{
		ServerPublicKeys: []string{h.ServerPublicKeyBase64()},
	})
	if err != nil {
		_ = h.Close()
		_ = st.Close()
		t.Fatalf("api.NewRegistrationService: %v", err)
	}
	env.regSvc = regSvc

	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	regSvc.RegisterRoutes(mux)

	wrapped := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/agent/ws" && r.TLS != nil {
			env.tlsMu.Lock()
			env.wsTLSObserved = append(env.wsTLSObserved, tlsHandshakeInfo{
				Version:    r.TLS.Version,
				ServerName: r.TLS.ServerName,
			})
			env.tlsMu.Unlock()
		}
		mux.ServeHTTP(w, r)
	})

	ts := httptest.NewUnstartedServer(wrapped)
	ts.TLS = &tls.Config{
		MinVersion:   tls.VersionTLS13,
		MaxVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{serverCert},
	}
	ts.StartTLS()
	env.server = ts

	env.httpClient = &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				MinVersion: tls.VersionTLS13,
				RootCAs:    caPool,
				ServerName: testServerDNSName,
			},
		},
	}

	t.Cleanup(func() {
		_ = h.Close()
		ts.Close()
		_ = st.Close()
	})

	return env
}

func (e *dualAgentTLSEnv) serverAddr() string {
	return e.server.Listener.Addr().String()
}

func (e *dualAgentTLSEnv) directWSURL() string {
	return "wss://" + e.serverAddr() + "/api/v1/agent/ws"
}

func (e *dualAgentTLSEnv) registerOnline(t *testing.T, req api.OnlineRegisterRequest) api.OnlineRegisterResponse {
	t.Helper()

	tokResp, err := e.httpClient.Post(e.server.URL+"/api/v1/register-tokens", "application/json", nil)
	if err != nil {
		t.Fatalf("POST /api/v1/register-tokens: %v", err)
	}
	defer tokResp.Body.Close()
	if tokResp.StatusCode != http.StatusCreated {
		raw, _ := io.ReadAll(tokResp.Body)
		t.Fatalf("register-tokens status = %d, want 201: %s", tokResp.StatusCode, string(raw))
	}
	var tok api.RegisterTokenResponse
	if err := json.NewDecoder(tokResp.Body).Decode(&tok); err != nil {
		t.Fatalf("decode token: %v", err)
	}

	req.RegisterToken = tok.RegisterToken
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal register req: %v", err)
	}
	regResp, err := e.httpClient.Post(e.server.URL+"/api/v1/agent/register", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("POST /api/v1/agent/register: %v", err)
	}
	defer regResp.Body.Close()
	if regResp.StatusCode != http.StatusCreated {
		raw, _ := io.ReadAll(regResp.Body)
		t.Fatalf("register status = %d, want 201: %s", regResp.StatusCode, string(raw))
	}
	var out api.OnlineRegisterResponse
	if err := json.NewDecoder(regResp.Body).Decode(&out); err != nil {
		t.Fatalf("decode register resp: %v", err)
	}
	return out
}

func (e *dualAgentTLSEnv) snapshotEvents() []hub.NodeStatusEvent {
	e.evMu.Lock()
	defer e.evMu.Unlock()
	return append([]hub.NodeStatusEvent(nil), e.events...)
}

func (e *dualAgentTLSEnv) snapshotWSTLS() []tlsHandshakeInfo {
	e.tlsMu.Lock()
	defer e.tlsMu.Unlock()
	return append([]tlsHandshakeInfo(nil), e.wsTLSObserved...)
}

// generateTestServerCert creates a self-signed test CA and a leaf TLS server
// certificate whose SAN contains ONLY DNS:dnsName (intentionally omitting any
// IP SAN such as 127.0.0.1 so TLS verification proves real SNI routing).
func generateTestServerCert(t *testing.T, dnsName string) (tls.Certificate, *x509.CertPool) {
	t.Helper()

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate CA key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "APIS Relay Test CA"},
		NotBefore:             time.Now().Add(-1 * time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create CA cert: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse CA cert: %v", err)
	}

	srvKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate server key: %v", err)
	}
	srvTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: dnsName},
		DNSNames:     []string{dnsName},
		NotBefore:    time.Now().Add(-1 * time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	srvDER, err := x509.CreateCertificate(rand.Reader, srvTmpl, caCert, &srvKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create server cert: %v", err)
	}

	pool := x509.NewCertPool()
	pool.AddCert(caCert)

	return tls.Certificate{
		Certificate: [][]byte{srvDER, caDER},
		PrivateKey:  srvKey,
	}, pool
}

// tcpTap is a test-only transparent L4 wiretap that forwards raw bytes on an
// ephemeral 127.0.0.1:0 port while recording every byte in both directions.
type tcpTap struct {
	targetAddr string
	ln         net.Listener

	mu      sync.Mutex
	closed  bool
	conns   map[net.Conn]struct{}
	streams []*tapStream
	wg      sync.WaitGroup
}

type tapStream struct {
	mu   sync.Mutex
	c2s  bytes.Buffer
	s2c  bytes.Buffer
	done chan struct{}
}

func (s *tapStream) snapshot() (c2s, s2c []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c2s = append([]byte(nil), s.c2s.Bytes()...)
	s2c = append([]byte(nil), s.s2c.Bytes()...)
	return c2s, s2c
}

func newTCPTap(t *testing.T, targetAddr string) *tcpTap {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen tcpTap: %v", err)
	}
	tap := &tcpTap{
		targetAddr: targetAddr,
		ln:         ln,
		conns:      make(map[net.Conn]struct{}),
	}
	tap.wg.Add(1)
	go tap.acceptLoop()
	t.Cleanup(func() { tap.Close() })
	return tap
}

func (tap *tcpTap) Addr() string { return tap.ln.Addr().String() }

func (tap *tcpTap) firstStream() *tapStream {
	tap.mu.Lock()
	defer tap.mu.Unlock()
	if len(tap.streams) == 0 {
		return nil
	}
	return tap.streams[0]
}

func (tap *tcpTap) Close() {
	tap.mu.Lock()
	if tap.closed {
		tap.mu.Unlock()
		tap.wg.Wait()
		return
	}
	tap.closed = true
	var toClose []net.Conn
	for c := range tap.conns {
		toClose = append(toClose, c)
	}
	clear(tap.conns)
	tap.mu.Unlock()

	_ = tap.ln.Close()
	for _, c := range toClose {
		_ = c.Close()
	}
	tap.wg.Wait()
}

func (tap *tcpTap) acceptLoop() {
	defer tap.wg.Done()
	for {
		inConn, err := tap.ln.Accept()
		if err != nil {
			return
		}
		tap.wg.Add(1)
		go tap.handle(inConn)
	}
}

func (tap *tcpTap) handle(inConn net.Conn) {
	defer tap.wg.Done()
	outConn, err := net.DialTimeout("tcp", tap.targetAddr, 3*time.Second)
	if err != nil {
		_ = inConn.Close()
		return
	}

	stream := &tapStream{done: make(chan struct{})}
	tap.mu.Lock()
	if tap.closed {
		tap.mu.Unlock()
		_ = inConn.Close()
		_ = outConn.Close()
		return
	}
	tap.conns[inConn] = struct{}{}
	tap.conns[outConn] = struct{}{}
	tap.streams = append(tap.streams, stream)
	tap.mu.Unlock()

	defer func() {
		tap.mu.Lock()
		delete(tap.conns, inConn)
		delete(tap.conns, outConn)
		tap.mu.Unlock()
		_ = inConn.Close()
		_ = outConn.Close()
		close(stream.done)
	}()

	var wg sync.WaitGroup
	wg.Add(2)

	// client -> server
	go func() {
		defer wg.Done()
		buf := make([]byte, 32*1024)
		for {
			n, rerr := inConn.Read(buf)
			if n > 0 {
				stream.mu.Lock()
				stream.c2s.Write(buf[:n])
				stream.mu.Unlock()
				if _, werr := outConn.Write(buf[:n]); werr != nil {
					_ = outConn.Close()
					_ = inConn.Close()
					return
				}
			}
			if rerr != nil {
				if rerr == io.EOF {
					if tc, ok := outConn.(*net.TCPConn); ok {
						_ = tc.CloseWrite()
					}
				} else {
					_ = outConn.Close()
					_ = inConn.Close()
				}
				return
			}
		}
	}()

	// server -> client
	go func() {
		defer wg.Done()
		buf := make([]byte, 32*1024)
		for {
			n, rerr := outConn.Read(buf)
			if n > 0 {
				stream.mu.Lock()
				stream.s2c.Write(buf[:n])
				stream.mu.Unlock()
				if _, werr := inConn.Write(buf[:n]); werr != nil {
					_ = inConn.Close()
					_ = outConn.Close()
					return
				}
			}
			if rerr != nil {
				if rerr == io.EOF {
					if tc, ok := inConn.(*net.TCPConn); ok {
						_ = tc.CloseWrite()
					}
				} else {
					_ = inConn.Close()
					_ = outConn.Close()
				}
				return
			}
		}
	}()

	wg.Wait()
}

// -----------------------------------------------------------------------------
// Integration Test 1: Dual-Agent Chained TLS 1.3 Blind Forwarding (Zero Decrypt)
// -----------------------------------------------------------------------------

func TestDualAgentRelay_TLS13BlindForwarding_ZeroDecryptionAndByteIdentity(t *testing.T) {
	env := newDualAgentTLSEnv(t, hub.Config{
		AuthTimeout:       5 * time.Second,
		HeartbeatInterval: 30 * time.Second,
		OfflineTimeout:    60 * time.Second,
		SweepInterval:     50 * time.Millisecond,
	})

	// Build chain:
	// [db-01 client] -> [Tap1 :0] -> [gw-01 relay :0] -> [Tap2 :0] -> [Central Server :0 (TLS 1.3)]
	// [gw-01 client] -----------------------------------------------> [Central Server :0 (TLS 1.3)]
	tap2 := newTCPTap(t, env.serverAddr())

	gwRelay, err := relay.New(relay.Config{
		Enabled:        true,
		ListenAddr:     "127.0.0.1:0",
		ServerAddr:     tap2.Addr(), // hardcoded upstream target; relay holds ZERO TLS keys/certs
		MaxConnections: 8,
	})
	if err != nil {
		t.Fatalf("relay.New: %v", err)
	}
	if err := gwRelay.Start(context.Background()); err != nil {
		t.Fatalf("gwRelay.Start: %v", err)
	}
	defer gwRelay.Close()

	tap1 := newTCPTap(t, gwRelay.Addr().String())

	// Register gw-01 (relay node) and db-01 (isolated downstream node).
	gwReg := env.registerOnline(t, api.OnlineRegisterRequest{
		Name:            "gw-01",
		ConnectMode:     protocol.ConnectModeDirect,
		RelayListenAddr: gwRelay.Addr().String(),
		InternalIP:      "10.0.0.5",
		OSInfo:          "Debian 12",
		Arch:            "amd64",
	})
	dbReg := env.registerOnline(t, api.OnlineRegisterRequest{
		Name:           "db-01",
		ConnectMode:    protocol.ConnectModeRelay,
		ViaRelayNodeID: gwReg.NodeID,
		InternalIP:     "10.0.0.20",
		OSInfo:         "Ubuntu 24.04",
		Arch:           "arm64",
	})

	const (
		secretCmd = "APIS_E2E_SECRET_CMD_T15"
		secretOut = "APIS_E2E_SECRET_OUT_T15"
	)

	// Start gw-01 agent client (direct TLS 1.3 to central server).
	gwCtx, gwCancel := context.WithCancel(context.Background())
	gwClient, err := client.New(client.Config{
		ServerURL:        env.directWSURL(),
		NodeID:           gwReg.NodeID,
		NodeSecret:       gwReg.NodeSecret,
		ServerPublicKeys: gwReg.ServerPublicKeys,
		ConnectMode:      protocol.ConnectModeDirect,
		RelayListenAddr:  gwRelay.Addr().String(),
		TLSConfig: &tls.Config{
			MinVersion: tls.VersionTLS13,
			RootCAs:    env.caPool,
			ServerName: testServerDNSName,
		},
		HeartbeatIntervalOverride: 30 * time.Second,
		BackoffBase:               20 * time.Millisecond,
		BackoffMax:                100 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("client.New(gw-01): %v", err)
	}
	var gwWG sync.WaitGroup
	gwWG.Add(1)
	go func() {
		defer gwWG.Done()
		_ = gwClient.Run(gwCtx)
	}()
	defer func() {
		gwCancel()
		gwWG.Wait()
	}()

	// Start db-01 agent client routed exclusively through Tap1 -> gwRelay -> Tap2.
	// Note: ServerName is intentionally left empty in TLSConfig to verify
	// client/dialer.go extracts "apis.test.internal" from ServerURL for SNI.
	dbCtx, dbCancel := context.WithCancel(context.Background())
	var dbClient *client.Client
	dbClient, err = client.New(client.Config{
		ServerURL:        "wss://" + testServerDNSName + "/api/v1/agent/ws",
		RelayViaAddr:     tap1.Addr(),
		NodeID:           dbReg.NodeID,
		NodeSecret:       dbReg.NodeSecret,
		ServerPublicKeys: dbReg.ServerPublicKeys,
		ConnectMode:      protocol.ConnectModeRelay,
		ViaRelayNodeID:   gwReg.NodeID,
		TLSConfig: &tls.Config{
			MinVersion: tls.VersionTLS13,
			RootCAs:    env.caPool,
		},
		HeartbeatIntervalOverride: 30 * time.Second,
		BackoffBase:               20 * time.Millisecond,
		BackoffMax:                100 * time.Millisecond,
		OnExecReq: func(ctx context.Context, req protocol.ExecReqPayload) {
			_ = dbClient.SendExecStream(ctx, protocol.ExecStreamPayload{
				TaskID: req.TaskID,
				Seq:    1,
				Stream: protocol.StreamStdout,
				Chunk:  secretOut + ":" + req.Command,
			})
			_ = dbClient.SendExecDone(ctx, protocol.ExecDonePayload{
				TaskID:     req.TaskID,
				ExitCode:   0,
				Status:     protocol.ExecStatusCompleted,
				DurationMS: 5,
			})
		},
	})
	if err != nil {
		t.Fatalf("client.New(db-01): %v", err)
	}
	var dbWG sync.WaitGroup
	dbWG.Add(1)
	go func() {
		defer dbWG.Done()
		_ = dbClient.Run(dbCtx)
	}()
	defer func() {
		dbCancel()
		dbWG.Wait()
	}()

	// Wait until both gw-01 and db-01 are online in Hub and SQLite.
	waitForCondition(t, 5*time.Second, "gw-01 and db-01 online in Hub and SQLite", func() bool {
		sGW, ok1 := env.hub.GetNodeState(gwReg.NodeID)
		sDB, ok2 := env.hub.GetNodeState(dbReg.NodeID)
		if !ok1 || !ok2 || sGW.Status != store.NodeStatusOnline || sDB.Status != store.NodeStatusOnline {
			return false
		}
		nDB, err := env.store.Nodes().GetByID(context.Background(), dbReg.NodeID)
		return err == nil && nDB.Status == store.NodeStatusOnline
	})

	// Verify topology mapping gw-01 -> [db-01].
	downs := env.hub.DownstreamNodes(gwReg.NodeID)
	if !slices.Contains(downs, dbReg.NodeID) {
		t.Fatalf("DownstreamNodes(%s) = %v, want %s", gwReg.NodeID, downs, dbReg.NodeID)
	}

	// Verify central server observed TLS 1.3 with SNI=apis.test.internal.
	tlsHandshakes := env.snapshotWSTLS()
	if len(tlsHandshakes) < 2 {
		t.Fatalf("observed %d WSS TLS handshakes, want >= 2", len(tlsHandshakes))
	}
	for i, hs := range tlsHandshakes {
		if hs.Version != tls.VersionTLS13 || hs.ServerName != testServerDNSName {
			t.Fatalf("WSS handshake[%d] = {Version: 0x%x, ServerName: %q}, want TLS 1.3 + %q",
				i, hs.Version, hs.ServerName, testServerDNSName)
		}
	}

	// Dispatch EXEC_REQ with distinct plaintext markers through the TLS 1.3 tunnel.
	var (
		chunksMu sync.Mutex
		chunks   []protocol.ExecStreamPayload
	)
	handle, err := env.hub.DispatchCommand(context.Background(), dbReg.NodeID, protocol.ExecReqPayload{
		TaskID:  "task-t15-e2e",
		Command: secretCmd,
	}, hub.TaskHandler{
		OnStream: func(p protocol.ExecStreamPayload) {
			chunksMu.Lock()
			chunks = append(chunks, p)
			chunksMu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("DispatchCommand(db-01): %v", err)
	}

	waitCtx, waitCancel := context.WithTimeout(context.Background(), 5*time.Second)
	res, err := handle.Wait(waitCtx)
	waitCancel()
	if err != nil {
		t.Fatalf("handle.Wait: %v", err)
	}
	if res.Status != string(protocol.ExecStatusCompleted) || res.ExitCode != 0 {
		t.Fatalf("unexpected task result: %+v", res)
	}

	chunksMu.Lock()
	gotChunks := append([]protocol.ExecStreamPayload(nil), chunks...)
	chunksMu.Unlock()
	if len(gotChunks) != 1 || gotChunks[0].Chunk != secretOut+":"+secretCmd {
		t.Fatalf("unexpected EXEC_STREAM chunks: %+v", gotChunks)
	}

	// Check live relay stats while db-01's tunnel is active.
	activeStats := gwRelay.Stats()
	if activeStats.ActiveConnections < 1 || activeStats.TotalAccepted < 1 {
		t.Fatalf("expected active relay tunnel, got stats: %+v", activeStats)
	}

	// Inspect raw TCP bytes on both sides of gw-01's relay while the TLS 1.3
	// session is quiescent right after EXEC_DONE has been received by the Hub.
	s1 := tap1.firstStream()
	s2 := tap2.firstStream()
	if s1 == nil || s2 == nil {
		t.Fatalf("expected captured tap streams on both sides of relay (tap1=%v, tap2=%v)", s1 != nil, s2 != nil)
	}

	var t1C2S, t1S2C, t2C2S, t2S2C []byte
	waitForCondition(t, 2*time.Second, "Tap1 and Tap2 capture identical quiescent TLS 1.3 byte streams", func() bool {
		t1C2S, t1S2C = s1.snapshot()
		t2C2S, t2S2C = s2.snapshot()
		return len(t1C2S) > 0 && len(t1S2C) > 0 &&
			len(t1C2S) == len(t2C2S) && len(t1S2C) == len(t2S2C)
	})

	// Mathematical byte-for-byte proof that gw-01's relay forwarded the entire
	// TLS 1.3 handshake + AUTH + EXEC_REQ/EXEC_STREAM/EXEC_DONE untouched
	// (no TLS termination, decryption, re-encryption, or tampering).
	if !bytes.Equal(t1C2S, t2C2S) {
		t.Fatalf("upstream wire mismatch across relay: tap1=%d bytes, tap2=%d bytes", len(t1C2S), len(t2C2S))
	}
	if !bytes.Equal(t1S2C, t2S2C) {
		t.Fatalf("downstream wire mismatch across relay: tap1=%d bytes, tap2=%d bytes", len(t1S2C), len(t2S2C))
	}

	// Verify TLS ClientHello framing (0x16 0x03 ...) and plaintext SNI extension.
	for name, c2s := range map[string][]byte{"tap1.c2s": t1C2S, "tap2.c2s": t2C2S} {
		if len(c2s) < 5 || c2s[0] != 0x16 || c2s[1] != 0x03 {
			t.Fatalf("%s does not start with TLS Handshake record (0x16 0x03): len=%d prefix=%x", name, len(c2s), c2s[:min(len(c2s), 8)])
		}
		if !bytes.Contains(c2s, []byte(testServerDNSName)) {
			t.Fatalf("%s ClientHello missing plaintext SNI %q", name, testServerDNSName)
		}
	}

	// Verify zero plaintext leakage of credentials, protocol frames, command, or output.
	forbiddenPlaintext := []string{
		dbReg.NodeID,
		dbReg.NodeSecret,
		string(protocol.TypeAuthReq),
		secretCmd,
		secretOut,
	}
	allWire := map[string][]byte{
		"tap1.c2s": t1C2S,
		"tap1.s2c": t1S2C,
		"tap2.c2s": t2C2S,
		"tap2.s2c": t2S2C,
	}
	for side, raw := range allWire {
		for _, needle := range forbiddenPlaintext {
			if bytes.Contains(raw, []byte(needle)) {
				t.Fatalf("SECURITY VIOLATION: plaintext %q leaked on wire %s", needle, side)
			}
		}
	}

	// Stop db-01 and verify clean tunnel teardown and relay byte accounting.
	dbCancel()
	dbWG.Wait()

	select {
	case <-s1.done:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Tap1 stream teardown")
	}
	select {
	case <-s2.done:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Tap2 stream teardown")
	}
	waitForCondition(t, 3*time.Second, "gwRelay ActiveConnections == 0 after db-01 closes", func() bool {
		return gwRelay.Stats().ActiveConnections == 0
	})

	finalT1C2S, finalT1S2C := s1.snapshot()
	finalT2C2S, finalT2S2C := s2.snapshot()
	if !bytes.HasPrefix(finalT1C2S, finalT2C2S) && !bytes.HasPrefix(finalT2C2S, finalT1C2S) {
		t.Fatalf("post-teardown upstream stream diverged across relay: tap1=%d tap2=%d", len(finalT1C2S), len(finalT2C2S))
	}
	if !bytes.HasPrefix(finalT2S2C, finalT1S2C) && !bytes.HasPrefix(finalT1S2C, finalT2S2C) {
		t.Fatalf("post-teardown downstream stream diverged across relay: tap1=%d tap2=%d", len(finalT1S2C), len(finalT2S2C))
	}

	finalStats := gwRelay.Stats()
	if finalStats.BytesUpstream < int64(len(t1C2S)) || finalStats.BytesDownstream < int64(len(t1S2C)) {
		t.Fatalf("relay byte counters too low: stats=%+v, want upstream>=%d downstream>=%d",
			finalStats, len(t1C2S), len(t1S2C))
	}
}

// -----------------------------------------------------------------------------
// Integration Test 2: Killing Relay Automatically Marks Downstream as relay_lost
// -----------------------------------------------------------------------------

func TestDualAgentRelay_KillRelayMarksDownstreamRelayLost(t *testing.T) {
	killOrders := []struct {
		name            string
		closeRelayFirst bool
	}{
		{name: "kill_hub_client_then_relay", closeRelayFirst: false},
		{name: "kill_relay_then_hub_client", closeRelayFirst: true},
	}

	for _, tc := range killOrders {
		t.Run(tc.name, func(t *testing.T) {
			const offlineTimeout = 200 * time.Millisecond

			env := newDualAgentTLSEnv(t, hub.Config{
				AuthTimeout:       5 * time.Second,
				HeartbeatInterval: 60 * time.Millisecond,
				OfflineTimeout:    offlineTimeout,
				SweepInterval:     25 * time.Millisecond,
			})

			gwRelay, err := relay.New(relay.Config{
				Enabled:        true,
				ListenAddr:     "127.0.0.1:0",
				ServerAddr:     env.serverAddr(),
				MaxConnections: 8,
			})
			if err != nil {
				t.Fatalf("relay.New: %v", err)
			}
			if err := gwRelay.Start(context.Background()); err != nil {
				t.Fatalf("gwRelay.Start: %v", err)
			}
			defer gwRelay.Close()

			gwReg := env.registerOnline(t, api.OnlineRegisterRequest{
				Name:            "gw-01-" + tc.name,
				ConnectMode:     protocol.ConnectModeDirect,
				RelayListenAddr: gwRelay.Addr().String(),
				InternalIP:      "10.0.0.5",
			})
			dbReg := env.registerOnline(t, api.OnlineRegisterRequest{
				Name:           "db-01-" + tc.name,
				ConnectMode:    protocol.ConnectModeRelay,
				ViaRelayNodeID: gwReg.NodeID,
				InternalIP:     "10.0.0.20",
			})

			gwCtx, gwCancel := context.WithCancel(context.Background())
			gwClient, err := client.New(client.Config{
				ServerURL:        env.directWSURL(),
				NodeID:           gwReg.NodeID,
				NodeSecret:       gwReg.NodeSecret,
				ServerPublicKeys: gwReg.ServerPublicKeys,
				ConnectMode:      protocol.ConnectModeDirect,
				RelayListenAddr:  gwRelay.Addr().String(),
				TLSConfig: &tls.Config{
					MinVersion: tls.VersionTLS13,
					RootCAs:    env.caPool,
					ServerName: testServerDNSName,
				},
				HeartbeatIntervalOverride: 50 * time.Millisecond,
				BackoffBase:               20 * time.Millisecond,
				BackoffMax:                60 * time.Millisecond,
			})
			if err != nil {
				t.Fatalf("client.New(gw-01): %v", err)
			}
			var gwWG sync.WaitGroup
			gwWG.Add(1)
			go func() {
				defer gwWG.Done()
				_ = gwClient.Run(gwCtx)
			}()
			defer func() {
				gwCancel()
				gwWG.Wait()
			}()

			dbCtx, dbCancel := context.WithCancel(context.Background())
			dbClient, err := client.New(client.Config{
				ServerURL:        "wss://" + testServerDNSName + "/api/v1/agent/ws",
				RelayViaAddr:     gwRelay.Addr().String(),
				NodeID:           dbReg.NodeID,
				NodeSecret:       dbReg.NodeSecret,
				ServerPublicKeys: dbReg.ServerPublicKeys,
				ConnectMode:      protocol.ConnectModeRelay,
				ViaRelayNodeID:   gwReg.NodeID,
				TLSConfig: &tls.Config{
					MinVersion: tls.VersionTLS13,
					RootCAs:    env.caPool,
				},
				HeartbeatIntervalOverride: 50 * time.Millisecond,
				BackoffBase:               25 * time.Millisecond,
				BackoffMax:                60 * time.Millisecond,
			})
			if err != nil {
				t.Fatalf("client.New(db-01): %v", err)
			}
			var dbWG sync.WaitGroup
			dbWG.Add(1)
			go func() {
				defer dbWG.Done()
				_ = dbClient.Run(dbCtx)
			}()
			defer func() {
				dbCancel()
				dbWG.Wait()
			}()

			// Wait for both agents online and linked in Hub topology.
			waitForCondition(t, 5*time.Second, "gw-01 and db-01 online", func() bool {
				sGW, ok1 := env.hub.GetNodeState(gwReg.NodeID)
				sDB, ok2 := env.hub.GetNodeState(dbReg.NodeID)
				return ok1 && ok2 &&
					sGW.Status == store.NodeStatusOnline &&
					sDB.Status == store.NodeStatusOnline &&
					slices.Contains(env.hub.DownstreamNodes(gwReg.NodeID), dbReg.NodeID)
			})

			// Kill the relay node (both its Hub client and its L4 Relay listener)
			// in the deterministic order under test, while leaving db-01 running.
			if tc.closeRelayFirst {
				_ = gwRelay.Close()
				// Wait for db-01's severed tunnel disconnect to reach Hub first so we
				// explicitly exercise the harder race order (downstream drops before relay).
				waitForCondition(t, 3*time.Second, "db-01 loses active connection after relay close", func() bool {
					sDB, _ := env.hub.GetNodeState(dbReg.NodeID)
					return !sDB.Connected
				})
				gwCancel()
				gwWG.Wait()
			} else {
				gwCancel()
				gwWG.Wait()
				_ = gwRelay.Close()
			}

			// Verify Hub memory state & SQLite both mark gw-01 offline and db-01 relay_lost.
			waitForCondition(t, 3*time.Second, "gw-01 offline and db-01 relay_lost in Hub and SQLite", func() bool {
				sGW, ok1 := env.hub.GetNodeState(gwReg.NodeID)
				sDB, ok2 := env.hub.GetNodeState(dbReg.NodeID)
				if !ok1 || !ok2 || sGW.Status != store.NodeStatusOffline || sDB.Status != store.NodeStatusRelayLost {
					return false
				}
				nGW, err1 := env.store.Nodes().GetByID(context.Background(), gwReg.NodeID)
				nDB, err2 := env.store.Nodes().GetByID(context.Background(), dbReg.NodeID)
				return err1 == nil && err2 == nil &&
					nGW.Status == store.NodeStatusOffline &&
					nDB.Status == store.NodeStatusRelayLost
			})

			// Verify a NodeStatusEvent transitioning db-01 to relay_lost with ViaRelayNodeID=gw-01 was emitted.
			var sawRelayLostEvent bool
			for _, ev := range env.snapshotEvents() {
				if ev.NodeID == dbReg.NodeID &&
					ev.NewStatus == store.NodeStatusRelayLost &&
					ev.ViaRelayNodeID == gwReg.NodeID {
					sawRelayLostEvent = true
					break
				}
			}
			if !sawRelayLostEvent {
				t.Fatalf("missing NodeStatusEvent{NodeID:%s, NewStatus:relay_lost, ViaRelayNodeID:%s}; events=%+v",
					dbReg.NodeID, gwReg.NodeID, env.snapshotEvents())
			}

			// Wait beyond OfflineTimeout (multiple Hub sweep cycles) while db-01
			// fails to reconnect to the dead relay, confirming db-01 stays relay_lost
			// and is never clobbered to offline.
			time.Sleep(offlineTimeout + 150*time.Millisecond)

			sDB, _ := env.hub.GetNodeState(dbReg.NodeID)
			if sDB.Status != store.NodeStatusRelayLost {
				t.Fatalf("Hub status for db-01 after sweep = %q, want %q", sDB.Status, store.NodeStatusRelayLost)
			}
			nDB, err := env.store.Nodes().GetByID(context.Background(), dbReg.NodeID)
			if err != nil {
				t.Fatalf("SQLite GetByID(db-01): %v", err)
			}
			if nDB.Status != store.NodeStatusRelayLost {
				t.Fatalf("SQLite status for db-01 after sweep = %q, want %q", nDB.Status, store.NodeStatusRelayLost)
			}
			if !strings.EqualFold(string(nDB.Status), "relay_lost") {
				t.Fatalf("unexpected persisted status: %q", nDB.Status)
			}
		})
	}
}

func TestDualAgentRelay_MultiDownstreamSimultaneousRelayLost(t *testing.T) {
	const offlineTimeout = 200 * time.Millisecond

	env := newDualAgentTLSEnv(t, hub.Config{
		AuthTimeout:       5 * time.Second,
		HeartbeatInterval: 60 * time.Millisecond,
		OfflineTimeout:    offlineTimeout,
		SweepInterval:     25 * time.Millisecond,
	})

	gwRelay, err := relay.New(relay.Config{
		Enabled:        true,
		ListenAddr:     "127.0.0.1:0",
		ServerAddr:     env.serverAddr(),
		MaxConnections: 8,
	})
	if err != nil {
		t.Fatalf("relay.New: %v", err)
	}
	if err := gwRelay.Start(context.Background()); err != nil {
		t.Fatalf("gwRelay.Start: %v", err)
	}
	defer gwRelay.Close()

	gwReg := env.registerOnline(t, api.OnlineRegisterRequest{
		Name:            "gw-multi",
		ConnectMode:     protocol.ConnectModeDirect,
		RelayListenAddr: gwRelay.Addr().String(),
		InternalIP:      "10.0.0.5",
	})
	db1Reg := env.registerOnline(t, api.OnlineRegisterRequest{
		Name:           "db-01-multi",
		ConnectMode:    protocol.ConnectModeRelay,
		ViaRelayNodeID: gwReg.NodeID,
		InternalIP:     "10.0.0.21",
	})
	db2Reg := env.registerOnline(t, api.OnlineRegisterRequest{
		Name:           "db-02-multi",
		ConnectMode:    protocol.ConnectModeRelay,
		ViaRelayNodeID: gwReg.NodeID,
		InternalIP:     "10.0.0.22",
	})

	gwCtx, gwCancel := context.WithCancel(context.Background())
	gwClient, err := client.New(client.Config{
		ServerURL:        env.directWSURL(),
		NodeID:           gwReg.NodeID,
		NodeSecret:       gwReg.NodeSecret,
		ServerPublicKeys: gwReg.ServerPublicKeys,
		ConnectMode:      protocol.ConnectModeDirect,
		RelayListenAddr:  gwRelay.Addr().String(),
		TLSConfig: &tls.Config{
			MinVersion: tls.VersionTLS13,
			RootCAs:    env.caPool,
			ServerName: testServerDNSName,
		},
		HeartbeatIntervalOverride: 50 * time.Millisecond,
		BackoffBase:               20 * time.Millisecond,
		BackoffMax:                60 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("client.New(gw): %v", err)
	}
	var gwWG sync.WaitGroup
	gwWG.Add(1)
	go func() {
		defer gwWG.Done()
		_ = gwClient.Run(gwCtx)
	}()
	defer func() {
		gwCancel()
		gwWG.Wait()
	}()

	startDownstream := func(reg api.OnlineRegisterResponse) (context.CancelFunc, *sync.WaitGroup) {
		ctx, cancel := context.WithCancel(context.Background())
		c, err := client.New(client.Config{
			ServerURL:        "wss://" + testServerDNSName + "/api/v1/agent/ws",
			RelayViaAddr:     gwRelay.Addr().String(),
			NodeID:           reg.NodeID,
			NodeSecret:       reg.NodeSecret,
			ServerPublicKeys: reg.ServerPublicKeys,
			ConnectMode:      protocol.ConnectModeRelay,
			ViaRelayNodeID:   gwReg.NodeID,
			TLSConfig: &tls.Config{
				MinVersion: tls.VersionTLS13,
				RootCAs:    env.caPool,
			},
			HeartbeatIntervalOverride: 50 * time.Millisecond,
			BackoffBase:               25 * time.Millisecond,
			BackoffMax:                60 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("client.New(%s): %v", reg.Name, err)
		}
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = c.Run(ctx)
		}()
		return cancel, &wg
	}

	db1Cancel, db1WG := startDownstream(db1Reg)
	defer func() { db1Cancel(); db1WG.Wait() }()
	db2Cancel, db2WG := startDownstream(db2Reg)
	defer func() { db2Cancel(); db2WG.Wait() }()

	waitForCondition(t, 5*time.Second, "gw-multi, db-01, db-02 all online through relay", func() bool {
		sGW, ok0 := env.hub.GetNodeState(gwReg.NodeID)
		s1, ok1 := env.hub.GetNodeState(db1Reg.NodeID)
		s2, ok2 := env.hub.GetNodeState(db2Reg.NodeID)
		downs := env.hub.DownstreamNodes(gwReg.NodeID)
		return ok0 && ok1 && ok2 &&
			sGW.Status == store.NodeStatusOnline &&
			s1.Status == store.NodeStatusOnline &&
			s2.Status == store.NodeStatusOnline &&
			slices.Contains(downs, db1Reg.NodeID) &&
			slices.Contains(downs, db2Reg.NodeID) &&
			gwRelay.Stats().ActiveConnections >= 2
	})

	// Kill relay node (client + relay listener); both downstream nodes must become relay_lost.
	gwCancel()
	gwWG.Wait()
	_ = gwRelay.Close()

	waitForCondition(t, 3*time.Second, "both db-01 and db-02 marked relay_lost in Hub and SQLite", func() bool {
		s1, ok1 := env.hub.GetNodeState(db1Reg.NodeID)
		s2, ok2 := env.hub.GetNodeState(db2Reg.NodeID)
		if !ok1 || !ok2 || s1.Status != store.NodeStatusRelayLost || s2.Status != store.NodeStatusRelayLost {
			return false
		}
		n1, err1 := env.store.Nodes().GetByID(context.Background(), db1Reg.NodeID)
		n2, err2 := env.store.Nodes().GetByID(context.Background(), db2Reg.NodeID)
		return err1 == nil && err2 == nil &&
			n1.Status == store.NodeStatusRelayLost &&
			n2.Status == store.NodeStatusRelayLost
	})
}

func waitForCondition(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out after %v waiting for: %s", timeout, desc)
}
