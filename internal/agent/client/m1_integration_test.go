package client_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/OOKAMISAMA/APIS/internal/agent/client"
	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/api"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

type m1Env struct {
	store  *store.SQLiteStore
	hub    *hub.Hub
	regSvc *api.RegistrationService
	mux    *http.ServeMux
	server *httptest.Server
}

func newM1Env(t *testing.T, hubCfg hub.Config, regCfg api.RegisterConfig) *m1Env {
	t.Helper()

	dbPath := filepath.Join(t.TempDir(), "apis_m1.db")
	st, err := store.OpenSQLite(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("open sqlite (%s): %v", dbPath, err)
	}

	h, err := hub.New(st, hubCfg)
	if err != nil {
		_ = st.Close()
		t.Fatalf("hub.New: %v", err)
	}

	if len(regCfg.ServerPublicKeys) == 0 {
		regCfg.ServerPublicKeys = []string{h.ServerPublicKeyBase64()}
	}
	regSvc, err := api.NewRegistrationService(st, h, regCfg)
	if err != nil {
		_ = h.Close()
		_ = st.Close()
		t.Fatalf("api.NewRegistrationService: %v", err)
	}

	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	regSvc.RegisterRoutes(mux)

	ts := httptest.NewServer(mux)
	t.Cleanup(func() {
		_ = h.Close()
		ts.Close()
		_ = st.Close()
	})

	return &m1Env{
		store:  st,
		hub:    h,
		regSvc: regSvc,
		mux:    mux,
		server: ts,
	}
}

func (e *m1Env) wsURL() string {
	return "ws" + strings.TrimPrefix(e.server.URL, "http") + "/api/v1/agent/ws"
}

func (e *m1Env) registerOnlineHTTP(t *testing.T, req api.OnlineRegisterRequest) api.OnlineRegisterResponse {
	t.Helper()

	tokResp, err := http.Post(e.server.URL+"/api/v1/register-tokens", "application/json", nil)
	if err != nil {
		t.Fatalf("POST /api/v1/register-tokens: %v", err)
	}
	defer tokResp.Body.Close()
	if tokResp.StatusCode != http.StatusCreated {
		t.Fatalf("issue token status = %d, want 201", tokResp.StatusCode)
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
	regResp, err := http.Post(e.server.URL+"/api/v1/agent/register", "application/json", bytes.NewReader(body))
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

type syncWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

func waitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out after %v waiting for: %s", timeout, desc)
}

// tcpTunnel is a local controllable L4 TCP proxy used to simulate clean
// mid-command network drops and recoveries without stopping client.Client.Run.
type tcpTunnel struct {
	targetAddr string
	ln         net.Listener

	mu     sync.Mutex
	down   bool
	conns  map[net.Conn]struct{}
	closed bool
}

func newTCPTunnel(t *testing.T, targetAddr string) *tcpTunnel {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen tcp tunnel: %v", err)
	}
	tun := &tcpTunnel{
		targetAddr: targetAddr,
		ln:         ln,
		conns:      make(map[net.Conn]struct{}),
	}
	go tun.acceptLoop()
	t.Cleanup(func() { tun.Close() })
	return tun
}

func (tun *tcpTunnel) Addr() string { return tun.ln.Addr().String() }

func (tun *tcpTunnel) SetDown(down bool) {
	tun.mu.Lock()
	tun.down = down
	var toClose []net.Conn
	if down {
		for c := range tun.conns {
			toClose = append(toClose, c)
		}
	}
	tun.mu.Unlock()
	for _, c := range toClose {
		_ = c.Close()
	}
}

func (tun *tcpTunnel) Close() {
	tun.mu.Lock()
	if tun.closed {
		tun.mu.Unlock()
		return
	}
	tun.closed = true
	var toClose []net.Conn
	for c := range tun.conns {
		toClose = append(toClose, c)
	}
	tun.mu.Unlock()
	_ = tun.ln.Close()
	for _, c := range toClose {
		_ = c.Close()
	}
}

func (tun *tcpTunnel) acceptLoop() {
	for {
		inConn, err := tun.ln.Accept()
		if err != nil {
			return
		}
		tun.mu.Lock()
		if tun.down || tun.closed {
			tun.mu.Unlock()
			_ = inConn.Close()
			continue
		}
		tun.conns[inConn] = struct{}{}
		tun.mu.Unlock()

		go tun.pipe(inConn)
	}
}

func (tun *tcpTunnel) pipe(inConn net.Conn) {
	outConn, err := net.DialTimeout("tcp", tun.targetAddr, 2*time.Second)
	if err != nil {
		tun.untrack(inConn)
		_ = inConn.Close()
		return
	}
	tun.mu.Lock()
	if tun.down || tun.closed {
		tun.mu.Unlock()
		tun.untrack(inConn)
		_ = inConn.Close()
		_ = outConn.Close()
		return
	}
	tun.conns[outConn] = struct{}{}
	tun.mu.Unlock()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(outConn, inConn)
		_ = outConn.Close()
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(inConn, outConn)
		_ = inConn.Close()
	}()
	wg.Wait()
	tun.untrack(inConn)
	tun.untrack(outConn)
}

func (tun *tcpTunnel) untrack(c net.Conn) {
	tun.mu.Lock()
	delete(tun.conns, c)
	tun.mu.Unlock()
}

// -----------------------------------------------------------------------------
// 1. 50 Concurrent Virtual Agents (Direct + Relay-Downstream) with Real Client
// -----------------------------------------------------------------------------

func TestM1_50ConcurrentVirtualAgents_DirectAndRelay_ExecAndHeartbeat(t *testing.T) {
	env := newM1Env(t, hub.Config{
		AuthTimeout:       5 * time.Second,
		HeartbeatInterval: 1 * time.Second,
		OfflineTimeout:    10 * time.Second,
		SweepInterval:     100 * time.Millisecond,
	}, api.RegisterConfig{})

	const (
		relayCount      = 2
		perRelayDown    = 9
		directCount     = 30
		totalAgentCount = relayCount + relayCount*perRelayDown + directCount // 50
	)

	type agentSpec struct {
		nodeID     string
		nodeSecret string
		mode       protocol.ConnectMode
		viaRelay   string
		relayAddr  string
	}

	specs := make([]agentSpec, 0, totalAgentCount)

	// Register 2 relay nodes first (FK constraint requires relay nodes to exist before downstream nodes).
	relayIDs := make([]string, 0, relayCount)
	for i := 0; i < relayCount; i++ {
		relayAddr := fmt.Sprintf("10.20.0.%d:9443", i+1)
		reg := env.registerOnlineHTTP(t, api.OnlineRegisterRequest{
			Name:            fmt.Sprintf("gw-%02d", i+1),
			ConnectMode:     protocol.ConnectModeDirect,
			RelayListenAddr: relayAddr,
			InternalIP:      fmt.Sprintf("10.20.0.%d", i+1),
			OSInfo:          "Debian 12",
			Arch:            "amd64",
		})
		relayIDs = append(relayIDs, reg.NodeID)
		specs = append(specs, agentSpec{
			nodeID:     reg.NodeID,
			nodeSecret: reg.NodeSecret,
			mode:       protocol.ConnectModeDirect,
			relayAddr:  relayAddr,
		})
	}

	// Register 18 relay-downstream + 30 direct nodes concurrently!
	var (
		regMu sync.Mutex
		regWG sync.WaitGroup
	)
	for rIdx, rID := range relayIDs {
		for j := 0; j < perRelayDown; j++ {
			rIdx, rID, j := rIdx, rID, j
			regWG.Add(1)
			go func() {
				defer regWG.Done()
				reg := env.registerOnlineHTTP(t, api.OnlineRegisterRequest{
					Name:           fmt.Sprintf("db-r%d-%02d", rIdx+1, j+1),
					ConnectMode:    protocol.ConnectModeRelay,
					ViaRelayNodeID: rID,
					InternalIP:     fmt.Sprintf("10.20.%d.%d", rIdx+1, j+10),
					OSInfo:         "Ubuntu 24.04",
					Arch:           "arm64",
				})
				regMu.Lock()
				specs = append(specs, agentSpec{
					nodeID:     reg.NodeID,
					nodeSecret: reg.NodeSecret,
					mode:       protocol.ConnectModeRelay,
					viaRelay:   rID,
				})
				regMu.Unlock()
			}()
		}
	}
	for i := 0; i < directCount; i++ {
		i := i
		regWG.Add(1)
		go func() {
			defer regWG.Done()
			reg := env.registerOnlineHTTP(t, api.OnlineRegisterRequest{
				Name:        fmt.Sprintf("app-%02d", i+1),
				ConnectMode: protocol.ConnectModeDirect,
				InternalIP:  fmt.Sprintf("10.30.0.%d", i+1),
				OSInfo:      "Alpine 3.20",
				Arch:        "amd64",
			})
			regMu.Lock()
			specs = append(specs, agentSpec{
				nodeID:     reg.NodeID,
				nodeSecret: reg.NodeSecret,
				mode:       protocol.ConnectModeDirect,
			})
			regMu.Unlock()
		}()
	}
	regWG.Wait()

	if len(specs) != totalAgentCount {
		t.Fatalf("registered %d agents, want %d", len(specs), totalAgentCount)
	}

	// Verify NO plaintext node_secret is ever stored in SQLite.
	for _, sp := range specs {
		dbNode, err := env.store.Nodes().GetByID(context.Background(), sp.nodeID)
		if err != nil {
			t.Fatalf("get node %s: %v", sp.nodeID, err)
		}
		if dbNode.SecretHash == sp.nodeSecret || strings.Contains(dbNode.SecretHash, sp.nodeSecret) {
			t.Fatalf("security violation: plaintext secret stored for %s", sp.nodeID)
		}
		if !store.VerifyNodeSecret(sp.nodeSecret, dbNode.SecretHash) {
			t.Fatalf("stored hash failed verification for %s", sp.nodeID)
		}
	}

	// Connect all 50 real client.Client instances concurrently.
	runCtx, runCancel := context.WithCancel(context.Background())
	var runWG sync.WaitGroup
	defer func() {
		runCancel()
		runWG.Wait()
	}()

	for idx, sp := range specs {
		idx, sp := idx, sp
		var c *client.Client
		var err error
		c, err = client.New(client.Config{
			ServerURL:                 env.wsURL(),
			AllowInsecureTransport:    true,
			NodeID:                    sp.nodeID,
			NodeSecret:                sp.nodeSecret,
			ServerPublicKeys:          []string{env.hub.ServerPublicKeyBase64()},
			AgentVersion:              "1.0.0-m1",
			OSInfo:                    "linux",
			Arch:                      "amd64",
			ConnectMode:               sp.mode,
			ViaRelayNodeID:            sp.viaRelay,
			RelayListenAddr:           sp.relayAddr,
			// Align with hub.Config.HeartbeatInterval (1s) so 50 concurrent agents
			// under -race do not saturate SQLite's single writer connection with 600+
			// heartbeats/sec and trip client half-open detection mid-command.
			// Client still sends an initial heartbeat immediately upon AUTH_ACK.
			HeartbeatIntervalOverride: 1 * time.Second,
			BackoffBase:               20 * time.Millisecond,
			BackoffMax:                100 * time.Millisecond,
			MetricsProvider: func(ctx context.Context) client.Metrics {
				return client.Metrics{
					CPUPct:    float64(10 + idx%50),
					MemPct:    float64(30 + idx%40),
					DiskPct:   25.0,
					Load1m:    0.42,
					UptimeSec: int64(1000 + idx),
				}
			},
			OnExecReq: func(ctx context.Context, req protocol.ExecReqPayload) {
				_ = c.SendExecStream(ctx, protocol.ExecStreamPayload{
					TaskID: req.TaskID,
					Seq:    1,
					Stream: protocol.StreamStdout,
					Chunk:  fmt.Sprintf("stdout:%s:%s\n", sp.nodeID, req.Command),
				})
				_ = c.SendExecStream(ctx, protocol.ExecStreamPayload{
					TaskID: req.TaskID,
					Seq:    2,
					Stream: protocol.StreamStderr,
					Chunk:  fmt.Sprintf("stderr:%s\n", sp.nodeID),
				})
				_ = c.SendExecDone(ctx, protocol.ExecDonePayload{
					TaskID:     req.TaskID,
					ExitCode:   0,
					Status:     protocol.ExecStatusCompleted,
					DurationMS: 7,
				})
			},
		})
		if err != nil {
			t.Fatalf("client.New(%s): %v", sp.nodeID, err)
		}
		runWG.Add(1)
		go func() {
			defer runWG.Done()
			_ = c.Run(runCtx)
		}()
	}

	// Wait until all 50 agents are online and have delivered at least one heartbeat.
	waitUntil(t, 10*time.Second, "all 50 agents online with heartbeats", func() bool {
		states := env.hub.ListNodeStates()
		if len(states) != totalAgentCount {
			return false
		}
		for _, s := range states {
			if s.Status != store.NodeStatusOnline || s.Metrics == nil {
				return false
			}
		}
		return true
	})

	// Concurrently dispatch EXEC_REQ to all 50 agents and verify EXEC_STREAM + EXEC_DONE.
	var (
		execWG    sync.WaitGroup
		completed atomic.Int32
	)
	for i, sp := range specs {
		i, sp := i, sp
		execWG.Add(1)
		go func() {
			defer execWG.Done()
			var (
				mu     sync.Mutex
				chunks []protocol.ExecStreamPayload
			)
			cmd := fmt.Sprintf("echo ping-%02d", i)
			handle, err := env.hub.DispatchCommand(context.Background(), sp.nodeID, protocol.ExecReqPayload{
				TaskID:  fmt.Sprintf("m1-task-%02d", i),
				Command: cmd,
			}, hub.TaskHandler{
				OnStream: func(p protocol.ExecStreamPayload) {
					mu.Lock()
					chunks = append(chunks, p)
					mu.Unlock()
				},
			})
			if err != nil {
				t.Errorf("DispatchCommand(%s): %v", sp.nodeID, err)
				return
			}
			waitCtx, waitCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer waitCancel()
			res, err := handle.Wait(waitCtx)
			if err != nil {
				t.Errorf("Wait(%s): %v", sp.nodeID, err)
				return
			}
			if res.Status != string(protocol.ExecStatusCompleted) || res.ExitCode != 0 {
				t.Errorf("unexpected result for %s: %+v", sp.nodeID, res)
				return
			}
			mu.Lock()
			gotChunks := append([]protocol.ExecStreamPayload(nil), chunks...)
			mu.Unlock()
			if len(gotChunks) != 2 {
				t.Errorf("node %s: got %d stream chunks, want 2", sp.nodeID, len(gotChunks))
				return
			}
			wantOut := fmt.Sprintf("stdout:%s:%s\n", sp.nodeID, cmd)
			if gotChunks[0].Stream != protocol.StreamStdout || gotChunks[0].Chunk != wantOut {
				t.Errorf("node %s: chunk[0]=%+v, want stdout %q", sp.nodeID, gotChunks[0], wantOut)
				return
			}
			completed.Add(1)
		}()
	}
	execWG.Wait()

	if completed.Load() != totalAgentCount {
		t.Fatalf("completed = %d, want %d", completed.Load(), totalAgentCount)
	}
}

// -----------------------------------------------------------------------------
// 2. Heartbeat Timeout (3 Missed Cycles -> Offline)
// -----------------------------------------------------------------------------

func TestM1_HeartbeatTimeout_TransitionsToOffline(t *testing.T) {
	const (
		hbInterval     = 60 * time.Millisecond
		offlineTimeout = 180 * time.Millisecond // 3 heartbeat cycles
	)

	var (
		evMu   sync.Mutex
		events []hub.NodeStatusEvent
	)

	env := newM1Env(t, hub.Config{
		HeartbeatInterval: hbInterval,
		OfflineTimeout:    offlineTimeout,
		SweepInterval:     25 * time.Millisecond,
		OnNodeStatus: func(ev hub.NodeStatusEvent) {
			evMu.Lock()
			events = append(events, ev)
			evMu.Unlock()
		},
	}, api.RegisterConfig{})

	reg := env.registerOnlineHTTP(t, api.OnlineRegisterRequest{Name: "hb-timeout-node"})

	// Connect via raw WSS so we send 1 heartbeat and then stop heartbeats cleanly
	// without client auto-reconnecting before we observe the offline state.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	conn, _, err := websocket.Dial(ctx, env.wsURL(), nil)
	if err != nil {
		t.Fatalf("dial ws: %v", err)
	}
	defer conn.CloseNow()

	authRawWSS := func(conn *websocket.Conn, nodeID, nodeSecret string, meta protocol.AgentMeta) {
		clientNonce, err := protocol.GenerateNonceHex()
		if err != nil {
			t.Fatalf("generate client nonce: %v", err)
		}
		helloEnv, _ := protocol.NewEnvelope("hello-1", protocol.TypeAuthHello, time.Now().UnixMilli(), protocol.AuthHelloPayload{
			NodeID:      nodeID,
			ClientNonce: clientNonce,
			AgentMeta:   meta,
			ProtocolVer: protocol.AuthProtocolV2,
		})
		helloRaw, _ := protocol.MarshalEnvelope(helloEnv)
		if err := conn.Write(ctx, websocket.MessageText, helloRaw); err != nil {
			t.Fatalf("write AUTH_HELLO: %v", err)
		}
		_, chRaw, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("read AUTH_CHALLENGE: %v", err)
		}
		chEnv, err := protocol.UnmarshalEnvelope(chRaw)
		if err != nil || chEnv.Type != protocol.TypeAuthChallenge {
			t.Fatalf("expected AUTH_CHALLENGE, got %v err=%v", chEnv, err)
		}
		var ch protocol.AuthChallengePayload
		if err := chEnv.DecodePayload(&ch); err != nil {
			t.Fatalf("decode AUTH_CHALLENGE: %v", err)
		}
		key, err := protocol.DeriveAuthKey(nodeSecret)
		if err != nil {
			t.Fatalf("derive auth key: %v", err)
		}
		if !protocol.VerifyServerProof(key, nodeID, clientNonce, ch.ServerNonce, ch.ServerTime, ch.ServerProof) {
			t.Fatalf("server_proof mismatch")
		}
		clientProof := protocol.ComputeClientProof(key, nodeID, clientNonce, ch.ServerNonce, ch.ServerTime)
		authEnv, _ := protocol.NewEnvelope("auth-1", protocol.TypeAuthReq, time.Now().UnixMilli(), protocol.AuthReqPayload{
			NodeID:      nodeID,
			ClientProof: clientProof,
		})
		authRaw, _ := protocol.MarshalEnvelope(authEnv)
		if err := conn.Write(ctx, websocket.MessageText, authRaw); err != nil {
			t.Fatalf("write AUTH_REQ: %v", err)
		}
		if _, _, err := conn.Read(ctx); err != nil {
			t.Fatalf("read AUTH_ACK: %v", err)
		}
	}

	authRawWSS(conn, reg.NodeID, reg.NodeSecret, protocol.AgentMeta{
		ConnectMode: protocol.ConnectModeDirect,
	})

	// Send one heartbeat and consume HEARTBEAT_ACK.
	hbEnv, _ := protocol.NewEnvelope("hb-1", protocol.TypeHeartbeat, time.Now().UnixMilli(), protocol.HeartbeatPayload{
		CPUPct: 15.5,
	})
	hbRaw, _ := protocol.MarshalEnvelope(hbEnv)
	if err := conn.Write(ctx, websocket.MessageText, hbRaw); err != nil {
		t.Fatalf("write HEARTBEAT: %v", err)
	}
	_, ackRaw, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read HEARTBEAT_ACK: %v", err)
	}
	ackEnv, err := protocol.UnmarshalEnvelope(ackRaw)
	if err != nil || ackEnv.Type != protocol.TypeHeartbeatAck {
		t.Fatalf("expected HEARTBEAT_ACK, got %v err=%v", ackEnv, err)
	}

	// Stop sending heartbeats while keeping the TCP socket open.
	// Wait for 3 missed cycles (> 180ms) -> Hub transitions node to offline in both memory & SQLite,
	// and emits the heartbeat_timeout NodeStatusEvent.
	waitUntil(t, 2*time.Second, "node transitions to offline in Hub and SQLite after 3 missed heartbeat cycles", func() bool {
		st, ok := env.hub.GetNodeState(reg.NodeID)
		if !ok || st.Status != store.NodeStatusOffline {
			return false
		}
		dbNode, err := env.store.Nodes().GetByID(ctx, reg.NodeID)
		if err != nil || dbNode.Status != store.NodeStatusOffline {
			return false
		}
		evMu.Lock()
		defer evMu.Unlock()
		for _, ev := range events {
			if ev.NodeID == reg.NodeID && ev.NewStatus == store.NodeStatusOffline && ev.Reason == "heartbeat_timeout" {
				return true
			}
		}
		return false
	})
}

// -----------------------------------------------------------------------------
// 3. relay_lost State Linkage (Hub + SQLite, Not Clobbered to offline)
// -----------------------------------------------------------------------------

func TestM1_RelayLostStateLinkage_HubAndSQLite(t *testing.T) {
	var (
		evMu   sync.Mutex
		events []hub.NodeStatusEvent
	)

	env := newM1Env(t, hub.Config{
		HeartbeatInterval: 100 * time.Millisecond,
		OfflineTimeout:    500 * time.Millisecond,
		SweepInterval:     30 * time.Millisecond,
		OnNodeStatus: func(ev hub.NodeStatusEvent) {
			evMu.Lock()
			events = append(events, ev)
			evMu.Unlock()
		},
	}, api.RegisterConfig{})

	gwReg := env.registerOnlineHTTP(t, api.OnlineRegisterRequest{
		Name:            "gw-01",
		ConnectMode:     protocol.ConnectModeDirect,
		RelayListenAddr: "10.0.0.5:9443",
	})
	db1Reg := env.registerOnlineHTTP(t, api.OnlineRegisterRequest{
		Name:           "db-01",
		ConnectMode:    protocol.ConnectModeRelay,
		ViaRelayNodeID: gwReg.NodeID,
	})
	db2Reg := env.registerOnlineHTTP(t, api.OnlineRegisterRequest{
		Name:           "db-02",
		ConnectMode:    protocol.ConnectModeRelay,
		ViaRelayNodeID: gwReg.NodeID,
	})

	// Connect gw-01 through a controllable tunnel & raw WS (so we can trigger exact heartbeat timeout),
	// and connect db-01 & db-02 using real client.Client instances.
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()

	gwConn, _, err := websocket.Dial(ctx, env.wsURL(), nil)
	if err != nil {
		t.Fatalf("dial gw-01: %v", err)
	}
	defer gwConn.CloseNow()

	gwNonce, err := protocol.GenerateNonceHex()
	if err != nil {
		t.Fatalf("generate gw nonce: %v", err)
	}
	gwHello, _ := protocol.NewEnvelope("gw-hello", protocol.TypeAuthHello, time.Now().UnixMilli(), protocol.AuthHelloPayload{
		NodeID:      gwReg.NodeID,
		ClientNonce: gwNonce,
		AgentMeta: protocol.AgentMeta{
			ConnectMode:     protocol.ConnectModeDirect,
			RelayListenAddr: "10.0.0.5:9443",
		},
		ProtocolVer: protocol.AuthProtocolV2,
	})
	gwHelloRaw, _ := protocol.MarshalEnvelope(gwHello)
	if err := gwConn.Write(ctx, websocket.MessageText, gwHelloRaw); err != nil {
		t.Fatalf("write gw AUTH_HELLO: %v", err)
	}
	_, gwChRaw, err := gwConn.Read(ctx)
	if err != nil {
		t.Fatalf("read gw AUTH_CHALLENGE: %v", err)
	}
	gwChEnv, err := protocol.UnmarshalEnvelope(gwChRaw)
	if err != nil || gwChEnv.Type != protocol.TypeAuthChallenge {
		t.Fatalf("expected gw AUTH_CHALLENGE, got %v err=%v", gwChEnv, err)
	}
	var gwCh protocol.AuthChallengePayload
	if err := gwChEnv.DecodePayload(&gwCh); err != nil {
		t.Fatalf("decode gw AUTH_CHALLENGE: %v", err)
	}
	gwKey, err := protocol.DeriveAuthKey(gwReg.NodeSecret)
	if err != nil {
		t.Fatalf("derive gw key: %v", err)
	}
	if !protocol.VerifyServerProof(gwKey, gwReg.NodeID, gwNonce, gwCh.ServerNonce, gwCh.ServerTime, gwCh.ServerProof) {
		t.Fatalf("gw server_proof mismatch")
	}
	gwAuth, _ := protocol.NewEnvelope("gw-auth", protocol.TypeAuthReq, time.Now().UnixMilli(), protocol.AuthReqPayload{
		NodeID:      gwReg.NodeID,
		ClientProof: protocol.ComputeClientProof(gwKey, gwReg.NodeID, gwNonce, gwCh.ServerNonce, gwCh.ServerTime),
	})
	gwAuthRaw, _ := protocol.MarshalEnvelope(gwAuth)
	if err := gwConn.Write(ctx, websocket.MessageText, gwAuthRaw); err != nil {
		t.Fatalf("write gw AUTH_REQ: %v", err)
	}
	if _, _, err := gwConn.Read(ctx); err != nil {
		t.Fatalf("read gw AUTH_ACK: %v", err)
	}

	db1Ctx, db1Cancel := context.WithCancel(context.Background())
	db2Ctx, db2Cancel := context.WithCancel(context.Background())
	var dbWG sync.WaitGroup
	defer func() {
		db1Cancel()
		db2Cancel()
		dbWG.Wait()
	}()

	startDownstream := func(cCtx context.Context, reg api.OnlineRegisterResponse) {
		c, err := client.New(client.Config{
			ServerURL:                 env.wsURL(),
			AllowInsecureTransport:    true,
			NodeID:                    reg.NodeID,
			NodeSecret:                reg.NodeSecret,
			ServerPublicKeys:          reg.ServerPublicKeys,
			ConnectMode:               protocol.ConnectModeRelay,
			ViaRelayNodeID:            gwReg.NodeID,
			HeartbeatIntervalOverride: 50 * time.Millisecond,
			BackoffBase:               20 * time.Millisecond,
			BackoffMax:                50 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("client.New(%s): %v", reg.NodeID, err)
		}
		dbWG.Add(1)
		go func() {
			defer dbWG.Done()
			_ = c.Run(cCtx)
		}()
	}

	// Keep gw-01 alive with heartbeats while db-01 & db-02 connect under heavy -race load.
	stopGWHB := make(chan struct{})
	gwHBDone := make(chan struct{})
	go func() {
		defer close(gwHBDone)
		tk := time.NewTicker(80 * time.Millisecond)
		defer tk.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-stopGWHB:
				return
			case <-tk.C:
				hbEnv, _ := protocol.NewEnvelope("gw-hb", protocol.TypeHeartbeat, time.Now().UnixMilli(), protocol.HeartbeatPayload{CPUPct: 1})
				raw, _ := protocol.MarshalEnvelope(hbEnv)
				if err := gwConn.Write(ctx, websocket.MessageText, raw); err != nil {
					return
				}
			}
		}
	}()
	defer func() {
		select {
		case <-stopGWHB:
		default:
			close(stopGWHB)
		}
		<-gwHBDone
	}()

	startDownstream(db1Ctx, db1Reg)
	startDownstream(db2Ctx, db2Reg)

	waitUntil(t, 5*time.Second, "gw-01, db-01, db-02 online", func() bool {
		sGW, _ := env.hub.GetNodeState(gwReg.NodeID)
		s1, _ := env.hub.GetNodeState(db1Reg.NodeID)
		s2, _ := env.hub.GetNodeState(db2Reg.NodeID)
		return sGW.Status == store.NodeStatusOnline &&
			s1.Status == store.NodeStatusOnline &&
			s2.Status == store.NodeStatusOnline
	})

	if downs := env.hub.DownstreamNodes(gwReg.NodeID); len(downs) != 2 {
		t.Fatalf("DownstreamNodes(%s) = %v, want 2 nodes", gwReg.NodeID, downs)
	}

	// gw-01 stops heartbeating -> transitions to offline -> db-01 & db-02 immediately become relay_lost in Hub & SQLite.
	close(stopGWHB)
	<-gwHBDone
	waitUntil(t, 5*time.Second, "gw-01 offline and db-01/db-02 relay_lost in Hub and SQLite", func() bool {
		sGW, _ := env.hub.GetNodeState(gwReg.NodeID)
		s1, _ := env.hub.GetNodeState(db1Reg.NodeID)
		s2, _ := env.hub.GetNodeState(db2Reg.NodeID)
		if sGW.Status != store.NodeStatusOffline || s1.Status != store.NodeStatusRelayLost || s2.Status != store.NodeStatusRelayLost {
			return false
		}
		n1, err1 := env.store.Nodes().GetByID(context.Background(), db1Reg.NodeID)
		n2, err2 := env.store.Nodes().GetByID(context.Background(), db2Reg.NodeID)
		return err1 == nil && err2 == nil && n1.Status == store.NodeStatusRelayLost && n2.Status == store.NodeStatusRelayLost
	})

	// Now drop db-01's connection while gw-01 is offline -> MUST stay relay_lost (never clobbered to offline).
	db1Cancel()
	time.Sleep(120 * time.Millisecond)

	for _, id := range []string{db1Reg.NodeID, db2Reg.NodeID} {
		st, _ := env.hub.GetNodeState(id)
		if st.Status != store.NodeStatusRelayLost {
			t.Fatalf("Hub status for %s = %q, want %q", id, st.Status, store.NodeStatusRelayLost)
		}
		dbNode, err := env.store.Nodes().GetByID(context.Background(), id)
		if err != nil {
			t.Fatalf("SQLite GetByID(%s): %v", id, err)
		}
		if dbNode.Status != store.NodeStatusRelayLost {
			t.Fatalf("SQLite status for %s = %q, want %q", id, dbNode.Status, store.NodeStatusRelayLost)
		}
	}

	evMu.Lock()
	var saw1, saw2 bool
	for _, ev := range events {
		if ev.NodeID == db1Reg.NodeID && ev.NewStatus == store.NodeStatusRelayLost {
			saw1 = true
		}
		if ev.NodeID == db2Reg.NodeID && ev.NewStatus == store.NodeStatusRelayLost {
			saw2 = true
		}
	}
	evMu.Unlock()
	if !saw1 || !saw2 {
		t.Fatalf("missing relay_lost events: db1=%v db2=%v", saw1, saw2)
	}
}

// -----------------------------------------------------------------------------
// 4. Token Security, Offline config.yaml Auth, and Live Revocation -> ERR_REVOKED
// -----------------------------------------------------------------------------

func TestM1_TokenSecurity_OfflineConfig_And_LiveRevocation(t *testing.T) {
	var clockMu sync.Mutex
	now := time.Date(2026, 11, 26, 15, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	env := newM1Env(t, hub.Config{
		HeartbeatInterval: 1 * time.Second,
		OfflineTimeout:    5 * time.Second,
		SweepInterval:     50 * time.Millisecond,
	}, api.RegisterConfig{
		TokenTTL:               15 * time.Minute,
		AllowInsecureTransport: true,
		Now:                    clock,
	})

	// 4a. Concurrent race on a single register_token: strictly 1 succeeds, 19 rejected.
	tok, err := env.regSvc.IssueRegisterToken(context.Background())
	if err != nil {
		t.Fatalf("IssueRegisterToken: %v", err)
	}
	const racers = 20
	var (
		raceWG   sync.WaitGroup
		okCount  atomic.Int32
		rejCount atomic.Int32
		startCh  = make(chan struct{})
	)
	for i := 0; i < racers; i++ {
		i := i
		raceWG.Add(1)
		go func() {
			defer raceWG.Done()
			<-startCh
			body, _ := json.Marshal(api.OnlineRegisterRequest{
				RegisterToken: tok.RegisterToken,
				Name:          fmt.Sprintf("racer-%02d", i),
			})
			resp, err := http.Post(env.server.URL+"/api/v1/agent/register", "application/json", bytes.NewReader(body))
			if err != nil {
				t.Errorf("post register: %v", err)
				return
			}
			resp.Body.Close()
			switch resp.StatusCode {
			case http.StatusCreated:
				okCount.Add(1)
			case http.StatusUnauthorized:
				rejCount.Add(1)
			default:
				t.Errorf("unexpected status %d", resp.StatusCode)
			}
		}()
	}
	close(startCh)
	raceWG.Wait()
	if okCount.Load() != 1 || rejCount.Load() != racers-1 {
		t.Fatalf("concurrent token race: ok=%d rejected=%d, want 1 and %d", okCount.Load(), rejCount.Load(), racers-1)
	}

	// 4b. Expired register_token is rejected.
	expTok, err := env.regSvc.IssueRegisterToken(context.Background())
	if err != nil {
		t.Fatalf("IssueRegisterToken(exp): %v", err)
	}
	advance(15*time.Minute + time.Second)
	expBody, _ := json.Marshal(api.OnlineRegisterRequest{
		RegisterToken: expTok.RegisterToken,
		Name:          "expired-agent",
	})
	expResp, err := http.Post(env.server.URL+"/api/v1/agent/register", "application/json", bytes.NewReader(expBody))
	if err != nil {
		t.Fatalf("post expired register: %v", err)
	}
	expResp.Body.Close()
	if expResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expired token status = %d, want 401", expResp.StatusCode)
	}

	// 4c. Offline pre-generated config.yaml works for real client.Client auth.
	offBody, _ := json.Marshal(api.OfflineNodeRequest{
		Name:      "offline-node-1",
		ServerURL: env.wsURL(),
	})
	offResp, err := http.Post(env.server.URL+"/api/v1/nodes/offline", "application/json", bytes.NewReader(offBody))
	if err != nil {
		t.Fatalf("POST /api/v1/nodes/offline: %v", err)
	}
	defer offResp.Body.Close()
	if offResp.StatusCode != http.StatusCreated {
		t.Fatalf("offline create status = %d, want 201", offResp.StatusCode)
	}
	var offOut api.OfflineNodeResponse
	if err := json.NewDecoder(offResp.Body).Decode(&offOut); err != nil {
		t.Fatalf("decode offline resp: %v", err)
	}

	// Parse credentials directly from generated config.yaml to prove it is valid & usable.
	parsedURL, parsedID, parsedSecret, parsedPubKeys := parseSimpleConfigYAML(t, offOut.ConfigYAML)
	if parsedID != offOut.NodeID || parsedSecret != offOut.NodeSecret || parsedURL != env.wsURL() {
		t.Fatalf("config.yaml mismatch: url=%q id=%q secret_match=%v", parsedURL, parsedID, parsedSecret == offOut.NodeSecret)
	}
	if len(parsedPubKeys) != 1 || parsedPubKeys[0] != env.hub.ServerPublicKeyBase64() {
		t.Fatalf("config.yaml server_public_key = %v, want [%q]", parsedPubKeys, env.hub.ServerPublicKeyBase64())
	}

	// Verify DB never stores plaintext secret.
	dbOff, err := env.store.Nodes().GetByID(context.Background(), parsedID)
	if err != nil {
		t.Fatalf("GetByID offline node: %v", err)
	}
	if dbOff.SecretHash == parsedSecret || !store.VerifyNodeSecret(parsedSecret, dbOff.SecretHash) {
		t.Fatalf("offline node secret_hash invalid in DB")
	}

	// Connect real client.Client using the credentials extracted from config.yaml.
	connectedCh := make(chan struct{}, 1)
	c, err := client.New(client.Config{
		ServerURL:                 parsedURL,
		AllowInsecureTransport:    true,
		NodeID:                    parsedID,
		NodeSecret:                parsedSecret,
		ServerPublicKeys:          parsedPubKeys,
		HeartbeatIntervalOverride: 60 * time.Millisecond,
		BackoffBase:               20 * time.Millisecond,
		BackoffMax:                40 * time.Millisecond,
		OnModeChange: func(m client.TransportMode) {
			if m == client.TransportWSS {
				select {
				case connectedCh <- struct{}{}:
				default:
				}
			}
		},
	})
	if err != nil {
		t.Fatalf("client.New(offline): %v", err)
	}

	runCtx, runCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer runCancel()
	runErrCh := make(chan error, 1)
	go func() {
		runErrCh <- c.Run(runCtx)
	}()

	select {
	case <-connectedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for offline node WSS connect")
	}

	waitUntil(t, 2*time.Second, "offline node online in Hub", func() bool {
		st, ok := env.hub.GetNodeState(parsedID)
		return ok && st.Status == store.NodeStatusOnline && st.Connected
	})

	// 4d. Revoke live node via HTTP -> immediately kicks live agent, reconnect receives ERR_REVOKED and stops!
	revResp, err := http.Post(env.server.URL+"/api/v1/nodes/"+parsedID+"/revoke", "application/json", nil)
	if err != nil {
		t.Fatalf("POST revoke: %v", err)
	}
	revResp.Body.Close()
	if revResp.StatusCode != http.StatusOK {
		t.Fatalf("revoke status = %d, want 200", revResp.StatusCode)
	}

	select {
	case err := <-runErrCh:
		if !errors.Is(err, protocol.ErrRevoked) {
			t.Fatalf("client.Run returned %v, want protocol.ErrRevoked", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("client.Run did not stop with protocol.ErrRevoked after Revoke")
	}

	// Verify DB secret_hash == hub.RevokedSecretHash.
	dbRev, err := env.store.Nodes().GetByID(context.Background(), parsedID)
	if err != nil {
		t.Fatalf("GetByID after revoke: %v", err)
	}
	if dbRev.SecretHash != hub.RevokedSecretHash {
		t.Fatalf("DB secret_hash = %q, want %q", dbRev.SecretHash, hub.RevokedSecretHash)
	}

	// Subsequent fresh client attempt must immediately receive ERR_REVOKED and exit on first try.
	c2, err := client.New(client.Config{
		ServerURL:              parsedURL,
		AllowInsecureTransport: true,
		NodeID:                 parsedID,
		NodeSecret:             parsedSecret,
		ServerPublicKeys:       parsedPubKeys,
		BackoffBase:            10 * time.Millisecond,
		BackoffMax:             20 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("client.New(re-attempt): %v", err)
	}
	err2 := c2.Run(runCtx)
	if !errors.Is(err2, protocol.ErrRevoked) {
		t.Fatalf("second client.Run returned %v, want protocol.ErrRevoked", err2)
	}
}

func parseSimpleConfigYAML(t *testing.T, yamlText string) (serverURL, nodeID, nodeSecret string, pubKeys []string) {
	t.Helper()
	inPubKeys := false
	for _, line := range strings.Split(yamlText, "\n") {
		trimmed := strings.TrimSpace(line)
		if inPubKeys && strings.HasPrefix(trimmed, "-") {
			item := strings.Trim(strings.TrimSpace(strings.TrimPrefix(trimmed, "-")), `"`)
			if item != "" {
				pubKeys = append(pubKeys, item)
			}
			continue
		}
		if trimmed != "" && !strings.HasPrefix(trimmed, "#") {
			inPubKeys = false
		}
		switch {
		case strings.HasPrefix(trimmed, "url:"):
			serverURL = strings.Trim(strings.TrimSpace(strings.TrimPrefix(trimmed, "url:")), `"`)
		case strings.HasPrefix(trimmed, "node_id:"):
			nodeID = strings.Trim(strings.TrimSpace(strings.TrimPrefix(trimmed, "node_id:")), `"`)
		case strings.HasPrefix(trimmed, "node_secret:"):
			nodeSecret = strings.Trim(strings.TrimSpace(strings.TrimPrefix(trimmed, "node_secret:")), `"`)
		case strings.HasPrefix(trimmed, "server_public_key:"):
			inPubKeys = true
		}
	}
	if serverURL == "" || nodeID == "" || nodeSecret == "" || len(pubKeys) == 0 {
		t.Fatalf("failed to parse config.yaml:\n%s", yamlText)
	}
	return serverURL, nodeID, nodeSecret, pubKeys
}

// -----------------------------------------------------------------------------
// 5. Execution Disconnect Grace Period (Resume vs CONNECTION_LOST)
// -----------------------------------------------------------------------------

func TestM1_ExecDisconnectGracePeriod_ResumeAndConnectionLost(t *testing.T) {
	const grace = 350 * time.Millisecond

	env := newM1Env(t, hub.Config{
		ExecDisconnectGrace: grace,
		HeartbeatInterval:   1 * time.Second,
		OfflineTimeout:      5 * time.Second,
		SweepInterval:       50 * time.Millisecond,
	}, api.RegisterConfig{})

	reg := env.registerOnlineHTTP(t, api.OnlineRegisterRequest{Name: "grace-node"})

	// Route client through controllable TCP tunnel so we can drop TCP mid-command.
	targetAddr := strings.TrimPrefix(env.server.URL, "http://")
	tun := newTCPTunnel(t, targetAddr)
	tunWSURL := "ws://" + tun.Addr() + "/api/v1/agent/ws"

	var (
		runningMu    sync.Mutex
		runningTasks = make(map[string]struct{})
		taskStarted  = make(chan string, 4)
		releaseTask  = make(chan struct{})
		reconnected  = make(chan struct{}, 10)
	)

	var c *client.Client
	var err error
	c, err = client.New(client.Config{
		ServerURL:                 tunWSURL,
		AllowInsecureTransport:    true,
		NodeID:                    reg.NodeID,
		NodeSecret:                reg.NodeSecret,
		ServerPublicKeys:          reg.ServerPublicKeys,
		HeartbeatIntervalOverride: 80 * time.Millisecond,
		MaxMissedHeartbeatAcks:    5,
		BackoffBase:               30 * time.Millisecond,
		BackoffMax:                60 * time.Millisecond,
		WSSFallbackFailureCount:   20, // Keep WSS during intentional tunnel cut.
		RunningTasksProvider: func(ctx context.Context) []string {
			runningMu.Lock()
			defer runningMu.Unlock()
			out := make([]string, 0, len(runningTasks))
			for id := range runningTasks {
				out = append(out, id)
			}
			return out
		},
		OnModeChange: func(mode client.TransportMode) {
			if mode == client.TransportWSS {
				select {
				case reconnected <- struct{}{}:
				default:
				}
			}
		},
		OnExecReq: func(ctx context.Context, req protocol.ExecReqPayload) {
			runningMu.Lock()
			runningTasks[req.TaskID] = struct{}{}
			runningMu.Unlock()

			_ = c.SendExecStream(ctx, protocol.ExecStreamPayload{
				TaskID: req.TaskID,
				Seq:    1,
				Stream: protocol.StreamStdout,
				Chunk:  "before-drop\n",
			})
			taskStarted <- req.TaskID

			if req.TaskID == "task-resume" {
				<-releaseTask
				_ = c.SendExecStream(ctx, protocol.ExecStreamPayload{
					TaskID: req.TaskID,
					Seq:    2,
					Stream: protocol.StreamStdout,
					Chunk:  "after-reconnect\n",
				})
				_ = c.SendExecDone(ctx, protocol.ExecDonePayload{
					TaskID:     req.TaskID,
					ExitCode:   0,
					Status:     protocol.ExecStatusCompleted,
					DurationMS: 500,
				})
			}

			runningMu.Lock()
			delete(runningTasks, req.TaskID)
			runningMu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("client.New: %v", err)
	}

	runCtx, runCancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() {
		runDone <- c.Run(runCtx)
	}()
	defer func() {
		runCancel()
		<-runDone
	}()

	select {
	case <-reconnected:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for initial connect")
	}

	// Case A: Disconnect mid-command -> reconnect within grace with task_id in running_tasks -> resumes & completes!
	var (
		chunksMu     sync.Mutex
		chunks       []string
		firstChunkCh = make(chan struct{}, 1)
	)
	handleA, err := env.hub.DispatchCommand(context.Background(), reg.NodeID, protocol.ExecReqPayload{
		TaskID:  "task-resume",
		Command: "long-running-job",
	}, hub.TaskHandler{
		OnStream: func(s protocol.ExecStreamPayload) {
			chunksMu.Lock()
			chunks = append(chunks, s.Chunk)
			chunksMu.Unlock()
			if s.Chunk == "before-drop\n" {
				select {
				case firstChunkCh <- struct{}{}:
				default:
				}
			}
		},
	})
	if err != nil {
		t.Fatalf("DispatchCommand(task-resume): %v", err)
	}

	select {
	case gotID := <-taskStarted:
		if gotID != "task-resume" {
			t.Fatalf("unexpected started task %q", gotID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for task-resume start")
	}

	// Wait until Hub actually receives the pre-drop chunk through the TCP tunnel
	// before severing the tunnel mid-command.
	select {
	case <-firstChunkCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Hub to receive pre-drop chunk")
	}

	// Cut TCP mid-command, wait briefly (within grace), then restore tunnel.
	tun.SetDown(true)
	waitUntil(t, 2*time.Second, "node disconnected in Hub", func() bool {
		st, ok := env.hub.GetNodeState(reg.NodeID)
		return ok && !st.Connected
	})
	tun.SetDown(false)

	// Wait for client to reconnect and send initial HEARTBEAT with running_tasks=["task-resume"].
	select {
	case <-reconnected:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for client reconnect within grace")
	}

	// Wait LONGER than the original grace period to prove the grace timer was cancelled!
	time.Sleep(grace + 120*time.Millisecond)

	// Now let the command finish and verify EXEC_DONE succeeds.
	close(releaseTask)
	waitCtxA, cancelA := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancelA()
	resA, err := handleA.Wait(waitCtxA)
	if err != nil {
		t.Fatalf("handleA.Wait: %v", err)
	}
	if resA.Status != string(protocol.ExecStatusCompleted) || resA.ExitCode != 0 {
		t.Fatalf("handleA result = %+v, want completed/0", resA)
	}
	chunksMu.Lock()
	joined := strings.Join(chunks, "")
	chunksMu.Unlock()
	if !strings.Contains(joined, "before-drop\n") || !strings.Contains(joined, "after-reconnect\n") {
		t.Fatalf("expected both pre- and post-reconnect chunks, got %q", joined)
	}

	// Case B: Disconnect mid-command and stay down past grace -> CONNECTION_LOST with Tech Spec §3.4 warning!
	handleB, err := env.hub.DispatchCommand(context.Background(), reg.NodeID, protocol.ExecReqPayload{
		TaskID:  "task-lost",
		Command: "non-idempotent-write",
	}, hub.TaskHandler{})
	if err != nil {
		t.Fatalf("DispatchCommand(task-lost): %v", err)
	}
	select {
	case gotID := <-taskStarted:
		if gotID != "task-lost" {
			t.Fatalf("unexpected started task %q", gotID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for task-lost start")
	}

	tun.SetDown(true)

	waitCtxB, cancelB := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancelB()
	resB, err := handleB.Wait(waitCtxB)
	if err != nil {
		t.Fatalf("handleB.Wait: %v", err)
	}
	if resB.Status != protocol.TaskStatusConnectionLost || resB.ErrorMsg != hub.ConnectionLostWarning {
		t.Fatalf("handleB result = %+v, want status=%q warning=%q", resB, protocol.TaskStatusConnectionLost, hub.ConnectionLostWarning)
	}
}

// -----------------------------------------------------------------------------
// 6a. Half-Open Detection (Server Drops HEARTBEAT_ACK -> Client Reconnects)
// -----------------------------------------------------------------------------

func TestM1_HalfOpenDetection_ReconnectsToRealHub(t *testing.T) {
	env := newM1Env(t, hub.Config{
		HeartbeatInterval: 1 * time.Second,
		OfflineTimeout:    10 * time.Second,
		SweepInterval:     100 * time.Millisecond,
	}, api.RegisterConfig{})

	reg := env.registerOnlineHTTP(t, api.OnlineRegisterRequest{Name: "halfopen-node"})

	// Proxy WS server in front of real Hub:
	// - Connection #1 forwards everything EXCEPT drops HEARTBEAT_ACK frames from Hub -> Agent (half-open!).
	// - Connection #2+ passes straight through to real Hub.
	var connNum atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := connNum.Add(1)
		if n >= 2 {
			env.mux.ServeHTTP(w, r)
			return
		}
		clientConn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer clientConn.CloseNow()

		hubConn, _, err := websocket.Dial(r.Context(), env.wsURL(), nil)
		if err != nil {
			return
		}
		defer hubConn.CloseNow()

		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()

		var wg sync.WaitGroup
		wg.Add(2)
		// Client -> Hub (pass all frames)
		go func() {
			defer wg.Done()
			defer cancel()
			for {
				mt, data, err := clientConn.Read(ctx)
				if err != nil {
					return
				}
				if err := hubConn.Write(ctx, mt, data); err != nil {
					return
				}
			}
		}()
		// Hub -> Client (drop HEARTBEAT_ACK to simulate half-open TCP!)
		go func() {
			defer wg.Done()
			defer cancel()
			for {
				mt, data, err := hubConn.Read(ctx)
				if err != nil {
					return
				}
				if mt == websocket.MessageText {
					if e, err := protocol.UnmarshalEnvelope(data); err == nil && e.Type == protocol.TypeHeartbeatAck {
						continue // intentionally drop HEARTBEAT_ACK
					}
				}
				if err := clientConn.Write(ctx, mt, data); err != nil {
					return
				}
			}
		}()
		wg.Wait()
	}))
	defer proxySrv.Close()

	proxyWSURL := "ws" + strings.TrimPrefix(proxySrv.URL, "http") + "/api/v1/agent/ws"

	var c *client.Client
	var err error
	c, err = client.New(client.Config{
		ServerURL:                 proxyWSURL,
		AllowInsecureTransport:    true,
		NodeID:                    reg.NodeID,
		NodeSecret:                reg.NodeSecret,
		ServerPublicKeys:          reg.ServerPublicKeys,
		HeartbeatIntervalOverride: 40 * time.Millisecond,
		MaxMissedHeartbeatAcks:    2,
		BackoffBase:               20 * time.Millisecond,
		BackoffMax:                40 * time.Millisecond,
		OnExecReq: func(ctx context.Context, req protocol.ExecReqPayload) {
			_ = c.SendExecDone(ctx, protocol.ExecDonePayload{
				TaskID:     req.TaskID,
				ExitCode:   0,
				Status:     protocol.ExecStatusCompleted,
				DurationMS: 3,
			})
		},
	})
	if err != nil {
		t.Fatalf("client.New: %v", err)
	}

	runCtx, runCancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() {
		runDone <- c.Run(runCtx)
	}()
	defer func() {
		runCancel()
		<-runDone
	}()

	// Verify half-open triggers reconnect (connNum >= 2).
	waitUntil(t, 3*time.Second, "half-open triggers reconnect (connNum >= 2)", func() bool {
		return connNum.Load() >= 2
	})

	// Ensure Hub has active healthy connection and can dispatch & finish a command.
	waitUntil(t, 2*time.Second, "node online after half-open reconnect", func() bool {
		st, ok := env.hub.GetNodeState(reg.NodeID)
		return ok && st.Status == store.NodeStatusOnline && st.Connected
	})

	handle, err := env.hub.DispatchCommand(context.Background(), reg.NodeID, protocol.ExecReqPayload{
		TaskID:  "post-halfopen-task",
		Command: "hostname",
	}, hub.TaskHandler{})
	if err != nil {
		t.Fatalf("DispatchCommand after half-open: %v", err)
	}
	res, err := handle.Wait(context.Background())
	if err != nil || res.Status != string(protocol.ExecStatusCompleted) {
		t.Fatalf("post-halfopen command failed: res=%+v err=%v", res, err)
	}
}

// -----------------------------------------------------------------------------
// 6b. HTTP Proxy Failure & Backoff Recovery Against Real Hub
// -----------------------------------------------------------------------------

func TestM1_ProxyFailureAndBackoffRecovery(t *testing.T) {
	var (
		logBuf bytes.Buffer
		logMu  sync.Mutex
	)
	logger := slog.New(slog.NewTextHandler(&syncWriter{mu: &logMu, w: &logBuf}, &slog.HandlerOptions{Level: slog.LevelDebug}))

	env := newM1Env(t, hub.Config{
		HeartbeatInterval: 100 * time.Millisecond,
		OfflineTimeout:    350 * time.Millisecond,
		SweepInterval:     30 * time.Millisecond,
		OnNodeStatus: func(ev hub.NodeStatusEvent) {
			logger.Info("hub_node_status", "node_id", ev.NodeID, "old", ev.OldStatus, "new", ev.NewStatus, "reason", ev.Reason)
		},
	}, api.RegisterConfig{})

	reg := env.registerOnlineHTTP(t, api.OnlineRegisterRequest{
		Name:        "proxy-node",
		ConnectMode: protocol.ConnectModeProxy,
	})

	// HTTP forward/CONNECT proxy with an outage toggle to simulate proxy failure & recovery.
	var (
		proxyMu     sync.Mutex
		proxyDown   = false
		proxyConns  = make(map[net.Conn]struct{})
		proxyReqs   atomic.Int32
		rejectCount atomic.Int32
		authCount   atomic.Int32
	)
	dropAllProxyConns := func(down bool) {
		proxyMu.Lock()
		proxyDown = down
		var toClose []net.Conn
		if down {
			for c := range proxyConns {
				toClose = append(toClose, c)
			}
		}
		proxyMu.Unlock()
		for _, c := range toClose {
			_ = c.Close()
		}
	}

	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyReqs.Add(1)

		proxyMu.Lock()
		isDown := proxyDown
		proxyMu.Unlock()
		if isDown {
			rejectCount.Add(1)
			w.Header().Set("Connection", "close")
			http.Error(w, "proxy temporarily unavailable", http.StatusServiceUnavailable)
			return
		}

		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "hijack unsupported", http.StatusInternalServerError)
			return
		}

		targetHost := r.Host
		if targetHost == "" {
			targetHost = r.URL.Host
		}
		upConn, err := net.DialTimeout("tcp", targetHost, 2*time.Second)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		clientConn, bufRW, err := hj.Hijack()
		if err != nil {
			_ = upConn.Close()
			return
		}
		defer clientConn.Close()
		defer upConn.Close()

		proxyMu.Lock()
		if proxyDown {
			proxyMu.Unlock()
			return
		}
		proxyConns[clientConn] = struct{}{}
		proxyConns[upConn] = struct{}{}
		proxyMu.Unlock()
		defer func() {
			proxyMu.Lock()
			delete(proxyConns, clientConn)
			delete(proxyConns, upConn)
			proxyMu.Unlock()
		}()

		if r.Method == http.MethodConnect {
			_, _ = io.WriteString(clientConn, "HTTP/1.1 200 Connection Established\r\n\r\n")
		} else {
			outReq := r.Clone(r.Context())
			outReq.RequestURI = ""
			outReq.URL.Scheme = ""
			outReq.URL.Host = ""
			if err := outReq.Write(upConn); err != nil {
				return
			}
		}

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = io.Copy(upConn, bufRW)
			_ = upConn.Close()
		}()
		go func() {
			defer wg.Done()
			_, _ = io.Copy(clientConn, upConn)
			_ = clientConn.Close()
		}()
		wg.Wait()
	}))
	defer proxySrv.Close()

	var c *client.Client
	t.Cleanup(func() {
		if t.Failed() {
			logMu.Lock()
			t.Logf("proxyReqs=%d rejectCount=%d authCount=%d mode=%s\nclient logs:\n%s",
				proxyReqs.Load(), rejectCount.Load(), authCount.Load(), c.TransportMode(), logBuf.String())
			logMu.Unlock()
		}
	})

	var err error
	c, err = client.New(client.Config{
		ServerURL:                 env.wsURL(),
		AllowInsecureTransport:    true,
		ProxyURL:                  proxySrv.URL,
		NodeID:                    reg.NodeID,
		NodeSecret:                reg.NodeSecret,
		ServerPublicKeys:          reg.ServerPublicKeys,
		DialTimeout:               500 * time.Millisecond,
		AuthTimeout:               1 * time.Second,
		HeartbeatIntervalOverride: 50 * time.Millisecond,
		BackoffBase:               25 * time.Millisecond,
		BackoffMax:                80 * time.Millisecond,
		WSSFallbackFailureCount:   10, // keep WSS during brief proxy outage to test backoff recovery
		Logger:                    logger,
		OnModeChange: func(m client.TransportMode) {
			logger.Info("client_mode_change", "mode", m)
		},
		OnAuthSuccess: func(ack protocol.AuthAckPayload) {
			authCount.Add(1)
			logger.Info("client_auth_success", "hb_sec", ack.HeartbeatIntervalSec)
		},
		OnExecReq: func(ctx context.Context, req protocol.ExecReqPayload) {
			logger.Info("client_exec_req", "task_id", req.TaskID)
			_ = c.SendExecDone(ctx, protocol.ExecDonePayload{
				TaskID:     req.TaskID,
				ExitCode:   0,
				Status:     protocol.ExecStatusCompleted,
				DurationMS: 4,
			})
		},
	})
	if err != nil {
		t.Fatalf("client.New(proxy): %v", err)
	}

	runCtx, runCancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() {
		runDone <- c.Run(runCtx)
	}()
	defer func() {
		runCancel()
		<-runDone
	}()

	waitUntil(t, 3*time.Second, "proxy node initially online", func() bool {
		st, ok := env.hub.GetNodeState(reg.NodeID)
		return ok && st.Status == store.NodeStatusOnline && st.Connected && authCount.Load() >= 1
	})

	// Simulate proxy outage and wait for client disconnect + at least 2 rejected retries with backoff.
	dropAllProxyConns(true)
	waitUntil(t, 4*time.Second, "proxy outage disconnected and >=2 rejected retries", func() bool {
		return c.TransportMode() == client.TransportDisconnected && rejectCount.Load() >= 2
	})

	// Restore proxy and verify automatic recovery to WSS against real Hub.
	dropAllProxyConns(false)
	waitUntil(t, 4*time.Second, "proxy node recovered online", func() bool {
		st, ok := env.hub.GetNodeState(reg.NodeID)
		return ok && st.Status == store.NodeStatusOnline && st.Connected && authCount.Load() >= 2
	})

	handle, err := env.hub.DispatchCommand(context.Background(), reg.NodeID, protocol.ExecReqPayload{
		TaskID:  "post-proxy-recovery",
		Command: "whoami",
	}, hub.TaskHandler{})
	if err != nil {
		t.Fatalf("DispatchCommand after proxy recovery: %v", err)
	}
	waitCtx, waitCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer waitCancel()
	res, err := handle.Wait(waitCtx)
	if err != nil || res.Status != string(protocol.ExecStatusCompleted) {
		t.Fatalf("post-proxy-recovery task failed: res=%+v err=%v", res, err)
	}
}

// -----------------------------------------------------------------------------
// 6c. 3x WSS Upgrade Failure -> Automatic HTTPS Long Polling Fallback on Real Hub
// -----------------------------------------------------------------------------

func TestM1_3xWSSFailure_FallbackToRealHubLongPolling(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "apis_lp.db")
	st, err := store.OpenSQLite(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer st.Close()

	h, err := hub.New(st, hub.Config{
		HeartbeatInterval: 1 * time.Second,
		OfflineTimeout:    5 * time.Second,
		SweepInterval:     50 * time.Millisecond,
		LongPollTimeout:   300 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	defer h.Close()

	regSvc, err := api.NewRegistrationService(st, h, api.RegisterConfig{
		ServerPublicKeys: []string{h.ServerPublicKeyBase64()},
	})
	if err != nil {
		t.Fatalf("api.NewRegistrationService: %v", err)
	}

	// Mount real Hub & API on innerMux, then wrap with a firewall handler that
	// blocks /api/v1/agent/ws (simulating stripped Upgrade header) while letting
	// /api/v1/agent/poll, /api/v1/agent/report, and registration routes hit the real Hub!
	innerMux := http.NewServeMux()
	h.RegisterRoutes(innerMux)
	regSvc.RegisterRoutes(innerMux)

	var wsFailures atomic.Int32
	firewall := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/agent/ws" {
			wsFailures.Add(1)
			http.Error(w, "WSS upgrade stripped by firewall", http.StatusBadGateway)
			return
		}
		innerMux.ServeHTTP(w, r)
	})

	ts := httptest.NewServer(firewall)
	defer ts.Close()

	// Register node via real RegistrationService.
	tok, err := regSvc.IssueRegisterToken(context.Background())
	if err != nil {
		t.Fatalf("IssueRegisterToken: %v", err)
	}
	reg, err := regSvc.RegisterAgent(context.Background(), api.OnlineRegisterRequest{
		RegisterToken: tok.RegisterToken,
		Name:          "lp-fallback-node",
	})
	if err != nil {
		t.Fatalf("RegisterAgent: %v", err)
	}

	lpModeCh := make(chan struct{}, 1)
	cancelGotCh := make(chan string, 1)

	var c *client.Client
	c, err = client.New(client.Config{
		ServerURL:                 "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/agent/ws",
		AllowInsecureTransport:    true,
		NodeID:                    reg.NodeID,
		NodeSecret:                reg.NodeSecret,
		ServerPublicKeys:          reg.ServerPublicKeys,
		WSSFallbackFailureCount:   3,
		BackoffBase:               15 * time.Millisecond,
		BackoffMax:                30 * time.Millisecond,
		HeartbeatIntervalOverride: 60 * time.Millisecond,
		LongPollTimeout:           2 * time.Second,
		OnModeChange: func(m client.TransportMode) {
			if m == client.TransportLongPoll {
				select {
				case lpModeCh <- struct{}{}:
				default:
				}
			}
		},
		OnExecReq: func(ctx context.Context, req protocol.ExecReqPayload) {
			if err := c.SendExecStream(ctx, protocol.ExecStreamPayload{
				TaskID: req.TaskID,
				Seq:    1,
				Stream: protocol.StreamStdout,
				Chunk:  "lp-line-1\n",
			}); err != nil {
				t.Errorf("SendExecStream over long-poll: %v", err)
			}
			if err := c.SendExecStream(ctx, protocol.ExecStreamPayload{
				TaskID: req.TaskID,
				Seq:    2,
				Stream: protocol.StreamStdout,
				Chunk:  "lp-line-2\n",
			}); err != nil {
				t.Errorf("SendExecStream #2 over long-poll: %v", err)
			}
			if err := c.SendExecDone(ctx, protocol.ExecDonePayload{
				TaskID:     req.TaskID,
				ExitCode:   0,
				Status:     protocol.ExecStatusCompleted,
				DurationMS: 19,
			}); err != nil {
				t.Errorf("SendExecDone over long-poll: %v", err)
			}
		},
		OnExecCancel: func(ctx context.Context, cancelReq protocol.ExecCancelPayload) {
			select {
			case cancelGotCh <- cancelReq.TaskID:
			default:
			}
		},
	})
	if err != nil {
		t.Fatalf("client.New: %v", err)
	}

	runCtx, runCancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer runCancel()
	runErrCh := make(chan error, 1)
	go func() {
		runErrCh <- c.Run(runCtx)
	}()

	// Wait for 3 consecutive WSS failures -> automatic switch to HTTPS Long Polling!
	select {
	case <-lpModeCh:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for long-poll fallback (wsFailures=%d)", wsFailures.Load())
	}

	if got := wsFailures.Load(); got != 3 {
		t.Fatalf("wsFailures = %d, want exactly 3 before long-poll fallback", got)
	}
	if c.TransportMode() != client.TransportLongPoll {
		t.Fatalf("client.TransportMode() = %q, want %q", c.TransportMode(), client.TransportLongPoll)
	}

	// Verify Hub sees the node online over TransportLongPoll and receives heartbeats.
	waitUntil(t, 2*time.Second, "Hub sees node online via TransportLongPoll", func() bool {
		ns, ok := h.GetNodeState(reg.NodeID)
		return ok && ns.Status == store.NodeStatusOnline && ns.Transport == hub.TransportLongPoll && ns.Metrics != nil
	})

	// Full EXEC_REQ -> EXEC_STREAM -> EXEC_DONE round-trip over real Hub long-polling!
	var (
		streamMu sync.Mutex
		chunks   []string
	)
	handle, err := h.DispatchCommand(context.Background(), reg.NodeID, protocol.ExecReqPayload{
		TaskID:  "lp-e2e-task-1",
		Command: "df -h",
	}, hub.TaskHandler{
		OnStream: func(p protocol.ExecStreamPayload) {
			streamMu.Lock()
			chunks = append(chunks, p.Chunk)
			streamMu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("DispatchCommand over long-poll: %v", err)
	}

	waitCtx, waitCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer waitCancel()
	res, err := handle.Wait(waitCtx)
	if err != nil {
		t.Fatalf("handle.Wait over long-poll: %v", err)
	}
	if res.Status != string(protocol.ExecStatusCompleted) || res.ExitCode != 0 {
		t.Fatalf("unexpected long-poll TaskResult: %+v", res)
	}
	streamMu.Lock()
	gotOut := strings.Join(chunks, "")
	streamMu.Unlock()
	if gotOut != "lp-line-1\nlp-line-2\n" {
		t.Fatalf("long-poll streamed output = %q, want %q", gotOut, "lp-line-1\nlp-line-2\n")
	}

	// Verify EXEC_CANCEL also delivers cleanly over long-polling!
	if err := h.CancelCommand(context.Background(), reg.NodeID, "lp-cancel-99"); err != nil {
		t.Fatalf("CancelCommand over long-poll: %v", err)
	}
	select {
	case gotCancel := <-cancelGotCh:
		if gotCancel != "lp-cancel-99" {
			t.Fatalf("got cancel task_id=%q, want lp-cancel-99", gotCancel)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for EXEC_CANCEL over long-poll")
	}

	// Finally, revoke the node while in active long-poll mode -> Hub immediately returns 403 ERR_REVOKED
	// and client.Run exits cleanly with protocol.ErrRevoked!
	if err := regSvc.RevokeNode(context.Background(), reg.NodeID); err != nil {
		t.Fatalf("RevokeNode over long-poll: %v", err)
	}
	select {
	case err := <-runErrCh:
		if !errors.Is(err, protocol.ErrRevoked) {
			t.Fatalf("client.Run after long-poll revoke returned %v, want protocol.ErrRevoked", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for long-poll client to stop on ERR_REVOKED")
	}
}
