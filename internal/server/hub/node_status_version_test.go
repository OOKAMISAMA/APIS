package hub

import (
	"context"
	"sync"
	"testing"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

func TestActivateAuthenticatedNode_EmitsVersionMetadataOnReconnect(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	node := &store.Node{
		ID:           "node_ver_sse",
		Name:         "ver-sse",
		SecretHash:   store.HashNodeSecret("sec-ver"),
		Status:       store.NodeStatusOffline,
		ConnectMode:  protocol.ConnectModeDirect,
		AgentVersion: "1.1.0",
		AgentCommit:  "old111",
		OSName:       "linux",
		Arch:         "amd64",
	}
	if err := st.Nodes().Create(ctx, node); err != nil {
		t.Fatal(err)
	}

	var (
		mu     sync.Mutex
		events []NodeStatusEvent
	)
	h, err := New(st, Config{
		OnNodeStatus: func(ev NodeStatusEvent) {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	// First connect with 1.1.0 (offline -> online).
	err = h.activateAuthenticatedNode(ctx, node, protocol.AgentMeta{
		AgentVersion: "1.1.0",
		GitCommit:    "old111",
		OS:           "linux",
		Arch:         "amd64",
		ConnectMode:  protocol.ConnectModeDirect,
		Capabilities: []string{protocol.CapSelfUpdateV1},
		SelfUpdate:   &protocol.SelfUpdateCapability{Supported: true, RuntimeMode: "systemd", VerifyReleaseSig: "strict"},
	}, TransportLongPoll, nil)
	if err != nil {
		t.Fatalf("first activate: %v", err)
	}

	// Fast reconnect after upgrade while Hub still considers node online: metadata changed -> MUST emit node_status!
	err = h.activateAuthenticatedNode(ctx, node, protocol.AgentMeta{
		AgentVersion: "1.2.0",
		GitCommit:    "new222",
		OS:           "linux",
		Arch:         "amd64",
		ConnectMode:  protocol.ConnectModeDirect,
		Capabilities: []string{protocol.CapSelfUpdateV1},
		SelfUpdate:   &protocol.SelfUpdateCapability{Supported: true, RuntimeMode: "systemd", VerifyReleaseSig: "strict"},
	}, TransportLongPoll, nil)
	if err != nil {
		t.Fatalf("second activate: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(events) != 2 {
		t.Fatalf("expected 2 NodeStatusEvents (connect + version change), got %d: %+v", len(events), events)
	}
	last := events[1]
	if last.AgentVersion != "1.2.0" || last.AgentCommit != "new222" || last.Arch != "amd64" || last.SelfUpdate == nil || !last.SelfUpdate.Supported {
		t.Fatalf("unexpected NodeStatusEvent metadata: %+v", last)
	}
}
