package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/ai"
	"github.com/OOKAMISAMA/APIS/internal/server/api"
	"github.com/OOKAMISAMA/APIS/internal/server/guard"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

// TestRunVerifyServer starts a live HTTP server for automated curl and browser
// verification when APIS_VERIFY_SERVER_ADDR is set (e.g. "127.0.0.1:18080").
// When APIS_VERIFY_SERVER_ADDR is empty, the test skips immediately so normal
// `go test` runs remain fast and deterministic.
//
// Supported environment variables:
//   - APIS_VERIFY_SERVER_ADDR:    TCP listen address (required to run)
//   - APIS_VERIFY_ADMIN_PASSWORD: optional initial admin password (>= 8 chars)
//   - APIS_VERIFY_RATE_LIMIT_MAX: optional login rate-limit max failures (default 5)
//   - APIS_VERIFY_SEED_DATA:      if "1"/"true", seeds sample nodes (online/offline/relay_lost),
//     audit records, and an active session with pending L2 + L3 approvals
//   - APIS_VERIFY_DURATION_SEC:   optional auto-shutdown duration in seconds
//
// In verify mode, an extra test-only helper endpoint is mounted outside /api/v1/:
//   - POST /_verify/emit-events: emits sample assistant_delta, command_stream,
//     node_heartbeat, and node_status (relay_lost) SSE frames on demand.
func TestRunVerifyServer(t *testing.T) {
	addr := strings.TrimSpace(os.Getenv("APIS_VERIFY_SERVER_ADDR"))
	if addr == "" {
		t.Skip("APIS_VERIFY_SERVER_ADDR not set; skipping live verify server")
	}

	rateLimitMax := 5
	if raw := strings.TrimSpace(os.Getenv("APIS_VERIFY_RATE_LIMIT_MAX")); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 {
			rateLimitMax = parsed
		}
	}

	st, err := store.OpenSQLite(context.Background(), ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = st.Close() }()

	broker := api.NewSSEBroker()
	defer broker.Close()

	h, err := hub.New(st, hub.Config{
		OnNodeStatus: broker.PublishNodeStatus,
	})
	if err != nil {
		t.Fatalf("new hub: %v", err)
	}
	defer func() { _ = h.Close() }()

	g := guard.NewDefault()
	disp := newFakeDispatcher()
	disp.SetOnline("node_app01")

	verifyLLM := &scriptedLLMClient{
		handler: func(_ context.Context, req ai.ChatRequest, onDelta func(ai.StreamDelta)) (*ai.ChatResponse, error) {
			var lastUser string
			var hasToolResult bool
			for _, m := range req.Messages {
				if m.Role == "user" {
					lastUser = strings.ToLower(m.Content)
				}
				if m.Role == "tool" {
					hasToolResult = true
				}
			}

			if !hasToolResult {
				switch {
				case strings.Contains(lastUser, "l3") || strings.Contains(lastUser, "rm -rf"):
					if onDelta != nil {
						onDelta(ai.StreamDelta{Content: "Preparing high-risk and service commands..."})
					}
					return &ai.ChatResponse{
						Content: "Preparing high-risk and service commands...",
						ToolCalls: []ai.ToolCall{
							{
								ID:   "call_verify_l2",
								Type: "function",
								Function: ai.FunctionCall{
									Name:      ai.ExecuteCommandToolName,
									Arguments: `{"node_id":"node_app01","command":"systemctl restart nginx","reason":"reload nginx service"}`,
								},
							},
							{
								ID:   "call_verify_l3",
								Type: "function",
								Function: ai.FunctionCall{
									Name:      ai.ExecuteCommandToolName,
									Arguments: `{"node_id":"node_app01","command":"rm -rf /","reason":"destructive redline test"}`,
								},
							},
						},
					}, nil
				case strings.Contains(lastUser, "l2") || strings.Contains(lastUser, "restart"):
					if onDelta != nil {
						onDelta(ai.StreamDelta{Content: "Proposing L2 restart command..."})
					}
					return &ai.ChatResponse{
						Content: "Proposing L2 restart command...",
						ToolCalls: []ai.ToolCall{
							{
								ID:   "call_verify_l2_only",
								Type: "function",
								Function: ai.FunctionCall{
									Name:      ai.ExecuteCommandToolName,
									Arguments: `{"node_id":"node_app01","command":"systemctl restart nginx","reason":"restart nginx"}`,
								},
							},
						},
					}, nil
				default:
					if onDelta != nil {
						onDelta(ai.StreamDelta{Content: "Running read-only check on node_app01..."})
					}
					return &ai.ChatResponse{
						Content: "Running read-only check on node_app01...",
						ToolCalls: []ai.ToolCall{
							{
								ID:   "call_verify_l1",
								Type: "function",
								Function: ai.FunctionCall{
									Name:      ai.ExecuteCommandToolName,
									Arguments: `{"node_id":"node_app01","command":"uptime","reason":"check system load"}`,
								},
							},
						},
					}, nil
				}
			}

			if onDelta != nil {
				onDelta(ai.StreamDelta{Content: "Troubleshooting step completed."})
			}
			return &ai.ChatResponse{Content: "Troubleshooting step completed."}, nil
		},
	}

	masterKey := bytes.Repeat([]byte{0x5a}, 32)
	orch, err := ai.NewOrchestrator(ai.OrchestratorConfig{
		Store:      st,
		Dispatcher: disp,
		Guard:      g,
		LLMClient:  verifyLLM,
		MasterKey:  masterKey,
		EventSink:  broker.PublishAIEvent,
	})
	if err != nil {
		t.Fatalf("new orchestrator: %v", err)
	}
	defer func() { _ = orch.Close() }()

	srv, err := api.NewServer(api.ServerConfig{
		Store:                st,
		Hub:                  h,
		Guard:                g,
		Orchestrator:         orch,
		SSEBroker:            broker,
		MasterKey:            masterKey,
		InitialAdminPassword: os.Getenv("APIS_VERIFY_ADMIN_PASSWORD"),
		LoginRateLimitMax:    rateLimitMax,
		LoginRateLimitWindow: time.Minute,
		SSEPingInterval:      10 * time.Second,
		RegisterConfig: api.RegisterConfig{
			DefaultServerAddr: "apis.local:443",
			DefaultServerURL:  "wss://apis.local/api/v1/agent/ws",
		},
	})
	if err != nil {
		t.Fatalf("new api server: %v", err)
	}
	defer func() { _ = srv.Close() }()

	// Always seed a baseline online node (`node_app01`) so AI turns can target it.
	now := time.Now().UTC()
	_ = st.Nodes().Create(context.Background(), &store.Node{
		ID:              "node_app01",
		Name:            "app-01",
		SecretHash:      store.HashNodeSecret("sec_verify_app01"),
		Status:          store.NodeStatusOnline,
		ConnectMode:     protocol.ConnectModeDirect,
		InternalIP:      "10.0.0.10",
		OSInfo:          "Ubuntu 24.04 LTS",
		TagsJSON:        `["prod","web"]`,
		NodeContext:     "Primary Nginx + Go API host",
		MetricsJSON:     `{"cpu_pct":18.5,"mem_pct":46.2,"disk_pct":38.0,"load_1m":0.42}`,
		LastHeartbeatAt: &now,
		CreatedAt:       now,
	})

	seedFlag := strings.ToLower(strings.TrimSpace(os.Getenv("APIS_VERIFY_SEED_DATA")))
	if seedFlag == "1" || seedFlag == "true" {
		seedVerifyData(t, st, orch)
	}

	mux := http.NewServeMux()
	srv.RegisterRoutes(mux)

	// Test-only SSE emission trigger mounted outside /api/v1/ so curl can deterministically
	// validate AI reasoning, command streaming, heartbeat, and relay_lost events.
	mux.HandleFunc("POST /_verify/emit-events", func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		var req struct {
			SessionID string `json:"session_id"`
			NodeID    string `json:"node_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.SessionID == "" {
			req.SessionID = "sess_verify"
		}
		if req.NodeID == "" {
			req.NodeID = "node_db01"
		}
		ts := time.Now().UTC()

		broker.PublishAIEvent(ai.Event{
			Type:      ai.EventAssistantDelta,
			SessionID: req.SessionID,
			Timestamp: ts,
			Delta:     &ai.StreamDelta{Content: "Checking upstream relay connectivity..."},
		})
		broker.PublishAIEvent(ai.Event{
			Type:      ai.EventCommandStream,
			SessionID: req.SessionID,
			TaskID:    "task_verify_stream",
			NodeID:    "node_app01",
			Timestamp: ts,
			Stream:    protocol.StreamStdout,
			Chunk:     "10:00:01 up 14 days, load average: 0.42, 0.31, 0.28\n",
		})
		broker.PublishNodeHeartbeat(api.NodeHeartbeatEvent{
			NodeID: "node_app01",
			Status: store.NodeStatusOnline,
			Metrics: &protocol.HeartbeatPayload{
				CPUPct:    24.5,
				MemPct:    51.2,
				DiskPct:   40.1,
				Load1m:    0.55,
				UptimeSec: 1209600,
			},
			LastHeartbeatAt: ts,
		})
		broker.PublishNodeStatus(hub.NodeStatusEvent{
			NodeID:         req.NodeID,
			OldStatus:      store.NodeStatusOnline,
			NewStatus:      store.NodeStatusRelayLost,
			ViaRelayNodeID: "node_gw01",
			Reason:         "relay_disconnected",
			Timestamp:      ts,
		})

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true,"emitted":["assistant_delta","command_stream","node_heartbeat","node_status"]}`))
	})

	httpSrv := &http.Server{
		Addr:    addr,
		Handler: srv.AuthMiddleware(mux),
	}

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("listen %s: %v", addr, err)
	}
	fmt.Printf("APIS_VERIFY_SERVER_READY %s\n", ln.Addr().String())

	serveErrCh := make(chan error, 1)
	go func() {
		serveErrCh <- httpSrv.Serve(ln)
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	var timeoutCh <-chan time.Time
	if rawDur := strings.TrimSpace(os.Getenv("APIS_VERIFY_DURATION_SEC")); rawDur != "" {
		if sec, err := strconv.Atoi(rawDur); err == nil && sec > 0 {
			timer := time.NewTimer(time.Duration(sec) * time.Second)
			defer timer.Stop()
			timeoutCh = timer.C
		}
	}

	select {
	case <-sigCh:
	case <-timeoutCh:
	case err := <-serveErrCh:
		if err != nil && err != http.ErrServerClosed {
			t.Fatalf("verify server error: %v", err)
		}
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(shutdownCtx)
}

func seedVerifyData(t *testing.T, st *store.SQLiteStore, orch *ai.Orchestrator) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()

	_ = st.Nodes().Create(ctx, &store.Node{
		ID:              "node_gw01",
		Name:            "gw-01",
		SecretHash:      store.HashNodeSecret("sec_verify_gw01"),
		Status:          store.NodeStatusOffline,
		ConnectMode:     protocol.ConnectModeDirect,
		RelayListenAddr: "10.0.0.5:9443",
		InternalIP:      "10.0.0.5",
		OSInfo:          "Debian 12",
		TagsJSON:        `["relay","prod"]`,
		CreatedAt:       now,
	})
	relayID := "node_gw01"
	_ = st.Nodes().Create(ctx, &store.Node{
		ID:             "node_db01",
		Name:           "db-01",
		SecretHash:     store.HashNodeSecret("sec_verify_db01"),
		Status:         store.NodeStatusRelayLost,
		ConnectMode:    protocol.ConnectModeRelay,
		ViaRelayNodeID: &relayID,
		InternalIP:     "10.0.1.20",
		OSInfo:         "Ubuntu 22.04 LTS",
		TagsJSON:       `["db","prod"]`,
		NodeContext:    "PostgreSQL 16 primary behind gw-01 relay",
		CreatedAt:      now,
	})

	_ = st.Sessions().Create(ctx, &store.Session{
		ID:        "sess_verify",
		Title:     "Nginx 502 & Relay 排查",
		CreatedAt: now,
		UpdatedAt: now,
	})
	_ = st.Sessions().ReplaceNodes(ctx, "sess_verify", []*store.SessionNode{
		{SessionID: "sess_verify", NodeID: "node_app01", ColorToken: "blue", AddedAt: now},
		{SessionID: "sess_verify", NodeID: "node_db01", ColorToken: "purple", AddedAt: now},
	})

	exitZero := 0
	_ = st.CommandExecutions().Create(ctx, &store.CommandExecution{
		ID:              "task_seed_audit_1",
		SessionID:       "sess_verify",
		NodeID:          "node_app01",
		OriginalCommand: "uptime",
		FinalCommand:    "uptime",
		RiskLevel:       store.RiskLevelL1,
		TriggerType:     store.TriggerL1Auto,
		Status:          "completed",
		ExitCode:        &exitZero,
		OutputText:      "10:00:00 up 14 days, load average: 0.42, 0.31, 0.28\n",
		DurationMS:      35,
		CreatedAt:       now,
	})

	// Launch a background turn that pauses on real L2 + L3 pending approvals so
	// badge counts (pending_approvals_count > 0) are immediately live.
	go func() {
		_, _ = orch.RunTurn(context.Background(), "sess_verify", "trigger l3 approval test", ai.RunOptions{})
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(orch.ListPendingApprovals("sess_verify")) >= 2 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}
