package hub

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"strings"
	"testing"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

func TestValidateRelayListenAddr(t *testing.T) {
	valid := []string{
		"10.0.1.10:9443",
		"172.16.0.1:9443",
		"192.168.1.5:443",
		"100.64.0.1:9443",
		"100.127.255.254:65535",
		"127.0.0.1:9443",
		"169.254.1.10:9443",
		"[::1]:9443",
		"[fc00::1]:9443",
		"[fd12:3456::1]:9443",
		"[fe80::1]:9443",
		"[fe80::1%eth0]:9443",
		"[fe80::1%en0]:9443",
		"[::ffff:10.0.0.5]:9443",
		"[::ffff:192.168.1.1]:9443",
	}
	for _, addr := range valid {
		if err := ValidateRelayListenAddr(addr); err != nil {
			t.Errorf("ValidateRelayListenAddr(%q) unexpected error: %v", addr, err)
		}
	}

	// Verify net.TCPAddr.String() formatting (matching activeRelay.Addr().String())
	// across IPv4, IPv6 loopback, IPv6 ULA, and IPv6 link-local with %zone.
	tcpAddrs := []*net.TCPAddr{
		{IP: net.ParseIP("10.0.1.10"), Port: 9443},
		{IP: net.ParseIP("::1"), Port: 9443},
		{IP: net.ParseIP("fd00::10"), Port: 9443},
		{IP: net.ParseIP("fe80::1"), Port: 9443, Zone: "eth0"},
		{IP: net.ParseIP("fe80::1234:5678"), Port: 9443, Zone: "2"},
	}
	for _, ta := range tcpAddrs {
		if err := ValidateRelayListenAddr(ta.String()); err != nil {
			t.Errorf("ValidateRelayListenAddr(TCPAddr %q) unexpected error: %v", ta.String(), err)
		}
	}

	invalid := []struct {
		addr     string
		wantSent error
	}{
		{"", ErrInvalidRelayListenAddr},
		{"   ", ErrInvalidRelayListenAddr},
		{"10.0.1.10:9443\n", ErrInvalidRelayListenAddr},
		{"10.0.1.10:9443 ", ErrInvalidRelayListenAddr},
		{"10.0.1.10/9443", ErrInvalidRelayListenAddr},
		{"0.0.0.0:9443", ErrInvalidRelayListenAddr},
		{"[::]:9443", ErrInvalidRelayListenAddr},
		{"[::0]:9443", ErrInvalidRelayListenAddr},
		{"[0:0:0:0:0:0:0:0]:9443", ErrInvalidRelayListenAddr},
		{"*:9443", ErrInvalidRelayListenAddr},
		{"[::%eth0]:9443", ErrInvalidRelayListenAddr},
		{"[::ffff:0.0.0.0]:9443", ErrInvalidRelayListenAddr},
		{"[::ffff:8.8.8.8]:9443", ErrNonInternalRelayListenAddr},
		{"[::ffff:10.0.0.5%eth0]:9443", ErrInvalidRelayListenAddr},
		{"[fd00::1%eth0]:9443", ErrInvalidRelayListenAddr},
		{"8.8.8.8:9443", ErrNonInternalRelayListenAddr},
		{"1.2.3.4:9443", ErrNonInternalRelayListenAddr},
		{"100.63.255.254:9443", ErrNonInternalRelayListenAddr},
		{"100.128.0.1:9443", ErrNonInternalRelayListenAddr},
		{"[2001:db8::1]:9443", ErrNonInternalRelayListenAddr},
		{"224.0.0.1:9443", ErrInvalidRelayListenAddr},
		{"255.255.255.255:9443", ErrInvalidRelayListenAddr},
		{"[ff02::1]:9443", ErrInvalidRelayListenAddr},
		{"gw.local:9443", ErrInvalidRelayListenAddr},
		{"localhost:9443", ErrInvalidRelayListenAddr},
		{"[10.0.0.1]:9443", ErrInvalidRelayListenAddr},
		{"10.0.0.1:0", ErrInvalidRelayListenAddr},
		{"10.0.0.1:65536", ErrInvalidRelayListenAddr},
		{"10.0.0.1:09443", ErrInvalidRelayListenAddr},
		{"10.0.0.1:abc", ErrInvalidRelayListenAddr},
		{"10.0.0.1", ErrInvalidRelayListenAddr},
	}
	for _, tc := range invalid {
		err := ValidateRelayListenAddr(tc.addr)
		if err == nil {
			t.Errorf("ValidateRelayListenAddr(%q) succeeded, want error (%v)", tc.addr, tc.wantSent)
			continue
		}
		if !errors.Is(err, tc.wantSent) {
			t.Errorf("ValidateRelayListenAddr(%q) err = %v, want errors.Is(_, %v)", tc.addr, err, tc.wantSent)
		}
	}
}

func TestValidateRelayNotSelfLoop(t *testing.T) {
	loopCases := [][2]string{
		{"10.0.0.5:9443", "10.0.0.5:9443"},
		{"[::ffff:10.0.0.5]:9443", "10.0.0.5:9443"},
		{"127.0.0.1:9443", "localhost:9443"},
		{"[::1]:9443", "sub.localhost.:9443"},
		{"[fe80::1%eth0]:9443", "[fe80::1]:9443"},
	}
	for _, tc := range loopCases {
		err := ValidateRelayNotSelfLoop(tc[0], tc[1])
		if !errors.Is(err, ErrRelaySelfLoop) {
			t.Errorf("ValidateRelayNotSelfLoop(%q, %q) = %v, want ErrRelaySelfLoop", tc[0], tc[1], err)
		}
	}

	okCases := [][2]string{
		{"10.0.0.5:9443", "10.0.0.5:443"},
		{"10.0.0.5:9443", "10.0.0.6:9443"},
		{"10.0.0.5:9443", "apis.example.com:443"},
		{"127.0.0.1:9443", "localhost:443"},
	}
	for _, tc := range okCases {
		if err := ValidateRelayNotSelfLoop(tc[0], tc[1]); err != nil {
			t.Errorf("ValidateRelayNotSelfLoop(%q, %q) unexpected error: %v", tc[0], tc[1], err)
		}
	}
}

func TestActivateAuthenticatedNode_RelayListenAddrSyncAndAudit(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	node := &store.Node{
		ID:              "node_relay_sync",
		Name:            "gw-sync",
		SecretHash:      store.HashNodeSecret("sec-relay-sync"),
		Status:          store.NodeStatusOffline,
		ConnectMode:     protocol.ConnectModeDirect,
		RelayListenAddr: "10.0.0.5:9443",
	}
	if err := st.Nodes().Create(ctx, node); err != nil {
		t.Fatal(err)
	}

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))

	h, err := New(st, Config{Logger: logger})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	// 1. Invalid RelayListenAddr reported by agent -> log SECURITY AUDIT WARN and CLEAR persisted + live value (must NOT retain old DB value).
	for _, bad := range []string{"0.0.0.0:9443", "8.8.8.8:9443", "gw.evil.local:9443"} {
		logBuf.Reset()
		// Seed a prior valid value before each bad report to ensure clearing is unconditional.
		cur, err := st.Nodes().GetByID(ctx, node.ID)
		if err != nil {
			t.Fatal(err)
		}
		cur.RelayListenAddr = "10.0.0.5:9443"
		if err := st.Nodes().Update(ctx, cur); err != nil {
			t.Fatal(err)
		}

		err = h.activateAuthenticatedNode(ctx, cur, protocol.AgentMeta{
			ConnectMode:     protocol.ConnectModeDirect,
			RelayListenAddr: bad,
		}, TransportWSS, nil)
		if err != nil {
			t.Fatalf("activate with bad relay addr %q failed: %v", bad, err)
		}
		if !strings.Contains(logBuf.String(), "invalid_agent_relay_listen_addr_cleared") ||
			!strings.Contains(logBuf.String(), "SECURITY AUDIT") {
			t.Errorf("expected SECURITY AUDIT warn log for %q, got: %s", bad, logBuf.String())
		}
		gotDB, err := st.Nodes().GetByID(ctx, node.ID)
		if err != nil {
			t.Fatal(err)
		}
		if gotDB.RelayListenAddr != "" {
			t.Errorf("DB RelayListenAddr for bad %q = %q, want empty (cleared)", bad, gotDB.RelayListenAddr)
		}
		live, ok := h.GetNodeState(node.ID)
		if !ok || live.RelayListenAddr != "" {
			t.Errorf("live RelayListenAddr for bad %q = %q (ok=%v), want empty", bad, live.RelayListenAddr, ok)
		}
	}

	// 2. Valid IPv6 link-local with zone persists to DB and live state.
	if err := h.activateAuthenticatedNode(ctx, node, protocol.AgentMeta{
		ConnectMode:     protocol.ConnectModeDirect,
		RelayListenAddr: "[fe80::1%eth0]:9443",
	}, TransportWSS, nil); err != nil {
		t.Fatalf("activate with valid IPv6 zone addr: %v", err)
	}
	gotDB, err := st.Nodes().GetByID(ctx, node.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotDB.RelayListenAddr != "[fe80::1%eth0]:9443" {
		t.Fatalf("DB RelayListenAddr = %q, want [fe80::1%%eth0]:9443", gotDB.RelayListenAddr)
	}

	// 3. Partial/empty AgentMeta (e.g. legacy LongPoll AUTH_REQ with nil AgentMeta, ConnectMode=="") preserves persisted value.
	if err := h.activateAuthenticatedNode(ctx, gotDB, protocol.AgentMeta{}, TransportLongPoll, nil); err != nil {
		t.Fatalf("activate with empty AgentMeta: %v", err)
	}
	gotDB, err = st.Nodes().GetByID(ctx, node.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotDB.RelayListenAddr != "[fe80::1%eth0]:9443" {
		t.Fatalf("empty AgentMeta unexpectedly cleared RelayListenAddr: got %q", gotDB.RelayListenAddr)
	}

	// 4. Full AgentMeta (ConnectMode valid) with empty RelayListenAddr clears stale value when relay is turned off.
	if err := h.activateAuthenticatedNode(ctx, gotDB, protocol.AgentMeta{
		ConnectMode:     protocol.ConnectModeDirect,
		RelayListenAddr: "",
	}, TransportWSS, nil); err != nil {
		t.Fatalf("activate after relay disabled: %v", err)
	}
	gotDB, err = st.Nodes().GetByID(ctx, node.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotDB.RelayListenAddr != "" {
		t.Fatalf("DB RelayListenAddr = %q after relay disabled, want empty", gotDB.RelayListenAddr)
	}
	if live, ok := h.GetNodeState(node.ID); !ok || live.RelayListenAddr != "" {
		t.Fatalf("live RelayListenAddr = %q (ok=%v) after relay disabled, want empty", live.RelayListenAddr, ok)
	}
}
